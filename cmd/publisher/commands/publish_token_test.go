package commands_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/registry/cmd/publisher/commands"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublishExpiredToken(t *testing.T) {
	const runner = "https://test.actions.githubusercontent.com/id?api-version=2.0"
	for _, tc := range []struct {
		name, method, registry, endpoint string
		renew                            bool
	}{
		{"interactive", "github", commands.DefaultRegistryURL, runner, false},
		{"custom", commands.MethodGitHubOIDC, "https://registry.modelcontextprotocol.io.example.org", runner, false},
		{"untrusted runner", commands.MethodGitHubOIDC, commands.DefaultRegistryURL, "https://example.org/id", false},
		{"oidc", commands.MethodGitHubOIDC, commands.DefaultRegistryURL, runner, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Unix(1, 0))}).SignedString([]byte("test"))
			require.NoError(t, err)
			path := SetupTestToken(t, tc.registry, expired)
			data, err := json.Marshal(map[string]string{"method": tc.method, "token": expired, "registry": tc.registry})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0600))
			CreateTestServerJSON(t, apiv0.ServerJSON{Name: "com.example/test", Version: "1.0.0"})
			t.Setenv("GITHUB_ACTIONS", "true")
			t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", tc.endpoint)
			t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "test-request")
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			var calls []string
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, r.URL.Path)
				var body string
				switch r.URL.Path {
				case "/id":
					body = `{"value":"oidc"}`
				case "/v0/auth/github-oidc":
					body = `{"registry_token":"fresh"}`
				case "/v0/publish":
					require.Equal(t, "Bearer fresh", r.Header.Get("Authorization"))
					body = `{"server":{}}`
				default:
					t.Fatal("unexpected request")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			err = commands.PublishCommand(nil)
			if tc.renew {
				require.NoError(t, err)
				require.Equal(t, []string{"/id", "/v0/auth/github-oidc", "/v0/publish"}, calls)
			} else {
				require.ErrorContains(t, err, "token expired")
				require.Empty(t, calls)
			}
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, data, after)
		})
	}
}
