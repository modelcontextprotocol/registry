package validators

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

const oauthTarget = "https://mcp.example.com/"
const oauthResource = "https://mcp.example.com/.well-known/oauth-protected-resource"
const oauthIssuer = "https://cloud.example.com/v1/oauth2/console"
const oauthName = "io.github.example/mcp"
const challenge = `Bearer error="invalid_token", error_description="Authentication required", resource_metadata="` + oauthResource + `", scope="openid profile"`
const resourceDocument = `{"resource":"` + oauthTarget + `","authorization_servers":["` + oauthIssuer + `"],"bearer_methods_supported":["header"]}`
const issuerDocument = `{"issuer":"` + oauthIssuer + `","authorization_endpoint":"` + oauthIssuer + `/authorize","token_endpoint":"` + oauthIssuer + `/token","code_challenge_methods_supported":["S256"]}`

func previewResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}
func TestOAuthChallenge(t *testing.T) {
	for _, bad := range []string{"", challenge + ",", "Basic " + challenge, challenge + ", " + challenge, challenge + `, resource_metadata="` + oauthResource + `"`, strings.Replace(challenge, "mcp.example", "other.example", 1), strings.Replace(challenge, "oauth-protected-resource", "random", 1)} {
		require.Empty(t, resourceChallenge(oauthTarget, []string{bad}))
	}
	require.Empty(t, resourceChallenge(oauthTarget, []string{challenge, challenge}))
	r := probeMCP(t.Context(), probeTransport(func(*http.Request) *http.Response {
		resp := previewResponse(401, "")
		resp.Header.Set("WWW-Authenticate", challenge)
		return resp
	}), oauthTarget)
	require.Equal(t, oauthResource, r.OAuthMetadata)
	require.False(t, r.Verified())
	data, err := json.Marshal(r)
	require.NoError(t, err)
	require.JSONEq(t, `{"status":401}`, string(data))
	require.True(t, publisherDomain("com.example/test", "mcp.example.com"))
	require.False(t, publisherDomain("com.example/test", "notexample.com"))
	require.False(t, publisherDomain("io.github.example/test", "example.github.io"))
	require.False(t, publisherDomain("uk.co/test", "mcp.example.co.uk"))
}

func TestOAuthDiscoveryAndExplicitGrant(t *testing.T) {
	for _, tc := range []struct {
		name, resource, issuer string
		valid, auth            bool
	}{
		{"approved", resourceDocument, issuerDocument, true, true},
		{"anonymous", resourceDocument, issuerDocument, true, false},
		{"expired", resourceDocument, issuerDocument, true, false},
		{"wrong server", resourceDocument, issuerDocument, true, false},
		{"different path", resourceDocument, issuerDocument, true, false},
		{"wrong issuer grant", resourceDocument, issuerDocument, true, false},
		{"resource mismatch", strings.Replace(resourceDocument, oauthTarget, oauthTarget+"tenant", 1), issuerDocument, false, false},
		{"foreign", strings.Replace(resourceDocument, "cloud.example.com", "foreign.org", 1), issuerDocument, false, false},
		{"issuer mismatch", resourceDocument, strings.Replace(issuerDocument, oauthIssuer, oauthIssuer+"/other", 1), false, false},
		{"oversized", resourceDocument + strings.Repeat(" ", 65536), issuerDocument, false, false},
		{"no PKCE", resourceDocument, strings.Replace(issuerDocument, "S256", "plain", 1), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := oauthGrant{Server: oauthName, Endpoint: oauthTarget, Issuer: oauthIssuer, Token: "fixture-only", ExpiresAt: time.Now().Add(10 * time.Minute)}
			switch tc.name {
			case "expired":
				grant.ExpiresAt = time.Now().Add(-time.Minute)
			case "wrong server":
				grant.Server += "-other"
			case "different path":
				grant.Endpoint += "other"
			case "wrong issuer grant":
				grant.Issuer += "/other"
			}
			b := &oauthBudget{remaining: 16, limiter: rate.NewLimiter(rate.Inf, 1), used: map[string]int{}}
			if tc.name != "anonymous" {
				b.grants = []oauthGrant{grant}
			}
			posts := 0
			transport := probeTransport(func(req *http.Request) *http.Response {
				require.Empty(t, req.Header.Get("Cookie"))
				if req.Method == http.MethodGet {
					require.Empty(t, req.Header.Get("Authorization"))
					if req.URL.String() == oauthResource {
						return previewResponse(200, tc.resource)
					}
					require.Equal(t, "https://cloud.example.com/.well-known/oauth-authorization-server/v1/oauth2/console", req.URL.String())
					return previewResponse(200, tc.issuer)
				}
				require.True(t, tc.auth)
				require.Equal(t, oauthTarget, req.URL.String())
				require.Equal(t, "Bearer fixture-only", req.Header.Get("Authorization"))
				var msg struct{ Method string }
				require.NoError(t, json.NewDecoder(req.Body).Decode(&msg))
				posts++
				switch msg.Method {
				case "initialize":
					return previewResponse(200, initReply)
				case "notifications/initialized":
					return previewResponse(202, "")
				case "tools/list":
					return previewResponse(200, listReply)
				default:
					t.Fatal("unexpected method")
				}
				return nil
			})
			target := &oauthTransport{budget: b, host: "mcp.example.com", ip: "8.8.8.8", next: transport}
			proof := b.discover(t.Context(), oauthName, oauthTarget, oauthResource, target, func(_ context.Context, raw string) (*oauthTransport, func()) {
				require.Equal(t, oauthIssuer, raw)
				return &oauthTransport{budget: b, host: "cloud.example.com", ip: "8.8.8.8", next: transport}, func() {}
			})
			require.Equal(t, tc.valid, proof.Discovery != "")
			require.Equal(t, tc.auth, proof.Publisher)
			require.Equal(t, tc.auth, proof.Authenticated)
			if tc.auth {
				require.Equal(t, 3, posts)
			} else {
				require.Zero(t, posts)
			}
			raw, err := json.Marshal(proof)
			require.NoError(t, err)
			require.NotContains(t, string(raw), grant.Token)
			require.NotContains(t, string(raw), oauthIssuer)
		})
	}
}

func TestOAuthNetworkBudget(t *testing.T) {
	for _, status := range []int{200, 429, 503, 302} {
		b := &oauthBudget{remaining: 16, limiter: rate.NewLimiter(rate.Inf, 1), used: map[string]int{}}
		calls := 0
		dst := &oauthTransport{budget: b, host: "mcp.example.com", ip: "8.8.8.8", next: probeTransport(func(*http.Request) *http.Response {
			calls++
			r := previewResponse(status, resourceDocument)
			r.Header.Set("Location", "https://elsewhere.example/")
			return r
		})}
		for i := range 10 {
			if i == 3 {
				dst.host = "alias.example.com"
			}
			ok := metadataJSON(t.Context(), dst, "https://"+dst.host+resourcePath, &struct{}{})
			require.Equal(t, status == 200 && i < 6, ok)
		}
		if status == 429 || status == 503 {
			require.Equal(t, 1, calls)
		} else {
			require.Equal(t, 6, calls)
		}
	}
}

func TestOAuthGrantFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants.json")
	require.NoError(t, os.WriteFile(path, []byte(`[{"server":"io.github.example/mcp","endpoint":"https://mcp.example.com/","issuer":"https://cloud.example.com/v1/oauth2/console","expiresAt":"2030-01-01T00:00:00Z"}]`), 0600))
	require.Len(t, loadGrants(path), 1)
	require.Empty(t, loadGrants(""))
	require.NoError(t, os.WriteFile(path, []byte("["), 0600))
	require.Empty(t, loadGrants(path))
}

func TestOAuthBudgetAcrossRotatingDestinations(t *testing.T) {
	b := &oauthBudget{remaining: 16, limiter: rate.NewLimiter(rate.Inf, 1), used: map[string]int{}}
	calls := 0
	dst := &oauthTransport{budget: b, next: probeTransport(func(*http.Request) *http.Response {
		calls++
		return previewResponse(200, resourceDocument)
	})}
	for i, host := range []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"} {
		dst.host = host
		for j := range 10 {
			dst.ip = fmt.Sprintf("192.0.2.%d", i*10+j)
			ok := metadataJSON(t.Context(), dst, "https://"+host+resourcePath, &struct{}{})
			require.Equal(t, j < 6 && i*6+j < 16, ok)
		}
	}
	require.Equal(t, 16, calls)
}

func TestOAuthGrantSchedulingHint(t *testing.T) {
	b := oauthBudget{grants: []oauthGrant{{Server: oauthName, Endpoint: oauthTarget, Issuer: oauthIssuer, Token: "fixture", ExpiresAt: time.Now().Add(time.Minute)}}}
	require.True(t, b.hasGrant(oauthName, oauthTarget))
	require.False(t, b.hasGrant(oauthName+"-other", oauthTarget))
	require.False(t, b.hasGrant(oauthName, oauthTarget+"tenant"))
	require.Nil(t, b.match(oauthName, oauthTarget, "https://wrong.example.org"))
	for _, offset := range []time.Duration{-time.Minute, 2 * time.Hour} {
		b.grants[0].ExpiresAt = time.Now().Add(offset)
		require.False(t, b.hasGrant(oauthName, oauthTarget))
	}
}
