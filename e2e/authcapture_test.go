package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
// and asserts on the realm's own state: signed here and posted straight to
// the facilitator's /settle, and paid by the TypeScript client, as an account
// and as a session, to a seller running server/authcapture, which captures and
// voids the holds it was paid with.
func TestAuthCaptureHoldsInTheEscrowRealm(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	escrowDir := filepath.Join(wd, "..", "examples", "escrow")
	buyer := filepath.Join(wd, "authcapture_buyer.mjs")
	_, err = os.Stat(buyer)
	require.NoError(t, err, "the auth-capture buyer is committed, so this path is wrong")
	clientBuilt := filepath.Join(wd, "..", "client", "dist", "auth-capture", "client.mjs")

	params := testscript.Params{
		Dir: "testdata/authcapture",
		// loadpkg reads a package from inside the script's work directory only,
		// so each script gets its own copy of the realm at $WORK/escrow.
		Setup: func(env *testscript.Env) error {
			env.Setenv("X402_AUTHCAPTURE_BUYER", buyer)
			return os.CopyFS(filepath.Join(env.WorkDir, "escrow"), os.DirFS(escrowDir))
		},
		// [jsclient] holds when the client x402buy imports is built: building it
		// needs npm, which a Go-only checkout may lack, so a scenario that buys
		// with it skips without one.
		Condition: func(cond string) (bool, error) {
			if cond != "jsclient" {
				return false, fmt.Errorf("unknown condition %q", cond)
			}
			_, err := os.Stat(clientBuilt)
			return err == nil, nil
		},
		Cmds: map[string]func(ts *testscript.TestScript, neg bool, args []string){
			"x402facilitator": authCaptureFacilitatorCmd,
			"x402authorize":   authorizeCmd,
			"x402seller":      authCaptureSellerCmd,
			"x402buy":         authCaptureBuyCmd,
			"x402repay":       authCaptureRepayCmd,
			"x402replay":      authCaptureReplayCmd,
			"x402payee":       authCapturePayeeCmd,
			"x402waitpast":    waitPastCmd,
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
// for payee under paymentID, due in an hour or in the seconds given, and posts
// it to the facilitator's /settle with the requirements it answers. It prints
// the facilitator's answer and sets HOLD_DEADLINE to the deadline, in Unix
// seconds.
func authorizeCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || (len(args) != 5 && len(args) != 6) {
		ts.Fatalf("usage: x402authorize <escrow-realm> <gid> <payee> <amount> <paymentID> [<due-in-seconds>]")
	}
	realm, gid, payee, amount, paymentID := args[0], args[1], args[2], args[3], args[4]
	due := time.Hour
	if len(args) == 6 {
		seconds, err := strconv.Atoi(args[5])
		ts.Check(err)
		due = time.Duration(seconds) * time.Second
	}
	deadline := time.Now().Add(due).Unix()
	ts.Setenv("HOLD_DEADLINE", strconv.FormatInt(deadline, 10))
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

// x402seller stands up a seller of GET /answer and GET /outage at 250000ugnot
// each to seller, held in the escrow realm named, settling through the
// facilitator x402facilitator started. /answer answers with the id of the hold
// paying for it; /outage fails with 503 after the hold is placed, its body the
// hold's id, as a seller whose upstream is down.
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
	mux.HandleFunc("GET /outage", func(w http.ResponseWriter, r *http.Request) {
		hold, ok := serverauthcapture.HoldFromContext(r.Context())
		if !ok {
			http.Error(w, "no hold", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, hold.ID)
	})
	facilitatorClient := x402http.NewHTTPFacilitatorClient(&x402http.FacilitatorConfig{URL: ts.Getenv("FACILITATOR_URL")})
	accepts := x402http.PaymentOptions{{
		Scheme: "auth-capture", PayTo: ts.Getenv("seller_user_addr"), Network: network,
		Price: x402.AssetAmount{Asset: "ugnot", Amount: "250000"},
	}}
	server := httptest.NewServer(serverauthcapture.Wrap(nethttpmw.X402Payment(nethttpmw.Config{
		Routes: x402http.RoutesConfig{
			"GET /answer": {Accepts: accepts},
			"GET /outage": {Accepts: accepts},
		},
		Facilitator:            serverauthcapture.RelayApprovals(facilitatorClient),
		Schemes:                []nethttpmw.SchemeConfig{{Network: network, Server: scheme}},
		SyncFacilitatorOnStart: true,
	})(mux)))
	ts.Defer(server.Close)
	ts.Setenv("SELLER_URL", server.URL)
	ts.Setenv("ESCROW_REALM", args[0])
}

// x402buy buys GET /answer, or the route given, from the seller x402seller
// started with the TypeScript client, authorizing from budget gid: as test1,
// or as the session key X402_MNEMONIC under X402_SESSION_MASTER when both are
// set. It prints the buyer's report, sets HOLD_ID to the body of an answer the
// resource gave, and keeps the PAYMENT-SIGNATURE sent and the offer it
// accepted for x402replay and x402repay.
func authCaptureBuyCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 1 || len(args) > 2 {
		ts.Fatalf("usage: x402buy <gid> [/route]")
	}
	route := "/answer"
	if len(args) == 2 {
		route = args[1]
	}
	cmd := exec.Command("node", ts.Getenv("X402_AUTHCAPTURE_BUYER"))
	cmd.Env = append(os.Environ(),
		"X402_SELLER_URL="+ts.Getenv("SELLER_URL")+route,
		"X402_GNO_RPC="+ts.Getenv("RPC_ADDR"),
		"X402_GRANT="+args[0],
		"X402_ESCROW_REALM="+ts.Getenv("ESCROW_REALM"),
		"X402_MNEMONIC="+ts.Getenv("X402_MNEMONIC"),
		"X402_SESSION_MASTER="+ts.Getenv("X402_SESSION_MASTER"),
	)
	cmd.Stderr = ts.Stderr()
	out, err := cmd.Output()
	ts.Check(err)
	_, err = ts.Stdout().Write(append(out, '\n'))
	ts.Check(err)

	var report struct {
		Status    int    `json:"status"`
		Body      string `json:"body"`
		Signature string `json:"signature"`
	}
	ts.Check(json.Unmarshal(out, &report))
	// A 402 is the middleware's answer: the resource did not run.
	if report.Status != http.StatusPaymentRequired {
		ts.Setenv("HOLD_ID", report.Body)
	}
	// A buyer that sent no payment leaves nothing to replay.
	if report.Signature == "" {
		return
	}
	ts.Setenv("LAST_SIGNATURE", report.Signature)
	sent, err := base64.StdEncoding.DecodeString(report.Signature)
	ts.Check(err)
	var payload types.PaymentPayload
	ts.Check(json.Unmarshal(sent, &payload))
	offer, err := json.Marshal(payload.Accepted)
	ts.Check(err)
	ts.Setenv("LAST_OFFER", string(offer))
}

// x402repay pays the offer x402buy paid last once more from test1's budget
// gid, in a fresh transaction signed here. It prints the answer's status, body
// and receipt.
func authCaptureRepayCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: x402repay <gid>")
	}
	var offer types.PaymentRequirements
	ts.Check(json.Unmarshal([]byte(ts.Getenv("LAST_OFFER")), &offer))
	deadline, ok := offer.Extra["captureDeadline"].(float64)
	if !ok {
		ts.Fatalf("x402repay: the offer names no capture deadline")
	}
	transaction := signAuthorize(ts, offer.Extra["escrowRealm"].(string), args[0], offer.PayTo, offer.Amount,
		offer.Extra["paymentId"].(string), strconv.FormatInt(int64(deadline), 10))
	payload, err := json.Marshal(types.PaymentPayload{
		X402Version: 2, Accepted: offer, Payload: map[string]any{"transaction": transaction},
	})
	ts.Check(err)
	sendPayment(ts, ts.Getenv("SELLER_URL")+"/answer", base64.StdEncoding.EncodeToString(payload))
}

// x402replay sends the PAYMENT-SIGNATURE x402buy sent last once more, and
// prints the answer's status, body and receipt.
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

// x402waitpast waits until the wall clock is a second past the Unix time
// given, so a block committed after it carries a later time.
func waitPastCmd(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: x402waitpast <unix-seconds>")
	}
	deadline, err := strconv.ParseInt(args[0], 10, 64)
	ts.Check(err)
	time.Sleep(time.Until(time.Unix(deadline+1, 0)))
}

// x402payee captures or voids a hold in the escrow realm as seller. Negated,
// it expects the realm to refuse, and prints the reason.
func authCapturePayeeCmd(ts *testscript.TestScript, neg bool, args []string) {
	if len(args) != 3 || (args[0] != "capture" && args[0] != "void") {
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
	if neg {
		var refused *serverauthcapture.RefusedError
		if !errors.As(err, &refused) {
			ts.Fatalf("x402payee: want a refusal, got %v", err)
		}
		_, err = fmt.Fprintf(ts.Stdout(), "refused %s\n", refused.Reason)
		ts.Check(err)
		return
	}
	ts.Check(err)
	_, err = fmt.Fprintf(ts.Stdout(), "%s %s\n", args[0], hash)
	ts.Check(err)
}
