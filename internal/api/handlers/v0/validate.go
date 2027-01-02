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

// ValidateServerInput represents the input for validating a server JSON
type ValidateServerInput struct {
	Online        bool             `query:"online" doc:"Run publisher checks without publishing. Requires publish permission."`
	Authorization string           `header:"Authorization" required:"false"`
	Body          apiv0.ServerJSON `body:""`
}

// RegisterValidateEndpoint registers the validate endpoint with a custom path prefix
func RegisterValidateEndpoint(api huma.API, pathPrefix string, cfgs ...*config.Config) {
	var cfg *config.Config
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}

	RegisterPublisherValidationEndpoint(api, pathPrefix, cfg, nil, nil)
}

// Limit concurrent authenticated preflights independently of actual publishes.
var preflightSlots = make(chan struct{}, 8)

// RegisterPublisherValidationEndpoint adds authenticated online preflight
// alongside the existing anonymous local validation.
func RegisterPublisherValidationEndpoint(api huma.API, pathPrefix string, cfg *config.Config, registry service.RegistryService, manager *auth.JWTManager) {
	huma.Register(api, huma.Operation{
		OperationID: "validate-server" + strings.ReplaceAll(pathPrefix, "/", "-"),
		Method:      http.MethodPost,
		Path:        pathPrefix + "/validate",
		Summary:     "Validate MCP server JSON",
		Description: "Validate a server.json file without publishing it to the registry",
		Tags:        []string{"validate"},
	}, func(ctx context.Context, input *ValidateServerInput) (*Response[validators.ValidationResult], error) {
		if input.Online {
			if manager == nil || registry == nil || cfg == nil || !cfg.EnableRegistryValidation {
				return nil, huma.Error503ServiceUnavailable("Online validation is disabled on this registry")
			}
			var err error
			ctx, err = authorizePublisher(ctx, registry, manager, input.Authorization, input.Body.Name)
			if err != nil {
				return nil, err
			}
		}
		// Check schema, semantics and local submission limits.
		result := validators.ValidateSubmission(&input.Body, validators.ValidationAll.WithConfig(cfg))

		if input.Online && result.Valid {
			select {
			case preflightSlots <- struct{}{}:
				defer func() { <-preflightSlots }()
			default:
				return nil, huma.Error429TooManyRequests("Online validation is busy. Retry later.")
			}
			report, err := registry.PreviewPublication(ctx, input.Body)
			if report == nil || (err != nil && report.Valid) {
				return nil, huma.Error503ServiceUnavailable("Publication policy unavailable. Retry later.")
			}
			result.Merge(report)
		}
		return &Response[validators.ValidationResult]{
			Body: *result,
		}, nil
	})
}
