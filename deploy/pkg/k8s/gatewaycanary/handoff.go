package gatewaycanary

import (
	"fmt"
	"net"
	"strings"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/yaml"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

const (
	EdgeNamespace = "ingress-nginx"
	EdgeGateway   = "registry-edge"
	EdgeLabel     = "registry.modelcontextprotocol.io/staging-edge"
)

func HandoffEnabled(ctx *pulumi.Context) bool {
	return Standalone(ctx) || config.New(ctx, "mcp-registry").Get("gatewayStagingHandoff") != ""
}

// Standalone selects the final topology without legacy ingress or duplicate canary.
func Standalone(ctx *pulumi.Context) bool {
	return ProductionStandalone(ctx) || config.New(ctx, "mcp-registry").GetBool("gatewayStagingStandalone")
}

// NativeCertificates enables the Gateway HTTP01 solver before legacy retirement.
func NativeCertificates(ctx *pulumi.Context) bool {
	return Standalone(ctx) || config.New(ctx, "mcp-registry").GetBool("gatewayNativeCertificates")
}

func ACMEParent() map[string]any {
	return map[string]any{"name": EdgeGateway, "namespace": EdgeNamespace, "kind": "Gateway", "sectionName": "http"}
}

func validateHandoff(ctx *pulumi.Context) error {
	if Production(ctx) {
		return validateProduction(ctx)
	}
	c := config.New(ctx, "mcp-registry")
	mode, ip := c.Get("gatewayStagingHandoff"), c.Get("gatewayStagingPublicIP")
	if Standalone(ctx) && mode == "" {
		mode = "gateway"
	}
	if Standalone(ctx) && (!NativeCertificates(ctx) || !ManagedMTLS(ctx) || PublicCertificates(ctx) != "managed") {
		return fmt.Errorf("standalone Gateway requires managed public/internal certificates")
	}
	if NativeCertificates(ctx) && mode != "gateway" {
		return fmt.Errorf("native Gateway certificates require gateway-only staging traffic")
	}
	if mode == "" && ip == "" {
		return nil
	}
	if !Enabled(ctx) || c.Get("environment") != "staging" || c.Get("provider") != "gcp" || config.New(ctx, "gcp").Get("project") != "mcp-registry-staging" {
		return fmt.Errorf("gateway staging handoff requires the existing GCP staging canary")
	}
	if mode != "legacy" && mode != "overlap" && mode != "gateway" {
		return fmt.Errorf("gatewayStagingHandoff must be legacy, overlap, or gateway")
	}
	if address := net.ParseIP(ip); address == nil || address.To4() == nil {
		return fmt.Errorf("gatewayStagingPublicIP must be the current public IPv4 address")
	}
	if c.GetBool("gatewayCanaryComparison") || (c.GetBool("gatewayCanaryFixtures") && !Standalone(ctx)) {
		return fmt.Errorf("disable gateway test fixtures before public handoff")
	}
	return nil
}

func legacySelector() map[string]any {
	return map[string]any{"app.kubernetes.io/component": "controller", "app.kubernetes.io/instance": "ingress-nginx", "app.kubernetes.io/name": "ingress-nginx"}
}

// Keep the existing GKE Service, node ports, health-check port and UID.
// Overlap warms destination nodes before removing the prior endpoints.
func ServiceTransform(ctx *pulumi.Context) yaml.Transformation {
	mode := config.New(ctx, "mcp-registry").Get("gatewayStagingHandoff")
	return func(o map[string]any, _ ...pulumi.ResourceOption) {
		meta, _ := o["metadata"].(map[string]any)
		if mode == "" || o["kind"] != "Service" || meta["name"] != "ingress-nginx-controller" {
			return
		}
		spec := o["spec"].(map[string]any)
		selector := legacySelector()
		if mode == "overlap" {
			selector = map[string]any{EdgeLabel: "true"}
		}
		if mode == "gateway" {
			selector = map[string]any{"gateway.networking.k8s.io/gateway-name": EdgeGateway}
		}
		spec["selector"] = selector
		// Both implementations listen on 80/443, but use different named ports.
		for _, raw := range spec["ports"].([]any) {
			port := raw.(map[string]any)
			if port["name"] == "http" {
				port["targetPort"] = 80
			}
			if port["name"] == "https" {
				port["targetPort"] = 443
			}
		}
	}
}

func ProtectPublicService(args *pulumi.ResourceTransformationArgs) *pulumi.ResourceTransformationResult {
	if args.Type != "kubernetes:core/v1:Service" || args.Name != "ingress-nginx/ingress-nginx-controller" {
		return nil
	}
	return &pulumi.ResourceTransformationResult{Props: args.Props, Opts: append(args.Opts, pulumi.Protect(true))}
}

// Derive the public Gateway from the policies qualified on the canary. A Service
// selects pods in its own namespace, so its new data plane must live beside it.
func handoffObjects() ([]map[string]any, error) {
	return handoffObjectsWithOptions(false, false, false)
}

func handoffObjectsWithCertificates(native bool) ([]map[string]any, error) {
	return handoffObjectsWithOptions(native, false, false)
}

func handoffObjectsWithOptions(native, standalone, fixtures bool) ([]map[string]any, error) {
	control, err := objects("controller.json")
	if err != nil {
		return nil, err
	}
	result := []map[string]any{}
	for _, o := range control {
		if o["kind"] != "NginxProxy" {
			continue
		}
		o["metadata"] = map[string]any{"name": EdgeGateway, "namespace": EdgeNamespace}
		kube := o["spec"].(map[string]any)["kubernetes"].(map[string]any)
		// Explicit empty IP overrides the class-level canary loadBalancerIP.
		kube["service"] = map[string]any{"type": "ClusterIP", "loadBalancerIP": ""}
		deployment := kube["deployment"].(map[string]any)
		deployment["autoscaling"].(map[string]any)["maxReplicas"] = 2
		if standalone {
			// ReplicaSet scale-down does not preserve topology spread. Keeping
			// four replicas on the fixed two-node pool avoids a two-Pod state
			// concentrated on one node, without adding VM capacity.
			deployment["autoscaling"].(map[string]any)["minReplicas"] = 4
			deployment["autoscaling"].(map[string]any)["maxReplicas"] = 4
		}
		for _, raw := range deployment["patches"].([]any) {
			template := raw.(map[string]any)["value"].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)
			template["metadata"] = map[string]any{"labels": map[string]any{EdgeLabel: "true"}}
			for _, constraint := range template["spec"].(map[string]any)["topologySpreadConstraints"].([]any) {
				constraint.(map[string]any)["labelSelector"].(map[string]any)["matchLabels"].(map[string]any)["gateway.networking.k8s.io/gateway-name"] = EdgeGateway
			}
		}
		if native {
			boundedGatewayRollout(o)
		}
		result = append(result, o)
	}
	routes, err := routeObjects(fixtures)
	if err != nil {
		return nil, err
	}
	for _, o := range routes {
		meta := o["metadata"].(map[string]any)
		spec := o["spec"].(map[string]any)
		if o["kind"] == "ReferenceGrant" {
			meta["name"] = EdgeGateway
			for _, raw := range spec["from"].([]any) {
				raw.(map[string]any)["namespace"] = EdgeNamespace
			}
		} else if o["kind"] != "UpstreamSettingsPolicy" {
			meta["namespace"] = EdgeNamespace
		}
		if o["kind"] == "Gateway" {
			meta["name"] = EdgeGateway
			if native {
				for _, raw := range spec["listeners"].([]any) {
					listener := raw.(map[string]any)
					if listener["name"] == "http" {
						listener["allowedRoutes"] = map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{"matchExpressions": []any{map[string]any{"key": "kubernetes.io/metadata.name", "operator": "In", "values": []any{EdgeNamespace, "default", "monitoring"}}}}}}
					}
				}
			}
			spec["infrastructure"] = map[string]any{"parametersRef": map[string]any{"group": "gateway.nginx.org", "kind": "NginxProxy", "name": EdgeGateway}}
		}
		if ref, ok := spec["targetRef"].(map[string]any); ok && ref["name"] == "registry-canary" {
			ref["name"] = EdgeGateway
		}
		for _, key := range []string{"parentRefs", "targetRefs"} {
			if refs, ok := spec[key].([]any); ok {
				for _, raw := range refs {
					ref := raw.(map[string]any)
					if ref["name"] == "registry-canary" {
						ref["name"] = EdgeGateway
					}
				}
			}
		}
		if fixtures && o["kind"] == "HTTPRoute" && strings.HasPrefix(meta["name"].(string), "fixture-") {
			for _, raw := range spec["rules"].([]any) {
				for _, backend := range raw.(map[string]any)["backendRefs"].([]any) {
					backend.(map[string]any)["namespace"] = Namespace
				}
			}
		}
		result = append(result, o)
	}
	if fixtures {
		result = append(result, map[string]any{"apiVersion": "gateway.networking.k8s.io/v1beta1", "kind": "ReferenceGrant", "metadata": map[string]any{"name": "public-gateway-fixture", "namespace": Namespace}, "spec": map[string]any{"from": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": EdgeNamespace}}, "to": []any{map[string]any{"group": "", "kind": "Service", "name": "fixture"}}}})
	}
	if native {
		return result, nil
	}
	// Never route challenges to the public Service: that would loop after handoff.
	result = append(result, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "legacy-acme", "namespace": EdgeNamespace}, "spec": map[string]any{"type": "ClusterIP", "selector": legacySelector(), "ports": []any{map[string]any{"name": "http", "port": 80, "targetPort": 80}}}})
	result = append(result, map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute", "metadata": map[string]any{"name": "acme", "namespace": EdgeNamespace}, "spec": map[string]any{"parentRefs": []any{map[string]any{"name": EdgeGateway, "sectionName": "http"}}, "hostnames": []any{"staging.registry.modelcontextprotocol.io", "grafana.staging.registry.modelcontextprotocol.io"}, "rules": []any{map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/.well-known/acme-challenge/"}}}, "backendRefs": []any{map[string]any{"name": "legacy-acme", "port": 80}}}}}})
	return result, nil
}

func deployHandoff(ctx *pulumi.Context, provider *kubernetes.Provider, grafanaIP pulumi.StringOutput, dependencies []pulumi.Resource) error {
	objects, err := handoffObjectsWithOptions(NativeCertificates(ctx), Standalone(ctx), Standalone(ctx) && config.New(ctx, "mcp-registry").GetBool("gatewayCanaryFixtures"))
	if err != nil {
		return err
	}
	if ProductionStandalone(ctx) {
		productionRoutes(objects)
		for _, o := range objects {
			productionObject(o)
		}
		if !productionHostPolicyPresent(objects) {
			return fmt.Errorf("production gzip host contract missing")
		}
	}
	if config.New(ctx, "mcp-registry").GetBool("gatewayRejectReadBodies") {
		guardReadBodies(objects)
	}
	if GrafanaPhase(ctx) != "" {
		objects = splitGrafana(ctx, objects, grafanaIP)
	}
	for _, kinds := range [][]string{{"Issuer"}, {"Certificate", "PriorityClass"}, {"NginxProxy"}, {"Service", "ReferenceGrant", "SnippetsPolicy", "SnippetsFilter", "RateLimitPolicy", "ProxySettingsPolicy", "ClientSettingsPolicy", "UpstreamSettingsPolicy"}, {"Gateway"}, {"HTTPRoute"}} {
		prior := append([]pulumi.Resource{}, dependencies...)
		for _, o := range objects {
			if !contains(kinds, o["kind"].(string)) {
				continue
			}
			// The controller phase already registered the registry proxy.
			if o["kind"] == "NginxProxy" && o["metadata"].(map[string]any)["name"] == EdgeGateway {
				continue
			}
			// These policies live beside the backend Services and are shared by
			// both Gateways. Deploy already registers them with the canary routes
			// unless standalone mode omits that entire route graph.
			if o["kind"] == "UpstreamSettingsPolicy" && !Standalone(ctx) {
				continue
			}
			r, err := register(ctx, provider, o, prior)
			if err != nil {
				return err
			}
			dependencies = append(dependencies, r)
		}
	}
	if !Standalone(ctx) {
		ctx.Export("gatewayStagingHandoff", pulumi.String(config.New(ctx, "mcp-registry").Get("gatewayStagingHandoff")))
	}
	if Standalone(ctx) {
		if ProductionStandalone(ctx) {
			ctx.Export("productionGatewayMode", pulumi.String("standalone"))
		} else {
			ctx.Export("stagingGatewayMode", pulumi.String("standalone"))
		}
	}
	return nil
}

// The rendered controller uses namespace-scoped roles. Watching an additional
// namespace requires the same role and binding there before its rollout.
func handoffRBAC() ([]map[string]any, error) {
	control, err := objects("controller.json")
	if err != nil {
		return nil, err
	}
	result := []map[string]any{}
	for _, o := range control {
		meta := o["metadata"].(map[string]any)
		if (o["kind"] == "Role" || o["kind"] == "RoleBinding") && meta["namespace"] == "default" {
			meta["namespace"] = EdgeNamespace
			result = append(result, o)
		}
	}
	return result, nil
}

// Avoid reserving an extra proxy during rollout on the compact worker pool.
// Replace at most one replica at a time; production retains two ready proxies.
func boundedGatewayRollout(proxy map[string]any) {
	// A second event loop can accept new connections during a worker stall.
	// Keep the count independent of the number of CPUs on the node.
	proxy["spec"].(map[string]any)["workerProcesses"] = 2
	deployment := proxy["spec"].(map[string]any)["kubernetes"].(map[string]any)["deployment"].(map[string]any)
	for _, raw := range deployment["patches"].([]any) {
		spec := raw.(map[string]any)["value"].(map[string]any)["spec"].(map[string]any)
		spec["strategy"] = map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxSurge": 0, "maxUnavailable": 1}}
		pod := spec["template"].(map[string]any)["spec"].(map[string]any)
		// Health-check failure detection (3 * 8s) is not an upper bound on
		// load-balancer propagation. A production node drain still received
		// connections after the previous 30s wait. Serve for 90s before QUIT,
		// then allow another 90s for in-flight requests and container teardown.
		pod["terminationGracePeriodSeconds"] = 180
		// Strategic merge joins this entry with the generated nginx container by
		// name, retaining its image, ports, probes and resource reservations.
		pod["containers"] = []any{map[string]any{
			"name":      "nginx",
			"lifecycle": map[string]any{"preStop": map[string]any{"exec": map[string]any{"command": []any{"/bin/sh", "-c", "sleep 90; nginx -s quit; while killall -0 nginx 2>/dev/null; do sleep 1; done"}}}},
		}}
	}
}
