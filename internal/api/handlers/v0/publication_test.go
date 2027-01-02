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
	"github.com/modelcontextprotocol/registry/internal/validators"
	"github.com/stretchr/testify/require"
)

func TestPublicationPreflight(t *testing.T) {
	cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32), EnableRegistryValidation: true}
	manager := auth.NewJWTManager(cfg)
	registry := service.NewRegistryService(database.NewTestDB(t), cfg)
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("test", "1"))
	for _, prefix := range []string{"/v0", "/v0.1"} {
		v0.RegisterPublisherValidationEndpoint(api, prefix, cfg, registry, manager)
		v0.RegisterPublishEndpoint(api, prefix, registry, cfg, manager)
	}
	token := func(pattern string) string {
		jwt, err := generateTestJWTToken(cfg, auth.JWTClaims{Permissions: []auth.Permission{{Action: auth.PermissionActionPublish, ResourcePattern: pattern}}})
		require.NoError(t, err)
		return "Bearer " + jwt
	}
	// A URL containing a query must never be fetched or included in an issue.
	body := `{"$schema":"https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json","name":"com.example/preview","version":"1.0.0","description":"Example server","websiteUrl":"https://example.com/setup?demo=private-value"}`
	post := func(path, authorization string, status int) string {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		return w.Body.String()
	}
	good := token("com.example/*")
	for _, prefix := range []string{"/v0", "/v0.1"} {
		path := prefix + "/validate"
		require.NotContains(t, post(path, "", 200), "website-unverified")
		post(path+"?online=true", "", 401)
		post(path+"?online=true", token("com.other/*"), 403)
		response := post(path+"?online=true", good, 200)
		require.NotContains(t, response, "private-value")
		var report validators.ValidationResult
		require.NoError(t, json.Unmarshal([]byte(response), &report))
		require.True(t, report.Valid)
		require.True(t, report.Online)
		require.Len(t, report.Issues, 1)
		require.Equal(t, "website-unverified", report.Issues[0].Reference)
	}
	_, err := registry.GetServerByName(t.Context(), "com.example/preview", true)
	require.Error(t, err)
	var published service.PublicationResult
	require.NoError(t, json.Unmarshal([]byte(post("/v0/publish", good, 200)), &published))
	require.Equal(t, "com.example/preview", published.Server.Name)
	require.NotNil(t, published.Validation)
	require.Len(t, published.Validation.Issues, 1)
	require.Equal(t, "website-unverified", published.Validation.Issues[0].Reference)
	stored, err := registry.GetServerByName(t.Context(), published.Server.Name, false)
	require.NoError(t, err)
	encoded, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "website-unverified")

	// A direct publish cannot skip the same package check. An unsupported
	// release origin is rejected before any external request is made.
	body = `{"$schema":"https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json","name":"com.example/invalid-bundle","version":"1.0.0","description":"Example server","packages":[{"registryType":"mcpb","identifier":"https://example.com/demo.mcpb","fileSha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","transport":{"type":"stdio"}}]}`
	var preview validators.ValidationResult
	require.NoError(t, json.Unmarshal([]byte(post("/v0.1/validate?online=true", good, 200)), &preview))
	require.False(t, preview.Valid)
	require.True(t, preview.Online, preview.Issues)
	var rejection struct {
		Issues []validators.ValidationIssue `json:"issues"`
	}
	require.NoError(t, json.Unmarshal([]byte(post("/v0.1/publish", good, 400)), &rejection))
	require.Equal(t, preview.Issues, rejection.Issues)
	require.Equal(t, "packages[0]", preview.Issues[0].Path)
}
