package k8s //nolint:testpackage // Check stack configuration and CI image selection together.

import (
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

func TestStagingBuildImage(t *testing.T) {
	digest := "ghcr.io/modelcontextprotocol/registry@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct{ name, configured, built, want string }{
		{"automatic build", "", digest, digest},
		{"explicit diagnostic pin", digest, "different", digest},
		{"local main fallback", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REGISTRY_STAGING_IMAGE", tc.built)
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				if got := stagingImage(config.New(ctx, "mcp-registry")); got != tc.want {
					t.Fatalf("unexpected image: %q", got)
				}
				return nil
			}, pulumi.WithMocks("image-test", "staging", ownershipMonitor{t}), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{"mcp-registry:stagingImage": tc.configured}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProductionImagePinIsSpecificToRepositoryAndRelease(t *testing.T) {
	const repo = "ghcr.io/modelcontextprotocol/registry"
	digest := "sha256:" + strings.Repeat("a", 64)
	pins := `{"` + repo + `:1.8.25":"` + digest + `","` + repo + `:9.1.0":"invalid"}`
	for _, tc := range []struct{ repo, version, want string }{
		{repo, "1.8.25", repo + ":1.8.25@" + digest},
		{repo, "1.8.26", repo + ":1.8.26"},
		{usageImage, "1.8.25", usageImage + ":1.8.25"},
		{repo, "9.1.0", ""},
	} {
		t.Run(tc.repo+"-"+tc.version, func(t *testing.T) {
			err := pulumi.RunErr(func(ctx *pulumi.Context) error {
				got, err := productionImage(config.New(ctx, "mcp-registry"), tc.repo)
				if (err != nil) != (tc.want == "") || got != tc.want {
					t.Errorf("productionImage() = %q, %v; want %q", got, err, tc.want)
				}
				return nil
			}, pulumi.WithMocks("image-test", "prod", ownershipMonitor{t}), func(info *pulumi.RunInfo) {
				info.Config = map[string]string{"mcp-registry:imageTag": tc.version, "mcp-registry:productionImageDigests": pins}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
