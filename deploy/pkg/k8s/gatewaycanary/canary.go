// Package gatewaycanary manages the OSS Gateway and staging qualification modes.
package gatewaycanary

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

const Namespace = "registry-gateway-canary"

//go:embed assets/*.json
var assets embed.FS

func Enabled(ctx *pulumi.Context) bool {
	return Standalone(ctx) || config.New(ctx, "mcp-registry").GetBool("gatewayCanary")
}

func Validate(ctx *pulumi.Context) error {
	c := config.New(ctx, "mcp-registry")
	if err := validateProduction(ctx); err != nil {
		return err
	}
	if err := validateGrafanaGateway(ctx); err != nil {
		return err
	}
	if c.GetBool("gatewayRejectReadBodies") && !Standalone(ctx) {
		return fmt.Errorf("gatewayRejectReadBodies requires standalone mode")
	}
	if c.GetBool("gatewayLimitHeadRequests") && !Standalone(ctx) {
		return fmt.Errorf("gatewayLimitHeadRequests requires standalone mode")
	}
	if Compact(ctx) && (!Standalone(ctx) || !c.GetBool("stagingIdleCapacity") || c.Get("stagingSmallCapacity") != "enabled" || c.Get("nodeMinCount") != "2" || c.Get("nodeMaxCount") != "2") {
		return fmt.Errorf("gatewayStagingCompact requires standalone small idle staging with exactly two total nodes")
	}
	mode := PublicCertificates(ctx)
	if mode != "" && (mode != "adopt" && mode != "managed" || (!NativeCertificates(ctx) && !Production(ctx))) {
		return fmt.Errorf("public Gateway certificates require native renewal and adopt/managed mode")
	}
	if ManagedMTLS(ctx) && !NativeCertificates(ctx) {
		return fmt.Errorf("managed Gateway mTLS requires native staging certificates")
	}
	if err := validateHandoff(ctx); err != nil {
		return err
	}
	if (c.GetBool("gatewayCanaryComparison") || c.GetBool("gatewayCanaryFixtures")) && !Enabled(ctx) {
		return fmt.Errorf("gateway canary test modes require gatewayCanary")
	}
	if Enabled(ctx) && !ProductionStandalone(ctx) && (c.Get("environment") != "staging" || c.Get("provider") != "gcp") {
		return fmt.Errorf("gatewayCanary is restricted to GCP staging")
	}
	return nil
}

func objects(file string) ([]map[string]any, error) {
	data, err := assets.ReadFile("assets/" + file)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	err = json.Unmarshal(data, &result)
	return result, err
}

// The upstream Helm render is registered as individual resources: all fixed
// identities and inputs are visible in saved plans, without Helm output-ID holes.
func register(ctx *pulumi.Context, provider *kubernetes.Provider, o map[string]any, dependencies []pulumi.Resource, extra ...pulumi.ResourceOption) (*apiextensions.CustomResource, error) {
	meta := o["metadata"].(map[string]any)
	name := meta["name"].(string)
	ns, _ := meta["namespace"].(string)
	api := o["apiVersion"].(string)
	if api == "v1" {
		api = "core/v1"
	}
	args := pulumi.Map{}
	for key, value := range o {
		args[key] = pulumi.Any(value)
	}
	resourceName := "gateway-canary-" + strings.ToLower(o["kind"].(string)) + "-" + ns + "-" + name
	var result apiextensions.CustomResource
	err := ctx.RegisterResource("kubernetes:"+api+":"+o["kind"].(string), resourceName, args, &result, append([]pulumi.ResourceOption{pulumi.Provider(provider), pulumi.DependsOn(dependencies)}, extra...)...)
	return &result, err
}

type DeploymentInputs struct {
	Canary, Grafana  pulumi.StringOutput
	ApplicationReady pulumi.ResourceArrayInput
}

func Deploy(ctx *pulumi.Context, provider *kubernetes.Provider, inputs DeploymentInputs, prerequisites ...pulumi.Resource) error {
	if !Enabled(ctx) {
		return nil
	}
	if err := Validate(ctx); err != nil {
		return err
	}
	deps := append([]pulumi.Resource{}, prerequisites...)

	namespace := map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": Namespace}}
	var options []pulumi.ResourceOption
	if inputs.ApplicationReady != nil {
		options = append(options, pulumi.DependsOnInputs(inputs.ApplicationReady))
	}
	ns, err := register(ctx, provider, namespace, nil, options...)
	if err != nil {
		return err
	}
	deps = append(deps, ns)
	if ManagedMTLS(ctx) {
		deps, err = deployInternalCertificates(ctx, provider, deps)
		if err != nil {
			return err
		}
	}
	control, err := objects("controller.json")
	if err != nil {
		return err
	}
	if HandoffEnabled(ctx) {
		rbac, err := handoffRBAC()
		if err != nil {
			return err
		}
		control = append(control, rbac...)
		public, err := handoffObjectsWithOptions(NativeCertificates(ctx), Standalone(ctx), false)
		if err != nil {
			return err
		}
		for _, o := range public {
			if o["kind"] == "NginxProxy" {
				control = append(control, o)
			}
		}
	}
	// RBAC precedes the certificate generator, which precedes the controller.
	for _, kinds := range [][]string{{"ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "Service"}, {"Job"}, {"GatewayClass", "NginxGateway", "NginxProxy"}, {"Deployment"}} {
		prior := append([]pulumi.Resource{}, deps...)
		for _, o := range control {
			if ManagedMTLS(ctx) {
				meta := o["metadata"].(map[string]any)
				if strings.Contains(meta["name"].(string), "cert-generator") {
					continue
				}
				if o["kind"] == "Deployment" {
					managedControllerTLS(o)
				}
			}
			if !contains(kinds, o["kind"].(string)) {
				continue
			}
			if o["kind"] == "NginxProxy" && o["metadata"].(map[string]any)["namespace"] == Namespace {
				o["spec"].(map[string]any)["kubernetes"].(map[string]any)["service"].(map[string]any)["loadBalancerIP"] = inputs.Canary
				if Standalone(ctx) {
					o["spec"].(map[string]any)["kubernetes"].(map[string]any)["service"] = map[string]any{"type": "ClusterIP"}
				}
				if config.New(ctx, "mcp-registry").GetBool("gatewayCanaryComparison") || (HandoffEnabled(ctx) && !Standalone(ctx)) {
					o["spec"].(map[string]any)["kubernetes"].(map[string]any)["deployment"].(map[string]any)["autoscaling"].(map[string]any)["maxReplicas"] = 2
				}
			}
			if o["kind"] == "NginxProxy" && NativeCertificates(ctx) {
				boundedGatewayRollout(o)
			}
			if HandoffEnabled(ctx) && o["kind"] == "Deployment" {
				containers := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
				args := containers[0].(map[string]any)["args"].([]any)
				for i, arg := range args {
					if strings.HasPrefix(arg.(string), "--watch-namespaces=") {
						args[i] = arg.(string) + "," + EdgeNamespace
					}
				}
			}
			if Compact(ctx) {
				compactObject(o)
			}
			if ProductionStandalone(ctx) {
				productionObject(o)
			}
			r, e := register(ctx, provider, o, prior)
			if e != nil {
				return e
			}
			deps = append(deps, r)
		}
	}
	comparison := config.New(ctx, "mcp-registry").GetBool("gatewayCanaryComparison")
	fixturesEnabled := comparison || config.New(ctx, "mcp-registry").GetBool("gatewayCanaryFixtures")
	fixture, err := objects("fixture.json")
	if err != nil {
		return err
	}
	for _, o := range fixture {
		if !fixturesEnabled {
			continue
		}
		// Compact staging uses bounded external functional probes. The heavy
		// load-generator Pod targets the retired dedicated Gateway pool.
		if Compact(ctx) && o["kind"] == "Pod" {
			continue
		}
		if Standalone(ctx) && o["kind"] == "Deployment" {
			spec := o["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			spec["nodeSelector"] = map[string]any{"registry-role": "worker"}
			spec["tolerations"] = []any{}
			if Compact(ctx) {
				// Two disposable origins must fit beside normal staging workloads.
				o["spec"].(map[string]any)["strategy"] = map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxSurge": 0, "maxUnavailable": 1}}
				for _, raw := range spec["containers"].([]any) {
					raw.(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["cpu"] = "25m"
				}
			}
		}
		r, e := register(ctx, provider, o, deps)
		if e != nil {
			return e
		}
		deps = append(deps, r)
	}
	routes, err := routeObjects(fixturesEnabled)
	if err != nil {
		return err
	}
	if Standalone(ctx) {
		routes = nil
	}
	// Install policy/filter/reference grants before exposing the routes.
	for _, group := range [][]string{{"Issuer"}, {"Certificate"}, {"ReferenceGrant", "SnippetsPolicy", "SnippetsFilter", "RateLimitPolicy", "ProxySettingsPolicy", "ClientSettingsPolicy", "UpstreamSettingsPolicy"}, {"Gateway"}, {"HTTPRoute"}} {
		prior := append([]pulumi.Resource{}, deps...)
		for _, o := range routes {
			if contains(group, o["kind"].(string)) {
				r, e := register(ctx, provider, o, prior)
				if e != nil {
					return e
				}
				deps = append(deps, r)
			}
		}
	}
	if config.New(ctx, "mcp-registry").GetBool("gatewayCanaryComparison") {
		baseline, err := objects("baseline.json")
		if err != nil {
			return err
		}
		for _, group := range [][]string{{"ServiceAccount", "ConfigMap", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding", "Service", "IngressClass"}, {"Deployment", "PodDisruptionBudget", "Ingress"}} {
			prior := append([]pulumi.Resource{}, deps...)
			for _, o := range baseline {
				if contains(group, o["kind"].(string)) {
					r, e := register(ctx, provider, o, prior)
					if e != nil {
						return e
					}
					deps = append(deps, r)
				}
			}
		}
	}
	if HandoffEnabled(ctx) {
		if err := deployHandoff(ctx, provider, inputs.Grafana, deps); err != nil {
			return err
		}
	}
	if err := vector(ctx, provider, ns); err != nil {
		return err
	}
	if !Standalone(ctx) {
		ctx.Export("gatewayCanaryIP", inputs.Canary)
	}
	if !ProductionStandalone(ctx) {
		ctx.Export("gatewayCanaryHost", pulumi.String("staging.registry.modelcontextprotocol.io"))
	}
	return nil
}

// The public, unthrottled fixture listener exists only during an explicit test run.
func routeObjects(comparison bool) ([]map[string]any, error) {
	routes, err := objects("routes.json")
	if err != nil {
		return nil, err
	}
	if comparison {
		return routes, nil
	}
	result := []map[string]any{}
	for _, o := range routes {
		if strings.HasPrefix(o["metadata"].(map[string]any)["name"].(string), "fixture-") {
			continue
		}
		if o["kind"] == "Gateway" {
			spec := o["spec"].(map[string]any)
			listeners := []any{}
			for _, raw := range spec["listeners"].([]any) {
				if raw.(map[string]any)["name"] != "fixture" {
					listeners = append(listeners, raw)
				}
			}
			spec["listeners"] = listeners
		}
		result = append(result, o)
	}
	return result, nil
}

func contains(values []string, s string) bool {
	for _, v := range values {
		if v == s {
			return true
		}
	}
	return false
}

// Install API definitions before enabling cert-manager's Gateway controllers.
func DeployCRDs(ctx *pulumi.Context, provider *kubernetes.Provider) ([]pulumi.Resource, error) {
	if !Enabled(ctx) {
		return nil, nil
	}
	crds, err := objects("crds.json")
	if err != nil {
		return nil, err
	}
	deps := []pulumi.Resource{}
	for _, o := range crds {
		r, err := register(ctx, provider, o, nil)
		if err != nil {
			return nil, err
		}
		deps = append(deps, r)
	}
	return deps, nil
}
