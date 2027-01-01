package k8s //nolint:testpackage // Check the rendered application and autoscaler together.

import (
	"testing"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

func TestCompactStagingRollout(t *testing.T) {
	t.Setenv("REGISTRY_STAGING_IMAGE", "")
	m := &usageMonitor{grafanaChartMonitor{backupMonitor: backupMonitor{resources: map[string]resource.PropertyMap{}}}}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		if err := ValidateCapacityConfig(ctx); err != nil {
			return err
		}
		provider, err := kubernetes.NewProvider(ctx, "provider", &kubernetes.ProviderArgs{})
		if err != nil {
			return err
		}
		db, err := apiextensions.NewCustomResource(ctx, "db", &apiextensions.CustomResourceArgs{
			ApiVersion: pulumi.String("postgresql.cnpg.io/v1"), Kind: pulumi.String("Cluster"),
			Metadata: &metav1.ObjectMetaArgs{Name: pulumi.String("registry-pg")},
		})
		if err != nil {
			return err
		}
		_, err = DeployMCPRegistry(ctx, &providers.ProviderInfo{Provider: provider}, "staging", nil, db)
		return err
	}, pulumi.WithMocks("rollout", "staging", m), func(info *pulumi.RunInfo) {
		info.Config = map[string]string{"gcp:project": "mcp-registry-staging"}
		for key, value := range map[string]string{
			"environment": "staging", "provider": "gcp", "coordinatedCapacity": "true", "isolatedDatabase": "true",
			"burstAutoscaling": "true", "stagingIdleCapacity": "true", "stagingSmallCapacity": "enabled",
			"gatewayStagingStandalone": "true", "gatewayStagingCompact": "true", "gatewayStagingPublicIP": "192.0.2.1",
			"nodeMachineType": "e2-standard-2", "nodeMinCount": "2", "nodeMaxCount": "2",
			"registryCPURequest": "100m", "postgresCPURequest": "250m", "postgresCPULimit": "3",
			"githubClientId": "fixture", "githubClientSecret": "fixture", "jwtPrivateKey": "fixture",
		} {
			info.Config["mcp-registry:"+key] = value
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	app := m.resource(t, "kubernetes:apps/v1:Deployment::mcp-registry")["spec"]
	hpa := m.resource(t, "kubernetes:autoscaling/v2:HorizontalPodAutoscaler::mcp-registry-capacity")["spec"]
	if at(app, "replicas") != float64(1) || at(hpa, "minReplicas") != float64(1) || at(hpa, "maxReplicas") != float64(1) {
		t.Fatal("compact staging must keep one steady-state replica")
	}
	rolling := at(app, "strategy", "rollingUpdate")
	if at(rolling, "maxSurge") != float64(1) || at(rolling, "maxUnavailable") != float64(0) || at(app, "minReadySeconds") != float64(10) {
		t.Fatal("keep the serving replica until its replacement has been ready for ten seconds")
	}
}
