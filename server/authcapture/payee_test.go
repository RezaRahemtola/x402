package authcapture_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/amino"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/crypto/secp256k1"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gnolang/x402/server/authcapture"
)

const testChainID = "test14"

// payeeNode is the chain a payee's call goes to: one account, and a delivery
// answering with result or failing with deliverErr.
//
// A delivery advances the account's sequence, as a block executing the call
// does.
type payeeNode struct {
	result     []byte
	deliverErr error

	mu      sync.Mutex
	account std.BaseAccount
	sent    [][]byte
}

func (n *payeeNode) Account(_ context.Context, addr crypto.Address) (std.Account, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if addr != n.account.Address {
		return nil, errors.New("no such account")
	}
	acc := n.account
	return &acc, nil
}

func (n *payeeNode) Broadcast(tx []byte) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, tx)
	return "feed", nil
}

func (n *payeeNode) AwaitResult(_ context.Context, hash string) ([]byte, error) {
	if hash != "feed" {
		return nil, errors.New("unknown transaction")
	}
	time.Sleep(10 * time.Millisecond)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.account.Sequence++
	return n.result, n.deliverErr
}

func newPayee(t *testing.T, result string) (*authcapture.Payee, *payeeNode, crypto.PrivKey) {
	t.Helper()
	key := secp256k1.GenPrivKey()
	node := &payeeNode{
		account: std.BaseAccount{Address: key.PubKey().Address(), AccountNumber: 7, Sequence: 3},
		result:  []byte(result),
	}
	return &authcapture.Payee{Signer: key, Node: node, ChainID: testChainID, EscrowRealm: testRealm}, node, key
}

func TestCaptureCallsTheRealmAsThePayee(t *testing.T) {
	payee, node, key := newPayee(t, "(\"ok\" string)\n\n")

	hash, err := payee.Capture(context.Background(), "1/order-1")

	require.NoError(t, err)
	assert.Equal(t, "feed", hash)
	require.Len(t, node.sent, 1)
	var tx std.Tx
	require.NoError(t, amino.Unmarshal(node.sent[0], &tx))
	require.Len(t, tx.Msgs, 1)
	call, ok := tx.Msgs[0].(vm.MsgCall)
	require.True(t, ok)
	assert.Equal(t, key.PubKey().Address(), call.Caller)
	assert.Equal(t, testRealm, call.PkgPath)
	assert.Equal(t, "Capture", call.Func)
	assert.Equal(t, []string{"1/order-1"}, call.Args)
	assert.Empty(t, call.Send)
	assert.NotEmpty(t, call.MaxDeposit)

	require.Len(t, tx.Signatures, 1)
	signBytes, err := tx.GetSignBytes(testChainID, 7, 3)
	require.NoError(t, err)
	assert.True(t, key.PubKey().VerifyBytes(signBytes, tx.Signatures[0].Signature))
}

func TestVoidCallsVoid(t *testing.T) {
	payee, node, _ := newPayee(t, "(\"ok\" string)\n\n")

	_, err := payee.Void(context.Background(), "1/order-1")

	require.NoError(t, err)
	var tx std.Tx
	require.NoError(t, amino.Unmarshal(node.sent[0], &tx))
	assert.Equal(t, "Void", tx.Msgs[0].(vm.MsgCall).Func)
}

// A refusal the realm answered names its reason, with the transaction whose
// fee was paid.
func TestARefusedCaptureSaysWhy(t *testing.T) {
	payee, _, _ := newPayee(t, "(\"expired\" string)\n\n")

	hash, err := payee.Capture(context.Background(), "1/order-1")

	refused, ok := errors.AsType[*authcapture.RefusedError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "expired", refused.Reason)
	assert.Equal(t, "feed", refused.Transaction)
	assert.Equal(t, "feed", hash)
}

func TestAnAbortedCaptureIsAnError(t *testing.T) {
	payee, node, _ := newPayee(t, "")
	node.deliverErr = errors.New("out of gas")

	hash, err := payee.Capture(context.Background(), "1/order-1")

	assert.ErrorContains(t, err, "out of gas")
	assert.Equal(t, "feed", hash)
}

func TestAnUnreadableAnswerIsAnError(t *testing.T) {
	payee, _, _ := newPayee(t, "(1 int64)\n\n")

	_, err := payee.Capture(context.Background(), "1/order-1")

	assert.Error(t, err)
	_, refused := errors.AsType[*authcapture.RefusedError](err)
	assert.False(t, refused)
}

// Concurrent calls sign successive sequences: two over one sequence would
// see one refused by the chain.
func TestConcurrentCallsSignSuccessiveSequences(t *testing.T) {
	payee, node, key := newPayee(t, "(\"ok\" string)\n\n")

	var wg sync.WaitGroup
	for _, hold := range []string{"1/a", "1/b"} {
		wg.Go(func() {
			_, err := payee.Capture(context.Background(), hold)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	require.Len(t, node.sent, 2)
	var sequences []uint64
	for _, raw := range node.sent {
		var tx std.Tx
		require.NoError(t, amino.Unmarshal(raw, &tx))
		for _, seq := range []uint64{3, 4} {
			signBytes, err := tx.GetSignBytes(testChainID, 7, seq)
			require.NoError(t, err)
			if key.PubKey().VerifyBytes(signBytes, tx.Signatures[0].Signature) {
				sequences = append(sequences, seq)
			}
		}
	}
	assert.ElementsMatch(t, []uint64{3, 4}, sequences)
}

func TestAPayeeNamesItsChainAndRealm(t *testing.T) {
	payee, node, _ := newPayee(t, "(\"ok\" string)\n\n")
	payee.EscrowRealm = ""

	_, err := payee.Capture(context.Background(), "1/a")

	assert.Error(t, err)
	assert.Empty(t, node.sent)
}
