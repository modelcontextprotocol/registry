package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	v0auth "github.com/modelcontextprotocol/registry/internal/api/handlers/v0/auth"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func githubAdminConfig() *config.Config {
	return &config.Config{
		GithubClientID:          "publish-app",
		GithubClientSecret:      "publish-secret",
		GitHubAdminTeam:         "example-org/registry_admins",
		GitHubAdminClientID:     "admin-app",
		GitHubAdminClientSecret: "admin-secret",
		JWTPrivateKey:           strings.Repeat("ab", 32),
	}
}

func TestGitHubAdminExchangeCode(t *testing.T) {
	const redirect = "http://127.0.0.1:47821/callback"
	const token = `{"access_token":"user-token","token_type":"bearer"}`
	const user = `{"login":"alice_corp"}`
	const active = `{"state":"active","role":"member"}`
	verifier := strings.Repeat("v", 43)
	type reply struct {
		status int
		body   string
	}
	ok := func(body string) reply { return reply{http.StatusOK, body} }
	for _, tt := range []struct {
		name               string
		verifier, redirect string
		code, user, team   reply
		revoke             int
		valid              bool
		calls              string
	}{
		{"active member", verifier, redirect, ok(token), ok(user), ok(active), 204, true, "code user team revoke"},
		{"revoke fails", verifier, redirect, ok(token), ok(user), ok(active), 500, true, "code user team revoke revoke revoke"},
		{"no verifier", "", redirect, ok(token), ok(user), ok(active), 204, false, ""},
		{"remote redirect", verifier, "https://example.com/callback", ok(token), ok(user), ok(active), 204, false, ""},
		{"lookalike redirect", verifier, "http://127.0.0.1:1@example.com/callback", ok(token), ok(user), ok(active), 204, false, ""},
		{"localhost redirect", verifier, "http://localhost:47821/callback", ok(token), ok(user), ok(active), 204, false, ""},
		{"unregistered port", verifier, "http://127.0.0.1:47824/callback", ok(token), ok(user), ok(active), 204, false, ""},
		{"redirect from GitHub", verifier, redirect, reply{307, token}, ok(user), ok(active), 204, false, "code"},
		{"redirected user request", verifier, redirect, ok(token), reply{307, user}, ok(active), 204, false, "code user revoke"},
		{"code or verifier refused", verifier, redirect, ok(`{"error":"bad_verification_code"}`), ok(user), ok(active), 204, false, "code"},
		{"error and token", verifier, redirect, ok(`{"error":"x","access_token":"user-token"}`), ok(user), ok(active), 204, false, "code revoke"},
		{"empty code response", verifier, redirect, ok(`{}`), ok(user), ok(active), 204, false, "code"},
		{"code exchange unavailable", verifier, redirect, reply{503, token}, ok(user), ok(active), 204, false, "code"},
		{"no user", verifier, redirect, ok(token), ok(`{}`), ok(active), 204, false, "code user revoke"},
		{"unsafe login", verifier, redirect, ok(token), ok(`{"login":"../x"}`), ok(active), 204, false, "code user revoke"},
		{"pending member", verifier, redirect, ok(token), ok(user), ok(`{"state":"pending"}`), 204, false, "code user team revoke"},
		{"not a member", verifier, redirect, ok(token), ok(user), reply{404, `{}`}, 204, false, "code user team revoke"},
		{"app can't read the team", verifier, redirect, ok(token), ok(user), reply{403, active}, 204, false, "code user team revoke"},
		{"team check unavailable", verifier, redirect, ok(token), ok(user), reply{503, active}, 204, false, "code user team revoke"},
		{"empty team response", verifier, redirect, ok(token), ok(user), ok(`{}`), 204, false, "code user team revoke"},
		{"invalid team response", verifier, redirect, ok(token), ok(user), ok(`<html>`), 204, false, "code user team revoke"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			respond := func(w http.ResponseWriter, name string, r reply) {
				calls = append(calls, name)
				if r.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/redirected")
				}
				w.WriteHeader(r.status)
				_, _ = w.Write([]byte(r.body))
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/redirected", func(w http.ResponseWriter, _ *http.Request) {
				respond(w, "redirected", ok(token))
			})
			mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "application/json", r.Header.Get("Accept"))
				assert.NoError(t, r.ParseForm())
				assert.Equal(t, "admin-app", r.PostForm.Get("client_id"))
				assert.Equal(t, "admin-secret", r.PostForm.Get("client_secret"))
				assert.Equal(t, "the-code", r.PostForm.Get("code"))
				assert.Equal(t, verifier, r.PostForm.Get("code_verifier"))
				assert.Equal(t, redirect, r.PostForm.Get("redirect_uri"))
				respond(w, "code", tt.code)
			})
			mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer user-token", r.Header.Get("Authorization"))
				respond(w, "user", tt.user)
			})
			mux.HandleFunc("GET /orgs/example-org/teams/registry_admins/memberships/alice_corp", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer user-token", r.Header.Get("Authorization"))
				respond(w, "team", tt.team)
			})
			mux.HandleFunc("DELETE /applications/admin-app/grant", func(w http.ResponseWriter, r *http.Request) {
				id, secret, _ := r.BasicAuth()
				assert.Equal(t, "admin-app:admin-secret", id+":"+secret)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var body map[string]string
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "user-token", body["access_token"])
				respond(w, "revoke", reply{tt.revoke, ""})
			})
			github := httptest.NewServer(mux)
			defer github.Close()

			cfg := githubAdminConfig()
			handler, err := v0auth.NewGitHubAdminHandler(cfg, auth.NewJWTManager(cfg))
			require.NoError(t, err)
			handler.SetBaseURL(github.URL)

			response, err := handler.ExchangeCode(context.Background(), "the-code", tt.verifier, tt.redirect)
			assert.Equal(t, tt.calls, strings.Join(calls, " "))
			if !tt.valid {
				require.Error(t, err)
				assert.Nil(t, response)
				return
			}
			require.NoError(t, err)
			claims, err := auth.NewJWTManager(cfg).ValidateToken(context.Background(), response.RegistryToken)
			require.NoError(t, err)
			assert.Equal(t, auth.MethodGitHubAdmin, claims.AuthMethod)
			assert.Equal(t, "alice_corp", claims.AuthMethodSubject)
			assert.ElementsMatch(t, []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "*"},
				{Action: auth.PermissionActionEdit, ResourcePattern: "*"},
			}, claims.Permissions)
		})
	}
}

func TestGitHubAdminConfig(t *testing.T) {
	for _, team := range []string{"", "registry-admins", "/registry-admins", "example-org/", "example-org/a/b", "example-org/../x"} {
		cfg := githubAdminConfig()
		cfg.GitHubAdminTeam = team
		_, err := v0auth.NewGitHubAdminHandler(cfg, auth.NewJWTManager(cfg))
		require.Error(t, err, team)
	}
	for name, change := range map[string]func(*config.Config){
		"no client ID":       func(c *config.Config) { c.GitHubAdminClientID = "" },
		"no secret":          func(c *config.Config) { c.GitHubAdminClientSecret = "" },
		"app for publishing": func(c *config.Config) { c.GitHubAdminClientID = c.GithubClientID },
	} {
		cfg := githubAdminConfig()
		change(cfg)
		_, err := v0auth.NewGitHubAdminHandler(cfg, auth.NewJWTManager(cfg))
		require.Error(t, err, name)
	}
}

func TestGitHubAdminEndpointNeedsTeam(t *testing.T) {
	for team, registered := range map[string]bool{"": false, "example-org/registry_admins": true} {
		cfg := githubAdminConfig()
		cfg.GitHubAdminTeam = team
		api := humago.New(http.NewServeMux(), huma.DefaultConfig("Test", "1.0.0"))
		v0auth.RegisterGitHubAdminEndpoint(api, "/v0", cfg, auth.NewJWTManager(cfg))
		assert.Equal(t, registered, api.OpenAPI().Paths["/v0/auth/github-admin"] != nil)
	}
}
