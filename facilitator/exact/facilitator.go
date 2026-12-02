// Package exact is the facilitator half of gno's "exact" x402 mechanism: an
// x402.SchemeNetworkFacilitator that verifies a payment and settles it on one gno
// chain. Register it on upstream's facilitator engine to serve gno:
//
//	x402.Newx402Facilitator().Register(
//		[]x402.Network{"gno:onyx-1"}, exact.NewFacilitator(node, "onyx-1"))
//
// It holds no key. A payment's payload is a fully signed, unbroadcast bank send;
// this verifies it offline and against the signer's on-chain account, then relays
// it. It can therefore move funds nowhere the payer did not already sign for.
package exact

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"time"

	bfttypes "github.com/gnolang/gno/tm2/pkg/bft/types"
	"github.com/gnolang/gno/tm2/pkg/std"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/internal/gnotx"
	"github.com/gnolang/x402/internal/scheme"
)

const schemeExact = "exact"

// caipFamily is the CAIP-2 namespace every gno network shares.
const caipFamily = "gno:*"

// AssetTransferMethod names how a gno payment moves value: a bank send the payer
// signs and the facilitator broadcasts.
const AssetTransferMethod = scheme.AssetTransferMethod

// MaxMemoBytes is the most bytes extra.memo may hold.
const MaxMemoBytes = scheme.MaxMemoBytes

// Node is the chain access the facilitator needs: the signer's account for
// signature and sequence checks, full-tx simulation for verify, broadcast and the
// delivery that follows for settle. Implemented by the gnoclient adapter
// NewGnoclientNode and by fakes in tests.
type Node = gnotx.Node

// NoVerdictError reports a payment the facilitator could not decide: the chain it
// checks against could not be read, the request ended before a broadcast, or the
// node never answered the broadcast. It carries no reason code, because nothing
// was established about the payment.
type NoVerdictError = gnotx.NoVerdictError

// Facilitator verifies and settles gno "exact" payments for one chain.
type Facilitator struct {
	node        Node
	chainID     string
	settlements *gnotx.Settlements
}

var _ x402.SchemeNetworkFacilitator = (*Facilitator)(nil)

// NewFacilitator returns the mechanism for the chain whose id is chainID, the
// reference half of the network "gno:<chainID>". The chain id is expected to
// satisfy ValidChainID.
func NewFacilitator(node Node, chainID string) *Facilitator {
	return &Facilitator{node: node, chainID: chainID, settlements: gnotx.NewSettlements()}
}

// Scheme names the x402 payment scheme this implements.
func (f *Facilitator) Scheme() string { return schemeExact }

// CaipFamily is the CAIP-2 family the engine groups this facilitator's signers
// under.
func (f *Facilitator) CaipFamily() string { return caipFamily }

// GetExtra is nil: a gno payment needs nothing beyond the requirements to build.
func (f *Facilitator) GetExtra(x402.Network) map[string]interface{} { return nil }

// GetSigners is empty: the facilitator holds no key, and the payer signs and pays
// the fee of the transaction it relays.
func (f *Facilitator) GetSigners(x402.Network) []string { return nil }

func (f *Facilitator) network() string { return "gno:" + f.chainID }

// Verify reports whether a payment would settle, without writing to the chain. A
// refusal is an *x402.VerifyError carrying the reason code; a payment the chain
// could not be read for is a *NoVerdictError.
func (f *Facilitator) Verify(ctx context.Context, payload types.PaymentPayload, requirements types.PaymentRequirements, _ *x402.FacilitatorContext) (*x402.VerifyResponse, error) {
	check := f.check(ctx, payload, requirements)
	switch check.verdict {
	case noVerdict:
		return nil, &gnotx.NoVerdictError{Payer: check.payer, Err: check.cause}
	case paymentRefused:
		return nil, x402.NewVerifyError(check.reason, check.payer, causeText(check.cause))
	}
	return &x402.VerifyResponse{IsValid: true, Payer: check.payer}, nil
}

// Settle verifies a payment again, broadcasts it, and waits for a block to
// execute it. A refusal is an *x402.SettleError carrying the reason code. A
// *NoVerdictError returned before the broadcast moved nothing; one from a
// broadcast the node never answered may still commit.
//
// A payment the node admitted and no block executed within gnotx.DeliveryWait is
// answered x402.ErrSettlementPending with its hash, since it may still commit.
// The next settle of it under the same terms asks the chain about that hash
// rather than checking the chain and broadcasting it again. A delivery the chain
// aborted charged the payer its fee, so its refusal carries the hash too.
//
// A payment is settled once per process. Once the rules decidable offline accept
// it, a copy presented while it settles, or within gnotx.SettlementTTL after a block
// executed it, is refused as ReasonDuplicateSettlement, carrying the hash a node
// admitted it under when one did.
func (f *Facilitator) Settle(ctx context.Context, payload types.PaymentPayload, requirements types.PaymentRequirements, _ *x402.FacilitatorContext) (*x402.SettleResponse, error) {
	offline := f.checkOffline(payload, requirements)
	if offline.verdict != paymentAccepted {
		return nil, f.settleRefusal(offline)
	}
	key := hex.EncodeToString(bfttypes.Tx(offline.raw).Hash())
	prior, ok := f.settlements.Claim(key, time.Now())
	if !ok {
		return nil, x402.NewSettleError(ReasonDuplicateSettlement, "", x402.Network(f.network()), prior.Hash,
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
		res, err = f.delivery(ctx, prior.Hash, prior.Payer)
	} else {
		res, err = f.settle(ctx, offline)
	}
	f.settlements.Record(key, res, err, time.Now())
	recorded = true
	return res, err
}

// settleRefusal answers a settle for a payment a check did not accept.
func (f *Facilitator) settleRefusal(check paymentCheck) error {
	if check.verdict == noVerdict {
		return &gnotx.NoVerdictError{Payer: check.payer, Err: check.cause}
	}
	return x402.NewSettleError(check.reason, check.payer, x402.Network(f.network()), "", causeText(check.cause))
}

// settle checks against the chain a payment checkOffline accepted, broadcasts it,
// and waits for its delivery.
func (f *Facilitator) settle(ctx context.Context, offline paymentCheck) (*x402.SettleResponse, error) {
	check := f.checkOnChain(ctx, offline)
	if check.verdict != paymentAccepted {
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
		// Only the chain's own abci.Error is a refusal. A broadcast the node never
		// answered may or may not have reached its mempool: neither refused nor
		// pending.
		if !gnotx.ChainRefused(err) {
			return nil, &gnotx.NoVerdictError{Payer: check.payer, Err: err}
		}
		return nil, x402.NewSettleError(ReasonBroadcastFailed, check.payer, x402.Network(f.network()), "", err.Error())
	}
	return f.delivery(ctx, hash, check.payer)
}

// delivery answers for the payment the node admitted under hash once a block
// has executed it, or has not within the wait.
func (f *Facilitator) delivery(ctx context.Context, hash, payer string) (*x402.SettleResponse, error) {
	return gnotx.Delivery(ctx, f.node, x402.Network(f.network()), hash, payer, ReasonBroadcastFailed)
}

func causeText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ValidChainID reports whether a chain id can be published as the reference half
// of this facilitator's network name, "gno:<chain-id>". It is checked where a
// chain id enters the process rather than per request, because it cannot change
// while the process runs.
func ValidChainID(chainID string) error { return scheme.ValidChainID(chainID) }

// paymentVerdict is what a check concluded about a payment.
type paymentVerdict = gnotx.PaymentVerdict

const (
	paymentAccepted = gnotx.PaymentAccepted
	paymentRefused  = gnotx.PaymentRefused
	noVerdict       = gnotx.NoVerdict
)

// paymentCheck is what a facilitator concluded about one payment: the verdict,
// the transaction's bytes when the payment is one to settle, the payer, the wire
// reason when it is refused, and the error behind a reason that covers several
// conditions or behind a failed read.
type paymentCheck struct {
	verdict paymentVerdict
	tx      *std.Tx
	raw     []byte
	payer   string
	reason  string
	cause   error
}

// refusePayment reports a payment this facilitator will not settle.
func refusePayment(payer, reason string, cause error) paymentCheck {
	return paymentCheck{verdict: paymentRefused, payer: payer, reason: reason, cause: cause}
}

// check runs the full verification (network match, static rules, the signer's
// account, simulate) and reports what it concluded. A refusal names the payer
// only once the signature verified: until then the sender is whatever the
// transaction's bytes claim.
func (f *Facilitator) check(ctx context.Context, payload types.PaymentPayload, req types.PaymentRequirements) paymentCheck {
	offline := f.checkOffline(payload, req)
	if offline.verdict != paymentAccepted {
		return offline
	}
	return f.checkOnChain(ctx, offline)
}

// checkOffline runs every rule decidable without the chain. A payment it accepts
// carries the decoded transaction, its bytes, and the payer the transaction
// claims, which no signature has confirmed yet.
//
// The engine dispatches by scheme and by registered network, so neither needs
// rechecking here, except that a registration under a wildcard pattern hands this
// chain's mechanism a payment for another gno chain.
func (f *Facilitator) checkOffline(payload types.PaymentPayload, req types.PaymentRequirements) paymentCheck {
	if req.Network != f.network() {
		return refusePayment("", ReasonInvalidNetwork, nil)
	}
	if err := unsupportedTerms(req.Extra); err != nil {
		return refusePayment("", ReasonInvalidRequirements, err)
	}
	if !acceptsSameOffer(payload.Accepted, req) {
		return refusePayment("", ReasonInvalidPayload, nil)
	}
	if err := unsupportedTerms(payload.Accepted.Extra); err != nil {
		return refusePayment("", ReasonInvalidPayload, err)
	}
	// VerifyStatic refuses an unusable memo too, but discards why. A non-string
	// memo and an over-cap one share one wire reason, so the cause is read here
	// to keep the rejection diagnosable.
	if _, err := memo(req.Extra); err != nil {
		return refusePayment("", ReasonInvalidRequirements, err)
	}
	transaction, err := transactionOf(payload.Payload)
	if err != nil {
		return refusePayment("", ReasonMalformedTransaction, err)
	}
	raw, err := base64.StdEncoding.DecodeString(transaction)
	if err != nil {
		return refusePayment("", ReasonMalformedTransaction, err)
	}
	tx, payer, reason := verifyStatic(req, raw)
	if reason != "" {
		return refusePayment("", reason, nil)
	}
	return paymentCheck{verdict: paymentAccepted, tx: tx, raw: raw, payer: payer}
}

// checkOnChain decides what only the chain can about a payment checkOffline
// accepted: its signature and sequence against the signer's account, then a
// simulation.
func (f *Facilitator) checkOnChain(ctx context.Context, offline paymentCheck) paymentCheck {
	tx, payer := offline.tx, offline.payer
	// The signer's account decides the signature and the sequence, and it decides
	// them before anything is simulated. Simulation cannot: gno's auth ante skips
	// signature verification under simulate, so a forged signature and a
	// superseded one both pass it and fail at settle. Answering off the account
	// read alone also keeps a payment that cannot settle from costing the node a
	// simulation, on an endpoint that asks the caller for no credential.
	switch verdict, reason, cause := verifyAccountChecks(ctx, tx, f.node, f.chainID); verdict {
	case noVerdict:
		return paymentCheck{verdict: noVerdict, payer: payer, cause: cause}
	case paymentRefused:
		// A signature over the consumed sequence verified, so the address it names
		// is the payer's; every other account refusal verified no signature.
		if reason == ReasonSequenceMismatch {
			return refusePayment(payer, reason, cause)
		}
		return refusePayment("", reason, cause)
	}
	if err := f.node.Simulate(tx); err != nil {
		// A simulation that never reached the node refuses nothing, so it is not
		// answered as a refused payment either.
		if !gnotx.ChainRefused(err) {
			return paymentCheck{verdict: noVerdict, payer: payer, cause: err}
		}
		return refusePayment(payer, ReasonSimulationFailed, err)
	}
	return paymentCheck{verdict: paymentAccepted, raw: offline.raw, payer: payer}
}

// unsupportedTerms refuses an extra naming a transfer method or a payment flow
// this mechanism does not implement. §6.1 reserves both keys, so a payment
// offered under either is not one this mechanism may settle. A key set to null
// names nothing, as upstream's SDKs read it.
func unsupportedTerms(extra map[string]any) error {
	if v := extra["assetTransferMethod"]; v != nil && v != AssetTransferMethod {
		return fmt.Errorf("x402: extra.assetTransferMethod is %v, want %q", v, AssetTransferMethod)
	}
	if v := extra["paymentFlow"]; v != nil && v != string(x402.PaymentFlowAuthorization) {
		return fmt.Errorf("x402: extra.paymentFlow is %v, want %q", v, x402.PaymentFlowAuthorization)
	}
	return nil
}

// transactionOf reads the scheme payload's transaction, the base64 of the signed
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

// memo returns extra.memo, the memo the requirements bind the payment's
// transaction to, and "" when they bind none. A memo that is present but not a
// string, or longer than MaxMemoBytes, is an error rather than an absent memo:
// reading either as "" would silently drop the binding and yield a payment the
// seller rejects. This is the single enforcement point for the cap.
func memo(extra map[string]any) (string, error) {
	v, ok := extra["memo"]
	if !ok {
		return "", nil
	}
	m, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("x402: extra.memo is %T, want string", v)
	}
	if len(m) > MaxMemoBytes {
		return "", fmt.Errorf("x402: extra.memo is %d bytes, exceeding the %d-byte maximum", len(m), MaxMemoBytes)
	}
	return m, nil
}

// verifyAccountChecks reports what the signer's on-chain account says about this
// payment. Simulation cannot answer it: gno's auth ante skips signature
// verification under simulate, so a forged signature and a superseded sequence
// both pass it and fail only at settle.
//
// An account read that failed reports no verdict rather than a refusal: nothing
// verified the signature, and answering "invalid" would blame the payment for the
// reader's own outage. An account the chain says does not exist is a refusal —
// the ante resolves the signer's account before it verifies anything, so such a
// transaction is one neither simulation nor delivery would accept, and it reports
// the code simulating would have reported. That code, and the signer-count one,
// cover more than one condition, so the cause is returned alongside: it is what
// an operator has to tell them apart. A refused signature carries none — the
// reason is the whole diagnosis.
func verifyAccountChecks(ctx context.Context, tx *std.Tx, reader gnotx.AccountReader, chainID string) (verdict paymentVerdict, reason string, cause error) {
	signer, err := gnotx.TxSigner(tx)
	if err != nil {
		return paymentRefused, ReasonSignatureCount, err
	}
	acc, err := reader.SignerAccount(ctx, tx)
	if err != nil {
		if !gnotx.ChainRefused(err) {
			return noVerdict, "", err
		}
		return paymentRefused, ReasonSimulationFailed, err
	}
	switch gnotx.VerifySignature(tx, acc, signer, chainID) {
	case gnotx.SignatureFresh:
		return paymentAccepted, "", nil
	case gnotx.SignatureConsumed:
		return paymentRefused, ReasonSequenceMismatch, nil
	default:
		return paymentRefused, ReasonSignatureInvalid, nil
	}
}

// acceptsSameOffer reports whether the payload's accepted object names the same
// offer as the requirements it answers. maxTimeoutSeconds is left out because it
// is advisory, and extra because either side may legitimately carry keys the
// other does not know; the five fields that identify the offer are all compared,
// which is what upstream's own matchers do.
//
// The scheme and the network are among them even though the requirements' copies
// were already dispatched on, because that says nothing about the payload's. A
// payload agreeing about the price while naming another scheme or another chain
// describes a different offer, and the mismatch has to be reported rather than
// read past.
//
// The signed transaction pins recipient, amount and chain-id, so a disagreement
// here cannot redirect funds — it means the client and the resource server
// understood the offer differently, which must be reported rather than silently
// resolved in the server's favor.
func acceptsSameOffer(accepted, required types.PaymentRequirements) bool {
	return accepted.Scheme == required.Scheme &&
		accepted.Network == required.Network &&
		accepted.PayTo == required.PayTo &&
		accepted.Amount == required.Amount &&
		accepted.Asset == required.Asset
}
