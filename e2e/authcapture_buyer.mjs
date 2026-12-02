// A stock x402 client buys from a gno seller that takes auth-capture: the price
// is held in an escrow realm, out of a budget the payer opened there, before the
// resource runs. authcapture_test.go's x402buy runs it in the
// testdata/authcapture scenarios.
//
// As in buyer.mjs, the gno-aware lines are the register() call and the spend
// control that admits ugnot; @x402/fetch does the rest.
//
// Prints a JSON report on stdout: status, body, payer, transaction, reason,
// message and holdId, the PAYMENT-SIGNATURE it sent last, and the approval a 402 asked for.
// Diagnostics go to stderr.
import { GnoJSONRPCProvider, GnoWallet } from "@gnolang/gno-js-client";
import { decodePaymentResponseHeader, wrapFetchWithPayment, x402Client } from "@x402/fetch";

// Imported by package name, so the exports map is what this exercises.
import { AuthCaptureGnoScheme } from "@gnolang/x402/auth-capture/client";

// The well-known test1 key. This buyer only ever pays on throwaway chains.
const TEST1 =
  "source bonus chronic canvas draft south burst lottery vacant surface solve popular case indicate oppose farm nothing bullet exhibit title speed wink action roast";

function fromEnv(name) {
  const value = process.env[name];
  if (value === undefined || value === "") {
    throw new Error(`${name} must be set`);
  }
  return value;
}

const sellerURL = fromEnv("X402_SELLER_URL");
const rpcURL = fromEnv("X402_GNO_RPC").replace(/^tcp:\/\//, "http://");

const wallet = await GnoWallet.fromMnemonic(process.env.X402_MNEMONIC || TEST1);
wallet.connect(await GnoJSONRPCProvider.create(rpcURL));

const scheme = new AuthCaptureGnoScheme(wallet, {
  grantId: fromEnv("X402_GRANT"),
  escrowRealms: [fromEnv("X402_ESCROW_REALM")],
  master: process.env.X402_SESSION_MASTER || undefined,
  approverOrigin: process.env.X402_APPROVER_ORIGIN || undefined,
});
const client = new x402Client()
  .register("gno:*", scheme)
  .setSpendControls({ allowedAssets: [{ network: "gno:*", asset: "ugnot", maxAmountPerPayment: "1000000" }] });

// The payment the client sent, kept so a scenario can replay it.
let signature = "";
const recording = (input, init) => {
  const sent = new Request(input, init).headers.get("PAYMENT-SIGNATURE");
  if (sent !== null) {
    signature = sent;
  }
  return fetch(input, init);
};

console.error(`buying as ${await wallet.getAddress()}`);
const paid = await wrapFetchWithPayment(recording, client)(sellerURL);
const body = await paid.text();

let settle = {};
const settleHeader = paid.headers.get("PAYMENT-RESPONSE");
if (settleHeader !== null && settleHeader !== "") {
  settle = decodePaymentResponseHeader(settleHeader);
}
const reason = typeof settle.errorReason === "string" ? settle.errorReason : "";
console.error(`status: ${paid.status} settled: ${settle.success === true}${reason === "" ? "" : ` reason: ${reason}`}`);

process.stdout.write(
  JSON.stringify({
    status: paid.status,
    body,
    payer: settle.payer ?? "",
    transaction: settle.transaction ?? "",
    reason,
    message: typeof settle.errorMessage === "string" ? settle.errorMessage : "",
    holdId: settle.extra?.holdId ?? "",
    approval: scheme.approvalRequired(paid),
    signature,
  }),
);
