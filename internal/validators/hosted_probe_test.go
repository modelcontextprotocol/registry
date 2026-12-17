package validators_test

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/stretchr/testify/require"
)

func TestHostedProbeRejectsUnsafeTargets(t *testing.T) {
	require.Zero(t, validators.HostedStatus(t.Context(), "https://example.org", []string{"example.com"}))
	require.Zero(t, validators.ProbeHosted(t.Context(), "https://example.com/other", "streamable-http", nil, []string{"https://example.com/mcp"}))
	require.Zero(t, validators.ProbeHosted(t.Context(), "https://example.com/mcp", "sse", nil, []string{"https://example.com/mcp"}))
	for _, target := range []string{"https://127.0.0.1/", "https://[::1]/", "https://10.0.0.1/", "https://user@example.com", "https://example.com/?token=x", "https://example.com/{id}", "http://example.com", "https://example.com:8443"} {
		require.Zero(t, validators.ProbeHosted(t.Context(), target, "streamable-http", nil, []string{target}), target)
		require.Zero(t, validators.HostedStatus(context.Background(), target, []string{"127.0.0.1", "::1", "10.0.0.1", "example.com"}), target)
	}
}
