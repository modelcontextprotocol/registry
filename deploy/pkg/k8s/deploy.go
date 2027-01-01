package k8s

import (
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/k8s/gatewaycanary"
	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
)

// DeployAll orchestrates the complete deployment of the MCP Registry to Kubernetes
func DeployAll(ctx *pulumi.Context, cluster *providers.ProviderInfo, backupStorage *providers.BackupStorageInfo, environment string) (service *corev1.Service, err error) {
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
	service, err = DeployMCPRegistry(ctx, cluster, environment, ingressNginx, pgCluster)
	if err != nil {
		return nil, err
	}

	// Deploy monitoring stack
	err = DeployMonitoringStack(ctx, cluster, environment, ingressNginx, pgCluster)
	if err != nil {
		return nil, err
	}

	gatewayDependencies := append(gatewayCRDs, certificateIssuer)
	// Do not box a nil *helm.Chart into a non-nil pulumi.Resource interface.
	if ingressNginx != nil {
		gatewayDependencies = append(gatewayDependencies, ingressNginx)
	}
	if err := gatewaycanary.Deploy(ctx, cluster.Provider, gatewaycanary.Addresses{Canary: cluster.CanaryAddress, Grafana: cluster.GrafanaAddress}, gatewayDependencies...); err != nil {
		return nil, err
	}
	return service, nil
}
