package gnotx_test

import (
	"context"
	"errors"
	"testing"

	gnoclient "github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/tm2/pkg/amino"
	abci "github.com/gnolang/gno/tm2/pkg/bft/abci/types"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"
	ctypes "github.com/gnolang/gno/tm2/pkg/bft/rpc/core/types"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gnolang/x402/internal/gnotx"
)

// stubRPCClient answers a transaction lookup or a query and nothing else; any
// other call is a nil-interface panic naming the method the test did not expect.
type stubRPCClient struct {
	rpcclient.Client
	tx        func() (*ctypes.ResultTx, error)
	abciQuery func() (*ctypes.ResultABCIQuery, error)
}

func (s stubRPCClient) Tx(context.Context, []byte) (*ctypes.ResultTx, error) { return s.tx() }

func (s stubRPCClient) ABCIQuery(context.Context, string, []byte) (*ctypes.ResultABCIQuery, error) {
	return s.abciQuery()
}

// simulated is a simulate query answered with deliver.
func simulated(t *testing.T, deliver abci.ResponseDeliverTx) func() (*ctypes.ResultABCIQuery, error) {
	t.Helper()
	value, err := amino.Marshal(deliver)
	require.NoError(t, err)
	return func() (*ctypes.ResultABCIQuery, error) {
		return &ctypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: value}}, nil
	}
}

// TestGnoclientNode_SimulateCallReturnsTheResult pins what a realm call answers
// under simulation: the delivery's data, which holds the called function's
// return values.
func TestGnoclientNode_SimulateCallReturnsTheResult(t *testing.T) {
	node := gnotx.NewGnoclientNode(&gnoclient.Client{RPCClient: stubRPCClient{
		abciQuery: simulated(t, abci.ResponseDeliverTx{ResponseBase: abci.ResponseBase{Data: []byte(`("ok:1/p" string)` + "\n\n")}}),
	}})

	result, err := node.SimulateCall(&std.Tx{})

	require.NoError(t, err)
	assert.Equal(t, `("ok:1/p" string)`+"\n\n", string(result))
}

// TestGnoclientNode_SimulateCallReportsTheChainsRefusal pins that a call the VM
// aborted is the chain's own answer, as for Simulate.
func TestGnoclientNode_SimulateCallReportsTheChainsRefusal(t *testing.T) {
	node := gnotx.NewGnoclientNode(&gnoclient.Client{RPCClient: stubRPCClient{
		abciQuery: simulated(t, abci.ResponseDeliverTx{ResponseBase: abci.ResponseBase{Error: std.InsufficientFundsError{}}}),
	}})

	_, err := node.SimulateCall(&std.Tx{})

	require.Error(t, err)
	assert.True(t, gnotx.ChainRefused(err))
}

// TestGnoclientNode_AwaitResultReturnsTheDeliveredResult pins that a delivered
// call answers with what the block's execution returned.
func TestGnoclientNode_AwaitResultReturnsTheDeliveredResult(t *testing.T) {
	node := gnotx.NewGnoclientNode(&gnoclient.Client{RPCClient: stubRPCClient{
		tx: func() (*ctypes.ResultTx, error) {
			return &ctypes.ResultTx{TxResult: abci.ResponseDeliverTx{ResponseBase: abci.ResponseBase{Data: []byte("result")}}}, nil
		},
	}})

	result, err := node.AwaitResult(t.Context(), "deadbeef")

	require.NoError(t, err)
	assert.Equal(t, "result", string(result))
}

// TestGnoclientNode_AwaitResultReportsAnAbortedDelivery pins that an aborted
// delivery carries no result and is the chain's own answer.
func TestGnoclientNode_AwaitResultReportsAnAbortedDelivery(t *testing.T) {
	node := gnotx.NewGnoclientNode(&gnoclient.Client{RPCClient: stubRPCClient{
		tx: func() (*ctypes.ResultTx, error) {
			return &ctypes.ResultTx{TxResult: abci.ResponseDeliverTx{
				ResponseBase: abci.ResponseBase{Error: std.SessionExpiredError{}, Data: []byte("partial")},
			}}, nil
		},
	}})

	result, err := node.AwaitResult(t.Context(), "deadbeef")

	require.Error(t, err)
	assert.True(t, gnotx.ChainRefused(err))
	assert.Nil(t, result)
}

// TestGnoclientNode_AwaitResultEndsWithItsContext pins that a transaction no
// block holds is not refused.
func TestGnoclientNode_AwaitResultEndsWithItsContext(t *testing.T) {
	node := gnotx.NewGnoclientNode(&gnoclient.Client{RPCClient: stubRPCClient{
		tx: func() (*ctypes.ResultTx, error) { return nil, errors.New("not found") },
	}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := node.AwaitResult(ctx, "deadbeef")

	require.Error(t, err)
	assert.False(t, gnotx.ChainRefused(err))
}
