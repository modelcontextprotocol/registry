package v0

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

// PublishServerInput represents the input for publishing a server
type PublishServerInput struct {
	Authorization string           `header:"Authorization" doc:"Registry JWT token (obtained from /v0/auth/token/github)" required:"true"`
	Body          apiv0.ServerJSON `body:""`
}

// RegisterPublishEndpoint registers the publish endpoint with a custom path prefix
func RegisterPublishEndpoint(api huma.API, pathPrefix string, registry service.RegistryService, cfg *config.Config, jwtManager *auth.JWTManager) {
	huma.Register(api, huma.Operation{
		OperationID: "publish-server" + strings.ReplaceAll(pathPrefix, "/", "-"),
		Method:      http.MethodPost,
		Path:        pathPrefix + "/publish",
		Summary:     "Publish MCP server",
		Description: "Publish a new MCP server to the registry or update an existing one",
		Tags:        []string{"publish"},
		Security: []map[string][]string{
			{securitySchemeBearer: {}},
		},
	}, func(ctx context.Context, input *PublishServerInput) (*Response[service.PublicationResult], error) {
		ctx, err := authorizePublisher(ctx, registry, jwtManager, input.Authorization, input.Body.Name)
		if err != nil {
			return nil, err
		}

		// Validate server JSON structure and schema (returns 422 on validation failure)
		opts := validators.ValidationAll.WithConfig(cfg)
		// The service applies submission limits with the existing HTTP 400 contract.
		opts.ValidateSubmissionLimits = false
		validationResult := validators.ValidateSubmission(&input.Body, opts)
		if !validationResult.Valid {
			problem := publishProblem(apiv0.InvalidSchema, huma.Error422UnprocessableEntity("Failed to publish server, invalid schema: call /validate for details"))
			problem.Issues = validationResult.Issues
			return nil, problem
		}

		// Tag the API version so the publish log can attribute a slow publish to the
		// route it arrived on. /v0 and /v0.1 share one service instance, so nothing
		// below this point can tell them apart otherwise.
		ctx = service.ContextWithAPIVersion(ctx, pathPrefix)

		// Publish the server with extensions
		publishedServer, err := registry.CreateServer(ctx, &input.Body)
		if err != nil {
			problem := publishServiceProblem(err)
			if publishedServer != nil && publishedServer.Validation != nil {
				problem.Issues = publishedServer.Validation.Issues
			}
			return nil, problem
		}

		if len(validationResult.Issues) > 0 {
			if publishedServer.Validation != nil {
				validationResult.Merge(publishedServer.Validation)
			}
			publishedServer.Validation = validationResult
		}
		// Return the published server response with metadata
		return &Response[service.PublicationResult]{
			Body: *publishedServer,
		}, nil
	})
}

func authorizePublisher(ctx context.Context, registry service.RegistryService, jwtManager *auth.JWTManager, authHeader, name string) (context.Context, error) {
	ctx, _, err := publisherClaims(ctx, registry, jwtManager, authHeader, name)
	return ctx, err
}

func publisherClaims(ctx context.Context, registry service.RegistryService, jwtManager *auth.JWTManager, authHeader, name string) (context.Context, *auth.JWTClaims, error) {
	// Extract bearer token
	const bearerPrefix = "Bearer "
	if len(authHeader) < len(bearerPrefix) || !strings.EqualFold(authHeader[:len(bearerPrefix)], bearerPrefix) {
		return nil, nil, publishProblem(apiv0.TokenInvalid, huma.Error401Unauthorized("Invalid Authorization header format. Expected 'Bearer <token>'"))
	}
	token := authHeader[len(bearerPrefix):]

	// Validate Registry JWT token
	claims, err := jwtManager.ValidateToken(ctx, token)
	if err != nil {
		return nil, nil, publishTokenProblem(err)
	}

	// Verify that the token has permission to publish the server
	ctx, allowed, err := publisherContext(ctx, registry, jwtManager, claims, name, false)
	if err != nil {
		return nil, nil, publishTokenProblem(err)
	}
	if !allowed {
		return nil, nil, publishProblem(apiv0.PermissionDenied, huma.Error403Forbidden(buildPermissionErrorMessage(name, claims.Permissions)))
	}

	return ctx, claims, nil
}

// orgNamespaceDocsURL documents which credentials can prove a GitHub organization role,
// and is where an operator should look when an org-namespace publish is refused.
const orgNamespaceDocsURL = "https://modelcontextprotocol.io/registry/authentication"

// buildPermissionErrorMessage creates a detailed error message showing what permissions
// the user has and what they're trying to publish
func buildPermissionErrorMessage(attemptedResource string, permissions []auth.Permission) string {
	var permissionStrs []string
	for _, perm := range permissions {
		if perm.Action == auth.PermissionActionPublish {
			permissionStrs = append(permissionStrs, perm.ResourcePattern)
		}
	}

	errorMsg := "You do not have permission to publish this server"
	if len(permissionStrs) > 0 {
		errorMsg += ". You have permission to publish: " + strings.Join(permissionStrs, ", ")
	} else {
		errorMsg += ". You do not have any publish permissions"
	}
	errorMsg += ". Attempting to publish: " + attemptedResource

	// Add guidance for GitHub namespace failures. An org namespace is granted from the
	// caller's org *role*, and only some credential types can prove that role — so the
	// actionable advice is which credential to authenticate with, not how to configure
	// GitHub. (Publicising org membership, which this hint used to recommend, stopped
	// being relevant when the role check replaced the public-membership lookup.)
	if strings.HasPrefix(attemptedResource, "io.github.") {
		errorMsg += ". If you're trying to publish under a GitHub organization namespace, you must be an Owner of that organization" +
			" and authenticate with a credential that can read your organization role." +
			" The interactive 'mcp-publisher login github' flow cannot read organization roles; instead publish from GitHub Actions" +
			" (which uses OIDC), or run 'mcp-publisher login github --token <classic PAT with the read:org scope>'." +
			" See " + orgNamespaceDocsURL
	}

	return errorMsg
}
