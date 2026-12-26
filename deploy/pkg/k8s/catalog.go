package k8s

import (
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	appsv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
)

func catalogBucketEnv(access *providers.CatalogAccess) *corev1.EnvVarArgs {
	return &corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_AI_CATALOG_BUCKET"), Value: pulumi.String(access.Bucket)}
}

// One long-running publisher runs immediately on startup, schedules its own
// refreshes and exposes scrapeable metrics between builds. Recreate avoids
// overlapping publishers on upgrades. Readers keep serving the previous object.
func deployCatalogPublisher(ctx *pulumi.Context, cluster *providers.ProviderInfo, image string, db *apiextensions.CustomResource) (*appsv1.Deployment, *corev1.ServiceAccount, error) {
	const roleName = "registry_catalog_reader"
	ns := pulumi.String("default")
	provider := pulumi.Provider(cluster.Provider)
	newAccount := func(name string) (*corev1.ServiceAccount, error) {
		return corev1.NewServiceAccount(ctx, name, &corev1.ServiceAccountArgs{
			Metadata:                     &metav1.ObjectMetaArgs{Name: pulumi.String(name), Namespace: ns},
			AutomountServiceAccountToken: pulumi.Bool(false),
		}, provider, pulumi.DependsOn(cluster.CatalogAccess.Grants))
	}
	reader, err := newAccount(providers.CatalogReader)
	if err != nil {
		return nil, nil, err
	}
	publisher, err := newAccount(providers.CatalogPublisher)
	if err != nil {
		return nil, nil, err
	}
	// As for the usage reader, grants on individual tables are lost on the
	// weekly staging restore. Only the publisher receives this read-only login.
	role, err := usageDatabaseRole(ctx, cluster.Provider, ns, "registry-pg", roleName, 1, []any{"pg_read_all_data"}, []pulumi.Resource{db})
	if err != nil {
		return nil, nil, err
	}
	labels := pulumi.StringMap{"app": pulumi.String(providers.CatalogPublisher)}
	selector := workerNodeSelector(ctx)
	if selector == nil {
		selector = pulumi.StringMap{}
	}
	selector["iam.gke.io/gke-metadata-server-enabled"] = pulumi.String("true")
	deployment, err := appsv1.NewDeployment(ctx, providers.CatalogPublisher, &appsv1.DeploymentArgs{
		Metadata: &metav1.ObjectMetaArgs{Name: pulumi.String(providers.CatalogPublisher), Namespace: ns, Labels: labels},
		Spec: &appsv1.DeploymentSpecArgs{
			Replicas: pulumi.Int(1), Strategy: &appsv1.DeploymentStrategyArgs{Type: pulumi.String("Recreate")},
			Selector: &metav1.LabelSelectorArgs{MatchLabels: labels},
			Template: &corev1.PodTemplateSpecArgs{
				Metadata: &metav1.ObjectMetaArgs{Labels: labels},
				Spec: &corev1.PodSpecArgs{
					ServiceAccountName: publisher.Metadata.Name(), AutomountServiceAccountToken: pulumi.Bool(false),
					NodeSelector: selector,
					SecurityContext: &corev1.PodSecurityContextArgs{
						RunAsNonRoot: pulumi.Bool(true), RunAsUser: pulumi.Int(65532), RunAsGroup: pulumi.Int(65532),
						SeccompProfile: &corev1.SeccompProfileArgs{Type: pulumi.String("RuntimeDefault")},
					},
					Containers: corev1.ContainerArray{&corev1.ContainerArgs{
						Name: pulumi.String("catalog-publisher"), Image: pulumi.String(image), ImagePullPolicy: pulumi.String("Always"),
						Args:  pulumi.StringArray{pulumi.String("-ai-catalog-publisher")},
						Ports: corev1.ContainerPortArray{&corev1.ContainerPortArgs{Name: pulumi.String("metrics"), ContainerPort: pulumi.Int(8080)}},
						Env: corev1.EnvVarArray{
							catalogBucketEnv(cluster.CatalogAccess),
							&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_DATABASE_URL"), Value: pulumi.String("postgres://" + roleName + "@registry-pg-rw.default.svc:5432/app?sslmode=require")},
							&corev1.EnvVarArgs{Name: pulumi.String("PGPASSWORD"), ValueFrom: &corev1.EnvVarSourceArgs{SecretKeyRef: &corev1.SecretKeySelectorArgs{Name: role.secret.Metadata.Name(), Key: pulumi.String("password")}}},
						},
						ReadinessProbe: &corev1.ProbeArgs{HttpGet: &corev1.HTTPGetActionArgs{Path: pulumi.String("/ready"), Port: pulumi.Int(8080)}, PeriodSeconds: pulumi.Int(5)},
						Resources: &corev1.ResourceRequirementsArgs{
							Requests: pulumi.StringMap{"cpu": pulumi.String("25m"), "memory": pulumi.String("128Mi")},
							Limits:   pulumi.StringMap{"cpu": pulumi.String("1"), "memory": pulumi.String("768Mi")},
						},
						SecurityContext: &corev1.SecurityContextArgs{AllowPrivilegeEscalation: pulumi.Bool(false), ReadOnlyRootFilesystem: pulumi.Bool(true),
							Capabilities: &corev1.CapabilitiesArgs{Drop: pulumi.StringArray{pulumi.String("ALL")}}},
					}},
				},
			},
		},
	}, provider, pulumi.DependsOn([]pulumi.Resource{role.resource}))
	return deployment, reader, err
}
