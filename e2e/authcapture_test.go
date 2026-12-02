package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/gnolang/gno/gno.land/pkg/integration"
	"github.com/gnolang/gno/gno.land/pkg/sdk/vm"
	"github.com/gnolang/gno/tm2/pkg/amino"
	rpcclient "github.com/gnolang/gno/tm2/pkg/bft/rpc/client"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/rogpeppe/go-internal/testscript"
	"github.com/stretchr/testify/require"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator"
	"github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/facilitator/exact"
)

// TestAuthCaptureHoldsInTheEscrowRealm settles auth-capture authorizations
// through the facilitator against a real node running the reference escrow
// realm in examples/escrow, and asserts on the realm's own state.
//
// No buyer or seller mechanism speaks auth-capture yet, so the scenarios sign
// the Authorize call here and post it to /settle the way a seller forwards a
// buyer's payment.
func TestAuthCaptureHoldsInTheEscrowRealm(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	escrowDir := filepath.Join(wd, "..", "examples", "escrow")

	params := testscript.Params{
		Dir: "testdata/authcapture",
		// loadpkg reads a package from inside the script's work directory only,
		// so each script gets its own copy of the realm at $WORK/escrow.
		Setup: func(env *testscript.Env) error {
			return os.CopyFS(filepath.Join(env.WorkDir, "escrow"), os.DirFS(escrowDir))
		},
		Cmds: map[string]func(ts *testscript.TestScript, neg bool, args []string){
			"x402facilitator": authCaptureFacilitatorCmd,
			"x402authorize":   authorizeCmd,
		},
	}
	writableGnoRoot(t)
	require.NoError(t, integration.SetupGnolandTestscript(t, &params))
	testscript.Run(t, params)
}

// x402facilitator stands up the facilitator against the running node, serving
// auth-capture for the escrow realms named.
func authCaptureFacilitatorCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) == 0 {
		ts.Fatalf("usage: x402facilitator <escrow-realm>...")
	}
	node := exact.NewGnoclientNode(&gnoclient.Client{RPCClient: nodeRPC(ts)})
	mechanism := authcapture.NewFacilitator(node, chainID, authcapture.Config{EscrowRealms: args})
	server := httptest.NewServer(facilitator.New(node, chainID, facilitator.WithScheme(mechanism)).Handler())
	ts.Defer(server.Close)
	ts.Setenv("FACILITATOR_URL", server.URL)
}

func nodeRPC(ts *testscript.TestScript) *rpcclient.RPCClient {
	rpcAddr := ts.Getenv("RPC_ADDR")
	if rpcAddr == "" {
		ts.Fatalf("no node is running; call gnoland start first")
	}
	rpc, err := rpcclient.NewHTTPClient(httpURL(rpcAddr))
	ts.Check(err)
	return rpc
}

// x402authorize signs, as test1, an Authorize of amount ugnot from budget gid
// for payee under paymentID, due in an hour, and posts it to the facilitator's
// /settle with the requirements it answers. It prints the facilitator's answer.
func authorizeCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 5 {
		ts.Fatalf("usage: x402authorize <escrow-realm> <gid> <payee> <amount> <paymentID>")
	}
	realm, gid, payee, amount, paymentID := args[0], args[1], args[2], args[3], args[4]
	deadline := time.Now().Add(time.Hour).Unix()

	key, err := integration.GeneratePrivKeyFromMnemonic(integration.DefaultAccount_Seed, "", 0, 0)
	ts.Check(err)
	client := &gnoclient.Client{RPCClient: nodeRPC(ts)}
	acc, _, err := client.QueryAccount(key.PubKey().Address())
	ts.Check(err)

	tx := std.Tx{
		Msgs: []std.Msg{vm.MsgCall{
			Caller:     key.PubKey().Address(),
			MaxDeposit: std.MustParseCoins("500000ugnot"),
			PkgPath:    realm,
			Func:       "Authorize",
			Args:       []string{gid, payee, amount, paymentID, strconv.FormatInt(deadline, 10), ""},
		}},
		Fee: std.NewFee(10_000_000, std.MustParseCoin("1000000ugnot")),
	}
	signBytes, err := tx.GetSignBytes(chainID, acc.AccountNumber, acc.Sequence)
	ts.Check(err)
	signature, err := key.Sign(signBytes)
	ts.Check(err)
	tx.Signatures = []std.Signature{{PubKey: key.PubKey(), Signature: signature}}
	raw, err := amino.Marshal(tx)
	ts.Check(err)

	requirements := types.PaymentRequirements{
		Scheme:            "auth-capture",
		Network:           network,
		Amount:            amount,
		Asset:             "ugnot",
		PayTo:             payee,
		MaxTimeoutSeconds: 60,
		Extra: map[string]any{
			"assetTransferMethod": "realm-call",
			"paymentFlow":         "escrow",
			"operatorType":        "custom",
			"captureMode":         "deferred",
			"escrowRealm":         realm,
			"paymentId":           paymentID,
			"captureDeadline":     deadline,
		},
	}
	body, err := json.Marshal(settleRequest{
		X402Version:         2,
		PaymentRequirements: requirements,
		PaymentPayload: types.PaymentPayload{
			X402Version: 2,
			Accepted:    requirements,
			Payload:     map[string]any{"transaction": base64.StdEncoding.EncodeToString(raw)},
		},
	})
	ts.Check(err)

	resp, err := http.Post(ts.Getenv("FACILITATOR_URL")+"/settle", "application/json", bytes.NewReader(body))
	ts.Check(err)
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	ts.Check(err)
	if resp.StatusCode != http.StatusOK {
		ts.Fatalf("x402authorize: HTTP %d: %s", resp.StatusCode, answer)
	}
	_, err = ts.Stdout().Write(answer)
	ts.Check(err)
}
