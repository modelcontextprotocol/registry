package k8s //nolint:testpackage // Check stack configuration without deploying.

import (
	"reflect"
	"sync"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// adminSecretMonitor records each Secret, and names those that have no name as
// Pulumi does.
type adminSecretMonitor struct {
	ownershipMonitor
	mu      sync.Mutex
	secrets map[string]resource.PropertyMap
}

func (m *adminSecretMonitor) NewResource(a pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if a.TypeToken == "kubernetes:core/v1:Secret" {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.secrets[a.Name] = a.Inputs.Copy()
		metadata := a.Inputs["metadata"].ObjectValue()
		if _, fixed := metadata["name"]; !fixed {
			metadata = metadata.Copy()
			metadata["name"] = resource.NewStringProperty(a.Name + "-1a2b3c4d")
			a.Inputs = a.Inputs.Copy()
			a.Inputs["metadata"] = resource.NewObjectProperty(metadata)
		}
	}
	return m.ownershipMonitor.NewResource(a)
}

func TestAdminLogin(t *testing.T) {
	for _, tc := range []struct {
		name, environment, clientID, imageTag string
		google, wantErr, plaintext            bool
		secret                                string
	}{
		{"off in prod", "prod", "", "1.8.21", true, false, false, " test "},
		{"off in staging", "staging", "", "", true, false, false, " test "},
		{"on in staging", "staging", "admin-app", "", false, false, false, " test "},
		{"on in prod", "prod", "admin-app", "1.8.22", false, false, false, " test "},
		{"prod release is too old", "prod", "admin-app", "1.8.21", false, true, false, " test "},
		{"prod release is not a version", "prod", "admin-app", "main", false, true, false, " test "},
		{"app for publishing", "staging", "publish-app", "", false, true, false, " test "},
		{"unencrypted secret", "staging", "admin-app", "", false, true, true, " test "},
		{"blank secret", "staging", "admin-app", "", false, true, false, " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			monitor := &adminSecretMonitor{ownershipMonitor: ownershipMonitor{t}, secrets: map[string]resource.PropertyMap{}}
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				provider, err := kubernetes.NewProvider(ctx, "provider", &kubernetes.ProviderArgs{})
				if err != nil {
					return err
				}
				google, env, err := adminLogin(ctx, provider, tc.environment)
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
				wantTeam, wantEnv := any(nil), 0
				if !tc.google {
					wantTeam, wantEnv = pulumi.String(githubAdminTeam), 3
				}
				if google != tc.google || values["MCP_REGISTRY_GITHUB_ADMIN_TEAM"] != wantTeam || len(env) != wantEnv {
					t.Errorf("unexpected settings: google %v, %v", google, values)
				}
				if tc.google {
					return nil
				}
				ref := env[2].(*corev1.EnvVarArgs).ValueFrom.(*corev1.EnvVarSourceArgs).SecretKeyRef.(*corev1.SecretKeySelectorArgs)
				if ref.Key != pulumi.String(githubAdminSecretKey) {
					t.Errorf("unexpected key: %v", ref.Key)
				}
				ref.Name.(pulumi.StringPtrOutput).ApplyT(func(name *string) error {
					if name == nil || *name != "mcp-registry-github-admin-1a2b3c4d" {
						t.Errorf("the registry doesn't use the admin Secret: %v", name)
					}
					return nil
				})
				return nil
			}, pulumi.WithMocks("admin-login-test", "staging", monitor), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{
					"mcp-registry:githubClientId": "publish-app", "mcp-registry:githubAdminClientId": tc.clientID,
					githubAdminSecretConfig: tc.secret, "mcp-registry:imageTag": tc.imageTag,
				}
				if !tc.plaintext {
					info.ConfigSecretKeys = []string{githubAdminSecretConfig}
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			secret, created := monitor.secrets["mcp-registry-github-admin"]
			if want := !tc.google && !tc.wantErr; created != want || len(monitor.secrets) > 1 {
				t.Errorf("unexpected Secrets: %d", len(monitor.secrets))
			}
			if !created {
				return
			}
			// With a fixed name, changing the Secret would replace the Deployment.
			if _, fixed := secret["metadata"].ObjectValue()["name"]; fixed {
				t.Error("the admin Secret has a fixed name")
			}
			if data := plain(secret["stringData"]); !reflect.DeepEqual(data, map[string]any{githubAdminSecretKey: "test"}) {
				t.Error("unexpected Secret data")
			}
		})
	}
}
