package router_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/api/router"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/service"
)

func TestLiveNamespaceBlocks(t *testing.T) {
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32), EnableAnonymousAuth: true}
	db := database.NewTestDB(t).(*database.PostgreSQL)
	newReplica := func() *http.ServeMux {
		mux := http.NewServeMux()
		hc := huma.DefaultConfig("Test", "1")
		hc.CreateHooks = []func(huma.Config) huma.Config{}
		api := humago.New(mux, hc)
		router.RegisterRoutes(api, cfg, service.NewRegistryService(db, cfg), nil, nil, db)
		return mux
	}
	a, b := newReplica(), newReplica()
	token := func(perm auth.Permission) string {
		r, err := auth.NewJWTManager(cfg).GenerateTokenResponse(context.Background(), auth.JWTClaims{Permissions: []auth.Permission{perm}})
		require.NoError(t, err)
		return r.RegistryToken
	}
	admin := token(auth.Permission{Action: auth.PermissionActionEdit, ResourcePattern: "*"})
	publisher := token(auth.Permission{Action: auth.PermissionActionPublish, ResourcePattern: "io.modelcontextprotocol.anonymous/*"})
	scopedEditor := token(auth.Permission{Action: auth.PermissionActionEdit, ResourcePattern: "io.modelcontextprotocol.anonymous/*"})
	request := func(replica *http.ServeMux, method, path, jwt, body string, want int) string {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if jwt != "" {
			r.Header.Set("Authorization", "Bearer "+jwt)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		replica.ServeHTTP(w, r)
		require.Equal(t, want, w.Code, "%s %s: %s", method, path, w.Body.String())
		return w.Body.String()
	}
	const blocks = "/v0/admin/namespace-blocks"
	const target = blocks + "/io.ModelContextProtocol.Anonymous"
	const exchange = "/v0.1/auth/none"
	for _, jwt := range []string{publisher, scopedEditor, token(auth.Permission{Action: auth.PermissionActionPublish, ResourcePattern: "*"})} {
		request(a, "PUT", target, jwt, "", 403)
		request(a, "DELETE", target, jwt, "", 403)
		request(a, "GET", blocks, jwt, "", 403)
		request(a, "GET", "/v0/admin/moderation-history", jwt, "", 403)
		request(a, "GET", "/v0.1/admin/sweep-preview", jwt, "", 403)
		request(a, "GET", "/v0.1/admin/sweep-findings", jwt, "", 403)
		request(a, "POST", "/v0.1/admin/sweep-findings", jwt, `{"observedAt":"2026-01-01T10:00:00Z","findings":[]}`, 403)
		request(a, "POST", "/v0/admin/sweep-findings/1/review", jwt, `{"revision":1,"reason":"reviewed","outcome":"dismissed"}`, 403)
		request(a, "POST", "/v0/admin/package-removal", jwt, `{"server":"test/server","version":"1","package":{"registryType":"npm","identifier":"test","version":"1"}}`, 403)
	}
	request(a, "PUT", target, "invalid-token", "", 401)
	request(a, "PUT", blocks+"/io.*", admin, "", 422)
	// The production block survives the migration, and an admin can remove it.
	require.Contains(t, request(a, "GET", blocks, admin, "", 200), "io.github.zz959397ghb")
	request(b, "DELETE", blocks+"/io.github.zz959397ghb", admin, "", 204)
	require.NotContains(t, request(a, "GET", blocks, admin, "", 200), "io.github.zz959397ghb")
	before := request(b, "POST", exchange, "", "", 200)
	var issued auth.TokenResponse
	require.NoError(t, json.Unmarshal([]byte(before), &issued))
	for range 2 {
		request(a, "PUT", target, admin, "", 204)
	}
	require.JSONEq(t, `{"namespaces":["io.modelcontextprotocol.anonymous"]}`, request(b, "GET", "/v0.1/admin/namespace-blocks", admin, "", 200))
	request(b, "POST", exchange, "", "", 403)
	const name = "io.modelcontextprotocol.anonymous/sample"
	const versionURL = "/v0.1/servers/io.modelcontextprotocol.anonymous%2Fsample/versions/1.0.0"
	const body = `{"$schema":"https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json","name":"` + name + `","description":"Example server","version":"1.0.0","remotes":[{"type":"streamable-http","url":"https://example.com/mcp"}]}`
	request(b, "POST", "/v0.1/publish", issued.RegistryToken, body, 403)
	request(b, "PUT", versionURL, issued.RegistryToken, body, 403)
	request(b, "PATCH", versionURL+"/status", issued.RegistryToken, `{"status":"deleted"}`, 403)
	request(b, "PATCH", "/v0/servers/io.modelcontextprotocol.anonymous%2Fsample/status", issued.RegistryToken, `{"status":"deleted"}`, 403)
	for range 2 {
		request(b, "DELETE", target, admin, "", 204)
	}
	request(a, "POST", exchange, "", "", 200)
	request(a, "POST", "/v0/publish", issued.RegistryToken, body, 200)
	request(b, "GET", versionURL, "", "", 200)
	// Closed connections simulate the block store being unavailable. Both new
	// exchanges and writes with a previously valid token must fail closed.
	require.NoError(t, db.Close())
	request(a, "POST", exchange, "", "", 503)
	request(b, "POST", "/v0/publish", issued.RegistryToken, body, 503)
	request(a, "PUT", target, admin, "", 503)
}
