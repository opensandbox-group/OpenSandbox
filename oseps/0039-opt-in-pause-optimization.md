---
title: Opt-In Pause Optimization
authors:
  - "@Yeaury"
creation-date: 2026-12-19
last-updated: 2026-12-20
status: provisional
---

# OSEP-0039: Opt-In Pause Optimization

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
  - [3. Fastlet Pipeline Ordering and Guest Control RPC (`fsb-freeze-v1`)](#3-fastlet-pipeline-ordering-and-guest-control-rpc-fsb-freeze-v1)
  - [4. Host-Side Adaptive Gating and Guest-Guided FPR Wait](#4-host-side-adaptive-gating-and-guest-guided-fpr-wait)
  - [5. Observability and Phased Rollout](#5-observability-and-phased-rollout)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

This proposal adds an optional, single-use `optimize` boolean (default `false`) to `POST /v1/sandboxes/{sandboxId}/pause` and propagates it through `opensandbox-server`, `fast-sandbox` FastPath (`lifecycle.PauseRecord`), and Fastlet into `fsb-guest-control` (`vsock:1234`). When enabled on Fast Sandbox Firecracker checkpoints, Fastlet reclaims clean guest page cache and reclaimable kernel slabs (`syncfs("/")` -> `drop_caches=3` -> `compact_memory=1`) and waits within a bounded budget for default guest `virtio-balloon` Free Page Reporting (FPR) before freezing volumes or taking the snapshot, keeping layered Diff snapshot formats unchanged and reserving the same knob for Phase 2 rootfs trimming (`fstrim`).

## Motivation

Fast Sandbox checkpoints persist all dirty Firecracker guest memory present in host RSS (`OSEP-0008`, `OSEP-0024`). File-heavy coding agent workloads—large repository scans, package installs, or in-guest user-space FUSE mounts that retain duplicate page cache plus `dentry`/`inode`/`fuse_inode` slabs—commonly leave `2.0–2.5+ GiB` of clean, reclaimable guest cache resident in host VMM RAM even when active anonymous heaps are only a few hundred MiB.

- **Checkpoint bloat & immediate-resume stalls**: In bare-metal KVM verification (`4 GiB / 2 vCPU`, `300 MiB` active anon + `2.0–2.5 GiB` clean page cache), unoptimized pauses produced `1,061 MiB` compressed OCI `snapfiles` deltas and stalled immediate `Resume` for `12.87 s` Fastlet runtime (`16.74 s` first-ping) waiting on local `zfile` packaging.
- **Distinct from L1 soft memory reclamation**: Runtime L1 reclamation (`fast-sandbox#344`, `#458`) reacts to host pressure via `virtio-balloon` inflation and must deflate to `0 MiB` in `beginSnapshotReclaimFence` before snapshots. Pre-pause optimization reclaims clean cache proactively on explicit `Pause` via guest kernel + default FPR with `balloon.amount_mib == 0`.
- **Opt-in by default**: Pre-pause reclamation trades up to `~1–3 s` of bounded pre-pause work (near-zero when cache is small) and modest post-resume cold reads for `~75–80%` smaller checkpoints and `2–4x` faster immediate resume; latency-sensitive short pauses must keep `optimize: false` by default.

Tracking issue and bare-metal evidence: [fast-sandbox#489](https://github.com/opensandbox-group/fast-sandbox/issues/489).

### Goals

- Expose a single backward-compatible `optimize` boolean (default `false`) on `POST /v1/sandboxes/{sandboxId}/pause` across OpenAPI, server, SDKs, CLI, and FastPath.
- Cut memory checkpoint size (`snapfiles`) by `>= 70%` and speed up immediate `Resume` on cache-heavy Firecracker sandboxes while keeping active anonymous processes 100% intact.
- Preserve existing layered Diff memory snapshot formats and the `balloon.amount_mib == 0` snapshot invariant without forking Firecracker.
- Guarantee single-use, non-sticky semantics across all pause/resume/rollback/reset/expiration paths and graceful no-op degradation on unsupported runtimes or legacy templates.
- Reserve the same `optimize` parameter and guest pipeline slot for Phase 2 rootfs sparse trimming (`fstrim`).

### Non-Goals

- Modifying layered Diff snapshot formats or carrying downstream Firecracker patches for [firecracker#6494](https://github.com/firecracker-microvm/firecracker/issues/6494) / [firecracker#6538](https://github.com/firecracker-microvm/firecracker/pull/6538).
- Reclaiming active anonymous heaps (`AnonPages`) or introducing guest swap.
- Optimizing golden template builds (`SnapshotKindTemplate`) or modifying `components/execd`.
- Exposing Linux kernel tuning knobs (`drop_caches` levels, RSS thresholds, FPR budgets) publicly, or implementing Phase 2 `fstrim` in Phase 1.

## Requirements

- **Backward-compatible API**: Empty body, `{}`, and `{"optimize": null}` on `POST /v1/sandboxes/{sandboxId}/pause` MUST behave identically to `optimize: false`; malformed JSON or non-boolean types return `400`.
- **Best-effort portability**: `CompositeSandboxService` MUST forward `optimize` to the resolved backend; unsupported backends (`Docker`, `Kubernetes`, legacy Fastlets/templates, or VMs without FPR) MUST accept `optimize: true` and perform a normal Pause without error.
- **Single-use non-stickiness**: `optimize: true` MUST survive FastPath-to-`SandboxReconciler` handoff and transient `PauseAttempt` retries for that single pause transition, and MUST NOT leak across any subsequent `Resume`, declarative CR resume, `ResetRevision`, rollback, or paused expiration.
- **Non-fatal bounded execution**: Pre-pause optimization MUST run only *after* staging capacity precheck (`ensureStagingSpaceWith`), stay within a hard `3.0 s` budget, skip waiting when little cache was freed, and fall through cleanly to normal `CreateSnapshot` on any error or timeout without blocking subsequent guest control RPCs.
- **Deadlock-free ordering with `OSEP-0037`**: Optimization MUST run *after* `beginSnapshotReclaimFence` (L1 balloon -> `0 MiB`) and *before* `dumpFullSnapshotWindow` (`acquireFullDumpSlot` -> `quiesce_volumes(action="freeze", leaseMillis=15000)` -> `PauseVM` -> `CreateSnapshot`). `optimize_pause` syncs only rootfs (`unix.Syncfs(rootFD)`) rather than external `virtio-blk` superblocks, and `quiesce_volumes(freeze)` awaits any still-running `optimize_pause` completion barrier *before* issuing `FIFREEZE` or starting the `15 s` freeze lease, preventing both `FIFREEZE` deadlocks and writeback overlap.

## Proposal

```mermaid
sequenceDiagram
    participant Client as Caller / SDK / CLI
    participant Server as opensandbox-server
    participant FP as FastPath / Reconciler
    participant FL as Fastlet / VMMEngine
    participant GC as fsb-guest-control (vsock:1234)
    participant FC as Firecracker VMM + FPR

    Client->>Server: POST /sandboxes/{id}/pause {"optimize": true}
    Server->>FP: PauseSandbox(sandbox, optimize=true)
    FP->>FP: lifecycle.AcceptPause -> PauseRecord.Optimize=true
    FP->>FL: CreateSnapshot(Kind=Checkpoint, Optimize=true)
    FL->>FL: 1. beginSnapshotReclaimFence (L1 balloon -> 0) & ensureStagingSpaceWith
    FL->>FL: 2. Gate: Checkpoint & Full & live GetBalloon().FreePageReporting & VmRSS >= 256 MiB
    FL->>GC: 3. optimize_pause (lock-free; syncfs("/") -> [Phase 2: fstrim] -> drop_caches=3 -> compact_memory=1)
    GC-->>FL: ok + MemoryBefore / MemoryAfter
    FL->>FC: 4. Guest-guided FPR wait (0ms if freed < 64 MiB; <= 3.0s hard budget)
    FL->>GC: 5. dumpFullSnapshotWindow: acquireFullDumpSlot -> quiesce_volumes(freeze, 15s)
    FL->>FC: 6. PauseVM + CreateSnapshot (existing Diff/Full format, balloon=0)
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

Key design takeaways: `compact_memory=1` costs only `13–21 ms` in-guest while recovering an extra `~91 MiB` host RSS (`85%–91%` of guest-freed cache); Linux default FPR (`PAGE_REPORTING_DELAY = 2 * HZ = 2 s`) drains in 2–3 waves (`< 1 s` then `1.6–2.2 s`), requiring a wave-aware wait rather than a `1 s` premature settle.

### Risks and Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| **Multi-turn Diff + FPR ([firecracker#6494](https://github.com/firecracker-microvm/firecracker/issues/6494))** | Prior to upstream [firecracker#6538](https://github.com/firecracker-microvm/firecracker/pull/6538), Firecracker (`v1.16.1`–`v1.18.0`) omits FPR `MADV_DONTNEED` discards from Diff dirty bitmaps. Standard guest kernels (without `init_on_free`/`page_poison`) re-zero freed pages on reallocation without memory corruption (verified in R2 Turn 2), so the visible effect is only that clean cache already persisted in an older parent layer (`N-1`) cannot shrink via Diff alone until a Full rebase (`defaultMaxLiveSnapfilesLayers = 24`) or upstream `#6538`. | Keep existing Diff format; disclose this boundary clearly in OpenAPI/guides; verify multi-turn Diff + active-anon integrity in KVM tests; adopt `#6538` transparently once upstream releases it. |
| **Pause latency (`<= 3.0 s`) & cold reads** | Opt-in pauses add up to `~1–3 s` before `PauseVM` and re-fault dropped files on first read (`+11.5 ms` for `50 MiB`, `+0.50 s` for `2.5 GiB`). | Default `optimize: false`; `0 ms` FPR wait when `guestFreed < 64 MiB` or `VmRSS < 256 MiB`; early exit at `>= 80%` recovery; disclose trade-offs clearly. |
| **Slow `syncfs` / `compact_memory` overlapping `quiesce_volumes(freeze)`** | Host RPC timeout (`1.5 s`) cannot cancel an in-flight guest syscall; a global mutex would block control RPCs, while uncoordinated fallthrough could overlap `FIFREEZE` and consume its `15 s` lease. | Scope flush to rootfs (`unix.Syncfs(rootFD)`) so slow external volumes do not stall `optimize_pause`; abort remaining guest steps if a `1.5 s` guest deadline elapses; run outside `Service.mu` with an `optimizeDone` completion barrier awaited by `quiesce_volumes(freeze)` *before* `FIFREEZE` / lease start. |
| **Legacy templates (`DisallowUnknownFields()`) & missing FPR** | Legacy `fsb-guest-control` closes connections (`io.EOF`) on unknown JSON fields; VMs without FPR cannot reclaim host RSS. | Omit `"optimize"` on the wire in Phase 1 so legacy helpers return `"unknown method"`; treat `"unknown method"`, post-`capabilities` `io.EOF`, and `!GetBalloon().FreePageReporting` as `skipped_unsupported`/`skipped_no_fpr`. |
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

### 3. Fastlet Pipeline Ordering and Guest Control RPC (`fsb-freeze-v1`)

Add `Optimize bool` (`json:"optimize,omitempty"`) to `fastletapi.SnapshotSpec`, `runtimecontract.SnapshotInput` (aliased as `RuntimeSnapshotInput` in `internal/fastlet/sandbox/runtime.go`), and `directvm.CaptureSpec`.

**Execution order in `VMMEngine.captureFull`**:
1. `beginSnapshotReclaimFence` (`internal/fastlet/sandbox/reclaim.go`): freezes L1 reclaimer ticks and deflates any L1 balloon to `0 MiB`.
2. `prepareDiffSnapshotParent` -> `dumpFootprintForCaptureWithDiff` -> `ensureStagingSpaceWith`: runs *before* optimization (uses static `Limits.Memory`, preserving zero-side-effect rejection on `ErrInsufficientStorage`).
3. `VMMEngine.maybeOptimizeBeforePause`: guarded by `spec.Optimize && spec.Kind == fastletapi.SnapshotKindCheckpoint && fastletapi.NormalizeSnapshotMode(spec.Mode) == fastletapi.SnapshotModeFull` (checking normalized `Mode` because `Orchestrator.CreateCheckpoint` leaves `Mode == ""`; never runs for templates; `RootfsOnly` is a Phase 1 no-op). Runs *before* `acquireFullDumpSlot` (never pins a spill slot) and *before* `OSEP-0037` `quiesce_volumes(freeze)` (syncs `/` and drops clean caches across rootfs, FUSE, and mounted external volumes while leaving external-volume dirty flush to `quiesce_volumes(freeze)` without `FIFREEZE` deadlock or burning the `15 s` lease).
4. `dumpFullSnapshotWindow`: `acquireFullDumpSlot` -> `OSEP-0037` `quiesce_volumes(action="freeze", leaseMillis=15000)` -> `PauseVM` -> `CreateSnapshot` (`balloon.amount_mib == 0`).

**Guest-side RPC (`internal/guestcontrol/protocol.go`, `optimize_pause_linux.go`)**:
- Stateless method `methodOptimizePause = "optimize_pause"` echoing `Epoch` from `capabilities`; reuses the existing `5 s` `defaultRequestDeadline` (no `extendRequestDeadline` change needed in Phase 1).
- **Lock-free dispatch, `-race` safety, and freeze completion barrier**: `Service.Handle` dispatches `methodOptimizePause` *before* acquiring `Service.mu`, tracking the active call via a dedicated tiny mutex (`s.optimizeMu`, never held during syscalls) and completion channel (`s.optimizeDone chan struct{}`, returning `"optimize already in progress"` on overlap and closing on exit). To avoid racing with concurrent `freeze` under `go test -race`, the response reads only immutable `Service` fields (`epoch`, `helperVersion`, `maxLease`, `fs` identity) and leaves `Response.Generation` at zero (`omitempty`). If `quiesce_volumes(freeze)` arrives while a timed-out `optimize_pause` is still winding down, it awaits `optimizeDone` *before* acquiring `Service.mu`, issuing `FIFREEZE`, or starting the `15 s` auto-thaw lease (bounded by `quiesce_volumes`'s own `15 s` request deadline), preventing writeback/drop overlap while keeping `capabilities`/`status`/`thaw` unblocked.
- **Additive wire types & `DisallowUnknownFields()` rule**:
  ```go
  type PauseOptimizeOptions struct {
  	DropCaches    bool `json:"dropCaches,omitempty"`
  	CompactMemory bool `json:"compactMemory,omitempty"`
  	TrimRootfs    bool `json:"trimRootfs,omitempty"` // Phase 2 reserved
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
  `Request` adds `Optimize *PauseOptimizeOptions` (`json:"optimize,omitempty"`), defaulting on `nil` to `{DropCaches: true, CompactMemory: true}` (unexpected freeze/volume/settime fields rejected). `Response` adds `MemoryBefore` and `MemoryAfter` (`*GuestMemoryStats`, read from `/proc/meminfo` in `< 0.2 ms`). Because legacy `fsb-guest-control` calls `dec.DisallowUnknownFields()` in `ServeOne`, **Phase 1 host calls MUST omit `"optimize"`** so legacy helpers decode cleanly and return `"unknown method"`.
- **Guest steps (pure Go, no shells, step-bounded)**: read `/proc/meminfo` (`MemoryBefore`) -> `unix.Syncfs(rootFD)` (syncs `/` only so slow external `OSEP-0037` `/dev/vd[b-z]` volumes cannot stall `optimize_pause`, while `drop_caches=3` still reclaims clean page cache across all mounts) -> *[Phase 2 slot: `FITRIM` on `/`]* -> write `"3\n"` to `/proc/sys/vm/drop_caches` -> write `"1\n"` to `/proc/sys/vm/compact_memory` (`ENOENT` treated as no-op) -> read `/proc/meminfo` (`MemoryAfter`). Check a guest-side `1.5 s` deadline before each post-`syncfs` step so a slow `syncfs` exits cleanly and closes `optimizeDone` without running `drop_caches`, `compact_memory`, or Phase 2 `FITRIM` after host timeout.

### 4. Host-Side Adaptive Gating and Guest-Guided FPR Wait

External callers pass only `optimize: true`; Fastlet enforces internal defaults (`minHostRSS = 256 MiB`, `minGuestFreed = 64 MiB`, `targetRecoveryRatio = 0.80`, `minWaveWait = 2200 ms`, `settleWindow = 400 ms`, `guestRPCTimeout = 1500 ms`, `totalBudget = 3000 ms`, `pollInterval = 100 ms`):

1. **Pre-flight gates**: Query live `client.GetBalloon(ctx)` as the single source of truth (HTTP `400`/`404` or `!FreePageReporting` -> `skipped_no_fpr`). Read host `VmRSS` from `/proc/<state.PID>/statm`; if `rssBefore < 256 MiB` -> `skipped_low_rss`.
2. **Guest RPC**: Resolve vsock via `resolveCaptureGuestByPID(ctx, state.PID, manifest.GuestControl, client)`, call `capabilities` then `optimize_pause` (omitting `Optimize` in Phase 1) under `min(ctx, 1500 ms)`. Classify `"unknown method"` and immediate post-`capabilities` `io.EOF` as `skipped_unsupported`; on timeout or other error, log a warning, record `guest_error`, **skip FPR wait immediately**, and proceed to `dumpFullSnapshotWindow` (where any subsequent `quiesce_volumes(freeze)` awaits `optimizeDone` before calling `FIFREEZE` or starting its `15 s` lease).
3. **Guest-guided FPR wait**: Compute `guestFreed = max(0, (MemoryAfter.MemFreeKiB - MemoryBefore.MemFreeKiB) * 1024)` (falling back to dropped `CachedKiB + SReclaimKiB`).
   - If `guestFreed < 64 MiB`, skip polling (`0 ms` wait, `outcome=skipped_low_cache`).
   - Otherwise poll `/proc/<state.PID>/statm` every `100 ms` until `totalBudget` (`3000 ms`) expires (tracking `lastDropAt` on drops `>= 16 MiB`):
     - **Relative fast exit**: Exit immediately as `applied` once `rssBefore - rss >= 0.80 * guestFreed` (handles small caches in `~250–400 ms` and avoids `2 MiB` pageblock / VMM offset bias).
     - **Wave-2 settle exit**: After `minWaveWait` (`2200 ms`, covering one full Linux `2 s` FPR cycle), exit as `applied` once RSS stays within `< 16 MiB` for `400 ms`.
     - **Hard ceiling**: At `3000 ms`, exit as `timeout_partial` and proceed directly to `dumpFullSnapshotWindow`.

### 5. Observability and Phased Rollout

- **Metrics & tracing** (aligned with `internal/fastlet/memoryreclaim/metrics.go` and `internal/runtime/firecracker/`):
  - `fast_sandbox_pause_optimize_attempts_total{outcome}` (`applied`, `timeout_partial`, `skipped_low_rss`, `skipped_low_cache`, `skipped_no_fpr`, `skipped_unsupported`, `guest_error`), `fast_sandbox_pause_optimize_duration_seconds{phase}` (`guest`, `fpr_wait`, `total`), and `fast_sandbox_pause_optimize_reclaimed_bytes_total`.
  - OTel child span `fastlet.firecracker.snapshot.pause_optimize` (matching `fastlet.firecracker.snapshot.upper_copy`) with `outcome`, `rss_before_mib`, `rss_after_mib`, `reclaimed_mib`, and `guest_freed_mib`.
- **Phased rollout**: Phase 1 ships memory cache/slab reclamation across `fast-sandbox` and `OpenSandbox`. Phase 2 adds rootfs trimming (`FITRIM` + `extendRequestDeadline` if needed) in the reserved `optimize_pause` slot under the same `optimize` parameter, and evaluates extending `optimize` to `POST /v1/sandboxes/{sandboxId}/snapshots` and `[automation.idle_pause]`.

## Test Plan

- **OpenSandbox**: OpenAPI/server tests covering empty body, `{}`, `{"optimize": null}`, `true/false`, `400` on invalid types, `FastSandboxService`/`CompositeSandboxService` forwarding, `Docker`/`Kubernetes` no-op, plus CLI (`--optimize`) and SDK serialization tests.
- **`fast-sandbox` control plane**: Unit tests verifying `lifecycle.PauseRecord.Optimize` persistence on `Pause(optimize=true)`, `false` on declarative CR pause, preservation across idempotent replay and `SandboxReconciler` handoff/`PauseAttempt` retries, and cleanup across all 5 exit paths.
- **`guestcontrol` & Fastlet (`-race`)**: Unit tests for omitted `optimize` default, `syncfs("/")` scope and `1.5 s` guest step-deadline abort, lock-free `optimize_pause` concurrent with `capabilities`/`thaw` (zero `-race` on `s.generation`), `quiesce_volumes(freeze)` awaiting `optimizeDone` before `FIFREEZE`/lease start, `ENOENT` on `compact_memory`, live `GetBalloon` gating, `"unknown method"` / `io.EOF` degradation, `0 ms` pure-anon skip, `80%` early exit, `2200 ms` wave-2 protection, `3000 ms` ceiling, and stage ordering (`ensureStagingSpaceWith` -> `maybeOptimizeBeforePause` -> `quiesce_volumes(freeze)`).
- **Bare-metal KVM**: Multi-turn `Pause(optimize=true) -> Resume -> Pause(optimize=true) -> Resume -> Pause()` verifying `snapfiles` reduction, `300 MiB` anon SHA-256 integrity, non-stickiness, and combined execution with an attached `OSEP-0037` `virtio-blk` volume (zero `syncfs()`/`FIFREEZE` deadlock or freeze-lease overlap).

## Drawbacks

- Adds up to `~1–3 s` before `PauseVM` on cache-heavy sandboxes (near-zero when little cache exists; net `Pause + immediate Resume` is `7–11.5 s` faster in testing).
- First post-resume reads of dropped files re-fault from backing storage (`+11.5 ms` for `50 MiB`, `+0.50 s` for `2.5 GiB`).
- Legacy golden templates require rebuild to receive updated `fsb-guest-control`, and older unoptimized Diff parent layers cannot shrink until Full rebase or upstream Firecracker `#6538`.

## Alternatives

- **Always-on pre-pause reclamation**: Rejected because it regresses hot-pause latency and post-resume cache warmth for short pauses.
- **Host-driven `virtio-balloon` inflation before Pause**: Rejected due to slow `4 s` polling cadence, guest OOM risk under anon spikes, and conflict with the `balloon == 0` snapshot invariant.
- **Custom Diff snapshot format or Firecracker `#6538` fork**: Rejected due to high maintenance risk for an edge case upstream Firecracker is already solving.
- **Running `drop_caches` via `components/execd`**: Rejected to avoid coupling privileged VM checkpoint plumbing to the user-space execution daemon.
- **Standalone `Sandbox` CR annotation or fine-grained public tuning knobs**: Rejected because `lifecycle.PauseRecord` already covers all 5 cleanup paths and kernel tuning details should remain internal to Fastlet.

## Infrastructure Needed

No new cluster components or CRDs are required. Golden templates need a routine rebuild (aligned with `OSEP-0037` template updates) to include the updated `fsb-guest-control` binary; older templates continue working safely as a no-op.

## Upgrade & Migration Strategy

Strictly additive and safe to roll out in any order across `OpenSandbox` and `fast-sandbox`:

| `opensandbox-server` | FastPath / Controller | Fastlet | Golden Template (`fsb-guest-control`) | Behavior on `POST /pause {"optimize": true}` |
|---|---|---|---|---|
| Old | Any | Any | Any | Old FastAPI route ignores undeclared request body and returns standard `202` Pause (SDKs also omit body on `optimize=false`) |
| New | Old | Any | Any | Old FastPath ignores unknown protobuf field `4`; standard Pause succeeds |
| New | New | Old | Any | Old Fastlet ignores unknown JSON field `SnapshotSpec.optimize`; standard Pause succeeds |
| New | New | New | Old (no `optimize_pause` or no FPR) | Phase 1 omits unknown wire fields so old helper returns `"unknown method"` (`io.EOF` and `!FreePageReporting` also handled); standard Pause succeeds |
| New | New | New | New (`optimize_pause` + FPR) | Full pre-pause reclamation + guest-guided FPR wait runs before `dumpFullSnapshotWindow` |

Recommended sequence: deploy `fast-sandbox` -> rebuild golden templates -> deploy `OpenSandbox` server/SDKs/CLI. Rollback requires only disabling caller opt-in or reverting deployments, with zero schema or snapshot migration.
