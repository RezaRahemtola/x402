// Signs the authorizations the facilitator's interop test verifies, with the
// TypeScript auth-capture mechanism in this repository, and prints the base64
// transaction its payload carries.
//
//   node sign.mjs master    authorizes from test1's own account
//   node sign.mjs session   authorizes from test1's account with a session key
//
// The mechanism is imported by package name, so it is the built client/dist a
// buyer installing the package would run. The provider answers only what a
// payment reads, with the numbers the Go test's account and the TypeScript
// test's fake provider hold, so no node is contacted and the output is
// reproducible: the capture deadline is fixed, far enough ahead that the
// client is told to admit it.
import { GnoWallet } from "@gnolang/gno-js-client";

import { AuthCaptureGnoScheme } from "@gnolang/x402/auth-capture/client";

// gno's well-known test1 key, the payer.
const TEST1 =
  "source bonus chronic canvas draft south burst lottery vacant surface solve popular case indicate oppose farm nothing bullet exhibit title speed wink action roast";
const TEST1_ADDRESS = "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5";

// A session key, public like test1's and never funded.
const SESSION =
  "dance carry grunt uphold cloth wire usage usage clock reduce surprise page destroy reopen multiply away defense promote person web cigar immense armed enough";

const DEADLINE = 4_102_444_800;
const REALM = "gno.land/r/x402/escrow";

const REQUIREMENTS = {
  scheme: "auth-capture",
  network: "gno:dev",
  asset: "ugnot",
  amount: "250000",
  payTo: "g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq",
  maxTimeoutSeconds: 60,
  extra: {
    assetTransferMethod: "realm-call",
    paymentFlow: "escrow",
    operatorType: "custom",
    captureMode: "deferred",
    escrowRealm: REALM,
    paymentId: "pay-1",
    captureDeadline: DEADLINE,
    refundDeadline: DEADLINE,
    ref: "ref-1",
  },
};

// test1's account at number 12, sequence 7; the session account under it at
// 34, 3; onyx-1's gas price.
const provider = {
  getAccount: async (address) => ({
    BaseAccount: { address, coins: "", public_key: null, account_number: "12", sequence: "7" },
  }),
  getSession: async (master, session) => ({
    address: session,
    master_address: master,
    allow_paths: [`vm/exec:${REALM}`],
    account_number: "34",
    sequence: "3",
  }),
  getGasPrice: async () => ({ amount: 1, denom: "ugnot", gas: 1000 }),
};

const kind = process.argv[2];
if (kind !== "master" && kind !== "session") {
  console.error("usage: node sign.mjs master|session");
  process.exit(2);
}

const wallet = await GnoWallet.fromMnemonic(kind === "master" ? TEST1 : SESSION);
wallet.connect(provider);
const scheme = new AuthCaptureGnoScheme(wallet, {
  grantId: "7",
  escrowRealms: [REALM],
  maxHoldSeconds: Number.MAX_SAFE_INTEGER,
  ...(kind === "session" ? { master: TEST1_ADDRESS } : {}),
});
const { payload } = await scheme.createPaymentPayload(2, REQUIREMENTS);

console.log(payload.transaction);
