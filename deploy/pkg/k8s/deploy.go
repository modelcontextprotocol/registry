package k8s

import (
	"fmt"
	"os/exec"

	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/k8s/gatewaycanary"
	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
)

// DeployAll orchestrates the complete deployment of the MCP Registry to Kubernetes
func DeployAll(ctx *pulumi.Context, cluster *providers.ProviderInfo, backupStorage *providers.BackupStorageInfo, environment string) (*corev1.Service, error) {
	gatewayCRDs, err := gatewaycanary.DeployCRDs(ctx, cluster.Provider)
	if err != nil {
		return nil, err
	}
	// Setup cert-manager after the Gateway API definitions exist.
	certificateIssuer, err := SetupCertManager(ctx, cluster, gatewayCRDs)
	if err != nil {
		return nil, err
	}

	// Setup ingress controller
	ingressNginx, err := SetupIngressController(ctx, cluster, environment)
	if err != nil {
		return nil, err
	}

	// Deploy PostgreSQL databases
	pgCluster, err := DeployPostgresDatabases(ctx, cluster, environment)
	if err != nil {
		return nil, err
	}

	// Preserve backup credentials and deploy the production archive CronJob
	err = DeployBackups(ctx, cluster, environment, backupStorage)
	if err != nil {
		return nil, err
	}

	// Deploy MCP Registry
	registry, err := DeployMCPRegistry(ctx, cluster, environment, ingressNginx, pgCluster)
	if err != nil {
		return nil, err
	}

	// Deploy monitoring stack
	err = DeployMonitoringStack(ctx, cluster, environment, ingressNginx, pgCluster)
	if err != nil {
		return nil, err
	}

	gatewayDependencies := append(gatewayCRDs, certificateIssuer)
	inputs := gatewaycanary.DeploymentInputs{Canary: cluster.CanaryAddress, Grafana: cluster.GrafanaAddress}
	if gatewaycanary.Standalone(ctx) {
		inputs.ApplicationReady = applicationReady(ctx, registry.Deployment, environment)
	}
	// Do not box a nil *helm.Chart into a non-nil pulumi.Resource interface.
	if ingressNginx != nil {
		gatewayDependencies = append(gatewayDependencies, ingressNginx)
	}
	if err := gatewaycanary.Deploy(ctx, cluster.Provider, inputs, gatewayDependencies...); err != nil {
		return nil, err
	}
	return registry.Service, nil
}

// The registry Deployment already depends on the catalog publisher. Wait for
// both to release draining pods before Gateway Fabric can start replacements.
// Return the same dependency in preview so the saved plan stays valid.
func applicationReady(ctx *pulumi.Context, deployment pulumi.Resource, environment string) pulumi.ResourceArrayOutput {
	return deployment.URN().ApplyT(func(pulumi.URN) ([]pulumi.Resource, error) {
		if !ctx.DryRun() {
			check := exec.CommandContext(ctx.Context(), "python3", "scripts/rollout_guard.py", environment)
			if err := check.Run(); err != nil {
				return nil, fmt.Errorf("application rollout guard failed before gateway update: %w", err)
			}
		}
		return []pulumi.Resource{deployment}, nil
	}).(pulumi.ResourceArrayOutput)
}
