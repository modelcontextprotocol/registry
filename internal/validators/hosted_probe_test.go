package validators_test

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/stretchr/testify/require"
)

func TestHostedProbeRejectsUnsafeTargets(t *testing.T) {
	for _, target := range []string{"https://127.0.0.1/", "https://[::1]/", "https://10.0.0.1/", "https://example.org", "https://user@example.com", "https://example.com/?token=x", "https://example.com/{id}", "http://example.com", "https://example.com:8443"} {
		require.Zero(t, validators.HostedStatus(context.Background(), target, []string{"127.0.0.1", "::1", "10.0.0.1", "example.com"}), target)
	}
}
