package v0

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/database"
)

type namespaceBlockInput struct {
	Authorization string `header:"Authorization" required:"true"`
	Namespace     string `path:"namespace" minLength:"1" maxLength:"253" pattern:"^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?([.][a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$" doc:"Publisher namespace, e.g. io.github.example"`
}

type namespaceBlockList struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Namespaces []string `json:"namespaces" nullable:"false"`
	}
}

func RegisterNamespaceBlockEndpoints(api huma.API, prefix string, manager *auth.JWTManager, store database.NamespaceBlockStore) {
	authorize := func(ctx context.Context, authorization string) (*auth.JWTClaims, error) {
		scheme, token, ok := strings.Cut(authorization, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return nil, huma.Error401Unauthorized("A registry bearer token is required")
		}
		claims, err := manager.ValidateToken(ctx, token)
		if err != nil {
			return nil, registryTokenError(err)
		}
		if !hasModerationAuthority(claims.Permissions) {
			return nil, huma.Error403Forbidden("Global registry edit permission is required")
		}
		return claims, nil
	}
	path := prefix + "/admin/namespace-blocks"
	op := func(method, suffix, id, summary string) huma.Operation {
		return huma.Operation{
			Method:      method,
			Path:        path + suffix,
			OperationID: id + strings.ReplaceAll(prefix, "/", "-"),
			Summary:     summary,
			Tags:        []string{"admin"},
			Security:    []map[string][]string{{securitySchemeBearer: {}}},
		}
	}
	type listInput struct {
		Authorization string `header:"Authorization" required:"true"`
	}
	list := func(ctx context.Context, input *listInput) (*namespaceBlockList, error) {
		if _, err := authorize(ctx, input.Authorization); err != nil {
			return nil, err
		}
		names, err := store.ListBlockedNamespaces(ctx)
		if err != nil {
			return nil, huma.Error503ServiceUnavailable("Could not read namespace blocks")
		}
		out := &namespaceBlockList{CacheControl: "private, no-store"}
		out.Body.Namespaces = names
		return out, nil
	}
	huma.Register(api, op(http.MethodGet, "", "list-namespace-blocks", "List blocked publisher namespaces"), list)
	change := func(blocked bool) func(context.Context, *namespaceBlockInput) (*struct{}, error) {
		return func(ctx context.Context, input *namespaceBlockInput) (*struct{}, error) {
			claims, err := authorize(ctx, input.Authorization)
			if err != nil {
				return nil, err
			}
			ns := strings.ToLower(input.Namespace)
			if err := store.SetNamespaceBlocked(ctx, ns, blocked); err != nil {
				return nil, huma.Error503ServiceUnavailable("Could not update namespace block")
			}
			slog.InfoContext(ctx, "registry namespace block updated", "namespace", ns, "blocked", blocked, "auth_method", claims.AuthMethod, "actor", claims.AuthMethodSubject)
			return nil, nil
		}
	}
	huma.Register(api, op(http.MethodPut, "/{namespace}", "block-namespace", "Block a publisher namespace"), change(true))
	huma.Register(api, op(http.MethodDelete, "/{namespace}", "unblock-namespace", "Unblock a publisher namespace"), change(false))
}

// TokenPolicyError maps policy failures independently of the identity provider.
func TokenPolicyError(err error, fallback error) error {
	switch {
	case errors.Is(err, auth.ErrNamespaceBlocked):
		return huma.Error403Forbidden(auth.ErrNamespaceBlocked.Error())
	case errors.Is(err, auth.ErrNamespacePolicyUnavailable):
		return huma.Error503ServiceUnavailable("Namespace policy unavailable. Try again later.")
	default:
		return fallback
	}
}

func registryTokenError(err error) error {
	return TokenPolicyError(err, huma.Error401Unauthorized("Invalid or expired Registry JWT token"))
}
