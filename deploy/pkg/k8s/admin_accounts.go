package k8s

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

const workspaceDomain = "modelcontextprotocol.io"

// The registry compares addresses exactly, so only lowercase ones are accepted.
var adminAccount = regexp.MustCompile(`^[a-z0-9][a-z0-9._'-]*@` + regexp.QuoteMeta(workspaceDomain) + `$`)

// adminClaims returns the OIDC claim rules for admin sign-in, using the
// accounts in mcp-registry:adminAccounts. Hosted stacks must set it.
func adminClaims(conf *config.Config, environment string) (string, error) {
	rule := map[string]any{"hd": workspaceDomain}
	if configured := conf.Get("adminAccounts"); configured != "" {
		accounts := strings.Split(configured, ",")
		for i, account := range accounts {
			accounts[i] = strings.TrimSpace(account)
			if !adminAccount.MatchString(accounts[i]) {
				return "", fmt.Errorf("mcp-registry:adminAccounts: %q is not a lowercase %s address", accounts[i], workspaceDomain)
			}
		}
		rule["email"] = accounts
		rule["email_verified"] = true
	} else if environment != "local" {
		return "", errors.New("mcp-registry:adminAccounts is required")
	}
	claims, err := json.Marshal([]map[string]any{rule})
	return string(claims), err
}
