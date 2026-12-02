package authcapture_test

import (
	"context"
	"errors"
	"testing"

	abci "github.com/gnolang/gno/tm2/pkg/bft/abci/types"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"

	"github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/internal/gnotx"
)

const holdID = grant + "/" + paymentID

// extraOf is what a refusal adds to the response that carries it.
func extraOf(t *testing.T, err error) map[string]any {
	t.Helper()
	carrier, ok := errors.AsType[interface {
		error
		ResponseExtra() map[string]any
	}](err)
	if !ok {
		return nil
	}
	return carrier.ResponseExtra()
}

func requireSettleRefusal(t *testing.T, err error, reason, hash string) *x402.SettleError {
	t.Helper()
	refusal, ok := errors.AsType[*x402.SettleError](err)
	require.True(t, ok, "want *x402.SettleError, got %v", err)
	assert.Equal(t, reason, refusal.ErrorReason)
	assert.Equal(t, hash, refusal.Transaction)
	return refusal
}

func requireVerifyRefusal(t *testing.T, err error, reason string) *x402.VerifyError {
	t.Helper()
	refusal, ok := errors.AsType[*x402.VerifyError](err)
	require.True(t, ok, "want *x402.VerifyError, got %v", err)
	assert.Equal(t, reason, refusal.InvalidReason)
	return refusal
}

// TestVerify_AHoldTheRealmWouldPlaceIsValid simulates the authorization and
// accepts it on the realm's own word.
func TestVerify_AHoldTheRealmWouldPlaceIsValid(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()

	res, err := verify(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	require.NoError(t, err)
	assert.True(t, res.IsValid)
	assert.Equal(t, payer(), res.Payer)
	assert.Equal(t, 1, n.simulates)
	assert.Zero(t, n.broadcasts, "verify writes nothing to the chain")
}

// TestVerify_MapsTheRealmsAnswer reads a refusal the escrow realm answered
// with, as a returned string rather than a panic, into the scheme's
// vocabulary. A realm that refuses without aborting records the refusal on
// chain when delivered, so its answer is the only signal the call failed.
func TestVerify_MapsTheRealmsAnswer(t *testing.T) {
	cases := map[string]struct {
		result string
		reason string
		extra  map[string]any
	}{
		"payment id already used": {
			result: "already_settled",
			reason: authcapture.ReasonPaymentAlreadyCollected,
		},
		"approval required": {
			result: "needs_approval:7.pay-1.3",
			reason: authcapture.ReasonApprovalRequired,
		},
		"any other refusal": {
			result: "budget_exceeded",
			reason: authcapture.ReasonAuthorizeRefused,
			extra:  map[string]any{"escrowReason": "budget_exceeded"},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			deadline := captureDeadline()
			n := &node{simulated: realmResult(c.result)}

			_, err := verify(newFacilitator(n, authcapture.Config{ApprovalURL: "https://bridge.example"}), requirements(deadline), signedTx(t, deadline, nil))

			refusal := requireVerifyRefusal(t, err, c.reason)
			assert.Equal(t, payer(), refusal.Payer, "the signature verified, so the refusal names the payer")
			assert.Equal(t, c.extra, extraOf(t, err))
			assert.Zero(t, n.broadcasts)
		})
	}
}

// TestParseResult reads what an escrow realm's Authorize returned, as gno
// renders one string return value, and nothing else.
func TestParseResult(t *testing.T) {
	cases := map[string]struct {
		data    string
		outcome authcapture.Outcome
		value   string
	}{
		"hold":            {`("ok:7/pay-1" string)` + "\n\n", authcapture.OutcomeHeld, "7/pay-1"},
		"hold, no sep":    {`("ok:7/pay-1" string)`, authcapture.OutcomeHeld, "7/pay-1"},
		"approval":        {`("needs_approval:7.pay-1.3" string)` + "\n\n", authcapture.OutcomeNeedsApproval, "7.pay-1.3"},
		"duplicate":       {`("already_settled" string)` + "\n\n", authcapture.OutcomeAlreadySettled, ""},
		"other refusal":   {`("payee_not_allowed" string)` + "\n\n", authcapture.OutcomeRefused, "payee_not_allowed"},
		"empty hold":      {`("ok:" string)`, authcapture.OutcomeUnrecognized, ""},
		"empty task":      {`("needs_approval:" string)`, authcapture.OutcomeUnrecognized, ""},
		"empty string":    {`("" string)`, authcapture.OutcomeUnrecognized, ""},
		"not a string":    {`(5 int)`, authcapture.OutcomeUnrecognized, ""},
		"two values":      {`("ok:7/p" string)` + "\n" + `("x" string)`, authcapture.OutcomeUnrecognized, ""},
		"nothing":         {"", authcapture.OutcomeUnrecognized, ""},
		"bad quoting":     {`("ok:7/p string)`, authcapture.OutcomeUnrecognized, ""},
		"reason w/ space": {`("bad thing" string)`, authcapture.OutcomeUnrecognized, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			outcome, value := authcapture.ParseResult([]byte(c.data))
			assert.Equal(t, c.outcome, outcome)
			assert.Equal(t, c.value, value)
		})
	}
}

// TestVerify_AnUnrecognizedAnswerIsRefused refuses a payment whose realm did
// not answer in the escrow surface: whatever it did, it placed no hold this
// facilitator can name.
func TestVerify_AnUnrecognizedAnswerIsRefused(t *testing.T) {
	deadline := captureDeadline()
	n := &node{simulated: []byte("(5 int)\n\n")}

	_, err := verify(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireVerifyRefusal(t, err, authcapture.ReasonUnrecognizedResult)
}

// TestVerify_AbortedSimulationIsRefused and an unreachable node are told apart
// as everywhere else: only the chain's own answer is a verdict.
func TestVerify_AbortedSimulationIsRefused(t *testing.T) {
	deadline := captureDeadline()

	_, err := verify(newFacilitator(&node{simErr: abci.StringError("panic: deadline")}, authcapture.Config{}),
		requirements(deadline), signedTx(t, deadline, nil))
	requireVerifyRefusal(t, err, authcapture.ReasonSimulationFailed)

	_, err = verify(newFacilitator(&node{simErr: errors.New("connection refused")}, authcapture.Config{}),
		requirements(deadline), signedTx(t, deadline, nil))
	_, ok := errors.AsType[*gnotx.NoVerdictError](err)
	assert.True(t, ok, "want *NoVerdictError, got %v", err)
}

// TestVerify_ChecksTheSignatureAgainstTheAccount refuses a forged signature
// before simulating: gno's ante skips signature verification under simulate.
func TestVerify_ChecksTheSignatureAgainstTheAccount(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()

	_, err := verify(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, func(tx *std.Tx) {
		tx.Signatures[0].Signature[0] ^= 0xff
	}))

	requireVerifyRefusal(t, err, authcapture.ReasonSignatureInvalid)
	assert.Zero(t, n.simulates)
}

// TestSettle_PlacesTheHold broadcasts the authorization and answers with the
// hold the realm placed, read from the delivered call's own result.
func TestSettle_PlacesTheHold(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()
	txB64 := signedTx(t, deadline, nil)

	res, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), txB64)

	require.NoError(t, err)
	assert.True(t, res.Success)
	assert.Equal(t, "abc123", res.Transaction)
	assert.Equal(t, payer(), res.Payer)
	assert.Equal(t, x402.Network("gno:"+chainID), res.Network)
	assert.Equal(t, map[string]any{"holdId": holdID}, res.Extra)
	assert.Equal(t, 1, n.broadcasts)
	assert.Equal(t, txB64, encodeBytes(n.broadcasted), "the payer's bytes are relayed verbatim")
}

// TestSettle_RefusesADuplicatePaymentIDWithoutBroadcasting refuses a fresh
// transaction for a payment id the realm already holds: simulation says so,
// and nothing is broadcast, so the payer pays no fee for it.
func TestSettle_RefusesADuplicatePaymentIDWithoutBroadcasting(t *testing.T) {
	deadline := captureDeadline()
	n := &node{simulated: realmResult("already_settled"), hash: "abc123"}

	_, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireSettleRefusal(t, err, authcapture.ReasonPaymentAlreadyCollected, "")
	assert.Zero(t, n.broadcasts)
}

// TestSettle_ReportsADuplicateTheBlockFound answers for a payment whose id
// another transaction took between simulation and delivery: the realm refused
// it in the block, the payer paid the fee, so the hash is reported.
func TestSettle_ReportsADuplicateTheBlockFound(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()
	n.delivered = realmResult("already_settled")

	_, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireSettleRefusal(t, err, authcapture.ReasonPaymentAlreadyCollected, "abc123")
}

// TestSettle_RecordsAnApprovalRequest broadcasts an authorization the realm
// answers needs_approval for: the request exists only once a block records it,
// and the approver acts on that record. The answer names the task and where it
// is approved, so the payer can retry with a fresh authorization afterwards.
func TestSettle_RecordsAnApprovalRequest(t *testing.T) {
	deadline := captureDeadline()
	approval := realmResult("needs_approval:7.pay-1.4")
	n := &node{simulated: realmResult("needs_approval:7.pay-1.3"), hash: "abc123", delivered: approval}

	_, err := settle(newFacilitator(n, authcapture.Config{ApprovalURL: "https://bridge.example/"}), requirements(deadline), signedTx(t, deadline, nil))

	refusal := requireSettleRefusal(t, err, authcapture.ReasonApprovalRequired, "abc123")
	assert.Equal(t, payer(), refusal.Payer)
	assert.Equal(t, 1, n.broadcasts)
	assert.Equal(t, map[string]any{
		"approvalTask": "7.pay-1.4",
		"approvalUrl":  "https://bridge.example/a/7/7.pay-1.4",
	}, extraOf(t, err), "the task is the delivered one, not the simulated one")
}

// TestSettle_ApprovalWithoutAnApprovalURL names the task alone when the
// facilitator was given nowhere to send the approver.
func TestSettle_ApprovalWithoutAnApprovalURL(t *testing.T) {
	deadline := captureDeadline()
	approval := realmResult("needs_approval:7.pay-1.3")
	n := &node{simulated: approval, hash: "abc123", delivered: approval}

	_, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireSettleRefusal(t, err, authcapture.ReasonApprovalRequired, "abc123")
	assert.Equal(t, map[string]any{"approvalTask": "7.pay-1.3"}, extraOf(t, err))
}

// TestSettle_OtherRefusalsAreNotBroadcast refuses what the realm would refuse
// without recording anything a block must hold.
func TestSettle_OtherRefusalsAreNotBroadcast(t *testing.T) {
	deadline := captureDeadline()
	n := &node{simulated: realmResult("budget_exceeded"), hash: "abc123"}

	_, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireSettleRefusal(t, err, authcapture.ReasonAuthorizeRefused, "")
	assert.Equal(t, map[string]any{"escrowReason": "budget_exceeded"}, extraOf(t, err))
	assert.Zero(t, n.broadcasts)
}

// TestSettle_ReportsAnAbortedDelivery carries the hash of a delivery the VM
// aborted: the payer paid its fee.
func TestSettle_ReportsAnAbortedDelivery(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()
	n.delivery = func(context.Context) ([]byte, error) { return nil, abci.StringError("panic") }

	_, err := settle(newFacilitator(n, authcapture.Config{}), requirements(deadline), signedTx(t, deadline, nil))

	requireSettleRefusal(t, err, authcapture.ReasonBroadcastFailed, "abc123")
}

// TestSettle_PendingIsReconciled answers settlement_pending for a hold no block
// was seen placing, then answers the next settle of it from the chain rather
// than broadcasting it again.
func TestSettle_PendingIsReconciled(t *testing.T) {
	deadline := captureDeadline()
	n := okNode()
	n.delivery = func(context.Context) ([]byte, error) { return nil, errors.New("not found") }
	f := newFacilitator(n, authcapture.Config{})
	req, txB64 := requirements(deadline), signedTx(t, deadline, nil)

	_, err := settle(f, req, txB64)
	requireSettleRefusal(t, err, x402.ErrSettlementPending, "abc123")

	n.delivery = nil
	res, err := settle(f, req, txB64)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"holdId": holdID}, res.Extra)
	assert.Equal(t, 1, n.broadcasts, "a pending payment is looked up, not broadcast again")
}

// TestSettle_RefusesACopy settles a payment once per process.
func TestSettle_RefusesACopy(t *testing.T) {
	deadline := captureDeadline()
	f := newFacilitator(okNode(), authcapture.Config{})
	req, txB64 := requirements(deadline), signedTx(t, deadline, nil)

	_, err := settle(f, req, txB64)
	require.NoError(t, err)
	_, err = settle(f, req, txB64)
	requireSettleRefusal(t, err, authcapture.ReasonDuplicateSettlement, "abc123")
}

// TestSettle_StaticRefusalTouchesNothing refuses a lifecycle payload at settle
// too, before claiming or reading anything.
func TestSettle_StaticRefusalTouchesNothing(t *testing.T) {
	deadline := captureDeadline()
	req := requirements(deadline)
	payload := paymentPayload(req, signedTx(t, deadline, nil))
	payload.Payload["type"] = "void"
	n := okNode()

	_, err := newFacilitator(n, authcapture.Config{}).Settle(t.Context(), payload, req, nil)

	requireSettleRefusal(t, err, authcapture.ReasonLifecycleNotRelayed, "")
	assert.Zero(t, n.accountReads)
}
