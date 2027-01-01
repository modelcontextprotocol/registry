package k8s

import (
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	v1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/helm/v3"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/k8s/gatewaycanary"
	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
)

// SetupCertManager sets up cert-manager for TLS certificates
func SetupCertManager(ctx *pulumi.Context, cluster *providers.ProviderInfo, gatewayCRDs []pulumi.Resource) (*apiextensions.CustomResource, error) {
	// Create namespace for cert-manager
	certManagerNamespace, err := v1.NewNamespace(ctx, "cert-manager", &v1.NamespaceArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name: pulumi.String("cert-manager"),
		},
	}, pulumi.Provider(cluster.Provider))
	if err != nil {
		return nil, err
	}

	values := pulumi.Map{
		"installCRDs": pulumi.Bool(true),
		"ingressShim": pulumi.Map{"defaultIssuerName": pulumi.String("letsencrypt-prod"), "defaultIssuerKind": pulumi.String("ClusterIssuer")},
	}
	if gatewaycanary.NativeCertificates(ctx) {
		// Use the supported flag without introducing a Helm ConfigMap output reference.
		values["extraArgs"] = pulumi.StringArray{pulumi.String("--enable-gateway-api")}
	}
	// Install cert-manager for TLS certificates
	certManager, err := helm.NewChart(ctx, "cert-manager", helm.ChartArgs{
		Chart:   pulumi.String("cert-manager"),
		Version: pulumi.String("v1.18.2"),
		FetchArgs: helm.FetchArgs{
			Repo: pulumi.String("https://charts.jetstack.io"),
		},
		Namespace: certManagerNamespace.Metadata.Name().Elem(),
		Values:    values,
	}, pulumi.Provider(cluster.Provider), pulumi.DependsOn(gatewayCRDs))
	if err != nil {
		return nil, err
	}

	http01 := pulumi.Map{"ingress": pulumi.Map{"ingressClassName": pulumi.String("nginx")}}
	if gatewaycanary.NativeCertificates(ctx) {
		http01 = pulumi.Map{"gatewayHTTPRoute": pulumi.Map{"parentRefs": pulumi.Array{pulumi.Any(gatewaycanary.ACMEParent())}}}
	}
	solvers := pulumi.Array{pulumi.Map{"http01": http01}}
	if solver := gatewaycanary.GrafanaSolver(ctx); solver != nil {
		solvers = append(solvers, pulumi.Any(solver))
	}
	issuer, err := apiextensions.NewCustomResource(ctx, "letsencrypt-prod", &apiextensions.CustomResourceArgs{
		ApiVersion: pulumi.String("cert-manager.io/v1"),
		Kind:       pulumi.String("ClusterIssuer"),
		Metadata: &metav1.ObjectMetaArgs{
			Name: pulumi.String("letsencrypt-prod"),
		},
		OtherFields: kubernetes.UntypedArgs{
			"spec": pulumi.Map{
				"acme": pulumi.Map{
					"server": pulumi.String("https://acme-v02.api.letsencrypt.org/directory"),
					"email":  pulumi.String("admin@modelcontextprotocol.io"),
					"privateKeySecretRef": pulumi.Map{
						"name": pulumi.String("letsencrypt-prod-key"),
					},
					"solvers": solvers,
				},
			},
		},
	}, pulumi.Provider(cluster.Provider), pulumi.DependsOnInputs(certManager.Ready))
	if err != nil {
		return nil, err
	}

	if err := gatewaycanary.DeployPublicCertificates(ctx, cluster.Provider, issuer); err != nil {
		return nil, err
	}
	// Depend on a concrete resource whose own dependencies await chart.Ready.
	// Depending on the asynchronous Chart component can expand to different
	// child sets between preview and apply, violating saved-plan constraints.
	return issuer, nil
}

func certificateIngressAnnotations(ctx *pulumi.Context, annotations pulumi.StringMap) pulumi.StringMap {
	if gatewaycanary.PublicCertificates(ctx) != "managed" {
		annotations["cert-manager.io/cluster-issuer"] = pulumi.String("letsencrypt-prod")
	}
	return annotations
}
