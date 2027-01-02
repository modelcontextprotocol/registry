package v0_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/stretchr/testify/require"
)

func TestPublisherModerationAPI(t *testing.T) {
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32)}
	db := database.NewTestDB(t)
	registry := service.NewRegistryService(db, cfg)
	manager := auth.NewJWTManager(cfg)
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("Test", "1.0.0"))
	v0.RegisterPublisherModeration(api, "/v0", registry, manager, db.(database.PublisherModerationStore))
	v0.RegisterPublishEndpoint(api, "/v0", registry, cfg, manager)
	v0.RegisterStatusEndpoints(api, "/v0", registry, manager)
	v0.RegisterServersEndpoints(api, "/v0", registry)
	request := func(method, path, grant, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/v0"+path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if grant != "" {
			token, err := generateTestJWTToken(cfg, auth.JWTClaims{AuthMethod: auth.MethodNone, Permissions: []auth.Permission{{Action: auth.PermissionActionPublish, ResourcePattern: grant}}})
			require.NoError(t, err)
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, "%s %s", path, w.Body.String())
		return w
	}
	const grant = "com.example/*"
	const path = "/servers/com.example%2Fdemo"
	const public = path + "/versions/1.0.0"
	const history = "/publisher" + path + "/moderation"
	const recheck = "/publisher" + public + "/revalidate"
	listing := apiv0.ServerJSON{Schema: model.CurrentSchemaURL, Name: "com.example/demo", Version: "1.0.0", Description: "Demo server", Remotes: []model.Transport{{Type: model.TransportTypeStreamableHTTP, URL: "https://example.org/mcp"}}}
	payload, err := json.Marshal(listing)
	require.NoError(t, err)
	request("POST", "/publish", grant, string(payload), 200)
	request("POST", recheck, grant, "", 404)
	ctx := database.WithModeration(t.Context(), database.ModerationAction{Actor: "internal", Action: "status", Reason: "unpublished note"})
	message := "The bundle was removed"
	_, err = db.SetServerStatus(ctx, nil, listing.Name, listing.Version, model.StatusDeleted, &message, true)
	require.NoError(t, err)
	for _, path := range []string{history, recheck} {
		method := "GET"
		if path == recheck {
			method = "POST"
		}
		request(method, path, "", "", 401)
		request(method, path, "org.other/*", "", 403)
		w := request(method, path, grant, "", 200)
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		require.NotContains(t, w.Body.String(), "unpublished note")
	}
	w := request("GET", history, grant, "", 200)
	require.Contains(t, w.Body.String(), message)
	require.Contains(t, w.Body.String(), "moderator_review")
	for _, w := range []*httptest.ResponseRecorder{
		request("PATCH", public+"/status", grant, `{"status":"active"}`, 403),
		request("POST", "/publish", grant, string(payload), 403),
	} {
		require.Contains(t, w.Body.String(), "version_held")
		require.Contains(t, w.Body.String(), message)
		require.NotContains(t, w.Body.String(), "unpublished note")
		require.Contains(t, w.Body.String(), "mcp-publisher history")
	}
	w = request("GET", public, "", "", 404)
	require.Contains(t, w.Body.String(), "Server not found")
	require.NotContains(t, w.Body.String(), message)
	require.NotContains(t, w.Body.String(), "version_held")
	request("GET", public+"?include_deleted=true", "", "", 200)
}
