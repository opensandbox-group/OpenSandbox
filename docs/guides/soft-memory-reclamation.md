---
title: Soft Memory Reclamation
description: Enable opt-in, watermark-driven L1 soft memory reclamation for short-idle Firecracker sandboxes on ResourceAware pools.
---

# Soft Memory Reclamation

On [Resource-Aware Scheduling](/guides/resource-aware-scheduling) Firecracker pools, default Free Page Reporting (FPR) returns memory that guest processes explicitly free, but leaves cold guest kernel page caches, reclaimable slabs, and unmodified `file_mapped` snapshot pages resident on the host. Experimental L1 soft memory reclamation proactively reclaims that cold memory from short-idle microVMs before pool usage reaches admission-pressure watermarks, without pausing vCPUs or dropping active sessions.

::: warning Experimental Feature
Soft memory reclamation is opt-in and disabled by default (`FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM=false`). When disabled or unset, Fastlet starts zero reclamation loops, issues zero balloon IPC calls, and registers no soft-reclamation metrics.
:::

## How It Fits Into Pool Memory Management

| Layer | Trigger Threshold | Target Memory | Operational Role |
|---|---|---|---|
| **Free Page Reporting (FPR)** | Continuous (passive) | Freed anonymous guest pages | Default baseline that returns explicitly freed guest RAM to the host |
| **Soft Memory Reclamation (L1)** | Derived below admission low watermark (default `75%` → `72%`) | Cold guest page cache, reclaimable slabs, and clean `file_mapped` pages on short-idle VMs | Buffers pool memory pressure ahead of admission throttling without pausing VMs |
| **Admission Pressure Gates** | High/low watermarks (default `90%` / `80%`) and PSI | New sandbox creations | Rejects new admissions with retryable `429` before aggregate memory saturates |
| **Hard Subtree Budget & Pause** | `100%` runtime cgroup budget or explicit/auto pause | Active anonymous working sets | Contains OOMs to the runtime subtree (`memory.oom.group=0`) or checkpoints long-idle VMs via [Auto-Pause & Wake-on-Access](/guides/auto-pause-wake) |

Soft memory reclamation does not replace hard budgets or [Pause & Resume](/guides/pause-resume). If multiple co-located microVMs actively allocate anonymous working sets at the same time, neither FPR nor L1 soft reclamation can prevent admission throttling or host OOM.

## Prerequisites

- **`ResourceAware` Firecracker pool**: Soft reclamation runs only on Firecracker `SandboxPool`s configured with `sandboxResources.mode: ResourceAware`, bounded runtime cgroups, and memory admission enabled. `LegacySlot` pools, containerd pools, and pools without memory admission skip soft reclamation automatically.
- **Templates with stats-capable balloon configuration**: Current golden templates (and `rootfsOnly` cold boots) configure Firecracker's balloon device with `stats_polling_interval_s: 65535`, allowing Fastlet to enable short stats polling on demand. Pre-existing templates built with `stats_polling_interval_s: 0` cannot negotiate balloon statistics after boot; Fastlet detects them automatically and skips balloon inflation rather than inflating blindly.
- **Host kernel `>= 5.19` (optional cgroup channel)**: On Linux `>= 5.19` with cgroup v2 `memory.reclaim`, Fastlet also evicts cold unmodified `file_mapped` pages from idle sandbox leaf cgroups. On older kernels (such as Linux `5.10`), Fastlet logs once and disables the cgroup channel while keeping virtio-balloon reclamation active.

## Enabling Soft Memory Reclamation

Add `FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM` to the `fastlet` container inside your `ResourceAware` `SandboxPool`'s `spec.fastletTemplate`:

```yaml
spec:
  runtime: firecracker
  # ... capacity, maxSandboxesPerPod, etc.
  sandboxResources:
    mode: ResourceAware
    cpu: "1"
    memory: 2Gi
    pids: 128
    overcommitRatio:
      cpu: "4"
      memory: "2"
  fastletTemplate:
    spec:
      containers:
      - name: fastlet
        # ... image, volumeMounts, etc.
        env:
        - name: FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM
          value: "true"
```

### Configuration and Watermark Derivation

While experimental, Fastlet intentionally exposes only the single feature flag so soft reclamation cannot drift out of sync with admission pressure thresholds:

| Environment Variable | Default | Description |
|---|---|---|
| `FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM` | `false` | Enables the L1 soft memory reclamation loop on eligible `ResourceAware` Firecracker Fastlets |

Fastlet derives its activation (`softWatermark`) and hysteresis exit (`targetWatermark`) thresholds automatically from the pool's admission observer low watermark (`FAST_SANDBOX_MEMORY_LOW_WATERMARK`, default `0.80`):

- **`softWatermark`**: `low - min(0.05, 0.1 * low)` (`0.75` at the default `0.80` low watermark). Below this threshold, Fastlet performs zero per-sandbox cgroup reads unless an already-inflated microVM must be watched for CPU rebound.
- **`targetWatermark`**: `soft - min(0.03, 0.1 * soft)` (`0.72` at the default `0.80` low watermark). Active reclamation stops and parks balloon stats polling back to `65535s` once aggregate effective memory drops back to this threshold.
- **Built-in guardrails**: Fastlet checks pool usage every `2s`, requires at least `3s` of continuous quiet time (`< 2%` of one vCPU and no inbound activity) before reclaiming a sandbox, mutates at most `4` sandboxes per tick, preserves at least `256 MiB` of guest `available_memory`, and applies exponential backoff (`30s` → `60s` → `120s`) to saturated sandboxes.

## Wake-Up, Safety, and Lifecycle Coordination

- **Fast wake-up on traffic or CPU activity**: Inbound sandbox requests (observed via `fastlet-proxy` activity notifications and control-plane invocations) and CPU rebounds (`> 10%` of one vCPU) deflate an inflated balloon back to `0 MiB` immediately and re-park stats polling.
- **Guest OOM protection**: Fastlet never encroaches on the `256 MiB` guest available-memory floor. If a guest reports an OOM or kernel `deflate_on_oom` shrinks actual balloon size without forward progress, Fastlet aborts reclamation immediately, deflates to `0 MiB`, and places the sandbox in a `60s` cooldown.
- **Snapshots and Pause/Resume**: Before [Pause & Resume](/guides/pause-resume) or `mode: "full"` snapshots pause a microVM, Fastlet fences the sandbox out of reclamation, synchronously deflates any inflated balloon to `0 MiB` (with a bounded `1s` wait for confirmation), and re-parks stats polling to `65535s` so snapshots never inherit inflated balloons or short polling timers. For `mode: "full"` snapshots and pause checkpoints, a deflate or confirmation error fails closed before pausing the VM; for [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots), Fastlet holds the reclaim fence and logs a warning without aborting disk capture.

## Monitoring

When enabled, Fastlet registers five Prometheus metrics alongside the standard [Resource-Aware Scheduling](/guides/resource-aware-scheduling#monitoring) admission metrics:

| Metric | Type | Labels | Purpose |
|---|---|---|---|
| `fast_sandbox_soft_memory_reclaimed_bytes_total` | Counter | `method` (`balloon`, `cgroup_reclaim`) | Cumulative host bytes reclaimed by channel |
| `fast_sandbox_soft_memory_reclaim_balloon_inflated_mib` | Gauge | — | Current total inflated balloon target (MiB) across sandboxes in this Fastlet |
| `fast_sandbox_soft_memory_reclaim_sandboxes` | Gauge | `state` (`idle`, `reclaiming`, `snapshotting`) | Tracked sandboxes by reclamation state (excludes `active` sandboxes) |
| `fast_sandbox_soft_memory_reclaim_balloon_api_duration_seconds` | Histogram | `operation` (`get_config`, `get_stats`, `inflate`, `deflate`, `stats_interval`, `wait_deflate`), `result` (`success`, `error`, `unsupported`, `timeout`) | Latency and outcome of Firecracker balloon calls |
| `fast_sandbox_soft_memory_reclaim_oom_events_total` | Counter | `scope` (`aggregate`, `leaf`, `guest`), `reclaim_state` (`idle_below_watermark`, `active_reclaiming`, `reclaimed_sandbox`) | OOM kill deltas correlated with reclamation state |

Alert on any sustained increase in `fast_sandbox_soft_memory_reclaim_oom_events_total`, repeated `wait_deflate` timeouts in `fast_sandbox_soft_memory_reclaim_balloon_api_duration_seconds`, or `fast_sandbox_fastlet_resource_admission_state` remaining non-`OPEN`.

## Rollout and Operational Notes

- **Rebuild legacy golden templates**: Templates built before stats-capable balloon defaults boot with `stats_polling_interval_s: 0` and safely skip balloon reclamation. Rebuild them with [OCI Templates](/guides/oci-templates) (`osb template create`) to enable virtio-balloon reclamation.
- **Canary on Linux `>= 5.19` nodes**: When enabling soft reclamation for the first time on Linux `>= 5.19` nodes where `<leaf>/memory.reclaim` is active, start with a small canary pool and monitor aggregate `memory_psi_some_avg10` and `fast_sandbox_fastlet_resource_admission_state`.
- **Disabling cleanly**: Updating `SandboxPool.spec.fastletTemplate` (setting `FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM` to `"false"` or removing it) rolls out replacement Fastlet Pods safely while existing sandboxes finish on previous pods, and migrating onto a new `SandboxPool` is equally clean. Avoid restarting an existing Fastlet container in place with the flag disabled while already-inflated sandboxes are still running on it, because the default-off path issues zero balloon IPCs and will not scan or deflate balloons inflated before the restart.
- **Rolling upgrades**: Mixed `fastlet` and `fastlet-proxy` versions degrade gracefully. If an older `fastlet-proxy` does not serve the activity-watch endpoint, Fastlet logs once and falls back to control-plane invocation and CPU-rebound wake-up.
