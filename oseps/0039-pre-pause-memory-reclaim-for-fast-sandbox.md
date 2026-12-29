---
title: Opt-In Pre-Pause Memory Reclaim for Fast Sandbox
authors:
  - "@Yeaury"
  - "@Pangjiping"
creation-date: 2026-12-19
last-updated: 2026-12-22
status: provisional
---

# OSEP-0039: Opt-In Pre-Pause Memory Reclaim for Fast Sandbox

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Bare-Metal KVM Empirical Baseline](#bare-metal-kvm-empirical-baseline)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [1. Public OpenAPI, Server, SDK, and CLI Contract](#1-public-openapi-server-sdk-and-cli-contract)
  - [2. FastPath gRPC and Single-Use `lifecycle.PauseRecord`](#2-fastpath-grpc-and-single-use-lifecyclepauserecord)
  - [3. Template Build-Time Cgroup v2 Split (`sandbox-init` & `OSEP-0031` Coexistence)](#3-template-build-time-cgroup-v2-split-sandbox-init--osep-0031-coexistence)
  - [4. Fastlet Pipeline Ordering, Per-Step Budgets, and Guest Control RPC (`fsb-freeze-v1`)](#4-fastlet-pipeline-ordering-per-step-budgets-and-guest-control-rpc-fsb-freeze-v1)
  - [5. Host-Side Adaptive Gating, Guest-Guided FPR Wait, and Mandatory Workload Thaw](#5-host-side-adaptive-gating-guest-guided-fpr-wait-and-mandatory-workload-thaw)
  - [6. Optional Guest Kernel FPR Acceleration (Sub-300 ms Pre-Pause)](#6-optional-guest-kernel-fpr-acceleration-sub-300-ms-pre-pause)
  - [7. Observability and Phased Rollout](#7-observability-and-phased-rollout)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

This proposal adds an optional, single-use `optimize` boolean (default `false`) to `POST /v1/sandboxes/{sandboxId}/pause` and propagates it through `opensandbox-server`, `fast-sandbox` FastPath (`lifecycle.PauseRecord`), and Fastlet into `fsb-guest-control` (`vsock:1234`). When enabled on Fast Sandbox Firecracker checkpoints, Fastlet runs a capability-gated, step-budgeted pre-pause reclaim pipeline (`freeze_workloads` -> `sync_rootfs` -> *[Phase 2: `trim_rootfs`]* -> `drop_caches=3` -> *[Full only by default: `compact_memory=1`]*), waits within a bounded budget for default guest `virtio-balloon` Free Page Reporting (FPR) while user workloads stay temporarily frozen in their cgroup v2 leaf, and explicitly thaws user workloads before freezing volumes or pausing the VM. Each reclaim step carries an independent enable/timeout budget (`0` = disabled) so a single slow step is skipped without aborting the rest of the chain and Diff checkpoints can disable `compact_memory` by default to prevent dirty-page amplification. Layered Diff snapshot formats remain unchanged, and legacy templates without cgroup v2 separation or `optimize_pause` support degrade gracefully.

## Motivation

Fast Sandbox checkpoints persist all dirty Firecracker guest memory present in host RSS (`OSEP-0008`, `OSEP-0024`). File-heavy coding agent workloads—large repository scans, package installs, or in-guest user-space FUSE mounts that retain duplicate page cache plus `dentry`/`inode`/`fuse_inode` slabs—commonly leave `2.0–2.5+ GiB` of clean, reclaimable guest cache resident in host VMM RAM even when active anonymous heaps are only a few hundred MiB.

- **Checkpoint bloat & immediate-resume stalls**: In bare-metal KVM verification (`4 GiB / 2 vCPU`, `300 MiB` active anon + `2.0–2.5 GiB` clean page cache), unoptimized pauses produced `1,061 MiB` compressed OCI `snapfiles` deltas and stalled immediate `Resume` for `12.87 s` Fastlet runtime (`16.74 s` first-ping) waiting on local `zfile` packaging.
- **Workload cache churn during reclaim & FPR drain**: Because Linux default FPR drains asynchronously over `~1.6–2.2 s`, active user processes (e.g., background builds, language servers, file watchers) can immediately re-dirty files or re-fault dropped cache during the reclaim and FPR wait window. Temporarily freezing the user-workload cgroup v2 leaf (while keeping `fsb-guest-control`—and `execd` when `OSEP-0031` is enabled—in a separate system cgroup) eliminates concurrent cache re-warming without touching `execd` or persisting frozen state into the snapshot.
- **Per-step budget isolation & Diff dirty-page trade-offs**: A monolithic reclaim call with one shared deadline lets a slow `syncfs` or future `fstrim` starve `drop_caches`, and running `compact_memory=1` unconditionally on Diff checkpoints can migrate clean movable pages inherited from a parent layer into new physical frames, marking them dirty in KVM and inflating Diff deltas. Independent per-step budgets (`0` = disabled) isolate slow steps and let Fastlet disable `compact_memory` on Diff captures by default.
- **Distinct from L1 soft memory reclamation**: Runtime L1 reclamation (`fast-sandbox#344`, `#458`) reacts to host pressure via `virtio-balloon` inflation and must deflate to `0 MiB` in `beginSnapshotReclaimFence` before snapshots. Pre-pause optimization reclaims clean cache proactively on explicit `Pause` via guest kernel + default FPR with `balloon.amount_mib == 0`.
- **Opt-in by default**: Pre-pause reclamation trades up to `~1–3 s` of bounded pre-pause work (near-zero when cache is small) and modest post-resume cold reads for `~75–80%` smaller checkpoints and `2–4x` faster immediate resume; latency-sensitive short pauses must keep `optimize: false` by default.

Tracking issues and bare-metal evidence: [fast-sandbox#489](https://github.com/opensandbox-group/fast-sandbox/issues/489), [fast-sandbox#535](https://github.com/opensandbox-group/fast-sandbox/issues/535).

### Goals

- Expose a single backward-compatible `optimize` boolean (default `false`) on `POST /v1/sandboxes/{sandboxId}/pause` across OpenAPI, server, SDKs, CLI, and FastPath.
- Cut memory checkpoint size (`snapfiles`) by `>= 70%` and speed up immediate `Resume` on cache-heavy Firecracker sandboxes while keeping active anonymous processes 100% intact.
- Temporarily freeze user-workload cgroups during reclaim and FPR drain (keeping `fsb-guest-control`—and `execd` under `OSEP-0031`—unfrozen), backed by a guest-side auto-thaw lease and mandatory thaw before `dumpFullSnapshotWindow`, with graceful skip on legacy templates lacking cgroup v2 separation.
- Give each guest reclaim step (`freeze_workloads`, `sync_rootfs`, Phase 2 `trim_rootfs`, `drop_caches`, `compact_memory`) an independent timeout budget (`0` = disabled) so single-step timeouts degrade locally and Diff checkpoints disable `compact_memory` by default.
- Preserve existing layered Diff memory snapshot formats and the `balloon.amount_mib == 0` snapshot invariant without forking Firecracker.
- Guarantee single-use, non-sticky semantics across all pause/resume/rollback/reset/expiration paths and graceful no-op degradation on unsupported runtimes or legacy templates.

### Non-Goals

- Modifying layered Diff snapshot formats or carrying downstream Firecracker patches for [firecracker#6494](https://github.com/firecracker-microvm/firecracker/issues/6494) / [firecracker#6538](https://github.com/firecracker-microvm/firecracker/pull/6538).
- Reclaiming active anonymous heaps (`AnonPages`), `tmpfs`, or introducing guest swap.
- Optimizing golden template builds (`SnapshotKindTemplate`) or modifying `components/execd` to drive pre-pause reclaim.
- Exposing Linux kernel tuning knobs (`drop_caches` levels, per-step budgets, RSS thresholds, FPR budgets) on the public OpenAPI, or implementing Phase 2 `fstrim` in Phase 1.
- Persisting frozen cgroup state across `PauseVM` into checkpoints (which would require post-resume guest thaw coordination).

## Requirements

- **Backward-compatible API**: Empty body, `{}`, and `{"optimize": null}` on `POST /v1/sandboxes/{sandboxId}/pause` MUST behave identically to `optimize: false`; malformed JSON or non-boolean types return `400`.
- **Best-effort portability**: `CompositeSandboxService` MUST forward `optimize` to the resolved backend; unsupported backends (`Docker`, `Kubernetes`, legacy Fastlets/templates, or VMs without FPR) MUST accept `optimize: true` and perform a normal Pause without error.
- **Single-use non-stickiness**: `optimize: true` MUST survive FastPath-to-`SandboxReconciler` handoff and transient `PauseAttempt` retries for that single pause transition, and MUST NOT leak across any subsequent `Resume`, declarative CR resume, `ResetRevision`, rollback, or paused expiration.
- **Non-fatal bounded execution & per-step isolation**: Pre-pause optimization MUST run only *after* staging capacity precheck (`ensureStagingSpaceWith`), stay within a hard `3.0 s` FPR wait budget, enforce independent per-step budgets (`0` = disabled) so one timed-out step does not abort subsequent compatible steps, skip waiting when little cache was freed, and fall through cleanly to normal `CreateSnapshot` on any error or timeout without blocking subsequent guest control RPCs.
- **Safe, non-sticky workload cgroup freeze**: User-workload cgroup freeze MUST NEVER freeze root `/`, `fsb-guest-control`, or any ancestor cgroup of `fsb-guest-control` (nor `execd` when `OSEP-0031` is active), MUST arm a bounded guest-side auto-thaw lease (`<= 10 s`, default `7 s` covering the full reclaim + FPR window), MUST explicitly thaw via `unfreeze_workloads` using a cleanup context detached from caller cancellation *before* `dumpFullSnapshotWindow` (and on every error/abort path), MUST wait for lease expiry before permitting `PauseVM` if thaw cannot be confirmed (so snapshots never persist frozen cgroups), and MUST skip cleanly (`skipped_no_cgroup`) on templates without cgroup v2 separation.
- **Diff safety & dirty-page hygiene**: On Diff checkpoints (`prevalidatedDiff != nil`), Fastlet MUST default `CompactMemoryMs = 0` to prevent migrating clean parent-layer pages into KVM dirty bitmaps, and `optimize_pause` MUST skip optimization (`skipped_unsafe_kernel`) when running on a Diff checkpoint prior to upstream `firecracker#6538` if guest `/proc/cmdline` enables `init_on_free=1` or `page_poison=on`.
- **Deadlock-free ordering with `OSEP-0037`**: Optimization (including workload thaw) MUST complete *after* `beginSnapshotReclaimFence` (L1 balloon -> `0 MiB`) and *before* `dumpFullSnapshotWindow` (`acquireFullDumpSlot` -> `quiesce_volumes(action="freeze", leaseMillis=15000)` -> `PauseVM` -> `CreateSnapshot`). `optimize_pause` syncs only rootfs (`unix.Syncfs(rootFD)`) rather than external `virtio-blk` superblocks, and `quiesce_volumes(freeze)` awaits any still-running `optimize_pause` completion barrier (and forces workload unfreeze if needed) *before* issuing `FIFREEZE` or starting the `15 s` freeze lease.

## Proposal

```mermaid
sequenceDiagram
    participant Client as Caller / SDK / CLI
    participant Server as opensandbox-server
    participant FP as FastPath / Reconciler
    participant FL as Fastlet / VMMEngine
    participant GC as fsb-guest-control (vsock 1234, fsb-system)
    participant FC as Firecracker VMM + FPR

    Client->>Server: POST /sandboxes/{id}/pause {"optimize": true}
    Server->>FP: PauseSandbox(sandbox, optimize=true)
    FP->>FP: lifecycle.AcceptPause → PauseRecord.Optimize=true
    FP->>FL: CreateSnapshot(Kind=Checkpoint, Optimize=true)
    FL->>FL: 1. beginSnapshotReclaimFence (L1 balloon → 0), prepareDiffSnapshotParent, ensureStagingSpaceWith
    FL->>FL: 2. Gate: Checkpoint & Full & live GetBalloon().FreePageReporting & VmRSS >= 256 MiB
    FL->>GC: 3. capabilities → check SupportedMethods contains optimize_pause
    FL->>GC: 4. optimize_pause (per-step budgets, compactMemoryMs=0 on Diff)<br/>freeze_workloads (500ms, 7s lease) → sync_rootfs (1000ms) → [Phase 2: trim_rootfs] → drop_caches (500ms) → [Full: compact_memory (500ms)] → [opt: flush_fpr]
    GC-->>FL: ok + MemoryBefore / MemoryAfter + StepResults + WorkloadsFrozen + FPRFlushed
    FL->>FC: 5. Guest-guided FPR wait while workloads frozen (0ms if FPRFlushed or freed < 64 MiB, <= 3.0s hard budget)
    FL->>GC: 6. defer unfreeze_workloads (detached ctx, wait lease expiry if unconfirmed before dumpFullSnapshotWindow)
    FL->>GC: 7. dumpFullSnapshotWindow: acquireFullDumpSlot → quiesce_volumes(freeze, 15s)
    FL->>FC: 8. PauseVM + CreateSnapshot (existing Diff/Full format, balloon=0)
    FL-->>FP: Publishing / Paused
    FP-->>Server: 202 Accepted
```

### Bare-Metal KVM Empirical Baseline

Measured on bare-metal KVM (`4 GiB / 2 vCPU` Firecracker golden template, `python:3.12-bookworm`, guest kernel `6.18.36+`, default GA FPR enabled, no `init_on_free`/`page_poison`) with a live `300 MiB` anonymous process (PID + SHA-256 verified post-resume) plus `2.0–2.5 GiB` clean ext4 page cache ([full report in fast-sandbox#489](https://github.com/opensandbox-group/fast-sandbox/issues/489#issuecomment-7830232223)):

| Scenario | Guest Time | Host VMM `VmRSS` | Compressed `snapfiles` | Immediate Resume (`runtime` / `first_ping`) | Post-Resume Read (`50` / `2,500 MiB`) |
|---|---:|---:|---:|---:|---:|
| R1 Baseline (`2.0 GiB` cache) | — | `2,519 MiB` | `1,061.1 MiB` | — | — |
| R1 `sync + drop_caches=3` + FPR | `77.1 ms` | `897 MiB` (`-64.5%`) | `248.0 MiB` (`-76.6%`) | — | — |
| R1 `+ compact_memory=1` + FPR | `101.3 ms` | `806 MiB` (`-68.0%`) | `213.8 MiB` (`-79.9%`) | — | — |
| R2 Baseline (`2.5 GiB` RO corpus) | — | `2,955 MiB` | — | `12.87 s` / `16.74 s` | `46.5 ms` / `2,219 ms` |
| R2 Turn 1 Optimized + FPR | `80.9 ms` | `662 MiB` (`-77.6%`) | — | `3.01 s` (`4.3x`) / `7.61 s` (`2.2x`) | `58.0 ms` (`+11.5 ms`) / `2,720 ms` |
| R2 Turn 2 (over L1 Diff parent) | `128.6 ms` | `469 MiB` (`-82.1%`) | — | `0.13 s` / `3.96 s` (`4.2x`) | — |

Key design takeaways: on Full captures, `compact_memory=1` costs only `13–21 ms` in-guest while recovering an extra `~91 MiB` host RSS (`85%–91%` of guest-freed cache); Linux default FPR (`PAGE_REPORTING_DELAY = 2 * HZ = 2 s`) drains in 2–3 waves (`< 1 s` then `1.6–2.2 s`), requiring a wave-aware wait rather than a `1 s` premature settle.

### Risks and Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| **Multi-turn Diff + FPR ([firecracker#6494](https://github.com/firecracker-microvm/firecracker/issues/6494))** | Prior to upstream [firecracker#6538](https://github.com/firecracker-microvm/firecracker/pull/6538), Firecracker (`v1.16.1`–`v1.18.0`) omits FPR `MADV_DONTNEED` discards from Diff dirty bitmaps. If a guest kernel enables `init_on_free=1` or `page_poison=on`, `GFP_ZERO` allocations skip zeroing and can expose stale parent bytes; on standard kernels (both disabled), the visible effect is only that clean cache already persisted in an older parent layer (`N-1`) cannot shrink via Diff alone until a Full rebase (`defaultMaxLiveSnapfilesLayers = 24`) or `#6538`. | Keep existing Diff format; add runtime `/proc/cmdline` check skipping optimization (`skipped_unsafe_kernel`) on Diff checkpoints if `init_on_free=1` or `page_poison=on` is set; verify multi-turn Diff + active-anon integrity in KVM tests; pair future `#6538` adoption with [fast-sandbox#535](https://github.com/opensandbox-group/fast-sandbox/issues/535) (`patchSnapfilesMemfile` ext4 `FALLOC_FL_PUNCH_HOLE`) to avoid Diff zero-page write amplification. |
| **`compact_memory=1` dirty-page amplification on Diff checkpoints** | Compaction migrates clean movable pages inherited from parent layer `N-1` to new physical frames, marking destination frames dirty in KVM and inflating Diff deltas. | Per-step budgets allow independent gating: Fastlet sets `CompactMemoryMs = 0` (disabled) by default when `prevalidatedDiff != nil`, keeping `compact_memory=1` active on Full checkpoints and benchmarkable via internal Fastlet override. |
| **Workload cache churn or stranded frozen cgroup** | Active background tasks can re-warm page cache during the `~2 s` FPR wait; conversely, a host crash, failed thaw RPC, or stalled `cgroup.freeze` could leave user processes frozen or persist `cgroup.freeze=1` into a snapshot. | Build templates with `fsb-system` / `fsb-workload` cgroup v2 split (probing `opensandbox-workload` first when `OSEP-0031` is active); enforce strict self-exclusion; cap freeze convergence at `500 ms` with immediate unfreeze rollback on timeout; arm a `7 s` guest-side auto-thaw lease (`<= 10 s` cap) covering the full reclaim + FPR window; ALWAYS issue `unfreeze_workloads` via `defer` on a detached cleanup context before `dumpFullSnapshotWindow`, and if thaw is unconfirmed (or freeze state is unknown after `optimize_pause` timeout), wait for guest lease expiry before permitting `PauseVM`. |
| **Pause latency (`<= 3.0 s`) & cold reads** | Opt-in pauses add up to `~1–3 s` before `PauseVM` and re-fault dropped files on first read (`+11.5 ms` for `50 MiB`, `+0.50 s` for `2.5 GiB`). | Default `optimize: false`; `0 ms` FPR wait when `guestFreed < 64 MiB` or `VmRSS < 256 MiB`; early exit at `>= 80%` recovery; disclose trade-offs clearly. |
| **Slow `syncfs` / `trim_rootfs` / `compact_memory` overlapping `quiesce_volumes(freeze)`** | Host RPC timeout (`2.5 s`) cannot cancel an in-flight kernel syscall; a global mutex would block control RPCs, while uncoordinated fallthrough could overlap `FIFREEZE` and consume its `15 s` lease. | Scope flush to rootfs (`unix.Syncfs(rootFD)`); isolate each step with its own timeout budget so a slow step is skipped without aborting `drop_caches`; run outside `Service.mu` with an `optimizeDone` completion barrier awaited (and workload cgroup forced unfrozen) by `quiesce_volumes(freeze)` *before* `FIFREEZE` / lease start. |
| **Legacy templates (`DisallowUnknownFields()`) & missing FPR** | Legacy `fsb-guest-control` closes connections (`io.EOF`) on unknown JSON fields and lacks cgroup v2 layout; VMs without FPR cannot reclaim host RSS. | Gate `optimize_pause` and `unfreeze_workloads` on `capabilities.SupportedMethods` before sending any new request field; treat absent capability or `!GetBalloon().FreePageReporting` as `skipped_unsupported`/`skipped_no_fpr`; templates with new `fsb-guest-control` but legacy `sandbox-init` skip only `freeze_workloads` (`skipped_no_cgroup`). |
| **Firecracker `1.16.1` CVE-2026-122192 under overcommit** | On `File` (`MAP_PRIVATE`) restores, Firecracker `1.16.1` omitted `MAP_NORESERVE` on balloon/FPR `MAP_FIXED` discards, risking `ENOMEM` unmapping on host kernels `< 6.12` under memory overcommit. | Managed builds already default to Firecracker `1.17.0` (`FSEP-0002`); rebuild legacy `1.16.1` templates on `1.17.0+` and ensure host `vm.max_map_count >= 262144` before enabling overcommit + pre-pause optimization. |
| **Sticky intent leakage** | Separate ad-hoc annotations miss non-FastPath cleanup paths. | Store `Optimize` in existing `lifecycle.PauseRecord`, inheriting automatic cleanup across all 5 lifecycle exit paths. |

## Design Details

### 1. Public OpenAPI, Server, SDK, and CLI Contract

- **OpenAPI (`specs/sandbox-lifecycle.yml`)**: Add an optional `requestBody` (`required: false`) referencing `PauseSandboxRequest` plus a `400` (`BadRequest`) response to `POST /sandboxes/{sandboxId}/pause`, mirroring `POST /sandboxes/{sandboxId}/resume`:

```yaml
    PauseSandboxRequest:
      type: object
      properties:
        optimize:
          oneOf:
            - type: boolean
            - type: 'null'
          default: false
          description: |
            Request best-effort pre-pause optimization for this single pause call (reclaiming clean guest page cache and slabs before checkpointing).
            Omit or pass null/false for standard pause behavior. Enabling may add up to ~1-3s to pause and causes cold reads after resume in exchange for smaller checkpoints and faster resume on cache-heavy workloads.
            Unsupported runtimes or templates ignore this hint.
```

- **`opensandbox-server`**:
  - Add `PauseSandboxRequest(BaseModel)` in `server/opensandbox_server/api/schema.py` with `optimize: bool | None = Field(default=None, strict=True)` (allowing `null -> False`, rejecting non-booleans with `400`, and staying forward-compatible with future fields).
  - Update `pause_sandbox` in `server/opensandbox_server/api/lifecycle.py` to accept `request: PauseSandboxRequest | None = Body(None)` and pass `optimize: bool = False` to `SandboxService.pause_sandbox(sandbox_id, *, optimize: bool = False)`.
  - `FastSandboxService` forwards `optimize` to `FastPathClient.pause_sandbox`; `CompositeSandboxService` forwards `optimize` to `self._backend(sandbox_id)`; `DockerSandboxService` and `KubernetesSandboxService` (`BatchSandbox`/`AgentSandbox`) accept and ignore it as a no-op.
  - `OSEP-0024` `FastPathPauseExecutor` (`server/opensandbox_server/integrations/idle_pause/executor.py`) calls `FastPathClient.pause_sandbox(...)` directly and keeps `optimize=False` in Phase 1 (an operator knob `[automation.idle_pause] optimize` may be added later).
- **SDKs & CLI** (additive, source- and binary-compatible; omit request body when `optimize` is `false`):
  - **Python (async & sync)**: Keyword-only `*, optimize: bool = False` on `Sandbox.pause`, `SandboxSync.pause`, `SandboxManager.pause_sandbox`, and `SandboxManagerSync.pause_sandbox`.
  - **JavaScript / TypeScript**: `sandbox.pause(opts?: PauseSandboxOptions)` and `Sandboxes.pauseSandbox(sandboxId: SandboxId, opts?: PauseSandboxOptions)` where `PauseSandboxOptions = { optimize?: boolean }`.
  - **Go**: Keep `Pause(ctx)` / `PauseSandbox(ctx, id)` unchanged; add `PauseWithOptions` / `PauseSandboxWithOptions` (mirroring `ResumeSandboxWithTimeout`).
  - **Kotlin**: Overload `pause(optimize: Boolean = false)` and `pauseSandbox(sandboxId: String, optimize: Boolean)`.
  - **C#**: Non-breaking adapter interface `IPauseSandboxWithOptions` (mirroring `IResumeSandboxWithTimeout` in `ISandboxes.cs`) plus `PauseAsync(bool optimize, CancellationToken = default)`.
  - **CLI (`osb`)**: Add `--optimize` flag (default `false`) to `osb sandbox pause <sandbox-id>`.

### 2. FastPath gRPC and Single-Use `lifecycle.PauseRecord`

- **FastPath Protobuf (`api/proto/v2/fastpath.proto`)**: Add `bool optimize = 4;` to `PauseSandboxRequest`.
- **Single-use persistence (`internal/controlplane/lifecycle/retention.go`)**: Add `Optimize bool` (`json:"optimize,omitempty"`) to the existing `PauseRecord` struct persisted under `lifecycle.AnnotationPause` (`sandbox.fast.io/pause-lifecycle`).
  - `applyDesiredStateTransition` passes `request.Optimize` into `lifecycle.AcceptPause` (via an additive option argument; declarative K8s CR pauses in `sandbox_retention.go` default `Optimize: false`), committing atomically with `spec.state = Paused` and zero extra K8s writes.
  - Existing `AcceptPause` preserves `PauseRecord` unchanged on idempotent replays and transient `SandboxReconciler` `PauseAttempt` retries; `Orchestrator.CreateCheckpoint` (`internal/controlplane/orchestrator/checkpoint.go`) reads `lifecycle.ReadPause(sandbox)` and sets `SnapshotSpec.Optimize`.
  - All 5 exit paths automatically clear `Optimize` via existing `ClearPause` / `Clear`: FastPath `ResumeSandbox`, declarative K8s `prepareDeclarativeResume` / `CancelPreReleasePause`, `ResetRevision` (`clearLifecycleRecords`), `ApplyPauseRollback`, and `sandbox_expiration.go`. Historical `PauseRecord` JSON unmarshals with `Optimize == false`.

### 3. Template Build-Time Cgroup v2 Split (`sandbox-init` & `OSEP-0031` Coexistence)

Freezing user workloads without freezing `fsb-guest-control` (or PID 1) requires a cgroup v2 hierarchy split inside the guest. Currently, `sandboxtemplate-builder`'s generated `sandbox-init` (`fast-sandbox/cmd/sandboxtemplate-builder/inject.go:renderGuestInitWithControl`) does **not** mount `/sys/fs/cgroup`, placing PID 1, `fsb-guest-control`, `bootstrap.sh`, `execd`, and all user workloads in the root cgroup `/` (where Linux forbids `cgroup.freeze`).

**Required template build-time updates** (in `sandboxtemplate-builder` for managed templates; optional convention for standalone `fsb-vm build --init-script-file`):

1. **Mount `cgroup2` best-effort in `sandbox-init`**: Before launching `fsb-guest-control` or `bootstrap.sh`, mount `cgroup2` at `/sys/fs/cgroup` if unmounted (fail-open if the guest kernel lacks `CONFIG_CGROUPS`):
   ```sh
   mkdir -p /sys/fs/cgroup
   mountpoint -q /sys/fs/cgroup || mount -t cgroup2 -o nosuid,nodev,noexec none /sys/fs/cgroup 2>/dev/null || true
   ```
2. **Split `fsb-system` and `fsb-workload` sibling leaves**:
   - Create `/sys/fs/cgroup/fsb-system` and `/sys/fs/cgroup/fsb-workload`.
   - Move `sandbox-init` (PID 1, `echo $$ > /sys/fs/cgroup/fsb-system/cgroup.procs`) into `fsb-system` **before** spawning `fsb-guest-control`, so PID 1 and `fsb-guest-control` inherit `fsb-system`.
   - Delegate available controllers (`+cpu`, `+memory`, `+pids`, best-effort one-by-one) into `/sys/fs/cgroup/cgroup.subtree_control` now that the root cgroup has no internal processes, preserving full controller delegation for `OSEP-0031`.
   - Launch `/opt/opensandbox/bootstrap.sh` (or raw `$ENTRYPOINT`) inside `fsb-workload` by writing the child shell PID into `/sys/fs/cgroup/fsb-workload/cgroup.procs` immediately before `exec`.
3. **Coexistence with `OSEP-0031` (`[qos.cgroup]` in `execd`)**:
   - **`OSEP-0031` Phase 2 enabled**: `execd` discovers its own base cgroup (`/sys/fs/cgroup/fsb-workload`) via `/proc/self/cgroup` (`resolveBaseCgroupV2Dir`), creates child leaves `fsb-workload/opensandbox-system` (`execd` + `high` ENTRYPOINT) and `fsb-workload/opensandbox-workload` (commands, sessions, PTYs, `standard` ENTRYPOINT), and inherits delegated `cpu`/`memory`/`pids` controllers without conflict. At pause time, `fsb-guest-control` resolves and freezes `opensandbox-workload` so **both `fsb-guest-control` and `execd` remain unfrozen**.
   - **`OSEP-0031` Phase 2 disabled (default)**: `fsb-guest-control` freezes `/sys/fs/cgroup/fsb-workload` (freezing user workloads, `ENTRYPOINT`, and `execd` during the short reclaim + FPR window while PID 1 and `fsb-guest-control` stay live in `fsb-system`, then thawing before `PauseVM`).
   - **Legacy templates (not rebuilt)**: Neither `opensandbox-workload` nor `fsb-workload` exists (or `/sys/fs/cgroup` is unmounted). `fsb-guest-control` safely skips the freeze step (`skipped_no_cgroup`) and still runs `sync_rootfs` -> `drop_caches` -> `compact_memory`.

```text
/sys/fs/cgroup/
├── fsb-system/                       # PID 1 (sandbox-init) + fsb-guest-control (NEVER frozen)
└── fsb-workload/                     # bootstrap.sh / ENTRYPOINT / execd (frozen when OSEP-0031 is off)
    ├── opensandbox-system/           # (when OSEP-0031 active) execd + high ENTRYPOINT (NEVER frozen)
    └── opensandbox-workload/         # (when OSEP-0031 active) user workloads (preferred freeze target)
```

- **Guest kernel build-time prerequisites**: `CONFIG_VIRTIO_BALLOON=y` + `CONFIG_PAGE_REPORTING=y` (existing check) and `CONFIG_CGROUPS=y` (standard on Firecracker `6.1.x` / `6.18.x`; `cgroup.freeze` is core cgroup v2 since Linux `5.2` and needs no extra controller). Golden templates built under `FSEP-0002` already default to Firecracker `1.17.0` (fixing CVE-2026-122192).

### 4. Fastlet Pipeline Ordering, Per-Step Budgets, and Guest Control RPC (`fsb-freeze-v1`)

Add `Optimize bool` (`json:"optimize,omitempty"`) to `fastletapi.SnapshotSpec`, `runtimecontract.SnapshotInput` (aliased as `RuntimeSnapshotInput` in `internal/fastlet/sandbox/runtime.go`), and `directvm.CaptureSpec`.

**Execution order in `VMMEngine.captureFull`**:
1. `beginSnapshotReclaimFence` (`internal/fastlet/sandbox/reclaim.go`): freezes L1 reclaimer ticks and deflates any L1 balloon to `0 MiB`.
2. `prepareDiffSnapshotParent` -> `dumpFootprintForCaptureWithDiff` -> `ensureStagingSpaceWith`: runs *before* optimization (resolves whether this capture is Diff or Full via `prevalidatedDiff != nil`, and preserves zero-side-effect rejection on `ErrInsufficientStorage`).
3. `VMMEngine.maybeOptimizeBeforePause`: guarded by `spec.Optimize && spec.Kind == fastletapi.SnapshotKindCheckpoint && fastletapi.NormalizeSnapshotMode(spec.Mode) == fastletapi.SnapshotModeFull` (checking normalized `Mode` because `Orchestrator.CreateCheckpoint` leaves `Mode == ""`; never runs for templates; `RootfsOnly` is a Phase 1 no-op). Runs *before* `acquireFullDumpSlot` (never pins a spill slot) and *before* `OSEP-0037` `quiesce_volumes(freeze)`.
   - Selects per-step budgets based on `isDiff := prevalidatedDiff != nil` (`CompactMemoryMs = 0` on Diff by default; `500 ms` on Full).
   - Registers `defer unfreezeWorkloads(...)` (using a cleanup context detached from caller cancellation) immediately before invoking `optimize_pause` so user workloads are **always thawed** (or confirmed past guest lease expiry if thaw RPC fails) after FPR wait or on any error/timeout, strictly *before* `dumpFullSnapshotWindow`.
4. `dumpFullSnapshotWindow`: `acquireFullDumpSlot` -> `OSEP-0037` `quiesce_volumes(action="freeze", leaseMillis=15000)` -> `PauseVM` -> `CreateSnapshot` (`balloon.amount_mib == 0`).

**Guest-side RPC (`internal/guestcontrol/protocol.go`, `optimize_pause_linux.go`)**:
- **Capability discovery (clean `DisallowUnknownFields()` compatibility)**: Add `SupportedMethods []string` (`json:"supportedMethods,omitempty"`) to `Response`, populated on `capabilities` (e.g., `["optimize_pause", "unfreeze_workloads"]`). Legacy `fsb-guest-control` omits this field; Fastlet checks `SupportedMethods` *before* sending `optimize_pause`, so Phase 1 can safely send structured `PauseOptimizeOptions` on the wire without ever triggering `DisallowUnknownFields()` `io.EOF` on legacy templates.
- **Methods**:
  - `methodOptimizePause = "optimize_pause"` (echoes `Epoch`; reuses `5 s` `defaultRequestDeadline`).
  - `methodUnfreezeWorkloads = "unfreeze_workloads"` (echoes `Epoch`; idempotent no-op if no cgroup is currently frozen; reuses `5 s` `defaultRequestDeadline`).
- **Lock-free dispatch, `-race` safety, and freeze/thaw coordination**:
  - `Service.Handle` dispatches `methodOptimizePause` and `methodUnfreezeWorkloads` *before* acquiring `Service.mu`.
  - `optimize_pause` tracks execution via a tiny `s.optimizeMu` (never held during syscalls) and completion channel `s.optimizeDone chan struct{}` (returning `"optimize already in progress"` on overlap and closing on exit). Workload freeze state (target cgroup path + auto-thaw `time.Timer`) is guarded by a separate tiny `s.workloadFreezeMu`.
  - To avoid racing with concurrent `freeze` under `go test -race`, responses read only immutable `Service` fields (`epoch`, `helperVersion`, `maxLease`, `fs` identity) and leave `Response.Generation` at zero (`omitempty`).
  - If `quiesce_volumes(freeze)` arrives while a timed-out `optimize_pause` is still winding down, it first invokes `unfreezeWorkloads()` (idempotent) and awaits `optimizeDone` *before* acquiring `Service.mu`, issuing `FIFREEZE`, or starting the `15 s` auto-thaw lease (bounded by `quiesce_volumes`'s own `15 s` request deadline), preventing writeback/drop/cgroup-freeze overlap while keeping `capabilities`/`status`/`thaw` unblocked.
- **Additive wire types**:
  ```go
  type PauseOptimizeOptions struct {
  	// Per-step timeout budgets in milliseconds. 0 disables the step.
  	FreezeWorkloadsMs int64 `json:"freezeWorkloadsMs,omitempty"` // default 500; 0 disables cgroup freeze
  	FreezeLeaseMs     int64 `json:"freezeLeaseMs,omitempty"`     // auto-thaw safety lease (default 7000, max 10000)
  	SyncRootfsMs      int64 `json:"syncRootfsMs,omitempty"`      // default 1000; 0 disables syncfs("/")
  	TrimRootfsMs      int64 `json:"trimRootfsMs,omitempty"`      // default 0 (Phase 2 reserved; FITRIM on "/")
  	DropCachesMs      int64 `json:"dropCachesMs,omitempty"`      // default 500; 0 disables drop_caches=3
  	CompactMemoryMs   int64 `json:"compactMemoryMs,omitempty"`   // Full default 500; Diff default 0
  	IsDiffSnapshot    bool  `json:"isDiffSnapshot,omitempty"`    // enables pre-#6538 init_on_free/page_poison safety gate
  }

  type OptimizeStepResult struct {
  	Step       string `json:"step"`                 // freeze_workloads | sync_rootfs | trim_rootfs | drop_caches | compact_memory | flush_fpr
  	Outcome    string `json:"outcome"`              // ok | skipped_disabled | skipped_no_cgroup | skipped_unsupported | timed_out | error
  	DurationMs int64  `json:"durationMs,omitempty"`
  	Detail     string `json:"detail,omitempty"`
  }

  type GuestMemoryStats struct {
  	MemTotalKiB  uint64 `json:"memTotalKiB,omitempty"`
  	MemFreeKiB   uint64 `json:"memFreeKiB,omitempty"`
  	CachedKiB    uint64 `json:"cachedKiB,omitempty"`
  	AnonPagesKiB uint64 `json:"anonPagesKiB,omitempty"`
  	SlabKiB      uint64 `json:"slabKiB,omitempty"`
  	SReclaimKiB  uint64 `json:"sReclaimableKiB,omitempty"`
  }
  ```
  `Request` adds `Optimize *PauseOptimizeOptions` (`json:"optimize,omitempty"`; unexpected freeze/volume/settime fields rejected). `Response` adds `SupportedMethods []string`, `MemoryBefore`/`MemoryAfter` (`*GuestMemoryStats`, read from `/proc/meminfo` in `< 0.2 ms`), `WorkloadsFrozen bool`, `FrozenCgroup string`, `FPRFlushed bool`, and `OptimizeSteps []OptimizeStepResult`.
- **Guest step-by-step execution (pure Go, no shells, independent step budgets)**:
  0. **Diff kernel safety gate**: If `IsDiffSnapshot` is `true`, inspect `/proc/cmdline` for `init_on_free=1` or `page_poison=on`; if present, return immediately with `skipped_unsafe_kernel` (zero mutation). Read `/proc/meminfo` (`MemoryBefore`).
  1. **`freeze_workloads` (budget `FreezeWorkloadsMs`, default `500 ms`; `0` = skip)**:
     - Verify `/sys/fs/cgroup` is a `cgroup2` mount and read self cgroup from `/proc/self/cgroup` (on rebuilt templates this is `/sys/fs/cgroup/fsb-system`, not inside `fsb-workload`, so the target path MUST NOT be derived from `fsb-guest-control`'s own cgroup).
     - Probe candidate paths in explicit priority order and select the first existing directory:
       1. `/sys/fs/cgroup/fsb-workload/opensandbox-workload` (rebuilt `sandbox-init` + `OSEP-0031` active),
       2. `/sys/fs/cgroup/opensandbox-workload` (intermediate templates with legacy `sandbox-init` + `OSEP-0031` active),
       3. `/sys/fs/cgroup/fsb-workload` (rebuilt `sandbox-init` with `OSEP-0031` disabled).
       Reject the target if it is `/sys/fs/cgroup` (root), equals self cgroup, or is an ancestor of self cgroup (`skipped_no_cgroup`).
     - Arm guest-side auto-thaw timer (`FreezeLeaseMs`, default `7000 ms` to cover `guestRPCTimeout (2500 ms) + totalFPRBudget (3000 ms) + 1500 ms` thaw/scheduling margin, clamped to `<= 10000 ms`), write `"1"` to `<target>/cgroup.freeze`, and poll `<target>/cgroup.events` every `5 ms` for `frozen 1` until `FreezeWorkloadsMs` elapses.
     - If `FreezeWorkloadsMs` expires before `frozen 1` (e.g., task blocked in uninterruptible I/O), immediately write `"0"` to `<target>/cgroup.freeze`, cancel the lease timer, record `timed_out`, and **continue** to step 2.
  2. **`sync_rootfs` (budget `SyncRootfsMs`, default `1000 ms`; `0` = skip)**:
     - Run `unix.Syncfs(rootFD)` (syncs `/` only so slow external `OSEP-0037` `/dev/vd[b-z]` volumes cannot stall `optimize_pause`).
     - Bounded by `SyncRootfsMs` via an async worker tracked by the `optimizeDone` wait-group: if `SyncRootfsMs` expires, record `timed_out` and **continue** to step 3/4 (`drop_caches=3` safely skips still-dirty pages without deadlocking `syncfs`).
  3. **`trim_rootfs` (budget `TrimRootfsMs`, default `0` in Phase 1; Phase 2 reserved)**:
     - Reserved slot for bounded `FITRIM` on `/`; skipped (`skipped_disabled`) when `TrimRootfsMs == 0`, and on timeout in Phase 2 records `timed_out` and continues to `drop_caches`.
  4. **`drop_caches` (budget `DropCachesMs`, default `500 ms`; `0` = skip)**:
     - Write `"3\n"` to `/proc/sys/vm/drop_caches`. Reclaims clean page cache and reclaimable slabs across all mounts (including FUSE and external volumes). If `drop_caches` times out or errors, record outcome and skip `compact_memory`.
  5. **`compact_memory` (budget `CompactMemoryMs`, Full default `500 ms`, Diff default `0`; `0` = skip)**:
     - Write `"1\n"` to `/proc/sys/vm/compact_memory` (`ENOENT` recorded as `skipped_unsupported`). On timeout, record `timed_out` and proceed cleanly.
  6. **`flush_fpr` (optional guest-kernel fast path, see §6)**:
     - If the guest kernel exposes a synchronous FPR flush interface (e.g., `/sys/kernel/mm/page_reporting/flush`), write `"1\n"` to drain all unreported `2 MiB` blocks synchronously (looping or bypassing Linux's `1/16` per-pass cycle budget) until Firecracker ACKs them and set `FPRFlushed = true`. On stock guest kernels lacking the interface, record `skipped_unsupported` and fall back seamlessly to Fastlet's host-side FPR wait (§5).
  7. Read `/proc/meminfo` (`MemoryAfter`) and return `Response` (keeping workloads frozen under the `FreezeLeaseMs` safety timer until Fastlet finishes FPR wait and calls `unfreeze_workloads`).

**Default per-step budget matrix (internal to Fastlet)**:

| Step | Full Checkpoint Default | Diff Checkpoint Default | On Timeout / Failure |
|---|---:|---:|---|
| `freeze_workloads` | `500 ms` (`7000 ms` lease) | `500 ms` (`7000 ms` lease) | Immediately unfreeze (`cgroup.freeze=0`), record `timed_out`, continue chain |
| `sync_rootfs` | `1000 ms` | `1000 ms` | Record `timed_out`, continue to `drop_caches` (drops already-clean cache) |
| `trim_rootfs` | `0 ms` (Phase 2) | `0 ms` (Phase 2) | Record `timed_out`, continue to `drop_caches` |
| `drop_caches` | `500 ms` | `500 ms` | Record `timed_out`/`error`, skip `compact_memory` |
| `compact_memory` | `500 ms` | **`0 ms` (disabled)** | Record `timed_out`/`skipped_unsupported`, continue to FPR wait |

### 5. Host-Side Adaptive Gating, Guest-Guided FPR Wait, and Mandatory Workload Thaw

External callers pass only `optimize: true`; Fastlet enforces internal defaults (`minHostRSS = 256 MiB`, `minGuestFreed = 64 MiB`, `targetRecoveryRatio = 0.80`, `minWaveWait = 2200 ms`, `settleWindow = 400 ms`, `guestRPCTimeout = 2500 ms`, `unfreezeRPCTimeout = 500 ms`, `totalFPRBudget = 3000 ms`, `freezeLease = min(10000 ms, guestRPCTimeout + totalFPRBudget + 1500 ms) = 7000 ms`, `thawSafetyMargin = 250 ms`, `pollInterval = 100 ms`):

1. **Pre-flight gates**: Query live `client.GetBalloon(ctx)` as the single source of truth (HTTP `400`/`404` or `!FreePageReporting` -> `skipped_no_fpr`). Read host `VmRSS` from `/proc/<state.PID>/statm`; if `rssBefore < 256 MiB` -> `skipped_low_rss`.
2. **Capability check & Guest RPC**: Resolve vsock via `resolveCaptureGuestByPID(ctx, state.PID, manifest.GuestControl, client)` and call `capabilities`.
   - If `SupportedMethods` does not contain `"optimize_pause"`, exit immediately as `skipped_unsupported` (zero risk of triggering legacy `DisallowUnknownFields()`).
   - Record `optimizeDispatchedAt := time.Now()` and track `mayBeFrozen := false` (set `true` before dispatching `optimize_pause` when `FreezeWorkloadsMs > 0`; cleared to `false` only if `optimize_pause` returns cleanly with `Response.WorkloadsFrozen == false`). Register `defer` to run the mandatory thaw barrier (step 4) whenever `mayBeFrozen` is `true`.
   - Call `optimize_pause` with per-step budgets (`IsDiffSnapshot = (prevalidatedDiff != nil)`, `CompactMemoryMs = 0` when Diff, `FreezeLeaseMs = 7000`) under `min(ctx, 2500 ms)`.
   - On `skipped_unsafe_kernel`, `mayBeFrozen` is cleared and Fastlet exits cleanly without FPR wait. On timeout or other error (`mayBeFrozen` stays `true` because the guest may still have armed `cgroup.freeze=1`), log a warning, record `guest_error`, **skip FPR wait immediately**, and let `defer` execute the mandatory thaw barrier before `dumpFullSnapshotWindow` (where any subsequent `quiesce_volumes(freeze)` also forces workload unfreeze and awaits `optimizeDone` before `FIFREEZE`).
3. **Guest-guided FPR wait (with workloads frozen)**:
   - If `Response.FPRFlushed == true` (guest kernel completed a synchronous FPR flush in step 6, see §6), skip host RSS polling immediately (`0 ms` host wait, `outcome=applied`).
   - Otherwise, compute `guestFreed = max(0, (MemoryAfter.MemFreeKiB - MemoryBefore.MemFreeKiB) * 1024)` (falling back to dropped `CachedKiB + SReclaimKiB`).
   - If `guestFreed < 64 MiB`, skip polling (`0 ms` wait, `outcome=skipped_low_cache`).
   - Otherwise poll `/proc/<state.PID>/statm` every `100 ms` until `totalFPRBudget` (`3000 ms`) expires (tracking `lastDropAt` on drops `>= 16 MiB`):
     - **Relative fast exit**: Exit immediately as `applied` once `rssBefore - rss >= 0.80 * guestFreed` (handles small caches in `~250–400 ms` and avoids `2 MiB` pageblock / VMM offset bias).
     - **Wave-2 settle exit**: After `minWaveWait` (`2200 ms`, covering one full Linux `2 s` FPR cycle), exit as `applied` once RSS stays within `< 16 MiB` for `400 ms`.
     - **Hard ceiling**: At `3000 ms`, exit as `timeout_partial`.
4. **Mandatory confirmed workload thaw barrier**: Immediately upon exiting `maybeOptimizeBeforePause` (strictly before `dumpFullSnapshotWindow`), whenever `mayBeFrozen` is `true`:
   - Invoke `unfreeze_workloads` using a **cleanup context detached from caller cancellation** (`context.WithoutCancel(ctx)` with `unfreezeRPCTimeout = 500 ms`, retrying once on transient RPC failure).
   - If `unfreeze_workloads` succeeds, proceed immediately to `dumpFullSnapshotWindow`.
   - If `unfreeze_workloads` still fails to return an acknowledged thaw (e.g., vsock timeout/disconnect) and capture is proceeding (`ctx.Err() == nil`), **do NOT fall through to `PauseVM` while the guest lease could still be active**: wait until `optimizeDispatchedAt + FreezeLeaseMs + thawSafetyMargin` (`+ 250 ms`, aborted only if `ctx` cancels) so the guest-side auto-thaw timer is guaranteed to have fired before entering `dumpFullSnapshotWindow` / `PauseVM`. This upholds the invariant that checkpoints never persist `cgroup.freeze=1`, even on VMs without `OSEP-0037` volumes.

### 6. Optional Guest Kernel FPR Acceleration (Sub-300 ms Pre-Pause)

On stock Linux guest kernels, the sole latency bottleneck of OSEP-0039's FPR path is Linux's `PAGE_REPORTING_DELAY = 2 * HZ` (`2 s`) delayed-work timer, which forces Fastlet's `minWaveWait = 2200 ms` polling heuristic. When an operator maintains an incremental Firecracker guest kernel, **enhancing `mm/page_reporting.c` (FPR) is strictly preferred over porting out-of-tree `virtio_balloon` Free Page Hinting (FPH) Wait-on-ACK patches**:

- **Why `mm/page_reporting.c` beats FPH Wait-on-ACK**:
  - **Bounded `free_list` isolation (zero `shrinker` / OOM hazard)**: FPR walks buddy `free_list` in bounded batches (`PAGE_REPORTING_CAPACITY`) rather than hoarding all free pages via `alloc_pages()`, eliminating the guest pseudo-OOM, `virtio_balloon_shrinker` stale-hint live-data corruption, and `init_on_alloc` reverse-fault traps inherent to FPH.
  - **Native Wait-on-ACK**: `mm/page_reporting.c` already keeps reported blocks isolated until the host virtqueue ACKs every `madvise` discard.
  - **Native `2 MiB` (`pageblock_order`) granularity**: Avoids FPH's `4 MiB` (`MAX_PAGE_ORDER`) slab-fragmentation cliff while staying `2 MiB`-aligned to protect Host VMA count and THP on `File` (`MAP_PRIVATE`) restores.
  - **Native `PG_reported` generational tracking**: Only reports newly freed pages rather than re-reporting untouched idle pages, preventing Diff snapshot zero-write amplification once upstream `firecracker#6538` lands.
  - **100% compatible with unmodified official Firecracker `1.17.0+`**: Reuses Firecracker's GA `free_page_reporting` device path with zero VMM fork and none of FPH's Developer Preview `StopFreePageHinting` / post-pause queue races.
- **Minimal kernel change (tens of lines) & contract**:
  1. **Option A (smallest)**: Expose/backport `page_reporting_delay_ms` (e.g., `50–100 ms`) so FPR drains in a single sub-second wave without changing userspace protocols.
  2. **Option B (deterministic, recommended)**: Add a minimal sysfs trigger (e.g., `/sys/kernel/mm/page_reporting/flush`) in `mm/page_reporting.c` that synchronously drains all unreported high-order free blocks until Firecracker ACKs them. Note that Linux `v6.18`'s `page_reporting_cycle()` (`mm/page_reporting.c:180`) caps each stock pass at `budget = DIV_ROUND_UP(area->nr_free, PAGE_REPORTING_CAPACITY * 16)` (`~600–640 MiB` per pass on a `4 GiB` VM, which is why stock kernels drain `1.8 GiB` across 4 waves); therefore an explicit `flush` MUST either loop while `prdev->state == PAGE_REPORTING_REQUESTED` or bypass the `1/16` per-pass budget when invoked explicitly so a single write drains the full freed pool instead of truncating at `~640 MiB`. `fsb-guest-control` invokes it in step 6 (`flush_fpr`) and sets `Response.FPRFlushed = true`, cutting total pre-pause latency from `~2.2–3.0 s` down to **`~150–300 ms`** while keeping Fastlet's RSS polling loop as automatic fallback for stock kernels.
  3. **Optional Diff parent-cache synergy with [fast-sandbox#535](https://github.com/opensandbox-group/fast-sandbox/issues/535)**: Because `mm/page_reporting.c` observes the exact GPA ranges ACKed during that synchronous flush, a future extension can return those compact ranges so `patchSnapfilesMemfile` punches ext4 holes (`FALLOC_FL_PUNCH_HOLE`) before replaying Diff `SEEK_DATA` extents—shrinking stale parent-layer cache on Diff Turn 2+ even on unmodified Firecracker `1.17.0` ahead of `#6538`.

### 7. Observability and Phased Rollout

- **Metrics & tracing** (aligned with `internal/fastlet/memoryreclaim/metrics.go` and `internal/runtime/firecracker/`):
  - `fast_sandbox_pause_optimize_attempts_total{outcome}` (`applied`, `timeout_partial`, `skipped_low_rss`, `skipped_low_cache`, `skipped_no_fpr`, `skipped_unsupported`, `skipped_unsafe_kernel`, `guest_error`), `fast_sandbox_pause_optimize_duration_seconds{phase}` (`guest`, `fpr_wait`, `unfreeze`, `total`), `fast_sandbox_pause_optimize_step_duration_seconds{step,outcome}`, `fast_sandbox_pause_optimize_workload_freeze_total{outcome}` (`frozen`, `skipped_no_cgroup`, `skipped_disabled`, `timed_out`, `error`), and `fast_sandbox_pause_optimize_reclaimed_bytes_total`.
  - OTel child span `fastlet.firecracker.snapshot.pause_optimize` (matching `fastlet.firecracker.snapshot.upper_copy`) with `outcome`, `is_diff`, `workload_frozen`, `frozen_cgroup`, `compact_memory_enabled`, `rss_before_mib`, `rss_after_mib`, `reclaimed_mib`, `guest_freed_mib`, and per-step outcomes.
- **Phased rollout**:
  - **Phase 1**: Ships `sandbox-init` cgroup v2 split, capability-gated `optimize_pause`/`unfreeze_workloads` with per-step budgets (Diff `CompactMemoryMs=0`), and memory cache/slab reclamation across `fast-sandbox` and `OpenSandbox` (stock guest kernels use Fastlet's `<= 3.0 s` FPR wait; kernels exposing `flush_fpr` skip host polling automatically).
  - **Phase 2**: Enables `trim_rootfs` (`TrimRootfsMs > 0` with `FITRIM` on `/`) in the reserved step slot under the same `optimize` parameter, ships the optional incremental guest kernel FPR flush/delay optimization (§6) to cut pre-pause latency to `~150–300 ms`, adopts [fast-sandbox#535](https://github.com/opensandbox-group/fast-sandbox/issues/535) (`patchSnapfilesMemfile` ext4 `FALLOC_FL_PUNCH_HOLE`) ahead of upstream `firecracker#6538`, and evaluates extending `optimize` to `POST /v1/sandboxes/{sandboxId}/snapshots` and `[automation.idle_pause]`.

## Test Plan

- **OpenSandbox**: OpenAPI/server tests covering empty body, `{}`, `{"optimize": null}`, `true/false`, `400` on invalid types, `FastSandboxService`/`CompositeSandboxService` forwarding, `Docker`/`Kubernetes` no-op, plus CLI (`--optimize`) and SDK serialization tests.
- **`fast-sandbox` control plane**: Unit tests verifying `lifecycle.PauseRecord.Optimize` persistence on `Pause(optimize=true)`, `false` on declarative CR pause, preservation across idempotent replay and `SandboxReconciler` handoff/`PauseAttempt` retries, and cleanup across all 5 exit paths.
- **Template builder (`cmd/sandboxtemplate-builder`)**: Unit tests verifying rendered `sandbox-init` mounts `cgroup2` best-effort, moves PID 1 + `fsb-guest-control` into `fsb-system`, delegates controllers, launches `bootstrap.sh`/`ENTRYPOINT` inside `fsb-workload`, and passes shell syntax validation; integration check verifying `OSEP-0031` `[qos.cgroup]` creates `opensandbox-system`/`opensandbox-workload` cleanly under `fsb-workload`.
- **`guestcontrol` & Fastlet (`-race`)**: Unit tests for `capabilities.SupportedMethods` gating (legacy helpers receive zero unknown fields), explicit 3-step workload cgroup target selection (`/sys/fs/cgroup/fsb-workload/opensandbox-workload` -> `/sys/fs/cgroup/opensandbox-workload` -> `/sys/fs/cgroup/fsb-workload`, strict self/root/ancestor exclusion, `skipped_no_cgroup` on legacy templates), `freeze_workloads` `500 ms` timeout rollback + chain continuation, `7 s` auto-thaw safety lease covering the full reclaim + FPR window and firing on simulated host crash, mandatory confirmed thaw barrier before `dumpFullSnapshotWindow` (detached cleanup context under caller cancellation, retry on transient failure, and waiting out lease expiry before `PauseVM` if thaw remains unconfirmed), per-step timeout isolation (`sync_rootfs` timeout still runs `drop_caches`; `drop_caches` failure skips `compact_memory`), Diff `CompactMemoryMs=0` default vs Full `500 ms`, Diff `init_on_free=1`/`page_poison=on` `skipped_unsafe_kernel` gate, lock-free dispatch concurrent with `capabilities`/`thaw` (zero `-race` on `s.generation`), `quiesce_volumes(freeze)` unfreezing workloads and awaiting `optimizeDone` before `FIFREEZE`/lease start, `0 ms` pure-anon skip, `80%` early exit, `2200 ms` wave-2 protection, and `3000 ms` ceiling.
- **Bare-metal KVM**:
  - Multi-turn `Pause(optimize=true) -> Resume -> Pause(optimize=true) -> Resume -> Pause()` verifying `snapfiles` reduction, `300 MiB` anon SHA-256 integrity, non-stickiness, and zero frozen user processes post-resume.
  - Active I/O background writer during `Pause(optimize=true)` verifying cgroup freeze prevents cache re-warming during the FPR wait and resumes cleanly afterwards (both with `OSEP-0031` off and on).
  - Multi-turn Diff benchmark with a large untouched parent-layer anonymous heap confirming `CompactMemoryMs=0` avoids dirty-page amplification on Diff captures.
  - Combined execution with an attached `OSEP-0037` `virtio-blk` volume (zero `syncfs()`/`FIFREEZE`/cgroup-freeze deadlock or freeze-lease overlap).

## Drawbacks

- Adds up to `~1–3 s` before `PauseVM` on cache-heavy sandboxes with stock Linux guest kernels (near-zero when little cache exists; reducible to `~150–300 ms` with the optional §6 `mm/page_reporting.c` flush/delay kernel patch; net `Pause + immediate Resume` is already `7–11.5 s` faster on stock kernels).
- First post-resume reads of dropped files re-fault from backing storage (`+11.5 ms` for `50 MiB`, `+0.50 s` for `2.5 GiB`).
- Legacy golden templates require rebuild to receive updated `fsb-guest-control` and the `sandbox-init` cgroup v2 split (`fsb-system`/`fsb-workload`); older templates degrade safely (skipping either the entire optimization or just `freeze_workloads`).
- Older unoptimized Diff parent layers cannot shrink until Full rebase or upstream Firecracker `#6538` (paired with `fast-sandbox#535`).

## Alternatives

- **Always-on pre-pause reclamation**: Rejected because it regresses hot-pause latency and post-resume cache warmth for short pauses.
- **Host-driven `virtio-balloon` inflation before Pause**: Rejected due to slow `4 s` polling cadence, guest OOM risk under anon spikes, and conflict with the `balloon == 0` snapshot invariant.
- **Host-driven `virtio-balloon` Free Page Hinting (FPH) with Wait-on-ACK guest kernel patch**: Rejected for Phase 1 because stock Firecracker `1.17.0`/`1.18.0` keeps `free_page_hinting` in Developer Preview without synchronous stop-without-discard, FPH's `alloc_pages` hoarding risks `virtio_balloon_shrinker` live-data corruption and stateless Diff write amplification, and out-of-tree FPH patches carry high long-term kernel maintenance cost. If a custom guest kernel is introduced later, adding a synchronous flush trigger or shorter `page_reporting_delay_ms` to FPR (`mm/page_reporting.c`) achieves sub-300 ms deterministic reclamation while preserving `PG_reported` generational tracking and GA Firecracker compatibility.
- **Persisting frozen user cgroups across `PauseVM` and thawing on `Resume` (E2B pattern)**: Rejected because it couples `Resume` to a mandatory post-resume guest thaw RPC and risks permanently frozen sandboxes if restored by an older Fastlet or if the thaw RPC fails. Thawing immediately after FPR settles and right before `PauseVM` captures the full reclaim-window protection with zero `Resume` coupling.
- **Custom Diff snapshot format or Firecracker `#6538` fork**: Rejected due to high maintenance risk for an edge case upstream Firecracker is already solving (paired with `fast-sandbox#535` ext4 `FALLOC_FL_PUNCH_HOLE`).
- **Running `drop_caches` or cgroup freeze via `components/execd`**: Rejected to avoid coupling privileged VM checkpoint plumbing to the user-space execution daemon and to remain functional even when `execd` is paused or saturated.
- **Standalone `Sandbox` CR annotation or fine-grained public tuning knobs**: Rejected because `lifecycle.PauseRecord` already covers all 5 cleanup paths and kernel/step tuning details should remain internal to Fastlet.

## Infrastructure Needed

No new cluster components or CRDs are required. Golden templates need a routine rebuild (aligned with `OSEP-0037` template updates) to include:
1. Updated `fsb-guest-control` binary (`optimize_pause`, `unfreeze_workloads`, `capabilities.SupportedMethods`).
2. Updated `sandbox-init` (`sandboxtemplate-builder`) mounting `cgroup2` at `/sys/fs/cgroup` and splitting `fsb-system` vs `fsb-workload` (compatible with `OSEP-0031`).
3. Managed Firecracker `1.17.0+` (default for new builds under `FSEP-0002`, fixing CVE-2026-122192) and recommended host `vm.max_map_count >= 262144` on overcommitted pools.

Older templates continue working safely with graceful degradation.

## Upgrade & Migration Strategy

Strictly additive and safe to roll out in any order across `OpenSandbox` and `fast-sandbox`:

| `opensandbox-server` | FastPath / Controller | Fastlet | Golden Template (`fsb-guest-control` & `sandbox-init`) | Behavior on `POST /pause {"optimize": true}` |
|---|---|---|---|---|
| Old | Any | Any | Any | Old FastAPI route ignores undeclared request body and returns standard `202` Pause (SDKs also omit body on `optimize=false`) |
| New | Old | Any | Any | Old FastPath ignores unknown protobuf field `4`; standard Pause succeeds |
| New | New | Old | Any | Old Fastlet ignores unknown JSON field `SnapshotSpec.optimize`; standard Pause succeeds |
| New | New | New | Old (`fsb-guest-control` lacks `SupportedMethods` or no FPR) | `capabilities` omits `optimize_pause` (or `!FreePageReporting`); Fastlet skips without sending unknown fields; standard Pause succeeds |
| New | New | New | Intermediate (new `fsb-guest-control`, old `sandbox-init` without cgroup split and `OSEP-0031` off) | `freeze_workloads` degrades to `skipped_no_cgroup`; `sync_rootfs` -> `drop_caches` -> `[Full: compact_memory]` + FPR wait run normally |
| New | New | New | New (new `fsb-guest-control` + `sandbox-init` cgroup split + FPR) | Full step-budgeted reclaim with temporary workload cgroup freeze (auto-thaw lease + thaw before `dumpFullSnapshotWindow`) and Diff-aware `compact_memory` gating |

Recommended sequence: deploy `fast-sandbox` -> rebuild golden templates -> deploy `OpenSandbox` server/SDKs/CLI. Rollback requires only disabling caller opt-in or reverting deployments, with zero schema or snapshot migration.
