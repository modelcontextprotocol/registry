package auth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTokenDestinationWarning(t *testing.T) {
	for _, test := range []struct {
		target string
		warn   bool
	}{
		{"https://registry.modelcontextprotocol.io/v0/auth/github-at", false},
		{"https://registry.modelcontextprotocol.io.example/v0/auth/github-at", true},
		{"https://user:fixture@custom.example:444/fixture?fixture", true},
		{"http://registry.modelcontextprotocol.io/v0/auth/github-at", true},
	} {
		u, err := url.Parse(test.target)
		require.NoError(t, err)
		var out bytes.Buffer
		warnTokenDestination(&out, u)
		require.Equal(t, test.warn, out.Len() > 0)
		if test.warn {
			require.Contains(t, out.String(), u.Host)
		}
		require.NotContains(t, out.String(), "fixture")
	}
}

func TestGitHubLoginRejectsRedirect(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	t.Setenv("MCP_GITHUB_TOKEN", "fixture")
	provider := NewGitHubATProvider(origin.URL, "")
	require.NoError(t, provider.Login(t.Context()))
	_, err := provider.GetToken(t.Context())
	require.ErrorContains(t, err, "redirected")
	require.NotContains(t, err.Error(), "fixture")
	require.False(t, followed.Load())
}
