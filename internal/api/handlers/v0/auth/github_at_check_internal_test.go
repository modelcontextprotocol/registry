package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testClientID     = "test-id"
	testClientSecret = "test-secret"
	loginToken       = "ghu_login"
	invalidToken     = "ghu_invalid"
	checkedToken     = `{"app":{"client_id":"` + testClientID + `"},"user":{"login":"testuser","id":1}}`
)

func tokenCheckConfig() *config.Config {
	return &config.Config{
		JWTPrivateKey:      strings.Repeat("ab", 32),
		GithubClientID:     testClientID,
		GithubClientSecret: testClientSecret,
	}
}

type fakeGitHub struct {
	handler          *GitHubHandler
	requests, checks atomic.Int32
}

func newFakeGitHub(t *testing.T, cfg *config.Config, check http.HandlerFunc) *fakeGitHub {
	t.Helper()
	github := &fakeGitHub{handler: NewGitHubHandler(cfg, auth.NewJWTManager(cfg))}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		github.requests.Add(1)
		switch {
		case r.URL.Path == "/applications/"+testClientID+"/token":
			github.checks.Add(1)
			check(w, r)
		case r.Header.Get("Authorization") == "Bearer "+invalidToken:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"testuser","id":1}`))
		case r.URL.Path == "/user/memberships/orgs":
			_, _ = w.Write([]byte(`[{"state":"active","role":"admin","organization":{"login":"test-org","id":9}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	github.handler.SetBaseURL(server.URL)
	return github
}

func (g *fakeGitHub) exchange(token string) (*auth.TokenResponse, error) {
	return g.handler.ExchangeToken(context.Background(), token)
}

func fakeTokenCheck(w http.ResponseWriter, r *http.Request) {
	id, secret, _ := r.BasicAuth()
	if r.Method != http.MethodPost || id != testClientID || secret != testClientSecret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AccessToken != loginToken {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write([]byte(checkedToken))
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func clientStatus(t *testing.T, err error) int {
	t.Helper()
	var statusError huma.StatusError
	require.ErrorAs(t, tokenExchangeError(err), &statusError)
	return statusError.GetStatus()
}

func TestGitHubTokenCheck_Accepts(t *testing.T) {
	for token, wantChecks := range map[string]int32{
		loginToken:             1,
		loginToken + "\n":      1,
		"ghp_classic123":       0,
		"github_pat_11AB_fine": 0,
		"ghp_classic" + " \n":  0,
	} {
		t.Run(token, func(t *testing.T) {
			cfg := tokenCheckConfig()
			github := newFakeGitHub(t, cfg, fakeTokenCheck)
			response, err := github.exchange(token)
			require.NoError(t, err)
			assert.Equal(t, wantChecks, github.checks.Load())

			claims, err := auth.NewJWTManager(cfg).ValidateToken(context.Background(), response.RegistryToken)
			require.NoError(t, err)
			assert.Equal(t, []auth.Permission{
				{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.testuser/*", GitHubOwnerID: 1},
				{Action: auth.PermissionActionPublish, ResourcePattern: "io.github.test-org/*", GitHubOwnerID: 9},
			}, claims.Permissions)
		})
	}

	t.Run("reply without a user", func(t *testing.T) {
		github := newFakeGitHub(t, tokenCheckConfig(), reply(http.StatusOK, `{"app":{"client_id":"`+testClientID+`"},"user":null}`))
		_, err := github.exchange(loginToken)
		require.NoError(t, err)
	})
}

func TestGitHubTokenCheck_Rejects(t *testing.T) {
	// One handler for all tokens, after a successful login, so that no result can carry over.
	github := newFakeGitHub(t, tokenCheckConfig(), fakeTokenCheck)
	_, err := github.exchange(loginToken)
	require.NoError(t, err)

	for _, token := range []string{
		"gho_other", "ghu_other", "ghs_other", "ghr_other", "ghx_other", strings.Repeat("a1", 20),
		"ghp_", "github_pat_", "GHP_other", "Github_pat_other", "ghp-other", "ghp_x.y", "ghp_x-y", "github_pat_x.y",
		"gho_ghp_other", "gho_github_pat_other", "xghp_other", "xgithub_pat_other", "ghu_login2", "GHU_LOGIN",
	} {
		t.Run(token, func(t *testing.T) {
			before := github.checks.Load()
			response, err := github.exchange(token)
			require.ErrorIs(t, err, errTokenNotAccepted)
			assert.Nil(t, response)
			assert.Equal(t, before+1, github.checks.Load())
			assert.Equal(t, http.StatusUnauthorized, clientStatus(t, err))
			assert.Contains(t, tokenExchangeError(err).Error(), "personal access token")
		})
	}
}

func TestGitHubTokenCheck_RejectsMalformedTokensWithoutRequests(t *testing.T) {
	tokens := []string{"", " ", "ghp_" + strings.Repeat("a", maxGitHubTokenLength), "ghu_" + strings.Repeat("a", maxGitHubTokenLength)}
	for _, separator := range []string{" ", "\t", "\n", "\r\n", ",", ";", ":", "=", "/", "+", `"`, `","access_token":"`, "\x00", " ", " ", "\xff"} {
		for _, valid := range []string{loginToken, "ghp_x", "github_pat_x"} {
			tokens = append(tokens, "gho_other"+separator+valid, valid+separator+"gho_other")
		}
	}
	github := newFakeGitHub(t, tokenCheckConfig(), reply(http.StatusOK, checkedToken))
	for _, token := range tokens {
		response, err := github.exchange(token)
		require.ErrorIs(t, err, errTokenNotAccepted, "%q", token)
		assert.Nil(t, response)
	}
	assert.Zero(t, github.requests.Load())
}

func TestGitHubTokenCheck_FailsClosed(t *testing.T) {
	elsewhere := httptest.NewServer(reply(http.StatusOK, checkedToken))
	defer elsewhere.Close()

	type testCase struct {
		check  http.HandlerFunc
		status int
	}
	testCases := map[string]testCase{
		"wrong client ID":      {reply(http.StatusOK, `{"app":{"client_id":"wrong-id"}}`), http.StatusUnauthorized},
		"upper case client ID": {reply(http.StatusOK, `{"app":{"client_id":"TEST-ID"}}`), http.StatusUnauthorized},
		"longer client ID":     {reply(http.StatusOK, `{"app":{"client_id":"test-id-2"}}`), http.StatusUnauthorized},
		"shorter client ID":    {reply(http.StatusOK, `{"app":{"client_id":"test"}}`), http.StatusUnauthorized},
		"no client ID":         {reply(http.StatusOK, `{}`), http.StatusUnauthorized},
		"null":                 {reply(http.StatusOK, `null`), http.StatusUnauthorized},
		"wrong user":           {reply(http.StatusOK, `{"app":{"client_id":"test-id"},"user":{"login":"testuser","id":2}}`), http.StatusUnauthorized},
		"user without ID":      {reply(http.StatusOK, `{"app":{"client_id":"test-id"},"user":{}}`), http.StatusUnauthorized},
		"empty":                {reply(http.StatusOK, ``), http.StatusServiceUnavailable},
		"not JSON":             {reply(http.StatusOK, `<html>`), http.StatusServiceUnavailable},
		"cut off":              {reply(http.StatusOK, checkedToken[:len(checkedToken)-1]), http.StatusServiceUnavailable},
		"too large":            {reply(http.StatusOK, strings.Repeat(" ", maxGitHubTokenCheckResponse)+checkedToken), http.StatusServiceUnavailable},
		"connection closed":    {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, http.StatusServiceUnavailable},
		"no answer":            {func(http.ResponseWriter, *http.Request) { time.Sleep(time.Second) }, http.StatusServiceUnavailable},
		"redirect":             {http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect).ServeHTTP, http.StatusServiceUnavailable},
	}
	for _, status := range []int{201, 202, 204, 206, 304, 400, 401, 403, 410, 422, 429, 500, 502, 503, 504} {
		testCases[http.StatusText(status)] = testCase{reply(status, checkedToken), http.StatusServiceUnavailable}
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			github := newFakeGitHub(t, tokenCheckConfig(), tc.check)
			require.Equal(t, githubRequestTimeout, github.handler.client.Timeout)
			github.handler.client.Timeout = 500 * time.Millisecond

			response, err := github.exchange(loginToken)
			require.Error(t, err)
			assert.Nil(t, response)
			assert.Equal(t, tc.status, clientStatus(t, err))
			assert.NotContains(t, err.Error(), loginToken)
			assert.NotContains(t, err.Error(), testClientSecret)
		})
	}
}

func TestGitHubTokenCheck_DoesNotFollowRedirects(t *testing.T) {
	for _, redirected := range []string{"/user", "/user/memberships/orgs"} {
		t.Run(redirected, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case redirected:
					http.Redirect(w, r, "/moved"+redirected, http.StatusFound)
				case "/user", "/moved/user":
					_, _ = w.Write([]byte(`{"login":"testuser","id":1}`))
				default:
					_, _ = w.Write([]byte(`[]`))
				}
			}))
			defer server.Close()
			handler := NewGitHubHandler(tokenCheckConfig(), auth.NewJWTManager(tokenCheckConfig()))
			handler.SetBaseURL(server.URL)

			_, err := handler.ExchangeToken(context.Background(), "ghp_classic123")
			require.Error(t, err)
		})
	}
}

func TestGitHubTokenCheck_SkipsInvalidTokens(t *testing.T) {
	github := newFakeGitHub(t, tokenCheckConfig(), fakeTokenCheck)
	_, err := github.exchange(invalidToken)
	require.Error(t, err)
	assert.Zero(t, github.checks.Load())
}

func TestGitHubTokenCheck_WithoutCredentials(t *testing.T) {
	for name, unset := range map[string]func(*config.Config){
		"no client ID":     func(c *config.Config) { c.GithubClientID = "" },
		"no client secret": func(c *config.Config) { c.GithubClientSecret = "" },
		"neither":          func(c *config.Config) { c.GithubClientID, c.GithubClientSecret = "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := tokenCheckConfig()
			unset(cfg)
			github := newFakeGitHub(t, cfg, fakeTokenCheck)

			_, err := github.exchange(loginToken)
			require.ErrorIs(t, err, errTokenCheckFailed)
			assert.Zero(t, github.checks.Load())

			_, err = github.exchange("ghp_classic123")
			require.NoError(t, err)
		})
	}
}

func TestGitHubTokenCheck_DoesNotEchoLongTokens(t *testing.T) {
	mux := http.NewServeMux()
	RegisterGitHubATEndpoint(humago.New(mux, huma.DefaultConfig("Test API", "1.0.0")), "/v0", tokenCheckConfig(), auth.NewJWTManager(tokenCheckConfig()))

	body := `{"github_token":"` + strings.Repeat("secret", maxGitHubTokenLength) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/v0/auth/github-at", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "secretsecret")
}

func TestGitHubTokenCheck_DoesNotLeak(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)

	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusInternalServerError} {
		github := newFakeGitHub(t, tokenCheckConfig(), reply(status, `{"message":"upstream detail"}`))
		_, err := github.exchange(loginToken)
		require.Error(t, err)

		response, marshalErr := json.Marshal(tokenExchangeError(err))
		require.NoError(t, marshalErr)
		assert.NotContains(t, string(response), err.Error())
		for _, private := range []string{loginToken, testClientSecret, "upstream detail"} {
			assert.NotContains(t, string(response), private)
			assert.NotContains(t, logs.String(), private)
		}
	}
}

func TestGitHubTokenCheck_DisablePAT(t *testing.T) {
	cfg := tokenCheckConfig()
	cfg.DisableGitHubPAT = true
	github := newFakeGitHub(t, cfg, fakeTokenCheck)
	for _, token := range []string{"ghp_fixture", "  github_pat_fixture_1\n"} {
		response, err := github.exchange(token)
		require.ErrorIs(t, err, errPATDisabled)
		require.Nil(t, response)
	}
	require.Zero(t, github.requests.Load())
	response, err := github.exchange(loginToken)
	require.NoError(t, err)
	require.NotNil(t, response)
	require.Equal(t, int32(1), github.checks.Load())
}

func TestPATPolicyOnBothAPIVersions(t *testing.T) {
	cfg := tokenCheckConfig()
	cfg.DisableGitHubPAT = true
	mux := http.NewServeMux()
	api := humago.New(mux, huma.DefaultConfig("Test API", "1.0.0"))
	for _, prefix := range []string{"/v0", "/v0.1"} {
		RegisterGitHubATEndpoint(api, prefix, cfg, auth.NewJWTManager(cfg))
		req := httptest.NewRequest(http.MethodPost, prefix+"/auth/github-at", strings.NewReader(`{"github_token":"github_pat_fixture"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Contains(t, rec.Body.String(), "GitHub OAuth")
		require.NotContains(t, rec.Body.String(), "github_pat_fixture")
	}
}
