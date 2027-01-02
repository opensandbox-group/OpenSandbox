---
title: Telemetry
description: Unified OpenTelemetry metrics and distributed tracing reference across all OpenSandbox components.
---

# Telemetry

OpenSandbox components export OpenTelemetry metrics (and distributed traces on supported data/control-plane paths) over OTLP/HTTP or OTLP/gRPC. For client-side SDK creation telemetry and pool warmup spans, see [SDK Observability](/sdks/observability).

| Component | Default Service / Scope | Exported Signals |
|---|---|---|
| [Lifecycle server](#lifecycle-server) | `opensandbox-server` | HTTP request histograms, SDK create latency, idle-pause counters, W3C traces |
| [Kubernetes controller](#kubernetes-controller) | `opensandbox-controller` (`opensandbox/controller`) | Pool allocator and task startup histograms, capacity gauges (+ `controller-runtime` `/metrics`) |
| [Execd](#execd) | `opensandbox-execd-<version>` (`opensandbox/execd`) | HTTP, command/code execution, CPU/memory/disk/network gauges, OOM kills, opt-in W3C traces |
| [Egress sidecar](#egress-sidecar) | `opensandbox-egress-<version>` (`opensandbox/egress`) | DNS, policy denials, nftables updates, blocked-packet telemetry, quarantine, Fast Sandbox relay traces |
| [Ingress gateway](#ingress-gateway) | `opensandbox-ingress-<version>` (`opensandbox/ingress`) | Proxied HTTP/WebSocket traffic, upstream dials, wake-on-access, W3C traces |
| [Node agent](#node-agent) | `opensandbox.nodeagent.*` | Log/syscall/console admission, delivery, drops, errors, queue bytes, sink latency |

## Shared OTLP configuration for Go components

`execd`, `egress`, `ingress`, and `node-agent` share the Go OTLP exporter (`components/internal/telemetry`). Configure these variables in **each component's own process environment**:

- **Protocol & endpoint**:
  - `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` (fallback `OTEL_EXPORTER_OTLP_PROTOCOL`): `http/protobuf` (default) or `grpc`.
  - `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (fallback `OTEL_EXPORTER_OTLP_ENDPOINT`): Full URL (`http://` selects plaintext, `https://` selects TLS; always include `:4317` explicitly for plaintext gRPC, otherwise gRPC defaults to `:443`).
  - **Node-IP fallback**: When both endpoint variables are unset, `execd` and `ingress` probe `HOST_IP` → `/etc/hostinfo` → `sandbox.host.local` (`:4318` or `:4317`); `egress` probes `HOST_IP` → `/etc/hostinfo`; `node-agent` disables all fallbacks and requires an explicit endpoint.
- **Disabling export**: Set `OTEL_SDK_DISABLED=true` or `OTEL_METRICS_EXPORTER=none` (suppresses both explicit endpoints and node-IP fallbacks, while keeping `execd` local `/metrics` active). For metrics-only deployments that set `OTEL_EXPORTER_OTLP_ENDPOINT`, set `OTEL_TRACES_EXPORTER=none` (or `OTEL_TRACES_SAMPLER=parentbased_traceidratio` + `OTEL_TRACES_SAMPLER_ARG=0.1`) so `ingress` and Fast Sandbox `egress` do not export 100% traces by default.
- **Prometheus temporality**: Default temporality is `delta` for synchronous Counters/Histograms and `cumulative` for Observable instruments. When exporting to Prometheus / OTel Collector `prometheusexporter` without a `deltatocumulative` processor, set `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=cumulative`.

## Lifecycle server

Configure `[otel]` in the Lifecycle Server's `config.toml` (disabled by default):

```toml
[otel]
enabled = true
endpoint = "http://otel-collector.observability:4318"   # Appends /v1/metrics and /v1/traces automatically
service_name = "opensandbox-server"
export_interval_millis = 60000
```

When enabled, the server also exports W3C distributed traces (attaching `opensandbox.request_id`, conditionally sampling high-frequency `GET /sandboxes/{id}` and `GET /snapshots/{id}` polls to slow `>= 500ms` or error responses, and propagating `traceparent` to FastPath gRPC calls).

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `server.http.request.duration` | Histogram | `ms` | `http_method`, `http_route`, `http_status_code` | HTTP request latency by matched route template (`unknown` when unmatched). |
| `opensandbox.sandbox.create.duration` | Histogram | `ms` | `sdk.language`, `sdk.version`, `success` | End-to-end client-reported sandbox creation latency (`POST /v1/metrics/events`). |
| `opensandbox.server.idlep.pause.requests` | Counter | `{pause}` | `outcome` (`accepted`/`gated`/`failed`) | [Auto-Pause](/guides/auto-pause-wake) sweeper pause attempts. |
| `opensandbox.server.idlep.probe.outcome` | Counter | `{probe}` | `outcome` (`active`/`not_active`/`error`) | [Auto-Pause](/guides/auto-pause-wake) `activeProbe` outcomes (alert on sustained `error`). |

## Kubernetes controller

Set `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) and optional `OTEL_METRIC_EXPORT_INTERVAL` (default `60000` ms) on `opensandbox-controller`. Standard `controller-runtime` reconcile/workqueue metrics and [`opensandbox_pod_recovery_*`](/guides/pod-recovery) counters remain on `--metrics-bind-address`.

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `controller.allocator.schedule.duration` | Histogram | `s` | `namespace`, `pool_name`, `success` | Pool scheduling decision latency. |
| `controller.allocator.persist_alloc_state.duration` | Histogram | `s` | `namespace`, `pool_name`, `success` | API server patch latency for `alloc-status`. |
| `controller.allocator.sync_alloc_result.duration` | Histogram | `s` | `namespace`, `pool_name`, `success` | Batch allocation sync round latency across pool sandboxes. |
| `controller.allocator.sync_single_alloc_result.duration` | Histogram | `s` | `namespace`, `pool_name`, `success` | Per-sandbox allocation/release sync latency. |
| `controller.task.startup.duration` | Histogram | `s` | `stage`, `success` | `recovery` measures a scheduler’s initial task-state collection from eligible Pods. `dispatch` measures the first task submission to each newly assigned Pod, including the executor response. Retries, periodic syncs, and releases are excluded. |
| `controller.pool.pods` | ObservableGauge | `{pod}` | `namespace`, `pool_name`, `state` (`total`/`allocated`/`available`/`updated`) | Leader-reported Pool pod counts. |
| `controller.pool.capacity` | ObservableGauge | `{pod}` | `namespace`, `pool_name`, `bound` (`pool_min`/`pool_max`/`buffer_min`/`buffer_max`) | Configured Pool capacity bounds from `capacitySpec`, for joining against `controller.pool.pods` in saturation dashboards and alerts. |
| `controller.pool.cpu.requested` / `controller.pool.memory.requested` | ObservableGauge | `{cpu}` / `By` | `namespace`, `pool_name`, `state` | Leader-reported Pool requested CPU and memory. |
| `controller.batchsandbox.count` | ObservableGauge | `{batchsandbox}` | `namespace`, `phase`, `allocation_mode` (`pool`/`direct`) | Active `BatchSandbox` count by phase. |
| `controller.batchsandbox.pods` | ObservableGauge | `{pod}` | `namespace`, `state` (`desired`/`current`/`allocated`/`ready`), `allocation_mode` | `BatchSandbox` Pod counts. |
| `controller.capacity.collect.duration` | ObservableGauge | `s` | — | Informer capacity-collection duration on the leader. |

To investigate a slow dispatch, check the task executor’s `task startup` log entry. It reports the time the task manager received the request (`managerReceivedAt` in UTC), time before writing the task (`beforePersist`), the write duration (`persist`), and the executor start duration (`start`, omitted if the write failed). A successful start does not imply that execd is listening yet.

## Execd

Shared attributes: `sandbox_id` (from runtime binding or `OPENSANDBOX_ID`) and optional `OPENSANDBOX_EXECD_METRICS_EXTRA_ATTRS`. Independent of OTLP, `execd` also serves live snapshots (including `cpu_nr_throttled` / `cpu_throttled_usec`) via `osb sandbox metrics <sandbox-id> [--watch]`.

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `execd.http.request.duration` | Histogram | `ms` | `http_method`, `http_route`, `http_status_code` | Handler duration (includes SSE execution stream lifetime; excludes `/metrics/watch`). |
| `execd.execution.duration` | Histogram | `ms` | `operation` (`run_code`/`run_command`/`run_in_session`/`run_isolated`), `result` (`success`/`failure`) | Foreground execution duration (and background `run_command` submission). |
| `execd.system.process.count` | ObservableGauge | — | — | Visible process count inside the sandbox. |
| `execd.system.cpu.usage` | ObservableGauge | `%` | — | Sandbox cgroup CPU usage (falls back to guest/host `/proc` in microVMs). |
| `execd.system.memory.usage_bytes` / `limit_bytes` | ObservableGauge | `By` | — | Sandbox working-set memory (excluding reclaimable file cache) and effective limit. |
| `execd.system.network.io.bytes` | ObservableCounter | `By` | `direction` (`in`/`out`) | Cumulative network bytes (rebased across warm-pool handoffs). |
| `execd.system.disk.usage_bytes` / `total_bytes` | ObservableGauge | `By` | `mountpoint`, `fstype`, `source` | Per-mount disk usage and capacity across visible data mounts (2s `statfs` timeout). |
| `execd.system.disk.io.bytes` | ObservableCounter | `By` | `direction` (`read`/`write`) | Aggregate non-pseudo block I/O bytes. |
| `execd.system.oom.kills` | Counter | `{kill}` | `level` (`local`/`descendant`) | Cgroup OOM kills (also logs victim candidates to `execd` stdout). |
| `execd.isolation.session.count` | ObservableGauge | — | — | Active [Isolation Sessions](/guides/isolation-sessions). |

### Sandbox pressure in local metrics

`GET /metrics` and `GET /metrics/watch` include optional Linux pressure stall information (PSI) from the same resource snapshot. The values are kernel `avg10` percentages in the range 0–100.

| Field | Time spent stalled |
| --- | --- |
| `cpu_some_pressure_avg10` | At least one task waiting for CPU time |
| `mem_full_pressure_avg10` | All non-idle tasks stalled on memory |
| `io_full_pressure_avg10` | All non-idle tasks stalled on I/O |

Execd reports pressure for dedicated Linux cgroup v2 containers when it can identify the sandbox's own cgroup at the private mount root. If QoS moves processes into child cgroups, sampling stays at the original sandbox base. CPU and memory limits are optional. Each unavailable value is omitted independently and a measured zero is returned as a number. Pressure is omitted once the container enters runtime binding, including after a rolled-back initialization.

In Go, use `GetMetricsWithPressure` for snapshots or decode `WatchMetrics` event data into `MetricsWithPressure`.

### Traces

`execd` exports traces only when `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set in its environment. `OTEL_EXPORTER_OTLP_ENDPOINT` and the node-IP fallback still export metrics only, so existing sandboxes do not start sending traces after an upgrade. `execd` shares the environment of the sandbox container, so a traces endpoint set there for your own application enables `execd` traces too. `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG`, and `OTEL_TRACES_EXPORTER=none` work as they do for the other Go components.

| Span | Kind | Attributes | Description |
|---|---|---|---|
| `<METHOD> <route>` | Server | `http.request.method`, `http.route`, `http.response.status_code` | One per HTTP request, named by its route template. It continues the trace from the request's `traceparent` header, which `ingress` sets on proxied requests. `GET /ping` is traced only when it carries a `traceparent`. A streaming request stays open for the whole stream. |
| `execd.<operation>` | Internal | `execd.execution.result` (`success`/`failure`) | Child of the request span for `run_code`, `run_command`, `run_in_session`, and `run_isolated`, covering the same time as `execd.execution.duration`. |

Spans also carry the shared attributes above. They never contain code, commands, environment values, or output.

## Egress sidecar

Configure per-sidecar OTLP export via `[egress].otlp_endpoint` in the server's `config.toml` (or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` on the egress container). Use a **fully qualified domain name or IP** (not a bare single-label service name like `otel-collector`) so the automatic always-allow rule matches without search-domain `NXDOMAIN` failures.

| Metric | Type | Unit | Description |
|---|---|---|---|
| `egress.dns.query.duration` | Histogram | `s` | Upstream DNS resolution latency across the resolver chain (`0.001s`–`600s` buckets). |
| `egress.dns.query.failed_total` | Counter | — | Upstream DNS resolution failures by `reason` (`no_upstreams`, `upstream_error`, `empty_response`, `rcode`) — **alert on growth**. |
| `egress.dns.reply.failed_total` | Counter | — | Local DNS reply write failures by `stage` (`malformed`, `unknown_source`, `deny`, `upstream_error`, `policy_error`, `answer`) — **alert on nonzero**. |
| `egress.policy.denied_total` | Counter | — | DNS queries denied by policy (expected when workloads probe disallowed domains). |
| `egress.nftables.rules.count` | ObservableGauge | `{element}` | Active static policy rule count. |
| `egress.nftables.updates.count` / `updates.failed_total` | Counter | — | Successful nftables static applies and dynamic IP adds (unlabeled) and failed nftables updates by `operation` (`static_apply`, `dynamic_add`, `remove`, `upstream_proxy_add`, `upstream_proxy_sync`, `telemetry_add`, `blocked_webhook_add`, `reset`, `deny_first`, `quarantine`) — **alert on `dynamic_add` failures**. |
| `egress.credential.resolutions_total` / `credential.resolution.duration` | Counter / Histogram | — / `s` | Exchange credential resolver RPC count and latency by `resolution` (`resolved`, `denied`, `timeout`, `caller_auth_rejected`). |
| `egress.mitm.shadow.requests_total` | Counter | — | Request-weighted TLS host-scope shadow observations by `decision` (`decrypt`, `passthrough`, `unavailable`) and `reason`. |
| `egress.blocked.packets` / `blocked.samples` | Counter | — | [Kernel drop telemetry](/guides/egress-drop-telemetry) counter deltas and sampled blocked packets by `reason`. |
| `egress.drop_telemetry.sampler_up` | ObservableGauge | — | `1` when `NFLOG` sampling is active; `0` by `cause` (`disabled`, `bind`, `ruleset`, `receive`). |
| `egress.quarantine.total` / `quarantine.active` | Counter / ObservableGauge | — | Sidecar [Scan detection](/guides/scan-detection) confirmed quarantines (`{profile="sidecar",trigger}`) and active containment state (`{profile="sidecar"}`). |
| `egress.process.memory.usage_bytes` / `process.cpu.time` | ObservableGauge / ObservableCounter | `By` / `s` | Sidecar cgroup memory and cumulative CPU seconds (use `rate()`; preferred over node-wide `egress.system.*`). |
| `egress.system.memory.usage_bytes` / `system.cpu.utilization` | ObservableGauge | `By` / `1` | Node-wide Linux `/proc` memory used bytes and CPU busy ratio (`0`–`1`); prefer `egress.process.*` for per-sandbox usage. |

### Experimental Fast Sandbox budget and transition metrics

Emitted only when [Fast Sandbox credential-bound mode](/guides/credential-vault#fast-sandbox-credential-bound-vault-usage-experimental) (or the experimental sidecar live-admission gate) is active:

| Metric | Type | Labels | Description |
|---|---|---|---|
| `egress.mitm.tls.connections_total` | Counter | `mode`, `decision` (`decrypt`/`passthrough`/`deny`), `reason` | Live-mode `ClientHello` admission decisions across Fast Sandbox credential-bound and sidecar live-admission runtimes. |
| `egress.mitm.tls.active_connections` | ObservableGauge | `profile` (`fast-sandbox`/`sidecar`), `state` (`active`/`draining`) | Occupied decrypted TLS connection slots sampled about every five seconds. |
| `egress.mitm.tls.registry.occupancy` / `configured_budget` | Histogram | `profile` (`fast-sandbox`/`sidecar`), `scope` (`process`, plus `subject` on `fast-sandbox`) | Decrypted-TLS slot usage and configured budget (`{slot}`) sampled at admission/release. |
| `egress.credential_vault.transitions_total` / `transition.duration` | Counter / Histogram | `transition` (`register`/`install`/`suspend`/`unload`/`replay`), `result` (`ok`/`rejected`/`indeterminate`/`failed`) | Fast Sandbox worker IPC calls and durations (`s`). |
| `egress.credential_vault.install.queue.duration` | Histogram | `transition` (`install`/`replay`) | Queue wait (`s`) before a Fast Sandbox credential snapshot dispatches to the installer. |

Sum the two `state` values to get the process occupancy at the last sample. A connection counts once as `draining` if its registry has closed, it can no longer accept requests, or the connection or one of its requests has a retirement deadline. The split is approximate when connections open or close during a sweep. Both states report zero after the proxy exits and until its replacement sends its first sample.

## Ingress gateway

`opensandbox-ingress-gateway` exports request, routing, upstream dial, and [Auto-Pause wake](/guides/auto-pause-wake) metrics, plus W3C traces across FastPath RPCs and proxied HTTP/WebSocket requests.

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `ingress.http.request.count` | Counter | — | `http_method`, `http_status_code`, `proxy_type` (`http`/`websocket`), `outcome` | Completed proxied requests (`outcome`: `upstream_response`, `routing_error`, `wake_error`, `upstream_error`, `stream_aborted`, `canceled`, `ingress_error`). |
| `ingress.http.request.duration` | Histogram | `ms` | `http_method`, `http_status_code`, `proxy_type` | Full request or WebSocket session duration. |
| `ingress.requests.active` | UpDownCounter | — | `proxy_type` | In-flight HTTP requests and active WebSocket connections. |
| `ingress.routing.resolution.duration` | Histogram | `ms` | `routing_result` (`success`/`not_found`/`not_ready`/`error`) | Sandbox endpoint lookup latency. |
| `ingress.upstream.connect.duration` | Histogram | `ms` | `connect_result` (`success`/`timeout`/`unreachable`/`refused`/`dns_error`/`canceled`/`other`), `proxy_type` | Upstream TCP connection dial latency (compare count vs. `request.count` when tuning the [connection pool](/guides/ingress-connection-pool)). |
| `ingress.network.shadow.qualified` / `degraded` | ObservableGauge | — | — | Shadow network-readiness window state (`1` / `0`, non-blocking). |
| `ingress.wake.duration` | Histogram | `s` | `outcome` (`ready`/`timeout`/`not_found`/`canceled`/`error`) | Completed wake-on-access restore flight duration. |
| `ingress.wake.restore.active` | UpDownCounter | — | — | Concurrent active wake restore flights holding a permit. |
| `ingress.park.active` / `park.shed` | UpDownCounter / Counter | — | — | Currently parked requests and requests shed due to `--wake-park-max` exhaustion. |
| `ingress.park.wait.duration` | Histogram | `s` | `outcome` (`served`/`budget_exhausted`/`canceled`/`error`) | Time callers waited in the wake parking lot. |
| `ingress.idlep.policy.reads` | Counter | — | `outcome` (`allowed`/`denied`/`error`) | Idle-policy gate lookups (alert on `error`). |
| `ingress.activity.writes_dropped` | Counter | — | — | Dropped Redis activity writes. |

## Node agent

Requires an explicit `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (node-IP fallback is disabled; see [Node Agent Configuration](/guides/node-agent)). Bounded cardinality with no sandbox or Pod labels:

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `opensandbox.nodeagent.records` | Counter | — | — | Records admitted into the pipeline queue. |
| `opensandbox.nodeagent.delivered.records` | Counter | — | — | Records durably written to the sink and acknowledged by the source. |
| `opensandbox.nodeagent.drops` | Counter | — | `reason` (`pipeline-record-too-large`, `pipeline-rate-limit`, `pipeline-queue-limit`) | Records intentionally dropped when `dropPolicy: drop` is configured. |
| `opensandbox.nodeagent.operation.errors` | Counter | — | `operation` (`sink.consume`, `source.acknowledge`, `sink.finalize`, `source.acknowledge_end`), `error_type` (`retryable`, `non_retryable`) | Failed sink or source operations (alert immediately on `non_retryable`). |
| `opensandbox.nodeagent.queue.bytes` | UpDownCounter | `By` | — | Current estimated buffered queue budget in use. |
| `opensandbox.nodeagent.sink.consume.duration` | Histogram | `ms` | — | Per-batch sink write latency. |
