package gatewaycanary

import (
	"fmt"
	"maps"
	"slices"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

// Read HEAD bodies before the server rewrite phase, including when the client
// omits Content-Length. The cap counts the whole request. An exact map key
// takes precedence over the regex, so exactly 100,000 bytes still passes.
const headLimitHTTP = `
map $request_method $read_head_body {
    default 0;
    HEAD 1;
}
map "$request_method:$request_length" $head_too_large {
    default 0;
    HEAD:100000 0;
    "~^HEAD:[0-9]{6,}$" 1;
}
`

const headLimitServer = `
client_body_early_read $read_head_body;
if ($head_too_large) { return 413; }
`

func configureReadGuards(objects []map[string]any, c *config.Config) {
	var http, server string
	if c.GetBool("gatewayLimitHeadRequests") {
		http, server = headLimitHTTP, headLimitServer
	}
	// This independent staging rule only tests the declared body length.
	if c.GetBool("gatewayRejectReadBodies") {
		http += `
map "$request_method:$http_content_length" $unexpected_length {
    default 0;
    ~^(GET|HEAD):0*[1-9] 1;
}
`
		server += "\nif ($unexpected_length) { return 400; }\n"
	}
	for _, o := range objects {
		if o["kind"] != "SnippetsPolicy" || o["metadata"].(map[string]any)["name"] != "shared" {
			continue
		}
		for _, raw := range o["spec"].(map[string]any)["snippets"].([]any) {
			s := raw.(map[string]any)
			switch s["context"] {
			case "http":
				s["value"] = s["value"].(string) + http
			case "http.server":
				s["value"] = s["value"].(string) + server
			}
		}
	}
}

// Keep the registry-edge- prefix so Vector collects both gateways' logs.
const grafanaGateway = EdgeGateway + "-grafana"

const grafanaPriority = grafanaGateway + "-spare"

func GrafanaPhase(ctx *pulumi.Context) string {
	return config.New(ctx, "mcp-registry").Get("gatewayGrafanaPhase")
}

func validateGrafanaGateway(ctx *pulumi.Context) error {
	switch GrafanaPhase(ctx) {
	case "":
		return nil
	case "prepare", "isolated":
		if !Standalone(ctx) || (!ProductionStandalone(ctx) && !Compact(ctx)) {
			return fmt.Errorf("gatewayGrafanaPhase requires compact staging or standalone production")
		}
		return nil
	default:
		return fmt.Errorf("gatewayGrafanaPhase must be prepare or isolated")
	}
}

// Keep the existing default solver for registry names. During the DNS
// transition either address must be able to answer Grafana's HTTP-01 challenge.
func GrafanaSolver(ctx *pulumi.Context) map[string]any {
	if GrafanaPhase(ctx) == "" {
		return nil
	}
	parent := ACMEParent()
	parent["name"] = grafanaGateway
	parents := []any{parent}
	if GrafanaPhase(ctx) == "prepare" {
		parents = append(parents, ACMEParent())
	}
	return map[string]any{
		"selector": map[string]any{"dnsNames": []string{grafanaHost(ctx)}},
		"http01":   map[string]any{"gatewayHTTPRoute": map[string]any{"parentRefs": parents}},
	}
}

// Only replace fields at the top level of the cloned spec. Nested policies
// and TLS references stay identical to the validated public configuration.
func companion(o map[string]any, name string) map[string]any {
	c := maps.Clone(o)
	c["metadata"] = map[string]any{"name": name, "namespace": EdgeNamespace}
	c["spec"] = maps.Clone(o["spec"].(map[string]any))
	return c
}

func splitGrafana(ctx *pulumi.Context, objects []map[string]any, ip pulumi.StringOutput) []map[string]any {
	isolated := GrafanaPhase(ctx) == "isolated"
	host := grafanaHost(ctx)
	for _, o := range objects {
		meta := o["metadata"].(map[string]any)
		spec := o["spec"].(map[string]any)
		switch o["kind"] {
		case "NginxProxy":
			// The public proxy was registered separately from the controller graph.
			// This fresh handoff copy already has the production placement and drains.
			if Compact(ctx) {
				compactObject(o)
			}
			configureGrafanaProxy(o, ip, ProductionStandalone(ctx))
		case "Gateway":
			g := companion(o, grafanaGateway)
			gs := g["spec"].(map[string]any)
			gs["infrastructure"] = map[string]any{"parametersRef": map[string]any{"group": "gateway.nginx.org", "kind": "NginxProxy", "name": grafanaGateway}}
			var main, dedicated []any
			for _, raw := range spec["listeners"].([]any) {
				l := raw.(map[string]any)
				switch l["name"] {
				case "http":
					http := maps.Clone(l)
					http["hostname"] = host
					dedicated = append(dedicated, http)
				case "grafana":
					dedicated = append(dedicated, l)
					if isolated {
						continue
					}
				}
				main = append(main, l)
			}
			spec["listeners"], gs["listeners"] = main, dedicated
			objects = append(objects, g)
		case "HTTPRoute":
			switch meta["name"] {
			case "grafana":
				parents := []any{map[string]any{"name": grafanaGateway, "sectionName": "grafana"}}
				if !isolated {
					parents = append(parents, spec["parentRefs"].([]any)...)
				}
				spec["parentRefs"] = parents
			case "redirect":
				redirect := companion(o, "grafana-redirect")
				r := redirect["spec"].(map[string]any)
				r["hostnames"] = []any{host}
				r["parentRefs"] = []any{map[string]any{"name": grafanaGateway, "sectionName": "http"}}
				objects = append(objects, redirect)
				if isolated {
					spec["hostnames"] = slices.DeleteFunc(spec["hostnames"].([]any), func(v any) bool { return v == host })
				}
			}
		case "SnippetsPolicy":
			if meta["name"] == "shared" {
				target := maps.Clone(spec["targetRefs"].([]any)[0].(map[string]any))
				target["name"] = grafanaGateway
				spec["targetRefs"] = append(spec["targetRefs"].([]any), target)
			}
		case "ClientSettingsPolicy":
			policy := companion(o, "grafana-clients")
			target := maps.Clone(spec["targetRef"].(map[string]any))
			target["name"] = grafanaGateway
			policy["spec"].(map[string]any)["targetRef"] = target
			objects = append(objects, policy)
		}
	}
	// Below GKE's -10 scale-up cutoff, above the -100 usage batch jobs.
	// Only the dedicated proxy may use this class.
	return append(objects, map[string]any{
		"apiVersion":       "scheduling.k8s.io/v1",
		"kind":             "PriorityClass",
		"metadata":         map[string]any{"name": grafanaPriority},
		"value":            -50,
		"globalDefault":    false,
		"preemptionPolicy": "Never",
		"description":      "Run the Grafana gateway on spare worker capacity without triggering GKE scale-up.",
	})
}

func configureGrafanaProxy(o map[string]any, ip pulumi.StringOutput, production bool) {
	o["metadata"].(map[string]any)["name"] = grafanaGateway
	k := o["spec"].(map[string]any)["kubernetes"].(map[string]any)
	k["service"] = map[string]any{"type": "LoadBalancer", "externalTrafficPolicy": "Local", "loadBalancerIP": ip}
	d := k["deployment"].(map[string]any)
	replicas := 1
	if production {
		replicas = 2
	}
	d["replicas"] = replicas
	// Override the GatewayClass HPA. The CRD requires maxReplicas even when disabled.
	d["autoscaling"] = map[string]any{"enable": false, "maxReplicas": replicas}
	d["container"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["cpu"] = "100m"
	for _, raw := range d["patches"].([]any) {
		spec := raw.(map[string]any)["value"].(map[string]any)["spec"].(map[string]any)
		// With externalTrafficPolicy=Local, draining the last ready proxy can
		// leave the load balancer without a healthy backend.
		spec["strategy"].(map[string]any)["rollingUpdate"] = map[string]any{"maxSurge": 1, "maxUnavailable": 0}
		template := spec["template"].(map[string]any)
		delete(template, "metadata") // never opt into the shared edge selector
		pod := template["spec"].(map[string]any)
		pod["priorityClassName"] = grafanaPriority
		for _, c := range pod["topologySpreadConstraints"].([]any) {
			spread := c.(map[string]any)
			spread["whenUnsatisfiable"] = "ScheduleAnyway"
			spread["labelSelector"].(map[string]any)["matchLabels"].(map[string]any)["gateway.networking.k8s.io/gateway-name"] = grafanaGateway
		}
	}
}
