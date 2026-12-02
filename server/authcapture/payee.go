package authcapture

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/amino"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/std"

	"github.com/gnolang/x402/internal/gnotx"
)

// Signer holds the payee's key. A crypto.PrivKey is one, and so is what
// client/exact/keybase returns for a key gnokey keeps.
type Signer interface {
	PubKey() crypto.PubKey
	Sign(msg []byte) ([]byte, error)
}

// Node is the chain access a payee's call needs: its account's number and
// sequence, the broadcast, and the call's result once a block executed it.
type Node interface {
	Account(ctx context.Context, addr crypto.Address) (std.Account, error)

	// Broadcast and AwaitResult are gnotx.Node's: see GnoclientNode.
	Broadcast(tx []byte) (hash string, err error)
	AwaitResult(ctx context.Context, hash string) (result []byte, err error)
}

// NewNode adapts a gnoclient.Client to the chain access a Payee calls
// through. The client needs no signer: the Payee signs.
func NewNode(cli *gnoclient.Client) Node {
	return gnoclientNode{GnoclientNode: gnotx.NewGnoclientNode(cli), cli: cli}
}

type gnoclientNode struct {
	*gnotx.GnoclientNode
	cli *gnoclient.Client
}

func (n gnoclientNode) Account(_ context.Context, addr crypto.Address) (std.Account, error) {
	acc, _, err := n.cli.QueryAccount(addr)
	if err != nil {
		return nil, err
	}
	return acc, nil
}

// DefaultFee is what a Payee's call offers when its Fee is zero: the gas and
// the margin a payment's fee uses, 10M gas at twice onyx-1's 1ugnot per 1000
// gas. A capture uses about a fifth of that gas. The chain keeps the whole fee.
var DefaultFee = std.NewFee(10_000_000, std.Coin{Denom: "ugnot", Amount: 20_000})

// maxDeposit caps the storage deposit a call may lock. Settling a hold
// rewrites a state word, so the cap is never approached; an empty MaxDeposit
// would let the call lock the chain's default instead.
var maxDeposit = std.Coins{{Denom: "ugnot", Amount: 1_000_000}}

// Payee captures and voids the holds placed for an address payee, signing
// as that address. A realm payee calls Capture and Void from its own code
// instead: the escrow realm takes a realm payee's calls only from that realm.
//
// Its calls run one at a time, from reading the account's sequence to the
// block executing the call: two signed over one sequence would see one
// refused. Use one Payee per key, and do not copy it.
type Payee struct {
	Signer      Signer
	Node        Node
	ChainID     string
	EscrowRealm string

	// Fee is what each call offers; zero means DefaultFee.
	Fee std.Fee

	mu sync.Mutex
}

// RefusedError is a call the escrow realm answered with a reason code rather
// than "ok". Its transaction executed, and its fee was paid.
type RefusedError struct {
	Func, HoldID, Reason, Transaction string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("x402: escrow %s of hold %s refused: %s (transaction %s)", e.Func, e.HoldID, e.Reason, e.Transaction)
}

// Capture pays hold holdID to the payee and returns the transaction's hash.
func (p *Payee) Capture(ctx context.Context, holdID string) (string, error) {
	return p.call(ctx, "Capture", holdID)
}

// Void releases hold holdID back into the payer's budget and returns the
// transaction's hash.
func (p *Payee) Void(ctx context.Context, holdID string) (string, error) {
	return p.call(ctx, "Void", holdID)
}

// call signs and broadcasts fn(holdID) on the escrow realm, and waits for the
// block that executes it. Once broadcast, the hash is returned with any error.
func (p *Payee) call(ctx context.Context, fn, holdID string) (string, error) {
	if p.ChainID == "" || p.EscrowRealm == "" {
		return "", errors.New("x402: a payee names its chain id and escrow realm")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pub := p.Signer.PubKey()
	caller := pub.Address()
	acc, err := p.Node.Account(ctx, caller)
	if err != nil {
		return "", fmt.Errorf("x402: read the account of %s: %w", caller, err)
	}
	if acc == nil {
		return "", fmt.Errorf("x402: the node answered with no account for %s", caller)
	}
	fee := p.Fee
	if fee.GasWanted == 0 {
		fee = DefaultFee
	}
	tx := std.Tx{
		Msgs: []std.Msg{vm.MsgCall{
			Caller: caller, PkgPath: p.EscrowRealm, Func: fn, Args: []string{holdID},
			MaxDeposit: maxDeposit,
		}},
		Fee: fee,
	}
	signBytes, err := tx.GetSignBytes(p.ChainID, acc.GetAccountNumber(), acc.GetSequence())
	if err != nil {
		return "", fmt.Errorf("x402: build the sign doc: %w", err)
	}
	signature, err := p.Signer.Sign(signBytes)
	if err != nil {
		return "", fmt.Errorf("x402: sign the %s: %w", fn, err)
	}
	tx.Signatures = []std.Signature{{PubKey: pub, Signature: signature}}
	raw, err := amino.Marshal(tx)
	if err != nil {
		return "", fmt.Errorf("x402: encode the %s: %w", fn, err)
	}
	hash, err := p.Node.Broadcast(raw)
	if err != nil {
		return "", fmt.Errorf("x402: broadcast the %s of hold %s: %w", fn, holdID, err)
	}

	ctx, cancel := context.WithDeadline(ctx, gnotx.DeliveryDeadline(ctx, time.Now()))
	defer cancel()
	result, err := p.Node.AwaitResult(ctx, hash)
	if err != nil {
		return hash, fmt.Errorf("x402: %s of hold %s in transaction %s: %w", fn, holdID, hash, err)
	}
	answer, ok := answerOf(result)
	if !ok {
		return hash, fmt.Errorf("x402: %s of hold %s answered %q, not a reason code", fn, holdID, result)
	}
	if answer != "ok" {
		return hash, &RefusedError{Func: fn, HoldID: holdID, Reason: answer, Transaction: hash}
	}
	return hash, nil
}

// answerOf reads the one string a realm call returned, which gno renders as
// ("<quoted>" string).
func answerOf(data []byte) (string, bool) {
	s := strings.TrimRight(string(data), "\n")
	inner, ok := strings.CutPrefix(s, "(")
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, " string)")
	if !ok {
		return "", false
	}
	v, err := strconv.Unquote(inner)
	return v, err == nil
}
