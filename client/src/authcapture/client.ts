// The gno mechanism for the x402 "auth-capture" scheme, in the escrow flow the
// EVM binding calls operatorType "custom": the payer signs a call to an escrow
// realm's Authorize, which holds the price out of a budget the payer already
// deposited there. The facilitator relays that call verbatim; the seller
// captures or voids the hold in the realm, and the payer reclaims it there once
// the capture deadline passes.
//
// Like the exact mechanism, it implements SchemeNetworkClient and nothing else:
// the client library owns the 402, the headers and the retry.
import { MsgCall, MsgEndpoint, decodeTxMessages } from "@gnolang/gno-js-client";
import { Tx, type Wallet, base64ToUint8Array, uint8ArrayToBase64 } from "@gnolang/tm2-js-client";
import type { PaymentPayloadResult, PaymentRequirements, SchemeNetworkClient } from "@x402/core/types";

import { readChain } from "../chain-read.js";
import { gasFee } from "../fee.js";
import { gnoChainId } from "../network.js";
import { connectedProvider, signForChain } from "../signing.js";

const SCHEME = "auth-capture";
const ASSET = "ugnot";
const ASSET_TRANSFER_METHOD = "realm-call";
const PAYMENT_FLOW = "escrow";
const AUTHORIZE = "Authorize";

/**
 * The reason a settle answers when the escrow realm holds the authorization for
 * its approver instead of placing the hold.
 */
export const APPROVAL_REQUIRED = "invalid_auth_capture_gno_approval_required";

// The gas an Authorize reserves by default: about 1.5 times the 3.4M the
// reference escrow realm's Authorize used in the e2e. A realm doing more per
// Authorize, such as checking a mandate or keeping records, needs gasWanted
// set for it: a payment out of gas aborts after the payer paid its fee.
const DEFAULT_GAS_WANTED = 5_000_000n;

// The most fee a payment offers by default, in ugnot: 1 GNOT, as the Go exact
// client's ErrExcessiveFee bounds it. The fee follows the node's gas price, so
// a node reporting an absurd price would otherwise set what the payer pays.
const DEFAULT_MAX_FEE = 1_000_000n;

// The storage deposit an Authorize may lock by default, in ugnot: the
// reference realm locked about 122000 for a hold, and a realm storing more
// per hold locks more. The facilitator refuses more than MAX_DEPOSIT_CAP, its default cap, and refuses
// an empty MaxDeposit, which lets the chain lock its 100 GNOT default. What is
// locked counts against a session's spend limit, and is not given back to it
// when the realm frees the storage.
const DEFAULT_MAX_DEPOSIT = 500_000n;
const MAX_DEPOSIT_CAP = 1_000_000n;

// The facilitator's and the realms' longest hold window. A hold the seller never
// settles stays locked until its deadline, so the client bounds it too.
const DEFAULT_MAX_HOLD_SECONDS = 86_400;

const MAX_INT64 = (1n << 63n) - 1n;
const MAX_UINT64 = (1n << 64n) - 1n;
const CANONICAL_INTEGER = /^(0|[1-9][0-9]*)$/;
const LOOPBACK = new Set(["localhost", "127.0.0.1", "[::1]"]);

export type AuthCaptureGnoSchemeOptions = {
  /**
   * The budget the escrow realm draws holds from, as the realm numbers it.
   * Signed as Authorize's gid.
   */
  grantId: string | bigint;

  /**
   * The escrow realms this client pays into. An offer naming any other is
   * refused: the seller chooses the realm, and a call into an arbitrary realm
   * can do anything the payer's key can.
   */
  escrowRealms: readonly string[];

  /**
   * The account that pays, when the wallet holds a secp256k1 session key that
   * account registered. The session's allow paths must include
   * vm/exec:<escrow realm>, and its spend limit covers the fee and the storage
   * deposit, not the held amount. Omitted, the wallet's own account pays.
   */
  master?: string | undefined;

  /** The storage deposit an Authorize may lock, in ugnot. Defaults to 500000. */
  maxDeposit?: bigint | undefined;

  /**
   * The gas an Authorize reserves. Defaults to 5M, which fits the reference
   * escrow realm; pass more for a heavier one. The fee offered is twice the
   * chain's price for it.
   */
  gasWanted?: bigint | undefined;

  /** The most fee a payment offers, in ugnot. Defaults to 1 GNOT. */
  maxFee?: bigint | undefined;

  /** The furthest ahead a capture deadline may be, in seconds. Defaults to 24 h. */
  maxHoldSeconds?: number | undefined;

  /**
   * The origin of the approver whose links approvalRequired passes on, such as
   * "https://approver.example". Without one, no approval link is passed on.
   */
  approverOrigin?: string | undefined;
};

/** An authorization the escrow realm holds until its approver approves it. */
export type AuthCaptureApproval = {
  /** The realm's approval task. */
  task: string;
  /** Where the approver approves it, at the configured approver origin. */
  url: string | undefined;
};

/** What approvalRequired reads a 402 from: a fetch Response satisfies it. */
export type ResponseLike = { headers: { get(name: string): string | null } };

/**
 * Signs gno payments for the "auth-capture" scheme. Register it against a gno
 * network, or "gno:*", on an x402Client.
 */
export class AuthCaptureGnoScheme implements SchemeNetworkClient {
  readonly scheme = SCHEME;

  private readonly grantId: string;
  private readonly maxDeposit: bigint;
  private readonly gasWanted: bigint;
  private readonly maxFee: bigint;
  private readonly maxHoldSeconds: number;
  private readonly approverOrigin: string | undefined;

  /**
   * @param wallet a GnoWallet connected to a provider on the chain paid: the
   * account number and sequence are read from it. Paying as a session needs a
   * gno provider, which reads session accounts.
   */
  constructor(
    private readonly wallet: Wallet,
    private readonly options: AuthCaptureGnoSchemeOptions,
  ) {
    this.grantId = uint64(options.grantId);
    if (options.escrowRealms.length === 0) {
      throw new Error("x402-gno: no escrow realm is admitted, so no offer can be paid");
    }
    this.maxDeposit = options.maxDeposit ?? DEFAULT_MAX_DEPOSIT;
    if (this.maxDeposit <= 0n || this.maxDeposit > MAX_DEPOSIT_CAP) {
      throw new Error(`x402-gno: max deposit ${this.maxDeposit} is not in (0, ${MAX_DEPOSIT_CAP}] ugnot`);
    }
    this.gasWanted = options.gasWanted ?? DEFAULT_GAS_WANTED;
    if (this.gasWanted <= 0n) {
      throw new Error(`x402-gno: gas wanted ${this.gasWanted} is not positive`);
    }
    this.maxFee = options.maxFee ?? DEFAULT_MAX_FEE;
    if (this.maxFee <= 0n) {
      throw new Error(`x402-gno: max fee ${this.maxFee} is not positive`);
    }
    this.maxHoldSeconds = options.maxHoldSeconds ?? DEFAULT_MAX_HOLD_SECONDS;
    if (!Number.isSafeInteger(this.maxHoldSeconds) || this.maxHoldSeconds <= 0) {
      throw new Error(`x402-gno: max hold ${this.maxHoldSeconds} s is not a positive whole number of seconds`);
    }
    this.approverOrigin = options.approverOrigin === undefined ? undefined : origin(options.approverOrigin);
  }

  /**
   * Builds the scheme payload: base64 of a fully signed, unbroadcast std.Tx
   * carrying one vm.MsgCall to the offer's escrow realm's Authorize.
   */
  async createPaymentPayload(
    x402Version: number,
    paymentRequirements: PaymentRequirements,
  ): Promise<PaymentPayloadResult> {
    const terms = this.termsOf(paymentRequirements);
    const { master } = this.options;
    const caller = master ?? (await this.wallet.getAddress());
    const provider = connectedProvider(this.wallet);
    const fee = gasFee(await readChain(() => provider.getGasPrice()), this.gasWanted);
    const offered = /^([0-9]+)ugnot$/.exec(fee)?.[1];
    if (offered === undefined) {
      throw new Error(`x402-gno: the chain's gas price makes the fee ${fee}, which is not in ugnot`);
    }
    if (BigInt(offered) > this.maxFee) {
      throw new Error(
        `x402-gno: the chain's gas price makes the fee ${fee}, more than the ${this.maxFee}ugnot a payment offers`,
      );
    }
    const tx: Tx = {
      messages: [
        {
          type_url: MsgEndpoint.MSG_CALL,
          value: MsgCall.encode({
            caller,
            send: "",
            max_deposit: `${this.maxDeposit}${ASSET}`,
            pkg_path: terms.realm,
            func: AUTHORIZE,
            args: [this.grantId, terms.payTo, terms.amount, terms.paymentId, String(terms.deadline), terms.ref],
          }).finish(),
        },
      ],
      fee: { gas_wanted: this.gasWanted, gas_fee: fee },
      memo: "",
      signatures: [],
    };

    const signed = await signForChain(this.wallet, tx, terms.chainId, decodeTxMessages, master);

    return {
      x402Version,
      payload: { transaction: uint8ArrayToBase64(Tx.encode(signed).finish()) },
    };
  }

  /** approvalRequired with the approver origin this client was given. */
  approvalRequired(response: ResponseLike): AuthCaptureApproval | null {
    return approvalRequired(response, this.approverOrigin);
  }

  // The terms facilitator/authcapture's termsOf binds the call to, read the same
  // way, so a payment is signed only for an offer the facilitator can accept.
  private termsOf(req: PaymentRequirements): {
    chainId: string;
    realm: string;
    payTo: string;
    amount: string;
    paymentId: string;
    deadline: number;
    ref: string;
  } {
    const chainId = gnoChainId(req.network);
    if (chainId === null) {
      throw new Error(`x402-gno: ${req.network} does not name a gno chain`);
    }
    if (req.scheme !== SCHEME) {
      throw new Error(`x402-gno: scheme ${req.scheme} is not ${SCHEME}`);
    }
    if (req.asset !== ASSET) {
      throw new Error(`x402-gno: asset ${req.asset} is not ${ASSET}`);
    }
    if (!CANONICAL_INTEGER.test(req.amount) || BigInt(req.amount) <= 0n || BigInt(req.amount) > MAX_INT64) {
      throw new Error(`x402-gno: amount ${req.amount} is not a positive int64`);
    }
    if (typeof req.payTo !== "string" || req.payTo === "") {
      throw new Error("x402-gno: requirements name no payTo");
    }
    const extra = req.extra ?? {};
    const method = extra["assetTransferMethod"];
    if (method !== undefined && method !== null && method !== ASSET_TRANSFER_METHOD) {
      throw new Error(`x402-gno: assetTransferMethod ${String(method)} is not ${ASSET_TRANSFER_METHOD}`);
    }
    const flow = extra["paymentFlow"];
    if (flow !== undefined && flow !== null && flow !== PAYMENT_FLOW) {
      throw new Error(`x402-gno: paymentFlow ${String(flow)} is not ${PAYMENT_FLOW}`);
    }
    if (extra["operatorType"] !== "custom") {
      throw new Error(`x402-gno: operatorType ${String(extra["operatorType"])} is not custom`);
    }
    if (extra["captureMode"] !== "deferred") {
      throw new Error(`x402-gno: captureMode ${String(extra["captureMode"])} is not deferred`);
    }
    const realm = extra["escrowRealm"];
    if (typeof realm !== "string" || !this.options.escrowRealms.includes(realm)) {
      throw new Error(`x402-gno: escrow realm ${String(realm)} is not one this client pays into`);
    }
    const paymentId = extra["paymentId"];
    if (typeof paymentId !== "string" || paymentId === "") {
      throw new Error("x402-gno: extra.paymentId is not a non-empty string");
    }
    const deadline = extra["captureDeadline"];
    if (typeof deadline !== "number" || !Number.isSafeInteger(deadline)) {
      throw new Error(`x402-gno: extra.captureDeadline ${String(deadline)} is not unix seconds`);
    }
    const now = Math.floor(Date.now() / 1000);
    if (deadline <= now) {
      throw new Error(`x402-gno: extra.captureDeadline ${deadline} has passed`);
    }
    if (deadline - now > this.maxHoldSeconds) {
      throw new Error(
        `x402-gno: extra.captureDeadline ${deadline} is more than ${this.maxHoldSeconds} s ahead`,
      );
    }
    // An absent ref binds the call's ref argument to "".
    const ref = extra["ref"] ?? "";
    if (typeof ref !== "string") {
      throw new Error(`x402-gno: extra.ref is ${typeof ref}, want string`);
    }
    return { chainId, realm, payTo: req.payTo, amount: req.amount, paymentId, deadline, ref };
  }
}

/**
 * Reads a paid request's 402 for an authorization the escrow realm holds for its
 * approver: the receipt in PAYMENT-RESPONSE refused it as APPROVAL_REQUIRED.
 * Null for any other answer. Once it is approved, the same request made again
 * is offered the same terms and places the hold.
 *
 * The link comes from the seller, so it is passed on only when it is at
 * approverOrigin, and one anywhere else is thrown; with no approverOrigin, no
 * link is passed on.
 */
export function approvalRequired(
  response: ResponseLike,
  approverOrigin: string | undefined,
): AuthCaptureApproval | null {
  const header = response.headers.get("PAYMENT-RESPONSE");
  if (header === null || header === "") {
    return null;
  }
  let settle: unknown;
  try {
    settle = JSON.parse(new TextDecoder().decode(base64ToUint8Array(header)));
  } catch (err) {
    throw new Error(`x402-gno: PAYMENT-RESPONSE is not base64 JSON: ${String(err)}`);
  }
  if (!isRecord(settle) || settle["success"] === true || settle["errorReason"] !== APPROVAL_REQUIRED) {
    return null;
  }
  const extra = isRecord(settle["extra"]) ? settle["extra"] : {};
  const task = extra["approvalTask"];
  if (typeof task !== "string" || task === "") {
    throw new Error("x402-gno: the approval names no task");
  }
  const link = extra["approvalUrl"];
  if (typeof link !== "string" || approverOrigin === undefined) {
    return { task, url: undefined };
  }
  const trusted = origin(approverOrigin);
  let url: URL | undefined;
  try {
    url = new URL(link);
  } catch {
    url = undefined;
  }
  if (url === undefined || url.origin !== trusted || url.username !== "" || url.password !== "") {
    throw new Error(`x402-gno: approval link ${link} is not at ${trusted}`);
  }
  return { task, url: url.href };
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

// The origin s names exactly, or a throw: a path, query or fragment would read
// as a constraint a comparison of origins does not apply. Plain http is
// admitted only for a loopback host.
function origin(s: string): string {
  let url: URL | undefined;
  try {
    url = new URL(s);
  } catch {
    url = undefined;
  }
  if (
    url === undefined ||
    (url.protocol !== "https:" && !(url.protocol === "http:" && LOOPBACK.has(url.hostname))) ||
    url.pathname !== "/" ||
    url.search !== "" ||
    url.hash !== "" ||
    url.username !== "" ||
    url.password !== ""
  ) {
    throw new Error(`x402-gno: approver origin ${s} is not an https origin, or http on a loopback host`);
  }
  return url.origin;
}

function uint64(id: string | bigint): string {
  const s = typeof id === "bigint" ? id.toString(10) : id;
  if (!CANONICAL_INTEGER.test(s) || BigInt(s) > MAX_UINT64) {
    throw new Error(`x402-gno: grant id ${s} is not a uint64`);
  }
  return s;
}
