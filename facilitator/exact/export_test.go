package exact

import (
	"time"

	"github.com/gnolang/x402/internal/gnotx"
)

// The internals the external tests in exact_test check directly.
var (
	VerifySignature     = gnotx.VerifySignature
	VerifyAccountChecks = verifyAccountChecks
	Memo                = memo
	ChainRefused        = gnotx.ChainRefused
)

const (
	SignatureFresh        = gnotx.SignatureFresh
	SignatureConsumed     = gnotx.SignatureConsumed
	SignatureUnverifiable = gnotx.SignatureUnverifiable

	PaymentAccepted = paymentAccepted
	PaymentRefused  = paymentRefused
	NoVerdict       = noVerdict
)

const (
	SettlementTTL  = gnotx.SettlementTTL
	DeliveryMargin = gnotx.DeliveryMargin
)

type Settlements struct{ s *gnotx.Settlements }

func NewSettlements() *Settlements { return &Settlements{s: gnotx.NewSettlements()} }

// Claim reports whether hash was claimed, and whether it was pending before.
func (s *Settlements) Claim(hash string, now time.Time) (wasPending, ok bool) {
	prior, ok := s.s.Claim(hash, now)
	return prior.State == gnotx.Pending, ok
}

func (s *Settlements) MarkSettled(hash string, now time.Time) { s.s.MarkSettled(hash, hash, now) }

func (s *Settlements) MarkPending(hash string, now time.Time) {
	s.s.MarkPending(hash, "g1payer", hash, now)
}
