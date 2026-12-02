package gnotx

import (
	"errors"
	"sync"
	"time"

	x402 "github.com/x402-foundation/x402/go/v2"
)

// SettlementTTL is how long a settled or pending payment stays recorded. Once
// committed, a payment's sequence is consumed and an up-to-date node refuses a
// copy; the record covers a node that has not committed it yet, which would admit
// a copy and answer it with the original's delivery.
const SettlementTTL = 5 * time.Minute

// SettlementState is where a payment stands in this process.
type SettlementState int

const (
	// Unclaimed: no settle has recorded the payment.
	Unclaimed SettlementState = iota
	// settling: a settle holds the payment and has not finished.
	Settling
	// settled: a block executed the payment, successfully or not.
	Settled
	// pending: the node admitted the payment and no block was seen executing it.
	Pending
)

// Settlement is what a Settlements records for one payment.
type Settlement struct {
	State SettlementState
	Payer string    // pending: the payer the settle verified
	Hash  string    // the hash a node admitted the payment under, once one did
	At    time.Time // settled: when its delivery was seen; pending: its broadcast
}

// Settlements is the payments this process is settling or has settled, keyed by
// transaction hash, so each is settled once: a copy presented meanwhile is
// refused rather than broadcast through another node and reported settled too.
// It is per process; two facilitators share nothing here.
type Settlements struct {
	mu      sync.Mutex
	entries map[string]Settlement
}

// NewSettlements returns an empty record.
func NewSettlements() *Settlements {
	return &Settlements{entries: make(map[string]Settlement)}
}

// Claim takes key for a settle about to run, and returns what was recorded for
// it before: unclaimed, or pending for a payment to reconcile. It reports false
// when another settle holds the payment or it settled within SettlementTTL.
func (s *Settlements) Claim(key string, now time.Time) (Settlement, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// ceiling: a scan per claim; a time-ordered queue if recorded payments ever
	// number more than a few thousand per TTL.
	for k, e := range s.entries {
		if e.State != Settling && now.Sub(e.At) > SettlementTTL {
			delete(s.entries, k)
		}
	}
	prior := s.entries[key]
	if prior.State == Settling || prior.State == Settled {
		return prior, false
	}
	// A pending payment keeps its hash and broadcast time while it is reconciled,
	// for a copy refused meanwhile and for the record that follows.
	s.entries[key] = Settlement{State: Settling, Hash: prior.Hash, At: prior.At}
	return prior, true
}

// Release frees a claim whose settle broadcast nothing, so the payment can be
// settled again.
func (s *Settlements) Release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
}

// MarkSettled records that a block executed the claimed payment, admitted
// under hash.
func (s *Settlements) MarkSettled(key, hash string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = Settlement{State: Settled, Hash: hash, At: now}
}

// MarkPending records that the node admitted the claimed payment under hash and
// no block was seen executing it, so the next settle of it reconciles. A payment
// already pending keeps the time of its broadcast, so presenting it again does
// not keep it pending past SettlementTTL.
func (s *Settlements) MarkPending(key, payer, hash string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	broadcastAt := now
	if since := s.entries[key].At; !since.IsZero() {
		broadcastAt = since
	}
	s.entries[key] = Settlement{State: Pending, Payer: payer, Hash: hash, At: broadcastAt}
}

// Record keeps what a settle of the claimed payment established: a block
// executed it, or the node admitted it and no block was seen executing it. A
// settle that broadcast nothing releases the claim.
func (s *Settlements) Record(key string, res *x402.SettleResponse, err error, now time.Time) {
	if err == nil {
		s.MarkSettled(key, res.Transaction, now)
		return
	}
	refusal, ok := errors.AsType[*x402.SettleError](err)
	switch {
	case !ok || refusal.Transaction == "":
		s.Release(key)
	case refusal.ErrorReason == x402.ErrSettlementPending:
		s.MarkPending(key, refusal.Payer, refusal.Transaction, now)
	default:
		s.MarkSettled(key, refusal.Transaction, now)
	}
}
