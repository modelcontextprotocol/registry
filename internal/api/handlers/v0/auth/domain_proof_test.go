package auth_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	handlers "github.com/modelcontextprotocol/registry/internal/api/handlers/v0/auth"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/domainproof"
	"github.com/stretchr/testify/require"
)

func TestBoundDomainProof(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	record := "v=MCPv1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)
	const base = "https://registry.test"
	const other = "other.example"
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32), DomainAuthURL: base, RequireBoundDomainProofs: true}
	manager := auth.NewJWTManager(cfg)
	dns := handlers.NewDNSAuthHandler(cfg, manager)
	dns.SetResolver(&MockDNSResolver{txtRecords: map[string][]string{testDomain: {record}, other: {record}}})
	web := handlers.NewHTTPAuthHandler(cfg, manager)
	web.SetFetcher(&MockHTTPKeyFetcher{keyResponses: map[string]string{testDomain: record, other: record}})
	type exchange func(context.Context, string, string, string) (*auth.TokenResponse, error)
	for method, login := range map[string]exchange{"dns": dns.ExchangeToken, "http": web.ExchangeToken} {
		t.Run(method, func(t *testing.T) {
			cfg.RequireBoundDomainProofs = true
			now := time.Now().UTC().Format(time.RFC3339)
			prefix, err := domainproof.Prefix(base, method, testDomain)
			require.NoError(t, err)
			sign := func(message string) string { return hex.EncodeToString(ed25519.Sign(priv, []byte(message))) }
			proof := domainproof.Marker + sign(prefix+now)
			_, err = login(t.Context(), testDomain, now, proof)
			require.NoError(t, err)
			_, err = login(t.Context(), other, now, proof)
			require.ErrorContains(t, err, "signature verification failed")
			cfg.DomainAuthURL = "https://staging.test"
			_, err = login(t.Context(), testDomain, now, proof)
			require.ErrorContains(t, err, "signature verification failed")
			cfg.DomainAuthURL = ""
			_, err = login(t.Context(), testDomain, now, proof)
			require.ErrorContains(t, err, "MCP_REGISTRY_DOMAIN_AUTH_URL")
			cfg.DomainAuthURL = base
			otherMethod := map[string]exchange{"dns": web.ExchangeToken, "http": dns.ExchangeToken}[method]
			_, err = otherMethod(t.Context(), testDomain, now, proof)
			require.ErrorContains(t, err, "signature verification failed")
			expired := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
			_, err = login(t.Context(), testDomain, expired, domainproof.Marker+sign(prefix+expired))
			require.ErrorContains(t, err, "outside valid window")
			_, err = login(t.Context(), testDomain, now, sign(now))
			require.ErrorContains(t, err, "upgrade")
			cfg.RequireBoundDomainProofs = false
			_, err = login(t.Context(), testDomain, now, sign(now))
			require.NoError(t, err)
			_, err = login(t.Context(), testDomain, now, proof)
			require.NoError(t, err)
			_, err = login(t.Context(), testDomain, now, domainproof.Marker+sign(now))
			require.ErrorContains(t, err, "signature verification failed")
		})
	}
}
