package v0

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
)

func RegisterPublisherModeration(api huma.API, prefix string, registry service.RegistryService, manager *auth.JWTManager, store database.PublisherModerationStore) {
	operation := func(method, path, id, summary string) huma.Operation {
		return huma.Operation{Method: method, Path: prefix + "/publisher/servers/{serverName}" + path, OperationID: id + strings.ReplaceAll(prefix, "/", "-"), Summary: summary, Tags: []string{"publish"}, Security: []map[string][]string{{securitySchemeBearer: {}}}}
	}
	type historyInput struct {
		Authorization string `header:"Authorization"`
		Name          string `path:"serverName" maxLength:"1024"`
		Before        int64  `query:"before" minimum:"0"`
		Limit         int    `query:"limit" minimum:"1" maximum:"50" default:"20"`
	}
	huma.Register(api, operation(http.MethodGet, "/moderation", "publisher-history", "View your server's moderation history"), func(ctx context.Context, in *historyInput) (*adminResponse[apiv0.PublisherHistory], error) {
		ctx, name, _, err := authorizeHistory(ctx, registry, manager, in.Authorization, in.Name)
		if err != nil {
			return nil, err
		}
		page, err := store.PublisherHistory(ctx, name, in.Before, in.Limit)
		if err != nil {
			return nil, publisherHistoryError(err)
		}
		return privateResponse(*page), nil
	})
	type requestInput struct {
		Authorization string `header:"Authorization"`
		Name          string `path:"serverName" maxLength:"1024"`
		Version       string `path:"version" maxLength:"1024"`
	}
	huma.Register(api, operation(http.MethodPost, "/versions/{version}/revalidate", "request-revalidation", "Request review of a held version (preview only)"), func(ctx context.Context, in *requestInput) (*adminResponse[apiv0.PublisherEvent], error) {
		ctx, name, actor, err := authorizeHistory(ctx, registry, manager, in.Authorization, in.Name)
		if err != nil {
			return nil, err
		}
		version, err := url.PathUnescape(in.Version)
		if err != nil || !validPublisherParam(version) {
			return nil, huma.Error400BadRequest("Invalid version")
		}
		event, err := store.RequestRevalidation(ctx, name, version, actor)
		if err != nil {
			return nil, publisherHistoryError(err)
		}
		return privateResponse(*event), nil
	})
}

func validPublisherParam(s string) bool {
	return s != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func authorizeHistory(ctx context.Context, registry service.RegistryService, manager *auth.JWTManager, authorization, encoded string) (context.Context, string, string, error) {
	name, err := url.PathUnescape(encoded)
	if err != nil || !validPublisherParam(name) || !strings.Contains(name, "/") {
		return ctx, "", "", huma.Error400BadRequest("Invalid server name")
	}
	ctx, claims, err := publisherClaims(ctx, registry, manager, authorization, name)
	if err != nil {
		return ctx, "", "", err
	}
	return ctx, name, moderatorIdentity(claims), nil
}

func publisherHistoryError(err error) error {
	switch {
	case errors.Is(err, database.ErrGitHubOwner):
		return huma.Error403Forbidden(database.ErrGitHubOwner.Error())
	case errors.Is(err, database.ErrNotFound):
		return huma.Error404NotFound("No current moderation hold for this version")
	default:
		return huma.Error503ServiceUnavailable("Publisher moderation history is temporarily unavailable")
	}
}
