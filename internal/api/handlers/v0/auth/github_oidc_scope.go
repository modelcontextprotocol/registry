package auth

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/registry/internal/auth"
)

const (
	oidcPublishPropertyClaim     = "repo_property_mcp_registry_publish"
	oidcEnvironmentPropertyClaim = "repo_property_mcp_registry_environment"
	oidcPublishDenyValue         = "none"
)

// oidcServerNamePartRegex matches the server name component after "/" in
// "<namespace>/<name>", matching internal/validators' namePartPattern and
// forbidding wildcards or path separators.
var oidcServerNamePartRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*[a-zA-Z0-9]$`)

func validateOIDCEnvironment(claims *GitHubOIDCClaims) error {
	requiredEnv := claims.RepoPropertyMCPRegistryEnvironment
	if requiredEnv == "" {
		return nil
	}
	if claims.Environment == "" {
		return fmt.Errorf("OIDC token missing required environment %q (configured by %s)", requiredEnv, oidcEnvironmentPropertyClaim)
	}
	if claims.Environment != requiredEnv {
		return fmt.Errorf("OIDC token environment %q does not match required environment %q", claims.Environment, requiredEnv)
	}
	return nil
}

func buildScopedOIDCPermissions(owner string, ownerID int64, raw json.RawMessage) ([]auth.Permission, error) {
	// GitHub serializes multi-select properties as comma-separated strings.
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s must be a string", oidcPublishPropertyClaim)
	}
	if strings.EqualFold(strings.TrimSpace(value), oidcPublishDenyValue) {
		return nil, fmt.Errorf("repository is not authorized to publish via OIDC: %s is set to %q", oidcPublishPropertyClaim, oidcPublishDenyValue)
	}

	values := strings.Split(value, ",")
	permissions := make([]auth.Permission, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, name := range values {
		serverName := strings.TrimSpace(name)
		if err := validateScopedServerName(owner, serverName); err != nil {
			return nil, err
		}
		if _, dup := seen[serverName]; dup {
			continue
		}
		seen[serverName] = struct{}{}
		permissions = append(permissions, auth.Permission{
			Action:          auth.PermissionActionPublish,
			ResourcePattern: serverName,
			GitHubOwnerID:   ownerID,
		})
	}
	return permissions, nil
}

func validateScopedServerName(owner, serverName string) error {
	if serverName == "" {
		return fmt.Errorf("invalid %s entry: server name must not be empty", oidcPublishPropertyClaim)
	}
	if strings.Contains(serverName, "*") {
		return fmt.Errorf("invalid %s entry %q: wildcards are not allowed", oidcPublishPropertyClaim, serverName)
	}
	if strings.Count(serverName, "/") != 1 {
		return fmt.Errorf("invalid %s entry %q: must be in format 'io.github.<owner>/<name>'", oidcPublishPropertyClaim, serverName)
	}

	namespace, name, _ := strings.Cut(serverName, "/")
	expectedNamespace := fmt.Sprintf("io.github.%s", owner)
	if namespace != expectedNamespace {
		return fmt.Errorf("invalid %s entry %q: server must belong to exact namespace %q", oidcPublishPropertyClaim, serverName, expectedNamespace)
	}
	if !oidcServerNamePartRegex.MatchString(name) {
		return fmt.Errorf("invalid %s entry %q: server name component %q is invalid", oidcPublishPropertyClaim, serverName, name)
	}
	return nil
}
