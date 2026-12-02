import type { GasPrice } from "@gnolang/tm2-js-client";

// A gno buyer pays its own transaction fee: std.Fee names no payer and the ante
// charges the first signer, so the payer of the payment is also the payer of the
// fee. The requirements carry no gasWanted or gasFee, so the buyer chooses.
//
// The chain takes the whole fee offered, not the gas used, so the fee follows the
// chain's gas price for the gas the payment reserves. That price adapts to load,
// and a payment under it is refused at settle after the resource ran, costing the
// buyer the resource; it is offered GAS_PRICE_MARGIN times over. A block above
// the chain's gas target raises the price's amount by at least 1, so at onyx-1's
// 1ugnot per 1000 gas the margin covers exactly one such block between signing
// and settle.
const GAS_PRICE_MARGIN = 2n;

// The fee offered when the chain reports no minimum gas price: a node may still
// set one of its own, which the chain does not report, so this is well clear of
// any.
const UNPRICED_GAS_FEE = "1000000ugnot";

/**
 * The fee a payment offers for gasWanted at the chain's gas price, rounded up to
 * a whole unit, or UNPRICED_GAS_FEE when the chain reports none.
 */
export function gasFee(price: GasPrice | null, gasWanted: bigint): string {
  if (price === null) {
    return UNPRICED_GAS_FEE;
  }
  const gas = BigInt(price.gas);
  const fee = (gasWanted * BigInt(price.amount) * GAS_PRICE_MARGIN + gas - 1n) / gas;
  return `${fee}${price.denom}`;
}
