// Package escrow is a minimal escrow realm for gno's x402 auth-capture scheme.
//
// A payer opens a budget with a deposit. To pay, it signs a call to Authorize,
// which a facilitator relays: the realm holds part of the budget for a payee
// until a deadline. The payee then captures the hold or voids it, and once
// the deadline passes anyone may reclaim an untouched hold into its budget.
// Only Authorize goes through the facilitator; the rest happens here.
//
// A refusal is answered with a reason code rather than an abort, so the
// facilitator reads the outcome from the call's result. Open, Deposit and
// Authorize abort on malformed input.
//
// It is an unaudited reference for tests and illustration of the escrow
// surface the facilitator relays to, not a realm to hold real funds in.
package escrow

import (
	"chain"
	"chain/banker"
	"chain/runtime/unsafe"
	"strconv"
	"strings"
	"time"
)

// Answers. Authorize places a hold as "ok:<holdId>"; the others answer "ok".
const (
	resultOK       = "ok"
	reasonNotFound = "not_found"
	reasonUnauth   = "unauthorized"
	reasonSettled  = "already_settled"
	reasonBudget   = "budget_exceeded"
	reasonBadState = "bad_state"
	reasonExpired  = "expired"
)

const (
	// maxHoldWindow is the furthest ahead a hold's deadline may be, so a
	// payer's funds are never held longer than a day.
	maxHoldWindow = 24 * 3600
	maxIDLen      = 64
)

const (
	stateHeld      = "held"
	stateCaptured  = "captured"
	stateVoided    = "voided"
	stateReclaimed = "reclaimed"
)

type budget struct {
	owner address
	free  int64 // deposited and not held
}

type hold struct {
	gid      uint64
	payee    string
	amount   int64
	deadline int64
	ref      string
	state    string
}

var (
	budgets = map[uint64]*budget{}
	// holds is keyed by "<gid>/<paymentID>", the hold id. A settled hold stays
	// as its payment id's tombstone, so the id is never held twice.
	holds  = map[string]*hold{}
	lastID uint64
)

// Open creates a budget owned by the caller, funded with the ugnot sent along,
// and returns its id.
func Open(cur realm) uint64 {
	prev := cur.Previous()
	if !prev.IsUser() {
		panic("escrow: only a user opens a budget")
	}
	deposit := deposited()
	if deposit <= 0 {
		panic("escrow: send ugnot to open a budget")
	}
	lastID++
	budgets[lastID] = &budget{owner: prev.Address(), free: deposit}
	chain.Emit("BudgetOpened", "gid", strconv.FormatUint(lastID, 10), "owner", prev.Address().String())
	return lastID
}

// Deposit adds the ugnot sent along to budget gid.
func Deposit(cur realm, gid uint64) string {
	b := budgets[gid]
	if b == nil {
		return reasonNotFound
	}
	deposit := deposited()
	if deposit <= 0 {
		panic("escrow: send ugnot to deposit")
	}
	b.free += deposit
	return resultOK
}

// Withdraw returns amount of budget gid's free funds to its owner.
func Withdraw(cur realm, gid uint64, amount int64) string {
	b := budgets[gid]
	if b == nil {
		return reasonNotFound
	}
	if !isUser(cur, b.owner.String()) {
		return reasonUnauth
	}
	if amount <= 0 || amount > b.free {
		return reasonBudget
	}
	b.free -= amount
	send(cur, b.owner, amount)
	return resultOK
}

// Authorize holds amount of budget gid for payee until deadline, under
// paymentID, which is used once per budget. Only the budget's owner may call
// it. It returns "ok:<holdId>" or a reason code, and aborts on malformed
// input.
func Authorize(cur realm, gid uint64, payee string, amount int64, paymentID string, deadline int64, ref string) string {
	if !validID(paymentID) || (ref != "" && !validID(ref)) {
		panic("escrow: invalid paymentID or ref")
	}
	if payee == "" || len(payee) > 256 {
		panic("escrow: invalid payee")
	}
	if amount <= 0 {
		panic("escrow: amount must be positive")
	}
	now := time.Now().Unix()
	if deadline <= now || deadline-now > maxHoldWindow {
		panic("escrow: deadline must be within 24 hours")
	}
	b := budgets[gid]
	if b == nil {
		return reasonNotFound
	}
	if !isUser(cur, b.owner.String()) {
		return reasonUnauth
	}
	key := strconv.FormatUint(gid, 10) + "/" + paymentID
	if holds[key] != nil {
		return reasonSettled
	}
	if amount > b.free {
		return reasonBudget
	}
	b.free -= amount
	holds[key] = &hold{gid: gid, payee: payee, amount: amount, deadline: deadline, ref: ref, state: stateHeld}
	chain.Emit("HoldAuthorized", "hold", key, "payee", payee, "amount", strconv.FormatInt(amount, 10))
	return "ok:" + key
}

// Capture pays a hold to its payee. Only the payee may call it, before the
// deadline.
func Capture(cur realm, holdKey string) string {
	h := holds[holdKey]
	if h == nil {
		return reasonNotFound
	}
	if !isPayee(cur, h.payee) {
		return reasonUnauth
	}
	if h.state != stateHeld {
		return reasonBadState
	}
	if time.Now().Unix() >= h.deadline {
		return reasonExpired
	}
	h.state = stateCaptured
	dest := address(h.payee)
	if isRealmPath(h.payee) {
		dest = chain.PackageAddress(h.payee)
	}
	send(cur, dest, h.amount)
	chain.Emit("HoldCaptured", "hold", holdKey)
	return resultOK
}

// Void releases a hold into its budget. Only the payee may call it.
func Void(cur realm, holdKey string) string {
	h := holds[holdKey]
	if h == nil {
		return reasonNotFound
	}
	if !isPayee(cur, h.payee) {
		return reasonUnauth
	}
	if h.state != stateHeld {
		return reasonBadState
	}
	release(h, stateVoided)
	chain.Emit("HoldVoided", "hold", holdKey)
	return resultOK
}

// Reclaim releases a hold into its budget once its deadline has passed.
// Anyone may call it.
func Reclaim(cur realm, holdKey string) string {
	h := holds[holdKey]
	if h == nil {
		return reasonNotFound
	}
	if h.state != stateHeld || time.Now().Unix() < h.deadline {
		return reasonBadState
	}
	release(h, stateReclaimed)
	chain.Emit("HoldReclaimed", "hold", holdKey)
	return resultOK
}

// HoldState is a hold's state, amount and payee, or "" for no hold.
func HoldState(holdKey string) string {
	h := holds[holdKey]
	if h == nil {
		return ""
	}
	return h.state + " " + strconv.FormatInt(h.amount, 10) + " " + h.payee
}

// Free is budget gid's funds not held.
func Free(gid uint64) int64 {
	b := budgets[gid]
	if b == nil {
		return 0
	}
	return b.free
}

func release(h *hold, state string) {
	h.state = state
	budgets[h.gid].free += h.amount
}

// deposited is the ugnot sent along with the call; any other coin aborts it.
func deposited() int64 {
	sent := unsafe.OriginSend()
	for _, c := range sent {
		if c.Denom != "ugnot" {
			panic("escrow: only ugnot is accepted")
		}
	}
	return sent.AmountOf("ugnot")
}

func send(cur realm, to address, amount int64) {
	b := banker.NewBanker(banker.BankerTypeRealmSend, cur)
	b.SendCoins(cur.Address(), to, chain.Coins{{"ugnot", amount}})
}

// isUser reports whether the immediate caller is the user addr: a session key
// signing for addr counts as addr.
func isUser(cur realm, addr string) bool {
	prev := cur.Previous()
	return prev.IsUser() && prev.Address().String() == addr
}

// isPayee reports whether the immediate caller is the payee: a realm payee
// calls from that realm, an address payee is a user with that address.
func isPayee(cur realm, payee string) bool {
	if isRealmPath(payee) {
		prev := cur.Previous()
		return !prev.IsUser() && prev.PkgPath() == payee
	}
	return isUser(cur, payee)
}

func isRealmPath(s string) bool { return strings.HasPrefix(s, "gno.land/r/") }

// validID admits the characters a hold id and an approval link carry
// unescaped, and never '/', which separates a hold id's parts.
func validID(s string) bool {
	if s == "" || len(s) > maxIDLen {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
