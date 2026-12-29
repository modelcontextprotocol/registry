package v0

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
)

func endpointError(err error) error {
	switch {
	case errors.Is(err, database.ErrInvalidInput):
		return huma.Error422UnprocessableEntity("Select a concrete HTTPS remote and supply a reason")
	case errors.Is(err, database.ErrNotFound):
		return huma.Error404NotFound("Listing or active watch not found")
	case errors.Is(err, database.ErrAlreadyExists):
		return huma.Error409Conflict("Preview changed, requested mode already set, or watch limit reached. Refresh and review the current matches.")
	default:
		return huma.Error503ServiceUnavailable("Could not access endpoint preview")
	}
}

func RegisterEndpointPreview(api huma.API, prefix string, mgr *auth.JWTManager, store database.EndpointPreviewStore) {
	type previewInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          database.EndpointRequest
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "endpoint-preview", "endpoint-preview", "Preview exact reuse or register a reviewed watch"), func(ctx context.Context, in *previewInput) (*adminResponse[*database.EndpointPreview], error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		result, err := store.PreviewEndpoint(ctx, in.Body, moderatorIdentity(claims))
		if err != nil {
			return nil, endpointError(err)
		}
		return privateResponse(result), nil
	})
	type listInput struct {
		Authorization string `header:"Authorization" required:"true"`
	}
	huma.Register(api, adminOperation(prefix, http.MethodGet, "endpoint-incidents", "endpoint-incidents", "Read current preview matches grouped by incident"), func(ctx context.Context, in *listInput) (*adminResponse[*database.EndpointDashboard], error) {
		if _, err := authorizeModerator(ctx, mgr, in.Authorization); err != nil {
			return nil, err
		}
		result, err := store.EndpointIncidents(ctx)
		if err != nil {
			return nil, endpointError(err)
		}
		return privateResponse(result), nil
	})
	type modeInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          database.EndpointModeRequest
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "endpoint-mode", "endpoint-mode", "Review or apply exact endpoint enforcement for one watch"), func(ctx context.Context, in *modeInput) (*adminResponse[*database.EndpointModePreview], error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		result, err := store.EndpointMode(ctx, in.Body, moderatorIdentity(claims))
		if err != nil {
			return nil, endpointError(err)
		}
		return privateResponse(result), nil
	})
	type revokeInput struct {
		Authorization string `header:"Authorization" required:"true"`
		Body          struct {
			WatchID int64  `json:"watchId" minimum:"1"`
			Reason  string `json:"reason" minLength:"1" maxLength:"500"`
		}
	}
	huma.Register(api, adminOperation(prefix, http.MethodPost, "endpoint-revoke", "endpoint-revoke", "Retire an endpoint watch"), func(ctx context.Context, in *revokeInput) (*struct{}, error) {
		claims, err := authorizeModerator(ctx, mgr, in.Authorization)
		if err != nil {
			return nil, err
		}
		if err := store.RevokeEndpoint(ctx, in.Body.WatchID, moderatorIdentity(claims), in.Body.Reason); err != nil {
			return nil, endpointError(err)
		}
		return &struct{}{}, nil
	})
}
