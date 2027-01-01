package gatewaycanary

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

func TestGrafanaGatewayPhases(t *testing.T) {
	for _, env := range []string{"staging", "prod"} {
		for _, phase := range []string{"", "prepare", "isolated"} {
			t.Run(env+"/"+phase, func(t *testing.T) {
				cfg := productionConfig("standalone")
				host := "grafana.prod.registry.modelcontextprotocol.io"
				if env == "staging" {
					host = "grafana.staging.registry.modelcontextprotocol.io"
					cfg = map[string]string{
						"gcp:project": "mcp-registry-staging", "mcp-registry:provider": "gcp", "mcp-registry:environment": "staging",
						"mcp-registry:gatewayStagingStandalone": "true", "mcp-registry:gatewayStagingCompact": "true",
						"mcp-registry:gatewayStagingPublicIP": "192.0.2.1", "mcp-registry:stagingIdleCapacity": "true",
						"mcp-registry:stagingSmallCapacity": "enabled", "mcp-registry:nodeMinCount": "2", "mcp-registry:nodeMaxCount": "2",
						"mcp-registry:gatewayRejectReadBodies": "true",
					}
				}
				cfg["mcp-registry:gatewayGrafanaPhase"] = phase
				cfg["mcp-registry:gatewayLimitHeadRequests"] = "true"
				m := &vectorReservationMocks{registered: make(chan pulumi.MockResourceArgs, 200)}
				err := pulumi.RunErr(func(ctx *pulumi.Context) error {
					solver := GrafanaSolver(ctx)
					if phase == "" && solver != nil {
						t.Error("unexpected solver")
					}
					if phase != "" {
						parents := solver["http01"].(map[string]any)["gatewayHTTPRoute"].(map[string]any)["parentRefs"]
						assertParents(t, parents, phase, "http")
						if fmt.Sprint(solver["selector"].(map[string]any)["dnsNames"]) != "["+host+"]" {
							t.Error("wrong solver hostname")
						}
					}
					p, err := kubernetes.NewProvider(ctx, "test", &kubernetes.ProviderArgs{})
					if err != nil {
						return err
					}
					return Deploy(ctx, p, DeploymentInputs{Canary: pulumi.String("").ToStringOutput(), Grafana: pulumi.String("192.0.2.2").ToStringOutput()})
				}, pulumi.WithMocks("registry", env, m), func(i *pulumi.RunInfo) { i.Config = cfg })
				if err != nil {
					t.Fatal(err)
				}
				close(m.registered)
				specs := map[string]map[string]any{}
				var priority map[string]any
				for a := range m.registered {
					if a.TypeToken == "kubernetes:scheduling.k8s.io/v1:PriorityClass" {
						priority = a.Inputs.Mappable()
						continue
					}
					if !strings.HasPrefix(a.TypeToken, "kubernetes:gateway.") {
						continue
					}
					obj := a.Inputs.Mappable()
					meta, ok := obj["metadata"].(map[string]any)
					if !ok || meta["namespace"] != EdgeNamespace {
						continue
					}
					key := fmt.Sprint(obj["kind"], "/", meta["name"])
					if specs[key] != nil {
						t.Fatal("duplicate", key)
					}
					specs[key] = obj["spec"].(map[string]any)
				}
				asJSON := func(x any) string {
					b, err := json.Marshal(x)
					if err != nil {
						t.Fatal(err)
					}
					return string(b)
				}
				edge := specs["NginxProxy/"+EdgeGateway]
				if strings.Contains(asJSON(edge), "priorityClassName") || (env == "prod" && !strings.Contains(asJSON(edge), "DoNotSchedule")) {
					t.Fatal("registry proxy placement changed")
				}
				if edge["workerProcesses"] != float64(2) || edge["kubernetes"].(map[string]any)["service"].(map[string]any)["type"] != "ClusterIP" {
					t.Fatal("registry proxy changed service or worker count")
				}
				for _, field := range []string{"$http_content_length", "$pid", "$server_protocol", "$request_length"} {
					if !strings.Contains(asJSON(edge["logging"]), field) {
						t.Error("missing access field", field)
					}
				}
				policy := asJSON(specs["SnippetsPolicy/shared"])
				if strings.Contains(policy, "$unexpected_length") != (env == "staging") {
					t.Error("wrong read policy")
				}
				assertHeadLimit(t, specs["SnippetsPolicy/shared"])
				for _, key := range []string{"Gateway/" + EdgeGateway, "HTTPRoute/redirect"} {
					if strings.Contains(asJSON(specs[key]), host) != (phase != "isolated") {
						t.Error("wrong shared host", key)
					}
				}
				for _, key := range []string{"HTTPRoute/registry", "HTTPRoute/bulk"} {
					if !strings.Contains(asJSON(specs[key]), EdgeGateway) || strings.Contains(asJSON(specs[key]), grafanaGateway) {
						t.Error("registry routing changed", key)
					}
				}
				assertParents(t, specs["HTTPRoute/grafana"]["parentRefs"], phase, "grafana")
				g := specs["Gateway/"+grafanaGateway]
				proxy := specs["NginxProxy/"+grafanaGateway]
				if phase == "" {
					if g != nil || proxy != nil || priority != nil || strings.Contains(policy, grafanaGateway) {
						t.Fatal("unexpected Grafana resources")
					}
					return
				}
				if len(g["listeners"].([]any)) != 2 || !strings.Contains(asJSON(g), "grafana-tls") || strings.Contains(asJSON(g), "mcp-registry-") {
					t.Fatal("wrong isolated listeners")
				}
				for _, key := range []string{"HTTPRoute/grafana-redirect", "ClientSettingsPolicy/grafana-clients", "SnippetsPolicy/shared", "Gateway/" + grafanaGateway} {
					if !strings.Contains(asJSON(specs[key]), grafanaGateway) {
						t.Error("missing isolated binding", key)
					}
				}
				k := proxy["kubernetes"].(map[string]any)
				svc := k["service"].(map[string]any)
				if svc["type"] != "LoadBalancer" || svc["loadBalancerIP"] != "192.0.2.2" || svc["externalTrafficPolicy"] != "Local" {
					t.Fatal("dedicated IP not bound", svc)
				}
				d := k["deployment"].(map[string]any)
				if !strings.Contains(asJSON(d["patches"]), grafanaGateway) || strings.Contains(asJSON(d["patches"]), EdgeLabel) {
					t.Fatal("Grafana shares the registry selector")
				}
				assertGrafanaCapacity(t, env, d, priority)
			})
		}
	}
}

func assertGrafanaCapacity(t *testing.T, env string, d, priority map[string]any) {
	t.Helper()
	if priority == nil || priority["value"].(float64) >= -10 || priority["preemptionPolicy"] != "Never" || priority["globalDefault"] != false {
		t.Fatal("Grafana proxy could trigger GKE scale-up or preempt other workloads", priority)
	}
	replicas, memory := 1.0, "256Mi"
	if env == "prod" {
		replicas, memory = 2, "512Mi"
	}
	hpa := d["autoscaling"].(map[string]any)
	if d["replicas"] != replicas || hpa["enable"] != false || hpa["maxReplicas"] != replicas {
		t.Fatal("wrong Grafana replica budget", d["replicas"], hpa)
	}
	req := d["container"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)
	if req["cpu"] != "100m" || req["memory"] != memory || req["ephemeral-storage"] != "2Gi" {
		t.Fatal("wrong Grafana requests", req)
	}
	if d["pod"].(map[string]any)["nodeSelector"].(map[string]any)["registry-role"] != "worker" {
		t.Fatal("Grafana proxy must use the worker pool")
	}
	patch := d["patches"].([]any)[0].(map[string]any)["value"].(map[string]any)["spec"].(map[string]any)
	rollout := patch["strategy"].(map[string]any)["rollingUpdate"].(map[string]any)
	pod := patch["template"].(map[string]any)["spec"].(map[string]any)
	spread := pod["topologySpreadConstraints"].([]any)[0].(map[string]any)
	if rollout["maxSurge"] != float64(1) || rollout["maxUnavailable"] != float64(0) {
		t.Fatal("Grafana must bring up a replacement before draining a proxy", rollout)
	}
	if spread["whenUnsatisfiable"] != "ScheduleAnyway" ||
		pod["priorityClassName"] != priority["metadata"].(map[string]any)["name"] {
		t.Fatal("Grafana proxy must fit on spare capacity on a single worker")
	}
}

func assertParents(t *testing.T, raw any, phase, section string) {
	t.Helper()
	got := map[string]bool{}
	for _, v := range raw.([]any) {
		r := v.(map[string]any)
		if r["sectionName"] != section {
			t.Fatal("unexpected listener", r)
		}
		got[r["name"].(string)] = true
	}
	if got[EdgeGateway] != (phase != "isolated") || got[grafanaGateway] != (phase != "") {
		t.Fatalf("wrong parents in %q: %v", phase, got)
	}
}

func assertHeadLimit(t *testing.T, policy map[string]any) {
	t.Helper()
	values := map[string]string{}
	for _, raw := range policy["snippets"].([]any) {
		s := raw.(map[string]any)
		values[s["context"].(string)] = s["value"].(string)
	}
	for _, directive := range []string{
		"map $request_method $read_head_body", "HEAD 1;",
		`map "$request_method:$request_length" $head_too_large`, "HEAD:100000 0;", `"~^HEAD:[0-9]{6,}$" 1;`,
	} {
		if !strings.Contains(values["http"], directive) {
			t.Errorf("missing HEAD limit directive %q", directive)
		}
	}
	if !strings.Contains(values["http.server"], "client_body_early_read $read_head_body;\nif ($head_too_large) { return 413; }") {
		t.Error("expected a HEAD size check after early body reading")
	}
}

func TestHeadLimitRequiresStandalone(t *testing.T) {
	cfg := productionConfig("managed")
	cfg["mcp-registry:gatewayLimitHeadRequests"] = "true"
	err := pulumi.RunErr(Validate, pulumi.WithMocks("test", "prod", mocks{}), func(i *pulumi.RunInfo) { i.Config = cfg })
	if err == nil || !strings.Contains(err.Error(), "gatewayLimitHeadRequests") {
		t.Fatalf("expected standalone validation error, got %v", err)
	}
}

func TestGrafanaGatewayRejectsUnsafePhases(t *testing.T) {
	for _, tc := range []struct{ mode, phase string }{{"standalone", "typo"}, {"managed", "prepare"}, {"adopt", "isolated"}} {
		cfg := productionConfig(tc.mode)
		cfg["mcp-registry:gatewayGrafanaPhase"] = tc.phase
		err := pulumi.RunErr(Validate, pulumi.WithMocks("test", "prod", mocks{}), func(i *pulumi.RunInfo) { i.Config = cfg })
		if err == nil {
			t.Fatal("accepted", tc)
		}
	}
}
