package domainproof_test

import (
	"testing"

	"github.com/modelcontextprotocol/registry/internal/domainproof"
	"github.com/stretchr/testify/require"
)

func TestPrefix(t *testing.T) {
	got, err := domainproof.Prefix("https://Registry.Example:443/Team/", "dns", "example.org")
	require.NoError(t, err)
	require.Equal(t, "mcp-registry-domain-v2\nhttps://registry.example/Team\ndns\nexample.org\n", got)
	for _, base := range []string{"https://registry.example/team", "http://registry.example/Team", "https://registry.example:444/Team"} {
		other, err := domainproof.Prefix(base, "dns", "example.org")
		require.NoError(t, err)
		require.NotEqual(t, got, other)
	}
	for _, raw := range []string{"", "registry.test", "https://", "ftp://example.org", "https://name@example.org", "https://example.org?q", "https://example.org#fragment"} {
		_, err := domainproof.BaseURL(raw)
		require.Error(t, err)
	}
}
