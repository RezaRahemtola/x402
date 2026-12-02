// Package authcapture is the facilitator half of gno's "auth-capture" x402
// mechanism, in the shape the EVM binding calls operatorType "custom": the
// facilitator relays only the collect, and the rest of the payment's lifecycle
// runs in the operator out of band. Register it beside exact on upstream's
// facilitator engine:
//
//	x402.Newx402Facilitator().Register([]x402.Network{"gno:onyx-1"},
//		authcapture.NewFacilitator(node, "onyx-1", authcapture.Config{EscrowRealms: realms}))
//
// The operator is an escrow realm the facilitator's allowlist admits. A
// payment's payload is a signed, unbroadcast MsgCall to its
// Authorize(gid, payee, amount, paymentID, deadline, ref), which holds amount
// for payee out of what the payer deposited in the realm and returns
// "ok:<holdId>", "needs_approval:<task>" or a reason code. The payee captures
// or voids the hold in the realm, and the payer reclaims it once the deadline
// passes; none of that goes through the facilitator.
//
// It holds no key and relays the payer's bytes verbatim, as exact does. The
// realm's refusals are returned strings, not aborts, so a refused Authorize
// is a successful transaction: the call's result, simulated and then
// delivered, is what says whether a hold was placed.
package authcapture

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	bfttypes "github.com/gnolang/gno/tm2/pkg/bft/types"
	"github.com/gnolang/gno/tm2/pkg/std"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/internal/gnotx"
)

const (
	schemeAuthCapture = "auth-capture"
	caipFamily        = "gno:*"
)

// Defaults for the Config fields left zero.
const (
	// DefaultMaxDeposit caps a payment's MaxDeposit, in ugnot: 10 KB of realm
	// state at gno's default storage price, well above what a hold stores.
	DefaultMaxDeposit = 1_000_000

	// DefaultMaxHoldWindow is the furthest ahead a capture deadline may be.
	DefaultMaxHoldWindow = 24 * time.Hour
)

// Node is the chain access the facilitator needs. It is exact's, with the
// realm call's result returned from simulation and from delivery: an escrow
// realm refuses by returning a reason, which only the result carries.
type Node interface {
	gnotx.AccountReader

	// SimulateCall simulates tx and returns the call's result. Its error is
	// the chain's abci.Error for a delivery the chain refused.
	SimulateCall(tx *std.Tx) (result []byte, err error)

	// Broadcast submits the payer's bytes; see gnotx.Node.
	Broadcast(tx []byte) (hash string, err error)

	// AwaitResult waits until a block holds the transaction hash names, or ctx
	// ends, and returns the call's result. Its error is the chain's abci.Error
	// for a delivery the VM aborted; any other error means no block was seen
	// holding it.
	AwaitResult(ctx context.Context, hash string) (result []byte, err error)
}

// Config is what a facilitator relays for.
type Config struct {
	// EscrowRealms is the allowlist: the realm paths a payment may call. A
	// payment naming any other is refused before the chain is read.
	EscrowRealms []string

	// ApprovalURL, when set, is the origin an approver opens a request at:
	// approval-required answers name <ApprovalURL>/a/<gid>/<task>.
	ApprovalURL string

	// MaxDeposit caps a payment's MaxDeposit, in ugnot; zero means
	// DefaultMaxDeposit.
	MaxDeposit int64

	// MaxHoldWindow is the furthest ahead of now a capture deadline may be;
	// zero means DefaultMaxHoldWindow.
	MaxHoldWindow time.Duration
}

// Facilitator verifies and settles gno "auth-capture" authorizations for one
// chain.
type Facilitator struct {
	node        Node
	chainID     string
	cfg         Config
	settlements *gnotx.Settlements
}

var _ x402.SchemeNetworkFacilitator = (*Facilitator)(nil)

// NewFacilitator returns the mechanism for the chain whose id is chainID, the
// reference half of the network "gno:<chainID>". The chain id is expected to
// satisfy exact.ValidChainID and every escrow realm ValidEscrowRealm.
func NewFacilitator(node Node, chainID string, cfg Config) *Facilitator {
	if cfg.MaxDeposit == 0 {
		cfg.MaxDeposit = DefaultMaxDeposit
	}
	if cfg.MaxHoldWindow == 0 {
		cfg.MaxHoldWindow = DefaultMaxHoldWindow
	}
	return &Facilitator{node: node, chainID: chainID, cfg: cfg, settlements: gnotx.NewSettlements()}
}

// Scheme names the x402 payment scheme this implements.
func (f *Facilitator) Scheme() string { return schemeAuthCapture }

// CaipFamily is the CAIP-2 family the engine groups this facilitator's signers
// under.
func (f *Facilitator) CaipFamily() string { return caipFamily }

// GetExtra publishes the allowlist as /supported's extra.operators, each escrow
// realm admitted as a "custom" operator, as the EVM binding publishes its own.
func (f *Facilitator) GetExtra(x402.Network) map[string]interface{} {
	operators := make([]map[string]any, 0, len(f.cfg.EscrowRealms))
	for _, realm := range f.cfg.EscrowRealms {
		operators = append(operators, map[string]any{"address": realm, "operatorType": "custom"})
	}
	return map[string]any{"operators": operators}
}

// GetSigners is empty: the facilitator holds no key.
func (f *Facilitator) GetSigners(x402.Network) []string { return nil }

func (f *Facilitator) network() x402.Network { return x402.Network("gno:" + f.chainID) }

// Verify reports whether the authorization would place its hold, without
// writing to the chain. An authorization the realm would hold for approval is
// refused as ReasonApprovalRequired: only a settle records the request.
func (f *Facilitator) Verify(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, _ *x402.FacilitatorContext) (*x402.VerifyResponse, error) {
	check := f.check(ctx, payload, req)
	switch {
	case check.verdict == gnotx.NoVerdict:
		return nil, &gnotx.NoVerdictError{Payer: check.payer, Err: check.cause}
	case check.verdict == gnotx.PaymentRefused:
		return nil, withExtra(x402.NewVerifyError(check.reason, check.payer, causeText(check.cause)), check.extra)
	case check.outcome == OutcomeNeedsApproval:
		return nil, x402.NewVerifyError(ReasonApprovalRequired, check.payer,
			"the escrow realm requires approval; a settle records the request")
	}
	return &x402.VerifyResponse{IsValid: true, Payer: check.payer}, nil
}

// Settle checks the authorization again, broadcasts it and answers with what
// the delivered call returned: success carrying extra.holdId, or the realm's
// refusal carrying the hash whose fee the payer paid. Pending, duplicate and
// no-verdict answers are exact's; see exact.Facilitator.Settle.
//
// An authorization whose simulation the realm refuses is not broadcast, except
// needs_approval, whose request exists only once a block records it.
func (f *Facilitator) Settle(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements, _ *x402.FacilitatorContext) (*x402.SettleResponse, error) {
	offline := f.checkOffline(payload, req)
	if offline.verdict != gnotx.PaymentAccepted {
		return nil, f.settleRefusal(offline)
	}
	key := hex.EncodeToString(bfttypes.Tx(offline.raw).Hash())
	prior, ok := f.settlements.Claim(key, time.Now())
	if !ok {
		return nil, x402.NewSettleError(ReasonDuplicateSettlement, "", f.network(), prior.Hash,
			"this facilitator is settling or has settled this payment")
	}
	recorded := false
	defer func() {
		if !recorded {
			f.settlements.Release(key)
		}
	}()

	var res *x402.SettleResponse
	var err error
	if prior.State == gnotx.Pending {
		res, err = f.delivery(ctx, prior.Hash, prior.Payer, offline.grant)
	} else {
		res, err = f.settle(ctx, offline)
	}
	f.settlements.Record(key, res, err, time.Now())
	recorded = true
	return res, err
}

func (f *Facilitator) settleRefusal(check paymentCheck) error {
	if check.verdict == gnotx.NoVerdict {
		return &gnotx.NoVerdictError{Payer: check.payer, Err: check.cause}
	}
	return withExtra(x402.NewSettleError(check.reason, check.payer, f.network(), "", causeText(check.cause)), check.extra)
}

func (f *Facilitator) settle(ctx context.Context, offline paymentCheck) (*x402.SettleResponse, error) {
	check := f.checkOnChain(ctx, offline)
	if check.verdict != gnotx.PaymentAccepted {
		return nil, f.settleRefusal(check)
	}
	// A request that ended while the node was read has had its answer, or lost
	// its caller: broadcasting now would move funds behind a response with no
	// verdict.
	if err := ctx.Err(); err != nil {
		return nil, &gnotx.NoVerdictError{Payer: check.payer, Err: err}
	}
	hash, err := f.node.Broadcast(check.raw)
	if err != nil {
		if !gnotx.ChainRefused(err) {
			return nil, &gnotx.NoVerdictError{Payer: check.payer, Err: err}
		}
		return nil, x402.NewSettleError(ReasonBroadcastFailed, check.payer, f.network(), "", err.Error())
	}
	return f.delivery(ctx, hash, check.payer, check.grant)
}

// delivery waits for a block to execute the authorization the node admitted
// under hash, and answers with what the call returned.
func (f *Facilitator) delivery(ctx context.Context, hash, payer, grant string) (*x402.SettleResponse, error) {
	ctx, cancel := context.WithDeadline(ctx, gnotx.DeliveryDeadline(ctx, time.Now()))
	defer cancel()

	result, err := f.node.AwaitResult(ctx, hash)
	switch {
	case gnotx.ChainRefused(err):
		return nil, x402.NewSettleError(ReasonBroadcastFailed, payer, f.network(), hash, err.Error())
	case err != nil:
		return nil, x402.NewSettleError(x402.ErrSettlementPending, payer, f.network(), hash, err.Error())
	}
	outcome, value := ParseResult(result)
	if outcome == OutcomeHeld {
		return &x402.SettleResponse{
			Success: true, Transaction: hash, Network: f.network(), Payer: payer,
			Extra: map[string]any{"holdId": value},
		}, nil
	}
	reason, extra := f.refusalOf(outcome, value, grant)
	return nil, withExtra(x402.NewSettleError(reason, payer, f.network(), hash, string(result)), extra)
}

// refusalOf names an outcome that placed no hold, and what the answer carrying
// it adds to the response.
func (f *Facilitator) refusalOf(outcome Outcome, value, grant string) (string, map[string]any) {
	switch outcome {
	case OutcomeNeedsApproval:
		extra := map[string]any{"approvalTask": value}
		if f.cfg.ApprovalURL != "" {
			extra["approvalUrl"] = strings.TrimRight(f.cfg.ApprovalURL, "/") +
				"/a/" + url.PathEscape(grant) + "/" + url.PathEscape(value)
		}
		return ReasonApprovalRequired, extra
	case OutcomeAlreadySettled:
		return ReasonPaymentAlreadyCollected, nil
	case OutcomeRefused:
		return ReasonAuthorizeRefused, map[string]any{"escrowReason": value}
	}
	return ReasonUnrecognizedResult, nil
}

// paymentCheck is what a check concluded about one authorization.
type paymentCheck struct {
	verdict gnotx.PaymentVerdict
	tx      *std.Tx
	raw     []byte
	payer   string
	grant   string
	outcome Outcome // accepted on-chain: OutcomeHeld or OutcomeNeedsApproval
	reason  string
	cause   error
	extra   map[string]any
}

func refusePayment(payer, reason string, cause error) paymentCheck {
	return paymentCheck{verdict: gnotx.PaymentRefused, payer: payer, reason: reason, cause: cause}
}

func (f *Facilitator) check(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements) paymentCheck {
	offline := f.checkOffline(payload, req)
	if offline.verdict != gnotx.PaymentAccepted {
		return offline
	}
	return f.checkOnChain(ctx, offline)
}

// checkOffline runs every rule decidable without the chain. The payer it
// reports is the call's caller, which no signature has confirmed yet, so a
// refusal names none.
func (f *Facilitator) checkOffline(payload types.PaymentPayload, req types.PaymentRequirements) paymentCheck {
	if x402.Network(req.Network) != f.network() {
		return refusePayment("", ReasonInvalidNetwork, nil)
	}
	t, reason, err := termsOf(req, f.cfg.EscrowRealms)
	if reason != "" {
		return refusePayment("", reason, err)
	}
	if !acceptsSameOffer(payload.Accepted, req) {
		return refusePayment("", ReasonInvalidPayload, nil)
	}
	if reason, err := collectOnly(payload.Payload); reason != "" {
		return refusePayment("", reason, err)
	}
	transaction, err := transactionOf(payload.Payload)
	if err != nil {
		return refusePayment("", ReasonMalformedTransaction, err)
	}
	raw, err := base64.StdEncoding.DecodeString(transaction)
	if err != nil {
		return refusePayment("", ReasonMalformedTransaction, err)
	}
	auth, reason := verifyStatic(raw, t, f.cfg.MaxDeposit)
	if reason != "" {
		return refusePayment("", reason, nil)
	}
	// The realm refuses a deadline outside its window by aborting, so a payment
	// it would refuse is refused here before it costs the node anything.
	now := time.Now().Unix()
	if t.deadline <= now {
		return refusePayment("", ReasonDeadlineExpired, fmt.Errorf("x402: capture deadline %d has passed", t.deadline))
	}
	if t.deadline-now > int64(f.cfg.MaxHoldWindow/time.Second) {
		return refusePayment("", ReasonDeadlineOutOfRange,
			fmt.Errorf("x402: capture deadline %d is more than %s ahead", t.deadline, f.cfg.MaxHoldWindow))
	}
	return paymentCheck{
		verdict: gnotx.PaymentAccepted, tx: auth.tx, raw: raw,
		payer: auth.call.Caller.String(), grant: auth.grant,
	}
}

// checkOnChain decides what only the chain can about an authorization
// checkOffline accepted: its signature and sequence against the signer's
// account, then what the realm answers when the call is simulated.
func (f *Facilitator) checkOnChain(ctx context.Context, offline paymentCheck) paymentCheck {
	payer := offline.payer
	switch verdict, reason, cause := verifyAccount(ctx, offline.tx, f.node, f.chainID); verdict {
	case gnotx.NoVerdict:
		return paymentCheck{verdict: gnotx.NoVerdict, payer: payer, cause: cause}
	case gnotx.PaymentRefused:
		if reason == ReasonSequenceMismatch {
			return refusePayment(payer, reason, cause)
		}
		return refusePayment("", reason, cause)
	}
	result, err := f.node.SimulateCall(offline.tx)
	if err != nil {
		if !gnotx.ChainRefused(err) {
			return paymentCheck{verdict: gnotx.NoVerdict, payer: payer, cause: err}
		}
		return refusePayment(payer, ReasonSimulationFailed, err)
	}
	outcome, value := ParseResult(result)
	if outcome == OutcomeHeld || outcome == OutcomeNeedsApproval {
		return paymentCheck{
			verdict: gnotx.PaymentAccepted, raw: offline.raw, payer: payer,
			grant: offline.grant, outcome: outcome,
		}
	}
	reason, extra := f.refusalOf(outcome, value, offline.grant)
	check := refusePayment(payer, reason, errors.New(string(result)))
	check.extra = extra
	return check
}

// verifyAccount is what the signer's on-chain account says about the
// authorization; see exact's verifyAccountChecks, which this mirrors under
// this scheme's reasons.
func verifyAccount(ctx context.Context, tx *std.Tx, reader gnotx.AccountReader, chainID string) (gnotx.PaymentVerdict, string, error) {
	signer, err := gnotx.TxSigner(tx)
	if err != nil {
		return gnotx.PaymentRefused, ReasonSignatureCount, err
	}
	acc, err := reader.SignerAccount(ctx, tx)
	if err != nil {
		if !gnotx.ChainRefused(err) {
			return gnotx.NoVerdict, "", err
		}
		return gnotx.PaymentRefused, ReasonSimulationFailed, err
	}
	switch gnotx.VerifySignature(tx, acc, signer, chainID) {
	case gnotx.SignatureFresh:
		return gnotx.PaymentAccepted, "", nil
	case gnotx.SignatureConsumed:
		return gnotx.PaymentRefused, ReasonSequenceMismatch, nil
	default:
		return gnotx.PaymentRefused, ReasonSignatureInvalid, nil
	}
}

// collectOnly refuses a payload naming an operation other than authorize,
// the collect of the escrow flow. Absent, it is authorize.
func collectOnly(payload map[string]any) (string, error) {
	v, ok := payload["type"]
	if !ok || v == "authorize" {
		return "", nil
	}
	switch v {
	case "capture", "void", "refund":
		return ReasonLifecycleNotRelayed, fmt.Errorf("x402: %v runs in the escrow realm, not through the facilitator", v)
	}
	return ReasonPayloadType, fmt.Errorf("x402: payload type %v, want \"authorize\"", v)
}

// transactionOf reads the payload's transaction, the base64 of the signed
// std.Tx. An absent one reads as empty, which no transaction decodes from.
func transactionOf(payload map[string]any) (string, error) {
	raw, ok := payload["transaction"]
	if !ok {
		return "", nil
	}
	transaction, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("x402: payload transaction is %T, want string", raw)
	}
	return transaction, nil
}

// acceptsSameOffer reports whether the payload's accepted object names the
// offer the requirements describe; see exact's acceptsSameOffer.
func acceptsSameOffer(accepted, required types.PaymentRequirements) bool {
	return accepted.Scheme == required.Scheme &&
		accepted.Network == required.Network &&
		accepted.PayTo == required.PayTo &&
		accepted.Amount == required.Amount &&
		accepted.Asset == required.Asset
}

func causeText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// extraError is a refusal that adds fields to the response carrying it: the
// facilitator's HTTP layer reads them through ResponseExtra.
type extraError struct {
	err   error
	extra map[string]any
}

func (e *extraError) Error() string                 { return e.err.Error() }
func (e *extraError) Unwrap() error                 { return e.err }
func (e *extraError) ResponseExtra() map[string]any { return e.extra }

func withExtra(err error, extra map[string]any) error {
	if extra == nil {
		return err
	}
	return &extraError{err: err, extra: extra}
}
