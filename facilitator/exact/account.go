package exact

import "github.com/gnolang/x402/internal/gnotx"

// SignerAccount is the on-chain account a transaction's signature is verified
// against.
//
// Verification reads the account's stored key, number and sequence.
type SignerAccount = gnotx.SignerAccount

// AccountReader resolves the account a transaction's signature is verified
// against.
type AccountReader = gnotx.AccountReader
