package k8s

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

var serviceAccountEmail = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam\.gserviceaccount\.com$`)

// registryURL is the public address of an environment. Tokens exchanged with
// that environment must be issued for it.
func registryURL(environment string) string {
	if environment == "prod" {
		return "https://registry.modelcontextprotocol.io"
	}
	return "https://" + environment + ".registry.modelcontextprotocol.io"
}

// adminLogin returns the audience and claim rules for admin sign-in. Admins
// request a token for mcp-registry:adminServiceAccount, and IAM, including
// inherited grants, decides who can. Hosted stacks must set it.
func adminLogin(conf *config.Config, environment string) (audience, claims string, err error) {
	account := conf.Get("adminServiceAccount")
	if account == "" && environment == "local" {
		return "32555940559.apps.googleusercontent.com", `[{"hd":"modelcontextprotocol.io"}]`, nil
	}
	if !serviceAccountEmail.MatchString(account) {
		return "", "", fmt.Errorf("mcp-registry:adminServiceAccount must be a service account email, got %q", account)
	}
	rules, err := json.Marshal([]map[string]any{{"email": account, "email_verified": true}})
	return registryURL(environment), string(rules), err
}
