package authcapture_test

import (
	"context"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/amino"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/crypto/ed25519"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/internal/gnotx"
)

const (
	chainID   = "dev"
	payTo     = "g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq"
	realm     = "gno.land/r/x402/escrow"
	paymentID = "pay-1"
	grant     = "7"
	price     = "250000"

	accountNumber   = 7
	accountSequence = 3
)

func payerKey() crypto.PrivKey { return ed25519.GenPrivKeyFromSecret([]byte("x402-authcapture-payer")) }

func payer() string { return payerKey().PubKey().Address().String() }

// captureDeadline is a deadline the 24-hour hold window admits.
func captureDeadline() int64 { return time.Now().Add(time.Hour).Unix() }

// requirements is the offer the fixture payments answer: a 250000ugnot hold for
// payTo in realm, under paymentID, until deadline.
func requirements(deadline int64) types.PaymentRequirements {
	return types.PaymentRequirements{
		Scheme:  "auth-capture",
		Network: "gno:" + chainID,
		Amount:  price,
		Asset:   "ugnot",
		PayTo:   payTo,
		Extra: map[string]any{
			"assetTransferMethod": "realm-call",
			"paymentFlow":         "escrow",
			"operatorType":        "custom",
			"captureMode":         "deferred",
			"escrowRealm":         realm,
			"paymentId":           paymentID,
			"ref":                 "ref-1",
			// A number decoded from JSON, as the engine hands it over.
			"captureDeadline": float64(deadline),
		},
	}
}

func paymentPayload(req types.PaymentRequirements, transaction string) types.PaymentPayload {
	return types.PaymentPayload{X402Version: 2, Accepted: req, Payload: map[string]any{"transaction": transaction}}
}

// authorizeCall is the realm call requirements(deadline) asks the payer to sign.
func authorizeCall(deadline int64) vm.MsgCall {
	return vm.MsgCall{
		Caller:     payerKey().PubKey().Address(),
		MaxDeposit: std.MustParseCoins("100000ugnot"),
		PkgPath:    realm,
		Func:       "Authorize",
		Args:       []string{grant, payTo, price, paymentID, strconv.FormatInt(deadline, 10), "ref-1"},
	}
}

// signedTx is the authorization for deadline, signed for real, encoded the way
// a payload carries it. mutate, when set, alters the transaction after signing.
func signedTx(t *testing.T, deadline int64, mutate func(*std.Tx)) string {
	t.Helper()
	tx := &std.Tx{
		Msgs: []std.Msg{authorizeCall(deadline)},
		Fee:  std.NewFee(10_000_000, std.MustParseCoin("20000ugnot")),
	}
	signBytes, err := tx.GetSignBytes(chainID, accountNumber, accountSequence)
	require.NoError(t, err)
	signature, err := payerKey().Sign(signBytes)
	require.NoError(t, err)
	tx.Signatures = []std.Signature{{PubKey: payerKey().PubKey(), Signature: signature}}
	if mutate != nil {
		mutate(tx)
	}
	return encode(t, *tx)
}

// resignedTx is signedTx with mutate applied before signing, so the signature
// covers the change and only the rule under test refuses it.
func resignedTx(t *testing.T, deadline int64, mutate func(*std.Tx)) string {
	t.Helper()
	tx := &std.Tx{
		Msgs: []std.Msg{authorizeCall(deadline)},
		Fee:  std.NewFee(10_000_000, std.MustParseCoin("20000ugnot")),
	}
	mutate(tx)
	signBytes, err := tx.GetSignBytes(chainID, accountNumber, accountSequence)
	require.NoError(t, err)
	signature, err := payerKey().Sign(signBytes)
	require.NoError(t, err)
	tx.Signatures = []std.Signature{{PubKey: payerKey().PubKey(), Signature: signature}}
	return encode(t, *tx)
}

func encode(t *testing.T, tx std.Tx) string {
	t.Helper()
	raw, err := amino.Marshal(tx)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// account is the on-chain account the fixture signatures verify against.
func account() gnotx.SignerAccount {
	return gnotx.SignerAccount{Account: &std.BaseAccount{
		Address:       payerKey().PubKey().Address(),
		PubKey:        payerKey().PubKey(),
		AccountNumber: accountNumber,
		Sequence:      accountSequence,
	}}
}

// realmResult is the delivery data a realm call returning s carries.
func realmResult(s string) []byte { return []byte("(" + strconv.Quote(s) + " string)\n\n") }

// node is a scripted chain. Each field sets what the matching call answers,
// and the counters record the calls that reached it.
type node struct {
	accountErr error
	simulated  []byte
	simErr     error
	hash       string
	broadcastE error
	delivered  []byte
	// delivery, when set, answers AwaitResult in place of delivered.
	delivery func(ctx context.Context) ([]byte, error)

	accountReads int
	simulates    int
	broadcasts   int
	broadcasted  []byte
	awaits       int
}

var _ authcapture.Node = (*node)(nil)

// okNode answers every call as a chain on which the hold is placed.
func okNode() *node {
	hold := realmResult("ok:" + grant + "/" + paymentID)
	return &node{simulated: hold, hash: "abc123", delivered: hold}
}

func (n *node) SignerAccount(context.Context, *std.Tx) (gnotx.SignerAccount, error) {
	n.accountReads++
	return account(), n.accountErr
}

func (n *node) SimulateCall(*std.Tx) ([]byte, error) {
	n.simulates++
	return n.simulated, n.simErr
}

func (n *node) Broadcast(tx []byte) (string, error) {
	n.broadcasts++
	n.broadcasted = tx
	if n.broadcastE != nil {
		return "", n.broadcastE
	}
	return n.hash, nil
}

func (n *node) AwaitResult(ctx context.Context, _ string) ([]byte, error) {
	n.awaits++
	if n.delivery != nil {
		return n.delivery(ctx)
	}
	return n.delivered, nil
}

func newFacilitator(n authcapture.Node, cfg authcapture.Config) *authcapture.Facilitator {
	if cfg.EscrowRealms == nil {
		cfg.EscrowRealms = []string{realm}
	}
	return authcapture.NewFacilitator(n, chainID, cfg)
}

func verify(f *authcapture.Facilitator, req types.PaymentRequirements, txB64 string) (*x402.VerifyResponse, error) {
	return f.Verify(context.Background(), paymentPayload(req, txB64), req, nil)
}

func settle(f *authcapture.Facilitator, req types.PaymentRequirements, txB64 string) (*x402.SettleResponse, error) {
	return f.Settle(context.Background(), paymentPayload(req, txB64), req, nil)
}

func encodeBytes(raw []byte) string { return base64.StdEncoding.EncodeToString(raw) }
