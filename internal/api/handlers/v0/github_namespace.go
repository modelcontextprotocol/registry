package v0

import (
	"context"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
)

var githubNamespace = regexp.MustCompile(`^io[.]github[.][a-zA-Z0-9-]+$`)

// Keep exact grants on the ordinary path. After a rename or capitalization change,
// check the stored ID before running any external validation.
func publisherContext(ctx context.Context, registry service.RegistryService, manager *auth.JWTManager, claims *auth.JWTClaims, name string, allowEdit bool) (context.Context, bool, error) {
	if manager.HasPermission(name, auth.PermissionActionPublish, claims.Permissions) ||
		(allowEdit && manager.HasPermission(name, auth.PermissionActionEdit, claims.Permissions)) {
		return githubWriteContext(ctx, claims, name), true, nil
	}
	if claims.AuthMethod != auth.MethodGitHubAT && claims.AuthMethod != auth.MethodGitHubOIDC {
		return ctx, false, nil
	}
	namespace, _, ok := strings.Cut(name, "/")
	if !ok || !githubNamespace.MatchString(namespace) {
		return ctx, false, nil
	}
	id, err := registry.GitHubServerOwnerID(ctx, name)
	if err != nil {
		return ctx, false, auth.ErrNamespacePolicyUnavailable
	}
	if id == 0 {
		return ctx, false, nil
	}
	for _, p := range claims.Permissions {
		login, wildcard := strings.CutSuffix(p.ResourcePattern, "/*")
		if p.Action == auth.PermissionActionPublish && p.GitHubOwnerID == id &&
			wildcard && githubNamespace.MatchString(login) {
			return database.WithGitHubExistingServer(ctx, name, id), true, nil
		}
	}
	return ctx, false, nil
}

// The caller has already checked the action and resource. Use only the ID
// attached to the target namespace, never the ID of an organization member.
func githubWriteContext(ctx context.Context, claims *auth.JWTClaims, name string) context.Context {
	if claims.AuthMethod != auth.MethodGitHubAT && claims.AuthMethod != auth.MethodGitHubOIDC {
		return ctx
	}
	namespace, _, _ := strings.Cut(name, "/")
	for _, p := range claims.Permissions {
		// A scoped Actions grant proves ownership only for this exact server.
		exact := claims.AuthMethod == auth.MethodGitHubOIDC && p.Action == auth.PermissionActionPublish && p.ResourcePattern == name
		if exact || p.ResourcePattern == namespace+"/*" {
			return database.WithGitHubOwner(ctx, namespace, p.GitHubOwnerID)
		}
	}
	// After activation the write transaction rejects a missing owner ID.
	return database.WithGitHubOwner(ctx, namespace, 0)
}
