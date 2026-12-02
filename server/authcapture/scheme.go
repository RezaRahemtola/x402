// Package authcapture is the seller half of gno's "auth-capture" x402
// mechanism, in the shape the EVM binding calls operatorType "custom": a paid
// request holds its price in an escrow realm before the resource runs, and the
// seller captures or voids that hold in the realm afterwards. Register it on
// the stock middleware, behind Wrap and settling through RelayApprovals:
//
//	scheme, err := authcapture.NewScheme(authcapture.Config{EscrowRealm: "gno.land/r/x402/escrow"})
//	handler := authcapture.Wrap(nethttp.X402Payment(nethttp.Config{
//		Routes:      routes,
//		Facilitator: authcapture.RelayApprovals(x402http.NewHTTPFacilitatorClient(cfg)),
//		Schemes:     []nethttp.SchemeConfig{{Network: "gno:onyx-1", Server: scheme}},
//	})(mux))
//
// A seller whose escrow realm links a hold to its own record names the
// payment id per request with WithPaymentID. The resource finds its hold with
// HoldFromContext. A Payee captures it once
// the resource is served, or voids it; a hold left alone past its deadline is
// the payer's to reclaim. Nothing here captures by itself: the scheme holds no
// key.
//
// Wrap and RelayApprovals exist for two things the middleware does not do.
// Wrap shows EnhancePaymentRequirements the payload a paid request accepted;
// the middleware rebuilds a paid request's requirements without it. With
// RelayApprovals, Wrap puts a refused settle's extra into the 402's
// PAYMENT-RESPONSE; the middleware drops it, as SettleError carries no extra.
// Both go once upstream exposes the decoded payload to
// EnhancePaymentRequirements and copies a settle refusal's extra into
// PAYMENT-RESPONSE.
package authcapture

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	facilitatorauthcapture "github.com/gnolang/x402/facilitator/authcapture"
	serverexact "github.com/gnolang/x402/server/exact"
)

const schemeAuthCapture = "auth-capture"

const (
	// DefaultHoldWindow is how long a hold waits for its capture when Config
	// leaves HoldWindow zero.
	DefaultHoldWindow = time.Hour

	// DefaultMinCaptureSlack is Config.MinCaptureSlack when left zero, or half
	// the hold window when that is shorter.
	DefaultMinCaptureSlack = 10 * time.Minute

	// MaxHoldWindow is the longest hold a seller may offer. The facilitator
	// and the escrow realm refuse a deadline more than 24 hours ahead of their
	// own clocks; the hour short of that absorbs how far theirs and this
	// seller's disagree.
	MaxHoldWindow = 23 * time.Hour
)

// ReasonHoldNotRecorded aborts a settle with nowhere to keep the hold's
// receipt, or nothing kept to answer with: a request not served through Wrap
// or WithPayment. Before the resource runs it keeps the hold from being
// placed at all.
const ReasonHoldNotRecorded = "invalid_auth_capture_gno_hold_not_recorded"

// Config is what a seller offers.
type Config struct {
	// EscrowRealm is the realm holds are placed in. The facilitator must
	// admit it.
	EscrowRealm string

	// HoldWindow is how long after the offer a hold may be captured; zero
	// means DefaultHoldWindow. A hold neither captured nor voided by then is
	// the payer's to reclaim.
	HoldWindow time.Duration

	// MinCaptureSlack is the least capture time an offer must still leave to
	// be offered again to the paid request accepting it; an offer closer to
	// its deadline is replaced by a fresh one. It is what lets a payer settle
	// an offer after an approval or a pending settlement, minutes after the
	// offer. Zero means DefaultMinCaptureSlack; it must be below HoldWindow.
	MinCaptureSlack time.Duration

	// Secret keys the payment ids this seller issues, so a paid request is
	// offered again only terms this seller issued. Nil draws one per process:
	// an offer then outlives neither a restart nor a move to another instance.
	// A set Secret is at least 32 bytes.
	Secret []byte
}

// Scheme is the seller half of gno "auth-capture" for one escrow realm.
type Scheme struct {
	realm  string
	window time.Duration
	slack  time.Duration
	secret []byte
	exact  *serverexact.ExactGnoScheme
	now    func() time.Time
}

var (
	_ x402.SchemeNetworkServer         = (*Scheme)(nil)
	_ x402.BeforeSettleHookProvider    = (*Scheme)(nil)
	_ x402.AfterSettleHookProvider     = (*Scheme)(nil)
	_ x402.SettleOnCancelProvider      = (*Scheme)(nil)
	_ x402.FacilitatorSupportValidator = (*Scheme)(nil)

	_ x402.EnrichSettlementResponseProvider = (*Scheme)(nil)
)

// NewScheme returns the scheme a seller registers for a gno network.
func NewScheme(cfg Config) (*Scheme, error) {
	if err := facilitatorauthcapture.ValidEscrowRealm(cfg.EscrowRealm); err != nil {
		return nil, fmt.Errorf("x402: %w", err)
	}
	window := cfg.HoldWindow
	if window == 0 {
		window = DefaultHoldWindow
	}
	if window < time.Second || window > MaxHoldWindow {
		return nil, fmt.Errorf("x402: hold window %s is outside (0, %s]", cfg.HoldWindow, MaxHoldWindow)
	}
	slack := cfg.MinCaptureSlack
	if slack == 0 {
		slack = min(DefaultMinCaptureSlack, window/2)
	}
	if slack < 0 || slack >= window {
		return nil, fmt.Errorf("x402: minimum capture slack %s is outside [0, %s)", cfg.MinCaptureSlack, window)
	}
	secret := cfg.Secret
	if secret != nil && len(secret) < 32 {
		return nil, fmt.Errorf("x402: the payment id secret is %d bytes, want at least 32", len(secret))
	}
	if secret == nil {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("x402: draw a payment id secret: %w", err)
		}
	}
	return &Scheme{
		realm: cfg.EscrowRealm, window: window, slack: slack, secret: secret,
		exact: serverexact.NewExactGnoScheme(), now: time.Now,
	}, nil
}

// Scheme names the x402 payment scheme this implements.
func (s *Scheme) Scheme() string { return schemeAuthCapture }

// DefaultAssetTransferMethod is realm-call: the payer signs a call into the
// escrow realm the facilitator broadcasts.
func (s *Scheme) DefaultAssetTransferMethod() string {
	return facilitatorauthcapture.AssetTransferMethod
}

// PaymentFlows declares escrow only: hold before the resource runs, capture
// out of band after.
func (s *Scheme) PaymentFlows() map[string]x402.PaymentFlowConfig {
	return map[string]x402.PaymentFlowConfig{
		facilitatorauthcapture.AssetTransferMethod: {
			Supported: []x402.PaymentFlowName{x402.PaymentFlowEscrow},
			Default:   x402.PaymentFlowEscrow,
		},
	}
}

// ParsePrice resolves a price as exact does, and refuses any asset but ugnot,
// the only coin an escrow budget holds.
func (s *Scheme) ParsePrice(price x402.Price, network x402.Network) (x402.AssetAmount, error) {
	amount, err := s.exact.ParsePrice(price, network)
	if err != nil {
		return x402.AssetAmount{}, err
	}
	if amount.Asset != "ugnot" {
		return x402.AssetAmount{}, fmt.Errorf("x402: gno auth-capture price is in %q, want \"ugnot\"", amount.Asset)
	}
	return amount, nil
}

// fixedTerms are the extra fields this mechanism implements one value of. A
// route may state them, but only as these.
var fixedTerms = map[string]string{
	"assetTransferMethod": facilitatorauthcapture.AssetTransferMethod,
	"operatorType":        "custom",
	"captureMode":         "deferred",
}

// schemeTerms are the extra fields the scheme writes itself.
var schemeTerms = []string{"escrowRealm", "paymentId", "captureDeadline", "refundDeadline", "offerMac"}

// EnhancePaymentRequirements states the escrow terms the facilitator binds the
// payer's Authorize call to: the realm, a payment id and the capture deadline.
//
// A request whose payload accepted terms this seller issued, still leaving
// MinCaptureSlack before the deadline, is offered the same payment id and
// deadline again; any other is offered fresh ones. The paid request is then settled
// under the terms the payer signed, and a payment accepting terms this seller
// never issued matches no requirement.
//
// A request whose context names its payment id (WithPaymentID) is offered
// that id, and extra.offerMac binds the deadline to it and to the terms.
//
// refundDeadline is the capture deadline: the escrow realm refunds nothing
// after a capture, and from that deadline on the payer reclaims a hold.
func (s *Scheme) EnhancePaymentRequirements(
	ctx context.Context,
	requirements types.PaymentRequirements,
	_ types.SupportedKind,
	_ []string,
) (types.PaymentRequirements, error) {
	extra := maps.Clone(requirements.Extra)
	if extra == nil {
		extra = make(map[string]any, 8)
	}
	for _, key := range schemeTerms {
		if _, set := extra[key]; set {
			return types.PaymentRequirements{}, fmt.Errorf("x402: gno auth-capture sets extra.%s itself", key)
		}
	}
	for key, want := range fixedTerms {
		if v, set := extra[key]; set && v != want {
			return types.PaymentRequirements{}, fmt.Errorf("x402: gno auth-capture extra.%s is %v, want %q", key, v, want)
		}
		extra[key] = want
	}
	ref, err := refOf(extra)
	if err != nil {
		return types.PaymentRequirements{}, err
	}
	extra["escrowRealm"] = s.realm
	requirements.Extra = extra

	paymentID, deadline, offerMac := s.offer(ctx, requirements, ref)
	extra["paymentId"] = paymentID
	if offerMac != "" {
		extra["offerMac"] = offerMac
	}
	extra["captureDeadline"] = deadline
	extra["refundDeadline"] = deadline
	// The payer pays the network fee inside the transaction it signs.
	extra["areFeesSponsored"] = false
	return requirements, nil
}

// refOf reads a route's extra.ref, which the payer's Authorize carries as its
// ref argument. The realm takes the characters a payment id takes.
func refOf(extra map[string]any) (string, error) {
	v, set := extra["ref"]
	if !set {
		return "", nil
	}
	ref, ok := v.(string)
	if !ok || (ref != "" && !validID(ref)) {
		return "", fmt.Errorf("x402: gno auth-capture extra.ref %v is not a string of [A-Za-z0-9_-], up to 64", v)
	}
	return ref, nil
}

func validID(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// offer is the payment id, capture deadline and, for a payment id the seller
// named, the offer MAC requirements are offered under: the ones the request's
// payload accepted when this seller issued them for these same terms and they
// are still on offer, fresh ones otherwise.
func (s *Scheme) offer(ctx context.Context, req types.PaymentRequirements, ref string) (string, int64, string) {
	now := s.now().Unix()
	chosen, isNamed := paymentIDOf(ctx)
	if acc := acceptedOf(ctx); acc != nil && acc.Scheme == schemeAuthCapture && acc.Network == req.Network {
		id, _ := acc.Extra["paymentId"].(string)
		deadline, ok := integer(acc.Extra["captureDeadline"])
		if ok && deadline > now && deadline <= now+int64(s.window/time.Second) &&
			deadline-now >= int64(s.slack/time.Second) {
			if !isNamed && s.issued(id, deadline, req, ref) {
				return id, deadline, ""
			}
			offerMac, _ := acc.Extra["offerMac"].(string)
			if isNamed && id == chosen && hmac.Equal([]byte(offerMac), []byte(s.namedMac(id, deadline, req, ref))) {
				return id, deadline, offerMac
			}
		}
	}
	deadline := now + int64(s.window/time.Second)
	if isNamed {
		return chosen, deadline, s.namedMac(chosen, deadline, req, ref)
	}
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	n := hex.EncodeToString(nonce)
	return n + "-" + s.mac(n, deadline, req, ref), deadline, ""
}

// mac binds a payment id's nonce to the deadline and the terms it was issued
// for. A payment id is "<nonce>-<mac>", 57 characters the escrow realms take
// in an id. The route and resource are not bound: an offer for one route is
// good on another with the same price, payee, realm and ref.
func (s *Scheme) mac(nonce string, deadline int64, req types.PaymentRequirements, ref string) string {
	m := hmac.New(sha256.New, s.secret)
	for _, part := range []string{nonce, strconv.FormatInt(deadline, 10), req.Network, req.PayTo, req.Asset, req.Amount, s.realm, ref} {
		m.Write([]byte(part))
		m.Write([]byte{0})
	}
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// namedMac is a seller-named payment id's offer MAC. The ":" keeps its input
// apart from a minted id's nonce, which is hex.
func (s *Scheme) namedMac(id string, deadline int64, req types.PaymentRequirements, ref string) string {
	return s.mac("named:"+id, deadline, req, ref)
}

func (s *Scheme) issued(id string, deadline int64, req types.PaymentRequirements, ref string) bool {
	nonce, mac, ok := strings.Cut(id, "-")
	if !ok || len(nonce) != 24 {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(s.mac(nonce, deadline, req, ref)))
}

// integer reads a JSON number holding an integer, as decoded by encoding/json
// or set from Go.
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

// ValidateFacilitatorSupport refuses a facilitator whose /supported does not
// admit the escrow realm as a custom operator: it would refuse every payment.
func (s *Scheme) ValidateFacilitatorSupport(network x402.Network, kind types.SupportedKind, _ []string) error {
	operators, _ := kind.Extra["operators"].([]any)
	for _, op := range operators {
		if m, ok := op.(map[string]any); ok && m["address"] == s.realm && m["operatorType"] == "custom" {
			return nil
		}
	}
	return fmt.Errorf("x402: the facilitator for %s does not admit escrow realm %s", network, s.realm)
}

// BeforeSettleHook answers the settle after the resource ran with the hold
// placed before it, rather than settling again: the hold is the payment, and
// capture happens in the realm.
func (s *Scheme) BeforeSettleHook() x402.BeforeSettleHook {
	return func(c x402.SettleContext) (*x402.BeforeHookResult, error) {
		st := stateOf(c.Ctx)
		switch c.Phase {
		case x402.SettlePhaseBeforeHandler:
			if st == nil {
				return abort("the request keeps no record of its hold: serve it through authcapture.Wrap"), nil
			}
		case x402.SettlePhaseAfterHandler:
			if st == nil || st.receipt == nil {
				return abort("no hold was recorded for this payment before the resource ran"), nil
			}
			receipt := *st.receipt
			receipt.Extra = maps.Clone(st.receipt.Extra)
			return &x402.BeforeHookResult{Skip: true, SkipResult: &receipt}, nil
		}
		return nil, nil
	}
}

func abort(message string) *x402.BeforeHookResult {
	return &x402.BeforeHookResult{Abort: true, Reason: ReasonHoldNotRecorded, Message: message}
}

// AfterSettleHook records the hold the settle before the resource placed.
func (s *Scheme) AfterSettleHook() x402.AfterSettleHook {
	return func(c x402.SettleResultContext) error {
		if c.Phase != x402.SettlePhaseBeforeHandler || c.Result == nil || !c.Result.Success {
			return nil
		}
		st := stateOf(c.Ctx)
		if st == nil {
			return errors.New("x402: no record to keep the hold in")
		}
		receipt := *c.Result
		receipt.Extra = maps.Clone(c.Result.Extra)

		holdID, _ := receipt.Extra["holdId"].(string)
		if holdID == "" {
			return errors.New("x402: the settle receipt names no hold")
		}
		var extra map[string]any
		if c.Requirements != nil {
			extra = c.Requirements.GetExtra()
		}
		paymentID, _ := extra["paymentId"].(string)
		deadline, _ := integer(extra["captureDeadline"])
		st.receipt = &receipt
		st.hold = &Hold{
			ID: holdID, Transaction: receipt.Transaction, Payer: receipt.Payer,
			PaymentID: paymentID, Deadline: time.Unix(deadline, 0),
		}
		return nil
	}
}

// EnrichSettlementResponse fails the settle before the resource when
// AfterSettleHook recorded no hold for it, such as a receipt naming no
// holdId: the resource is then never run for a payment it could not capture.
func (s *Scheme) EnrichSettlementResponse(c x402.SettleResultContext) (map[string]interface{}, error) {
	if c.Phase != x402.SettlePhaseBeforeHandler {
		return nil, nil
	}
	if st := stateOf(c.Ctx); st == nil || st.hold == nil {
		return nil, errors.New(ReasonHoldNotRecorded + ": the settle placed no hold this request recorded")
	}
	return nil, nil
}

// SettleOnCancel settles nothing when the resource fails: the hold stays in
// the realm, for the payee to void (Payee.Void) or the payer to reclaim once
// its deadline passes. The scheme holds no key to void it with.
func (s *Scheme) SettleOnCancel(x402.VerifiedPaymentCanceledContext) (*types.PaymentRequirements, error) {
	return nil, nil
}
