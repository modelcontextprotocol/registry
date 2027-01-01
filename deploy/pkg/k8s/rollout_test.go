package k8s

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/k8s/gatewaycanary"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	appsv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

type rolloutMonitor struct {
	backupMonitor
	namespace, proxy atomic.Bool
}

func (m *rolloutMonitor) NewResource(a pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if a.TypeToken == "kubernetes:core/v1:Namespace" && a.Inputs["metadata"].ObjectValue()["name"].StringValue() == gatewaycanary.Namespace {
		for _, dep := range a.RegisterRPC.GetDependencies() {
			if strings.HasSuffix(dep, "kubernetes:apps/v1:Deployment::mcp-registry") {
				m.namespace.Store(true)
			}
		}
	}
	if a.TypeToken == "kubernetes:gateway.nginx.org/v1alpha2:NginxProxy" {
		m.proxy.Store(true)
	}
	return a.Name, a.Inputs, nil
}

func TestGatewayWaitsForApplication(t *testing.T) {
	for _, mode := range []string{"preview", "ready", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.Mkdir("scripts", 0700); err != nil {
				t.Fatal(err)
			}
			script := "import sys\nopen('checked','w').close()\nsys.exit(0 if sys.argv[1] == 'staging' else 1)"
			if mode == "blocked" {
				script = "open('checked','w').close()\nraise SystemExit(1)"
			}
			if err := os.WriteFile("scripts/rollout_guard.py", []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			m := &rolloutMonitor{}
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				provider, err := kubernetes.NewProvider(ctx, "test", &kubernetes.ProviderArgs{})
				if err != nil {
					return err
				}
				app, err := appsv1.NewDeployment(ctx, "mcp-registry", &appsv1.DeploymentArgs{Spec: &appsv1.DeploymentSpecArgs{}}, pulumi.Provider(provider))
				if err != nil {
					return err
				}
				return gatewaycanary.Deploy(ctx, provider, gatewaycanary.DeploymentInputs{
					Canary: pulumi.String("").ToStringOutput(), ApplicationReady: applicationReady(ctx, app, "staging"),
				})
			}, pulumi.WithMocks("registry", "staging", m), func(i *pulumi.RunInfo) {
				i.DryRun = mode == "preview"
				i.Config = map[string]string{
					"gcp:project": "mcp-registry-staging", "mcp-registry:provider": "gcp",
					"mcp-registry:environment": "staging", "mcp-registry:gatewayStagingStandalone": "true",
					"mcp-registry:gatewayStagingPublicIP": "192.0.2.1",
				}
			})
			_, checked := os.Stat("checked")
			if (checked == nil) != (mode != "preview") || (err != nil) != (mode == "blocked") ||
				m.namespace.Load() != (mode != "blocked") || m.proxy.Load() != (mode != "blocked") {
				t.Fatalf("check=%v dependency=%t proxy=%t err=%v", checked, m.namespace.Load(), m.proxy.Load(), err)
			}
		})
	}
}
