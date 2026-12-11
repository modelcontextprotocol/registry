package k8s

import (
	"errors"
	"strings"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
	"golang.org/x/mod/semver"
)

const (
	// Managed in github.com/modelcontextprotocol/access
	githubAdminTeam = "modelcontextprotocol/registry-admins"
	// The last release without GitHub admin sign-in
	lastGoogleOnlyRelease   = "v1.8.21"
	githubAdminSecretConfig = "mcp-registry:githubAdminClientSecret"
	githubAdminSecretKey    = "GITHUB_ADMIN_CLIENT_SECRET" //nolint:gosec // G101: the name of a key, not a credential
)

// adminLogin turns on exactly one kind of admin sign-in: GitHub if
// githubAdminClientId is set, Google otherwise. It returns whether Google
// sign-in is on, and the settings for GitHub sign-in, which are empty when it
// is off.
//
// The GitHub app's secret has a Secret of its own, named by Pulumi. A change to
// a Secret with a fixed name deletes it before creating it again, and the
// registry Deployment with it. Here Pulumi creates the new Secret first, and
// deletes the old one at the end. Undo a change through the stack's config, not
// with `kubectl rollout undo`, which can go back to a deleted Secret.
func adminLogin(ctx *pulumi.Context, provider *kubernetes.Provider, environment string) (google bool, env corev1.EnvVarArray, err error) {
	conf := config.New(ctx, "mcp-registry")
	clientID := conf.Get("githubAdminClientId")
	if clientID == "" {
		return true, nil, nil
	}
	if clientID == conf.Get("githubClientId") {
		return false, nil, errors.New("githubAdminClientId must not be the GitHub app for publishing")
	}
	// Older releases ignore these settings, which would leave no admin sign-in.
	if version := "v" + conf.Get("imageTag"); environment == "prod" &&
		(!semver.IsValid(version) || semver.Compare(version, lastGoogleOnlyRelease) <= 0) {
		return false, nil, errors.New("githubAdminClientId requires an imageTag after " + lastGoogleOnlyRelease)
	}
	// This repository is public.
	if !ctx.IsConfigSecret(githubAdminSecretConfig) {
		return false, nil, errors.New("set " + githubAdminSecretConfig + " with `pulumi config set --secret`; if it was stored unencrypted, replace it on GitHub too")
	}
	clientSecret := strings.TrimSpace(conf.Get("githubAdminClientSecret"))
	if clientSecret == "" {
		return false, nil, errors.New(githubAdminSecretConfig + " is empty")
	}
	secret, err := corev1.NewSecret(ctx, "mcp-registry-github-admin", &corev1.SecretArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
		},
		StringData: pulumi.StringMap{githubAdminSecretKey: pulumi.ToSecret(pulumi.String(clientSecret)).(pulumi.StringOutput)},
		Type:       pulumi.String("Opaque"),
	}, pulumi.Provider(provider))
	if err != nil {
		return false, nil, err
	}
	return false, corev1.EnvVarArray{
		&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_TEAM"), Value: pulumi.String(githubAdminTeam)},
		&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_CLIENT_ID"), Value: pulumi.String(clientID)},
		&corev1.EnvVarArgs{
			Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_CLIENT_SECRET"),
			ValueFrom: &corev1.EnvVarSourceArgs{SecretKeyRef: &corev1.SecretKeySelectorArgs{
				Name: secret.Metadata.Name(), Key: pulumi.String(githubAdminSecretKey),
			}},
		},
	}, nil
}
