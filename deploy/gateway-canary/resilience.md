# Gateway resilience

## Workers and diagnostics

The standalone proxy runs two NGINX workers. A second worker can accept new
connections during a stall. Existing connections remain attached to their
worker, so a successful readiness check can hide failures. Compare client
errors and slow responses with the access log fields `proxy_pod`, `worker_pid`,
`protocol`, `declared_length` and `request_bytes`. The PID is local to a pod and
can change during a reload. These extra fields stay out of metric labels.

An isolated staging test used the deployed image and a local HTTPS fixture
path. Both configurations completed 20,400 requests each at 150 and 350 RPS.
Pausing one worker for 25 seconds caused 941 client errors per 1,000 attempts
with one worker and 399 and 449 in two trials with two workers. All readiness
probes passed in the two-worker trials. The synthetic pause tests worker
redundancy. It cannot identify what triggered a real stall.

After deployment, verify two worker processes per pod and check the
[stall alert](../README.md#gateway-stalls), pod memory, upstream connections,
CPU and scaling through a traffic peak. The idle upstream pool still allows
320 connections per worker per backend. A second worker doubles that ceiling.
Revert the worker count independently if memory pressure or tail latency rises.
The [original qualification](standalone-validation.md) remains historical.

## Read requests

Both hosted stacks enable `mcp-registry:gatewayLimitHeadRequests`. Registry
and Grafana return 413 before proxying a HEAD request over **100,000 bytes**.
The cap uses NGINX's `$request_length`, which includes the request line,
headers and body. A HEAD request can still query a resource of any size.

The gateway uses [client_body_early_read](https://nginx.org/en/docs/http/ngx_http_core_module.html#client_body_early_read)
for HEAD only, so the check also sees data sent without Content-Length.
NGINX can buffer the body to disk before deciding. The existing 1 MiB body
limit still applies. Staging also enables `mcp-registry:gatewayRejectReadBodies`.
After the size check, this rule returns 400 for GET and HEAD requests that
declare a positive Content-Length. Production leaves that separate rule off.

After rollout, check `request_bytes`, `declared_length`, `protocol` and
`upstream` for HEAD responses with status 413. Check gateway CPU and readiness
during bursts because reading requests still costs work. To roll back the cap
in one environment, disable `gatewayLimitHeadRequests` in that stack and redeploy.

## Move Grafana onto separate proxy pods

The default configuration continues to serve both hostnames on the existing
public IP. Each environment can migrate independently. Use the normal reviewed
Pulumi preview and deployment workflow throughout. Start in compact staging.

The dedicated proxy uses spare capacity on existing workers. Its non-preempting
`registry-edge-grafana-spare` PriorityClass has value -50, below the
[GKE scale-up threshold](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/capacity-provisioning)
of -10. Pending proxy pods won't trigger new nodes. Registry workloads retain
their normal priority and autoscaling. Both gateways share the controller,
worker nodes and monitoring pipeline.

Production prefers to spread the two proxies but can place both on one worker.
A worker failure or preemption can temporarily take Grafana offline. Check
worker reservations with `kubectl describe nodes -l registry-role=worker`.

Grafana uses fixed replicas without an HPA. With `maxSurge: 1` and
`maxUnavailable: 0`, a replacement must be available before Kubernetes
drains an old replica. If spare capacity is tight, the rollout can wait.
Allow for draining pods to keep their reservations until they exit.

| Environment | Fixed replicas | Total requests (CPU, memory, ephemeral storage) | With one full revision draining |
| --- | ---: | --- | --- |
| Compact staging | 1 | 100m, 256 MiB, 2 GiB | 200m, 512 MiB, 4 GiB |
| Production | 2 | 200m, 1 GiB, 4 GiB | 400m, 2 GiB, 8 GiB |

In staging, two production-sized test proxies served all 360 probes without
adding a worker. A concurrent catalog publisher rollout preempted one proxy,
and we observed one registry 503 during the overlap. Use the
[normal deployment order](../README.md#rollout-order) and keep manual proxy
tests separate from application releases.

1. Set `mcp-registry:gatewayGrafanaPhase` to `prepare`. Check the preview for
   the PriorityClass, one additional protected regional IPv4 reservation and a dedicated
   `registry-edge-grafana` Gateway with its own NginxProxy. Gateway Fabric
   creates a billable external LoadBalancer Service. Verify that the registry
   Service, address, node ports and certificate names remain unchanged.
2. After applying, get the stack output `grafanaGatewayIP`. Check the new
   Service address and ready endpoints, Gateway Programmed condition, route
   Accepted and ResolvedRefs conditions and policy status in `ingress-nginx`.
   Confirm that the two Services select disjoint pods. Verify the Grafana
   pods have priority -50 and all replicas are ready on existing workers.
   If any remain pending, keep DNS on the shared gateway. Verify TLS, HTTP
   redirects and login on **both** addresses before changing DNS. Substitute
   the environment's Grafana hostname and new IP below.

   ```sh
   curl --resolve "$host:443:$ip" -fsS "https://$host/api/health"
   curl --resolve "$host:443:$ip" -fsS -o /dev/null "https://$host/login"
   curl --resolve "$host:80:$ip" -sSI "http://$host/login"
   ```

3. Change only Grafana DNS to the new IP. Keep `prepare` through the old DNS
   TTL and connection drain. Both addresses serve the same Grafana route
   and certificate. The [HTTP-01 solver](https://cert-manager.io/docs/configuration/acme/http01/)
   for the exact Grafana name attaches challenge routes to both gateways.
   Check the external login flow, metrics and logs. Run `native_acme.py` in
   staging to verify issuance and renewal. For production verification run
   `python3 deploy/scripts/probe_production_gateway.py --grafana-ip "$ip"`
   from the repository root.
4. Only after DNS converges and the old endpoint stops receiving Grafana
   traffic, set the phase to `isolated`. This removes the old Grafana listener,
   route attachment and redirect hostname. Grafana challenges now use only
   its dedicated gateway. Repeat the checks, including both registry aliases.

To roll back, restore `prepare` and verify the original endpoint **before**
reverting DNS. Keep both paths live through DNS convergence. Leave the phase
in `prepare` while investigating. Retiring the second load balancer requires
a separate teardown review, including the protected IP reservation. Removing
the flag prematurely can interrupt access or leave a protected resource.
