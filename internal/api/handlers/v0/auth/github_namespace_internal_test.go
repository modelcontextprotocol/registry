package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Exercise both exchanges, including a signed Actions token, through the
// registry's own JWTs and publish handler. Only GitHub is simulated.
func TestGitHubCutoverExchange(t *testing.T) {
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("01", 32), GithubClientID: "test", GithubClientSecret: "test", GitHubOIDCAudience: testOIDCAudience}
	key := newTestSigningKey(t, "owner")
	keys := newJWKSServer(t, key)
	for _, prefix := range []string{"/v0", "/v0.1"} {
		t.Run(prefix, func(t *testing.T) {
			ctx := t.Context()
			db := database.NewTestDB(t).(*database.PostgreSQL)
			mgr := auth.NewRegistryJWTManager(cfg, db)
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("Test API", "1.0"))
			v0.RegisterPublishEndpoint(api, prefix, service.NewRegistryService(db, cfg), cfg, mgr)
			exchange := func(orgID int) string {
				t.Helper()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/user":
						_, _ = fmt.Fprint(w, `{"login":"alice","id":42}`)
					case "/applications/test/token":
						_, _ = fmt.Fprint(w, `{"app":{"client_id":"test"},"user":{"id":42}}`)
					case "/user/memberships/orgs":
						_, _ = fmt.Fprintf(w, `[{"role":"admin","state":"active","organization":{"login":"octo-org","id":%d}}]`, orgID)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				h := NewGitHubHandler(cfg, mgr)
				h.SetBaseURL(server.URL)
				response, err := h.ExchangeToken(ctx, "gho_fixture")
				require.NoError(t, err)
				return response.RegistryToken
			}
			actions := NewGitHubOIDCHandler(cfg, mgr)
			actions.SetValidator(NewMockOIDCValidator(keys.URL, testOIDCIssuer))
			oidc, err := actions.ExchangeToken(ctx, key.token(t))
			require.NoError(t, err)
			publish := func(token, login, version string, want int) {
				t.Helper()
				body, err := json.Marshal(apiv0.ServerJSON{Name: "io.github." + login + "/example", Version: version,
					Schema: model.CurrentSchemaURL, Description: "Example server", WebsiteURL: "https://example.org/setup"})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, prefix+"/publish", bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				require.Equal(t, want, w.Code, "%s", w.Body.String())
			}

			require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `INSERT INTO github_namespace_owners(namespace) VALUES ('io.github.octo-org')`)
				return err
			}))
			original, successor := exchange(12345), exchange(54321)
			// A second exact spelling exists, but neither spelling is trusted yet.
			cased, err := mgr.GenerateTokenResponse(ctx, auth.JWTClaims{
				AuthMethod:  auth.MethodGitHubAT,
				Permissions: []auth.Permission{{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.Octo-Org/*", GitHubOwnerID: 12345}},
			})
			require.NoError(t, err)
			publish(cased.RegistryToken, "Octo-Org", "0.1.0", http.StatusOK)
			publish(original, "Octo-Org", "0.2.0", http.StatusForbidden)

			// A deferred namespace keeps its existing grants. Neither a user nor
			// an Actions publish can reserve it for the first ID seen.
			publish(successor, "octo-org", "0.1.0", http.StatusOK)
			publish(oidc.RegistryToken, "octo-org", "0.2.0", http.StatusOK)
			require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `UPDATE github_namespace_owners SET cutover_id=12345, cutover_at=now()
					WHERE namespace='io.github.octo-org' AND owner_id IS NULL AND cutover_at IS NULL`)
				require.EqualValues(t, 1, tag.RowsAffected())
				return err
			}))
			// Both exchanges can now maintain either exact server key.
			publish(original, "Octo-Org", "0.2.0", http.StatusOK)
			publish(oidc.RegistryToken, "Octo-Org", "1.0.0", http.StatusOK)
			publish(successor, "Octo-Org", "2.0.0", http.StatusForbidden)
			publish(original, "octo-org", "1.0.0", http.StatusOK)
			publish(oidc.RegistryToken, "octo-org", "2.0.0", http.StatusOK)
			publish(successor, "octo-org", "3.0.0", http.StatusForbidden)
			// A disputed organization must not interfere with personal grants.
			publish(successor, "alice", "1.0.0", http.StatusOK)
			// Simulate separately approved recovery. Recheck even unexpired JWTs.
			require.NoError(t, db.InTransaction(ctx, func(ctx context.Context, tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `UPDATE github_namespace_owners SET owner_id=54321
					WHERE namespace='io.github.octo-org' AND owner_id IS NULL AND cutover_id=12345`)
				require.EqualValues(t, 1, tag.RowsAffected())
				return err
			}))
			publish(oidc.RegistryToken, "Octo-Org", "2.0.0", http.StatusForbidden)
			publish(successor, "Octo-Org", "2.0.0", http.StatusOK)
			publish(original, "octo-org", "3.0.0", http.StatusForbidden)
			publish(oidc.RegistryToken, "octo-org", "3.0.0", http.StatusForbidden)
			publish(successor, "octo-org", "3.0.0", http.StatusOK)
		})
	}
}
