package k8s //nolint:testpackage // Check stack configuration without deploying.

import (
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func TestAdminClaims(t *testing.T) {
	for _, tc := range []struct {
		name, environment, accounts, want string
		wantErr                           bool
	}{
		{"accounts", "prod", "a@modelcontextprotocol.io, b@modelcontextprotocol.io",
			`[{"email":["a@modelcontextprotocol.io","b@modelcontextprotocol.io"],"email_verified":true,"hd":"modelcontextprotocol.io"}]`, false},
		{"local default", "local", "", `[{"hd":"modelcontextprotocol.io"}]`, false},
		{"required in prod", "prod", "", "", true},
		{"required in staging", "staging", "", "", true},
		{"other domain", "prod", "a@example.com", "", true},
		{"no account name", "prod", "@modelcontextprotocol.io", "", true},
		{"uppercase", "prod", "A@modelcontextprotocol.io", "", true},
		{"wildcard", "prod", "*@modelcontextprotocol.io", "", true},
		{"inner space", "prod", "a @modelcontextprotocol.io", "", true},
		{"trailing comma", "prod", "a@modelcontextprotocol.io,", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				got, err := adminClaims(config.New(ctx, "mcp-registry"), tc.environment)
				if (err != nil) != tc.wantErr || got != tc.want {
					t.Errorf("adminClaims() = %q, %v", got, err)
				}
				return nil
			}, pulumi.WithMocks("admin-accounts-test", "staging", ownershipMonitor{t}), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{"mcp-registry:adminAccounts": tc.accounts}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
