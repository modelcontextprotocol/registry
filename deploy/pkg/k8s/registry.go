package k8s

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	v1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/helm/v3"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	networkingv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/networking/v1"
	policyv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/policy/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"

	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/k8s/gatewaycanary"
	"github.com/modelcontextprotocol/registry/deploy/infra/pkg/providers"
)

// getGitCommitHash returns the current git commit hash
func getGitCommitHash() string {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	output, err := cmd.Output()
	if err != nil {
		// Fallback to a default value if git command fails
		return "unknown"
	}
	return strings.TrimSpace(string(output))
}

// stagingImage permits an explicit diagnostic pin; normal CI supplies its build
// digest without persisting a freeze in stack configuration. Production ignores it.
func stagingImage(conf *config.Config) string {
	if image := conf.Get("stagingImage"); image != "" {
		return image
	}
	return os.Getenv("REGISTRY_STAGING_IMAGE")
}

var imageDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Pins are keyed by the complete tagged reference so subsequent promotions and
// rollbacks cannot accidentally select a different release's image.
func productionImage(conf *config.Config, repository string) (string, error) {
	ref := repository + ":" + conf.Require("imageTag")
	var pins map[string]string
	if err := conf.GetObject("productionImageDigests", &pins); err != nil {
		return "", fmt.Errorf("read productionImageDigests: %w", err)
	}
	digest, ok := pins[ref]
	if !ok {
		return ref, nil
	}
	if !imageDigestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid production image digest for %s", ref)
	}
	return ref + "@" + digest, nil
}

type RegistryResources struct {
	Service    *corev1.Service
	Deployment *v1.Deployment
}

// DeployMCPRegistry deploys the MCP Registry to the Kubernetes cluster.
func DeployMCPRegistry(ctx *pulumi.Context, cluster *providers.ProviderInfo, environment string, ingressNginx *helm.Chart, pgCluster *apiextensions.CustomResource) (*RegistryResources, error) {
	conf := config.New(ctx, "mcp-registry")
	githubClientId := conf.Require("githubClientId")
	publicURL := "https://" + environment + ".registry.modelcontextprotocol.io"
	if environment == "prod" {
		publicURL = "https://registry.modelcontextprotocol.io"
	}

	const registryRepository = "ghcr.io/modelcontextprotocol/registry"
	image := registryRepository + ":main"
	var rolloutAnnotations pulumi.StringMapInput
	if environment == "prod" {
		var err error
		image, err = productionImage(conf, registryRepository)
		if err != nil {
			return nil, err
		}
	} else {
		// A new commit can deploy a new build under the same non-production tag.
		rolloutCommit := conf.Get("registryRolloutCommit")
		if rolloutCommit == "" {
			rolloutCommit = getGitCommitHash()
		}
		rolloutAnnotations = pulumi.StringMap{
			"registry.modelcontextprotocol.io/deployCommit": pulumi.String(rolloutCommit),
		}
	}

	if environment == coordinatedEnvironment {
		if pinned := stagingImage(conf); pinned != "" {
			image = pinned
		}
	}

	registryCPURequest := "100m"
	spreadConstraint := &corev1.TopologySpreadConstraintArgs{
		MaxSkew:           pulumi.Int(1),
		TopologyKey:       pulumi.String("kubernetes.io/hostname"),
		WhenUnsatisfiable: pulumi.String("ScheduleAnyway"),
		LabelSelector: &metav1.LabelSelectorArgs{
			MatchLabels: pulumi.StringMap{"app": pulumi.String("mcp-registry")},
		},
	}
	if environment == "prod" || environment == "staging" {
		registryCPURequest = "250m"
		// Count each revision separately so removing old pods after a rolling
		// update cannot leave both new replicas on the same node. Unlike required
		// anti-affinity, maxSkew=1 still allows a surge pod on a two-node cluster.
		spreadConstraint.WhenUnsatisfiable = pulumi.String("DoNotSchedule")
		spreadConstraint.MatchLabelKeys = pulumi.StringArray{pulumi.String("pod-template-hash")}
		spreadConstraint.NodeTaintsPolicy = pulumi.String("Honor")
	}
	if request := conf.Get("registryCPURequest"); request != "" {
		registryCPURequest = request
	}

	secrets := pulumi.StringMap{
		"GITHUB_CLIENT_SECRET": conf.RequireSecret("githubClientSecret"),
		"JWT_PRIVATE_KEY":      conf.RequireSecret("jwtPrivateKey"),
	}
	googleAdminLogin, adminEnv, err := adminLogin(conf, environment, secrets, pulumi.String("mcp-registry-secrets"))
	if err != nil {
		return nil, err
	}

	// Create Secret with sensitive configuration
	secret, err := corev1.NewSecret(ctx, "mcp-registry-secrets", &corev1.SecretArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry-secrets"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
		},
		StringData: secrets,
		Type:       pulumi.String("Opaque"),
	}, pulumi.Provider(cluster.Provider))
	if err != nil {
		return nil, err
	}

	coordinatedCapacity := conf.GetBool("coordinatedCapacity")
	deploymentOptions := []pulumi.ResourceOption{pulumi.Provider(cluster.Provider)}
	if conf.GetBool("moderationPreview") {
		signingSecret, err := deploySweepSigningSecret(ctx, cluster, conf)
		if err != nil {
			return nil, fmt.Errorf("configure sweep signing key: %w", err)
		}
		deploymentOptions = append(deploymentOptions, pulumi.DependsOn([]pulumi.Resource{signingSecret}))
		adminEnv = append(adminEnv, sweepSigningEnv())
	}
	maxSurge, maxUnavailable := 1, 0
	replicaCount, appAutoscaling := registryCapacitySettings(ctx)
	var minReadySeconds, terminationGraceSeconds pulumi.IntPtrInput
	var appAffinity corev1.AffinityPtrInput
	if phase := conf.Get("productionAppScaling"); phase == "prepare" || phase == "enabled" {
		// A replacement must remain Ready longer than a normal termination window.
		// This limits routine rollout overlap; unreachable nodes still need operator review.
		minReadySeconds, terminationGraceSeconds = pulumi.IntPtr(35), pulumi.IntPtr(30)
		// Each extra app needs a different worker, including across revisions.
		// Zero surge allows rolling replacement at the worker ceiling.
		appAffinity = &corev1.AffinityArgs{PodAntiAffinity: &corev1.PodAntiAffinityArgs{
			RequiredDuringSchedulingIgnoredDuringExecution: corev1.PodAffinityTermArray{&corev1.PodAffinityTermArgs{
				TopologyKey:   pulumi.String("kubernetes.io/hostname"),
				LabelSelector: &metav1.LabelSelectorArgs{MatchLabels: pulumi.StringMap{"app": pulumi.String("mcp-registry")}},
			}},
		}}
	}
	if conf.GetBool("productionPackedPlacement") {
		// Prefer separate workers, but allow two apps to share when consolidating.
		// The validated 1200m request plus worker/system reservations prevents
		// a third app on the current e2-standard-4 workers.
		appAffinity = &corev1.AffinityArgs{PodAntiAffinity: &corev1.PodAntiAffinityArgs{
			PreferredDuringSchedulingIgnoredDuringExecution: corev1.WeightedPodAffinityTermArray{&corev1.WeightedPodAffinityTermArgs{
				Weight: pulumi.Int(100),
				PodAffinityTerm: &corev1.PodAffinityTermArgs{
					TopologyKey:   pulumi.String("kubernetes.io/hostname"),
					LabelSelector: &metav1.LabelSelectorArgs{MatchLabels: pulumi.StringMap{"app": pulumi.String("mcp-registry")}},
				},
			}},
		}}
	}
	poolEnv := corev1.EnvVarArray{}
	var lifecycle corev1.LifecyclePtrInput
	if coordinatedCapacity {
		// Keep serving while gateways drop the terminating endpoint. A native
		// sleep needs no shell in the image. Leave 10s for server.Shutdown
		// plus 2s of headroom inside the pod's 30s grace period.
		lifecycle = &corev1.LifecycleArgs{
			PreStop: &corev1.LifecycleHandlerArgs{
				Sleep: &corev1.SleepActionArgs{Seconds: pulumi.Int(18)},
			},
		}
		maxSurge, maxUnavailable = 0, 1
	}
	if appAutoscaling {
		// HPA owns the live count; keep the steady-state connection budget
		// at most 120 across four legacy or six sync-profile apps. Terminating pods may overlap.
		deploymentOptions = append(deploymentOptions, pulumi.IgnoreChanges([]string{"spec.replicas"}))
		maxSurge, maxUnavailable = 0, 1
	}
	if environment == coordinatedEnvironment && gatewaycanary.Compact(ctx) {
		// Compact staging has one serving pod. Keep it until the replacement
		// is ready and the Gateway has had time to pick up the new endpoint.
		maxSurge, maxUnavailable = 1, 0
		minReadySeconds = pulumi.IntPtr(10)
	}
	if appAutoscaling || conf.Get("productionAppScaling") == "prepare" {
		poolMaximum := "30"
		if conf.Get("productionSyncCapacity") != "" {
			poolMaximum = "20"
		}
		poolEnv = corev1.EnvVarArray{
			&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_DATABASE_MAX_CONNECTIONS"), Value: pulumi.String(poolMaximum)},
			&corev1.EnvVarArgs{Name: pulumi.String("MCP_REGISTRY_DATABASE_MIN_CONNECTIONS"), Value: pulumi.String("5")},
		}
	}

	// Omission preserves existing pod templates during infrastructure-only
	// applies. Set explicitly when activating or rolling back prepared reads.
	if conf.Get("preparedListingJSON") != "" {
		poolEnv = append(poolEnv, &corev1.EnvVarArgs{
			Name:  pulumi.String("MCP_REGISTRY_PREPARED_LISTING_JSON"),
			Value: pulumi.String(strconv.FormatBool(conf.GetBool("preparedListingJSON"))),
		})
	}
	var readerAccount pulumi.StringPtrInput
	if conf.GetBool("enableAICatalog") {
		poolEnv = append(poolEnv, &corev1.EnvVarArgs{
			Name:  pulumi.String("MCP_REGISTRY_ENABLE_AI_CATALOG"),
			Value: pulumi.String("true"),
		})
	}
	if conf.GetBool("enableAICatalog") && conf.GetBool("sharedAICatalog") {
		if cluster.CatalogAccess == nil {
			return nil, fmt.Errorf("sharedAICatalog requires a private catalog bucket and workload identity")
		}
		publisher, reader, err := deployCatalogPublisher(ctx, cluster, image, pgCluster)
		if err != nil {
			return nil, err
		}
		deploymentOptions = append(deploymentOptions, pulumi.DependsOn([]pulumi.Resource{publisher}))
		readerAccount = reader.Metadata.Name()
		poolEnv = append(poolEnv, catalogBucketEnv(cluster.CatalogAccess))
	}
	// Omission leaves the registry's default, which reports and does not refuse.
	checkMode, modeErr := malwareCheckMode(ctx)
	if modeErr != nil {
		return nil, modeErr
	}
	if checkMode != "" {
		poolEnv = append(poolEnv, &corev1.EnvVarArgs{
			Name:  pulumi.String("MCP_REGISTRY_MALWARE_CHECK_MODE"),
			Value: pulumi.String(checkMode),
		})
	}

	// Create Deployment
	deployment, err := v1.NewDeployment(ctx, "mcp-registry", &v1.DeploymentArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
		},
		Spec: &v1.DeploymentSpecArgs{
			Replicas:        pulumi.Int(replicaCount),
			MinReadySeconds: minReadySeconds,
			Strategy: &v1.DeploymentStrategyArgs{
				Type: pulumi.String("RollingUpdate"),
				RollingUpdate: &v1.RollingUpdateDeploymentArgs{
					MaxUnavailable: pulumi.IntPtr(maxUnavailable),
					MaxSurge:       pulumi.IntPtr(maxSurge),
				},
			},
			Selector: &metav1.LabelSelectorArgs{
				MatchLabels: pulumi.StringMap{
					"app": pulumi.String("mcp-registry"),
				},
			},
			Template: &corev1.PodTemplateSpecArgs{
				Metadata: &metav1.ObjectMetaArgs{
					Labels: pulumi.StringMap{
						"app": pulumi.String("mcp-registry"),
					},
					Annotations: rolloutAnnotations,
				},
				Spec: &corev1.PodSpecArgs{
					ServiceAccountName:            readerAccount,
					Affinity:                      appAffinity,
					TerminationGracePeriodSeconds: terminationGraceSeconds,
					TopologySpreadConstraints:     corev1.TopologySpreadConstraintArray{spreadConstraint},
					NodeSelector:                  workerNodeSelector(ctx),
					Containers: corev1.ContainerArray{
						&corev1.ContainerArgs{
							Name:            pulumi.String("mcp-registry"),
							Image:           pulumi.String(image),
							ImagePullPolicy: pulumi.String("Always"),
							Lifecycle:       lifecycle,
							Ports: corev1.ContainerPortArray{
								&corev1.ContainerPortArgs{
									ContainerPort: pulumi.Int(8080),
									Name:          pulumi.String("http"),
								},
							},
							Env: append(corev1.EnvVarArray{
								&corev1.EnvVarArgs{
									Name: pulumi.String("MCP_REGISTRY_DATABASE_URL"),
									ValueFrom: &corev1.EnvVarSourceArgs{
										SecretKeyRef: &corev1.SecretKeySelectorArgs{
											Name: pgCluster.Metadata.Name().ApplyT(func(name *string) string {
												if name == nil {
													return "registry-pg-app"
												}
												return *name + "-app"
											}).(pulumi.StringOutput),
											Key: pulumi.String("uri"),
										},
									},
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_GITHUB_CLIENT_ID"),
									Value: pulumi.String(githubClientId),
								},
								&corev1.EnvVarArgs{
									Name: pulumi.String("MCP_REGISTRY_GITHUB_CLIENT_SECRET"),
									ValueFrom: &corev1.EnvVarSourceArgs{
										SecretKeyRef: &corev1.SecretKeySelectorArgs{
											Name: secret.Metadata.Name(),
											Key:  pulumi.String("GITHUB_CLIENT_SECRET"),
										},
									},
								},
								&corev1.EnvVarArgs{
									Name: pulumi.String("MCP_REGISTRY_JWT_PRIVATE_KEY"),
									ValueFrom: &corev1.EnvVarSourceArgs{
										SecretKeyRef: &corev1.SecretKeySelectorArgs{
											Name: secret.Metadata.Name(),
											Key:  pulumi.String("JWT_PRIVATE_KEY"),
										},
									},
								},
								// Google Cloud Identity OIDC for admin access, unless adminEnv turns on GitHub
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_ENABLED"),
									Value: pulumi.String(strconv.FormatBool(googleAdminLogin)),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_ISSUER"),
									Value: pulumi.String("https://accounts.google.com"),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_CLIENT_ID"),
									Value: pulumi.String("32555940559.apps.googleusercontent.com"),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_EXTRA_CLAIMS"),
									Value: pulumi.String(`[{"hd":"modelcontextprotocol.io"}]`),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_EDIT_PERMISSIONS"),
									Value: pulumi.String("*"),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_OIDC_PUBLISH_PERMISSIONS"),
									Value: pulumi.String("*"),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_GITHUB_OIDC_AUDIENCE"),
									Value: pulumi.String(publicURL),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_DOMAIN_AUTH_URL"),
									Value: pulumi.String(publicURL),
								},
								&corev1.EnvVarArgs{
									Name:  pulumi.String("MCP_REGISTRY_REQUIRE_BOUND_DOMAIN_PROOFS"),
									Value: pulumi.String(strconv.FormatBool(conf.GetBool("requireBoundDomainProofs"))),
								},
							}, append(adminEnv, poolEnv...)...),
							// StartupProbe protects the DB-retry budget in cmd/registry/main.go:
							// 30 × 5s = 150s allowed before liveness/readiness take over, which
							// covers the worst-case retry budget (8 attempts × 10s + ~40s sleep).
							StartupProbe: &corev1.ProbeArgs{
								HttpGet: &corev1.HTTPGetActionArgs{
									Path: pulumi.String("/v0/health"),
									Port: pulumi.Int(8080),
								},
								PeriodSeconds:    pulumi.Int(5),
								FailureThreshold: pulumi.Int(30),
								TimeoutSeconds:   pulumi.Int(3),
							},
							LivenessProbe: &corev1.ProbeArgs{
								HttpGet: &corev1.HTTPGetActionArgs{
									Path: pulumi.String("/v0/health"),
									Port: pulumi.Int(8080),
								},
								InitialDelaySeconds: pulumi.Int(30),
								TimeoutSeconds:      pulumi.Int(5),
							},
							ReadinessProbe: &corev1.ProbeArgs{
								HttpGet: &corev1.HTTPGetActionArgs{
									Path: pulumi.String("/v0/health"),
									Port: pulumi.Int(8080),
								},
								InitialDelaySeconds: pulumi.Int(5),
								TimeoutSeconds:      pulumi.Int(3),
							},
							Resources: &corev1.ResourceRequirementsArgs{
								// Memory was 256Mi/512Mi when pgxpool MaxConns was 30. After
								// #1221 doubled MaxConns to 60 per pod, peak per-pod memory
								// shifted from ~330MB to ~450MB under scraper load and one
								// pod was OOMKilled at 17:01 UTC on 2026-04-29. pgxpool keeps
								// per-connection state (prepared statement cache, scratch
								// buffers, row iteration state) so memory scales roughly
								// linearly with the connection count. Doubled both request
								// and limit to match.
								Requests: pulumi.StringMap{
									"memory": pulumi.String("512Mi"),
									"cpu":    pulumi.String(registryCPURequest),
								},
								Limits: pulumi.StringMap{
									"memory": pulumi.String("1Gi"),
								},
							},
						},
					},
				},
			},
		},
	}, deploymentOptions...)
	if err != nil {
		return nil, err
	}

	if appAutoscaling {
		if err := deployRegistryAutoscaler(ctx, cluster.Provider); err != nil {
			return nil, err
		}
	}

	// Idle staging permits eviction of its singleton so workers can consolidate.
	minimumAvailable := 1
	if conf.GetBool("stagingIdleCapacity") {
		minimumAvailable = 0
	}
	// Keep at least one registry pod available during voluntary disruptions
	// (node drains, evictions, etc.) so a synchronized eviction can't take both
	// pods down at once.
	_, err = policyv1.NewPodDisruptionBudget(ctx, "mcp-registry", &policyv1.PodDisruptionBudgetArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
		},
		Spec: &policyv1.PodDisruptionBudgetSpecArgs{
			MinAvailable: pulumi.Int(minimumAvailable),
			Selector: &metav1.LabelSelectorArgs{
				MatchLabels: pulumi.StringMap{
					"app": pulumi.String("mcp-registry"),
				},
			},
		},
	}, pulumi.Provider(cluster.Provider))
	if err != nil {
		return nil, err
	}

	// Create Service
	service, err := corev1.NewService(ctx, "mcp-registry", &corev1.ServiceArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
		},
		Spec: &corev1.ServiceSpecArgs{
			Selector: pulumi.StringMap{
				"app": pulumi.String("mcp-registry"),
			},
			Ports: corev1.ServicePortArray{
				&corev1.ServicePortArgs{
					Port:       pulumi.Int(80),
					TargetPort: pulumi.Int(8080),
					Name:       pulumi.String("http"),
				},
			},
			Type: pulumi.String("ClusterIP"),
		},
	}, pulumi.Provider(cluster.Provider))
	if err != nil {
		return nil, err
	}

	if err := deployMalwareSweep(ctx, cluster, image, service); err != nil {
		return nil, err
	}

	if gatewaycanary.Standalone(ctx) {
		ctx.Export("ingressHosts", pulumi.ToStringArray(gatewaycanary.RegistryHosts(ctx)))
		return &RegistryResources{Service: service, Deployment: deployment}, nil
	}
	// Create Ingress
	hosts := []string{
		environment + ".registry.modelcontextprotocol.io",
	}

	// Add root domain for prod environment
	if environment == "prod" {
		hosts = append(hosts, "registry.modelcontextprotocol.io")
	}

	ingress, err := networkingv1.NewIngress(ctx, "mcp-registry", &networkingv1.IngressArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
			Annotations: certificateIngressAnnotations(ctx, pulumi.StringMap{

				"kubernetes.io/ingress.class": pulumi.String("nginx"),
				// Rate limiting to protect against abuse. The exact bulk-list paths get a
				// separate, higher budget below; all other routes retain this limit.
				// Allows 180 requests/minute (3 req/sec avg), with bursts up to 540 requests.
				// Status code 429 is set globally via NGINX ConfigMap (per-Ingress annotation doesn't work).
				"nginx.ingress.kubernetes.io/limit-rpm":              pulumi.String("180"),
				"nginx.ingress.kubernetes.io/limit-burst-multiplier": pulumi.String("3"),
			}),
		},
		Spec: &networkingv1.IngressSpecArgs{
			Tls: networkingv1.IngressTLSArray{
				&networkingv1.IngressTLSArgs{
					Hosts:      pulumi.ToStringArray(hosts),
					SecretName: pulumi.Sprintf("mcp-registry-%s-tls", environment),
				},
			},
			Rules: pulumi.ToStringArray(hosts).ToStringArrayOutput().ApplyT(func(hosts []string) networkingv1.IngressRuleArray {
				rules := make(networkingv1.IngressRuleArray, 0, len(hosts))
				for _, host := range hosts {
					rules = append(rules, &networkingv1.IngressRuleArgs{
						Host: pulumi.String(host),
						Http: &networkingv1.HTTPIngressRuleValueArgs{
							Paths: networkingv1.HTTPIngressPathArray{
								&networkingv1.HTTPIngressPathArgs{
									Path:     pulumi.String("/"),
									PathType: pulumi.String("Prefix"),
									Backend: &networkingv1.IngressBackendArgs{
										Service: &networkingv1.IngressServiceBackendArgs{
											Name: service.Metadata.Name().Elem(),
											Port: &networkingv1.ServiceBackendPortArgs{
												Number: pulumi.Int(80),
											},
										},
									},
								},
							},
						},
					})
				}
				return rules
			}).(networkingv1.IngressRuleArrayOutput),
		},
	}, pulumi.Provider(cluster.Provider), pulumi.DependsOnInputs(ingressNginx.Ready))
	if err != nil {
		return nil, err
	}

	// Bulk registry consumers paginate the complete server list. Production
	// traffic analysis on 2026-08-06 showed legitimate consumers sustaining
	// roughly 10 requests/second per source IP while the catch-all Ingress only
	// allowed 3 requests/second per controller replica. That caused NGINX to
	// reject healthy pagination requests before they reached the application.
	// The ingress controller caches these exact public paths for 30 seconds, so
	// the higher client budget does not translate into the same increase in
	// application and database load.
	//
	// ingress-nginx merges different paths for the same host across Ingress
	// resources and applies each resource's annotations only to its own paths.
	// Keep the canonical list endpoints on exact paths so publish, auth, edit,
	// status, and individual-server reads remain protected by the lower limit.
	_, err = networkingv1.NewIngress(ctx, "mcp-registry-bulk-read", &networkingv1.IngressArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("mcp-registry-bulk-read"),
			Namespace: pulumi.String("default"),
			Labels: pulumi.StringMap{
				"app":         pulumi.String("mcp-registry"),
				"environment": pulumi.String(environment),
			},
			Annotations: pulumi.StringMap{
				// ingress-nginx disables response buffering by default, but NGINX
				// needs it to populate the on-disk proxy cache for these paths.
				"nginx.ingress.kubernetes.io/proxy-buffering": pulumi.String("on"),
				// Limits are maintained independently by each ingress-nginx replica.
				// At two production replicas this permits up to 1,200 requests/minute
				// per source IP, while a single replica still accommodates the observed
				// 10 requests/second pagination rate.
				"nginx.ingress.kubernetes.io/limit-rpm":              pulumi.String("600"),
				"nginx.ingress.kubernetes.io/limit-burst-multiplier": pulumi.String("3"),
			},
		},
		Spec: &networkingv1.IngressSpecArgs{
			IngressClassName: pulumi.String("nginx"),
			Rules: pulumi.ToStringArray(hosts).ToStringArrayOutput().ApplyT(func(hosts []string) networkingv1.IngressRuleArray {
				rules := make(networkingv1.IngressRuleArray, 0, len(hosts))
				for _, host := range hosts {
					rules = append(rules, &networkingv1.IngressRuleArgs{
						Host: pulumi.String(host),
						Http: &networkingv1.HTTPIngressRuleValueArgs{
							Paths: networkingv1.HTTPIngressPathArray{
								// Exact prevents the higher budget from applying to edit/status
								// subpaths. The v0.1 dot is accepted because ingress.go disables
								// strict path validation for this controller.
								&networkingv1.HTTPIngressPathArgs{
									Path:     pulumi.String("/v0/servers"),
									PathType: pulumi.String("Exact"),
									Backend: &networkingv1.IngressBackendArgs{
										Service: &networkingv1.IngressServiceBackendArgs{
											Name: service.Metadata.Name().Elem(),
											Port: &networkingv1.ServiceBackendPortArgs{
												Number: pulumi.Int(80),
											},
										},
									},
								},
								&networkingv1.HTTPIngressPathArgs{
									Path:     pulumi.String("/v0.1/servers"),
									PathType: pulumi.String("Exact"),
									Backend: &networkingv1.IngressBackendArgs{
										Service: &networkingv1.IngressServiceBackendArgs{
											Name: service.Metadata.Name().Elem(),
											Port: &networkingv1.ServiceBackendPortArgs{
												Number: pulumi.Int(80),
											},
										},
									},
								},
							},
						},
					})
				}
				return rules
			}).(networkingv1.IngressRuleArrayOutput),
		},
	}, pulumi.Provider(cluster.Provider), pulumi.DependsOnInputs(ingressNginx.Ready))
	if err != nil {
		return nil, err
	}

	ctx.Export("ingressHosts", ingress.Spec.Rules().ApplyT(func(rules []networkingv1.IngressRule) []string {
		hosts := make([]string, 0, len(rules))
		for _, rule := range rules {
			hosts = append(hosts, *rule.Host)
		}
		return hosts
	}))

	return &RegistryResources{Service: service, Deployment: deployment}, nil
}
