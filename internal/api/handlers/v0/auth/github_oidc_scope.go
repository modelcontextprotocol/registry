package auth

import (
	"bytes"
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
	oidcJSONNull                 = "null"
)

// oidcServerNamePartRegex matches the server name component after "/" in
// "<namespace>/<name>", matching internal/validators' namePartPattern and
// forbidding wildcards or path separators.
var oidcServerNamePartRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*[a-zA-Z0-9]$`)

// OIDCStringListClaim represents a GitHub OIDC repository custom property claim
// whose JSON value may be a string (a single entry or comma-separated list) or
// an array of strings (from a GitHub multi_select custom property).
//
// Present distinguishes an omitted claim (organization has not opted into
// custom-property scoping) from a claim that is present with a null, empty, or
// explicit deny value, which must fail closed.
type OIDCStringListClaim struct {
	Present bool
	Values  []string
}

// IsZero reports whether the claim was absent so encoding/json with omitzero
// leaves it out when marshaling unscoped test tokens.
func (c OIDCStringListClaim) IsZero() bool {
	return !c.Present
}

// MarshalJSON encodes the claim as a single JSON string when one value is
// present, or a JSON array otherwise.
func (c OIDCStringListClaim) MarshalJSON() ([]byte, error) {
	if !c.Present {
		return []byte(oidcJSONNull), nil
	}
	if len(c.Values) == 1 {
		return json.Marshal(c.Values[0])
	}
	return json.Marshal(c.Values)
}

// UnmarshalJSON decodes a string, comma-separated string, string array, or
// null into OIDCStringListClaim while recording presence.
func (c *OIDCStringListClaim) UnmarshalJSON(data []byte) error {
	c.Present = true
	c.Values = nil

	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte(oidcJSONNull)) {
		return nil
	}

	if len(trimmed) > 0 && trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("invalid %s claim: %w", oidcPublishPropertyClaim, err)
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		parts := strings.Split(raw, ",")
		values := make([]string, 0, len(parts))
		for _, part := range parts {
			values = append(values, strings.TrimSpace(part))
		}
		c.Values = values
		return nil
	}

	if len(trimmed) > 0 && trimmed[0] == '[' {
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return fmt.Errorf("invalid %s claim: %w", oidcPublishPropertyClaim, err)
		}
		values := make([]string, 0, len(rawItems))
		for _, rawItem := range rawItems {
			var item string
			if bytes.Equal(bytes.TrimSpace(rawItem), []byte(oidcJSONNull)) || json.Unmarshal(rawItem, &item) != nil {
				return fmt.Errorf("%s array elements must be strings", oidcPublishPropertyClaim)
			}
			values = append(values, strings.TrimSpace(item))
		}
		c.Values = values
		return nil
	}

	return fmt.Errorf("%s must be a string or array of strings", oidcPublishPropertyClaim)
}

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

func buildScopedOIDCPermissions(owner string, values []string) ([]auth.Permission, error) {
	if !isValidGitHubName(owner) {
		return nil, fmt.Errorf("invalid repository owner %q", owner)
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("repository is not authorized to publish via OIDC: %s is empty", oidcPublishPropertyClaim)
	}
	if len(values) == 1 && strings.EqualFold(values[0], oidcPublishDenyValue) {
		return nil, fmt.Errorf("repository is not authorized to publish via OIDC: %s is set to %q", oidcPublishPropertyClaim, oidcPublishDenyValue)
	}

	permissions := make([]auth.Permission, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, serverName := range values {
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
	if !strings.EqualFold(namespace, expectedNamespace) {
		return fmt.Errorf("invalid %s entry %q: server must belong to namespace %q", oidcPublishPropertyClaim, serverName, expectedNamespace)
	}
	if !oidcServerNamePartRegex.MatchString(name) {
		return fmt.Errorf("invalid %s entry %q: server name component %q is invalid", oidcPublishPropertyClaim, serverName, name)
	}
	return nil
}
