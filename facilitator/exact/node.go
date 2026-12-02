package exact

import (
	gnoclient "github.com/gnolang/gno/gno.land/pkg/gnoclient"

	"github.com/gnolang/x402/internal/gnotx"
)

// GnoclientNode is the gnoclient-backed chain access returned by
// NewGnoclientNode.
type GnoclientNode = gnotx.GnoclientNode

// NewGnoclientNode adapts a gnoclient.Client to the chain access a facilitator
// settles through. It holds no mutable state beyond the client handle, so one
// instance is safe to share across concurrent handler goroutines. The client
// needs no signer: a facilitator does not sign, it relays transactions the payer
// already signed.
func NewGnoclientNode(cli *gnoclient.Client) *GnoclientNode { return gnotx.NewGnoclientNode(cli) }
