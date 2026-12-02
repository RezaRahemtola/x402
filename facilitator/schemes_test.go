package facilitator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator/exact/exacttest"
)

// stubScheme is a second mechanism whose answers a test sets.
type stubScheme struct {
	verify func() (*x402.VerifyResponse, error)
	settle func() (*x402.SettleResponse, error)
}

func (stubScheme) Scheme() string                               { return "auth-capture" }
func (stubScheme) CaipFamily() string                           { return "gno:*" }
func (stubScheme) GetSigners(x402.Network) []string             { return nil }
func (stubScheme) GetExtra(x402.Network) map[string]interface{} { return map[string]any{"k": "v"} }

func (s stubScheme) Verify(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (*x402.VerifyResponse, error) {
	return s.verify()
}

func (s stubScheme) Settle(context.Context, types.PaymentPayload, types.PaymentRequirements, *x402.FacilitatorContext) (*x402.SettleResponse, error) {
	return s.settle()
}

// extraRefusal is a refusal adding fields to the response that carries it.
type extraRefusal struct {
	error
	extra map[string]any
}

func (e extraRefusal) Unwrap() error                 { return e.error }
func (e extraRefusal) ResponseExtra() map[string]any { return e.extra }

func stubRequirements() types.PaymentRequirements {
	return types.PaymentRequirements{Scheme: "auth-capture", Network: "gno:dev", Amount: "1", Asset: "ugnot", PayTo: exacttest.PayTo}
}

// TestFacilitator_ServesEveryRegisteredScheme pins that WithScheme serves a
// second mechanism beside exact on the same network, and publishes its extra.
func TestFacilitator_ServesEveryRegisteredScheme(t *testing.T) {
	h := New(&exacttest.Node{}, "dev", WithScheme(stubScheme{})).Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/supported", nil))

	var resp x402.SupportedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, []x402.SupportedKind{
		{X402Version: 2, Scheme: "exact", Network: "gno:dev"},
		{X402Version: 2, Scheme: "auth-capture", Network: "gno:dev", Extra: map[string]any{"k": "v"}},
	}, resp.Kinds)
}

// TestFacilitator_SettleRefusalCarriesItsTransactionAndExtra pins that a
// refusal a mechanism answered after a block executed the payment keeps its
// hash, and any fields the mechanism adds: an approval-required refusal names
// where the request is approved, and the payer paid the fee of the transaction
// that made it.
func TestFacilitator_SettleRefusalCarriesItsTransactionAndExtra(t *testing.T) {
	extra := map[string]any{"approvalTask": "7.p.1", "approvalUrl": "https://b/a/7/7.p.1"}
	h := New(&exacttest.Node{}, "dev", WithScheme(stubScheme{settle: func() (*x402.SettleResponse, error) {
		return nil, extraRefusal{x402.NewSettleError("invalid_auth_capture_gno_approval_required", "g1payer", "gno:dev", "abc123", "pending approval"), extra}
	}})).Handler()

	rec := facilitatorRequest(t, h, "/settle", stubRequirements(), "AAAA")

	require.Equal(t, http.StatusOK, rec.Code)
	var resp x402.SettleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.Success)
	assert.Equal(t, "invalid_auth_capture_gno_approval_required", resp.ErrorReason)
	assert.Equal(t, "abc123", resp.Transaction)
	assert.Equal(t, "g1payer", resp.Payer)
	assert.Equal(t, extra, resp.Extra)
}

// TestFacilitator_VerifyRefusalCarriesItsExtra is the same for verify.
func TestFacilitator_VerifyRefusalCarriesItsExtra(t *testing.T) {
	extra := map[string]any{"escrowReason": "budget_exceeded"}
	h := New(&exacttest.Node{}, "dev", WithScheme(stubScheme{verify: func() (*x402.VerifyResponse, error) {
		return nil, extraRefusal{x402.NewVerifyError("invalid_auth_capture_gno_authorize_refused", "g1payer", ""), extra}
	}})).Handler()

	rec := facilitatorRequest(t, h, "/verify", stubRequirements(), "AAAA")

	var resp x402.VerifyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.IsValid)
	assert.Equal(t, "invalid_auth_capture_gno_authorize_refused", resp.InvalidReason)
	assert.Equal(t, extra, resp.Extra)
}

// TestFacilitator_SettledResponseKeepsTheMechanismsExtra pins that a success
// reaches the seller whole, including the hold an auth-capture settle names.
func TestFacilitator_SettledResponseKeepsTheMechanismsExtra(t *testing.T) {
	h := New(&exacttest.Node{}, "dev", WithScheme(stubScheme{settle: func() (*x402.SettleResponse, error) {
		return &x402.SettleResponse{Success: true, Transaction: "abc123", Network: "gno:dev", Extra: map[string]any{"holdId": "7/p"}}, nil
	}})).Handler()

	rec := facilitatorRequest(t, h, "/settle", stubRequirements(), "AAAA")

	var resp x402.SettleResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, map[string]any{"holdId": "7/p"}, resp.Extra)
}
