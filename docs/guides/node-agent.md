---
title: Node Agent Configuration
description: Deploy the OpenSandbox Node Agent DaemonSet to collect sandbox container logs, syscalls, and Firecracker VM console output to local files or OSS.
---

# Node Agent Configuration

The [Node Agent](/architecture/data-plane/node-agent) is an optional Linux `DaemonSet` that collects sandbox `stdout`/`stderr`, optional eBPF syscalls, and optional Fast Sandbox Firecracker serial console output across cluster nodes, writing tamper-evident generations and finalization markers to local files or Alibaba Cloud OSS. No per-sandbox request changes are required.

## Deploy and Verify

Enable `opensandbox-node-agent.enabled=true` on the `opensandbox` umbrella chart, or install `manifests/charts/node-agent` directly. Always set a real `config.clusterID` before going live — changing `clusterID` or `sink.*` later changes the target identity and requires a full drain.

```bash
helm upgrade --install node-agent manifests/charts/node-agent \
  --namespace opensandbox-system \
  --create-namespace \
  --set config.clusterID=prod-cluster

kubectl rollout status daemonset -l app.kubernetes.io/component=node-agent -n opensandbox-system

# Check /readyz on a DaemonSet Pod (turns ready only when config, state dir, and sink pass validation)
NODE_AGENT_POD=$(kubectl get pod -n opensandbox-system -l app.kubernetes.io/component=node-agent -o jsonpath='{.items[0].metadata.name}')
kubectl port-forward -n opensandbox-system "pod/${NODE_AGENT_POD}" 8080:8080
curl http://127.0.0.1:8080/readyz   # {"ready":true,"reasons":[]}
```

If the container log watcher overflows, `/readyz` reports `watch-overflow`. The Agent clears this reason after it records the coverage gap and successfully rescans the logs. The `watch-discontinuity` gap and any other readiness failures remain.

## Choose a Storage Sink

Each agent writes to one sink under `<keyPrefix>/<clusterID>/<namespace>/<sandbox_id>/<pod_uid>/` (values below show standalone `node-agent` chart keys; prefix with `opensandbox-node-agent.` under the umbrella chart):

::: code-group

```yaml [Alibaba Cloud OSS (Production)]
config:
  clusterID: prod-cluster
sink:
  type: oss
  oss:
    endpoint: https://oss-cn-zhangjiakou.aliyuncs.com   # HTTPS required
    bucket: my-sandbox-logs
    keyPrefix: logs
    existingSecret: nodeagent-oss-credentials           # Keys: access-key-id, access-key-secret[, session-token]
```

```yaml [Local File Sink (Single-Node / Dev)]
config:
  clusterID: dev-cluster
sink:
  type: file
  file:
    path: /var/lib/opensandbox/nodeagent-data           # Keep in sync with hostPaths.fileData
    maxBytes: 1073741824                                # Rotate generation at 1 GiB
    maxFiles: 16
    maxTotalBytes: 10737418240
    retention: 24h
```

:::

- **OSS bucket & least-privilege rules**:
  - Issue **append/read/write-only** credentials to `nodeagent-oss-credentials` (never grant `DeleteObject` to node agents; run offline retention cleanup with [`nodeagent-oss-cleanup`](https://github.com/opensandbox-group/OpenSandbox/tree/main/components/nodeagent/cmd/oss-cleanup) using separate admin credentials).
  - The OSS bucket must have **versioning disabled**, **no WORM retention policy**, and **no bucket lifecycle deletion rule** overlapping `<keyPrefix>/<clusterID>/` (otherwise startup fails permanently to protect completeness markers).

## Optional Collection Sources

By default, `config.sources` collects `["container-logs"]` from Pods carrying `opensandbox.io/id` (skipping unallocated warm-pool Pods).

### Opt into eBPF syscall collection

Add `syscalls` on Linux `5.11+` nodes with unified `cgroup v2` and `/sys/kernel/tracing` mounted (the Helm chart automatically adds read-only cgroup/tracefs mounts plus `BPF` and `PERFMON` capabilities):

```yaml
config:
  sources:
    - container-logs
    - syscalls
```

Syscall streams land under `<clusterID>/_streams/syscall/...` (early syscalls before container-ID attachment are honestly marked `incomplete` rather than fabricated).

## Opt into VM console collection

Add `vm-console` to collect Fast Sandbox Firecracker guest serial console output (`/dev/console`, kernel, and init logs — distinct from `execd` command output) under `<clusterID>/_streams/vm-console/<namespace>/<sandbox_id>/<sandbox_uid>/console.log`:

```yaml
config:
  sources:
    - container-logs
    - vm-console
hostPaths:
  vmConsole: /var/lib/fast-sandbox/firecracker   # Must match fast-sandbox chart runtime.stateRoot
```

Ensure the `node-agent` DaemonSet's `nodeSelector` and `tolerations` cover your Firecracker runtime nodes (typically labeled `fast-sandbox.io/firecracker-node=true`).

## Key Helm Values and Operational Rules

| Value | Default | Purpose |
|---|---|---|
| `config.clusterID` | `"dev-cluster"` | Immutable cluster identifier in object keys and target identity. |
| `config.sources` | `["container-logs"]` | Active sources (`container-logs`, `syscalls`, `vm-console`). |
| `config.stateDir` / `hostPaths.state` | `/var/lib/opensandbox/nodeagent` | Persistent `hostPath` for checkpoints and finalize intents (**never delete or rotate while running**). |
| `config.memoryBudgetBytes` / `perSandboxQueueBytes` | `256 MiB` / `16 MiB` | Estimated global and per-sandbox memory budgets for outstanding records. |
| `config.dropPolicy` | `"block"` | `"block"` applies backpressure; `"drop"` discards excess records and marks the stream gap. |
| `config.maxLineBytes` | `1 MiB` | Maximum single log line size before accounted drop. |
| `extraEnv` (`OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) | Unset | Explicit OTLP endpoint required to export `opensandbox.nodeagent.*` [metrics](/guides/telemetry#node-agent). |

Node Agent estimates the memory held by each record until acknowledgement. At the default `GOGC=100`, it budgets four times the body buffer capacity for the original, encoded output and growth between garbage collections. It budgets eight times the token buffer capacity for source tracking, acknowledgement and temporary copies, including GC growth. It also counts record and metadata overhead.

Allow additional container memory for the Go runtime, Kubernetes discovery and filesystem cache. Higher `GOGC` values or disabled garbage collection can increase peak memory. Existing budgets may trigger backpressure sooner, and a stream worker flushes before `flushInterval` when its current batch fills the per-sandbox queue budget for another record or when admission backpressure requests space from queued streams. Startup validation includes truncation and continuation markers and encoding buffers. Tokens and metadata can require more space. VM console queues require at least 4 KiB. Increase custom budgets if validation fails.

At startup, Node Agent sets the Go soft memory limit to 80% of the finite cgroup limit it detects (409.6 MiB in a 512 MiB container). Set `GOMEMLIMIT` to override it or `GOMEMLIMIT=off` to disable it. Without a detected limit, Node Agent leaves the runtime setting unchanged. The check does not track later changes or tighter ancestor limits. The soft limit guides garbage collection without enforcing a container cap or changing queue budgets.

- **Changing `sink.*` or `config.clusterID`**: Scale the DaemonSet to `0` so open streams finalize, drain/clean up the old target, then update values and redeploy.
