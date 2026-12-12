---
title: Telemetry
description: OpenTelemetry metrics reference for every OpenSandbox component, with per-metric meanings, attributes, and export configuration.
---

# Telemetry

OpenSandbox components export OpenTelemetry metrics. The shared Go exporter supports OTLP/HTTP and OTLP/gRPC. This page is the unified reference: each component's metrics with their meaning and attributes, plus the configuration that controls export. SDK-side creation metrics and pool warmup tracing are covered separately in [SDK observability](/sdks/observability).

| Component | Meter / service name | Metric families |
| --- | --- | --- |
| [Lifecycle server](#lifecycle-server) | `opensandbox-server` | HTTP request latency, SDK-reported create latency |
| [Kubernetes controller](#kubernetes-controller) | `opensandbox/controller` | Allocator histograms, capacity gauges (+ controller-runtime endpoint) |
| [Execd](#execd) | `opensandbox/execd` | HTTP, execution, filesystem, system resources, OOM, isolation |
| [Egress sidecar](#egress-sidecar) | `opensandbox/egress` | DNS, policy, nftables, node/process resources |
| [Ingress gateway](#ingress-gateway) | `opensandbox-ingress-<version>` | HTTP/routing, in-flight requests, upstream dial, network readiness shadow, wake-on-access |
| [Node agent](#node-agent) | `opensandbox.nodeagent.*` | Pipeline admission, delivery, drops, operation errors, queue bytes, sink latency |

## Shared OTLP configuration for Go components

Execd, egress, ingress, and node-agent share the OTLP metrics exporter in `components/internal/telemetry`. Set these variables in the **component process environment**. Setting them on the lifecycle server or in a sandbox creation request does not automatically configure another container, such as the egress sidecar. For server-managed egress endpoints, see [egress observability](/architecture/network/egress#observability-opentelemetry).

### Export endpoints

- `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` takes precedence over `OTEL_EXPORTER_OTLP_PROTOCOL`. Supported values are `http/protobuf` (the default) and `grpc`, case-insensitively. Unknown or unsupported values, including `http/json`, produce a warning and use the default HTTP/protobuf transport.
- `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` takes precedence over `OTEL_EXPORTER_OTLP_ENDPOINT`. Use a URL for either transport. Explicit ports are preserved; selecting gRPC does not rewrite an endpoint's port to 4317. Without an explicit port, the Go gRPC client uses port 443, including for plaintext URLs; specify `:4317` for a typical plaintext gRPC Collector.
- The endpoint's `http` or `https` scheme selects plaintext or TLS, respectively; it does not select the export protocol. For example, `grpc` with `http://collector:4317` uses plaintext gRPC, while `grpc` with `https://collector:443` uses gRPC over TLS. TLS certificates, headers, compression, and timeouts use the selected upstream exporter's standard OTEL environment variables.
- Endpoint fallback: when neither endpoint variable is set, execd and ingress try `HOST_IP`, then the node IP read from `/etc/hostinfo`, and finally `sandbox.host.local` (only when `sandbox.host.local` resolves via DNS and accepts a TCP connection within 1 second), on port 4318 for HTTP/protobuf or 4317 for gRPC. Egress uses the node-IP fallback (`HOST_IP`, then `/etc/hostinfo`) only (`DisableDNSFallback: true`), because the egress DNS proxy itself serves `sandbox.host.local` locally from `HOST_IP` (returning `NXDOMAIN` when `HOST_IP` is unset). All fallbacks are plaintext for both protocols. If no fallback resolves or `sandbox.host.local` is unreachable, metrics stay disabled (no-op). Components that set `DisableEndpointFallback` in their shared telemetry configuration (node-agent) skip all fallbacks. Consequently, clearing the endpoint variables alone does not always disable metrics.

For a gRPC-only Collector, set these variables in the component process environment:

```sh
export OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=grpc
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://otel-collector.observability:4317
```

Protocol selection applies to metrics from these Go components, and also to traces for components that opt in to trace export (currently `egress` in the `fast-sandbox` profile and `ingress`, via `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` / `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `OTEL_EXPORTER_OTLP_ENDPOINT`; traces never use node-IP or DNS fallback). Because traces share `OTEL_EXPORTER_OTLP_ENDPOINT` and default to `ParentBased(AlwaysOn)` sampling, metrics-only deployments that set `OTEL_EXPORTER_OTLP_ENDPOINT` should either set `OTEL_TRACES_EXPORTER=none` or configure ratio sampling with `OTEL_TRACES_SAMPLER=parentbased_traceidratio` and `OTEL_TRACES_SAMPLER_ARG=0.1`. It does not enable OTLP log export.

### Disabling metrics

Set either of these standard switches to prevent metrics export, including explicit endpoints and the node-IP fallback:

```sh
OTEL_SDK_DISABLED=true
# Or disable metrics only:
OTEL_METRICS_EXPORTER=none
```

Values are case-insensitive. Other values leave the existing export configuration unchanged; `OTEL_METRICS_EXPORTER` does not select an alternative exporter here. These switches do not disable native application logs or execd's local `/metrics` and `/metrics/watch` APIs. They also suppress the egress sidecar's automatic collector allow rule, including when the effective policy is rebuilt. Operator-provided allow rules remain in effect.

### Aggregation temporality

Set `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE` to select the exporter's standard aggregation behavior:

| Value | Counter and Histogram | ObservableCounter | UpDownCounter and ObservableUpDownCounter |
|---|---|---|---|
| `cumulative` | Cumulative | Cumulative | Cumulative |
| `delta` | Delta | Delta | Cumulative |
| `lowmemory` | Delta | Cumulative | Cumulative |
| Unset, empty, or whitespace-only | Delta | Cumulative | Cumulative |

Values are case-insensitive. An invalid nonempty value uses the upstream exporter's cumulative default and produces its configuration warning. Gauges remain instantaneous measurements.

Prometheus-style backends (including OTel Collector `prometheusexporter`) expect cumulative counters and histograms — otherwise intermittent traffic gaps across export intervals can produce `Misaligned starting timestamps` warnings and reset accumulated counter series. Either set `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=cumulative` in the component environment, or configure the Collector's `deltatocumulative` processor when ingesting delta metrics. Choose the setting before component startup; these environment variables are not hot-reloaded.

## Lifecycle server

Optional OTLP export for server HTTP requests and SDK-reported sandbox creation latency (`POST /v1/metrics/events`). Off by default; the HTTP middleware and the ingestion endpoint remain active but record as noops.

Configuration keys under `[otel]` (see the [server configuration reference](https://github.com/opensandbox-group/OpenSandbox/blob/main/server/configuration.md) for the authoritative list):

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | boolean | `false` | Master switch for OTLP metrics and traces export. |
| `endpoint` | string \| omitted | `null` | Shared OTLP HTTP collector endpoint (e.g. `http://otel-collector:4318`; `/v1/metrics` and `/v1/traces` are appended automatically, and a `/v1/metrics` URL also derives `/v1/traces`). When omitted, uses `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. |
| `service_name` | string | `"opensandbox-server"` | `service.name` resource attribute (`OTEL_SERVICE_NAME` overrides it for traces when set). |
| `export_interval_millis` | integer | `60000` | Periodic metrics export interval (≥ 1000). |

For distributed tracing, the server extracts inbound W3C `traceparent`/`tracestate` headers (or starts a new root SERVER span when absent, skipping `/health` and `/version`), attaches `X-Request-ID` independently as `opensandbox.request_id`, applies conditional sampling to high-frequency status polling routes (`GET (/v1)?/sandboxes/{sandbox_id}` and `GET (/v1)?/snapshots/{snapshot_id}` export only when slow `>= 500ms`, non-2xx, failing, or caller-sampled), and injects lowercase W3C metadata on outgoing FastPath gRPC calls (both sync and `grpc.aio` async channels) as well as background `idle_pause.pause` and `renew_intent.renew` operations. Even when trace export is disabled, inbound `traceparent`/`tracestate` headers pass through transparently to FastPath. Sampling defaults to `ParentBased(AlwaysOn)` and can be tuned with `OTEL_TRACES_SAMPLER=parentbased_traceidratio` / `OTEL_TRACES_SAMPLER_ARG` or disabled via `OTEL_TRACES_EXPORTER=none`.

Exported metrics:

| Metric | Type | Unit | Attributes | Description |
|-----|------|------|------------|-------------|
| `server.http.request.duration` | Histogram | `ms` | `http_method`, `http_route`, `http_status_code` | Server HTTP request latency. Histogram count provides request volume. |
| `opensandbox.sandbox.create.duration` | Histogram | `ms` | `sdk.language`, `sdk.version`, `success` | SDK-reported creation latency from create start until ready or failure. |

The HTTP metric uses the matched route template rather than the raw request path. Requests that do not reach a matched route, including early authentication failures and unmatched URLs, use `http_route=unknown`. Standard HTTP methods are recorded in uppercase, while extension methods use `http_method=OTHER` to keep attribute cardinality bounded. The metric never includes sandbox IDs, tenant IDs, API keys, request or response bodies, query strings, or other unbounded request data.

Client-side controls for the creation metric (`OPENSANDBOX_DISABLE_METRICS=1`) and pool warmup traces live in [SDK observability](/sdks/observability#creation-metrics).

## Kubernetes controller

The sandbox controller emits OTLP metrics for the pool allocation path and controller capacity. Design principles: only core signals (no speculative instrumentation), reuse what controller-runtime already exposes, and use standard OTel SDK instruments so measurements aggregate across controller replicas.

All custom controller metrics export through one process-wide global OTel meter provider, configured through the standard OpenTelemetry environment variables (see [Enabling OTLP export](#enabling-otlp-export-for-the-controller)). There are no controller-specific flags.

### Allocator-path metrics

All instruments are `Float64Histogram` on meter scope `opensandbox/controller`, recorded with unit `s` (seconds), with explicit bucket boundaries `[0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10]` (seconds). Success/error separation is expressed through the `success` boolean attribute; histogram `count` per attribute set provides the success/error counts.

| Name | Attributes | Covers | Emitted from |
|---|---|---|---|
| `controller.allocator.schedule.duration` | `namespace`, `pool_name`, `success` | The schedule decision itself (`Allocator.Schedule`, including recovery, request building, and the packing algorithm) | `pool_controller.go` `scheduleSandbox` |
| `controller.allocator.persist_alloc_state.duration` | `namespace`, `pool_name`, `success` | Persisting allocation state: the `alloc-status` annotation Patch against the API server | `allocator.go` `annoAllocationSyncer.SetAllocation` |
| `controller.allocator.sync_alloc_result.duration` | `namespace`, `pool_name`, `success` | Syncing the batch allocation result to all sandboxes of a pool (the full concurrent sync round) | `pool_controller.go` `doAllocate` |
| `controller.allocator.sync_single_alloc_result.duration` | `namespace`, `pool_name`, `success` | Per-sandbox allocation-result sync (in-memory store update + annotation Patch); recorded for both `allocated` and `released` syncs | `pool_controller.go` `syncSandboxConcurrently` |

Attribute semantics:

- `namespace`: Kubernetes namespace of the Pool (or BatchSandbox for the per-sandbox instruments).
- `pool_name`: Pool name (`pool.name` semantics; `BatchSandbox.spec.poolRef` for the per-sandbox instruments).
- `success`: `true` when the operation completed without error, `false` otherwise.

::: info Cardinality
The attribute set is intentionally bounded by (namespace, pool_name, success); there is deliberately no `sandbox_name` label. Per-sandbox identity remains available through Kubernetes objects and events; traces are the intended vehicle for per-sandbox latency attribution.
:::

### Capacity metrics

Gauge-style signals collected periodically from the informer cache, registered on the same global OTel meter provider and driven by a leader-elected manager Runnable that unregisters on shutdown:

| Name | Type | Unit | Attributes |
|---|---|---|---|
| `controller.pool.pods` | ObservableGauge | `{pod}` | `namespace`, `pool_name`, `state` (`total`/`allocated`/`available`/`updated`) |
| `controller.pool.cpu.requested` | ObservableGauge | `{cpu}` | `namespace`, `pool_name`, `state` |
| `controller.pool.memory.requested` | ObservableGauge | `By` | `namespace`, `pool_name`, `state` |
| `controller.batchsandbox.count` | ObservableGauge | `{batchsandbox}` | `namespace`, `phase`, `allocation_mode` (`pool`/`direct`) |
| `controller.batchsandbox.pods` | ObservableGauge | `{pod}` | `namespace`, `state` (`desired`/`current`/`allocated`/`ready`), `allocation_mode` |
| `controller.capacity.collect.duration` | ObservableGauge | `s` | — |

### Controller-runtime metrics (reused, not duplicated)

The controller-runtime metrics endpoint (disabled by default; enable with `--metrics-bind-address`) already exposes workqueue depth/latency, per-driver reconcile counts and durations (`controller_runtime_reconcile_*`), and REST client metrics. These are the source for reconcile health and workqueue signals; the controller does not emit competing custom versions. Pod provisioning failure recovery additionally publishes `opensandbox_pod_recovery_*` counters on that endpoint — see [pod provision failure recovery](/guides/pod-recovery).

### Enabling OTLP export for the controller

| Environment variable | Default | Description |
|---|---|---|
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | (unset) | Per-signal OTLP/HTTP endpoint, used as-is (no path appended). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | (unset) | Generic OTLP/HTTP endpoint, used as a base URL; `/v1/metrics` is appended when no path is present. Takes effect when the metrics-specific variable is unset. |
| `OTEL_EXPORTER_OTLP_METRICS_HEADERS` / `OTEL_EXPORTER_OTLP_HEADERS` | (unset) | W3C Baggage-style `key1=value1,key2=value2` headers attached to export requests. |
| `OTEL_METRIC_EXPORT_INTERVAL` | `60000` (ms) | Interval between OTLP metric exports. |
| `OTEL_SERVICE_NAME` | `opensandbox-controller` | `service.name` resource attribute. |
| `OTEL_RESOURCE_ATTRIBUTES` | (unset) | Additional resource attributes (`key1=value1,key2=value2`). |
| `OTEL_SDK_DISABLED` / `OTEL_METRICS_EXPORTER` | (unset) | Set `OTEL_SDK_DISABLED=true`, or set `OTEL_METRICS_EXPORTER` to a comma-separated list that does not include `otlp`, to disable export. |

Example (Kubernetes container env):

```yaml
env:
  - name: OTEL_EXPORTER_OTLP_ENDPOINT
    value: http://otel-collector.observability:4318
  - name: OTEL_METRIC_EXPORT_INTERVAL
    value: "30000"
```

Behavior:

- With no endpoint configured, the meter provider stays a no-op and nothing is exported.
- The capacity gauges register only on the elected leader (leader-elected Runnable); allocator histograms are recorded and exported on every replica.
- Export failures are retried by the OTLP exporter; setup/configuration errors never block controller startup (telemetry degrades with an error log).
- On shutdown the provider flushes pending data with a 5-second budget.

### Prometheus rendering

When exporting through an OTLP → Prometheus converter (e.g. the OpenTelemetry Collector's `prometheusremotewrite` exporter or a Prometheus OTLP receiver), dots become underscores and the unit is appended, for example:

```
controller_allocator_schedule_duration_seconds{namespace="default",pool_name="pool-a",success="true"}
```

## Execd

Meter: `opensandbox/execd` · Service name: `opensandbox-execd-<version>` (fixed by execd; `OTEL_SERVICE_NAME` is not read).

| Metric | Type | Unit | Attributes | Meaning |
|---|---|---|---|---|
| `execd.http.request.duration` | Histogram | `ms` | `http_method`, `http_route`, `http_status_code` | HTTP handler lifetime, excluding `/metrics/watch`. |
| `execd.execution.duration` | Histogram | `ms` | `operation`, `result` | Code/command duration, including foreground isolated runs; background command submission only (see below). |
| `execd.system.process.count` | Observable Gauge | - | - | Current visible process count; useful for investigating abnormal growth, not a standalone failure signal. |
| `execd.system.cpu.usage` | Observable Gauge | `%` | - | Sandbox CPU usage percent: sandbox cgroup when resource limits are configured, host `/proc` otherwise (e.g. microVM guests). |
| `execd.system.memory.usage_bytes` | Observable Gauge | `By` | - | Sandbox memory working set excluding reclaimable file cache; host fallback reports system used memory. |
| `execd.system.memory.limit_bytes` | Observable Gauge | `By` | - | Effective memory capacity from the same snapshot: cgroup limit, or host/VM total on fallback. |
| `execd.system.network.io.bytes` | Observable Counter | `By` | `direction` (`in`/`out`) | Cumulative network I/O bytes. |
| `execd.system.disk.usage_bytes` | Observable Gauge | `By` | `mountpoint`, `fstype`, `source` | Per-mount filesystem used bytes (real mounts only, see below). |
| `execd.system.disk.total_bytes` | Observable Gauge | `By` | `mountpoint`, `fstype`, `source` | Per-mount filesystem total capacity (see below). |
| `execd.system.disk.io.bytes` | Observable Counter | `By` | `direction` (`read`/`write`) | Cumulative disk I/O bytes (see below). |
| `execd.system.oom.kills` | Counter | `{kill}` | `level` (`local`/`descendant`, cgroup v2 only) | OOM kills detected in the sandbox cgroup (see below). |
| `execd.isolation.session.count` | Observable Gauge | - | - | Current number of active isolated sessions. |

Use histogram count for request rates and recorded execution outcomes; there are no separate request or error counters. Execution operations are `run_code`, `run_command`, `run_in_session`, and `run_isolated`; results are `success` or `failure`. Failures can include user code errors and must not be treated as execd availability failures. Execution histogram boundaries are 10 ms, 100 ms, 1 s, 10 s, 1 min, 5 min, 15 min, and 1 hour, plus the overflow bucket.

Execution recording remains at the existing controller callbacks: `run_command` includes foreground execution and background **submission** duration, not background process lifetime. `run_isolated` covers foreground runs only; isolated background runs are not recorded. Consequently this histogram is not a complete task-completion counter. Active execution tracking and finer terminal-result classification are not provided.

HTTP duration includes the lifetime of execution streams, not just time to first response. Compare ordinary API latency separately from execution routes, grouped by route template; never combine them into one latency SLO. `/metrics/watch` is excluded because its lifetime is controlled by the observing client.

Failed process, CPU, memory, or network reads omit the affected observation and emit a diagnostic log rather than report a false zero. Missing observations mean **unknown**, not idle. The memory usage/capacity ratio is a pressure signal, not an exact OOM threshold.

::: warning Metric migration
The core set contains 12 instruments. `execd.filesystem.operations.duration` is removed; use HTTP duration/count by filesystem route. `execd.isolation.run.duration` is merged into `execd.execution.duration` with `operation=run_isolated`; its `result=error` becomes `failure`, while ordinary execution results remain unchanged. `execd.system.network.connections.active`, `execd.system.disk.io.operations`, and `execd.isolation.upper.usage_bytes` are removed without equivalent replacement. Update dashboards and alerts that reference these series; filesystem capacity is not a substitute for isolated upper-directory attribution.
:::

### Disk usage and IO observation

The disk usage gauges cover every mount a sandbox process can see, read from `/proc/self/mountinfo` and measured with `statfs`. Kernel plumbing is excluded: pseudo trees under `/proc`, `/sys`, `/dev` (except `/dev/shm`) and `/run`, plus kernel filesystem types (proc, sysfs, devtmpfs, devpts, mqueue, cgroup, cgroup2, securityfs, debugfs, tracefs, configfs, pstore, bpf, autofs, hugetlbfs, ramfs, binfmt_misc, fusectl, nsfs, rpc_pipefs). tmpfs is kept at data locations such as `/dev/shm` and `/tmp` as well as mounts outside the plumbing directories (for example the `/etc/hosts` bind file). A mount point hidden by an overmount is reported once, as the top (visible) mount. Each `statfs` is bounded by a 2-second timeout so a stale network mount cannot stall the metrics pipeline; the affected mount is omitted for that collection — treat a missing mount observation as **unknown**, not as zero usage.

The reported values are as computed by the filesystem itself: FUSE object stores (e.g. ossfs2) typically report a synthetic capacity (a fixed huge total, near-zero used); NFS reports the server-side export capacity, not a per-sandbox quota; tmpfs reflects real RAM-backed usage.

Disk I/O is reported as cumulative counters and aggregated over the sandbox (no per-mount or per-device attribution): the sandbox cgroup's IO accounting is preferred (cgroup v2 `io.stat`, then cgroup v1 `blkio.throttle.io_service_bytes`/`blkio.throttle.io_serviced`), falling back to `/proc/diskstats` through gopsutil. Every source excludes pseudo devices (device-mapper, loop, md and similar) and partitions: the kernel charges their I/O to the device underneath too, so summing both layers would double-count. Cgroup lines are matched to device names through `/sys/dev/block`, and a device that cannot be resolved there is counted. Inside a microVM guest `/proc/diskstats` describes the sandbox machine itself; in a plain container it is host-wide — the same caveat as the CPU/memory host fallback. Counters are cumulative since the current binding and are rebased at warm-rebind handoffs (`POST /internal/init`): the sample that crosses a handoff restarts from zero, so totals accumulated under a previous sandbox identity are never attributed to the new one — the same policy as the OOM kill counter. Per-mount BPS are not available from inside the sandbox: virtiofs traffic executes on the host side and FUSE object stores have no per-mount kernel counters, so derive throughput from the aggregate byte counters on the backend side.

### OOM kill observation

Execd polls the sandbox cgroup every 5 seconds. On cgroup v2, the sandbox base's `memory.events` reports `oom_kill` for the entire subtree, including nested cgroups such as isolated sessions. On cgroup v1, `memory.oom_control` supplies a per-cgroup increment without `level`. Kernel logs (dmesg) are intentionally not used because the kernel ring buffer is shared across sandboxes and sandbox containers lack `CAP_SYSLOG`.

In a guest with cgroup QoS enabled, the sandbox base can be the cgroup v2 root, which has no `memory.events`. Execd then reads the hierarchical counters of the registered system, workload, and optional external cgroups that expose `memory.events` at startup. This includes nested workload cgroups through their parent counter and excludes unregistered root children. Kills in the registered subtrees are reported with `level=descendant` relative to the sandbox base. The `kill_cgroups` log field names the registered subtrees whose counters increased in the sampled interval.

Every detection produces two signals:

- Metric `execd.system.oom.kills` with a `level` attribute: `local` for kills of processes in the sandbox cgroup itself, `descendant` for kills in nested cgroups.
- A structured warn log line on the container stdout (or the file configured with `EXECD_LOG_FILE`) with troubleshooting context:
  - `memory=<used>/<limit> peak=<peak>` — memory usage at detection time, included when available. The `memory=` field is omitted when the sandbox base is a cgroup v2 root without `memory.current`. The `peak=` value is reported when available.
  - `events=[oom=N oom_kill=N oom_group_kill=N]` — deltas of the `memory.events` sub-counters (cgroup v2 only)
  - `kill_cgroups=a,b` — first-level child cgroups whose subtree received the kills
  - `exited=[pid=N comm=x ppid=N rss=N age=Ns, ...]` — processes that disappeared from `/proc` between the polls surrounding the event (candidates for victims; bounded by the kill count, capped at 5 entries)

On warm sandboxes rebound by `POST /internal/init`, execd drops OOM counter intervals that cross a binding handoff. The first complete sample taken under a stable new binding establishes the new baseline.

### Shared attributes

- `sandbox_id` from `OPENSANDBOX_ID` (when set)
- extra key/value attributes from `OPENSANDBOX_EXECD_METRICS_EXTRA_ATTRS` (when set)
- When a runtime binding exists, its `sandbox_id`, `generation`, and telemetry attributes override matching environment attributes.

Execd additionally serves local CPU/memory snapshots and live streams through its `/metrics` and `/metrics/watch` APIs, independent of OTLP export — see [execd architecture](/architecture/data-plane/execd#observability).

### CPU throttling in local metrics

Both endpoints report the same background snapshot. When a CPU throttling field increases between snapshots, the corresponding CPU quota has limited execution.

| Field | Meaning |
|---|---|
| `cpu_nr_throttled` | Sandbox base throttled periods |
| `cpu_throttled_usec` | Sandbox base throttled time in microseconds |
| `workload_cpu_nr_throttled` | Workload throttled periods |
| `workload_cpu_throttled_usec` | Workload throttled time in microseconds |

Execd finds the base `cpu.stat` independently of the CPU and memory usage backend. On hybrid hosts it follows the hierarchy that owns the CPU controller. For a v1 CPU controller, it converts throttled time from nanoseconds to microseconds. If v2 QoS workload setup fails after execd moves into the system child, CPU throttling sampling still reads the base cgroup and the OOM watcher follows execd's current cgroup. Execd reports workload fields only when it can confirm a configured, active workload CPU quota.

Each counter starts at zero on its first valid sample for the allocation. Renewing the binding for the same allocation preserves its baseline. An unavailable counter is omitted, while a valid zero is reported as `0`. If a counter goes backwards, execd omits that counter for one sample and uses the lower reading as its new baseline.

For the CLI, use `osb sandbox metrics <sandbox-id> -o json` for a snapshot or add `--watch` for a stream. In Go, use `GetMetricsWithThrottling` to read the counters or decode `WatchMetrics` event data into `MetricsWithThrottling`.

### Sandbox pressure in local metrics

`GET /metrics` and `GET /metrics/watch` include optional Linux pressure stall information (PSI) from the same resource snapshot. The values are kernel `avg10` percentages in the range 0–100.

| Field | Time spent stalled |
| --- | --- |
| `cpu_some_pressure_avg10` | At least one task waiting for CPU time |
| `mem_full_pressure_avg10` | All non-idle tasks stalled on memory |
| `io_full_pressure_avg10` | All non-idle tasks stalled on I/O |

Execd reports pressure for dedicated Linux cgroup v2 containers when it can identify the sandbox's own cgroup at the private mount root. If QoS moves processes into child cgroups, sampling stays at the original sandbox base. CPU and memory limits are optional. Each unavailable value is omitted independently and a measured zero is returned as a number. Pressure is omitted once the container enters runtime binding, including after a rolled-back initialization.

In Go, use `GetMetricsWithPressure` for snapshots or decode `WatchMetrics` event data into `MetricsWithPressure`.

### Endpoint configuration

Export is enabled only when at least one OTLP endpoint is set (`OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, fallback `OTEL_EXPORTER_OTLP_ENDPOINT`); otherwise execd keeps metrics local. If both are unset, the node-IP fallback described [above](#export-endpoints) applies.

```bash
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="http://otel-collector:4318"
```

## Egress sidecar

Meter: `opensandbox/egress` · Service name: `opensandbox-egress-<version>`.

| Metric | Type | Unit | Meaning |
|---|---|---|---|
| `egress.dns.query.duration` | Histogram | `s` | Upstream DNS forward latency (recorded for allowed queries). |
| `egress.dns.query.failed_total` | Counter | - | Queries the proxy could not resolve, by `reason`. |
| `egress.dns.reply.failed_total` | Counter | - | Reply writes that failed after a decision, by `stage`. A nonzero count means a query was handled but its answer never reached the client. |
| `egress.mitm.tls.connections_total` | Counter | - | Experimental live sidecar TLS admission decisions, by closed `mode`, `decision`, and `reason` labels; not successful handshakes or HTTP requests. |
| `egress.mitm.tls.registry.occupancy` | Histogram | `{slot}` | Experimental Fast Sandbox occupied TLS connection slots, observed at each admission/release, by `profile` and `scope`. Event observations, not a current-connection gauge. |
| `egress.mitm.tls.registry.configured_budget` | Histogram | `{slot}` | Configured TLS connection budget at the same observations, by `profile` and `scope`. Per-subject capacity is not reserved. |
| `egress.credential_vault.transitions_total` | Counter | - | Experimental Fast Sandbox credential-bound worker IPC calls, by closed `transition` and `result` labels. Counts calls, including retries and reconciles; not user operations. |
| `egress.credential_vault.transition.duration` | Histogram | `s` | Duration of each call counted by `egress.credential_vault.transitions_total`, with the same labels. |
| `egress.credential_vault.install.queue.duration` | Histogram | `s` | Queue wait before a Fast Sandbox credential-bound snapshot first enters installation, by `transition` (`install` or `replay`). |
| `egress.policy.denied_total` | Counter | - | Number of DNS queries denied by policy. |
| `egress.nftables.rules.count` | Observable Gauge | `{element}` | Approximate policy size after last successful static apply (fast-sandbox profile: summed across every installed subject's policy, 0 while deny-first). |
| `egress.nftables.updates.count` | Counter | - | Number of successful nftables updates (static apply + dynamic IP add). |
| `egress.nftables.updates.failed_total` | Counter | - | nftables updates that failed, by `operation`. |
| `egress.blocked.packets` | Counter | - | Kernel drop counter deltas, by bounded `reason`. |
| `egress.blocked.samples` | Counter | - | Sampled blocked IP packets, by bounded `reason`. |
| `egress.drop_telemetry.sampler_up` | Observable Gauge | - | Sampling availability (`1` up, `0` disabled or unavailable), by bounded `cause`. |
| `egress.system.memory.usage_bytes` | Observable Gauge | `By` | **Node** memory used bytes (Linux: gopsutil; non-Linux build: `0`). |
| `egress.system.cpu.utilization` | Observable Gauge | `1` | **Node** CPU busy ratio in `[0,1]` (Linux: gopsutil; non-Linux build: `0`). |
| `egress.process.memory.usage_bytes` | Observable Gauge | `By` | Memory charged to the sidecar's own cgroup. Only present when cgroupfs is readable. |
| `egress.process.cpu.time` | Observable Counter | `s` | CPU seconds consumed by the sidecar's own cgroup. Only present when cgroupfs is readable. |

The drop instruments are registered with egress metrics initialization. When metrics export is enabled, `egress.drop_telemetry.sampler_up` reports `0` with `cause=disabled` even when [kernel drop telemetry](/guides/egress-drop-telemetry) is off; the counters export observations only when drops or samples are recorded. All three retain the shared `sandbox_id` and configured extra metric attributes. Unknown reasons or causes become `unknown`; sampler causes are `bind`, `ruleset`, `receive`, `disabled`, or empty when healthy. A successful sample clears a transient receive failure.

### Fast Sandbox Action Handler tracing

In the `fast-sandbox` profile, egress opts in to OTLP trace export (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `OTEL_EXPORTER_OTLP_ENDPOINT`, with `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` / `OTEL_EXPORTER_OTLP_PROTOCOL` supporting `http/protobuf` or `grpc`; sidecar profiles remain metrics-only) and extracts W3C `traceparent`/`tracestate` injected by Fastlet's `action.handler.{relay,invoke}` client spans. Each Action Handler dispatch (`/_fastlet/v{1,2}/actions`), policy relay (`/policy/{uid}`, `/_fastlet/v2/relay/policy/{uid}`), and vault relay (`/vault/{uid}`, `/vault-state/{uid}`, `/_fastlet/v2/relay/vault/{uid}`, `/_fastlet/v2/relay/vault-state/{uid}`) records an HTTP SERVER span with `http.request.method`, `http.route`, `http.response.status_code`, and `fast_sandbox.sandbox_uid` (from `X-Sandbox-Uid` or the path segment), while skipping `/healthz` and untraced status probes.

### Experimental TLS admission decisions

`egress.mitm.tls.connections_total` is emitted only by the experimental credential-bound sidecar runtime. `mode` is always `credential-bound`; no new configuration or public interception mode is enabled. The existing request-weighted shadow metric remains separate.

| `decision` | Allowed `reason` values |
|---|---|
| `decrypt` | `binding_host` |
| `passthrough` | `ech`, `no_sni`, `static_ignore`, `no_binding_host` |
| `deny` | `unknown_identity`, `invalid_sni`, `snapshot_missing`, `generation_mismatch`, `invalid_input`, `registry_exhausted`, `admission_disabled`, `ssl_insecure`, `malformed_extensions` |

Each final ClientHello admission decision increments the counter once. A new handshake admission on the same transport is another decision; HTTP/1.1 requests and HTTP/2 streams do not increment it. `decrypt` means the registry admitted decryption, not that tracking, the TLS handshake, or later HTTP/2 handling succeeded. `snapshot_missing` includes bootstrap without an installed snapshot and a closed registry.

Collection uses best-effort `ctx.log.warn` events forwarded to Go. Record failures do not alter admission; events may be lost and add logging cost. No hostname, credential, subject identifier, revision, or raw error is added as a metric label. The closed label set bounds cardinality but does not authenticate the log source: use this as an operational observation, not security evidence or a standalone paging signal. Failed handshakes may produce no HTTP requests, so handshake event volume is not necessarily below request volume.

### Experimental Fast Sandbox budget and transition metrics

These metrics exist only for the experimental Fast Sandbox credential-bound mode, that is, when the per-child TLS admission flag is on. Revision-only children, a disabled flag and the legacy sidecar record none of them. No configuration is added.

`egress.mitm.tls.registry.occupancy` and `egress.mitm.tls.registry.configured_budget` are recorded from addon budget events at each admission and release. `profile` is always `fast-sandbox`; `scope` is `process` or `subject`. Both use slot buckets from `0` to `1048576`. They are event-weighted observations: a subject observation is not an aggregate gauge, and neither histogram reports how many connections are open now.

`egress.credential_vault.transitions_total` and `egress.credential_vault.transition.duration` are recorded by the Go subject worker. Each completed IPC call that still belongs to the current, non-cancelled child is one observation on both instruments: a Register, Suspend or Unload command, each lifecycle Reconcile, each snapshot Apply and each snapshot Reconcile. A retried or reconciled operation therefore contributes several observations. Duration is the call itself, in seconds, including its internal IPC; it excludes queue wait and the delay between retries, and it is not a connection drain time. Buckets run from `0.0005` to `10` seconds.

| Label | Values |
|---|---|
| `transition` | `register`, `install`, `suspend`, `unload`, `replay`, `unknown` |
| `result` | `ok`, `rejected`, `indeterminate`, `failed`, `unknown` |

`replay` marks the Register and snapshot install rebuilt when a new child is published, including their reconciles. `ok` is a confirmed success, including the existing no-op Suspend when the receiver has no matching subject generation. `rejected` is a structured rejection, including receiver rejection and locally detected decision-epoch exhaustion. `indeterminate` means the outcome is not yet confirmed and the worker keeps reconciling. `failed` covers local validation failures and confirmed non-installs, such as an acknowledged Abort. `unknown` is a fixed fallback for an unrecognized value; normal execution does not produce it. Results come from protocol state, never from error text. Intents dropped before sending, and results from a cancelled or replaced child, are not recorded.

`egress.credential_vault.install.queue.duration` records one sample when the worker dispatches a queued snapshot to an installer for the current credential-bound child. It measures from queue acceptance to the first dispatch, excluding snapshot construction, Apply, readback, and retries of that install. A coalesced snapshot keeps its queue position and starts timing at the newer snapshot's acceptance. A replay starts timing when the new child queues it. Its only metric-specific label is `transition`, with `install` for a normal snapshot and `replay` for a rebuilt one. It uses the IPC duration histogram's bucket boundaries, with waits longer than `10` seconds in the overflow bucket.

The queue histogram covers dispatched installs, including rejected installs and installs whose HTTP caller timed out or cancelled. Superseded, removed, stale, or otherwise undispatched intents contribute no sample. Read the distribution alongside HTTP 503 and timeout rates to account for requests that never reach dispatch. Mode `all`, revision-only children, and legacy sidecars do not emit this histogram.

No subject, hostname, credential, socket path, revision, generation or error text becomes a label or a new log field. Collection is best effort and does not change worker behavior. The transition counter and IPC duration histogram are updated separately, so collection can observe a temporary difference between their counts. These metrics are operational observations only: they are not evidence that requests drained, that isolation holds or that credential injection succeeded.

### `system` vs `process`

They measure different things, and the difference matters because this sidecar runs **per sandbox**:

- `egress.system.*` comes from gopsutil, i.e. `/proc/meminfo` and `/proc/stat`, which inside a container describe the **node**. Every sandbox on a node therefore publishes the same figure under its own `sandbox_id`. Do not chart these "by sandbox": the series look per-sandbox but are N copies of one node number. Prefer kubelet/cAdvisor or a node exporter for node-level data.
- `egress.process.*` is read from the sidecar's own cgroup (v2 `memory.current` and `cpu.stat`, falling back to v1 `memory.usage_in_bytes` and `cpuacct.usage`), so it really is per sandbox.

`egress.process.cpu.time` is a **cumulative counter of consumed seconds**, not a sampled ratio: use `rate()` on it. Both `process` instruments are registered only if their cgroup files can be read — a runtime that does not expose cgroupfs (a sandbox pod under `secure_runtime`, for instance) gets no series at all, rather than a flat zero that reads like an idle sidecar.

### DNS latency histogram boundaries

`egress.dns.query.duration` declares its bucket boundaries explicitly:

```
0.001  0.0025  0.005  0.01  0.025  0.05  0.1  0.25  0.5  1  2.5  5  10  15  30  60  120  300  600
```

The instrument records **seconds**, while the SDK default boundaries are the spec's millisecond ladder (`0, 5, 10, … 10000`), so every realistic latency would fall into the single `le=5` bucket and the quantiles would be meaningless. The coarse tail exists because the recorded duration covers the **whole resolver chain**: forwarding walks the upstreams serially, each with the full timeout (`OPENSANDBOX_EGRESS_DNS_UPSTREAM_TIMEOUT`, 2s by default), so a query can legitimately take `timeout x len(upstreams)`. A late **success** lands in the tail too, not only an exhausted failure. The chain has no finite worst case (`OPENSANDBOX_EGRESS_DNS_UPSTREAM` accepts an unbounded resolver list), so past the last boundary quantile resolution is lost by construction and `_count` is what remains. Both successful and failed lookups feed this histogram, so its tail mixes slow resolutions with exhausted retry chains.

### Failure signals

`egress.dns.query.failed_total` and `egress.policy.denied_total` answer different questions, and confusing them inverts the diagnosis:

- **denied** — the policy did its job. The workload asked for something it is not allowed to reach. Expected traffic in a working system.
- **failed** — the sidecar could not do its job. The workload asked for something allowed and got `SERVFAIL`. Never expected.

`reason` comes from a closed set, so the counter's cardinality is fixed and neither the queried name nor the error text is ever attached:

| `reason` | Meaning |
|---|---|
| `no_upstreams` | No resolvers configured or discovered. |
| `upstream_error` | Every resolver failed to answer (network error, timeout). |
| `empty_response` | A resolver returned a nil message. |
| `rcode` | The last resolver answered with a failover-worthy rcode, e.g. `SERVFAIL`. |

`egress.nftables.updates.failed_total` covers another silent failure class. Its `operation` attribute is one of `static_apply`, `dynamic_add`, `remove`, or — in the fast-sandbox profile (OSEP-0022) — `deny_first`, `reset`. `dynamic_add` is the one to alert on: a failed add means the kernel never learned about IPs the policy allows, so the chain drops traffic that should pass — which looks exactly like a policy denial from inside the sandbox while `egress.policy.denied_total` stays flat.

`egress.dns.reply.failed_total` covers the last silent failure class: a query that was **handled** (decided, maybe forwarded and answered upstream) whose reply write then failed. Its `stage` attribute is one of `malformed`, `unknown_source`, `deny`, `upstream_error`, `answer`, and every failure also emits a `[dns] reply write failed (stage=… remote=… question=…)` warning with the remote address and query name. Alert on any nonzero value: like `dynamic_add`, an `answer`-stage failure means traffic the policy allows is not reaching the client.

A `static_apply` failure happens during startup, where the sidecar logs and exits. Metrics leave through a periodic reader and `os.Exit` skips the deferred shutdown, so that path flushes telemetry explicitly before terminating — otherwise the one sample explaining why the sidecar died would never be exported.

### Automatic egress allow rule

When an OTLP destination is configured — the endpoint env vars, or the node-IP fallback (`HOST_IP` / `/etc/hostinfo`) when both are unset — egress automatically injects an always-allow egress rule for that host (domain or IP, any port), so telemetry export works under the default deny-all policy without manually managing allowlist rules. This also covers the sidecar's own metric export, which shares the sandbox network namespace and would otherwise be blocked by its own egress chain.

- Precedence: `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` wins over `OTEL_EXPORTER_OTLP_ENDPOINT`; the node-IP fallback (`HOST_IP` → `/etc/hostinfo`) applies only when neither is set. Specifically when `HOST_IP` (not `/etc/hostinfo`) provides the fallback, egress also allows `sandbox.host.local` and resolves it locally in the egress DNS proxy to `HOST_IP` (returning `NXDOMAIN` when `HOST_IP` is unset) so sandbox processes without `HOST_IP` (such as `execd`) can reach the host collector. A set-but-invalid endpoint never falls back (the exporter does not either), so no rule is injected in that case.
- Use an endpoint URL for either protocol, such as `https://collector.example:4318/v1/metrics` for HTTP/protobuf or `http://collector.example:4317` for gRPC. Bare `host:port` or `host` values cannot produce an automatic allow rule; a trailing root dot on FQDNs is trimmed to match DNS policy normalization.
- The rule lives in the always-allow layer: it survives user `POST`/`PATCH`/`DELETE` policy updates and always-rule file reloads. Operators can still block the target with `deny.always`, which takes precedence.
- Rules are host-scoped (any port), matching the egress rule model; ports are not enforced per rule.

::: warning
Use a fully-qualified service name or an IP in the endpoint. Single-label names (e.g. `otel-collector`) are subject to resolver search-domain expansion, and the deny-all DNS proxy answers the expanded names (e.g. `otel-collector.<ns>.svc.cluster.local`) with NXDOMAIN without falling back to the bare name, so the auto-generated exact-host allow rule would not be reached.
:::

### Shared attributes

- `sandbox_id` from `OPENSANDBOX_EGRESS_SANDBOX_ID` (when set). Without it the sidecars of different sandboxes export identical attribute sets, so their series collide in the backend — which matters most for the per-sandbox `egress.process.*` gauges.
- extra key/value attributes from `OPENSANDBOX_EGRESS_METRICS_EXTRA_ATTRS` (when set)

### Endpoint configuration

Egress uses the [shared protocol and endpoint configuration](#export-endpoints), including node-IP fallback when neither endpoint is set. An explicit HTTP/protobuf configuration is:

```bash
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="http://otel-collector.sandbox.svc.cluster.local:4318"
# An IP endpoint works as well:
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="http://10.0.0.5:4318"
```

The server can inject the endpoint into every egress sidecar via `[egress].otlp_endpoint`; see [egress observability](/architecture/network/egress#observability-opentelemetry).

### Structured logs (JSON)

Egress structured logs are emitted by zap (typically to stdout). OTLP log export is not implemented in-tree.

- Common fields: `sandbox_id` (when `OPENSANDBOX_EGRESS_SANDBOX_ID` is set), key/value pairs from `OPENSANDBOX_EGRESS_METRICS_EXTRA_ATTRS` merged into the root logger, and `opensandbox.event` identifying the event family.
- DNS forwarding retains the info event `opensandbox.event=egress.outbound` with `target.host` and, where applicable, `target.ips` or `error`. Rejections retain their existing warnings; they are **not** `egress.outbound` events. In both record types, `target.host` is `.` for the DNS root.
- To find DNS policy decisions across both record types, filter on `dns.policy.decision` (`allow` or `deny`) and `target.host`. `dns.stage` distinguishes `answer`, `upstream_error` and `policy_error` (grant installation failed) on the allow path, and `deny` (evaluated policy) from `no_applicable_policy` (the selector failed closed) on the deny path. `dns.response_code` is the numeric RCODE selected for the client. For example, `allow` with RCODE `2` (SERVFAIL) means the DNS query was permitted but failed; RCODE `3` (NXDOMAIN) alone does not imply a policy rejection.
- Infrastructure names forwarded without a sandbox policy decision omit these decision fields. Log levels, sampling and host skip rules still apply: an emitted record describes a decision, not proof that the client received the reply or that a TCP/UDP connection was permitted.
- Policy lifecycle: `opensandbox.event=egress.loaded` (initial effective policy loaded), `egress.updated` (policy update applied), `egress.update_failed` (policy update failed), with `egress.default` (`allow`/`deny`), `rules`, and `error` fields.

## Ingress gateway

Meter: `opensandbox/ingress` · Service name: `opensandbox-ingress-<version>`.

For distributed tracing, `ingress` opts in to OTLP trace export (`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `OTEL_EXPORTER_OTLP_ENDPOINT`, with `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` / `OTEL_EXPORTER_OTLP_PROTOCOL` supporting `http/protobuf` or `grpc`), extracts inbound W3C `traceparent`/`tracestate` headers into an HTTP SERVER span (`{method}`, carrying `fast_sandbox.sandbox_name`), propagates lowercase W3C metadata on outgoing FastPath gRPC calls (`ResolveEndpoint`, `GetSandbox`, `ResumeSandbox` — including wake-on-access `ingress.wake.flight` background restores while detaching caller cancellation), and injects `traceparent`/`tracestate` into upstream HTTP/WebSocket proxy requests toward `fast-sandbox-proxy`. For WebSocket upgrades, the ingress SERVER span stays open for the lifetime of the session and is exported when the connection closes. Sampling defaults to `ParentBased(AlwaysOn)` and can be tuned with `OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG` or disabled via `OTEL_TRACES_EXPORTER=none`.

### HTTP requests & routing

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `ingress.http.request.count` | Counter | — | `http_method`, `http_status_code`, `proxy_type`, `outcome` | Completed proxy requests, including aborted streams |
| `ingress.http.request.duration` | Histogram | `ms` | `http_method`, `http_status_code`, `proxy_type` | Full request duration |
| `ingress.requests.active` | UpDownCounter | — | `proxy_type` | In-flight proxy requests, including pending WebSocket handshakes |
| `ingress.routing.resolution.duration` | Histogram | `ms` | `routing_result` | Each provider endpoint resolution, excluding parsing, access verification, and wake waits |

Request counters and durations are recorded when proxy handling ends. WebSocket duration includes the connection lifetime, and HTTP duration includes streaming response bodies (including SSE), not just time to first byte. Separate `proxy_type` in latency dashboards; WebSocket completion rate is not handshake arrival rate. `requests.active` measures unfinished work.

Request `outcome` values are `upstream_response`, `routing_error`, `wake_error`, `upstream_error`, `stream_aborted`, `canceled`, and `ingress_error`. An upstream response may itself be a 5xx; combine outcome with the actual status code. A stream can abort after a 200 or 101 was committed, so status alone does not indicate successful delivery. The outcome label is attached only to the counter to limit histogram cardinality.

### Upstream connectivity

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `ingress.upstream.connect.duration` | Histogram | `ms` | `connect_result`, `proxy_type` | Upstream TCP dial duration |

Use histogram count for routing resolution and connection attempt rates, grouped by their result labels. Connection attempts are not request counts: pooled HTTP connections can serve multiple requests.

### Network readiness (shadow assessment)

Reported for the most recent complete window; tuned by the `--network-readiness-shadow-*` flags. Shadow gauges never gate traffic. `qualified=0` means insufficient evidence, not a healthy network. These sampled states do not replace connection failure-rate monitoring; export intervals longer than the window may miss transient states. Window counts and distinct-target details are logged when the observed assessment state changes.

| Metric | Type | Unit | Description |
|---|---|---|---|
| `ingress.network.shadow.qualified` | Observable Gauge | — | 1 when the window has enough samples |
| `ingress.network.shadow.degraded` | Observable Gauge | — | 1 when the qualified window is degraded |

### Wake-on-access (OSEP-0024)

Emitted when wake-on-access is enabled. Restore saturation, parking-lot shedding, policy gate failures, and Redis write drops are the signals to watch.

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `ingress.wake.duration` | Histogram | `s` | `outcome` (`ready`/`timeout`/`not_found`/`canceled`/`error`) | One measurement per completed local wake flight, including background completion after callers leave |
| `ingress.park.active` | UpDownCounter | — | - | Requests holding a parking slot, including restore-permit queueing |
| `ingress.park.wait.duration` | Histogram | `s` | `outcome` (`served`/`budget_exhausted`/`canceled`/`error`) | Time from parking admission until exit, including permit queueing and all timeout/cancellation exits |
| `ingress.park.shed` | Counter | — | - | Requests shed because the parking lot was full |
| `ingress.wake.restore.active` | UpDownCounter | — | - | Wake flights currently holding a restore permit (the concurrent-restore gauge) |
| `ingress.idlep.policy.reads` | Counter | — | `outcome` (`allowed`/`denied`/`error`) | Idle-policy gate outcomes; sustained `error` means an RBAC or apiserver problem |
| `ingress.activity.writes_dropped` | Counter | — | - | Dropped activity observations, including queue overflow and Redis write failures |

Wake duration measures the ingress-side resume workflow, not pure runtime restore time or globally deduplicated restores. Multiple parked requests can share one flight; histogram count provides completed-flight counts by outcome. Policy reads count gate decisions, including cached decisions, not Kubernetes API calls.

### Metric migration

Ingress exports 14 application metrics. Use node/container monitoring for CPU, memory, and system TCP connections; ingress no longer exports `ingress.system.cpu.usage`, `ingress.system.memory.usage_bytes`, or `ingress.connections.active`.

Replace `ingress.routing.resolutions.count` and `ingress.upstream.connect.count` queries with the corresponding duration histogram count. Replace `ingress.wake.flights` dashboards with `ingress.wake.duration` count and latency; the old participation outcomes (`triggered`/`joined`/`none`) have no one-to-one mapping to terminal outcomes. The four shadow gauges `attempts`, `signal_failures`, `distinct_targets`, and `distinct_signal_targets` under `ingress.network.shadow.*` are removed in favor of assessment-change logs.

Update dashboards for the request counter's new outcome dimension, the narrower per-resolution routing duration, and the expanded parking duration. There are no compatibility aliases for removed metrics.

**Attribute values:**

- `proxy_type`: `http` | `websocket`
- `routing_result`: `success` | `not_found` | `not_ready` | `error`
- `connect_result`: `success` | `timeout` | `unreachable` | `refused` | `dns_error` | `canceled` | `other`

### Endpoint configuration

```bash
export OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="http://otel-collector:4318"
```

Ingress uses the [shared protocol, endpoint, and node-IP fallback configuration](#export-endpoints). Disable export with `OTEL_SDK_DISABLED=true` or `OTEL_METRICS_EXPORTER=none`. Default temporality: delta for synchronous Counter/Histogram, cumulative for observable gauges — override with `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE`.

## Node agent

The node agent exports six pipeline metrics across all enabled Sources, with no sandbox, Pod, stream, source type, or sink type labels:

| Metric | Type | Unit | Attributes | Description |
|---|---|---|---|---|
| `opensandbox.nodeagent.records` | Counter | - | — | Records admitted after reserving queue budget, before handing them to a worker; not successful deliveries. Excludes records rejected by the drop policy and stream-end events. |
| `opensandbox.nodeagent.delivered.records` | Counter | - | — | Records whose Sink `Consume` and Source `Acknowledge` both succeeded; incremented by the batch's record count once, regardless of internal retries. Excludes intentional drops and stream finalization; storage durability depends on the Sink's delivery guarantee. |
| `opensandbox.nodeagent.drops` | Counter | - | `reason` | Records intentionally dropped by pipeline admission under the `drop` policy, counted only after the Source acknowledges the drop. Reasons: `pipeline-record-too-large`, `pipeline-rate-limit`, `pipeline-queue-limit`. Does not cover losses inside Sources. |
| `opensandbox.nodeagent.operation.errors` | Counter | - | `operation`, `error_type` | Failed attempts of Sink consume/finalize or Source record/end acknowledgement, including both retryable and non-retryable errors. Each failed call counts once, not once per affected record. |
| `opensandbox.nodeagent.queue.bytes` | UpDownCounter | `By` | — | Outstanding estimated queue-budget bytes, including worker buffers, batches being written, and records waiting for acknowledgement. Released on completion or cleanup; not process RSS or log payload size. |
| `opensandbox.nodeagent.sink.consume.duration` | Histogram | `ms` | — | Duration of each Sink `Consume` attempt, including failed attempts. One observation per batch attempt; excludes retry backoff, Source acknowledgement, and finalization. |

`operation.errors` uses only four operation values: `sink.consume`, `source.acknowledge`, `sink.finalize`, and `source.acknowledge_end`. `error_type` is `retryable` or `non_retryable`, following the Source/Sink retryability contract; unclassified errors are retryable. Errors matching an already-ended parent context are excluded, while a single Sink call timing out under an active parent context is counted. This metric does not cover configuration, Source startup, state-database, or input-validation failures; monitor `/readyz` and agent logs for those failures.

Queue bytes use the admission estimate: 512 bytes per record plus the lengths of its body, record ID, acknowledgement-token value, record attribute keys/values, and delivery metadata keys/values. A decreasing queue does not prove delivery: worker failure and shutdown also release budget. Likewise, admission minus completion is not a loss counter because of in-flight batches, replay, and process restarts; these metrics are operational signals, not an exactly-once accounting ledger.

::: warning Metric migration
`opensandbox.nodeagent.bytes` and `opensandbox.nodeagent.retries` are no longer exported. Remove cumulative estimated-byte queries; use `queue.bytes` for current queue pressure and `records`/`delivered.records` rates for record throughput. Replace retry-error queries with `operation.errors{error_type="retryable"}` and alert separately on `non_retryable` errors. The retryable series counts failed calls, not proof that another attempt ran. `drops` now has a `reason` attribute; aggregate over it for total drops. The queue metric now explicitly declares unit `By`; check your Collector's unit-suffix translation when migrating backend queries.
:::

It requires an explicit endpoint — the node-IP fallback used by other components is disabled (`DisableEndpointFallback`):

```yaml
opensandbox-node-agent:
  extraEnv:
    - name: OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
      value: http://otel-collector.observability:4318/v1/metrics
```

See [node agent configuration](/guides/node-agent) for the full agent setup.

## SDK metrics

The SDKs report sandbox creation latency to the lifecycle server (`POST /v1/metrics/events`), which the server exports as `opensandbox.sandbox.create.duration` when `[otel]` is enabled, and can emit pool warmup traces through the application's own OpenTelemetry provider. Client-side enablement and disablement are covered in [SDK observability](/sdks/observability).

### Scan containment

Optional [scan detection and quarantine](/guides/scan-detection) emits `egress.quarantine.total{profile,trigger}` after positively confirmed containment, and `egress.quarantine.active` for current or restored isolation. Monitor `egress.drop_telemetry.sampler_up`: counter-only degradation does not provide scan detection. Audit evidence and the independent notification webhook are bounded; they do not change the DNS denied-hostname webhook.
