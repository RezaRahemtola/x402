const NAMESPACE = "gno";

/**
 * Returns the gno chain id a CAIP-2-style x402 network string names, or null when
 * the string does not name a gno chain.
 */
export function gnoChainId(network: string): string | null {
  const parts = network.split(":");
  if (parts.length !== 2) {
    return null;
  }
  const [namespace, chainId] = parts;
  if (namespace !== NAMESPACE || chainId === undefined || chainId === "") {
    return null;
  }
  return chainId;
}
