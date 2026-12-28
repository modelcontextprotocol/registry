package v0_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helper function to generate a valid JWT token for testing
func generateIntegrationTestJWTToken(cfg *config.Config, claims auth.JWTClaims) (string, error) {
	jwtManager := auth.NewJWTManager(cfg)
	ctx := context.Background()
	tokenResponse, err := jwtManager.GenerateTokenResponse(ctx, claims)
	if err != nil {
		return "", err
	}
	return tokenResponse.RegistryToken, nil
}

func TestPublishIntegration(t *testing.T) {
	// Create test config with a valid Ed25519 seed and validation disabled for testing
	testSeed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(testSeed)
	require.NoError(t, err)
	testConfig := &config.Config{
		JWTPrivateKey:            hex.EncodeToString(testSeed),
		EnableRegistryValidation: false, // Disable for integration tests
	}

	// Setup fake service
	registryService := service.NewRegistryService(database.NewTestDB(t), testConfig)

	// Create a new ServeMux and Huma API
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))

	// Register the endpoint
	v0.RegisterPublishEndpoint(api, "/v0", registryService, testConfig, auth.NewJWTManager(testConfig))

	t.Run("successful publish with GitHub auth", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        "io.github.testuser/test-mcp-server",
			Remotes:     []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.org/mcp"}},
			Description: "A test MCP server for integration testing",
			Repository: &model.Repository{
				URL:    "https://github.com/testuser/test-mcp-server",
				Source: "github",
				ID:     "testuser/test-mcp-server",
			},
			Version: "1.0.0",
		}

		// Generate valid JWT token
		claims := auth.JWTClaims{
			AuthMethod:        auth.MethodGitHubAT,
			AuthMethodSubject: "testuser",
			Permissions: []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.testuser/*", GitHubOwnerID: 101},
			},
		}
		token, err := generateIntegrationTestJWTToken(testConfig, claims)
		require.NoError(t, err)

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)

		var response apiv0.ServerResponse
		err = json.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, publishReq.Name, response.Server.Name)
		assert.Equal(t, publishReq.Version, response.Server.Version)
		assert.NotNil(t, response.Meta.Official)
	})

	t.Run("successful publish with none auth (no prefix)", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        "com.example/test-mcp-server-no-auth",
			Remotes:     []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.org/mcp"}},
			Description: "A test MCP server without authentication",
			Repository: &model.Repository{
				URL:    "https://github.com/example/test-server",
				Source: "github",
				ID:     "example/test-server",
			},
			Version: "1.0.0",
		}

		// Generate valid JWT token with wildcard permission
		claims := auth.JWTClaims{
			AuthMethod: auth.MethodNone,
			Permissions: []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "*"},
			},
		}
		token, err := generateIntegrationTestJWTToken(testConfig, claims)
		require.NoError(t, err)

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)

		var response apiv0.ServerResponse
		err = json.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, publishReq.Name, response.Server.Name)
		assert.NotNil(t, response.Meta.Official)
	})

	t.Run("publish fails with missing authorization header", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema: model.CurrentSchemaURL,
			Name:   "test-server",
		}

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		// No Authorization header

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
		assert.Contains(t, rr.Body.String(), "required header parameter is missing")
	})

	t.Run("publish fails with invalid token", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        "io.github.domdomegg/test-server",
			Description: "Test server",
			Version:     "1.0.0",
		}

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer invalid-token")

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Contains(t, rr.Body.String(), "Invalid or expired Registry JWT token")
	})

	t.Run("publish fails when permission denied", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        "io.github.other/test-server",
			Description: "A test server",
			Version:     "1.0.0",
			Repository: &model.Repository{
				URL:    "https://github.com/example/test-server",
				Source: "github",
				ID:     "example/test-server",
			},
		}

		// Generate valid JWT token but with different permissions
		claims := auth.JWTClaims{
			AuthMethod: auth.MethodGitHubAT,
			Permissions: []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.myuser/*"},
			},
		}
		token, err := generateIntegrationTestJWTToken(testConfig, claims)
		require.NoError(t, err)

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusForbidden, rr.Code)
		assert.Contains(t, rr.Body.String(), "You do not have permission to publish this server")
	})

	t.Run("publish succeeds with MCPB package", func(t *testing.T) {
		publishReq := apiv0.ServerJSON{
			Schema:      model.CurrentSchemaURL,
			Name:        "io.github.domdomegg/airtable-mcp-server",
			Description: "A test server with MCPB package",
			Version:     "1.7.2",
			Packages: []model.Package{
				{
					RegistryType: model.RegistryTypeMCPB,
					Identifier:   "github.com/domdomegg/airtable-mcp-server/releases/download/v1.7.2/airtable-mcp-server.mcpb",
					Version:      "1.7.2",
					FileSHA256:   "fe333e598595000ae021bd27117db32ec69af6987f507ba7a63c90638ff633ce",
					Transport: model.Transport{
						Type: model.TransportTypeStdio,
					},
				},
			},
		}

		// Generate valid JWT token with wildcard permission
		claims := auth.JWTClaims{
			AuthMethod: auth.MethodNone,
			Permissions: []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "*"},
			},
		}
		token, err := generateIntegrationTestJWTToken(testConfig, claims)
		require.NoError(t, err)

		body, err := json.Marshal(publishReq)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/v0/publish", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)

		var response apiv0.ServerResponse
		err = json.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.Equal(t, publishReq.Name, response.Server.Name)
		assert.Equal(t, publishReq.Version, response.Server.Version)
		assert.NotNil(t, response.Meta.Official)
		assert.Len(t, response.Server.Packages, 1)
		assert.Equal(t, model.RegistryTypeMCPB, response.Server.Packages[0].RegistryType)
	})
}

func TestGitHubNamespaceWrites(t *testing.T) {
	for _, prefix := range []string{"/v0", "/v0.1"} {
		t.Run(prefix, func(t *testing.T) {
			cfg := &config.Config{JWTPrivateKey: hex.EncodeToString(make([]byte, ed25519.SeedSize))}
			db := database.NewTestDB(t).(*database.PostgreSQL)
			svc := service.NewRegistryService(db, cfg)
			mgr := auth.NewRegistryJWTManager(cfg, db)
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))
			v0.RegisterPublishEndpoint(api, prefix, svc, cfg, mgr)
			v0.RegisterStatusEndpoints(api, prefix, svc, mgr)
			v0.RegisterAllVersionsStatusEndpoints(api, prefix, svc, mgr)
			v0.RegisterEditEndpoints(api, prefix, svc, cfg, mgr)
			token := func(method auth.Method, id int64) string {
				t.Helper()
				response, err := mgr.GenerateTokenResponse(t.Context(), auth.JWTClaims{AuthMethod: method, Permissions: []auth.Permission{
					{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.personal/*", GitHubOwnerID: 101},
					{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.example/*", GitHubOwnerID: id},
					{Action: auth.PermissionActionEdit, ResourcePattern: "io.github.example/*", GitHubOwnerID: id},
				}})
				require.NoError(t, err)
				return response.RegistryToken
			}
			send := func(method, path, credential string, payload any, want int) {
				t.Helper()
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				req := httptest.NewRequest(method, prefix+path, bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+credential)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				require.Equal(t, want, w.Code, "%s %s %s", method, path, w.Body.String())
			}
			owner := token(auth.MethodGitHubAT, 202)
			actions := token(auth.MethodGitHubOIDC, 202)
			other := token(auth.MethodGitHubOIDC, 303)
			listing := apiv0.ServerJSON{Name: "io.github.example/server", Schema: model.CurrentSchemaURL, Version: "1.0.0", Description: "Test server", WebsiteURL: "https://example.org/setup"}
			send(http.MethodPost, "/publish", owner, listing, http.StatusOK)
			const root = "/servers/io.github.example%2Fserver"
			const one = root + "/versions/1.0.0"
			hidden := map[string]string{"status": "deleted"}
			send(http.MethodPut, one, other, listing, http.StatusForbidden)
			send(http.MethodPatch, one+"/status", other, hidden, http.StatusForbidden)
			send(http.MethodPatch, root+"/status", other, hidden, http.StatusForbidden)
			send(http.MethodPatch, root+"/status", owner, hidden, http.StatusOK)
			listing.Version = "2.0.0"
			send(http.MethodPost, "/publish", other, listing, http.StatusForbidden)
			send(http.MethodPost, "/publish", token(auth.MethodGitHubAT, 0), listing, http.StatusForbidden)
			send(http.MethodPost, "/publish", actions, listing, http.StatusOK)

			// The grant uses the current capitalization. Keep the stored key exact.
			grant := func(method auth.Method, permissions ...auth.Permission) string {
				t.Helper()
				response, err := mgr.GenerateTokenResponse(t.Context(), auth.JWTClaims{AuthMethod: method, Permissions: permissions})
				require.NoError(t, err)
				return response.RegistryToken
			}
			current := auth.Permission{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.Example/*", GitHubOwnerID: 202}
			cased := grant(auth.MethodGitHubAT, current)
			listing.Version = "3.0.0"
			send(http.MethodPost, "/publish", grant(auth.MethodNone, current), listing, http.StatusForbidden)
			editOnly := current
			editOnly.Action = auth.PermissionActionEdit
			send(http.MethodPost, "/publish", grant(auth.MethodGitHubAT, editOnly), listing, http.StatusForbidden)
			noID := current
			noID.GitHubOwnerID = 0
			send(http.MethodPost, "/publish", grant(auth.MethodGitHubAT, noID), listing, http.StatusForbidden)
			for _, pattern := range []string{"io.github.Example/Server", "io.github.Example/ser*", "io.github.Example.sub/*", "com.example/*", "*/*"} {
				unrelated := current
				unrelated.ResourcePattern = pattern
				send(http.MethodPost, "/publish", grant(auth.MethodGitHubAT, unrelated), listing, http.StatusForbidden)
			}
			send(http.MethodPost, "/publish", cased, listing, http.StatusOK)
			send(http.MethodPut, root+"/versions/3.0.0", cased, listing, http.StatusForbidden)
			send(http.MethodPatch, root+"/versions/3.0.0/status", cased, hidden, http.StatusOK)
			send(http.MethodPatch, root+"/status", cased, map[string]string{"status": "active"}, http.StatusOK)

			listing.Name = "io.github.example/new"
			send(http.MethodPost, "/publish", cased, listing, http.StatusForbidden)
			listing.Name = "io.github.example/Server"
			send(http.MethodPost, "/publish", cased, listing, http.StatusForbidden)
			listing.Name = "io.github.Example/new"
			send(http.MethodPost, "/publish", cased, listing, http.StatusOK)

			// The same account can keep maintaining its existing server after a rename.
			current.ResourcePattern = "io.github.renamed/*"
			renamed := grant(auth.MethodGitHubOIDC, current)
			listing.Name, listing.Version = "io.github.example/server", "4.0.0"
			wrong := current
			wrong.GitHubOwnerID = 303
			send(http.MethodPost, "/publish", grant(auth.MethodGitHubAT, wrong), listing, http.StatusForbidden)
			// A conflicting direct grant cannot be bypassed via a second permission.
			direct := wrong
			direct.ResourcePattern = "io.github.example/*"
			send(http.MethodPost, "/publish", grant(auth.MethodGitHubAT, current, direct), listing, http.StatusForbidden)
			send(http.MethodPost, "/publish", renamed, listing, http.StatusOK)
			send(http.MethodPut, root+"/versions/4.0.0", renamed, listing, http.StatusForbidden)
			send(http.MethodPatch, root+"/versions/4.0.0/status", renamed, hidden, http.StatusOK)
			send(http.MethodPatch, root+"/status", renamed, map[string]string{"status": "active"}, http.StatusOK)
			listing.Name = "io.github.example/another"
			send(http.MethodPost, "/publish", renamed, listing, http.StatusForbidden)
			listing.Name = "io.github.renamed/another"
			send(http.MethodPost, "/publish", renamed, listing, http.StatusOK)

			// Neither fallback overrides moderation.
			_, err := svc.UpdateServerStatus(t.Context(), "io.github.example/server", "3.0.0",
				&service.StatusChangeRequest{NewStatus: model.StatusDeleted, Moderator: true})
			require.NoError(t, err)
			send(http.MethodPatch, root+"/versions/3.0.0/status", cased, map[string]string{"status": "active"}, http.StatusForbidden)

			send(http.MethodPatch, root+"/versions/3.0.0/status", renamed, map[string]string{"status": "active"}, http.StatusForbidden)

			// The old login can be blocked even when absent from the current token.
			require.NoError(t, db.SetNamespaceBlocked(t.Context(), "io.github.example", true))
			listing.Name, listing.Version = "io.github.example/server", "5.0.0"
			send(http.MethodPost, "/publish", renamed, listing, http.StatusForbidden)
			send(http.MethodPatch, root+"/status", renamed, hidden, http.StatusForbidden)
			send(http.MethodPost, "/publish", cased, listing, http.StatusForbidden)
			send(http.MethodPatch, root+"/status", cased, hidden, http.StatusForbidden)
			listing.Name = "io.github.Example/new"
			send(http.MethodPost, "/publish", cased, listing, http.StatusForbidden)
			listing.Name = "io.github.renamed/another"
			send(http.MethodPost, "/publish", renamed, listing, http.StatusOK)
		})
	}
}
