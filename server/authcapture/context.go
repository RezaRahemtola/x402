package authcapture

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	facilitatorauthcapture "github.com/gnolang/x402/facilitator/authcapture"
)

// Hold is the escrow hold a paid request placed before its resource ran.
type Hold struct {
	// ID is the realm's hold id, what Capture and Void take.
	ID string

	// Transaction is the hash of the Authorize transaction that placed it.
	Transaction string

	Payer     string
	PaymentID string

	// Deadline is when the hold stops being capturable and the payer may
	// reclaim it.
	Deadline time.Time
}

// requestState is one request's record, shared through its context by the
// scheme's hooks, the facilitator client RelayApprovals wraps and Wrap's
// response writer. The middleware runs them one after another on the
// request's goroutine, and the resource only after the hold is recorded.
type requestState struct {
	accepted *types.PaymentRequirements // the terms the payload accepted; nil when unpaid
	receipt  *x402.SettleResponse       // the settle that placed the hold
	hold     *Hold
	approval map[string]any // the approval fields of an approval-required refusal
}

type stateKey struct{}

// WithPayment returns ctx carrying the record a request's hold is kept in,
// with the terms payload accepted (nil for an unpaid request). Wrap does this
// for HTTP; a transport calling the resource server directly calls it with
// the payload before building requirements and settling.
func WithPayment(ctx context.Context, payload *types.PaymentPayload) context.Context {
	st := &requestState{}
	if payload != nil {
		accepted := payload.Accepted
		st.accepted = &accepted
	}
	return context.WithValue(ctx, stateKey{}, st)
}

type paymentIDKey struct{}

// WithPaymentID returns ctx under which a request is offered payment id id
// rather than one the scheme mints: for a seller whose escrow realm links a
// hold to the seller's own record, such as a task, by payment id. id is 1 to
// 64 of [A-Za-z0-9_-], which every admitted escrow realm takes. Set it before
// Wrap or WithPayment, on the paid request as on the unpaid one: a paid
// request is offered its accepted terms again only under the same id.
func WithPaymentID(ctx context.Context, id string) (context.Context, error) {
	if id == "" || !validID(id) {
		return nil, fmt.Errorf("x402: payment id %q is not 1 to 64 of [A-Za-z0-9_-]", id)
	}
	return context.WithValue(ctx, paymentIDKey{}, id), nil
}

func paymentIDOf(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	id, ok := ctx.Value(paymentIDKey{}).(string)
	return id, ok
}

func stateOf(ctx context.Context) *requestState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(stateKey{}).(*requestState)
	return st
}

func acceptedOf(ctx context.Context) *types.PaymentRequirements {
	if st := stateOf(ctx); st != nil {
		return st.accepted
	}
	return nil
}

// HoldFromContext returns the hold the request in ctx placed, once its settle
// has placed one.
func HoldFromContext(ctx context.Context) (Hold, bool) {
	st := stateOf(ctx)
	if st == nil || st.hold == nil {
		return Hold{}, false
	}
	return *st.hold, true
}

// Wrap serves next, the payment middleware and what it guards, with a record
// for each request's hold, and puts an approval request's link into the 402
// that refuses the payment. The middleware rebuilds a paid request's terms
// and settles them; without the record the paid request is offered fresh
// ones, matching nothing the payer signed.
func Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithPayment(r.Context(), paymentOf(r.Header.Get("PAYMENT-SIGNATURE")))
		next.ServeHTTP(&approvalWriter{ResponseWriter: w, state: stateOf(ctx)}, r.WithContext(ctx))
	})
}

// paymentOf decodes a PAYMENT-SIGNATURE header, or nil when it holds none. A
// malformed one is the middleware's to refuse.
func paymentOf(header string) *types.PaymentPayload {
	if header == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return nil
	}
	var payload types.PaymentPayload
	if json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	return &payload
}

// RelayApprovals wraps the client the middleware settles through, so an
// approval-required refusal's extra.approvalTask and extra.approvalUrl reach
// the buyer. The middleware's 402 carries the refusal's reason but not its
// extra; Wrap puts them back.
func RelayApprovals(client x402.FacilitatorClient) x402.FacilitatorClient {
	return approvalRelay{client}
}

type approvalRelay struct {
	x402.FacilitatorClient
}

func (c approvalRelay) Settle(ctx context.Context, payload, requirements []byte) (*x402.SettleResponse, error) {
	res, err := c.FacilitatorClient.Settle(ctx, payload, requirements)
	if res != nil && !res.Success && res.ErrorReason == facilitatorauthcapture.ReasonApprovalRequired {
		if st := stateOf(ctx); st != nil {
			st.approval = map[string]any{}
			for _, key := range []string{"approvalTask", "approvalUrl"} {
				if v, ok := res.Extra[key]; ok {
					st.approval[key] = v
				}
			}
		}
	}
	return res, err
}

// approvalWriter adds the approval fields to the PAYMENT-RESPONSE of the 402
// an approval-required refusal answers with.
type approvalWriter struct {
	http.ResponseWriter
	state       *requestState
	wroteHeader bool
}

func (w *approvalWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code == http.StatusPaymentRequired && len(w.state.approval) > 0 {
			w.addApproval()
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *approvalWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *approvalWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush and Hijack pass through, so a handler asserting either on the writer
// it is handed finds them; one the underlying writer lacks reports
// http.ErrNotSupported.
func (w *approvalWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *approvalWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *approvalWriter) addApproval() {
	header := w.Header().Get("PAYMENT-RESPONSE")
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		return
	}
	var res map[string]any
	if json.Unmarshal(raw, &res) != nil || res["errorReason"] != facilitatorauthcapture.ReasonApprovalRequired {
		return
	}
	extra, _ := res["extra"].(map[string]any)
	if extra == nil {
		extra = map[string]any{}
	}
	for k, v := range w.state.approval {
		extra[k] = v
	}
	res["extra"] = extra
	encoded, err := json.Marshal(res)
	if err != nil {
		return
	}
	w.Header().Set("PAYMENT-RESPONSE", base64.StdEncoding.EncodeToString(encoded))
}
