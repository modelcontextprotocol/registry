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
)

var (
	// GitHub allows underscores in team slugs and in managed users' logins.
	githubPathName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

	errGitHubUnavailable = errors.New("GitHub is unavailable")
)

// GitHubAdminHandler signs in registry admins: members of a GitHub team. It
// uses its own GitHub app, not the one for publishing. Anyone can point the
// publisher CLI at another registry, which then receives the user's token, so a
// publishing token must never be enough to become an admin.
type GitHubAdminHandler struct {
	config     *config.Config
	jwtManager *auth.JWTManager
	client     *http.Client
	baseURL    string
	org, team  string
}

// NewGitHubAdminHandler creates a handler for the team in GitHubAdminTeam.
func NewGitHubAdminHandler(cfg *config.Config) (*GitHubAdminHandler, error) {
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
		jwtManager: auth.NewJWTManager(cfg),
		client:     &http.Client{Timeout: githubAdminTimeout},
		baseURL:    "https://api.github.com",
		org:        org,
		team:       team,
	}, nil
}

// SetBaseURL sets the base URL for the GitHub API (used for testing)
func (h *GitHubAdminHandler) SetBaseURL(baseURL string) {
	h.baseURL = baseURL
}

// RegisterGitHubAdminEndpoint registers admin sign-in if a team is configured.
func RegisterGitHubAdminEndpoint(api huma.API, pathPrefix string, cfg *config.Config) {
	if cfg.GitHubAdminTeam == "" {
		return
	}
	handler, err := NewGitHubAdminHandler(cfg)
	if err != nil {
		panic(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "exchange-github-admin-token" + strings.ReplaceAll(pathPrefix, "/", "-"),
		Method:      http.MethodPost,
		Path:        pathPrefix + "/auth/github-admin",
		Summary:     "Exchange GitHub access token for admin Registry JWT",
		Description: "Exchange an access token from this registry's GitHub admin app for a short-lived admin Registry JWT. Only for registry admins.",
		Tags:        []string{tagAuth},
	}, func(ctx context.Context, input *GitHubTokenExchangeInput) (*v0.Response[auth.TokenResponse], error) {
		response, err := handler.ExchangeToken(ctx, input.Body.GitHubToken)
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

// ExchangeToken exchanges a GitHub token for an admin Registry JWT. It fails
// unless GitHub confirms the user, their team membership and the token's app.
func (h *GitHubAdminHandler) ExchangeToken(ctx context.Context, githubToken string) (*auth.TokenResponse, error) {
	// The first two calls use the caller's token. The app check comes last, so
	// that only team members can use up the app's own rate limit.
	login, err := h.currentUser(ctx, githubToken)
	if err != nil {
		return nil, err
	}
	if err := h.checkTeamMember(ctx, githubToken, login); err != nil {
		return nil, err
	}
	if err := h.checkTokenApp(ctx, githubToken, login); err != nil {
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

func (h *GitHubAdminHandler) currentUser(ctx context.Context, githubToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+"/user", nil)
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

// checkTokenApp only accepts tokens that the admin app issued to this user, so
// a token that the user gave to any other app can't be used here.
func (h *GitHubAdminHandler) checkTokenApp(ctx context.Context, githubToken, login string) error {
	body, err := json.Marshal(map[string]string{"access_token": githubToken})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.baseURL+"/applications/"+url.PathEscape(h.config.GitHubAdminClientID)+"/token", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(h.config.GitHubAdminClientID, h.config.GitHubAdminClientSecret)
	req.Header.Set("Content-Type", "application/json")

	var token struct {
		App struct {
			ClientID string `json:"client_id"`
		} `json:"app"`
		User GitHubUserOrOrg `json:"user"`
	}
	if err := h.do(req, &token); err != nil {
		return fmt.Errorf("failed to confirm the app of GitHub user %q's token: %w", login, err)
	}
	if token.App.ClientID != h.config.GitHubAdminClientID || token.User.Login != login {
		return fmt.Errorf("GitHub user %q's token is not from the admin app", login)
	}
	return nil
}

// checkTeamMember asks GitHub, as the user, whether they are an active member.
// GitHub also counts members of child teams.
func (h *GitHubAdminHandler) checkTeamMember(ctx context.Context, githubToken, login string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/orgs/%s/teams/%s/memberships/%s", h.baseURL, h.org, h.team, login), nil)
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
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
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
