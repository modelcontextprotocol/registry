package api_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/api"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/api/router"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

// Exercise both supported API versions against the actual registry HTTP stack
// and read the committed state back from PostgreSQL after failed writes.
func TestRegistryPostgresRestoreValidation(t *testing.T) {
	shutdown, metrics, err := telemetry.InitMetrics("registry-local")
	require.NoError(t, err)
	defer func() { _ = shutdown(t.Context()) }()

	for _, prefix := range router.APIVersionPrefixes {
		t.Run(strings.TrimPrefix(prefix, "/"), func(t *testing.T) {
			ctx := t.Context()
			seed := make([]byte, ed25519.SeedSize)
			_, err := rand.Read(seed)
			require.NoError(t, err)
			cfg := &config.Config{JWTPrivateKey: hex.EncodeToString(seed), EnableRegistryValidation: true}
			db := database.NewTestDB(t).(*database.PostgreSQL)
			svc := service.NewRegistryService(db, cfg)
			srv := api.NewServer(cfg, svc, metrics, &v0.VersionBody{Version: "local"}, db, nil)
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()
			client := ts.Client()
			client.Timeout = 15 * time.Second

			token := func(pattern string) string {
				t.Helper()
				creds, err := auth.NewJWTManager(cfg).GenerateTokenResponse(ctx, auth.JWTClaims{
					AuthMethod: auth.MethodNone,
					Permissions: []auth.Permission{
						{Action: auth.PermissionActionPublish, ResourcePattern: pattern},
						{Action: auth.PermissionActionEdit, ResourcePattern: pattern},
					},
				})
				require.NoError(t, err)
				return creds.RegistryToken
			}
			pub, mod := token("com.example/*"), token("*")
			send := func(method, path, credential string, payload any, expected int) []byte {
				t.Helper()
				buf, err := json.Marshal(payload)
				require.NoError(t, err)
				req, err := http.NewRequestWithContext(ctx, method, ts.URL+prefix+path, bytes.NewReader(buf))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				if credential != "" {
					req.Header.Set("Authorization", "Bearer "+credential)
				}
				resp, err := client.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				t.Logf("%s %s%s -> %d", method, prefix, path, resp.StatusCode)
				require.Equal(t, expected, resp.StatusCode, "%s", body)
				return body
			}

			const name = "com.example/review"
			root := "/servers/" + url.PathEscape(name)
			one, two := root+"/versions/1.0.0", root+"/versions/2.0.0"
			read := func(version string) *apiv0.ServerResponse {
				t.Helper()
				row, err := db.GetServerByNameAndVersion(ctx, nil, name, version, true)
				require.NoError(t, err)
				return row
			}
			patch := func(target, who, status string, code int) []byte {
				t.Helper()
				return send(http.MethodPatch, target+"/status", who, map[string]string{"status": status}, code)
			}
			good := apiv0.ServerJSON{
				Name: name, Schema: model.CurrentSchemaURL, Version: "1.0.0", Description: "Local regression fixture",
				Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://{host}/mcp",
					Variables: map[string]model.Input{"host": {Default: "localhost"}}}},
			}
			send(http.MethodPost, "/publish", pub, good, http.StatusOK)

			// A valid withdrawn version can return. Moderation holds still win.
			patch(one, pub, "deleted", http.StatusOK)
			patch(one, pub, "active", http.StatusOK)
			patch(one, mod, "deleted", http.StatusOK)
			patch(one, pub, "active", http.StatusForbidden)
			patch(root, pub, "deprecated", http.StatusForbidden)
			patch(root, mod, "active", http.StatusOK)

			// Seed a historical listing as accepted under an older policy.
			bad := good
			bad.Version = "2.0.0"
			bad.Remotes = []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://localhost/mcp"}}
			historical := service.NewRegistryService(db, &config.Config{EnableRegistryValidation: false})
			_, err = historical.CreateServer(ctx, &bad)
			require.NoError(t, err)
			patch(two, pub, "deleted", http.StatusOK)
			metadata, err := db.ListRestoreCandidates(ctx, nil, name, nil, false)
			require.NoError(t, err)
			require.Len(t, metadata, 1)
			require.Equal(t, bad.Version, metadata[0].Version)
			require.Nil(t, metadata[0].Server)

			// Disabling outbound checks must preserve the local URL policy.
			restore := &service.StatusChangeRequest{NewStatus: model.StatusActive}
			_, err = historical.UpdateServerStatus(ctx, name, bad.Version, restore)
			require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
			_, err = historical.UpdateAllVersionsStatus(ctx, name, restore)
			require.ErrorIs(t, err, validators.ErrInvalidRemoteURL)
			for _, status := range []string{"active", "deprecated"} {
				require.Contains(t, string(patch(two, pub, status, http.StatusBadRequest)), "cannot restore")
				require.Contains(t, string(patch(root, pub, status, http.StatusBadRequest)), "cannot restore")
				visible, hidden := read(good.Version), read(bad.Version)
				require.Equal(t, model.StatusActive, visible.Meta.Official.Status)
				require.True(t, visible.Meta.Official.IsLatest)
				require.Equal(t, model.StatusDeleted, hidden.Meta.Official.Status)
				require.False(t, hidden.Meta.Official.IsLatest)
			}

			// A held listing must return 403 even if its contents are invalid.
			patch(two, mod, "deleted", http.StatusOK)
			patch(two, pub, "active", http.StatusForbidden)
			patch(root, pub, "deprecated", http.StatusForbidden)
			patch(two, mod, "active", http.StatusBadRequest)
			require.Equal(t, model.StatusDeleted, read(bad.Version).Meta.Official.Status)
			require.Equal(t, model.StatusActive, read(good.Version).Meta.Official.Status)
		})
	}
}
