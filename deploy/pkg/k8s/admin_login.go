package k8s

import (
	"errors"
	"strconv"

	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
	"golang.org/x/mod/semver"
)

const (
	// Managed in github.com/modelcontextprotocol/access
	githubAdminTeam = "modelcontextprotocol/registry-admins"
	// The last release without GitHub admin sign-in
	lastGoogleOnlyRelease = "v1.8.21"
	githubAdminSecretKey  = "GITHUB_ADMIN_CLIENT_SECRET" //nolint:gosec // G101: the name of a key, not a credential
)

// adminLogin turns on exactly one kind of admin sign-in: GitHub if
// githubAdminClientId is set, Google otherwise. It adds the GitHub app's secret
// to secrets, and returns the settings for the registry container.
func adminLogin(conf *config.Config, environment string, secrets pulumi.StringMap, secretName pulumi.StringPtrInput) (corev1.EnvVarArray, error) {
	clientID := conf.Get("githubAdminClientId")
	env := corev1.EnvVarArray{&corev1.EnvVarArgs{
		Name:  pulumi.String("MCP_REGISTRY_OIDC_ENABLED"),
		Value: pulumi.String(strconv.FormatBool(clientID == "")),
	}}
	if clientID == "" {
		return env, nil
	}
	if clientID == conf.Get("githubClientId") {
		return nil, errors.New("githubAdminClientId must not be the GitHub app for publishing")
	}
	// Older releases ignore these settings, which would leave no admin sign-in.
	if version := "v" + conf.Get("imageTag"); environment == "prod" &&
		(!semver.IsValid(version) || semver.Compare(version, lastGoogleOnlyRelease) <= 0) {
		return nil, errors.New("githubAdminClientId requires an imageTag after " + lastGoogleOnlyRelease)
	}
	secrets[githubAdminSecretKey] = conf.RequireSecret("githubAdminClientSecret")
	return append(env,
		&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_TEAM"), Value: pulumi.String(githubAdminTeam)},
		&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_CLIENT_ID"), Value: pulumi.String(clientID)},
		&corev1.EnvVarArgs{
			Name: pulumi.String("MCP_REGISTRY_GITHUB_ADMIN_CLIENT_SECRET"),
			ValueFrom: &corev1.EnvVarSourceArgs{SecretKeyRef: &corev1.SecretKeySelectorArgs{
				Name: secretName, Key: pulumi.String(githubAdminSecretKey),
			}},
		},
	), nil
}
