package authcapture

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	gno "github.com/gnolang/gno/gnovm/pkg/gnolang"
	"github.com/gnolang/gno/tm2/pkg/amino"
	"github.com/gnolang/gno/tm2/pkg/crypto/multisig"
	"github.com/gnolang/gno/tm2/pkg/std"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator/exact"
)

// Scheme-level invalid-reason codes. They follow the EVM binding's
// invalid_auth_capture_evm_<condition>, with gno, the CAIP-2 namespace, in its
// place, and payload_ for what the signed transaction itself says.
const (
	ReasonMalformedTransaction = "invalid_auth_capture_gno_payload_transaction_could_not_be_decoded"
	ReasonUnexpectedMessage    = "invalid_auth_capture_gno_payload_unexpected_message"
	ReasonSignatureCount       = "invalid_auth_capture_gno_payload_signature_count"

	// ReasonOperatorNotAdmitted refuses requirements naming an escrow realm this
	// facilitator's allowlist does not hold; ReasonOperatorMismatch, a payment
	// calling a realm other than the one its requirements name.
	ReasonOperatorNotAdmitted = "invalid_auth_capture_gno_operator_not_admitted"
	ReasonOperatorMismatch    = "invalid_auth_capture_gno_payload_operator_mismatch"

	// Requirements this mechanism does not implement, or whose extra lacks a
	// field the binding requires or carries one of the wrong type.
	ReasonUnsupportedOperatorType        = "invalid_auth_capture_gno_unsupported_operator_type"
	ReasonUnsupportedPaymentFlow         = "invalid_auth_capture_gno_unsupported_payment_flow"
	ReasonUnsupportedAssetTransferMethod = "invalid_auth_capture_gno_unsupported_asset_transfer_method"
	ReasonExtra                          = "invalid_auth_capture_gno_extra"

	ReasonFunctionMismatch     = "invalid_auth_capture_gno_payload_function_mismatch"
	ReasonArgumentsMalformed   = "invalid_auth_capture_gno_payload_arguments_malformed"
	ReasonRecipientMismatch    = "invalid_auth_capture_gno_payload_recipient_mismatch"
	ReasonAmountMismatch       = "invalid_auth_capture_gno_payload_amount_mismatch"
	ReasonPaymentIDMismatch    = "invalid_auth_capture_gno_payload_payment_id_mismatch"
	ReasonDeadlineMismatch     = "invalid_auth_capture_gno_payload_capture_deadline_mismatch"
	ReasonRefMismatch          = "invalid_auth_capture_gno_payload_ref_mismatch"
	ReasonSendNotEmpty         = "invalid_auth_capture_gno_payload_send_not_empty"
	ReasonMaxDepositOutOfRange = "invalid_auth_capture_gno_payload_max_deposit_out_of_range"

	// ReasonDeadlineExpired is a capture deadline at or before now;
	// ReasonDeadlineOutOfRange, one further ahead than the hold window.
	ReasonDeadlineExpired    = "invalid_auth_capture_gno_capture_deadline_expired"
	ReasonDeadlineOutOfRange = "invalid_auth_capture_gno_capture_deadline_out_of_range"

	// ReasonLifecycleNotRelayed refuses a capture, void or refund payload, which
	// under operatorType "custom" runs in the escrow realm and never through the
	// facilitator. ReasonPayloadType refuses any other operation but authorize,
	// the only collect an escrow flow has.
	ReasonLifecycleNotRelayed = "invalid_auth_capture_gno_lifecycle_not_relayed"
	ReasonPayloadType         = "invalid_auth_capture_gno_payload_type"

	// ReasonSignatureInvalid and ReasonSequenceMismatch are what the signer's
	// on-chain account decides, as for exact: a signature that verifies at no
	// sequence, and one over the sequence the account already consumed.
	ReasonSignatureInvalid = "invalid_auth_capture_gno_payload_signature_invalid"
	ReasonSequenceMismatch = "invalid_auth_capture_gno_payload_sequence_mismatch"

	// ReasonSimulationFailed is a simulation the chain aborted; ReasonBroadcastFailed,
	// a broadcast CheckTx refused or a delivery the VM aborted, whose fee the
	// payer paid when it carries a hash.
	ReasonSimulationFailed = "invalid_auth_capture_gno_simulation_failed"
	ReasonBroadcastFailed  = "invalid_auth_capture_gno_transaction_failed"

	// ReasonPaymentAlreadyCollected is the escrow realm's already_settled: the
	// payment id already names a hold, so a fresh authorization for it places
	// none. It is what makes settling once chain-wide rather than per process.
	ReasonPaymentAlreadyCollected = "invalid_auth_capture_gno_payment_already_collected"

	// ReasonAuthorizeRefused is any other refusal the realm answered with; the
	// realm's own reason travels beside it as extra.escrowReason, since a realm's
	// policy vocabulary is its own and not this scheme's to freeze.
	ReasonAuthorizeRefused = "invalid_auth_capture_gno_authorize_refused"

	// ReasonUnrecognizedResult is an Authorize that answered outside the escrow
	// surface ParseResult reads: it placed no hold this facilitator can name.
	ReasonUnrecognizedResult = "invalid_auth_capture_gno_unrecognized_result"

	// ReasonApprovalRequired is the realm's needs_approval:<task>: it holds the
	// authorization for its approver instead of placing the hold. A settle
	// answering it broadcast the authorization, which is what records the
	// request, and names the task as extra.approvalTask (and extra.approvalUrl
	// when configured); the payer authorizes afresh once it is approved.
	ReasonApprovalRequired = "invalid_auth_capture_gno_approval_required"
)

// Envelope and settlement codes every gno scheme shares.
const (
	ReasonInvalidPayload      = exact.ReasonInvalidPayload
	ReasonInvalidVersion      = exact.ReasonInvalidVersion
	ReasonUnsupportedScheme   = exact.ReasonUnsupportedScheme
	ReasonInvalidNetwork      = exact.ReasonInvalidNetwork
	ReasonInvalidRequirements = exact.ReasonInvalidRequirements
	ReasonDuplicateSettlement = exact.ReasonDuplicateSettlement
)

// AssetTransferMethod names how an auth-capture payment moves value: a call
// into the escrow realm the payer signs and the facilitator broadcasts.
const AssetTransferMethod = "realm-call"

// authorizeFunc is the escrow realm function a payment calls:
// Authorize(cur realm, gid uint64, payee string, amount int64, paymentID string,
// deadline int64, ref string) string.
const (
	authorizeFunc = "Authorize"
	authorizeArgs = 6
)

// terms is what the requirements bind the payment's Authorize call to.
type terms struct {
	realm     string
	payTo     string
	amount    int64
	paymentID string
	deadline  int64
	ref       string
}

// termsOf reads the requirements this mechanism can act on. Every extra field
// the binding defines is required to say what this facilitator implements:
// operatorType "custom" (absent reads as the EVM binding's default,
// "delegated"), and captureMode "deferred", the only finalize a collect-only
// relay can serve.
func termsOf(req types.PaymentRequirements, admitted []string) (terms, string, error) {
	refuse := func(reason, format string, args ...any) (terms, string, error) {
		return terms{}, reason, fmt.Errorf("x402: "+format, args...)
	}
	extra := req.Extra
	if v := extra["assetTransferMethod"]; v != nil && v != AssetTransferMethod {
		return refuse(ReasonUnsupportedAssetTransferMethod, "extra.assetTransferMethod is %v, want %q", v, AssetTransferMethod)
	}
	if v := extra["paymentFlow"]; v != nil && v != string(x402.PaymentFlowEscrow) {
		return refuse(ReasonUnsupportedPaymentFlow, "extra.paymentFlow is %v, want %q", v, x402.PaymentFlowEscrow)
	}
	if v := extra["operatorType"]; v != "custom" {
		return refuse(ReasonUnsupportedOperatorType, "extra.operatorType is %v, want \"custom\"", v)
	}
	if v := extra["captureMode"]; v != "deferred" {
		return refuse(ReasonExtra, "extra.captureMode is %v, want \"deferred\"", v)
	}
	realm, ok := extra["escrowRealm"].(string)
	if !ok || realm == "" {
		return refuse(ReasonExtra, "extra.escrowRealm is %v, want a realm path", extra["escrowRealm"])
	}
	paymentID, ok := extra["paymentId"].(string)
	if !ok || paymentID == "" {
		return refuse(ReasonExtra, "extra.paymentId is %v, want a string", extra["paymentId"])
	}
	deadline, ok := integer(extra["captureDeadline"])
	if !ok {
		return refuse(ReasonExtra, "extra.captureDeadline is %v, want unix seconds", extra["captureDeadline"])
	}
	// An absent ref binds the call's ref argument to "".
	ref, ok := "", true
	if v, present := extra["ref"]; present {
		ref, ok = v.(string)
	}
	if !ok {
		return refuse(ReasonExtra, "extra.ref is %T, want a string", extra["ref"])
	}
	if req.Asset != "ugnot" {
		return refuse(ReasonInvalidRequirements, "asset is %q, want \"ugnot\"", req.Asset)
	}
	amount, ok := canonicalInt(req.Amount)
	if !ok || amount <= 0 {
		return refuse(ReasonInvalidRequirements, "amount %q is not a positive integer", req.Amount)
	}
	if !slices.Contains(admitted, realm) {
		return refuse(ReasonOperatorNotAdmitted, "escrow realm %q is not admitted", realm)
	}
	return terms{realm: realm, payTo: req.PayTo, amount: amount, paymentID: paymentID, deadline: deadline, ref: ref}, "", nil
}

// integer reads a JSON number that holds an integer: a float64 as decoded by
// encoding/json, a json.Number, or an integer set from Go.
func integer(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || n < math.MinInt64 || n >= math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

// canonicalInt parses s as an int64 written the one way strconv writes it. The
// realm parses its arguments itself, so an argument with a sign, leading zeros
// or another base could read differently there than it does here.
func canonicalInt(s string) (int64, bool) {
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil && strconv.FormatInt(v, 10) == s
}

func canonicalUint(s string) (uint64, bool) {
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil && strconv.FormatUint(v, 10) == s
}

// authorization is a payment's decoded transaction and its Authorize call.
type authorization struct {
	tx    *std.Tx
	call  vm.MsgCall
	grant string // the call's gid argument, as signed
}

// verifyStatic checks every rule decidable without chain state against raw,
// the signed std.Tx a payload carries. Session scope, the escrow's own policy
// and the payer's balance are the simulation's to decide; the signature and
// the sequence, the signer's account's.
func verifyStatic(raw []byte, t terms, maxDeposit int64) (authorization, string) {
	// Empty bytes decode as a transaction with no message and no signature.
	if len(raw) == 0 {
		return authorization{}, ReasonMalformedTransaction
	}
	// Canonical decoding refuses bytes a node from gno v1.8 refuses, so they
	// fail here rather than at settle.
	var tx std.Tx
	if err := amino.UnmarshalCanonical(raw, &tx); err != nil {
		return authorization{}, ReasonMalformedTransaction
	}
	if len(tx.Signatures) != 1 {
		return authorization{}, ReasonSignatureCount
	}
	// A threshold key costs a verification per subkey; see exact's verifyStatic.
	if _, ok := tx.Signatures[0].PubKey.(multisig.PubKeyMultisigThreshold); ok {
		return authorization{}, ReasonSignatureCount
	}
	if len(tx.Msgs) != 1 {
		return authorization{}, ReasonUnexpectedMessage
	}
	call, ok := tx.Msgs[0].(vm.MsgCall)
	if !ok {
		return authorization{}, ReasonUnexpectedMessage
	}
	if call.PkgPath != t.realm {
		return authorization{}, ReasonOperatorMismatch
	}
	if call.Func != authorizeFunc {
		return authorization{}, ReasonFunctionMismatch
	}
	if len(call.Args) != authorizeArgs {
		return authorization{}, ReasonArgumentsMalformed
	}
	gid, payee, amountArg, paymentID, deadlineArg, ref := call.Args[0], call.Args[1], call.Args[2], call.Args[3], call.Args[4], call.Args[5]
	if _, ok := canonicalUint(gid); !ok {
		return authorization{}, ReasonArgumentsMalformed
	}
	if payee != t.payTo {
		return authorization{}, ReasonRecipientMismatch
	}
	amount, ok := canonicalInt(amountArg)
	if !ok {
		return authorization{}, ReasonArgumentsMalformed
	}
	if amount != t.amount {
		return authorization{}, ReasonAmountMismatch
	}
	if paymentID != t.paymentID {
		return authorization{}, ReasonPaymentIDMismatch
	}
	deadline, ok := canonicalInt(deadlineArg)
	if !ok {
		return authorization{}, ReasonArgumentsMalformed
	}
	if deadline != t.deadline {
		return authorization{}, ReasonDeadlineMismatch
	}
	if ref != t.ref {
		return authorization{}, ReasonRefMismatch
	}
	// The hold is funded from what the payer deposited in the escrow earlier;
	// coins sent with the call would land in the realm outside any hold.
	if len(call.Send) != 0 {
		return authorization{}, ReasonSendNotEmpty
	}
	// An empty MaxDeposit lets the call lock the chain's default storage
	// deposit, far more than a hold's state needs.
	if len(call.MaxDeposit) != 1 || call.MaxDeposit[0].Denom != "ugnot" ||
		call.MaxDeposit[0].Amount <= 0 || call.MaxDeposit[0].Amount > maxDeposit {
		return authorization{}, ReasonMaxDepositOutOfRange
	}
	return authorization{tx: &tx, call: call, grant: gid}, ""
}

// ValidEscrowRealm reports whether path can be admitted as an escrow realm: a
// MsgCall can only name a realm, never a pure or an internal package.
func ValidEscrowRealm(path string) error {
	if !gno.IsRealmPath(path) {
		return fmt.Errorf("escrow realm %q is not a realm path", path)
	}
	if _, internal := gno.IsInternalPath(path); internal {
		return errors.New("escrow realm " + strconv.Quote(path) + " is an internal package")
	}
	return nil
}
