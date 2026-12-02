package escrow

import (
	"chain"
	"chain/banker"
	"strconv"
	"testing"
	"time"
)

const (
	payer = address("g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5")
	payee = address("g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq")
)

const shop = "gno.land/r/x402/shop"

var realmAddr = chain.PackageAddress("gno.land/r/x402/escrow")

func balance(a address) int64 { return banker.NewReadonlyBanker().GetCoin(a, "ugnot") }

// setNow moves block time. It drops the current realm, so callers SetRealm
// afterwards.
func setNow(ts int64) {
	ctx := testing.GetContext()
	ctx.Time = time.Unix(ts, 0)
	testing.SetContext(ctx)
}

func authorizeFor(cur realm, gid uint64, to string, amount int64, paymentID string, deadline int64) string {
	testing.SetRealm(testing.NewUserRealm(payer))
	return Authorize(cross(cur), gid, to, amount, paymentID, deadline, "")
}

func open(cur realm, deposit int64) uint64 {
	testing.SetRealm(testing.NewUserRealm(payer))
	testing.SetOriginSend(chain.Coins{{"ugnot", deposit}})
	testing.IssueCoins(realmAddr, chain.Coins{{"ugnot", deposit}})
	return Open(cross(cur))
}

func authorize(cur realm, gid uint64, amount int64, paymentID string) string {
	testing.SetRealm(testing.NewUserRealm(payer))
	return Authorize(cross(cur), gid, payee.String(), amount, paymentID, time.Now().Unix()+3600, "")
}

func TestAuthorizeHoldsOnce(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	key := strconv.FormatUint(gid, 10) + "/p-1"

	if got := authorize(cur, gid, 300, "p-1"); got != "ok:"+key {
		t.Fatalf("got %q", got)
	}
	if got := authorize(cur, gid, 300, "p-1"); got != "already_settled" {
		t.Fatalf("a payment id holds once, got %q", got)
	}
	if got := authorize(cur, gid, 800, "p-2"); got != "budget_exceeded" {
		t.Fatalf("got %q", got)
	}
	if got := HoldState(key); got != "held 300 "+payee.String() {
		t.Fatalf("got %q", got)
	}
	if Free(gid) != 700 {
		t.Fatalf("free %d", Free(gid))
	}
}

func TestOnlyTheOwnerAuthorizes(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Authorize(cross(cur), gid, payee.String(), 1, "p-x", time.Now().Unix()+60, ""); got != "unauthorized" {
		t.Fatalf("got %q", got)
	}
}

func TestOnlyThePayeeCapturesOrVoids(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	key := authorize(cur, gid, 300, "p-c")[len("ok:"):]

	testing.SetRealm(testing.NewUserRealm(payer))
	if got := Capture(cross(cur), key); got != "unauthorized" {
		t.Fatalf("got %q", got)
	}
	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Void(cross(cur), key); got != "ok" {
		t.Fatalf("got %q", got)
	}
	if got := Capture(cross(cur), key); got != "bad_state" {
		t.Fatalf("a voided hold is not captured, got %q", got)
	}
	if Free(gid) != 1000 {
		t.Fatalf("a void returns the hold to its budget, free %d", Free(gid))
	}
}

func TestCapturePaysThePayee(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	key := authorize(cur, gid, 300, "p-p")[len("ok:"):]

	before := balance(payee)
	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Capture(cross(cur), key); got != "ok" {
		t.Fatalf("got %q", got)
	}
	if got := HoldState(key); got != "captured 300 "+payee.String() {
		t.Fatalf("got %q", got)
	}
	if got := balance(payee) - before; got != 300 {
		t.Fatalf("the payee is paid the hold, got %d", got)
	}
	if got := Capture(cross(cur), key); got != "bad_state" {
		t.Fatalf("a hold is captured once, got %q", got)
	}
}

func TestCaptureToARealmPayee(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	key := authorizeFor(cur, gid, shop, 400, "p-shop", time.Now().Unix()+3600)[len("ok:"):]

	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Capture(cross(cur), key); got != "unauthorized" {
		t.Fatalf("a user is not the realm payee, got %q", got)
	}
	before := balance(chain.PackageAddress(shop))
	testing.SetRealm(testing.NewCodeRealm(shop))
	if got := Capture(cross(cur), key); got != "ok" {
		t.Fatalf("got %q", got)
	}
	if got := balance(chain.PackageAddress(shop)) - before; got != 400 {
		t.Fatalf("the realm payee is paid at its package address, got %d", got)
	}
}

func TestCaptureAfterTheDeadlineIsExpired(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	deadline := time.Now().Unix() + 60
	key := authorizeFor(cur, gid, payee.String(), 300, "p-late", deadline)[len("ok:"):]

	setNow(deadline)
	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Capture(cross(cur), key); got != "expired" {
		t.Fatalf("got %q", got)
	}
}

func TestReclaimAfterTheDeadline(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	deadline := time.Now().Unix() + 60
	key := authorizeFor(cur, gid, payee.String(), 300, "p-r", deadline)[len("ok:"):]

	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Reclaim(cross(cur), key); got != "bad_state" {
		t.Fatalf("a hold is not reclaimed before its deadline, got %q", got)
	}
	setNow(deadline)
	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Reclaim(cross(cur), key); got != "ok" {
		t.Fatalf("anyone reclaims after the deadline, got %q", got)
	}
	if got := HoldState(key); got != "reclaimed 300 "+payee.String() {
		t.Fatalf("got %q", got)
	}
	if Free(gid) != 1000 {
		t.Fatalf("a reclaim returns the hold to its budget, free %d", Free(gid))
	}
	if got := Reclaim(cross(cur), key); got != "bad_state" {
		t.Fatalf("a hold is reclaimed once, got %q", got)
	}
}

func TestWithdrawFreeFundsOnly(cur realm, t *testing.T) {
	gid := open(cur, 1000)
	authorize(cur, gid, 300, "p-w")

	testing.SetRealm(testing.NewUserRealm(payee))
	if got := Withdraw(cross(cur), gid, 100); got != "unauthorized" {
		t.Fatalf("only the owner withdraws, got %q", got)
	}
	testing.SetRealm(testing.NewUserRealm(payer))
	if got := Withdraw(cross(cur), gid, 701); got != "budget_exceeded" {
		t.Fatalf("held funds are not withdrawn, got %q", got)
	}
	before := balance(payer)
	if got := Withdraw(cross(cur), gid, 700); got != "ok" {
		t.Fatalf("got %q", got)
	}
	if got := balance(payer) - before; got != 700 {
		t.Fatalf("the owner is paid, got %d", got)
	}
	if Free(gid) != 0 {
		t.Fatalf("free %d", Free(gid))
	}
}
