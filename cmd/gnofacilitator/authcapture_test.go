package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	gnoclient "github.com/gnolang/gno/gno.land/pkg/gnoclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402 "github.com/x402-foundation/x402/go/v2"

	"github.com/gnolang/x402/facilitator"
	"github.com/gnolang/x402/facilitator/exact"
)

func TestAuthCaptureOptions_AcceptsAnOriginWithATrailingSlash(t *testing.T) {
	_, err := authCaptureOptions(nil, []string{"gno.land/r/a/escrow"}, "dev", "https://bridge.example:8443/")
	require.NoError(t, err)
}

func TestAuthCaptureOptions_NoRealmServesExactAlone(t *testing.T) {
	opts, err := authCaptureOptions(nil, nil, "dev", "")
	require.NoError(t, err)
	assert.Empty(t, opts)
}

// TestAuthCaptureOptions_ServesTheAllowlist pins that an -escrow-realm serves
// auth-capture beside exact, publishing every realm it admits.
func TestAuthCaptureOptions_ServesTheAllowlist(t *testing.T) {
	node := exact.NewGnoclientNode(&gnoclient.Client{})
	opts, err := authCaptureOptions(node, []string{"gno.land/r/a/escrow", "gno.land/r/b/escrow"}, "dev", "https://bridge.example")
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	facilitator.New(node, "dev", opts...).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/supported", nil))
	var resp x402.SupportedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Kinds, 2)
	assert.Equal(t, "auth-capture", resp.Kinds[1].Scheme)
	assert.Len(t, resp.Kinds[1].Extra["operators"], 2)
}

// TestAuthCaptureOptions_RefusesWhatCannotServe refuses, before serving, a
// realm no MsgCall can name, an approval URL that is not an http(s) origin, and
// an approval URL with no escrow to send approvers from.
func TestAuthCaptureOptions_RefusesWhatCannotServe(t *testing.T) {
	cases := map[string]struct {
		realms      []string
		approvalURL string
	}{
		"pure package":          {[]string{"gno.land/p/a/escrow"}, ""},
		"not a path":            {[]string{"escrow"}, ""},
		"relative approval url": {[]string{"gno.land/r/a/escrow"}, "bridge.example"},
		"other scheme":          {[]string{"gno.land/r/a/escrow"}, "ftp://bridge.example"},
		"approval url alone":    {nil, "https://bridge.example"},
		"approval url path":     {[]string{"gno.land/r/a/escrow"}, "https://bridge.example/app"},
		"approval url query":    {[]string{"gno.land/r/a/escrow"}, "https://bridge.example?x=1"},
		"approval url fragment": {[]string{"gno.land/r/a/escrow"}, "https://bridge.example#x"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := authCaptureOptions(nil, c.realms, "dev", c.approvalURL)
			assert.Error(t, err)
		})
	}
}
