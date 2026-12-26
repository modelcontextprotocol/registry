package k8s

import (
	"testing"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

func TestSharedCatalogDeployment(t *testing.T) {
	m := &usageMonitor{grafanaChartMonitor{backupMonitor: backupMonitor{resources: map[string]resource.PropertyMap{}}}}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		provider, err := kubernetes.NewProvider(ctx, "provider", &kubernetes.ProviderArgs{})
		if err != nil {
			return err
		}
		db, err := apiextensions.NewCustomResource(ctx, "db", &apiextensions.CustomResourceArgs{ApiVersion: pulumi.String("postgresql.cnpg.io/v1"), Kind: pulumi.String("Cluster"), Metadata: &metav1.ObjectMetaArgs{Name: pulumi.String("registry-pg")}})
		if err != nil {
			return err
		}
		cluster := &providers.ProviderInfo{Provider: provider, CatalogAccess: &providers.CatalogAccess{Bucket: "test-bucket"}}
		_, err = DeployMCPRegistry(ctx, cluster, "prod", nil, db)
		return err
	}, pulumi.WithMocks("catalog", "prod", m), func(info *pulumi.RunInfo) {
		info.Config = productionScalingConfig("enabled")
		info.Config["mcp-registry:gatewayProductionPhase"] = "standalone"
		info.Config["mcp-registry:enableAICatalog"] = "true"
		info.Config["mcp-registry:sharedAICatalog"] = "true"
		info.Config["mcp-registry:imageTag"] = "1.8.31"
	})
	if err != nil {
		t.Fatal(err)
	}
	const deployment = "kubernetes:apps/v1:Deployment::"
	pub := m.resource(t, deployment+providers.CatalogPublisher)
	if at(pub, "spec", "replicas") != float64(1) || at(pub, "spec", "strategy", "type") != "Recreate" {
		t.Fatal("publisher must run one instance")
	}
	for name, account := range map[string]string{"mcp-registry": providers.CatalogReader, providers.CatalogPublisher: providers.CatalogPublisher} {
		template := at(m.resource(t, deployment+name), "spec", "template")
		if at(template, "metadata", "labels", "app") != name || at(template, "spec", "serviceAccountName") != account {
			t.Fatalf("incorrect %s workload identity or selector", name)
		}
		container := at(template, "spec", "containers").([]any)[0]
		env := map[string]any{}
		for _, v := range at(container, "env").([]any) {
			env[at(v, "name").(string)] = v
		}
		if at(env["MCP_REGISTRY_AI_CATALOG_BUCKET"], "value") != "test-bucket" || at(container, "image") != "ghcr.io/modelcontextprotocol/registry:1.8.31" {
			t.Fatal("wrong catalog bucket or release")
		}
		if name == providers.CatalogPublisher {
			if len(env) != 3 || at(env["PGPASSWORD"], "valueFrom", "secretKeyRef", "name") != "registry-catalog-reader-password" || at(container, "args").([]any)[0] != "-ai-catalog-publisher" || at(container, "readinessProbe", "httpGet", "path") != "/ready" {
				t.Fatal("publisher should only receive the read-only database login and catalog settings")
			}
		}
	}
}
