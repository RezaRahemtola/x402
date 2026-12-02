package authcapture_test

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gnolang/gno/tm2/pkg/amino"
	"github.com/gnolang/gno/tm2/pkg/crypto"
	"github.com/gnolang/gno/tm2/pkg/crypto/keys"
	"github.com/gnolang/gno/tm2/pkg/std"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gnolang/x402/facilitator/authcapture"
	"github.com/gnolang/x402/internal/gnotx"
)

// The fixtures are authorizations the TypeScript mechanism in
// client/src/authcapture signed for tsOffer, against the account state
// tsAccount holds: testdata/tsclient/sign.mjs holds the same numbers, and the
// TypeScript test signs them again and compares. They are committed, so this
// test needs no JS toolchain.
//
//go:generate ./testdata/tsclient/regen.sh
const (
	tsMasterFixture  = "tsclient_master_authorize.b64"
	tsSessionFixture = "tsclient_session_authorize.b64"

	// tsDeadline is the fixtures' fixed capture deadline, 2100-01-01.
	tsDeadline = 4_102_444_800

	test1Mnemonic   = "source bonus chronic canvas draft south burst lottery vacant surface solve popular case indicate oppose farm nothing bullet exhibit title speed wink action roast"
	sessionMnemonic = "dance carry grunt uphold cloth wire usage usage clock reduce surprise page destroy reopen multiply away defense promote person web cigar immense armed enough"
)

func pubKeyOf(t *testing.T, mnemonic string) crypto.PubKey {
	t.Helper()
	info, err := keys.NewInMemory().CreateAccount("k", mnemonic, "", "", 0, 0)
	require.NoError(t, err)
	return info.GetPubKey()
}

// tsNode is a chain on which the fixture's signer holds account, and on which
// the hold is placed.
type tsNode struct {
	*node
	account std.Account
}

func (n tsNode) SignerAccount(context.Context, *std.Tx) (gnotx.SignerAccount, error) {
	return gnotx.SignerAccount{Account: n.account}, nil
}

func tsFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err, "fixture missing — regenerate with go generate ./facilitator/authcapture")
	return strings.TrimSpace(string(raw))
}

// tsFacilitator admits the fixtures' far-off deadline, which no real hold
// window does.
func tsFacilitator(account std.Account) *authcapture.Facilitator {
	return newFacilitator(tsNode{node: okNode(), account: account},
		authcapture.Config{MaxHoldWindow: time.Duration(tsDeadline-time.Now().Unix()+3600) * time.Second})
}

// TestATypeScriptAuthorizationVerifies is the cross-language check: what the
// TypeScript client signs passes every static rule, and its signature
// verifies against the payer's account at the account's number and sequence.
func TestATypeScriptAuthorizationVerifies(t *testing.T) {
	test1 := pubKeyOf(t, test1Mnemonic)
	f := tsFacilitator(&std.BaseAccount{Address: test1.Address(), AccountNumber: 12, Sequence: 7})

	res, err := verify(f, requirements(tsDeadline), tsFixture(t, tsMasterFixture))
	require.NoError(t, err)

	assert.True(t, res.IsValid)
	assert.Equal(t, test1.Address().String(), res.Payer)
}

// TestATypeScriptSessionAuthorizationVerifies is the same for a session key:
// the call's caller is the master, and the signature verifies against the
// session account's own key, number and sequence.
func TestATypeScriptSessionAuthorizationVerifies(t *testing.T) {
	session := pubKeyOf(t, sessionMnemonic)
	f := tsFacilitator(&std.BaseAccount{Address: session.Address(), PubKey: session, AccountNumber: 34, Sequence: 3})
	fixture := tsFixture(t, tsSessionFixture)

	raw, err := base64.StdEncoding.DecodeString(fixture)
	require.NoError(t, err)
	var tx std.Tx
	require.NoError(t, amino.Unmarshal(raw, &tx))
	require.Len(t, tx.Signatures, 1)
	assert.Equal(t, session.Address(), tx.Signatures[0].SessionAddr)

	res, err := verify(f, requirements(tsDeadline), fixture)
	require.NoError(t, err)

	assert.True(t, res.IsValid)
	assert.Equal(t, pubKeyOf(t, test1Mnemonic).Address().String(), res.Payer)
}
