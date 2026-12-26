package v0

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
)

// The caller has already checked the action and resource. Use only the ID
// attached to the target namespace, never the ID of an organization member.
func githubWriteContext(ctx context.Context, claims *auth.JWTClaims, name string) context.Context {
	if claims.AuthMethod != auth.MethodGitHubAT && claims.AuthMethod != auth.MethodGitHubOIDC {
		return ctx
	}
	namespace, _, _ := strings.Cut(name, "/")
	for _, p := range claims.Permissions {
		if p.ResourcePattern == namespace+"/*" {
			return database.WithGitHubOwner(ctx, namespace, p.GitHubOwnerID)
		}
	}
	// After activation the write transaction rejects a missing owner ID.
	return database.WithGitHubOwner(ctx, namespace, 0)
}
