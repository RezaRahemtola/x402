package authcapture_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	nethttpmw "github.com/x402-foundation/x402/go/v2/http/nethttp"
	"github.com/x402-foundation/x402/go/v2/types"

	facilitatorauthcapture "github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/server/authcapture"
)

const (
	testNetwork = "gno:test14"
	testRealm   = "gno.land/r/x402/escrow"
	testPayTo   = "g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq"
	holdTx      = "a1b2c3"
)

// escrowFacilitator answers the facilitator API without a chain: every settle
// places a hold, or answers with refusal when one is set. It records the
// order it was called in, alongside the resource, and the requirements each
// settle was sent.
type escrowFacilitator struct {
	refusal map[string]any
	noHold  bool // settle succeeds without naming a hold

	mu      sync.Mutex
	calls   []string
	settled []types.PaymentRequirements
}

func (f *escrowFacilitator) record(step string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, step)
}

func (f *escrowFacilitator) steps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *escrowFacilitator) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /supported", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"kinds": []map[string]any{{
				"x402Version": 2, "scheme": "auth-capture", "network": testNetwork,
				"extra": map[string]any{"operators": []map[string]any{{"address": testRealm, "operatorType": "custom"}}},
			}},
			"extensions": []string{},
			"signers":    map[string][]string{},
		})
	})
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, _ *http.Request) {
		f.record("verify")
		writeJSON(w, map[string]any{"isValid": true, "payer": "g1payer"})
	})
	mux.HandleFunc("POST /settle", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PaymentRequirements types.PaymentRequirements `json:"paymentRequirements"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.settled = append(f.settled, body.PaymentRequirements)
		f.mu.Unlock()
		f.record("settle")
		if f.refusal != nil {
			writeJSON(w, f.refusal)
			return
		}
		if f.noHold {
			writeJSON(w, map[string]any{"success": true, "transaction": holdTx, "network": testNetwork, "payer": "g1payer"})
			return
		}
		writeJSON(w, map[string]any{
			"success": true, "transaction": holdTx, "network": testNetwork, "payer": "g1payer",
			"extra": map[string]any{"holdId": "1/" + body.PaymentRequirements.Extra["paymentId"].(string)},
		})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// seller guards GET /answer with the stock middleware and the auth-capture
// scheme, behind Wrap and RelayApprovals as the package documents.
func seller(t *testing.T, facilitatorURL string, resource http.HandlerFunc) http.Handler {
	t.Helper()
	scheme, err := authcapture.NewScheme(authcapture.Config{EscrowRealm: testRealm})
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.Handle("GET /answer", resource)
	return authcapture.Wrap(nethttpmw.X402Payment(nethttpmw.Config{
		Routes: x402http.RoutesConfig{
			"GET /answer": {Accepts: x402http.PaymentOptions{{
				Scheme: "auth-capture", PayTo: testPayTo, Network: testNetwork,
				Price: x402.AssetAmount{Asset: "ugnot", Amount: "250000"},
			}}},
		},
		Facilitator: authcapture.RelayApprovals(
			x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: facilitatorURL})),
		Schemes:                []nethttpmw.SchemeConfig{{Network: testNetwork, Server: scheme}},
		SyncFacilitatorOnStart: true,
	})(mux))
}

// buy asks for the terms, then pays with a payload accepting exactly those.
func buy(t *testing.T, sellerURL string) (types.PaymentRequirements, *http.Response) {
	t.Helper()
	unpaid, err := http.Get(sellerURL + "/answer")
	require.NoError(t, err)
	require.NoError(t, unpaid.Body.Close())
	require.Equal(t, http.StatusPaymentRequired, unpaid.StatusCode)

	terms, err := base64.StdEncoding.DecodeString(unpaid.Header.Get("PAYMENT-REQUIRED"))
	require.NoError(t, err)
	var required x402.PaymentRequired
	require.NoError(t, json.Unmarshal(terms, &required))
	require.Len(t, required.Accepts, 1)

	payload, err := json.Marshal(types.PaymentPayload{
		X402Version: 2,
		Accepted:    required.Accepts[0],
		Payload:     map[string]any{"transaction": "a fake facilitator reads no transaction"},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, sellerURL+"/answer", nil)
	require.NoError(t, err)
	req.Header.Set("PAYMENT-SIGNATURE", base64.StdEncoding.EncodeToString(payload))
	paid, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = paid.Body.Close() })
	return required.Accepts[0], paid
}

func paymentResponse(t *testing.T, res *http.Response) x402.SettleResponse {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(res.Header.Get("PAYMENT-RESPONSE"))
	require.NoError(t, err)
	var settled x402.SettleResponse
	require.NoError(t, json.Unmarshal(raw, &settled))
	return settled
}

func start(t *testing.T, f *escrowFacilitator, resource http.HandlerFunc) string {
	t.Helper()
	fs := httptest.NewServer(f.handler())
	t.Cleanup(fs.Close)
	ss := httptest.NewServer(seller(t, fs.URL, resource))
	t.Cleanup(ss.Close)
	return ss.URL
}

// The hold is placed before the resource runs and is the whole payment: the
// resource finds it to capture later, nothing settles after it, and the
// response's receipt names the authorization.
func TestTheHoldIsPlacedBeforeTheResourceRuns(t *testing.T) {
	f := &escrowFacilitator{}
	var hold authcapture.Hold
	url := start(t, f, func(w http.ResponseWriter, r *http.Request) {
		f.record("resource")
		h, ok := authcapture.HoldFromContext(r.Context())
		require.True(t, ok)
		hold = h
		_, _ = w.Write([]byte("42"))
	})

	accepted, paid := buy(t, url)

	assert.Equal(t, http.StatusOK, paid.StatusCode)
	assert.Equal(t, []string{"settle", "resource"}, f.steps())
	paymentID := accepted.Extra["paymentId"].(string)
	assert.Equal(t, "1/"+paymentID, hold.ID)
	assert.Equal(t, holdTx, hold.Transaction)
	assert.Equal(t, paymentID, hold.PaymentID)
	receipt := paymentResponse(t, paid)
	assert.True(t, receipt.Success)
	assert.Equal(t, holdTx, receipt.Transaction)
	assert.Equal(t, "1/"+paymentID, receipt.Extra["holdId"])
}

// The settle binds the payment id and deadline the payer signed, not ones
// minted for the paid request.
func TestTheSettleCarriesTheAcceptedTerms(t *testing.T) {
	f := &escrowFacilitator{}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("42")) })

	accepted, _ := buy(t, url)

	require.Len(t, f.settled, 1)
	extra := f.settled[0].Extra
	assert.Equal(t, accepted.Extra["paymentId"], extra["paymentId"])
	assert.Equal(t, accepted.Extra["captureDeadline"], extra["captureDeadline"])
	assert.Equal(t, testRealm, extra["escrowRealm"])
	assert.Equal(t, "escrow", extra["paymentFlow"])
}

// A resource that failed is not settled again; its hold stays in the realm
// for the seller to void or the payer to reclaim.
func TestAFailedResourceSettlesNothingMore(t *testing.T) {
	f := &escrowFacilitator{}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) {
		f.record("resource")
		http.Error(w, "no answer", http.StatusInternalServerError)
	})

	_, paid := buy(t, url)

	assert.Equal(t, http.StatusInternalServerError, paid.StatusCode)
	assert.Equal(t, []string{"settle", "resource"}, f.steps())
}

// An authorization the realm holds for approval reaches the buyer with where
// to approve it, so a client can show the link.
func TestAnApprovalRequestReachesTheBuyer(t *testing.T) {
	f := &escrowFacilitator{refusal: map[string]any{
		"success": false, "transaction": "", "network": testNetwork, "payer": "g1payer",
		"errorReason": facilitatorauthcapture.ReasonApprovalRequired,
		"extra":       map[string]any{"approvalTask": "1.order.3", "approvalUrl": "https://approver.example/a/1/1.order.3"},
	}}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) {
		f.record("resource")
		_, _ = w.Write([]byte("42"))
	})

	_, paid := buy(t, url)

	assert.Equal(t, http.StatusPaymentRequired, paid.StatusCode)
	assert.Equal(t, []string{"settle"}, f.steps())
	receipt := paymentResponse(t, paid)
	assert.False(t, receipt.Success)
	assert.Equal(t, facilitatorauthcapture.ReasonApprovalRequired, receipt.ErrorReason)
	assert.Equal(t, "1.order.3", receipt.Extra["approvalTask"])
	assert.Equal(t, "https://approver.example/a/1/1.order.3", receipt.Extra["approvalUrl"])
}

// Another refusal carries no approval link.
func TestARefusalCarriesNoApproval(t *testing.T) {
	f := &escrowFacilitator{refusal: map[string]any{
		"success": false, "transaction": "", "network": testNetwork, "payer": "g1payer",
		"errorReason": facilitatorauthcapture.ReasonPaymentAlreadyCollected,
	}}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("42")) })

	_, paid := buy(t, url)

	assert.Equal(t, http.StatusPaymentRequired, paid.StatusCode)
	receipt := paymentResponse(t, paid)
	assert.Equal(t, facilitatorauthcapture.ReasonPaymentAlreadyCollected, receipt.ErrorReason)
	assert.NotContains(t, receipt.Extra, "approvalUrl")
}

// A seller that forgot Wrap places no hold: every paid request is refused
// before the facilitator is asked.
func TestAnUnwrappedSellerPlacesNoHold(t *testing.T) {
	f := &escrowFacilitator{}
	fs := httptest.NewServer(f.handler())
	t.Cleanup(fs.Close)
	scheme, err := authcapture.NewScheme(authcapture.Config{EscrowRealm: testRealm})
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /answer", func(w http.ResponseWriter, _ *http.Request) {
		f.record("resource")
		_, _ = w.Write([]byte("42"))
	})
	ss := httptest.NewServer(nethttpmw.X402Payment(nethttpmw.Config{
		Routes: x402http.RoutesConfig{
			"GET /answer": {Accepts: x402http.PaymentOptions{{
				Scheme: "auth-capture", PayTo: testPayTo, Network: testNetwork,
				Price: x402.AssetAmount{Asset: "ugnot", Amount: "250000"},
			}}},
		},
		Facilitator:            x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: fs.URL}),
		Schemes:                []nethttpmw.SchemeConfig{{Network: testNetwork, Server: scheme}},
		SyncFacilitatorOnStart: true,
	})(mux))
	t.Cleanup(ss.Close)

	unpaid, err := http.Get(ss.URL + "/answer")
	require.NoError(t, err)
	require.NoError(t, unpaid.Body.Close())
	terms, err := base64.StdEncoding.DecodeString(unpaid.Header.Get("PAYMENT-REQUIRED"))
	require.NoError(t, err)
	var required x402.PaymentRequired
	require.NoError(t, json.Unmarshal(terms, &required))
	payload, err := json.Marshal(types.PaymentPayload{X402Version: 2, Accepted: required.Accepts[0], Payload: map[string]any{"transaction": "x"}})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ss.URL+"/answer", nil)
	require.NoError(t, err)
	req.Header.Set("PAYMENT-SIGNATURE", base64.StdEncoding.EncodeToString(payload))
	paid, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = paid.Body.Close() })

	assert.NotEqual(t, http.StatusOK, paid.StatusCode)
	assert.Empty(t, f.steps())
}

// A payment the facilitator already settled is not served again.
func TestADuplicateSettlementIsNotServed(t *testing.T) {
	f := &escrowFacilitator{refusal: map[string]any{
		"success": false, "transaction": holdTx, "network": testNetwork,
		"errorReason": facilitatorauthcapture.ReasonDuplicateSettlement,
	}}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) {
		f.record("resource")
		_, _ = w.Write([]byte("42"))
	})

	_, paid := buy(t, url)

	assert.Equal(t, http.StatusPaymentRequired, paid.StatusCode)
	assert.Equal(t, []string{"settle"}, f.steps())
}

// A settle that names no hold leaves nothing to capture: the resource is not
// run for it.
func TestASettleNamingNoHoldIsNotServed(t *testing.T) {
	f := &escrowFacilitator{noHold: true}
	url := start(t, f, func(w http.ResponseWriter, _ *http.Request) {
		f.record("resource")
		_, _ = w.Write([]byte("42"))
	})

	_, paid := buy(t, url)

	assert.Equal(t, http.StatusPaymentRequired, paid.StatusCode)
	assert.Equal(t, []string{"settle"}, f.steps())
}

// Flush reaches the client through Wrap.
func TestWrapPassesFlushThrough(t *testing.T) {
	rec := httptest.NewRecorder()
	authcapture.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f, ok := w.(http.Flusher)
		require.True(t, ok)
		f.Flush()
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.True(t, rec.Flushed)
}

// A seller naming each request's payment id is paid under that id through
// the stock middleware.
func TestASellerNamedPaymentIDSettles(t *testing.T) {
	f := &escrowFacilitator{}
	fs := httptest.NewServer(f.handler())
	t.Cleanup(fs.Close)
	inner := seller(t, fs.URL, func(w http.ResponseWriter, r *http.Request) {
		h, ok := authcapture.HoldFromContext(r.Context())
		require.True(t, ok)
		_, _ = w.Write([]byte(h.ID))
	})
	ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, err := authcapture.WithPaymentID(r.Context(), "task-7")
		require.NoError(t, err)
		inner.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ss.Close)

	accepted, paid := buy(t, ss.URL)

	assert.Equal(t, http.StatusOK, paid.StatusCode)
	assert.Equal(t, "task-7", accepted.Extra["paymentId"])
	require.Len(t, f.settled, 1)
	assert.Equal(t, "task-7", f.settled[0].Extra["paymentId"])
	assert.Equal(t, accepted.Extra["offerMac"], f.settled[0].Extra["offerMac"])
	assert.Equal(t, "1/task-7", paymentResponse(t, paid).Extra["holdId"])
}
