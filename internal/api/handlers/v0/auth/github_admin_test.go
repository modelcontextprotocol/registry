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

func TestGitHubAdminExchangeToken(t *testing.T) {
	const user = `{"login":"alice_corp"}`
	const active = `{"state":"active","role":"member"}`
	const app = `{"app":{"client_id":"admin-app"},"user":{"login":"alice_corp"}}`
	type reply struct {
		status int
		body   string
	}
	for _, tt := range []struct {
		name            string
		user, team, app reply
		valid           bool
		calls           string
	}{
		{"active member", reply{200, user}, reply{200, active}, reply{200, app}, true, "user team app"},
		{"invalid token", reply{401, `{}`}, reply{200, active}, reply{200, app}, false, "user"},
		{"no user", reply{200, `{}`}, reply{200, active}, reply{200, app}, false, "user"},
		{"unsafe login", reply{200, `{"login":"../x"}`}, reply{200, active}, reply{200, app}, false, "user"},
		{"pending member", reply{200, user}, reply{200, `{"state":"pending"}`}, reply{200, app}, false, "user team"},
		{"not a member", reply{200, user}, reply{404, `{}`}, reply{200, app}, false, "user team"},
		{"app can't read the team", reply{200, user}, reply{403, active}, reply{200, app}, false, "user team"},
		{"team check unavailable", reply{200, user}, reply{503, active}, reply{200, app}, false, "user team"},
		{"empty team response", reply{200, user}, reply{200, `{}`}, reply{200, app}, false, "user team"},
		{"invalid team response", reply{200, user}, reply{200, `<html>`}, reply{200, app}, false, "user team"},
		{"token from the publishing app", reply{200, user}, reply{200, active}, reply{404, `{}`}, false, "user team app"},
		{"another app in the response", reply{200, user}, reply{200, active}, reply{200, `{"app":{"client_id":"publish-app"},"user":{"login":"alice_corp"}}`}, false, "user team app"},
		{"another user in the response", reply{200, user}, reply{200, active}, reply{200, `{"app":{"client_id":"admin-app"},"user":{"login":"bob"}}`}, false, "user team app"},
		{"empty app response", reply{200, user}, reply{200, active}, reply{200, `{}`}, false, "user team app"},
		{"app check unavailable", reply{200, user}, reply{200, active}, reply{503, app}, false, "user team app"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			respond := func(w http.ResponseWriter, name string, r reply) {
				calls = append(calls, name)
				w.WriteHeader(r.status)
				_, _ = w.Write([]byte(r.body))
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer user-token", r.Header.Get("Authorization"))
				respond(w, "user", tt.user)
			})
			mux.HandleFunc("GET /orgs/example-org/teams/registry_admins/memberships/alice_corp", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer user-token", r.Header.Get("Authorization"))
				respond(w, "team", tt.team)
			})
			mux.HandleFunc("POST /applications/admin-app/token", func(w http.ResponseWriter, r *http.Request) {
				id, secret, _ := r.BasicAuth()
				assert.Equal(t, "admin-app", id)
				assert.Equal(t, "admin-secret", secret)
				var body map[string]string
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "user-token", body["access_token"])
				respond(w, "app", tt.app)
			})
			github := httptest.NewServer(mux)
			defer github.Close()

			cfg := githubAdminConfig()
			handler, err := v0auth.NewGitHubAdminHandler(cfg)
			require.NoError(t, err)
			handler.SetBaseURL(github.URL)

			response, err := handler.ExchangeToken(context.Background(), "user-token")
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
		_, err := v0auth.NewGitHubAdminHandler(cfg)
		require.Error(t, err, team)
	}
	for name, change := range map[string]func(*config.Config){
		"no client ID":       func(c *config.Config) { c.GitHubAdminClientID = "" },
		"no secret":          func(c *config.Config) { c.GitHubAdminClientSecret = "" },
		"app for publishing": func(c *config.Config) { c.GitHubAdminClientID = c.GithubClientID },
	} {
		cfg := githubAdminConfig()
		change(cfg)
		_, err := v0auth.NewGitHubAdminHandler(cfg)
		require.Error(t, err, name)
	}
}

func TestGitHubAdminEndpointNeedsTeam(t *testing.T) {
	for team, registered := range map[string]bool{"": false, "example-org/registry_admins": true} {
		cfg := githubAdminConfig()
		cfg.GitHubAdminTeam = team
		api := humago.New(http.NewServeMux(), huma.DefaultConfig("Test", "1.0.0"))
		v0auth.RegisterGitHubAdminEndpoint(api, "/v0", cfg)
		assert.Equal(t, registered, api.OpenAPI().Paths["/v0/auth/github-admin"] != nil)
	}
}
