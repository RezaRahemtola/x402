# Scheme: `auth-capture` on `gno`

## Summary

This is the gno.land binding of [`auth-capture`](https://github.com/x402-foundation/x402/blob/main/specs/schemes/auth-capture/scheme_auth_capture.md).
It implements the `escrow` flow with the EVM binding's `operatorType: "custom"` model: the
facilitator relays only the collect, `authorize`, and every later lifecycle operation runs out of
band, in the operator.

The operator is an **escrow realm**: a gno realm the facilitator's allowlist admits. The client
opens a budget in it beforehand by depositing coins. To pay, the client signs, but does not
broadcast, one call to the realm's `Authorize`, which moves the price out of the budget into a
hold for the receiver until a capture deadline. The facilitator verifies that call against the
requirements, simulates it, broadcasts the client's bytes unchanged, and reads the hold's id from
the call's result. The resource server then captures the hold or voids it by calling the realm
itself, and once the deadline passes an untouched hold can be reclaimed into the budget.

The facilitator holds no key and pays no fee, as in [`exact` on gno](../exact/scheme_exact_gno.md).

| | |
|---|---|
| Networks | `gno:<chain-id>`, e.g. `gno:onyx-1` |
| Asset | `ugnot` |
| `assetTransferMethod` | `realm-call` |
| `paymentFlow` | `escrow` |
| `operatorType` | `custom` |
| `captureMode` | `deferred` |
| Relayed operations | `authorize` only |
| Out of band, in the escrow realm | `capture`, `void`, `reclaim` |
| Not supported | `charge` (the `authorization` flow), `refund` |
| Who pays the network fee | the client for `authorize`; whoever calls the realm for the rest |

Implementation: `facilitator/authcapture` (facilitator), `server/authcapture` (resource server),
`client/src/authcapture` (TypeScript client) and `examples/escrow` (an unaudited reference escrow
realm) in [gnolang/x402](https://github.com/gnolang/x402).

## The escrow realm

The facilitator calls nothing but `Authorize`, and reads nothing but its result. That function is
the whole interface a realm must expose to be relayed to:

```go
func Authorize(cur realm, gid uint64, payee string, amount int64, paymentID string, deadline int64, ref string) string
```

| Argument | Meaning |
|---|---|
| `gid` | The budget the hold is drawn from. The caller must be allowed to spend from it. |
| `payee` | The receiver: an address, or a realm path for a realm receiver. |
| `amount` | The price, in ugnot. |
| `paymentID` | The payment's identity, issued by the resource server. |
| `deadline` | The capture deadline, Unix seconds. |
| `ref` | A label the resource server binds, or `""`. |

It returns one string. Refusals are return values, not aborts, so a refused `Authorize` is a
transaction that succeeded, and the facilitator decides on the result:

| Result | Meaning |
|---|---|
| `ok:<holdId>` | The hold is placed under `holdId`. |
| `needs_approval:<task>` | The realm holds the request for an approver and places no hold yet. |
| `already_settled` | `paymentID` already names a hold in this budget. |
| any other `[a-z][a-z0-9_]*` | A refusal under the realm's own policy, e.g. `budget_exceeded`, `unauthorized`, `not_found`. |

A realm aborts on malformed input, which the facilitator reports as a failed simulation.

The lifecycle beyond `Authorize` is the realm's own surface. The reference realm's is:

| Function | Who | When | Effect | Refusals |
|---|---|---|---|---|
| `Capture(holdId)` | the payee | before the deadline | pays the whole hold to the payee | `unauthorized`, `bad_state`, `expired`, `not_found` |
| `Void(holdId)` | the payee | any time while held | releases the hold into the budget | `unauthorized`, `bad_state`, `not_found` |
| `Reclaim(holdId)` | anyone | from the deadline on | releases the hold into the budget | `bad_state`, `not_found` |

The payee is authenticated as the realm's immediate caller: a user whose address is the payee, or,
for a realm payee, a call from that realm's own code. `Reclaim` can only move funds back into the
budget, so the reference realm lets anyone trigger it.

In the reference realm, `Authorize` requires the deadline to be in `(now, now + 24h]` of the block's
time, lets only the budget's owner spend from it, and keeps every hold, settled or not, as its
payment id's tombstone: a payment id is held at most once per budget. The hold id is
`<gid>/<paymentID>`.

### Escrow realm requirements

The facilitator verifies the client's call, not what the realm does with it, so admitting a realm
to the allowlist is trusting it. A realm admitted as an operator MUST:

1. answer `ok:<holdId>` only when it placed a hold of exactly `amount` for `payee` out of the
   budget `gid`, and place no hold under any other answer;
2. hold at most once per `(gid, paymentID)`, for good, and answer `already_settled` to any later
   `Authorize` for that pair;
3. refuse a capture at or after the hold's deadline;
4. allow the hold to be released into the payer's budget from the deadline on, by a call the payer
   can make without the payee;
5. capture at most the held amount, paid only to the hold's payee, and only on the payee's call;
6. answer refusals as reason codes matching `[a-z][a-z0-9_]*`, not aborts, so the facilitator can
   tell a refused authorization from a failed transaction.

The reference realm meets all six, capturing a hold in full.

## PaymentRequirements

```json
{
  "scheme": "auth-capture",
  "network": "gno:onyx-1",
  "amount": "250000",
  "asset": "ugnot",
  "payTo": "g1...",
  "maxTimeoutSeconds": 60,
  "extra": {
    "assetTransferMethod": "realm-call",
    "paymentFlow": "escrow",
    "operatorType": "custom",
    "captureMode": "deferred",
    "escrowRealm": "gno.land/r/x402/escrow",
    "paymentId": "6f1c0e9b2a7d4c8e1f3a5b70-0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f",
    "captureDeadline": 1767225600,
    "refundDeadline": 1767225600,
    "ref": "order-42",
    "areFeesSponsored": false
  }
}
```

`amount` is a positive integer, in ugnot, written without sign or leading zeros. `payTo` is the
receiver as `Authorize`'s `payee` takes it.

### `extra` fields

| Field | Required | Type | Meaning |
|---|---|---|---|
| `assetTransferMethod` | No | `"realm-call"` | Absent or `null` means `realm-call`. |
| `paymentFlow` | No | `"escrow"` | Absent or `null` means `escrow`. The `authorization` flow (`charge`) is not supported. |
| `operatorType` | Yes | `"custom"` | Absent reads as the EVM binding's default, `delegated`, which this binding does not implement. |
| `captureMode` | Yes | `"deferred"` | The post-resource finalize never goes through `/settle`: the server captures or voids in the realm. |
| `escrowRealm` | Yes | realm path | The operator. It must be on the facilitator's allowlist. |
| `paymentId` | Yes | `string` | The payment's identity, the `paymentID` argument. |
| `captureDeadline` | Yes | integer, Unix seconds | The `deadline` argument: capture is refused from then on, and reclaim allowed. |
| `refundDeadline` | No | integer, Unix seconds | Written equal to `captureDeadline`: the escrow refunds nothing after a capture. The facilitator does not read it. |
| `ref` | No | `string` | The `ref` argument. Absent binds it to `""`. |
| `areFeesSponsored` | No | `false` | The client pays the network fee of its `Authorize`. |
| `offerMac` | No | `string` | Informative: the reference resource server's MAC binding a `paymentId` it was told to use to the deadline and terms. The facilitator does not read it. |

**Identifiers.** The facilitator compares `paymentId` and `ref` for equality only; what an id may
contain is the realm's to say. The reference realm takes `paymentId`, and a non-empty `ref`, of 1 to
64 characters of `[A-Za-z0-9._-]`, and aborts on any other. The reference resource server issues
ids from a narrower set: `paymentId` from `[0-9a-f-]` (or, named by the seller, `[A-Za-z0-9_-]`), and a route's `ref` only from
`[A-Za-z0-9_-]`, up to 64 characters. Neither carries `/`, which separates a reference hold id's
parts.

The reference resource server mints `paymentId` as `<24 hex nonce>-<32 hex HMAC>`, the HMAC keyed by
a server secret over the nonce, the deadline, the network, `payTo`, `asset`, `amount`,
`escrowRealm` and `ref`. That lets it settle a paid request under exactly the terms the client
signed without storing offers, and offer no terms it did not issue. A seller whose escrow realm
links a hold to the seller's own record by payment id (a task id, say) names the id per request
instead; the server then writes the HMAC over that id, the deadline and the same terms to
`offerMac`. The format is the server's business: the facilitator compares `paymentId` for equality
only.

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

`payload.type` is absent, or `"authorize"`. `transaction` is a signed `std.Tx` with:

- exactly one message, a `vm.MsgCall`:

  | Field | Value |
  |---|---|
  | `caller` | the payer: the budget's owner |
  | `pkg_path` | `extra.escrowRealm` |
  | `func` | `"Authorize"` |
  | `args` | `[gid, payTo, amount, extra.paymentId, extra.captureDeadline, extra.ref or ""]`, integers in canonical decimal |
  | `send` | empty: the hold is funded from the budget, not by the call |
  | `max_deposit` | one `ugnot` coin, at most the facilitator's cap (1000000ugnot by default) |

- exactly one signature, not a multisig threshold key, over `accepted.network`'s chain id and the
  signer's account number and sequence;
- a fee and gas the client chooses. The requirements carry no gas fields.

`gid` is the client's own: the budget it opened in the realm, which the requirements do not name.

`max_deposit` must be set because an empty one lets the call lock the chain's default storage
deposit, 100 GNOT, far more than a hold stores.

**Session keys.** As for `exact`, a client may sign with a session key: `caller` is the owner, the
signature carries `session_addr`, and the session's allow paths must cover the realm, as
`vm/exec:<escrowRealm>` or a namespace above it such as `vm/exec:gno.land/r/x402`. The held amount
comes from the budget; the session's spend limit pays only the fee and the storage deposit.

### Payment identity

A payment is `(escrowRealm, gid, paymentId)`. The realm places at most one hold per `paymentId`
per budget, chain-wide and for good, so a second `Authorize` for the same id holds nothing and the
facilitator answers `invalid_auth_capture_gno_payment_already_collected`. The hold id comes back in
the settle response's `extra.holdId`.

## Verification

The facilitator runs these checks in this order and answers the first that fails. Steps 1–7 read
nothing from the chain.

1. **Network**: `requirements.network` is `gno:<the chain id this facilitator serves>`, otherwise
   `invalid_network`.
2. **Terms**, on `requirements`:
   1. `extra.assetTransferMethod` is absent, `null` or `realm-call`, otherwise
      `invalid_auth_capture_gno_unsupported_asset_transfer_method`;
   2. `extra.paymentFlow` is absent, `null` or `escrow`, otherwise
      `invalid_auth_capture_gno_unsupported_payment_flow`;
   3. `extra.operatorType` is `custom`, otherwise `invalid_auth_capture_gno_unsupported_operator_type`;
   4. `extra.captureMode` is `deferred`; `extra.escrowRealm` and `extra.paymentId` are non-empty
      strings; `extra.captureDeadline` is an integer; `extra.ref` is absent or a string. Otherwise
      `invalid_auth_capture_gno_extra`;
   5. `asset` is `ugnot`, and `amount` a positive integer in canonical decimal that fits an int64,
      otherwise `invalid_payment_requirements`;
   6. `extra.escrowRealm` is on the allowlist, otherwise
      `invalid_auth_capture_gno_operator_not_admitted`.
3. **Accepted offer**: `payload.accepted` matches the requirements on `scheme`, `network`, `payTo`,
   `amount` and `asset`, otherwise `invalid_payload`.
4. **Operation**: `payload.type` is absent or `authorize`. `capture`, `void` or `refund` is
   `invalid_auth_capture_gno_lifecycle_not_relayed`; any other value
   `invalid_auth_capture_gno_payload_type`.
5. **Decoding**: `payload.transaction` is a string of standard base64 that decodes to non-empty
   bytes amino decodes canonically as a `std.Tx`, otherwise
   `invalid_auth_capture_gno_payload_transaction_could_not_be_decoded`.
6. **Static rules** on the decoded transaction:
   1. exactly one signature, and not a multisig threshold key, otherwise
      `invalid_auth_capture_gno_payload_signature_count`;
   2. exactly one message, a `vm.MsgCall`, otherwise `invalid_auth_capture_gno_payload_unexpected_message`;
   3. `pkg_path == extra.escrowRealm`, otherwise `invalid_auth_capture_gno_payload_operator_mismatch`;
   4. `func == "Authorize"`, otherwise `invalid_auth_capture_gno_payload_function_mismatch`;
   5. exactly six arguments, otherwise `invalid_auth_capture_gno_payload_arguments_malformed`;
   6. `args[0]` (gid) is a canonical uint64, otherwise `…_payload_arguments_malformed`;
   7. `args[1] == payTo`, otherwise `invalid_auth_capture_gno_payload_recipient_mismatch`;
   8. `args[2]` is a canonical int64, otherwise `…_payload_arguments_malformed`, and equals
      `amount`, otherwise `invalid_auth_capture_gno_payload_amount_mismatch`;
   9. `args[3] == extra.paymentId`, otherwise `invalid_auth_capture_gno_payload_payment_id_mismatch`;
   10. `args[4]` is a canonical int64, otherwise `…_payload_arguments_malformed`, and equals
       `extra.captureDeadline`, otherwise `invalid_auth_capture_gno_payload_capture_deadline_mismatch`;
   11. `args[5] == extra.ref`, or `""` when `extra.ref` is absent, otherwise
       `invalid_auth_capture_gno_payload_ref_mismatch`;
   12. `send` is empty, otherwise `invalid_auth_capture_gno_payload_send_not_empty`;
   13. `max_deposit` is exactly one `ugnot` coin with `0 < amount <= cap`, otherwise
       `invalid_auth_capture_gno_payload_max_deposit_out_of_range`.

   Canonical decimal matters because the realm parses its arguments itself: `+1`, `01` or `0x1`
   could read differently there than here.
7. **Deadline**: `captureDeadline > now`, otherwise
   `invalid_auth_capture_gno_capture_deadline_expired`, and `captureDeadline <= now + window`
   (24 hours by default), otherwise `invalid_auth_capture_gno_capture_deadline_out_of_range`. The
   reference realm aborts on a deadline outside its own 24 hours, so this refuses such a payment
   before it costs anything.
8. **Signer's account**, as `exact` step 7, under this binding's names: a missing account is
   `invalid_auth_capture_gno_simulation_failed`; a signature over the consumed sequence
   `invalid_auth_capture_gno_payload_sequence_mismatch`; any other failure
   `invalid_auth_capture_gno_payload_signature_invalid`.
9. **Simulation** of the whole transaction. An abort, including a session whose allow paths do not
   cover the realm, is `invalid_auth_capture_gno_simulation_failed`. Otherwise the call's result
   decides:
   - `ok:<holdId>`: valid;
   - `needs_approval:<task>`: `/verify` answers `invalid_auth_capture_gno_approval_required` with no
     task (the request exists only once a block records it); `/settle` continues and broadcasts;
   - `already_settled`: `invalid_auth_capture_gno_payment_already_collected`;
   - another reason code: `invalid_auth_capture_gno_authorize_refused`, with the realm's code as
     `extra.escrowReason`;
   - anything else: `invalid_auth_capture_gno_unrecognized_result`.

The payer is the call's `caller`. A refusal names it only once the signature verified. A chain
that could not be read decides nothing: the facilitator answers `503` with no reason code.

**Trust in the realm.** The facilitator takes the admitted realm's answer as the outcome: it checks
no balance before or after, and does not read the hold back. Admission is the trust boundary, and
an admitted realm's code cannot change ([`/supported`](#supported)). This departs from the EVM
binding's `custom` operator, where the facilitator submits its own call into operator code and must
assert the escrow's events and state around it. Here the facilitator only broadcasts the client's
own signed call to an `Authorize` that spends only from the caller's budget, so what a misbehaving
realm can take is what the client already deposited into it. The EVM binding's gas cap is moot
too: the client chooses and pays the gas.

## Settlement

The `escrow` flow settles before the resource runs: the resource server sends the payment to
`/settle`, not to `/verify`.

1. **Re-verify** steps 1–7.
2. **Claim** the transaction's hash: a copy of a payment this facilitator is settling, or settled
   less than five minutes ago, is `duplicate_settlement`. A payment whose last settle here was
   `settlement_pending` skips steps 3 and 4: the facilitator waits for the hash it recorded, as in
   step 5, rather than checking and broadcasting again.
3. **Re-verify** steps 8–9. A refusal found in simulation is answered without broadcasting, so the
   client pays no fee for it. `needs_approval` is the exception: it is broadcast, since only a block
   records the approval request.
4. **Broadcast** the client's bytes as received. A broadcast the node refused is
   `invalid_auth_capture_gno_transaction_failed`; one the node never answered, a `503`.
5. **Wait** up to 10 seconds for a block to execute it, and answer from the delivered result:
   - `ok:<holdId>`: `success: true`, `transaction` the lowercase hex hash, `network`, `payer`, and
     `extra.holdId`;
   - `needs_approval:<task>`: `invalid_auth_capture_gno_approval_required`, carrying the hash,
     `extra.approvalTask` and, when the facilitator is configured with an approver origin,
     `extra.approvalUrl = <origin>/a/<gid>/<task>`. The client authorizes afresh once the request is
     approved;
   - the other results as in step 9, carrying the hash, since the client paid the fee;
   - aborted by the VM: `invalid_auth_capture_gno_transaction_failed`, carrying the hash;
   - not executed yet: `settlement_pending`, carrying the hash. A later settle asks the chain about
     that hash rather than broadcasting again.

## Lifecycle, out of band

After the hold is placed, the facilitator is not involved. The resource server:

- **captures** the hold by calling the realm's `Capture(holdId)` as the payee, during the request
  or after it returns. Synchronous versus asynchronous finalize is the server's choice; the
  reference server records the hold in the request's context and leaves the call to the resource.
  `server/authcapture`'s `Payee` signs and sends that call for an address payee; a realm payee
  calls `Capture` from its own code;
- **voids** the hold with `Void(holdId)` when it will not serve, for example when the resource
  fails after the hold was placed. A cancelled request settles nothing further: the hold stays in
  the realm for the payee to void or for reclaim after the deadline;
- or does neither, and once `captureDeadline` passes, `Reclaim(holdId)` returns the hold to the
  client's budget, and a late `Capture` is refused as `expired`.

The resource server finalizes only on its own key and its own schedule, so `captureMode` is
`deferred`: there is no in-request capture through `/settle`.

## `/supported`

```json
{
  "kinds": [
    {
      "x402Version": 2,
      "scheme": "auth-capture",
      "network": "gno:onyx-1",
      "extra": {
        "operators": [{ "address": "gno.land/r/x402/escrow", "operatorType": "custom" }]
      }
    }
  ],
  "extensions": [],
  "signers": { "gno:*": [] }
}
```

`extra.operators` is the allowlist, each escrow realm admitted as a `custom` operator, in the EVM
binding's shape. There is no `captureAuthorizer`, since the facilitator never acts as operator, and
no signers. A resource server checks its realm is listed before it offers payments into it.

Admission is by realm path. A gno package cannot be redeployed at a path, so an admitted realm's
code does not change after admission.

## Error codes

Reasons this binding defines are namespaced `invalid_auth_capture_gno_*`, as the EVM binding's are
`invalid_auth_capture_evm_*`. Envelope reasons keep the specification's names.

| Code | Condition |
|---|---|
| `invalid_auth_capture_gno_unsupported_asset_transfer_method` | `extra.assetTransferMethod` is not `realm-call` |
| `invalid_auth_capture_gno_unsupported_payment_flow` | `extra.paymentFlow` is not `escrow` |
| `invalid_auth_capture_gno_unsupported_operator_type` | `extra.operatorType` is absent or not `custom` |
| `invalid_auth_capture_gno_extra` | `captureMode`, `escrowRealm`, `paymentId`, `captureDeadline` or `ref` is missing, of the wrong type, or (`captureMode`) not `deferred` |
| `invalid_auth_capture_gno_operator_not_admitted` | `extra.escrowRealm` is not on the allowlist |
| `invalid_auth_capture_gno_lifecycle_not_relayed` | `payload.type` is `capture`, `void` or `refund` |
| `invalid_auth_capture_gno_payload_type` | `payload.type` is anything else but `authorize` |
| `invalid_auth_capture_gno_payload_transaction_could_not_be_decoded` | `payload.transaction` is missing, not a string, not base64, empty, or not a canonical amino `std.Tx` |
| `invalid_auth_capture_gno_payload_signature_count` | not exactly one signature, or a multisig threshold key |
| `invalid_auth_capture_gno_payload_unexpected_message` | not exactly one message, or not a `vm.MsgCall` |
| `invalid_auth_capture_gno_payload_operator_mismatch` | the call's realm is not `extra.escrowRealm` |
| `invalid_auth_capture_gno_payload_function_mismatch` | the call is not to `Authorize` |
| `invalid_auth_capture_gno_payload_arguments_malformed` | not six arguments, or gid, amount or deadline not canonical decimal |
| `invalid_auth_capture_gno_payload_recipient_mismatch` | the payee argument is not `payTo` |
| `invalid_auth_capture_gno_payload_amount_mismatch` | the amount argument is not `amount` |
| `invalid_auth_capture_gno_payload_payment_id_mismatch` | the payment id argument is not `extra.paymentId` |
| `invalid_auth_capture_gno_payload_capture_deadline_mismatch` | the deadline argument is not `extra.captureDeadline` |
| `invalid_auth_capture_gno_payload_ref_mismatch` | the ref argument is not `extra.ref` (or `""`) |
| `invalid_auth_capture_gno_payload_send_not_empty` | the call sends coins |
| `invalid_auth_capture_gno_payload_max_deposit_out_of_range` | `max_deposit` is empty, not one ugnot coin, or above the cap |
| `invalid_auth_capture_gno_capture_deadline_expired` | `captureDeadline` is not after now |
| `invalid_auth_capture_gno_capture_deadline_out_of_range` | `captureDeadline` is further ahead than the hold window |
| `invalid_auth_capture_gno_payload_signature_invalid` | the signature verifies against neither the account's sequence nor the one before it |
| `invalid_auth_capture_gno_payload_sequence_mismatch` | the signature is over a sequence the account already consumed |
| `invalid_auth_capture_gno_simulation_failed` | the signer's account does not exist, or simulation aborted |
| `invalid_auth_capture_gno_transaction_failed` | the node refused the broadcast, or a block executed and aborted it |
| `invalid_auth_capture_gno_payment_already_collected` | the realm answered `already_settled` |
| `invalid_auth_capture_gno_authorize_refused` | the realm answered another reason code, given as `extra.escrowReason` |
| `invalid_auth_capture_gno_unrecognized_result` | the realm answered outside the results above |
| `invalid_auth_capture_gno_approval_required` | the realm answered `needs_approval:<task>`; at settle it carries `extra.approvalTask` and, when configured, `extra.approvalUrl` |
| `invalid_network` | the requirements name a network this facilitator does not serve |
| `invalid_payment_requirements` | `asset` is not `ugnot`, or `amount` not a positive canonical integer |
| `invalid_payload` | `payload.accepted` describes a different offer |
| `invalid_x402_version` | the payload is not x402 version 2 |
| `unsupported_scheme` | the requirements name a scheme this facilitator does not serve |
| `duplicate_settlement` | a copy of a payment this facilitator is settling or recently settled |
| `settlement_pending` | the node admitted the authorization and no block executed it yet; carries the hash |

The reference resource server adds one of its own, `invalid_auth_capture_gno_hold_not_recorded`: a
settle it aborts because the request carries no record to keep the hold in. Before the resource
runs, that abort comes before the facilitator is called, so no hold is placed. A settle that
succeeded but whose receipt names no hold fails as upstream's
`scheme_enrich_settlement_response_failed` instead; the resource is not run, but a hold may have
been placed, and is left to its deadline.

## Network requirements

The answers to the eight requirements of
[`scheme_auth_capture.md`](https://github.com/x402-foundation/x402/blob/main/specs/schemes/auth-capture/scheme_auth_capture.md#network-requirements):

1. **Hold / settlement mechanism.** An escrow realm holds the funds. An admitted realm MUST place a
   hold only when it answers `ok:`, refuse capture from the deadline on, and let the hold be
   released into the payer's budget from then ([Escrow realm requirements](#escrow-realm-requirements)).
   The reference realm does this with budgets: the client deposits into one it owns ahead of time;
   `Authorize` moves the price from the budget's free balance into a hold; `Capture` pays the hold
   to the payee with the realm's banker; `Void` and `Reclaim` release it into the budget, from
   which the owner withdraws. It enforces the deadlines on block time: `Authorize` requires
   `now < captureDeadline <= now + 24h`, `Capture` is refused as `expired` from `captureDeadline`
   on, and `Reclaim` is allowed from then. `refund` is not supported: a captured hold is final, and
   `refundDeadline` is written equal to `captureDeadline`.
2. **Client authorization format.** A signed, unbroadcast `std.Tx` with one `vm.MsgCall` to the
   realm's `Authorize(gid, payTo, amount, paymentId, captureDeadline, ref)`, base64 in
   `payload.transaction` ([Client payment payload](#client-payment-payload)). The payment's
   identity is `(escrowRealm, gid, paymentId)`; `paymentId` is issued by the resource server in the
   requirements, and the hold id the realm derives from it is returned as `extra.holdId`.
3. **Operator model.** `custom`: the operator is an allowlisted escrow realm. The facilitator
   relays `authorize` only; `charge` and `refund` are not supported. An admitted realm MUST let
   only the payee capture, and MUST let the payer recover the hold after the deadline without the
   payee. The reference realm lets the payee capture and void, called directly on the realm, and
   opens `reclaim` to anyone once the deadline passes, since it returns the funds to the client's
   budget only.
4. **Server consent.** No server-consented operation is relayed, so the facilitator authenticates
   none. An admitted realm MUST capture and void only on the payee's own call. The reference realm
   authenticates the payee as its immediate caller: a user whose address is the payee, or, for a
   realm payee, a call from that realm's code.
5. **Replay protection.** An admitted realm MUST capture at most the held amount and hold a
   `(gid, paymentId)` at most once. In the reference realm `capture` is not repeatable: it pays the
   whole hold and moves it out of `held`, so any later lifecycle call on it is refused as
   `bad_state`. `refund` does not exist. The collect itself is single-use three ways: the realm
   holds a `paymentId` once per budget
   (`invalid_auth_capture_gno_payment_already_collected`), the chain consumes the signer's
   sequence (`invalid_auth_capture_gno_payload_sequence_mismatch`), and the facilitator settles a
   transaction hash once (`duplicate_settlement`).
6. **Per-operation verification and settlement.** `authorize`: [Verification](#verification) and
   [Settlement](#settlement); the call made is the client's own transaction, broadcast as received.
   Any lifecycle payload is refused as `invalid_auth_capture_gno_lifecycle_not_relayed`, any other
   operation as `invalid_auth_capture_gno_payload_type`.
7. **Refund funding.** Not applicable: no refund is relayed, and the facilitator holds no key and
   pays no fee, so it cannot become a source of value. A realm offering refunds funds them out of
   band under its own rules.
8. **Sync capture-and-void.** Not relayed: no `/settle` finalizes a hold. The reference realm
   captures a hold in full; a realm that supports a partial capture releasing the remainder does
   so in its own call, out of band. The resource server finalizes synchronously in the request or
   asynchronously after it, as it chooses.

## Exposures and client obligations

- **A session's reach is its allow paths.** A session scoped to `vm/exec:<escrowRealm>` can call
  every function of that realm, and one scoped to a namespace such as `vm/exec:gno.land/r/x402`
  every realm under it. Scope a paying session to the escrow realm's path unless it must pay into
  several.
- **The client signs whatever amount the offer names.** Only its own spend controls and the
  realm's budget cap it. A budget holds no more than the client deposits into it.
- **Settle-once is per facilitator process.** The claim on a transaction's hash is in memory. Two
  facilitators handed the same authorization may each answer for its one delivery; the realm
  still holds the payment id once, so only one hold exists.
- **`approvalUrl` comes through the resource server.** A client MUST NOT open or show it unless its
  origin is one the client trusts as its approver.
- **A hold the server never settles is locked until its deadline.** A client SHOULD refuse
  deadlines further ahead than it is willing to wait.

The reference client (`@gnolang/x402/auth-capture/client`) refuses to sign an offer unless:

- the network is `gno:<chain-id>`, the scheme `auth-capture` and the asset `ugnot`;
- the amount is a canonical positive int64, and `payTo` is present;
- `assetTransferMethod` and `paymentFlow` are absent, `null` or the binding's values;
- `operatorType` is `custom` and `captureMode` is `deferred`;
- `escrowRealm` is on the client's own allowlist;
- `paymentId` is a non-empty string, and `ref` absent or a string;
- `captureDeadline` is after now and at most `maxHoldSeconds` (24 hours by default) ahead.

It also caps its `max_deposit` at 1000000ugnot and its fee at `maxFee` (1 GNOT by default). It
passes an `approvalUrl` on only when it is at the configured approver origin, which must be https,
or http on a loopback host, and carries no userinfo.

## Middleware gaps

The stock x402 middleware needs two additions to carry this binding, which `server/authcapture`
provides until upstream has them:

- **`Wrap`** shows `EnhancePaymentRequirements` the payload a paid request accepted. The
  middleware rebuilds a paid request's requirements without it and settles under that rebuilt copy,
  so a server issuing a fresh `paymentId` and `captureDeadline` per offer would never match the
  terms the client signed. Upstream exposing the decoded payload to `EnhancePaymentRequirements`
  removes the need for it.
- **`RelayApprovals`** copies `extra.approvalTask` and `extra.approvalUrl` off an
  `invalid_auth_capture_gno_approval_required` settle, and `Wrap` puts them back into the 402's
  `PAYMENT-RESPONSE`. The middleware turns a refused settle into a `SettleError`, which carries no
  `extra`, and builds the 402 without it, so the client would never learn where to approve.
  Upstream copying a settle refusal's `extra` into `PAYMENT-RESPONSE` removes the need for it.

A transport other than HTTP calls `WithPayment` on the request's context instead of `Wrap`.

## Test coverage

`make test-e2e` runs these against a real in-memory node with the reference escrow realm, the
facilitator, and, where a seller is involved, a `server/authcapture` seller on the stock middleware
paid by the TypeScript client on a stock x402 client:

| Scenario (`e2e/testdata/authcapture/`) | Proves |
|---|---|
| `hold_once_per_payment_id` | a hold per payment id; a fresh transaction for the same id is refused as `payment_already_collected` without being broadcast |
| `seller_captures_the_hold` | the hold is placed before the resource runs; a replayed payment and a fresh one for the same offer are refused and not served; the seller captures one hold and voids another |
| `void_when_the_resource_fails` | a resource failing after the hold is voided by the seller, restoring the budget; a voided hold cannot be captured |
| `reclaim_after_the_deadline` | a hold the seller never settles cannot be reclaimed before its deadline; after it, capture is refused as `expired` and anyone reclaims it into the budget |
| `a_session_pays_the_seller` | a session key pays as its owner, scoped to the realm (`vm/exec:gno.land/r/x402/escrow`) or to its namespace (`vm/exec:gno.land/r/x402`); a session for `bank/send` only is refused as `simulation_failed` before broadcast |

The reference realm has no approver, so the approval round trip — `needs_approval` at settle, the
link in the 402, approval, and the retry under the same terms — is covered by unit tests in the
facilitator, the server and the client only. It is proven end to end against an escrow realm with
an approver, outside this repository.
