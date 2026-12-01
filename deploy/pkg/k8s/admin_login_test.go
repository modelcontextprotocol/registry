package k8s //nolint:testpackage // Check stack configuration without deploying.

import (
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func TestAdminLogin(t *testing.T) {
	const account = "registry-admin@mcp-registry-prod.iam.gserviceaccount.com"
	const rules = `[{"email":"` + account + `","email_verified":true}]`
	for _, tc := range []struct{ name, environment, account, audience, claims string }{
		{"prod", "prod", account, "https://registry.modelcontextprotocol.io", rules},
		{"staging", "staging", account, "https://staging.registry.modelcontextprotocol.io", rules},
		{"local default", "local", "", "32555940559.apps.googleusercontent.com", `[{"hd":"modelcontextprotocol.io"}]`},
		{"required in prod", "prod", "", "", ""},
		{"required in staging", "staging", "", "", ""},
		{"user account", "prod", "someone@modelcontextprotocol.io", "", ""},
		{"no account name", "prod", "@mcp-registry-prod.iam.gserviceaccount.com", "", ""},
		{"other suffix", "prod", account + ".example.com", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				audience, claims, err := adminLogin(config.New(ctx, "mcp-registry"), tc.environment)
				if (err != nil) != (tc.audience == "") || audience != tc.audience || claims != tc.claims {
					t.Errorf("adminLogin() = %q, %q, %v", audience, claims, err)
				}
				return nil
			}, pulumi.WithMocks("admin-login-test", "staging", ownershipMonitor{t}), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{"mcp-registry:adminServiceAccount": tc.account}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
