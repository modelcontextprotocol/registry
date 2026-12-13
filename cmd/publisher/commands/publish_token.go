package commands

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/registry/cmd/publisher/auth"
)

// Expiry is a local scheduling hint only. The registry still authenticates
// every request. Leave opaque tokens from other registries alone.
func tokenExpired(raw string) bool {
	var claims jwt.RegisteredClaims
	_, _, err := jwt.NewParser().ParseUnverified(raw, &claims)
	return err == nil && claims.ExpiresAt != nil && !time.Now().Before(claims.ExpiresAt.Time)
}

func publishToken(ctx context.Context, saved map[string]string, registry string) (string, error) {
	token := saved["token"]
	if token == "" {
		return "", notAuthenticatedError()
	}
	if !tokenExpired(token) {
		return token, nil
	}

	// Never mint a runner credential for an arbitrary URL from a saved file.
	if saved["method"] != MethodGitHubOIDC || !canRenewOIDC(registry) {
		return "", fmt.Errorf("registry token expired. Run 'mcp-publisher login' again immediately before publishing")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fresh, err := auth.NewGitHubOIDCProvider(registry).GetToken(ctx)
	if err != nil || fresh == "" || tokenExpired(fresh) {
		// Provider errors can contain response bodies and runner URLs.
		return "", fmt.Errorf("could not renew registry token. Run 'mcp-publisher login github-oidc' again with id-token: write")
	}
	saved["token"] = fresh
	return fresh, nil
}

func canRenewOIDC(registry string) bool {
	if registry != DefaultRegistryURL && registry != "https://staging.registry.modelcontextprotocol.io" {
		return false
	}
	u, err := url.Parse(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"))
	return os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") != "" &&
		err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" && strings.HasSuffix(u.Hostname(), ".actions.githubusercontent.com")
}
