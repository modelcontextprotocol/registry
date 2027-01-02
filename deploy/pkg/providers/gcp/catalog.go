package gcp

import (
	"errors"
	"fmt"

	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/organizations"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/storage"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/usagecollector"
)

func catalogStorage(ctx *pulumi.Context, projectID string, provider *gcp.Provider, cluster ...pulumi.Resource) (*providers.CatalogAccess, error) {
	conf := config.New(ctx, "mcp-registry")
	if conf.Get("sharedAICatalog") == "" {
		return nil, nil
	}
	var opts []pulumi.ResourceOption
	var lookup []pulumi.InvokeOption
	if provider != nil {
		opts = append(opts, pulumi.Provider(provider))
		lookup = append(lookup, pulumi.Provider(provider))
	}
	name := projectID + "-ai-catalog"
	bucket, err := storage.NewBucket(ctx, "ai-catalog-bucket", &storage.BucketArgs{
		Name: pulumi.String(name), Project: pulumi.String(projectID), Location: pulumi.String("US-CENTRAL1"),
		UniformBucketLevelAccess: pulumi.Bool(true), PublicAccessPrevention: pulumi.String("enforced"),
		// A derivative cache, overwritten 96 times per day.
		SoftDeletePolicy: &storage.BucketSoftDeletePolicyArgs{RetentionDurationSeconds: pulumi.Int(0)},
	}, append(opts, pulumi.RetainOnDelete(true))...)
	if err != nil {
		return nil, err
	}
	// Explicit false rolls back to local builds and keeps managing the bucket.
	if !conf.GetBool("sharedAICatalog") || !conf.GetBool("enableAICatalog") {
		return nil, nil
	}
	if !usagecollector.Identity(ctx).UsesMetadata() {
		return nil, errors.New("sharedAICatalog requires GKE Workload Identity on workers")
	}
	project, err := organizations.LookupProject(ctx, &organizations.LookupProjectArgs{ProjectId: &projectID}, lookup...)
	if err != nil {
		return nil, err
	}
	access := &providers.CatalogAccess{Bucket: name}
	for _, spec := range []struct{ account, role string }{
		{providers.CatalogPublisher, "roles/storage.objectUser"},
		{providers.CatalogReader, "roles/storage.objectViewer"},
	} {
		member := fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s.svc.id.goog/subject/ns/default/sa/%s", project.Number, projectID, spec.account)
		grant, err := storage.NewBucketIAMMember(ctx, spec.account, &storage.BucketIAMMemberArgs{
			Bucket: bucket.Name, Role: pulumi.String(spec.role), Member: pulumi.String(member),
		}, append(opts, pulumi.DependsOn(cluster))...)
		if err != nil {
			return nil, err
		}
		access.Grants = append(access.Grants, grant)
	}
	return access, nil
}
