// The gno mechanism for the x402 "exact" scheme. An x402 client that has never
// heard of gno gains the ability to pay a gno chain by registering this — no fork
// of the client, no patch, no upstream change.
//
// It implements SchemeNetworkClient from @x402/core, which is a scheme name plus
// one method, and it does nothing else: no HTTP, no 402 handling, no
// broadcasting. The client library owns the protocol, the facilitator owns
// settlement, and this owns only the chain-specific step between them.
//
// ExactKeetaScheme in @x402/keeta is the in-tree analogue — same shape, one
// opaque base64 chain-native signed object in the payload.
import { MsgEndpoint, MsgSend, decodeTxMessages } from "@gnolang/gno-js-client";
import { Tx, type Wallet, uint8ArrayToBase64 } from "@gnolang/tm2-js-client";
import type {
  PaymentPayloadResult,
  PaymentRequirements,
  SchemeNetworkClient,
} from "@x402/core/types";

import { readChain } from "../chain-read.js";
import { gasFee } from "../fee.js";
import { gnoChainId } from "../network.js";
import { connectedProvider, signForChain } from "../signing.js";

export { gnoChainId };

// tm2's denomination grammar (std.ValidateDenom), capped at its MaxDenomLength of
// 274 bytes. The coin a payment sends is amount + asset as one string, so an
// asset outside it is either refused by the chain or read as another coin:
// "0ugnot" after "250000" is 2500000ugnot.
const DENOMINATION = /^[a-z/][a-z0-9_.:/-]{2,273}$/;

// How a gno payment moves value: the payer signs a bank send the facilitator
// broadcasts. An offer that omits extra.assetTransferMethod means it.
const ASSET_TRANSFER_METHOD = "bank-send";

// The gas a payment reserves; see fee.ts for the fee offered for it. A bank send
// uses about an eighth of it.
const GAS_WANTED = 10_000_000n;

// The longest extra.memo, in UTF-8 bytes, the facilitator and the server accept
// (MaxMemoBytes in facilitator/exact). A payment signed against a longer one
// could never be accepted.
const MAX_MEMO_BYTES = 256;

/**
 * Reads extra.memo, the memo the requirements bind the payment's transaction to.
 *
 * An absent memo binds nothing. A memo that is present but not a string is a
 * malformed offer rather than an absent one, because signing "" against it would
 * produce a payment the seller refuses for a reason the buyer cannot see.
 */
function requiredMemo(extra: Record<string, unknown> | undefined): string {
  const memo = extra?.["memo"];
  if (memo === undefined) {
    return "";
  }
  if (typeof memo !== "string") {
    throw new Error(`x402-gno: extra.memo is ${typeof memo}, want string`);
  }
  const bytes = new TextEncoder().encode(memo).length;
  if (bytes > MAX_MEMO_BYTES) {
    throw new Error(`x402-gno: extra.memo is ${bytes} bytes, exceeding the ${MAX_MEMO_BYTES}-byte maximum`);
  }
  return memo;
}

export type ExactGnoSchemeOptions = {
  /**
   * The address of the account that pays, when the wallet holds a session key
   * that account registered rather than the account's own key. Payments then move
   * the master's coins, within the spend limit, expiry and allowed paths the
   * chain holds for the session. Omitted, the wallet's own account pays.
   */
  master?: string | undefined;
};

/**
 * Signs gno payments for the "exact" scheme. Register it against a gno network —
 * or the "gno:*" pattern for every gno chain — on an x402Client.
 */
export class ExactGnoScheme implements SchemeNetworkClient {
  readonly scheme = "exact";

  /**
   * @param wallet a GnoWallet connected to a provider. The connection is
   * required: a gno sequence is sequential, so only the chain knows the next one.
   * Sui and SVM buyers need chain access for their own reasons; only EVM's random
   * nonce lets a buyer sign entirely offline. Paying as a session needs a gno
   * provider, which reads session accounts.
   */
  constructor(
    private readonly wallet: Wallet,
    private readonly options: ExactGnoSchemeOptions = {},
  ) {}

  /**
   * Builds the scheme payload: base64 of a fully signed, unbroadcast std.Tx
   * carrying a single bank.MsgSend.
   *
   * The requirements are validated rather than trusted — they arrive from a
   * seller over the network, and a malformed amount or a missing payTo would
   * otherwise become a signed transaction that pays the wrong thing.
   */
  async createPaymentPayload(
    x402Version: number,
    paymentRequirements: PaymentRequirements,
  ): Promise<PaymentPayloadResult> {
    const chainId = gnoChainId(paymentRequirements.network);
    if (chainId === null) {
      throw new Error(`x402-gno: ${paymentRequirements.network} does not name a gno chain`);
    }
    if (paymentRequirements.scheme !== this.scheme) {
      throw new Error(`x402-gno: scheme ${paymentRequirements.scheme} is not ${this.scheme}`);
    }
    if (!DENOMINATION.test(paymentRequirements.asset)) {
      throw new Error(`x402-gno: asset ${paymentRequirements.asset} is not a gno denomination`);
    }
    if (!/^[1-9][0-9]*$/.test(paymentRequirements.amount)) {
      throw new Error(`x402-gno: amount ${paymentRequirements.amount} is not a positive integer`);
    }
    if (typeof paymentRequirements.payTo !== "string" || paymentRequirements.payTo === "") {
      throw new Error("x402-gno: requirements name no payTo");
    }
    // §6.1 reserves both keys: an offer naming a transfer method or a flow this
    // mechanism does not implement is not one it may sign a payment for. A key
    // set to null names nothing, as upstream's SDKs read it.
    const method = paymentRequirements.extra?.["assetTransferMethod"];
    if (method !== undefined && method !== null && method !== ASSET_TRANSFER_METHOD) {
      throw new Error(`x402-gno: assetTransferMethod ${String(method)} is not ${ASSET_TRANSFER_METHOD}`);
    }
    const flow = paymentRequirements.extra?.["paymentFlow"];
    if (flow !== undefined && flow !== null && flow !== "authorization") {
      throw new Error(`x402-gno: paymentFlow ${String(flow)} is not authorization`);
    }

    const memo = requiredMemo(paymentRequirements.extra);
    const { master } = this.options;
    const from = master ?? (await this.wallet.getAddress());
    const provider = connectedProvider(this.wallet);
    const fee = gasFee(await readChain(() => provider.getGasPrice()), GAS_WANTED);
    const tx: Tx = {
      messages: [
        {
          type_url: MsgEndpoint.MSG_SEND,
          value: MsgSend.encode({
            from_address: from,
            to_address: paymentRequirements.payTo,
            amount: `${paymentRequirements.amount}${paymentRequirements.asset}`,
          }).finish(),
        },
      ],
      fee: { gas_wanted: GAS_WANTED, gas_fee: fee },
      memo,
      signatures: [],
    };

    // Signed against the chain the offer names, not the chain the wallet's node
    // reports. The account number and sequence still come from the wallet's
    // provider, so the wallet has to be pointed at a node on the chain being
    // paid — the offer decides which chain the signature covers, not which node
    // supplies the account state it covers.
    const signed = await signForChain(this.wallet, tx, chainId, decodeTxMessages, master);

    return {
      x402Version,
      payload: { transaction: uint8ArrayToBase64(Tx.encode(signed).finish()) },
    };
  }
}
