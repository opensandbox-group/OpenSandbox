---
title: Resource-Aware Scheduling
description: Configure LegacySlot or ResourceAware overcommit scheduling on Fast Sandbox pools.
---

# Resource-Aware Scheduling

Every Fast Sandbox (`fsb-`) instance runs inside a pre-warmed Fastlet Pod managed by a Kubernetes [`SandboxPool`](/architecture/fast-sandbox/scheduling). `SandboxPool.spec.sandboxResources` selects one of two immutable scheduling modes (no Lifecycle Server flags required):

| Mode | Resource Accounting | Per-Sandbox Sizing | Best Fit |
|---|---|---|---|
| `LegacySlot` (default) | Fixed slot count (`maxSandboxesPerPod`) | Identical fixed shape for all sandboxes | Homogeneous workloads |
| `ResourceAware` | Derived request ledger + pool overcommit ratios + host memory-pressure gates | Heterogeneous per-sandbox `cpu` / `memory` limits | Mixed small/large workloads at higher node density |

## Pool Configuration

::: code-group

```yaml [ResourceAware Pool]
spec:
  sandboxResources:
    mode: ResourceAware
    cpu: "1"          # Default per-sandbox limit when create omits resourceLimits
    memory: 512Mi
    pids: 128         # Always pool-owned (cannot be overridden per sandbox)
    overcommitRatio:  # Required, immutable, both >= 1
      cpu: "4"
      memory: "2"
```

```yaml [LegacySlot Pool (Default)]
spec:
  sandboxResources:
    cpu: "1"
    memory: 512Mi
    pids: 128
```

:::

### How `ResourceAware` admission and enforcement work

1. **Derived request**: Callers specify only runtime `resourceLimits` (never `resourceRequests`). The pool computes each sandbox's committed request as `request = ceil(limit / overcommitRatio)`.
2. **Fastlet ledger & pressure gates**: Each Fastlet Pod has a commitment capacity of `defaultRequest * maxSandboxesPerPod`. A sandbox is admitted only when `committed + request <= capacity` **and** host/cgroup memory-pressure gates (high watermark, PSI, OOM events) are clear. When all Fastlets are full, creation returns a retryable `429` while pool autoscaling grows between `poolMin` and `poolMax`.
3. **MicroVM enforcement**: Firecracker vCPUs (`ceil(milliCPU / 1000)`) and guest RAM (`ceil(bytes / MiB)`) come from the sandbox's **limits**, while its host cgroup leaf gets `cpu.max` from its limit, `cpu.weight` from its derived request, and `pids.max` from the pool.

## How Sandboxes Receive Their Shape

| Creation Source | `LegacySlot` Pool | `ResourceAware` Pool |
|---|---|---|
| Image create **without** `resourceLimits` | Uses pool shape | Uses pool default `cpu` / `memory` limits |
| Image create **with** `resourceLimits` | Must match every pool key (`400` on mismatch) | Overrides per-sandbox `cpu` / `memory` limits (`pids` stays pool-owned; fails with `400` if larger than a single Fastlet's budget) |
| [Template](/guides/oci-templates) create (`templateId`) | Uses pool shape (`resourceLimits` rejected) | Uses the machine shape recorded in the template (`resourceLimits` rejected) |
| `mode: "full"` snapshot restore | Uses pool shape | Replays the snapshot's recorded source limits (caller `resourceLimits`, if passed, must match or returns `400`) |
| [`mode: "rootfsOnly"` snapshot restore](/guides/rootfs-only-snapshots) | Uses pool shape | Inherits recorded limits when omitted, or allows overriding `cpu` and/or `memory` in `resourceLimits` |

## Sizing Overcommit Ratios and Rollout

- **Start conservative on memory**: Free Page Reporting (FPR) reclaims freed guest pages on idle VMs, but cannot prevent OOM if active VMs peak simultaneously or hold large kernel page caches. Start with `overcommitRatio.memory: "1"` when concurrent memory peaks overlap, and raise gradually only after measuring shared cgroup `memory.current` / `memory.max` and PSI on real workloads.
- **Experimental L1 soft reclamation**: To proactively reclaim cold guest page caches on short-idle Firecracker microVMs ahead of admission watermarks, see [Soft Memory Reclamation](/guides/soft-memory-reclamation).
- **Immutable rollout**: Because `spec.sandboxResources` is immutable, roll out or roll back by creating a new `SandboxPool` CR and switching `extensions.poolRef` (or the server's `[kubernetes].fastpath_resource_pool` default) to the new pool name.

## Monitoring

Inspect pool commitment budgets and resolved per-sandbox requests/limits:

```bash
# Pool commitment budget (capacity / committed / free)
kubectl -n opensandbox-dataplane get sandboxpool <pool-name> -o jsonpath='{.status.resources}'

# Resolved request and limit annotations on an individual Sandbox CR
kubectl -n opensandbox-dataplane get sandbox <sandbox-id> \
  -o jsonpath='{.metadata.annotations.fast-sandbox\.io/resolved-request-cpu}'
```

Key Fastlet Prometheus metrics: `fast_sandbox_fastlet_admission_total`, `fast_sandbox_fastlet_resource_admission_state` (alert when non-`OPEN`), and cgroup `memory_bytes`, `memory_psi_some_avg10`, and `oom_kills_total`.
