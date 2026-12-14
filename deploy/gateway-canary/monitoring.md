# Canary monitoring contract

The existing VictoriaMetrics/vmagent/Grafana stack remains the monitoring backend.
These changes use the existing single-threaded Vector DaemonSet, with unchanged
CPU/memory requests and limits. Canary node autoscaling is capped at the existing
two nodes. Managed GKE upgrades retain their existing temporary surge policy.

## Log reconstruction

Vector reconstructs CRI `P`/`F` fragments **before** looking for the access-record
marker. Groups are separated by file and stream; concatenation adds no bytes.
Complete records flush immediately. Incomplete groups expire after five seconds
or four fragments and increment `registry_gateway_canary_cri_errors_total`.
GKE emits fragments up to 256 KiB plus their CRI envelope. The file source
allows 262,400 bytes per fragment (payload plus envelope), bounding buffered
messages to 1,049,600 bytes per active file/stream group. This is not an unbounded
log buffer. A missing tail cannot be recovered; it is reported instead of counted
as an HTTP request. Vector's internal error/discard counters must also be monitored.

This closes ordinary runtime splitting, including a split within the JSON kind
marker. It does not introduce durable partial-message buffers or exactly-once
delivery across a collector crash/node loss. Existing file checkpoints survive
same-node replacement; counters reset with the process.

## Timing semantics

The existing `upstream_duration_seconds`, `upstream_connect_seconds` and
`upstream_header_seconds` histograms keep their original single-numeric semantics.
This matches ingress-nginx's `tonumber(...)` collection: missing values and timing
lists do not produce observations. See the pinned
[ingress-nginx monitor source](https://github.com/kubernetes/ingress-nginx/blob/controller-v1.15.1/rootfs/etc/nginx/lua/monitor.lua).

New `upstream_all_attempts_seconds`, `connect_all_attempts_seconds` and
`header_all_attempts_seconds` histograms record one observation per client request
with at least one measured timing. Each observation sums numeric timings across
comma-separated attempts and colon-separated upstream groups. Missing `-` and empty-string values (including cache hits)
are omitted, never replaced with zero. All-missing timings produce no observation;
an invalid or negative token suppresses that field's aggregate and increments one
`upstream_timing_errors_total` per affected record. Background refresh requests
remain separate from client latency histograms.

`multi_upstream_requests_total` counts requests whose upstream response timing
contains multiple entries. This includes retries **and upstream-group redirects**,
not just retries. Summed upstream times describe measured upstream work, not
end-to-end client latency; use `request_duration_seconds` for the latter.
See [NGINX upstream variables](https://nginx.org/en/docs/http/ngx_http_upstream_module.html#variables).
All metric names above have the `registry_gateway_canary_` prefix.

## Query mapping

Canary queries select `traffic="registry"` or `traffic="grafana"`. Synthetic
records select `traffic="fixture"` and must not be mixed into application alerts.
Use `rate`/`increase` for counters, rather than summing raw values from historical
exporters. Labels such as ingress name are not interchangeable with the canary's
bounded route categories.

| Existing ingress metric | Canary equivalent | Meaning |
| --- | --- | --- |
| `nginx_ingress_controller_requests` | `registry_gateway_canary_requests_total` | Client requests; group by status/method/route as needed |
| `nginx_ingress_controller_request_duration_seconds` | `registry_gateway_canary_request_duration_seconds` | Client request duration, including cache hits |
| `nginx_ingress_controller_request_size` | `registry_gateway_canary_request_bytes` | Request bytes |
| `nginx_ingress_controller_response_size` | `registry_gateway_canary_response_bytes` | Total bytes sent, including headers |
| `nginx_ingress_controller_response_duration_seconds` | `registry_gateway_canary_upstream_duration_seconds` | Single-numeric upstream duration |
| `nginx_ingress_controller_connect_duration_seconds` | `registry_gateway_canary_upstream_connect_seconds` | Single-numeric upstream connect time |
| `nginx_ingress_controller_header_duration_seconds` | `registry_gateway_canary_upstream_header_seconds` | Single-numeric upstream header time |

The canary dashboard additionally exposes cache outcomes, background refreshes,
multi-upstream timings, parser/CRI/timing errors, missing byte fields and Vector
internal errors/discards. Its scrape-health panel must be checked alongside
error rates: a disappeared exporter must not look like zero errors.

### AI Catalog traffic

On **Registry Gateway Canary**, select `traffic=registry`. Vector assigns
`route="ai_catalog"` to the exact path `/.well-known/ai-catalog.json` after
removing the query string. Earlier requests remain under `other`. The panels
include monitoring probes and use rolling 15-minute windows.

- **Downloads** separates GET 200 responses from GET 206 range requests.
  A client can disconnect before receiving the full body.
- **Bandwidth** shows response body bytes per second after compression.
- **Latency** shows p50, p95 and p99 for all client requests to the catalog.
  The shared gateway timing histograms include 15, 30, 60 and 120 second
  buckets for slow transfers. Durations above 120 seconds share the overflow bucket.
- **Cache revalidation** counts HTTP 304 responses by GET or HEAD. The gateway
  logs do not distinguish a conditional GET that returned a new body from
  an unconditional GET, so this panel cannot show the fraction of conditional
  requests that saved a download.

The panels use VictoriaMetrics `increase_pure` to include the first observed
increment on a new series, which matters for infrequent large downloads.
For [snapshot publication and refresh health](../README.md#shared-ai-catalog),
use the application metrics.

## Validation

Run the actual pinned Vector binary locally:

```sh
python3 gateway-canary/monitoring_contract.py --vector /path/to/vector
```

After applying the reviewed staging preview, run:

```sh
python3 gateway-canary/monitoring_staging.py --output /tmp/monitoring-staging.json
```

The staging checker creates one small node-pinned emitter at a time, observes
real CRI partial records, reconciles client/internal/timing counters on both
collectors, checks ingestion into VictoriaMetrics, removes its emitter Pods and
asserts that node identities did not change. It emits deliberately invalid
synthetic timings to exercise error telemetry; coordinate this with any active
error notifications. It does not simulate an actual failing upstream or claim
notification delivery just because a PromQL expression returns a result.

For an isolated notification-path test, run:

```sh
python3 gateway-canary/notification_staging.py --output /tmp/notification-staging.json
```

This creates a temporary internal webhook receiver on an existing canary node,
then file-provisions a test Grafana rule and contact point. Synthetic access
records drive both firing and resolution through the real collectors,
VictoriaMetrics, Grafana evaluator and webhook sender. Three Grafana rolling
restarts install the proof, provision explicit deletion of the rule/contact,
and remove the temporary mount. Guarded patches refuse to overwrite a concurrent
deployment. If cleanup fails, use the output's `.journal.json` to inspect the
original and proof templates; do not blindly overwrite a newer deployment.
No notification policy is rewritten and no external recipient is contacted.

The live inventory taken for this follow-up found:

| Environment | Dashboards | Grafana alerts | Routing |
| --- | --- | --- | --- |
| Staging | Provisioned Gateway Canary dashboard | None before the proof | Default email contact; SMTP unconfigured |
| Production (read-only inventory) | Registry Application Dashboard; Registry Deployment/Critical Issues | Availability below 95%; publish latency; service down; server-list p95 above 2s | Existing Registry Dev Discord contact |

All four production rules use `mcp_registry_*` application metrics. The two
production dashboards use application metrics, Kubernetes events and resource
metrics. None references `nginx_ingress_controller_*`, so there is no existing
ingress-metric query to rewrite. The application metrics and production
notification configuration remain authoritative. Edge metrics supplement them
with cache-hit visibility and gateway/collector health; they do not replace them.

An internal webhook receipt does not prove delivery to Discord or a person's
inbox. External recipient testing remains a separate cutover check. Staging's
absence of persistent Grafana alerts is pre-existing; deleting the temporary
proof restores that state rather than claiming to establish on-call coverage.
