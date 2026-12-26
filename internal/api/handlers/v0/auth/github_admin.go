package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	v0 "github.com/modelcontextprotocol/registry/internal/api/handlers/v0"
	"github.com/modelcontextprotocol/registry/internal/auth"
	"github.com/modelcontextprotocol/registry/internal/config"
)

const (
	githubAdminTimeout     = 10 * time.Second
	maxGitHubAdminResponse = 1 << 20

	githubAdminRevokeAttempts = 3
	githubAdminRevokeDelay    = 200 * time.Millisecond
)

var (
	// GitHub allows underscores in team slugs and in managed users' logins.
	githubPathName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

	// The sign-in script listens on one of these ports on the admin's own
	// computer. GitHub Apps need each callback URL to be registered exactly, so
	// these match tools/admin/github-login.py and the app's settings.
	githubAdminRedirect = regexp.MustCompile(`^http://127\.0\.0\.1:4782[1-3]/callback$`)

	errGitHubUnavailable = errors.New("GitHub is unavailable")
)

// GitHubAdminTokenExchangeInput is the result of GitHub's web application flow
// with PKCE.
type GitHubAdminTokenExchangeInput struct {
	Body struct {
		Code         string `json:"code" doc:"Authorization code from GitHub" required:"true" minLength:"1" maxLength:"256"`
		CodeVerifier string `json:"code_verifier" doc:"PKCE code verifier" required:"true" minLength:"43" maxLength:"128"`
		RedirectURI  string `json:"redirect_uri" doc:"Loopback redirect URI that received the code" required:"true" maxLength:"64"`
	}
}

// GitHubAdminHandler signs in registry admins: members of a GitHub team. It
// takes an authorization code for its own GitHub app and exchanges it itself.
// It never accepts a GitHub token, so tokens from publishing, the device flow
// or any other app can't be used to become an admin.
type GitHubAdminHandler struct {
	config     *config.Config
	jwtManager *auth.JWTManager
	client     *http.Client
	apiURL     string
	webURL     string
	org, team  string
}

// NewGitHubAdminHandler creates a handler for the team in GitHubAdminTeam.
func NewGitHubAdminHandler(cfg *config.Config, manager *auth.JWTManager) (*GitHubAdminHandler, error) {
	org, team, _ := strings.Cut(cfg.GitHubAdminTeam, "/")
	if !githubPathName.MatchString(org) || !githubPathName.MatchString(team) {
		return nil, fmt.Errorf("GitHub admin team must be in the form org/team, got %q", cfg.GitHubAdminTeam)
	}
	if cfg.GitHubAdminClientID == "" || cfg.GitHubAdminClientSecret == "" {
		return nil, errors.New("GitHub admin sign-in needs its own client ID and secret")
	}
	if cfg.GitHubAdminClientID == cfg.GithubClientID {
		return nil, errors.New("GitHub admin sign-in must not use the GitHub app for publishing")
	}
	return &GitHubAdminHandler{
		config:     cfg,
		jwtManager: manager,
		client: &http.Client{
			Timeout: githubAdminTimeout,
			// A redirect could send the app's secret or the user's token elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		apiURL: "https://api.github.com",
		webURL: "https://github.com",
		org:    org,
		team:   team,
	}, nil
}

// SetBaseURL sets the base URL for GitHub and its API (used for testing)
func (h *GitHubAdminHandler) SetBaseURL(baseURL string) {
	h.apiURL, h.webURL = baseURL, baseURL
}

// RegisterGitHubAdminEndpoint registers admin sign-in if a team is configured.
func RegisterGitHubAdminEndpoint(api huma.API, pathPrefix string, cfg *config.Config, manager *auth.JWTManager) {
	if cfg.GitHubAdminTeam == "" {
		return
	}
	handler, err := NewGitHubAdminHandler(cfg, manager)
	if err != nil {
		panic(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "exchange-github-admin-token" + strings.ReplaceAll(pathPrefix, "/", "-"),
		Method:      http.MethodPost,
		Path:        pathPrefix + "/auth/github-admin",
		Summary:     "Exchange GitHub authorization code for admin Registry JWT",
		Description: "Exchange an authorization code and PKCE verifier from this registry's GitHub admin app for a short-lived admin Registry JWT. Only for registry admins.",
		Tags:        []string{tagAuth},
	}, func(ctx context.Context, input *GitHubAdminTokenExchangeInput) (*v0.Response[auth.TokenResponse], error) {
		response, err := handler.ExchangeCode(ctx, input.Body.Code, input.Body.CodeVerifier, input.Body.RedirectURI)
		if err != nil {
			// As in tokenExchangeError, the details are only logged.
			log.Printf("github-admin token exchange failed: %v", err)
			if errors.Is(err, errGitHubUnavailable) {
				return nil, huma.Error503ServiceUnavailable("GitHub is unavailable, try again later")
			}
			return nil, huma.Error401Unauthorized("Token exchange failed")
		}
		return &v0.Response[auth.TokenResponse]{Body: *response}, nil
	})
}

// ExchangeCode exchanges an authorization code for an admin Registry JWT. It
// fails unless GitHub accepts the code and confirms the user's team membership.
func (h *GitHubAdminHandler) ExchangeCode(ctx context.Context, code, verifier, redirectURI string) (*auth.TokenResponse, error) {
	if !githubAdminRedirect.MatchString(redirectURI) {
		return nil, errors.New("the redirect URI is not a loopback callback")
	}
	if len(verifier) < 43 {
		return nil, errors.New("a PKCE code verifier is required")
	}
	// Once GitHub has accepted the code, finish even if the caller goes away, so
	// that any token received is revoked.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*githubAdminTimeout)
	defer cancel()
	githubToken, err := h.exchangeCode(ctx, code, verifier, redirectURI)
	if githubToken != "" {
		// The token is only needed for the checks below.
		defer h.revoke(ctx, githubToken)
	}
	if err != nil {
		return nil, err
	}

	login, err := h.currentUser(ctx, githubToken)
	if err != nil {
		return nil, err
	}
	if err := h.checkTeamMember(ctx, githubToken, login); err != nil {
		return nil, err
	}

	response, err := h.jwtManager.GenerateTokenResponse(ctx, auth.JWTClaims{
		AuthMethod:        auth.MethodGitHubAdmin,
		AuthMethodSubject: login,
		Permissions: []auth.Permission{
			{Action: auth.PermissionActionPublish, ResourcePattern: "*"},
			{Action: auth.PermissionActionEdit, ResourcePattern: "*"},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to generate JWT token: %w", err)
	}
	log.Printf("admin sign-in: issued a token to GitHub user %q", login)
	return response, nil
}

// exchangeCode gets the user's token. GitHub only accepts a code that it issued
// to the admin app. If the sign-in started with a PKCE challenge, as it does in
// github-login.py, GitHub also needs the matching verifier. The result can hold
// a token to revoke even if there is an error.
func (h *GitHubAdminHandler) exchangeCode(ctx context.Context, code, verifier, redirectURI string) (string, error) {
	form := url.Values{
		"client_id":     {h.config.GitHubAdminClientID},
		"client_secret": {h.config.GitHubAdminClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.webURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Without this, GitHub's reply isn't JSON.
	req.Header.Set("Accept", "application/json")
	// GitHub reports most errors with status 200 and an error field.
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := h.do(req, &token); err != nil {
		return "", fmt.Errorf("failed to exchange the authorization code: %w", err)
	}
	if token.Error != "" || token.AccessToken == "" {
		return token.AccessToken, fmt.Errorf("GitHub refused the authorization code: %q", token.Error)
	}
	return token.AccessToken, nil
}

// revoke deletes the user's authorization of the app, with all its tokens, so
// that GitHub asks for consent again at the next sign-in.
func (h *GitHubAdminHandler) revoke(ctx context.Context, githubToken string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubAdminTimeout)
	defer cancel()
	var err error
	for attempt := range githubAdminRevokeAttempts {
		if attempt > 0 {
			time.Sleep(githubAdminRevokeDelay)
		}
		if err = h.deleteGrant(ctx, githubToken); err == nil {
			return
		}
	}
	log.Printf("admin sign-in: failed to revoke the GitHub authorization: %v", err)
}

func (h *GitHubAdminHandler) deleteGrant(ctx context.Context, githubToken string) error {
	body, err := json.Marshal(map[string]string{"access_token": githubToken})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		h.apiURL+"/applications/"+url.PathEscape(h.config.GitHubAdminClientID)+"/grant", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(h.config.GitHubAdminClientID, h.config.GitHubAdminClientSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func (h *GitHubAdminHandler) currentUser(ctx context.Context, githubToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.apiURL+"/user", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+githubToken)
	var user GitHubUserOrOrg
	if err := h.do(req, &user); err != nil {
		return "", fmt.Errorf("failed to get the GitHub user: %w", err)
	}
	if !githubPathName.MatchString(user.Login) {
		return "", errors.New("the GitHub token has no valid user")
	}
	return user.Login, nil
}

// checkTeamMember asks GitHub, as the user, whether they are an active member.
// GitHub also counts members of child teams.
func (h *GitHubAdminHandler) checkTeamMember(ctx context.Context, githubToken, login string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/orgs/%s/teams/%s/memberships/%s", h.apiURL, h.org, h.team, login), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+githubToken)

	var membership struct {
		State string `json:"state"`
	}
	if err := h.do(req, &membership); err != nil {
		return fmt.Errorf("failed to confirm that GitHub user %q is in the admin team: %w", login, err)
	}
	if membership.State != githubMembershipStateActive {
		return fmt.Errorf("GitHub user %q is not an active member of the admin team", login)
	}
	return nil
}

func (h *GitHubAdminHandler) do(req *http.Request, result any) error {
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errGitHubUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")) {
		return fmt.Errorf("%w: status %d", errGitHubUnavailable, resp.StatusCode)
	}
	// The body can describe the token, so only the status is reported.
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub API status %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxGitHubAdminResponse)).Decode(result)
}
