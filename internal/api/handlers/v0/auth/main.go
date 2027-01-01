package auth

import (
	"github.com/danielgtaylor/huma/v2"

	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
)

// tagAuth is the OpenAPI tag grouping all token exchange operations.
const tagAuth = "auth"

// RegisterAuthEndpoints registers all authentication endpoints with a custom path prefix
func RegisterAuthEndpoints(api huma.API, pathPrefix string, cfg *config.Config, manager *auth.JWTManager, metrics *telemetry.Metrics) {
	// Register GitHub access token authentication endpoint
	RegisterGitHubATEndpoint(api, pathPrefix, cfg, manager)

	// Register GitHub admin authentication endpoint if a team is configured
	RegisterGitHubAdminEndpoint(api, pathPrefix, cfg, manager)

	// Register GitHub OIDC authentication endpoint
	RegisterGitHubOIDCEndpoint(api, pathPrefix, cfg, manager)

	// Register configurable OIDC authentication endpoints
	RegisterOIDCEndpoints(api, pathPrefix, cfg, manager)

	// Register DNS-based authentication endpoint
	RegisterDNSEndpoint(api, pathPrefix, cfg, manager, metrics)

	// Register HTTP-based authentication endpoint
	RegisterHTTPEndpoint(api, pathPrefix, cfg, manager, metrics)

	// Register anonymous authentication endpoint
	RegisterNoneEndpoint(api, pathPrefix, cfg, manager)
}
