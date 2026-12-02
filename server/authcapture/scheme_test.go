package authcapture

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"
)

const (
	testNetwork = "gno:test14"
	testRealm   = "gno.land/r/x402/escrow"
	testPayTo   = "g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq"
)

func newTestScheme(t *testing.T, now time.Time) *Scheme {
	t.Helper()
	s, err := NewScheme(Config{EscrowRealm: testRealm, Secret: []byte("a test secret of thirty-two bytes")})
	require.NoError(t, err)
	s.now = func() time.Time { return now }
	return s
}

func baseRequirements() types.PaymentRequirements {
	return types.PaymentRequirements{
		Scheme: "auth-capture", Network: testNetwork, Asset: "ugnot", Amount: "250000",
		PayTo: testPayTo, MaxTimeoutSeconds: 300,
	}
}

func enhance(t *testing.T, s *Scheme, ctx context.Context, req types.PaymentRequirements) types.PaymentRequirements {
	t.Helper()
	out, err := s.EnhancePaymentRequirements(ctx, req, types.SupportedKind{}, nil)
	require.NoError(t, err)
	return out
}

// The extra is what the facilitator's terms parse: every field it requires,
// with the values it implements.
func TestTheOfferStatesTheEscrowTerms(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, now)

	extra := enhance(t, s, context.Background(), baseRequirements()).Extra

	deadline := now.Add(DefaultHoldWindow).Unix()
	assert.Equal(t, "realm-call", extra["assetTransferMethod"])
	assert.Equal(t, "custom", extra["operatorType"])
	assert.Equal(t, "deferred", extra["captureMode"])
	assert.Equal(t, testRealm, extra["escrowRealm"])
	assert.Equal(t, deadline, extra["captureDeadline"])
	assert.Equal(t, deadline, extra["refundDeadline"])
	assert.Equal(t, false, extra["areFeesSponsored"])
	assert.Regexp(t, `^[0-9a-f]{24}-[0-9a-f]{32}$`, extra["paymentId"])
	assert.NotContains(t, extra, "ref")
}

func TestEachOfferHasItsOwnPaymentID(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))

	first := enhance(t, s, context.Background(), baseRequirements()).Extra["paymentId"]
	second := enhance(t, s, context.Background(), baseRequirements()).Extra["paymentId"]

	assert.NotEqual(t, first, second)
}

func TestARouteRefPassesThrough(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))
	req := baseRequirements()
	req.Extra = map[string]any{"ref": "invoice-7"}

	assert.Equal(t, "invoice-7", enhance(t, s, context.Background(), req).Extra["ref"])
}

func TestARouteCannotSetWhatTheSchemeSets(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))
	for _, extra := range []map[string]any{
		{"paymentId": "mine"},
		{"captureDeadline": 1},
		{"refundDeadline": 1},
		{"escrowRealm": "gno.land/r/other/escrow"},
		{"operatorType": "delegated"},
		{"captureMode": "sync"},
		{"assetTransferMethod": "bank-send"},
		{"ref": 7},
		{"ref": "a/b"},
	} {
		req := baseRequirements()
		req.Extra = extra
		_, err := s.EnhancePaymentRequirements(context.Background(), req, types.SupportedKind{}, nil)
		assert.Error(t, err, "%v", extra)
	}
}

// offered is a paid request's context carrying the terms its payload accepted.
func offered(accepted types.PaymentRequirements) context.Context {
	return WithPayment(context.Background(), &types.PaymentPayload{X402Version: 2, Accepted: accepted})
}

// A paid request is offered again the terms its payer accepted, so the
// requirements it settles under bind the payment id and deadline it signed.
func TestAPaidRequestIsOfferedTheTermsItAccepted(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, context.Background(), baseRequirements())

	s.now = func() time.Time { return issued.Add(time.Minute) }
	again := enhance(t, s, offered(accepted), baseRequirements())

	assert.Equal(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
	assert.Equal(t, accepted.Extra["captureDeadline"], again.Extra["captureDeadline"])
}

func TestTermsThisSellerDidNotIssueAreNotOfferedAgain(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, context.Background(), baseRequirements())

	for name, tamper := range map[string]func(*types.PaymentRequirements){
		"payment id": func(r *types.PaymentRequirements) {
			r.Extra["paymentId"] = "000000000000000000000000-00000000000000000000000000000000"
		},
		"deadline": func(r *types.PaymentRequirements) {
			r.Extra["captureDeadline"] = r.Extra["captureDeadline"].(int64) - 3000
		},
	} {
		t.Run(name, func(t *testing.T) {
			forged := accepted
			forged.Extra = maps.Clone(accepted.Extra)
			tamper(&forged)
			again := enhance(t, s, offered(forged), baseRequirements())
			assert.NotEqual(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
		})
	}

	// An id issued for one route's terms is not offered under another's.
	for name, other := range map[string]func(*types.PaymentRequirements){
		"payee":  func(r *types.PaymentRequirements) { r.PayTo = "g1other" },
		"amount": func(r *types.PaymentRequirements) { r.Amount = "1" },
		"ref":    func(r *types.PaymentRequirements) { r.Extra = map[string]any{"ref": "other"} },
	} {
		t.Run(name, func(t *testing.T) {
			req := baseRequirements()
			other(&req)
			again := enhance(t, s, offered(accepted), req)
			assert.NotEqual(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
		})
	}

	t.Run("other secret", func(t *testing.T) {
		other, err := NewScheme(Config{EscrowRealm: testRealm, Secret: []byte("another secret, thirty-two bytes!")})
		require.NoError(t, err)
		other.now = s.now
		again := enhance(t, other, offered(accepted), baseRequirements())
		assert.NotEqual(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
	})
}

// A payer settling minutes after the offer, once its approval came through
// or its pending settlement cleared, is offered the terms it signed again.
func TestAnApprovedRetryKeepsItsTerms(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, context.Background(), baseRequirements())

	s.now = func() time.Time { return issued.Add(6 * time.Minute) }
	again := enhance(t, s, offered(accepted), baseRequirements())

	assert.Equal(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
	assert.Equal(t, accepted.Extra["captureDeadline"], again.Extra["captureDeadline"])
}

// An offer leaving less than MinCaptureSlack before its deadline is
// replaced: the seller could not count on capturing it.
func TestAStaleOfferIsReplaced(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, context.Background(), baseRequirements())

	late := issued.Add(DefaultHoldWindow - DefaultMinCaptureSlack + time.Second)
	s.now = func() time.Time { return late }
	again := enhance(t, s, offered(accepted), baseRequirements())

	assert.NotEqual(t, accepted.Extra["paymentId"], again.Extra["paymentId"])
	assert.Equal(t, late.Add(DefaultHoldWindow).Unix(), again.Extra["captureDeadline"])
}

func TestNewSchemeRefusesABadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no realm":          {},
		"not a realm":       {EscrowRealm: "gno.land/p/x402/escrow"},
		"negative window":   {EscrowRealm: testRealm, HoldWindow: -time.Minute},
		"window too long":   {EscrowRealm: testRealm, HoldWindow: MaxHoldWindow + time.Second},
		"slack past window": {EscrowRealm: testRealm, HoldWindow: time.Hour, MinCaptureSlack: time.Hour},
		"negative slack":    {EscrowRealm: testRealm, MinCaptureSlack: -time.Minute},
		"short secret":      {EscrowRealm: testRealm, Secret: []byte("too short")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewScheme(cfg)
			assert.Error(t, err)
		})
	}
}

func TestAPriceIsInUgnot(t *testing.T) {
	s := newTestScheme(t, time.Now())

	amount, err := s.ParsePrice(x402.AssetAmount{Asset: "ugnot", Amount: "250000"}, testNetwork)
	require.NoError(t, err)
	assert.Equal(t, "250000", amount.Amount)

	_, err = s.ParsePrice(x402.AssetAmount{Asset: "uatom", Amount: "250000"}, testNetwork)
	assert.Error(t, err)
}

func TestTheFacilitatorMustAdmitTheEscrowRealm(t *testing.T) {
	s := newTestScheme(t, time.Now())
	kind := func(realm string) types.SupportedKind {
		return types.SupportedKind{Extra: map[string]any{
			"operators": []any{map[string]any{"address": realm, "operatorType": "custom"}},
		}}
	}

	assert.NoError(t, s.ValidateFacilitatorSupport(testNetwork, kind(testRealm), nil))
	assert.Error(t, s.ValidateFacilitatorSupport(testNetwork, kind("gno.land/r/other/escrow"), nil))
	assert.Error(t, s.ValidateFacilitatorSupport(testNetwork, types.SupportedKind{}, nil))
}

func TestTheFlowIsEscrow(t *testing.T) {
	s := newTestScheme(t, time.Now())
	req := enhance(t, s, context.Background(), baseRequirements())

	atm, flow, err := x402.ResolvePaymentFlow(s, req)
	require.NoError(t, err)
	assert.Equal(t, "realm-call", atm)
	assert.Equal(t, x402.PaymentFlowEscrow, flow)
}

// The resource is not settled again after it ran: the hold placed before it
// is the payment, and the receipt the handler's response carries is its.
func TestTheAfterHandlerSettleEchoesTheHold(t *testing.T) {
	s := newTestScheme(t, time.Now())
	ctx := WithPayment(context.Background(), nil)
	req := enhance(t, s, context.Background(), baseRequirements())
	receipt := &x402.SettleResponse{
		Success: true, Transaction: "abcd", Network: testNetwork, Payer: "g1payer",
		Extra: map[string]any{"holdId": "1/" + req.Extra["paymentId"].(string)},
	}

	require.NoError(t, s.AfterSettleHook()(x402.SettleResultContext{
		SettleContext: x402.SettleContext{Ctx: ctx, Requirements: req, Phase: x402.SettlePhaseBeforeHandler},
		Result:        receipt,
	}))
	res, err := s.BeforeSettleHook()(x402.SettleContext{Ctx: ctx, Requirements: req, Phase: x402.SettlePhaseAfterHandler})
	require.NoError(t, err)

	require.True(t, res.Skip)
	assert.Equal(t, "abcd", res.SkipResult.Transaction)
	assert.True(t, res.SkipResult.Success)
	hold, ok := HoldFromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, "1/"+req.Extra["paymentId"].(string), hold.ID)
	assert.Equal(t, "abcd", hold.Transaction)
	assert.Equal(t, "g1payer", hold.Payer)
	assert.Equal(t, req.Extra["captureDeadline"], hold.Deadline.Unix())
}

func TestNoHoldRecordedAbortsTheAfterHandlerSettle(t *testing.T) {
	s := newTestScheme(t, time.Now())
	for name, ctx := range map[string]context.Context{
		"unwrapped":  context.Background(),
		"unrecorded": WithPayment(context.Background(), nil),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := s.BeforeSettleHook()(x402.SettleContext{Ctx: ctx, Phase: x402.SettlePhaseAfterHandler})
			require.NoError(t, err)
			assert.True(t, res.Abort)
			assert.Equal(t, ReasonHoldNotRecorded, res.Reason)
		})
	}
}

// Without a record to keep the receipt in, the hold is never placed: it would
// be placed and then refused after the resource ran.
func TestAnUnwrappedRequestPlacesNoHold(t *testing.T) {
	s := newTestScheme(t, time.Now())

	res, err := s.BeforeSettleHook()(x402.SettleContext{Ctx: context.Background(), Phase: x402.SettlePhaseBeforeHandler})
	require.NoError(t, err)
	assert.True(t, res.Abort)
	assert.Equal(t, ReasonHoldNotRecorded, res.Reason)

	res, err = s.BeforeSettleHook()(x402.SettleContext{Ctx: WithPayment(context.Background(), nil), Phase: x402.SettlePhaseBeforeHandler})
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestACancelSettlesNothing(t *testing.T) {
	s := newTestScheme(t, time.Now())
	req, err := s.SettleOnCancel(x402.VerifiedPaymentCanceledContext{})
	assert.NoError(t, err)
	assert.Nil(t, req)
}

// The server's own refusal joins the facilitator's vocabulary under its
// prefix; renaming it is a wire change.
func TestReasonVocabulary(t *testing.T) {
	assert.Equal(t, "invalid_auth_capture_gno_hold_not_recorded", ReasonHoldNotRecorded)
}

// A receipt naming no hold records none, and fails the settle before the
// resource runs.
func TestAReceiptWithoutAHoldIsNotServed(t *testing.T) {
	s := newTestScheme(t, time.Now())
	ctx := WithPayment(context.Background(), nil)
	req := enhance(t, s, context.Background(), baseRequirements())
	rc := x402.SettleResultContext{
		SettleContext: x402.SettleContext{Ctx: ctx, Requirements: req, Phase: x402.SettlePhaseBeforeHandler},
		Result:        &x402.SettleResponse{Success: true, Transaction: "abcd", Network: testNetwork},
	}

	assert.Error(t, s.AfterSettleHook()(rc))
	_, ok := HoldFromContext(ctx)
	assert.False(t, ok)
	_, err := s.EnrichSettlementResponse(rc)
	assert.ErrorContains(t, err, ReasonHoldNotRecorded)
	res, err := s.BeforeSettleHook()(x402.SettleContext{Ctx: ctx, Phase: x402.SettlePhaseAfterHandler})
	require.NoError(t, err)
	assert.True(t, res.Abort)
}

func TestShortWindowsGetHalfAsSlack(t *testing.T) {
	s, err := NewScheme(Config{EscrowRealm: testRealm, HoldWindow: 10 * time.Minute})
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, s.slack)
}

// named is ctx under which the seller names the payment id id.
func named(t *testing.T, ctx context.Context, id string) context.Context {
	t.Helper()
	ctx, err := WithPaymentID(ctx, id)
	require.NoError(t, err)
	return ctx
}

// A seller naming the payment id, such as an escrow realm's own task id, gets
// it offered as is, its deadline bound to it by extra.offerMac.
func TestASellerNamedPaymentIDIsOffered(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, now)

	extra := enhance(t, s, named(t, context.Background(), "task-42"), baseRequirements()).Extra

	assert.Equal(t, "task-42", extra["paymentId"])
	assert.Equal(t, now.Add(DefaultHoldWindow).Unix(), extra["captureDeadline"])
	assert.Regexp(t, `^[0-9a-f]{32}$`, extra["offerMac"])
}

func TestAMintedPaymentIDCarriesNoOfferMac(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))

	assert.NotContains(t, enhance(t, s, context.Background(), baseRequirements()).Extra, "offerMac")
}

func TestANamedPaymentIDKeepsItsTermsOnTheRetry(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, named(t, context.Background(), "task-42"), baseRequirements())

	s.now = func() time.Time { return issued.Add(6 * time.Minute) }
	again := enhance(t, s, named(t, offered(accepted), "task-42"), baseRequirements())

	assert.Equal(t, accepted.Extra, again.Extra)
}

func TestANamedOfferThisSellerDidNotIssueIsNotOfferedAgain(t *testing.T) {
	issued := time.Unix(1_800_000_000, 0)
	s := newTestScheme(t, issued)
	accepted := enhance(t, s, named(t, context.Background(), "task-42"), baseRequirements())
	deadline := accepted.Extra["captureDeadline"].(int64)

	for name, tamper := range map[string]func(*types.PaymentRequirements){
		"deadline": func(r *types.PaymentRequirements) { r.Extra["captureDeadline"] = deadline - 3000 },
		"mac":      func(r *types.PaymentRequirements) { r.Extra["offerMac"] = "00000000000000000000000000000000" },
		"no mac":   func(r *types.PaymentRequirements) { delete(r.Extra, "offerMac") },
	} {
		t.Run(name, func(t *testing.T) {
			forged := accepted
			forged.Extra = maps.Clone(accepted.Extra)
			tamper(&forged)
			s.now = func() time.Time { return issued.Add(time.Minute) }
			again := enhance(t, s, named(t, offered(forged), "task-42"), baseRequirements())
			assert.Equal(t, "task-42", again.Extra["paymentId"])
			assert.Equal(t, issued.Add(time.Minute+DefaultHoldWindow).Unix(), again.Extra["captureDeadline"])
		})
	}
}

// An offer named for one request is not offered again to a request the
// seller names another id for, nor to one it names none for.
func TestANamedOfferIsBoundToItsID(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))
	accepted := enhance(t, s, named(t, context.Background(), "task-42"), baseRequirements())

	other := enhance(t, s, named(t, offered(accepted), "task-43"), baseRequirements())
	assert.Equal(t, "task-43", other.Extra["paymentId"])
	assert.NotEqual(t, accepted.Extra["offerMac"], other.Extra["offerMac"])

	unnamed := enhance(t, s, offered(accepted), baseRequirements())
	assert.NotEqual(t, "task-42", unnamed.Extra["paymentId"])
	assert.NotContains(t, unnamed.Extra, "offerMac")
}

func TestWithPaymentIDRefusesWhatEscrowRealmsRefuse(t *testing.T) {
	for _, id := range []string{"", "a/b", "a b", "a.b", strings.Repeat("a", 65)} {
		_, err := WithPaymentID(context.Background(), id)
		assert.Error(t, err, "%q", id)
	}
}

func TestARouteCannotSetTheOfferMac(t *testing.T) {
	s := newTestScheme(t, time.Unix(1_800_000_000, 0))
	req := baseRequirements()
	req.Extra = map[string]any{"offerMac": "x"}

	_, err := s.EnhancePaymentRequirements(context.Background(), req, types.SupportedKind{}, nil)
	assert.Error(t, err)
}
