package gcp

import (
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

func TestCatalogStorage(t *testing.T) {
	for _, enabled := range []string{"", "false", "true"} {
		t.Run("shared="+enabled, func(t *testing.T) {
			m := &usageAccessMocks{resources: map[string]resource.PropertyMap{}, retained: map[string]bool{}}
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				_, err := catalogStorage(ctx, "test-project", nil)
				return err
			}, pulumi.WithMocks("catalog", "staging", m), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{
					"mcp-registry:enableAICatalog":    "true",
					"mcp-registry:sharedAICatalog":    enabled,
					"mcp-registry:usageIdentityPhase": "keyless",
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			const bucketID = "gcp:storage/bucket:Bucket::ai-catalog-bucket"
			bucket, exists := m.resources[bucketID]
			if exists != (enabled != "") {
				t.Fatal("wrong bucket lifecycle")
			}
			if exists && (bucket["name"].StringValue() != "test-project-ai-catalog" || !m.retained[bucketID] || bucket["publicAccessPrevention"].StringValue() != "enforced" || !bucket["uniformBucketLevelAccess"].BoolValue()) {
				t.Fatal("expected a retained private catalog bucket")
			}
			const prefix = "principal://iam.googleapis.com/projects/123456/locations/global/workloadIdentityPools/test-project.svc.id.goog/subject/ns/default/sa/"
			for account, role := range map[string]string{"mcp-registry-catalog-publisher": "roles/storage.objectUser", "mcp-registry-catalog-reader": "roles/storage.objectViewer"} {
				grant, ok := m.resources["gcp:storage/bucketIAMMember:BucketIAMMember::"+account]
				if ok != (enabled == "true") {
					t.Fatal("wrong catalog grants")
				}
				if ok && (grant["bucket"].StringValue() != "test-project-ai-catalog" || grant["role"].StringValue() != role || grant["member"].StringValue() != prefix+account) {
					t.Fatalf("unexpected grant for %s", account)
				}
			}
		})
	}
}
