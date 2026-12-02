import { readFileSync } from "node:fs";

import { MsgCall, MsgEndpoint, decodeTxMessages } from "@gnolang/gno-js-client";
import { type GasPrice, Tx, Wallet, base64ToUint8Array, uint8ArrayToBase64 } from "@gnolang/tm2-js-client";
import type { PaymentRequirements } from "@x402/core/types";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { FakeGnoProvider, FakeProvider, SESSION_ACCOUNT } from "../fake-provider.js";
import {
  APPROVAL_REQUIRED,
  AuthCaptureGnoScheme,
  type AuthCaptureGnoSchemeOptions,
  approvalRequired,
} from "./client.js";

// The well-known test1 account. Nothing here is broadcast, so the key only has
// to be a valid one.
const MNEMONIC =
  "source bonus chronic canvas draft south burst lottery vacant surface solve popular case indicate oppose farm nothing bullet exhibit title speed wink action roast";
const MASTER = "g1jg8mtutu9khhfwc4nxmuhcpftf0pajdhfvsqf5";
// A session key, public like test1's and never funded.
const SESSION_MNEMONIC =
  "dance carry grunt uphold cloth wire usage usage clock reduce surprise page destroy reopen multiply away defense promote person web cigar immense armed enough";

const PAY_TO = "g1u7y667z64x2h7vc6fmpcprgey4ck233jaww9zq";
const REALM = "gno.land/r/x402/escrow";
const NOW = 1_900_000_000;
const DEADLINE = NOW + 3600;

const ONYX_GAS_PRICE: GasPrice = { amount: 1, denom: "ugnot", gas: 1000 };

function offer(
  overrides: Partial<PaymentRequirements> = {},
  extra: Record<string, unknown> = {},
): PaymentRequirements {
  return {
    scheme: "auth-capture",
    network: "gno:dev",
    amount: "250000",
    asset: "ugnot",
    payTo: PAY_TO,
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
      ...extra,
    },
    ...overrides,
  };
}

const OPTIONS: AuthCaptureGnoSchemeOptions = { grantId: "7", escrowRealms: [REALM] };

// Left unconnected: a refusal must come from the mechanism's own validation,
// before any provider is reached.
async function unconnected(options: AuthCaptureGnoSchemeOptions = OPTIONS): Promise<AuthCaptureGnoScheme> {
  return new AuthCaptureGnoScheme(await Wallet.fromMnemonic(MNEMONIC), options);
}

function transactionOf(payload: Record<string, unknown>): Tx {
  const transaction = payload["transaction"];
  if (typeof transaction !== "string") {
    throw new Error(`payload transaction is ${typeof transaction}, want string`);
  }
  return Tx.decode(base64ToUint8Array(transaction));
}

function callOf(tx: Tx): MsgCall {
  const [message] = tx.messages;
  if (message === undefined) {
    throw new Error("transaction carries no message");
  }
  return MsgCall.decode(message.value);
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW * 1000);
});

afterEach(() => {
  vi.useRealTimers();
});

describe("AuthCaptureGnoScheme options", () => {
  const refusals: Record<string, { options: AuthCaptureGnoSchemeOptions; message: RegExp }> = {
    "a negative grant id": { options: { ...OPTIONS, grantId: "-1" }, message: /grant id -1 is not a uint64/ },
    "a grant id with leading zeros": { options: { ...OPTIONS, grantId: "07" }, message: /grant id 07 is not a uint64/ },
    "a grant id past uint64": {
      options: { ...OPTIONS, grantId: "18446744073709551616" },
      message: /is not a uint64/,
    },
    "a bigint grant id past uint64": { options: { ...OPTIONS, grantId: 1n << 64n }, message: /is not a uint64/ },
    "no escrow realm": { options: { ...OPTIONS, escrowRealms: [] }, message: /no escrow realm/ },
    "a zero max fee": { options: { ...OPTIONS, maxFee: 0n }, message: /max fee 0 is not positive/ },
    "a zero max hold": { options: { ...OPTIONS, maxHoldSeconds: 0 }, message: /max hold 0 s/ },
    "a fractional max hold": { options: { ...OPTIONS, maxHoldSeconds: 1.5 }, message: /max hold 1.5 s/ },
    "an infinite max hold": { options: { ...OPTIONS, maxHoldSeconds: Infinity }, message: /max hold Infinity s/ },
    "an http approver origin off loopback": {
      options: { ...OPTIONS, approverOrigin: "http://approve.example" },
      message: /approver origin/,
    },
    "an approver origin with userinfo": {
      options: { ...OPTIONS, approverOrigin: "https://user@approve.example" },
      message: /approver origin/,
    },
    "a zero gas wanted": { options: { ...OPTIONS, gasWanted: 0n }, message: /gas wanted 0 is not positive/ },
    "a zero max deposit": { options: { ...OPTIONS, maxDeposit: 0n }, message: /max deposit 0 is not in/ },
    "a max deposit past the facilitator's cap": {
      options: { ...OPTIONS, maxDeposit: 1_000_001n },
      message: /max deposit 1000001 is not in/,
    },
    "an approver origin that is not http(s)": {
      options: { ...OPTIONS, approverOrigin: "javascript:alert(1)" },
      message: /approver origin/,
    },
    "an approver origin with a path": {
      options: { ...OPTIONS, approverOrigin: "https://approve.example/a" },
      message: /approver origin/,
    },
  };

  for (const [name, { options, message }] of Object.entries(refusals)) {
    it(`refuses ${name}`, async () => {
      await expect(unconnected(options)).rejects.toThrow(message);
    });
  }

  it("accepts a bigint grant id at the top of uint64", async () => {
    await expect(unconnected({ ...OPTIONS, grantId: (1n << 64n) - 1n })).resolves.toBeInstanceOf(
      AuthCaptureGnoScheme,
    );
  });
});

describe("AuthCaptureGnoScheme.createPaymentPayload refuses", () => {
  // Each refusal names the offer: the requirements come from the seller, and a
  // payment signed against terms the facilitator does not bind is refused later
  // for a reason the buyer cannot act on, or worse, holds funds it never meant to.
  const refusals: Record<string, { requirements: PaymentRequirements; message: RegExp }> = {
    "a network that names no gno chain": {
      requirements: offer({ network: "eip155:8453" }),
      message: /does not name a gno chain/,
    },
    "another scheme": { requirements: offer({ scheme: "exact" }), message: /scheme exact is not auth-capture/ },
    "an asset other than ugnot": { requirements: offer({ asset: "atom" }), message: /asset atom is not ugnot/ },
    "a zero amount": { requirements: offer({ amount: "0" }), message: /amount 0 is not a positive int64/ },
    "an amount with leading zeros": {
      requirements: offer({ amount: "0250000" }),
      message: /amount 0250000 is not a positive int64/,
    },
    "an amount past int64": {
      requirements: offer({ amount: "9223372036854775808" }),
      message: /is not a positive int64/,
    },
    "an empty payTo": { requirements: offer({ payTo: "" }), message: /no payTo/ },
    "another transfer method": {
      requirements: offer({}, { assetTransferMethod: "bank-send" }),
      message: /assetTransferMethod bank-send is not realm-call/,
    },
    "another flow": {
      requirements: offer({}, { paymentFlow: "authorization" }),
      message: /paymentFlow authorization is not escrow/,
    },
    "a delegated operator": {
      requirements: offer({}, { operatorType: "delegated" }),
      message: /operatorType delegated is not custom/,
    },
    "an absent operator type": {
      requirements: offer({}, { operatorType: undefined }),
      message: /operatorType undefined is not custom/,
    },
    "an immediate capture": {
      requirements: offer({}, { captureMode: "immediate" }),
      message: /captureMode immediate is not deferred/,
    },
    "an escrow realm outside the allowlist": {
      requirements: offer({}, { escrowRealm: "gno.land/r/evil/escrow" }),
      message: /escrow realm gno.land\/r\/evil\/escrow is not one this client pays into/,
    },
    "no escrow realm": {
      requirements: offer({}, { escrowRealm: undefined }),
      message: /escrow realm undefined is not one this client pays into/,
    },
    "no payment id": {
      requirements: offer({}, { paymentId: "" }),
      message: /extra.paymentId is not a non-empty string/,
    },
    "a fractional deadline": {
      requirements: offer({}, { captureDeadline: DEADLINE + 0.5 }),
      message: /captureDeadline .* is not unix seconds/,
    },
    "a deadline given as a string": {
      requirements: offer({}, { captureDeadline: String(DEADLINE) }),
      message: /captureDeadline .* is not unix seconds/,
    },
    "a deadline already passed": {
      requirements: offer({}, { captureDeadline: NOW }),
      message: /captureDeadline 1900000000 has passed/,
    },
    "a deadline past the longest hold": {
      requirements: offer({}, { captureDeadline: NOW + 86_401 }),
      message: /captureDeadline .* is more than 86400 s ahead/,
    },
    "a ref that is not a string": {
      requirements: offer({}, { ref: 42 }),
      message: /extra.ref is number, want string/,
    },
  };

  for (const [name, { requirements, message }] of Object.entries(refusals)) {
    it(name, async () => {
      const mechanism = await unconnected();
      await expect(mechanism.createPaymentPayload(2, requirements)).rejects.toThrow(message);
    });
  }

  it("a deadline past a shorter longest hold the client sets", async () => {
    const mechanism = await unconnected({ ...OPTIONS, maxHoldSeconds: 600 });
    await expect(mechanism.createPaymentPayload(2, offer())).rejects.toThrow(/is more than 600 s ahead/);
  });

  // A well-formed offer gets past validation: the next step is the provider
  // this wallet does not have.
  it("nothing in a well-formed offer and reaches signing", async () => {
    const mechanism = await unconnected();
    await expect(mechanism.createPaymentPayload(2, offer())).rejects.toThrow(/no provider connected/);
  });

  it("nothing in an offer naming neither transfer method nor flow", async () => {
    const mechanism = await unconnected();
    await expect(
      mechanism.createPaymentPayload(2, offer({}, { assetTransferMethod: null, paymentFlow: undefined })),
    ).rejects.toThrow(/no provider connected/);
  });
});

async function signed(
  requirements: PaymentRequirements = offer(),
  options: AuthCaptureGnoSchemeOptions = OPTIONS,
): Promise<{ keys: string[]; tx: Tx; wallet: Wallet }> {
  const wallet = await Wallet.fromMnemonic(MNEMONIC);
  wallet.connect(new FakeProvider("dev", ONYX_GAS_PRICE));
  const { payload } = await new AuthCaptureGnoScheme(wallet, options).createPaymentPayload(2, requirements);
  return { keys: Object.keys(payload), tx: transactionOf(payload), wallet };
}

describe("AuthCaptureGnoScheme payment", () => {
  it("carries nothing but one signed transaction", async () => {
    const { keys, tx } = await signed();

    expect(keys).toEqual(["transaction"]);
    expect(tx.messages.map((m) => m.type_url)).toEqual([MsgEndpoint.MSG_CALL]);
    expect(tx.signatures).toHaveLength(1);
    expect(tx.signatures[0]?.session_addr).toBe("");
    expect(tx.memo).toBe("");
  });

  // Exactly what facilitator/authcapture's verifyStatic binds: Authorize on the
  // offer's realm with the grant, payee, amount, payment id, deadline and ref,
  // nothing sent, and a single ugnot MaxDeposit.
  it("calls the offer's escrow realm's Authorize with the offer's terms", async () => {
    const { tx } = await signed(offer({}, { ref: "order-9" }));

    expect(callOf(tx)).toEqual({
      caller: MASTER,
      send: "",
      max_deposit: "500000ugnot",
      pkg_path: REALM,
      func: "Authorize",
      args: ["7", PAY_TO, "250000", "pay-1", String(DEADLINE), "order-9"],
    });
  });

  it("binds an absent ref to the empty string", async () => {
    const { tx } = await signed();

    expect(callOf(tx).args[5]).toBe("");
  });

  it("signs the grant id and max deposit the client is given", async () => {
    const { tx } = await signed(offer(), { ...OPTIONS, grantId: 18446744073709551615n, maxDeposit: 1_000_000n });

    expect(callOf(tx).args[0]).toBe("18446744073709551615");
    expect(callOf(tx).max_deposit).toBe("1000000ugnot");
  });

  // About 1.5 times the reference realm's Authorize; the fee is twice the
  // chain's price for what the payment reserves.
  it("reserves an Authorize's gas at twice the chain's price", async () => {
    const { tx } = await signed();

    expect(tx.fee?.gas_wanted).toBe(5_000_000n);
    expect(tx.fee?.gas_fee).toBe("10000ugnot");
  });

  // The fee follows the node's gas price, so a node reporting an absurd one
  // must not decide what the payer pays.
  it("refuses a fee above 1 GNOT", async () => {
    const wallet = await Wallet.fromMnemonic(MNEMONIC);
    wallet.connect(new FakeProvider("dev", { amount: 1, denom: "ugnot", gas: 4 }));

    await expect(new AuthCaptureGnoScheme(wallet, OPTIONS).createPaymentPayload(2, offer())).rejects.toThrow(
      /makes the fee 2500000ugnot, more than the 1000000ugnot a payment offers/,
    );
  });

  it("refuses a fee above the max fee the client is given", async () => {
    await expect(signed(offer(), { ...OPTIONS, maxFee: 9_999n })).rejects.toThrow(
      /more than the 9999ugnot a payment offers/,
    );
  });

  it("refuses a fee in another coin", async () => {
    const wallet = await Wallet.fromMnemonic(MNEMONIC);
    wallet.connect(new FakeProvider("dev", { amount: 1, denom: "atom", gas: 1000 }));

    await expect(new AuthCaptureGnoScheme(wallet, OPTIONS).createPaymentPayload(2, offer())).rejects.toThrow(
      /fee 10000atom, which is not in ugnot/,
    );
  });

  it("offers a fee of exactly 1 GNOT when the chain names no gas price", async () => {
    const wallet = await Wallet.fromMnemonic(MNEMONIC);
    wallet.connect(new FakeProvider("dev", null));
    const { payload } = await new AuthCaptureGnoScheme(wallet, OPTIONS).createPaymentPayload(2, offer());

    expect(transactionOf(payload).fee?.gas_fee).toBe("1000000ugnot");
  });

  it("reserves the gas the client is given", async () => {
    const { tx } = await signed(offer(), { ...OPTIONS, gasWanted: 5_000_000n });

    expect(tx.fee?.gas_wanted).toBe(5_000_000n);
    expect(tx.fee?.gas_fee).toBe("10000ugnot");
  });

  it("produces the same bytes as the wallet's own signing", async () => {
    const { tx, wallet } = await signed();
    const unsigned: Tx = { ...tx, signatures: [] };

    const theirs = await wallet.signTransaction(unsigned, decodeTxMessages);

    expect(uint8ArrayToBase64(Tx.encode(tx).finish())).toBe(uint8ArrayToBase64(Tx.encode(theirs).finish()));
  });
});

describe("AuthCaptureGnoScheme as a session", () => {
  // The session key signs over the session account's own number and sequence,
  // names itself in session_addr, and the call's caller is the master whose
  // budget the realm draws on.
  it("authorizes from the master's grant under the session's signature", async () => {
    const wallet = await Wallet.fromMnemonic(SESSION_MNEMONIC);
    wallet.connect(new FakeGnoProvider("dev", MASTER, ONYX_GAS_PRICE));

    const { payload } = await new AuthCaptureGnoScheme(wallet, { ...OPTIONS, master: MASTER }).createPaymentPayload(
      2,
      offer(),
    );
    const tx = transactionOf(payload);
    const theirs = await wallet.signTransaction({ ...tx, signatures: [] }, decodeTxMessages, {
      accountNumber: SESSION_ACCOUNT.account_number,
      sequence: SESSION_ACCOUNT.sequence,
    });

    expect(callOf(tx).caller).toBe(MASTER);
    expect(tx.signatures).toEqual([{ ...theirs.signatures[0], session_addr: await wallet.getAddress() }]);
  });
});

// The payments facilitator/authcapture's TestATypeScriptAuthorizationVerifies
// decodes and verifies, committed beside it. Signing them again here holds this
// client to the bytes the Go facilitator accepts; testdata/tsclient/regen.sh
// there writes them again after a deliberate change.
describe("AuthCaptureGnoScheme fixtures", () => {
  const fixtureDir = new URL("../../../facilitator/authcapture/testdata/", import.meta.url);
  const FIXTURE_DEADLINE = 4_102_444_800;
  const fixtureOffer = offer({}, { paymentId: "pay-1", captureDeadline: FIXTURE_DEADLINE, ref: "ref-1" });
  const fixtureOptions = { ...OPTIONS, maxHoldSeconds: Number.MAX_SAFE_INTEGER };

  for (const kind of ["master", "session"] as const) {
    it(`signs the ${kind} fixture byte for byte`, async () => {
      vi.useRealTimers();
      const wallet = await Wallet.fromMnemonic(kind === "master" ? MNEMONIC : SESSION_MNEMONIC);
      wallet.connect(
        kind === "master" ? new FakeProvider("dev", ONYX_GAS_PRICE) : new FakeGnoProvider("dev", MASTER, ONYX_GAS_PRICE),
      );
      const options = kind === "master" ? fixtureOptions : { ...fixtureOptions, master: MASTER };

      const { payload } = await new AuthCaptureGnoScheme(wallet, options).createPaymentPayload(2, fixtureOffer);
      const fixture = readFileSync(new URL(`tsclient_${kind}_authorize.b64`, fixtureDir), "utf8").trim();

      expect(payload["transaction"]).toBe(fixture);
    });
  }
});

function paymentResponse(settle: Record<string, unknown>): { headers: Headers } {
  const encoded = Buffer.from(JSON.stringify(settle)).toString("base64");
  return { headers: new Headers({ "PAYMENT-RESPONSE": encoded }) };
}

const APPROVAL = {
  success: false,
  errorReason: APPROVAL_REQUIRED,
  network: "gno:dev",
  transaction: "abc123",
  extra: { approvalTask: "7.pay-1.3", approvalUrl: "https://approve.example/a/7/7.pay-1.3" },
};

describe("approvalRequired", () => {
  it("names the task and the link at the approver the client trusts", () => {
    expect(approvalRequired(paymentResponse(APPROVAL), "https://approve.example")).toEqual({
      task: "7.pay-1.3",
      url: "https://approve.example/a/7/7.pay-1.3",
    });
  });

  it("is null for an answer without a receipt", () => {
    expect(approvalRequired({ headers: new Headers() }, "https://approve.example")).toBeNull();
  });

  it("is null for a settled payment", () => {
    expect(
      approvalRequired(paymentResponse({ success: true, network: "gno:dev" }), "https://approve.example"),
    ).toBeNull();
  });

  it("is null for another refusal", () => {
    expect(
      approvalRequired(
        paymentResponse({ ...APPROVAL, errorReason: "invalid_auth_capture_gno_authorize_refused" }),
        "https://approve.example",
      ),
    ).toBeNull();
  });

  // A seller relays the link; one at another origin would send the payer's
  // approver anywhere the seller chose.
  it("refuses a link at another origin", () => {
    const elsewhere = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "https://evil.example/a/7/x" } };
    expect(() => approvalRequired(paymentResponse(elsewhere), "https://approve.example")).toThrow(
      /approval link https:\/\/evil.example\/a\/7\/x is not at https:\/\/approve.example/,
    );
  });

  it("refuses a link that is not a URL", () => {
    const garbled = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "javascript:alert(1)" } };
    expect(() => approvalRequired(paymentResponse(garbled), "https://approve.example")).toThrow(/approval link/);
  });

  // With no approver configured, no link can be trusted, but the task still
  // tells the payer what is waiting.
  it("withholds the link when the client trusts no approver", () => {
    expect(approvalRequired(paymentResponse(APPROVAL), undefined)).toEqual({ task: "7.pay-1.3", url: undefined });
  });

  it("names no link the facilitator did not give", () => {
    const linkless = { ...APPROVAL, extra: { approvalTask: "7.pay-1.3" } };
    expect(approvalRequired(paymentResponse(linkless), "https://approve.example")).toEqual({
      task: "7.pay-1.3",
      url: undefined,
    });
  });

  it("refuses an approval that names no task", () => {
    const taskless = { ...APPROVAL, extra: {} };
    expect(() => approvalRequired(paymentResponse(taskless), "https://approve.example")).toThrow(/names no task/);
  });

  it("refuses a link carrying userinfo", () => {
    const userinfo = {
      ...APPROVAL,
      extra: { ...APPROVAL.extra, approvalUrl: "https://user:pw@approve.example/a/7/x" },
    };
    expect(() => approvalRequired(paymentResponse(userinfo), "https://approve.example")).toThrow(/approval link/);
  });

  it("refuses a link on another port", () => {
    const port = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "https://approve.example:8443/a/7/x" } };
    expect(() => approvalRequired(paymentResponse(port), "https://approve.example")).toThrow(/approval link/);
  });

  it("accepts the approver's own port", () => {
    const port = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "https://approve.example:8443/a/7/x" } };
    expect(approvalRequired(paymentResponse(port), "https://approve.example:8443")?.url).toBe(
      "https://approve.example:8443/a/7/x",
    );
  });

  // An internationalized host compares by its ASCII form, so a look-alike in
  // another script is another origin, and the link handed on is normalized.
  it("compares an internationalized host by its ASCII form", () => {
    const unicode = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "https://bücher.example/a/7/x" } };
    expect(approvalRequired(paymentResponse(unicode), "https://xn--bcher-kva.example")?.url).toBe(
      "https://xn--bcher-kva.example/a/7/x",
    );
    const lookalike = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "https://аpprove.example/a/7/x" } };
    expect(() => approvalRequired(paymentResponse(lookalike), "https://approve.example")).toThrow(/approval link/);
  });

  it("hands on the link normalized", () => {
    const loose = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "HTTPS://Approve.Example:443/a/7/x" } };
    expect(approvalRequired(paymentResponse(loose), "https://approve.example")?.url).toBe(
      "https://approve.example/a/7/x",
    );
  });

  it("admits plain http on a loopback approver", () => {
    const local = { ...APPROVAL, extra: { ...APPROVAL.extra, approvalUrl: "http://localhost:8080/a/7/x" } };
    expect(approvalRequired(paymentResponse(local), "http://localhost:8080")?.url).toBe(
      "http://localhost:8080/a/7/x",
    );
  });

  it("names a receipt that is not base64 JSON", () => {
    expect(() =>
      approvalRequired({ headers: new Headers({ "PAYMENT-RESPONSE": "bm90IGpzb24=" }) }, "https://approve.example"),
    ).toThrow(/PAYMENT-RESPONSE is not base64 JSON/);
  });

  it("is reachable from the scheme with the approver it was given", async () => {
    const mechanism = await unconnected({ ...OPTIONS, approverOrigin: "https://approve.example" });
    expect(mechanism.approvalRequired(paymentResponse(APPROVAL))?.url).toBe(
      "https://approve.example/a/7/7.pay-1.3",
    );
  });
});
