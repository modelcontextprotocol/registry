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

Staging enables `mcp-registry:gatewayRejectReadBodies`. Production records
diagnostics first. The policy returns 400 for GET and HEAD with a declared
positive Content-Length on either gateway. Zero or absent lengths pass, as
do writes. The rule cannot determine the size of an undeclared body.
The existing 1 MiB body limit stays in place. Total logged request bytes
include headers, so a large record alone cannot predict a rejection.

Check normal API reads, login, Grafana assets, publishing and HTTP-01 renewal
on staging. Review declared lengths and 400s by route and protocol before
setting the same flag in production. Disable the flag to roll back the rule.
The ordinary access-log sampling policy still applies.

## Move Grafana onto separate proxy pods

The default configuration continues to serve both hostnames on the existing
public IP. Each environment can migrate independently. Use the normal reviewed
Pulumi preview and deployment workflow throughout. Start in compact staging.

1. Set `mcp-registry:gatewayGrafanaPhase` to `prepare`. Check the preview for
   one additional protected regional IPv4 reservation and a dedicated
   `registry-edge-grafana` Gateway with its own NginxProxy. Gateway Fabric
   creates a billable external LoadBalancer Service. Verify that the registry
   Service, address, node ports and certificate names remain unchanged.
   Budget for one extra proxy in staging (100m CPU, 256 MiB) and two to four
   in production (200m CPU, 512 MiB each). These are initial requests. Both
   gateways still share the controller, worker nodes and monitoring pipeline.
2. After applying, get the stack output `grafanaGatewayIP`. Check the new
   Service address and ready endpoints, Gateway Programmed condition, route
   Accepted and ResolvedRefs conditions and policy status in `ingress-nginx`.
   Confirm that the two Services select disjoint pods. Verify TLS, HTTP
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
