package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	x402 "github.com/x402-foundation/x402/go/v2"
	x402http "github.com/x402-foundation/x402/go/v2/http"
	nethttpmw "github.com/x402-foundation/x402/go/v2/http/nethttp"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/gnolang/x402/facilitator"
	"github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/facilitator/exact"
	serverauthcapture "github.com/gnolang/x402/server/authcapture"
)

// TestAuthCaptureHoldsInTheEscrowRealm settles auth-capture authorizations
// against a real node running the reference escrow realm in examples/escrow,
// and asserts on the realm's own state: posted straight to the facilitator's
// /settle, and paid to a seller running server/authcapture, which captures
// and voids the holds it was paid with.
//
// No buyer mechanism speaks auth-capture yet, so the scenarios sign the
// Authorize call here.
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
			"x402seller":      authCaptureSellerCmd,
			"x402pay":         authCapturePayCmd,
			"x402replay":      authCaptureReplayCmd,
			"x402payee":       authCapturePayeeCmd,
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
	transaction := signAuthorize(ts, realm, gid, payee, amount, paymentID, strconv.FormatInt(deadline, 10))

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
			Payload:     map[string]any{"transaction": transaction},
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

// signAuthorize signs, as test1, a call to realm's Authorize with args and an
// empty ref, and returns it as a payload's base64 transaction.
func signAuthorize(ts *testscript.TestScript, realm string, args ...string) string {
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
			Args:       append(args, ""),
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
	return base64.StdEncoding.EncodeToString(raw)
}

// x402seller stands up a seller of GET /answer at 250000ugnot to seller,
// held in the escrow realm named, settling through the facilitator
// x402facilitator started. The answer is the id of the hold paying for it.
func authCaptureSellerCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: x402seller <escrow-realm>")
	}
	scheme, err := serverauthcapture.NewScheme(serverauthcapture.Config{EscrowRealm: args[0]})
	ts.Check(err)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /answer", func(w http.ResponseWriter, r *http.Request) {
		hold, ok := serverauthcapture.HoldFromContext(r.Context())
		if !ok {
			http.Error(w, "no hold", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, hold.ID)
	})
	facilitatorClient := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: ts.Getenv("FACILITATOR_URL")})
	server := httptest.NewServer(serverauthcapture.Wrap(nethttpmw.X402Payment(nethttpmw.Config{
		Routes: x402http.RoutesConfig{
			"GET /answer": {Accepts: x402http.PaymentOptions{{
				Scheme: "auth-capture", PayTo: ts.Getenv("seller_user_addr"), Network: network,
				Price: x402.AssetAmount{Asset: "ugnot", Amount: "250000"},
			}}},
		},
		Facilitator:            serverauthcapture.RelayApprovals(facilitatorClient),
		Schemes:                []nethttpmw.SchemeConfig{{Network: network, Server: scheme}},
		SyncFacilitatorOnStart: true,
	})(mux)))
	ts.Defer(server.Close)
	ts.Setenv("SELLER_URL", server.URL)
}

// x402pay buys GET /answer from the seller x402seller started, paying from
// test1's budget gid: it reads the offer, signs an Authorize for exactly its
// terms and sends it. With -again it pays the offer it paid last time instead,
// in a fresh transaction. It prints the answer's status, body and receipt,
// sets HOLD_ID to the body of an answer that was served, and keeps the
// PAYMENT-SIGNATURE it sent for x402replay.
func authCapturePayCmd(ts *testscript.TestScript, neg bool, args []string) {
	again := len(args) == 2 && args[0] == "-again"
	if neg || !(len(args) == 1 || again) {
		ts.Fatalf("usage: x402pay [-again] <gid>")
	}
	gid := args[len(args)-1]
	url := ts.Getenv("SELLER_URL") + "/answer"

	var offer types.PaymentRequirements
	if again {
		ts.Check(json.Unmarshal([]byte(ts.Getenv("LAST_OFFER")), &offer))
	} else {
		unpaid, err := http.Get(url)
		ts.Check(err)
		ts.Check(unpaid.Body.Close())
		if unpaid.StatusCode != http.StatusPaymentRequired {
			ts.Fatalf("x402pay: unpaid request answered %d", unpaid.StatusCode)
		}
		terms, err := base64.StdEncoding.DecodeString(unpaid.Header.Get("PAYMENT-REQUIRED"))
		ts.Check(err)
		var required x402.PaymentRequired
		ts.Check(json.Unmarshal(terms, &required))
		offer = required.Accepts[0]
		raw, err := json.Marshal(offer)
		ts.Check(err)
		ts.Setenv("LAST_OFFER", string(raw))
	}
	deadline, ok := offer.Extra["captureDeadline"].(float64)
	if !ok {
		ts.Fatalf("x402pay: the offer names no capture deadline")
	}

	transaction := signAuthorize(ts, offer.Extra["escrowRealm"].(string), gid, offer.PayTo, offer.Amount,
		offer.Extra["paymentId"].(string), strconv.FormatInt(int64(deadline), 10))
	payload, err := json.Marshal(types.PaymentPayload{
		X402Version: 2, Accepted: offer, Payload: map[string]any{"transaction": transaction},
	})
	ts.Check(err)
	signature := base64.StdEncoding.EncodeToString(payload)
	ts.Setenv("LAST_SIGNATURE", signature)
	sendPayment(ts, url, signature)
}

// x402replay sends the PAYMENT-SIGNATURE x402pay sent last once more, and
// prints the answer as x402pay does.
func authCaptureReplayCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 0 {
		ts.Fatalf("usage: x402replay")
	}
	sendPayment(ts, ts.Getenv("SELLER_URL")+"/answer", ts.Getenv("LAST_SIGNATURE"))
}

func sendPayment(ts *testscript.TestScript, url, signature string) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	ts.Check(err)
	req.Header.Set("PAYMENT-SIGNATURE", signature)
	paid, err := http.DefaultClient.Do(req)
	ts.Check(err)
	defer paid.Body.Close()
	body, err := io.ReadAll(paid.Body)
	ts.Check(err)
	receipt, err := base64.StdEncoding.DecodeString(paid.Header.Get("PAYMENT-RESPONSE"))
	ts.Check(err)

	if paid.StatusCode == http.StatusOK {
		ts.Setenv("HOLD_ID", string(body))
	}
	_, err = fmt.Fprintf(ts.Stdout(), "status %d\nbody %s\nreceipt %s\n", paid.StatusCode, body, receipt)
	ts.Check(err)
}

// x402payee captures or voids a hold in the escrow realm as seller.
func authCapturePayeeCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 3 || (args[0] != "capture" && args[0] != "void") {
		ts.Fatalf("usage: x402payee capture|void <escrow-realm> <hold-id>")
	}
	key, err := integration.GeneratePrivKeyFromMnemonic(ts.Getenv("seller_user_seed"), "", 0, 0)
	ts.Check(err)
	payee := &serverauthcapture.Payee{
		Signer:      key,
		Node:        serverauthcapture.NewNode(&gnoclient.Client{RPCClient: nodeRPC(ts)}),
		ChainID:     chainID,
		EscrowRealm: args[1],
	}
	settle := payee.Capture
	if args[0] == "void" {
		settle = payee.Void
	}
	hash, err := settle(context.Background(), args[2])
	ts.Check(err)
	_, err = fmt.Fprintf(ts.Stdout(), "%s %s\n", args[0], hash)
	ts.Check(err)
}
