package authcapture_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/crypto/ed25519"
	"github.com/gnolang/gno/tm2/pkg/crypto/multisig"
	"github.com/gnolang/gno/tm2/pkg/sdk/bank"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator/authcapture"
)

var (
	envelopeLevelReasons = []string{
		authcapture.ReasonInvalidPayload,
		authcapture.ReasonInvalidVersion,
		authcapture.ReasonUnsupportedScheme,
		authcapture.ReasonInvalidNetwork,
		authcapture.ReasonInvalidRequirements,
		authcapture.ReasonDuplicateSettlement,
	}
	schemeLevelReasons = []string{
		authcapture.ReasonMalformedTransaction,
		authcapture.ReasonUnexpectedMessage,
		authcapture.ReasonSignatureCount,
		authcapture.ReasonOperatorNotAdmitted,
		authcapture.ReasonOperatorMismatch,
		authcapture.ReasonFunctionMismatch,
		authcapture.ReasonArgumentsMalformed,
		authcapture.ReasonUnsupportedOperatorType,
		authcapture.ReasonUnsupportedPaymentFlow,
		authcapture.ReasonUnsupportedAssetTransferMethod,
		authcapture.ReasonExtra,
		authcapture.ReasonRecipientMismatch,
		authcapture.ReasonAmountMismatch,
		authcapture.ReasonPaymentIDMismatch,
		authcapture.ReasonDeadlineMismatch,
		authcapture.ReasonRefMismatch,
		authcapture.ReasonDeadlineExpired,
		authcapture.ReasonDeadlineOutOfRange,
		authcapture.ReasonSendNotEmpty,
		authcapture.ReasonMaxDepositOutOfRange,
		authcapture.ReasonLifecycleNotRelayed,
		authcapture.ReasonPayloadType,
		authcapture.ReasonSignatureInvalid,
		authcapture.ReasonSequenceMismatch,
		authcapture.ReasonSimulationFailed,
		authcapture.ReasonBroadcastFailed,
		authcapture.ReasonPaymentAlreadyCollected,
		authcapture.ReasonAuthorizeRefused,
		authcapture.ReasonUnrecognizedResult,
		authcapture.ReasonApprovalRequired,
	}
)

// TestReasonVocabulary pins the shape of the scheme's reason vocabulary.
// Scheme-level codes carry invalid_auth_capture_<caip2-namespace>_, as the EVM
// binding's invalid_auth_capture_evm_ codes do; envelope and settlement codes
// are the ones every gno scheme shares and carry no scheme prefix.
func TestReasonVocabulary(t *testing.T) {
	for _, reason := range schemeLevelReasons {
		assert.True(t, strings.HasPrefix(reason, "invalid_auth_capture_gno_"), reason)
	}
	for _, reason := range envelopeLevelReasons {
		assert.False(t, strings.HasPrefix(reason, "invalid_auth_capture_"), reason)
	}
	seen := make(map[string]bool)
	for _, reason := range slices.Concat(schemeLevelReasons, envelopeLevelReasons) {
		require.NotEmpty(t, reason)
		assert.False(t, seen[reason], "two conditions must not report the same reason: %q", reason)
		seen[reason] = true
	}
}

// staticReject is a payment refused before the chain is read.
type staticReject struct {
	req    func(deadline int64) types.PaymentRequirements
	tx     func(t *testing.T, deadline int64) string
	reason string
}

func withMsg(mutate func(*vm.MsgCall)) func(t *testing.T, deadline int64) string {
	return func(t *testing.T, deadline int64) string {
		return resignedTx(t, deadline, func(tx *std.Tx) {
			call := tx.Msgs[0].(vm.MsgCall)
			mutate(&call)
			tx.Msgs[0] = call
		})
	}
}

func withArg(i int, value string) func(t *testing.T, deadline int64) string {
	return withMsg(func(call *vm.MsgCall) { call.Args[i] = value })
}

func withExtra(key string, value any) func(deadline int64) types.PaymentRequirements {
	return func(deadline int64) types.PaymentRequirements {
		req := requirements(deadline)
		if value == nil {
			delete(req.Extra, key)
		} else {
			req.Extra[key] = value
		}
		return req
	}
}

// TestVerify_StaticRejects refuses, without reading the chain, every payment
// the rules decidable offline refuse. The escrow realm runs whatever the payer
// signed, so a call to another realm or another function, or with arguments
// other than the requirements', is what this facilitator must never relay.
func TestVerify_StaticRejects(t *testing.T) {
	sig := func(t *testing.T, deadline int64, mutate func(*std.Tx)) string { return signedTx(t, deadline, mutate) }
	cases := map[string]staticReject{
		"realm not allowlisted": {
			req:    withExtra("escrowRealm", "gno.land/r/evil/escrow"),
			tx:     withMsg(func(c *vm.MsgCall) { c.PkgPath = "gno.land/r/evil/escrow" }),
			reason: authcapture.ReasonOperatorNotAdmitted,
		},
		"call to another realm than the offer's": {
			tx:     withMsg(func(c *vm.MsgCall) { c.PkgPath = "gno.land/r/evil/escrow" }),
			reason: authcapture.ReasonOperatorMismatch,
		},
		"call to another function": {
			tx:     withMsg(func(c *vm.MsgCall) { c.Func = "Capture" }),
			reason: authcapture.ReasonFunctionMismatch,
		},
		"too few arguments": {
			tx:     withMsg(func(c *vm.MsgCall) { c.Args = c.Args[:5] }),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"too many arguments": {
			tx:     withMsg(func(c *vm.MsgCall) { c.Args = append(c.Args, "x") }),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"grant not a uint64": {
			tx:     withArg(0, "-7"),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"grant in another base": {
			tx:     withArg(0, "0x7"),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"grant overflows uint64": {
			tx:     withArg(0, "18446744073709551616"),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"payee mismatch": {
			tx:     withArg(1, "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5"),
			reason: authcapture.ReasonRecipientMismatch,
		},
		"amount mismatch": {
			tx:     withArg(2, "250001"),
			reason: authcapture.ReasonAmountMismatch,
		},
		"amount not canonical": {
			tx:     withArg(2, "+250000"),
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"payment id mismatch": {
			tx:     withArg(3, "pay-2"),
			reason: authcapture.ReasonPaymentIDMismatch,
		},
		"deadline mismatch": {
			tx:     func(t *testing.T, d int64) string { return withArg(4, strconv.FormatInt(d+1, 10))(t, d) },
			reason: authcapture.ReasonDeadlineMismatch,
		},
		"deadline not canonical": {
			tx:     func(t *testing.T, d int64) string { return withArg(4, "0"+strconv.FormatInt(d, 10))(t, d) },
			reason: authcapture.ReasonArgumentsMalformed,
		},
		"ref mismatch": {
			tx:     withArg(5, "ref-2"),
			reason: authcapture.ReasonRefMismatch,
		},
		"ref set where the offer binds none": {
			req:    withExtra("ref", nil),
			reason: authcapture.ReasonRefMismatch,
		},
		"ref not a string": {
			req:    withExtra("ref", 5.0),
			reason: authcapture.ReasonExtra,
		},
		"send not empty": {
			tx:     withMsg(func(c *vm.MsgCall) { c.Send = std.MustParseCoins(price + "ugnot") }),
			reason: authcapture.ReasonSendNotEmpty,
		},
		"max deposit unbounded": {
			tx:     withMsg(func(c *vm.MsgCall) { c.MaxDeposit = nil }),
			reason: authcapture.ReasonMaxDepositOutOfRange,
		},
		"max deposit over the cap": {
			tx:     withMsg(func(c *vm.MsgCall) { c.MaxDeposit = std.MustParseCoins("1000001ugnot") }),
			reason: authcapture.ReasonMaxDepositOutOfRange,
		},
		"max deposit in another denom": {
			tx:     withMsg(func(c *vm.MsgCall) { c.MaxDeposit = std.MustParseCoins("10foo") }),
			reason: authcapture.ReasonMaxDepositOutOfRange,
		},
		"two messages": {
			tx: func(t *testing.T, d int64) string {
				return resignedTx(t, d, func(tx *std.Tx) { tx.Msgs = append(tx.Msgs, tx.Msgs[0]) })
			},
			reason: authcapture.ReasonUnexpectedMessage,
		},
		"a bank send": {
			tx: func(t *testing.T, d int64) string {
				return resignedTx(t, d, func(tx *std.Tx) {
					tx.Msgs[0] = bank.MsgSend{
						FromAddress: payerKey().PubKey().Address(),
						ToAddress:   crypto.MustAddressFromString(payTo),
						Amount:      std.MustParseCoins(price + "ugnot"),
					}
				})
			},
			reason: authcapture.ReasonUnexpectedMessage,
		},
		"no signature": {
			tx:     func(t *testing.T, d int64) string { return sig(t, d, func(tx *std.Tx) { tx.Signatures = nil }) },
			reason: authcapture.ReasonSignatureCount,
		},
		"two signatures": {
			tx: func(t *testing.T, d int64) string {
				return sig(t, d, func(tx *std.Tx) { tx.Signatures = append(tx.Signatures, tx.Signatures[0]) })
			},
			reason: authcapture.ReasonSignatureCount,
		},
		"multisig key": {
			tx: func(t *testing.T, d int64) string {
				keys := []crypto.PubKey{ed25519.GenPrivKey().PubKey(), ed25519.GenPrivKey().PubKey()}
				return sig(t, d, func(tx *std.Tx) { tx.Signatures[0].PubKey = multisig.NewPubKeyMultisigThreshold(1, keys) })
			},
			reason: authcapture.ReasonSignatureCount,
		},
		"undecodable transaction": {
			tx:     func(*testing.T, int64) string { return "bm90IGEgdHJhbnNhY3Rpb24=" },
			reason: authcapture.ReasonMalformedTransaction,
		},
		"empty transaction": {
			tx:     func(*testing.T, int64) string { return "" },
			reason: authcapture.ReasonMalformedTransaction,
		},
		"another network": {
			req: func(d int64) types.PaymentRequirements {
				req := requirements(d)
				req.Network = "gno:other"
				return req
			},
			reason: authcapture.ReasonInvalidNetwork,
		},
		"another asset": {
			req: func(d int64) types.PaymentRequirements {
				req := requirements(d)
				req.Asset = "foo"
				return req
			},
			reason: authcapture.ReasonInvalidRequirements,
		},
		"delegated operator": {
			req:    withExtra("operatorType", "delegated"),
			reason: authcapture.ReasonUnsupportedOperatorType,
		},
		"operator type absent, which reads as delegated": {
			req:    withExtra("operatorType", nil),
			reason: authcapture.ReasonUnsupportedOperatorType,
		},
		"synchronous capture": {
			req:    withExtra("captureMode", "sync"),
			reason: authcapture.ReasonExtra,
		},
		"authorization flow": {
			req:    withExtra("paymentFlow", "authorization"),
			reason: authcapture.ReasonUnsupportedPaymentFlow,
		},
		"bank send transfer method": {
			req:    withExtra("assetTransferMethod", "bank-send"),
			reason: authcapture.ReasonUnsupportedAssetTransferMethod,
		},
		"no payment id": {
			req:    withExtra("paymentId", nil),
			reason: authcapture.ReasonExtra,
		},
		"fractional deadline": {
			req:    withExtra("captureDeadline", 1.5),
			reason: authcapture.ReasonExtra,
		},
		"no escrow realm": {
			req:    withExtra("escrowRealm", nil),
			reason: authcapture.ReasonExtra,
		},
		"escrow realm not a string": {
			req:    withExtra("escrowRealm", 5.0),
			reason: authcapture.ReasonExtra,
		},
		"no capture mode": {
			req:    withExtra("captureMode", nil),
			reason: authcapture.ReasonExtra,
		},
		"no capture deadline": {
			req:    withExtra("captureDeadline", nil),
			reason: authcapture.ReasonExtra,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			deadline := captureDeadline()
			req := requirements(deadline)
			if c.req != nil {
				req = c.req(deadline)
			}
			txB64 := signedTx(t, deadline, nil)
			if c.tx != nil {
				txB64 = c.tx(t, deadline)
			}
			n := okNode()

			_, err := verify(newFacilitator(n, authcapture.Config{}), req, txB64)

			refusal, ok := errors.AsType[*x402.VerifyError](err)
			require.True(t, ok, "want *x402.VerifyError, got %v", err)
			assert.Equal(t, c.reason, refusal.InvalidReason)
			assert.Empty(t, refusal.Payer, "a payment refused before its signature verified names no payer")
			assert.Zero(t, n.accountReads, "a static refusal reads nothing from the chain")
			assert.Zero(t, n.simulates)
		})
	}
}

// TestVerify_DeadlineOutsideTheHoldWindow refuses a hold the escrow could not
// place: one already expired, or one longer than the window, which an escrow
// that bounds how long it keeps a payer's funds refuses.
func TestVerify_DeadlineOutsideTheHoldWindow(t *testing.T) {
	cases := map[string]struct {
		deadline int64
		reason   string
	}{
		"past":           {time.Now().Add(-time.Minute).Unix(), authcapture.ReasonDeadlineExpired},
		"now, not after": {time.Now().Unix(), authcapture.ReasonDeadlineExpired},
		"beyond 24h":     {time.Now().Add(25 * time.Hour).Unix(), authcapture.ReasonDeadlineOutOfRange},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			n := okNode()
			_, err := verify(newFacilitator(n, authcapture.Config{}), requirements(c.deadline), signedTx(t, c.deadline, nil))

			refusal, ok := errors.AsType[*x402.VerifyError](err)
			require.True(t, ok, "want *x402.VerifyError, got %v", err)
			assert.Equal(t, c.reason, refusal.InvalidReason)
			assert.Zero(t, n.accountReads)
		})
	}
}

// TestVerify_HoldWindowIsConfigurable admits a deadline past 24 hours when the
// facilitator is configured for a longer window.
func TestVerify_HoldWindowIsConfigurable(t *testing.T) {
	deadline := time.Now().Add(25 * time.Hour).Unix()
	f := newFacilitator(okNode(), authcapture.Config{MaxHoldWindow: 48 * time.Hour})

	res, err := verify(f, requirements(deadline), signedTx(t, deadline, nil))

	require.NoError(t, err)
	assert.True(t, res.IsValid)
}

// TestVerify_AnIntegerDeadlineIsAccepted admits requirements built in Go rather
// than decoded from JSON, whose deadline is an integer.
func TestVerify_AnIntegerDeadlineIsAccepted(t *testing.T) {
	deadline := captureDeadline()
	req := requirements(deadline)
	req.Extra["captureDeadline"] = deadline

	res, err := verify(newFacilitator(okNode(), authcapture.Config{}), req, signedTx(t, deadline, nil))

	require.NoError(t, err)
	assert.True(t, res.IsValid)
}

// TestVerify_RefusesALifecyclePayload refuses a capture, void or refund payload:
// under operatorType "custom" the facilitator relays only the authorization,
// and the escrow realm runs the rest out of band.
func TestVerify_RefusesALifecyclePayload(t *testing.T) {
	for _, op := range []string{"capture", "void", "refund"} {
		t.Run(op, func(t *testing.T) {
			deadline := captureDeadline()
			req := requirements(deadline)
			payload := paymentPayload(req, signedTx(t, deadline, nil))
			payload.Payload["type"] = op
			n := okNode()

			_, err := newFacilitator(n, authcapture.Config{}).Verify(t.Context(), payload, req, nil)

			refusal, ok := errors.AsType[*x402.VerifyError](err)
			require.True(t, ok, "want *x402.VerifyError, got %v", err)
			assert.Equal(t, authcapture.ReasonLifecycleNotRelayed, refusal.InvalidReason)
			assert.Zero(t, n.accountReads)
		})
	}
}

// TestVerify_PayloadTypeAuthorizeIsTheCollect admits a payload naming the
// operation it is, and refuses one naming an operation this flow has none of.
func TestVerify_PayloadTypeAuthorizeIsTheCollect(t *testing.T) {
	deadline := captureDeadline()
	req := requirements(deadline)
	f := newFacilitator(okNode(), authcapture.Config{})

	payload := paymentPayload(req, signedTx(t, deadline, nil))
	payload.Payload["type"] = "authorize"
	res, err := f.Verify(t.Context(), payload, req, nil)
	require.NoError(t, err)
	assert.True(t, res.IsValid)

	payload.Payload["type"] = "charge"
	_, err = f.Verify(t.Context(), payload, req, nil)
	refusal, ok := errors.AsType[*x402.VerifyError](err)
	require.True(t, ok, "want *x402.VerifyError, got %v", err)
	assert.Equal(t, authcapture.ReasonPayloadType, refusal.InvalidReason)
}

// TestValidEscrowRealm admits a realm path and nothing else: the allowlist is
// what the payment's MsgCall is compared against.
func TestValidEscrowRealm(t *testing.T) {
	require.NoError(t, authcapture.ValidEscrowRealm(realm))
	for _, bad := range []string{"", "gno.land/p/x402/escrow", "escrow", "gno.land/r/x402/escrow/"} {
		assert.Error(t, authcapture.ValidEscrowRealm(bad), bad)
	}
}

// TestGetExtra_ListsTheAdmittedOperators publishes the allowlist the way the
// EVM binding's /supported does: each admitted escrow as a "custom" operator.
func TestGetExtra_ListsTheAdmittedOperators(t *testing.T) {
	f := authcapture.NewFacilitator(okNode(), chainID, authcapture.Config{EscrowRealms: []string{realm, "gno.land/r/b/escrow"}})

	assert.Equal(t, map[string]any{"operators": []map[string]any{
		{"address": realm, "operatorType": "custom"},
		{"address": "gno.land/r/b/escrow", "operatorType": "custom"},
	}}, f.GetExtra(x402.Network("gno:"+chainID)))
	assert.Equal(t, "auth-capture", f.Scheme())
	assert.Equal(t, "gno:*", f.CaipFamily())
	assert.Empty(t, f.GetSigners(x402.Network("gno:"+chainID)))
}
