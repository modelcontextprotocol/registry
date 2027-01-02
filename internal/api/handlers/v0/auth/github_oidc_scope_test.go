package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/golang-jwt/jwt/v5"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/api/handlers/v0/auth"
	internalauth "github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	scopeTestIssuer   = "https://token.actions.example"
	scopeTestAudience = "https://registry.test"
	scopeTestKeyID    = "scope-test-key-1"
)

func newScopeTestEnv(t *testing.T, blocks internalauth.NamespaceBlockReader) (*auth.GitHubOIDCHandler, *internalauth.JWTManager, func(jwt.MapClaims) string) {
	t.Helper()

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	jwks := auth.JWKS{
		Keys: []auth.JWK{
			{
				KTY: "RSA",
				KID: scopeTestKeyID,
				Use: "sig",
				N:   base64.RawURLEncoding.EncodeToString(privKey.N.Bytes()),
				E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privKey.E)).Bytes()),
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		JWTPrivateKey:      "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		GitHubOIDCAudience: scopeTestAudience,
	}
	jwtManager := internalauth.NewJWTManager(cfg)
	if blocks != nil {
		jwtManager = internalauth.NewRegistryJWTManager(cfg, blocks)
	}
	handler := auth.NewGitHubOIDCHandler(cfg, jwtManager)
	handler.SetValidator(auth.NewMockOIDCValidator(srv.URL, scopeTestIssuer))

	sign := func(extra jwt.MapClaims) string {
		t.Helper()
		claims := jwt.MapClaims{
			"iss":                 scopeTestIssuer,
			"sub":                 "repo:octo-org/octo-repo:ref:refs/heads/main",
			"aud":                 scopeTestAudience,
			"exp":                 time.Now().Add(10 * time.Minute).Unix(),
			"repository_owner":    "octo-org",
			"repository_owner_id": "12345",
		}
		for k, v := range extra {
			claims[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = scopeTestKeyID
		signed, signErr := tok.SignedString(privKey)
		require.NoError(t, signErr)
		return signed
	}

	return handler, jwtManager, sign
}

func TestGitHubOIDCHandler_CustomPropertyScoping_Allow(t *testing.T) {
	t.Parallel()

	handler, jwtManager, sign := newScopeTestEnv(t, nil)

	tests := []struct {
		name             string
		extraClaims      jwt.MapClaims
		expectedPatterns []string
		allowedResource  string
		deniedResource   string
	}{
		{
			name:             "omitted property preserves org-wide namespace grant",
			extraClaims:      jwt.MapClaims{},
			expectedPatterns: []string{"io.github.octo-org/*"},
			allowedResource:  "io.github.octo-org/any-server",
			deniedResource:   "io.github.other-org/any-server",
		},
		{
			name: "single server name string",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a",
			},
			expectedPatterns: []string{"io.github.octo-org/server-a"},
			allowedResource:  "io.github.octo-org/server-a",
			deniedResource:   "io.github.octo-org/server-b",
		},
		{
			name: "comma-separated server names with whitespace and duplicate",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": " io.github.octo-org/server-a , io.github.octo-org/server-b , io.github.octo-org/server-a ",
			},
			expectedPatterns: []string{"io.github.octo-org/server-a", "io.github.octo-org/server-b"},
			allowedResource:  "io.github.octo-org/server-b",
			deniedResource:   "io.github.octo-org/server-c",
		},
		{
			name: "multi-select claim as emitted by GitHub",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a,io.github.octo-org/server-b",
			},
			expectedPatterns: []string{"io.github.octo-org/server-a", "io.github.octo-org/server-b"},
			allowedResource:  "io.github.octo-org/server-a",
			deniedResource:   "io.github.octo-org/server-c",
		},
		{
			name: "exact mixed-case GitHub owner namespace match",
			extraClaims: jwt.MapClaims{
				"repository_owner":                   "Octo-Org",
				"repo_property_mcp_registry_publish": "io.github.Octo-Org/server-a",
			},
			expectedPatterns: []string{"io.github.Octo-Org/server-a"},
			allowedResource:  "io.github.Octo-Org/server-a",
			deniedResource:   "io.github.octo-org/server-a",
		},
		{
			name: "matching environment binding with scoped server",
			extraClaims: jwt.MapClaims{
				"environment":                            "mcp-registry-publish",
				"repo_property_mcp_registry_publish":     "io.github.octo-org/server-a",
				"repo_property_mcp_registry_environment": "mcp-registry-publish",
			},
			expectedPatterns: []string{"io.github.octo-org/server-a"},
			allowedResource:  "io.github.octo-org/server-a",
			deniedResource:   "io.github.octo-org/server-b",
		},
		{
			name: "matching environment binding without publish property",
			extraClaims: jwt.MapClaims{
				"environment":                            "production",
				"repo_property_mcp_registry_environment": "production",
			},
			expectedPatterns: []string{"io.github.octo-org/*"},
			allowedResource:  "io.github.octo-org/any-server",
			deniedResource:   "io.github.other-org/any-server",
		},
		{
			name: "empty or null environment property imposes no environment requirement",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish":     "io.github.octo-org/server-a",
				"repo_property_mcp_registry_environment": nil,
			},
			expectedPatterns: []string{"io.github.octo-org/server-a"},
			allowedResource:  "io.github.octo-org/server-a",
			deniedResource:   "io.github.octo-org/server-b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp, err := handler.ExchangeToken(context.Background(), sign(tt.extraClaims))
			require.NoError(t, err)
			require.NotNil(t, resp)

			claims, err := jwtManager.ValidateToken(context.Background(), resp.RegistryToken)
			require.NoError(t, err)

			expectedPerms := make([]internalauth.Permission, 0, len(tt.expectedPatterns))
			for _, pattern := range tt.expectedPatterns {
				expectedPerms = append(expectedPerms, internalauth.Permission{
					Action:          internalauth.PermissionActionPublish,
					ResourcePattern: pattern,
					GitHubOwnerID:   12345,
				})
			}
			assert.Equal(t, expectedPerms, claims.Permissions)
			assert.True(t, jwtManager.HasPermission(tt.allowedResource, internalauth.PermissionActionPublish, claims.Permissions))
			assert.False(t, jwtManager.HasPermission(tt.deniedResource, internalauth.PermissionActionPublish, claims.Permissions))
		})
	}
}

func TestGitHubOIDCHandler_CustomPropertyScoping_Reject(t *testing.T) {
	t.Parallel()

	handler, _, sign := newScopeTestEnv(t, nil)

	tests := []struct {
		name        string
		extraClaims jwt.MapClaims
		errContains string
	}{
		{
			name: "explicit none string denies publishing",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "none",
			},
			errContains: "none",
		},
		{
			name: "case-insensitive NONE denies publishing",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": " NONE ",
			},
			errContains: "none",
		},
		{
			name: "empty string fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "",
			},
			errContains: "empty",
		},
		{
			name: "whitespace-only string fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "   ",
			},
			errContains: "empty",
		},
		{
			name: "null value fails closed instead of falling back to org wildcard",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": nil,
			},
			errContains: "empty",
		},
		{
			name: "cross-org server name is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.other-org/server-a",
			},
			errContains: `exact namespace "io.github.octo-org"`,
		},
		{
			name: "owner case mismatch is rejected with expected casing",
			extraClaims: jwt.MapClaims{
				"repository_owner":                   "Octo-Org",
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a",
			},
			errContains: `exact namespace "io.github.Octo-Org"`,
		},
		{
			name: "namespace prefix spoof is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org.evil/server-a",
			},
			errContains: `exact namespace "io.github.octo-org"`,
		},
		{
			name: "mixed valid and cross-org list fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a, io.github.other-org/server-b",
			},
			errContains: `exact namespace "io.github.octo-org"`,
		},
		{
			name: "trailing comma empty segment fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a, ",
			},
			errContains: "must not be empty",
		},
		{
			name: "org wildcard is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/*",
			},
			errContains: "wildcards are not allowed",
		},
		{
			name: "prefix wildcard is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-*",
			},
			errContains: "wildcards are not allowed",
		},
		{
			name: "global wildcard is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "*",
			},
			errContains: "wildcards are not allowed",
		},
		{
			name: "missing slash is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org",
			},
			errContains: "io.github.<owner>/<name>",
		},
		{
			name: "extra slash is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a/extra",
			},
			errContains: "io.github.<owner>/<name>",
		},
		{
			name: "invalid server name component is rejected",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": "io.github.octo-org/-invalid",
			},
			errContains: "is invalid",
		},
		{
			name: "array cannot grant permissions",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": []string{"io.github.octo-org/server-a"},
			},
			errContains: "must be a string",
		},
		{
			name: "non-string numeric claim fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": 123,
			},
			errContains: "must be a string",
		},
		{
			name: "boolean claim fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": true,
			},
			errContains: "must be a string",
		},
		{
			name: "object claim fails closed",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish": map[string]string{"server": "io.github.octo-org/server-a"},
			},
			errContains: "must be a string",
		},

		{
			name: "environment property set but token has no environment claim",
			extraClaims: jwt.MapClaims{
				"repo_property_mcp_registry_publish":     "io.github.octo-org/server-a",
				"repo_property_mcp_registry_environment": "production",
			},
			errContains: "missing required environment",
		},
		{
			name: "environment property set and token environment does not match",
			extraClaims: jwt.MapClaims{
				"environment":                            "staging",
				"repo_property_mcp_registry_publish":     "io.github.octo-org/server-a",
				"repo_property_mcp_registry_environment": "production",
			},
			errContains: "does not match required environment",
		},
		{
			name: "environment property set without publish property rejects mismatched environment",
			extraClaims: jwt.MapClaims{
				"environment":                            "dev",
				"repo_property_mcp_registry_environment": "production",
			},
			errContains: "does not match required environment",
		},
		{
			name: "non-string environment property fails closed",
			extraClaims: jwt.MapClaims{
				"environment":                            "production",
				"repo_property_mcp_registry_environment": true,
			},
			errContains: "failed to parse token",
		},
		{
			name: "exact grants require a numeric owner ID",
			extraClaims: jwt.MapClaims{
				"repository_owner_id":                "",
				"repo_property_mcp_registry_publish": "io.github.octo-org/server-a",
			},
			errContains: "invalid repository owner",
		},
		{
			name: "invalid repository owner fails closed when publish property is present",
			extraClaims: jwt.MapClaims{
				"repository_owner":                   "invalid@owner",
				"repo_property_mcp_registry_publish": "io.github.invalid@owner/server-a",
			},
			errContains: "invalid repository owner",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resp, err := handler.ExchangeToken(context.Background(), sign(tt.extraClaims))
			require.Error(t, err)
			assert.Nil(t, resp)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// Exercise the database ownership check as well as the signed OIDC exchange.
func TestScopedOIDCWrites(t *testing.T) {
	for _, prefix := range []string{"/v0", "/v0.1"} {
		t.Run(prefix, func(t *testing.T) {
			db := database.NewTestDB(t).(*database.PostgreSQL)
			handler, manager, sign := newScopeTestEnv(t, db)
			cfg := &config.Config{}
			svc := service.NewRegistryService(db, cfg)
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("Test", "1.0"))
			v0.RegisterPublishEndpoint(api, prefix, svc, cfg, manager)
			v0.RegisterStatusEndpoints(api, prefix, svc, manager)
			const server = "io.github.octo-org/server-a"
			exchange := func(ownerID string) string {
				t.Helper()
				response, err := handler.ExchangeToken(t.Context(), sign(jwt.MapClaims{
					"repository_owner_id":                    ownerID,
					"repo_property_mcp_registry_publish":     server,
					"repo_property_mcp_registry_environment": "production",
					"environment":                            "production",
				}))
				require.NoError(t, err)
				return response.RegistryToken
			}
			send := func(token, method, path string, body any, want int) {
				t.Helper()
				data, err := json.Marshal(body)
				require.NoError(t, err)
				req := httptest.NewRequest(method, prefix+path, bytes.NewReader(data))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				require.Equal(t, want, w.Code, "%s %s", method, path)
			}
			token := exchange("12345")
			listing := apiv0.ServerJSON{Name: server, Schema: model.CurrentSchemaURL, Version: "1.0.0", Description: "Test server", WebsiteURL: "https://example.org/setup"}
			send(token, http.MethodPost, "/publish", listing, http.StatusOK)
			const statusPath = "/servers/io.github.octo-org%2Fserver-a/versions/1.0.0/status"
			status := map[string]string{"status": "deprecated"}
			send(exchange("98765"), http.MethodPatch, statusPath, status, http.StatusForbidden)
			send(token, http.MethodPatch, statusPath, status, http.StatusOK)
			listing.Name = "io.github.octo-org/server-b"
			send(token, http.MethodPost, "/publish", listing, http.StatusForbidden)
			require.NoError(t, db.SetNamespaceBlocked(t.Context(), "io.github.octo-org", true))
			send(token, http.MethodPatch, statusPath, status, http.StatusForbidden)
		})
	}
}
