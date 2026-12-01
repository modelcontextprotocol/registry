package k8s //nolint:testpackage // Check stack configuration without deploying.

import (
	"testing"

	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func TestAdminLogin(t *testing.T) {
	for _, tc := range []struct {
		name, environment, clientID, imageTag string
		google, wantErr                       bool
	}{
		{"off in prod", "prod", "", "1.8.21", true, false},
		{"off in staging", "staging", "", "", true, false},
		{"on in staging", "staging", "admin-app", "", false, false},
		{"on in prod", "prod", "admin-app", "1.8.22", false, false},
		{"prod release is too old", "prod", "admin-app", "1.8.21", false, true},
		{"prod release is not a version", "prod", "admin-app", "main", false, true},
		{"app for publishing", "staging", "publish-app", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				secrets := pulumi.StringMap{}
				google, env, err := adminLogin(config.New(ctx, "mcp-registry"), tc.environment, secrets, pulumi.String("secrets").ToStringPtrOutput())
				if (err != nil) != tc.wantErr {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.wantErr {
					return nil
				}
				values := map[string]any{}
				for _, v := range env {
					if e := v.(*corev1.EnvVarArgs); e.Value != nil {
						values[string(e.Name.(pulumi.String))] = e.Value
					}
				}
				wantTeam, wantEnv, wantSecrets := any(nil), 0, 0
				if !tc.google {
					wantTeam, wantEnv, wantSecrets = pulumi.String(githubAdminTeam), 3, 1
				}
				if google != tc.google || values["MCP_REGISTRY_GITHUB_ADMIN_TEAM"] != wantTeam || len(env) != wantEnv || len(secrets) != wantSecrets {
					t.Errorf("unexpected settings: google %v, %v, %d secrets", google, values, len(secrets))
				}
				return nil
			}, pulumi.WithMocks("admin-login-test", "staging", ownershipMonitor{t}), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{
					"mcp-registry:githubClientId": "publish-app", "mcp-registry:githubAdminClientId": tc.clientID,
					"mcp-registry:githubAdminClientSecret": "test", "mcp-registry:imageTag": tc.imageTag,
				}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
