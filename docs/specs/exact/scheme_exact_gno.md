# Scheme: `exact` on `gno`

## Summary

This is the gno.land binding of [`exact`](https://github.com/x402-foundation/x402/blob/main/specs/schemes/exact/scheme_exact.md).
The client signs, but does not broadcast, one tm2 transaction carrying one `bank.MsgSend` of
exactly the price to the receiver. The facilitator verifies it offline and against the signer's
on-chain account, simulates it, and at settlement broadcasts the client's bytes unchanged. The
facilitator holds no key: it cannot move funds anywhere the client did not sign for, and it pays no
fee.

The ordering is x402's `authorization` flow: verify, then the resource, then settle.

| | |
|---|---|
| Networks | `gno:<chain-id>`, the CAIP-2 form with the tm2 chain id as reference, e.g. `gno:onyx-1` |
| Asset | a gno coin denomination, e.g. `ugnot` (a millionth of a GNOT) |
| `assetTransferMethod` | `bank-send` (the default) |
| `paymentFlow` | `authorization` (the default) |
| Who pays the network fee | the client, inside the transaction it signs |

Implementation: `facilitator/exact` (facilitator), `server/exact` (resource server),
`client/src/exact` (TypeScript client) and `client/exact` (Go client) in
[gnolang/x402](https://github.com/gnolang/x402).

## PaymentRequirements

```json
{
  "scheme": "exact",
  "network": "gno:onyx-1",
  "amount": "250000",
  "asset": "ugnot",
  "payTo": "g1...",
  "maxTimeoutSeconds": 60,
  "extra": {
    "areFeesSponsored": false,
    "memo": "invoice-42"
  }
}
```

| Field | Meaning |
|---|---|
| `amount` | A positive integer, in the denomination's base units, written without sign or leading zeros. |
| `asset` | The coin denomination the send carries. gno has no default asset, so a price names one. |
| `payTo` | The receiver's bech32 address. |
| `maxTimeoutSeconds` | Advisory. Nothing in a gno transaction binds it (see [Exposures](#exposures)). |

### `extra` fields

| Field | Required | Type | Meaning |
|---|---|---|---|
| `areFeesSponsored` | No | `false` | Written by the resource server: the client pays the network fee. |
| `memo` | No | `string`, at most 256 bytes | When present, the transaction's memo must equal it. A reconciliation reference, such as an invoice id. |
| `assetTransferMethod` | No | `"bank-send"` | Absent or `null` means `bank-send`; any other value is refused. |
| `paymentFlow` | No | `"authorization"` | Absent or `null` means `authorization`; any other value is refused. |

## Client payment payload

```json
{
  "x402Version": 2,
  "accepted": { "...": "the requirements the client accepted" },
  "payload": {
    "transaction": "<base64 of the amino-encoded std.Tx>"
  }
}
```

`transaction` is a signed `std.Tx` with:

- exactly one message, a `bank.MsgSend{from_address: <payer>, to_address: payTo, amount: <amount><asset>}`;
- exactly one signature, not a multisig threshold key, over the sign doc of `accepted.network`'s
  chain id and the signer's account number and sequence;
- `memo` equal to `extra.memo` when the requirements carry one;
- a fee the client chooses. The requirements carry no gas fields. The reference clients offer
  twice the chain's gas price for 10,000,000 gas.

**Session keys.** A client may sign with a session key its owner registered on chain
(`gnokey maketx session create`). The send's `from_address` is the owner (the master), the
signature carries the session's address as `session_addr`, and it covers the session's own account
number and sequence. The chain enforces the session's allow paths, spend limit and expiry; a
session for `bank/send` can pay and do nothing else. The payer is the owner.

## Verification

The facilitator runs these checks in this order and answers the first that fails. Steps 1–6 read
nothing from the chain; a payment they refuse costs the facilitator nothing.

1. **Network**: `requirements.network` is `gno:<the chain id this facilitator serves>`, otherwise
   `invalid_network`.
2. **Terms**: `requirements.extra.assetTransferMethod` is absent, `null` or `bank-send`, and
   `requirements.extra.paymentFlow` absent, `null` or `authorization`, otherwise
   `invalid_payment_requirements`.
3. **Accepted offer**: `payload.accepted` matches the requirements on `scheme`, `network`, `payTo`,
   `amount` and `asset`, and its own `extra` passes step 2, otherwise `invalid_payload`.
4. **Memo terms**: `requirements.extra.memo` is absent, or a string of at most 256 bytes, otherwise
   `invalid_payment_requirements`.
5. **Decoding**: `payload.transaction` is a string of standard base64 that decodes to non-empty
   bytes amino decodes as a `std.Tx`, otherwise
   `invalid_exact_gno_payload_transaction_could_not_be_decoded`.
6. **Static rules** on the decoded transaction:
   1. exactly one signature, and not a multisig threshold key, otherwise
      `invalid_exact_gno_payload_signature_count`;
   2. exactly one message, a `bank.MsgSend`, otherwise
      `invalid_exact_gno_payload_unexpected_message`;
   3. `to_address == payTo`, otherwise `invalid_exact_gno_payload_recipient_mismatch`;
   4. `amount` is exactly one coin equal to `<requirements.amount><requirements.asset>`, otherwise
      `invalid_exact_gno_payload_amount_mismatch`, which is also the answer when
      `<requirements.amount><requirements.asset>` does not parse as one coin;
   5. when `extra.memo` is present, the transaction's memo equals it, otherwise
      `invalid_exact_gno_payload_memo_mismatch`.
7. **Signer's account**: the facilitator reads the account the signature is checked against, the
   session account under the master when `session_addr` is set, the signer's own otherwise.
   - An account the chain says does not exist: `invalid_exact_gno_transaction_simulation_failed`.
   - The signature verifies at the account's current sequence: continue.
   - It verifies at the previous sequence, which the account has consumed:
     `invalid_exact_gno_payload_sequence_mismatch` (a replay of a spent payment).
   - Otherwise: `invalid_exact_gno_payload_signature_invalid`.

   This step runs before simulation because gno's ante handler skips signature verification under
   simulate.
8. **Simulation** of the whole transaction succeeds, otherwise
   `invalid_exact_gno_transaction_simulation_failed`. Simulation decides the balance, the fee, and
   for a session its allow paths, spend limit and expiry.

The payer is the send's `from_address`. A refusal names it only once the signature verified.

A chain that could not be read decides nothing about the payment. The facilitator answers `503`
with no reason code rather than a refusal.

## Settlement

1. **Re-verify** steps 1–6.
2. **Claim** the transaction's hash. A copy of a payment the facilitator is settling, or settled
   less than five minutes ago, is refused as `duplicate_settlement`, carrying the hash a node
   admitted it under when one did. A payment whose last settle here was `settlement_pending` skips
   steps 3 and 4: the facilitator waits for the hash it recorded, as in step 5.
3. **Re-verify** steps 7–8.
4. **Broadcast** the client's bytes as received. A broadcast the node refused (CheckTx) is
   `invalid_exact_gno_transaction_failed`. A broadcast the node never answered is a `503` with no
   reason code.
5. **Wait** up to 10 seconds for a block to execute it:
   - executed successfully: `success: true`, `transaction` the lowercase hex hash, `network`,
     `payer`;
   - executed and aborted by the VM: `invalid_exact_gno_transaction_failed`, carrying the hash, since
     the client paid the fee;
   - not yet executed: `settlement_pending`, carrying the hash. A later settle of the same payment
     asks the chain about that hash rather than broadcasting again.

## `/supported`

```json
{
  "kinds": [{ "x402Version": 2, "scheme": "exact", "network": "gno:onyx-1" }],
  "extensions": [],
  "signers": { "gno:*": [] }
}
```

No `extra`, and no signers: the facilitator holds no key.

## Error codes

Reasons this binding defines are namespaced `invalid_exact_gno_*`, `gno` being the CAIP-2
namespace. Envelope reasons keep the specification's names.

| Code | Condition |
|---|---|
| `invalid_exact_gno_payload_transaction_could_not_be_decoded` | `payload.transaction` is missing, not a string, not base64, empty, or not an amino `std.Tx` |
| `invalid_exact_gno_payload_signature_count` | not exactly one signature, or a multisig threshold key |
| `invalid_exact_gno_payload_unexpected_message` | not exactly one message, or not a `bank.MsgSend` |
| `invalid_exact_gno_payload_recipient_mismatch` | `to_address` is not `payTo` |
| `invalid_exact_gno_payload_amount_mismatch` | the sent coins are not exactly `amount` of `asset`, or `amount` and `asset` do not parse as a coin |
| `invalid_exact_gno_payload_memo_mismatch` | the memo is not `extra.memo` |
| `invalid_exact_gno_payload_signature_invalid` | the signature verifies against neither the account's sequence nor the one before it |
| `invalid_exact_gno_payload_sequence_mismatch` | the signature is over a sequence the account already consumed |
| `invalid_exact_gno_transaction_simulation_failed` | the signer's account does not exist, or simulation failed |
| `invalid_exact_gno_transaction_failed` | the node refused the broadcast, or a block executed and aborted it |
| `invalid_network` | the requirements name a network this facilitator does not serve |
| `invalid_payment_requirements` | unsupported `assetTransferMethod` or `paymentFlow`, or an unusable `memo` |
| `invalid_payload` | `payload.accepted` describes a different offer |
| `invalid_x402_version` | the payload is not x402 version 2 |
| `unsupported_scheme` | the requirements name a scheme this facilitator does not serve |
| `duplicate_settlement` | a copy of a payment this facilitator is settling or recently settled |
| `settlement_pending` | the node admitted the payment and no block executed it yet; carries the hash |

## Exposures

- **A signed payment does not expire.** A gno transaction carries no expiry, so
  `maxTimeoutSeconds` binds nothing in it. Until the payer spends the sequence on another
  transaction, whoever holds the payload can broadcast it. A client refused service voids an
  unused payment by sending any other transaction from the paying account.
- **The payer can consume the signed sequence between `/verify` and `/settle`.** Settlement then
  fails after the resource ran. gno has no pull primitive, so `exact` settlement is cooperative.
  `auth-capture` ([`scheme_auth_capture_gno.md`](../auth-capture/scheme_auth_capture_gno.md)) closes this by
  holding the price before the resource runs.
- **Settle-once is per facilitator process.** The claim on a payment's hash is held in memory, so
  two facilitators handed the same payment may each answer success for its one delivery. A
  facilitator runs as one process per chain.
