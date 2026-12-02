package gnotx

import (
	"context"
	"errors"
	"time"

	abci "github.com/gnolang/gno/tm2/pkg/bft/abci/types"
	x402 "github.com/x402-foundation/x402/go/v2"
)

// DeliveryWait bounds how long a settle waits for a block to execute the payment
// it broadcast, as long as a node's own broadcast_tx_commit waits by default. A
// payment no block executed by then is answered settlement_pending.
const DeliveryWait = 10 * time.Second

// DeliveryMargin is how long before the request's own deadline that wait ends,
// so its answer is written before the server's timeout answers in its place.
const DeliveryMargin = time.Second

// NoVerdictError reports a payment the facilitator could not decide: the chain it
// checks against could not be read, the request ended before a broadcast, or the
// node never answered the broadcast. It carries no reason code, because nothing
// was established about the payment.
type NoVerdictError struct {
	// Payer is the address the payment's transaction claims to pay from, whether
	// or not its signature verified, or empty when the transaction did not decode.
	// It is for the operator's log; no answer carries it.
	Payer string
	Err   error
}

func (e *NoVerdictError) Error() string { return "no verdict on the payment: " + e.Err.Error() }

func (e *NoVerdictError) Unwrap() error { return e.Err }

// PaymentVerdict is what a check concluded about a payment.
type PaymentVerdict int

const (
	// PaymentAccepted reports a payment nothing the check read refuses.
	PaymentAccepted PaymentVerdict = iota

	// PaymentRefused reports a payment that will not settle, with a reason
	// naming why.
	PaymentRefused

	// NoVerdict reports that the check could not run, because the chain it
	// decides against could not be read. It is not a refusal: the payment is
	// neither valid nor invalid here, and saying either would state something
	// the checker does not know.
	NoVerdict
)

// ChainRefused reports whether a chain access error is the chain's own answer
// about the transaction rather than a failure to reach it.
//
// gno answers every refusal it decides — a signer with no account, a balance too
// low, an expired session, a delivery the VM aborted — with an abci.Error, the
// type the node puts in the response it returns. A dial failure, a timeout, an
// RPC-level error and an encoding change carry none, and none of them says
// anything about the payment. The test is by type on purpose: tm2's JSON-RPC
// layer flattens its own failures into one code whose prose is the only
// difference, and no answer here may rest on an upstream error string.
func ChainRefused(err error) bool {
	_, ok := errors.AsType[abci.Error](err)
	return ok
}

// deliveryDeadline is when a settle stops waiting for its delivery: DeliveryWait
// after now, or DeliveryMargin before ctx's own deadline when that comes first.
func deliveryDeadline(ctx context.Context, now time.Time) time.Time {
	deadline := now.Add(DeliveryWait)
	if requestDeadline, ok := ctx.Deadline(); ok && requestDeadline.Add(-DeliveryMargin).Before(deadline) {
		deadline = requestDeadline.Add(-DeliveryMargin)
	}
	return deadline
}

// Delivery waits for a block to execute the payment the node admitted under
// hash, and answers for it: settled, refused with refusedReason and the hash when
// the block aborted it, or pending when no block was seen executing it in time.
func Delivery(ctx context.Context, node Node, network x402.Network, hash, payer, refusedReason string) (*x402.SettleResponse, error) {
	ctx, cancel := context.WithDeadline(ctx, deliveryDeadline(ctx, time.Now()))
	defer cancel()

	err := node.AwaitDelivery(ctx, hash)
	switch {
	case err == nil:
		return &x402.SettleResponse{Success: true, Transaction: hash, Network: network, Payer: payer}, nil
	case ChainRefused(err):
		return nil, x402.NewSettleError(refusedReason, payer, network, hash, err.Error())
	}
	return nil, x402.NewSettleError(x402.ErrSettlementPending, payer, network, hash, err.Error())
}
