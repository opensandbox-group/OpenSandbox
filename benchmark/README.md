# OpenSandbox Benchmark

Standalone benchmark harness (`opensandbox-bench`), reference profiles, and archived performance reports for OpenSandbox runtimes.

## Published Reports

| Report | Scope | Highlights |
|--------|-------|------------|
| [`release-1.3.2` — Firecracker + OverlayBD on Bare-Metal Kubernetes](./reports/release-1.3.2-54b110f/summary.md) | 10-suite Firecracker + OverlayBD baseline on 2× bare-metal Kubernetes nodes · [Interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.2-54b110f/) | `100%` burst create across `c=4..512` (`1,536/1,536`, `64.3 ms` P50 at `c=4`, `117.6 RPS` peak at `c=128`, `111.4 RPS` at `c=512`), `100%` sustained churn (`9.98 RPS`, `56.0 ms` P50 / `109.3 ms` Ready-to-Ping P99), **1,996** live soak sandboxes (`2.69x`, `0` OOM, `53.2 s` `2.00x` / `82.0 s` `2.69x` drain), `800 / 800` live MicroVMs per Fastlet (`3.50 s` step, `4.40 ms` ping P99), `158–193 ms` settled warm / `333–358 ms` cache-evicted resume, `63–73 ms` published / `218 ms` cross-node `512M/1G` full-snapshot clone, `0` wake park timeouts, `12/12` runs `8/8` leak-audit clean |
| [`release-1.3.1` — Firecracker + OverlayBD on Bare-Metal Kubernetes](./reports/release-1.3.1-0ffc3cf/summary.md) | 10-suite Firecracker + OverlayBD baseline on 2× bare-metal Kubernetes nodes · [Interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.1-0ffc3cf/) | `100%` burst create across `c=4..512` (`1,536/1,536`, `62.6 ms` P50 at `c=4`, `123.6 RPS` peak at `c=128`), `100%` sustained churn (`9.98 RPS`, `62.4 ms` P50), **1,993** live soak sandboxes (`2.69x`, `0` OOM, `74.2 s` drain), `800 / 800` live MicroVMs per Fastlet (`5.33 s` step, `4.70 ms` ping P99), `110–215 ms` pause ACK / `192–245 ms` settled warm resume, `73–75 ms` published full-snapshot clone |
| [`release-1.3.0` — Firecracker + OverlayBD on Bare-Metal Kubernetes](./reports/release-1.3.0-d3791ea/summary.md) | 6-suite Firecracker + OverlayBD baseline on 2× bare-metal Kubernetes nodes · [Interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.0-d3791ea/) | `100%` burst create across `c=4..512` (`1,536/1,536`, `65.8 ms` P50 at `c=4`, `131.2 RPS` peak at `c=128`), `100%` sustained churn (`9.98 RPS`, `63.4 ms` P50), **1,994** live soak sandboxes (`2.69x`, `0` OOM, `10.57 MiB` FC PSS), `778` live MicroVMs per Fastlet |
| [Firecracker Free-Page Reporting (FPR)](./FPR-report.md) | Native vs. OCI/OverlayBD memory reclamation (`virtio-balloon`), admission recovery, snapshots, and OOM boundaries | `93.7%–93.9%` idle PSS reduction after 3 GiB anonymous bursts; `43.5%–45.0%` after Maven heap bursts |
| [Egress Credential-Bound Interception](./egress-credential-bound-interception-report.md) | Fast Sandbox `credential-bound` vs. `all` TLS interception mode | `54%–57%` lower egress CPU and `~75%` lower per-connection memory at 5% bound traffic |
| [Fast Sandbox VirtIO-BLK Shared Volumes (JuiceFS)](./virtio-blk-juicefs-report.md) | Shared-filesystem `virtio-blk` volumes (`fsb-blk` / `fsb-blk-sync`) on JuiceFS CE (OSS + Redis): lifecycle, data-plane I/O, 256-way ROX fanout, 1,000-VM density, 2h mixed soak, and fault recovery | `+188.2 ms` cold / `+95.1 ms` warm `1 GiB` Ready P50, `78.1k` 4K read IOPS, `6,202 TPS` SQLite WAL, `256/256` ROX fanout (`99.998%` byte cache hit), `1,000/1,000` live MicroVMs (`3.15 ms` ping P50), `43,026` soak ops (`0` errors) |

See [`reports/README.md`](./reports/README.md) for the `<tag-or-date>-<short-commit>/` archive layout (`report.json`, `summary.md`, and sampled OTel `traces/`).

## Layout

- `tools/`: Go module (`cmd/opensandbox-bench`) providing the local orchestration CLI and in-cluster worker (`opensandbox-bench worker ...`).
- `tools/profiles/`: Embedded `BenchmarkProfile` YAML definitions (such as `fast-sandbox-overlaybd-ref.yaml`).
- `reports/`: Commit- and tag-stamped milestone and pre-release run bundles.

## Benchmark Suites

| Suite | What it measures |
|-------|------------------|
| `schedule-burst` | Create latency (`t_api_ack`, `t_first_ping`) and throughput across concurrency steps (`c=1..128`) |
| `steady-churn` | Sustained fixed-RPS create/delete churn, tail latency, and slot conservation |
| `pause-resume` | Full checkpoint pause/resume matrix (`warm`, `warm-settled`, `cache-evicted`, `cross-node`, dirty-upper), incompressible heavy dirty-upper + dirty-memory cases (`heavyCases`, including settled warm and FSEP-0007 `immediate-resume` during `Publishing`), same-node concurrent pause contention (`concurrentPause`), repeated same-host `rapidImmediateLoop` rounds, and 24-layer squash chain |
| `full-snapshot` | Full snapshot create (`mode=full`) and clone from `snapshotId` across baseline and incompressible heavy dirty-upper + dirty-memory workloads (`512 MiB` + `1024 MiB`), covering immediate clone during `Publishing` (FSEP-0007), clone after `Published`, cross-node clone, repeated live snapshots (`repeatedSnapshots`), and disk + live memory continuity verification |
| `rootfs-only-restore` | RootfsOnly snapshot create/fork across multi-GiB dirty uppers (`16 / 256 / 1024 / 4096 MiB` on a `20 GiB` sparse rootfs template), continuous external `execd` `/ping` + `/command` health/downtime probing (`source_health`), warm/cold cache, fan-out, cross-node, and resource overrides |
| `wake-storm` | Auto-pause plus concurrent ingress fan-out and singleflight wake bursts (requires Redis) |
| `high-density-soak` | Multi-node active sandbox capacity, memory oversubscription ratios, Firecracker PSS/RSS, and OOM behavior |
| `density-ramp` | Single-Fastlet live MicroVM ramp up to bridge/slot limits, tracking `/ping` P99 and host memory deltas |
| `dataplane-microbench` | Guest CPU scaling, OverlayBD `ublk` 4K/1M I/O (`O_DIRECT`), and egress/proxy network throughput & RTT |
| `noisy-neighbor` | Co-located victim exec latency degradation and failure delta under background CPU/disk/network aggressor load |
| `rollout-disruption` | **Opt-in** (excluded from `--suite all`; run via `--suite rollout-disruption`): survivor continuity (`/ping`, continuous in-VM `write+fsync` disk I/O stall & `EIO`, background process survival, Egress `NetworkPolicy` + `CredentialVault` persistence/rotation), `fast-sandbox-controller`-only rollout pool stability & pre-SIGTERM in-flight RPC preservation (`controller_rollout`), full-node `podAntiAffinity` `Blocked` livelock detection (`pool_rollout_blocked`), staged `ResourceAware` `SandboxPool` surge (`pool_rollout`) and full-node in-place (`pool_rollout_inplace`) Pause-drain migration, multi-Fastlet co-location (`multi_fastlet_colocation`), `firecracker-runtime` DaemonSet upgrades (`daemonset_rollout`), and Kubernetes node maintenance cordon/drain (`node_drain`) |
| `egress-scale` | **Opt-in** (excluded from `--suite all`; run via `--suite egress-scale`): single-Fastlet/Egress scale benchmark across live tiers (`32 / 128 / 512 / 999`), measuring marginal `+1` sandbox create latency and egress/fastlet load, plus concurrent `NetworkPolicy` (allow/revoke), `CredentialVault` rotation, and simultaneous `2N` combined update waves with in-guest dataplane enforcement windows and container CPU/memory/nftables telemetry |
| `soft-memory-reclaim` | **Opt-in** (excluded from `--suite all`; run via `--suite soft-memory-reclaim`): A/B benchmark for experimental L1 soft memory reclamation (`FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM`) on temporary bounded-budget `ResourceAware` Firecracker pools, measuring cold ext4 page-cache shaving (`75% -> 72%`), admission `429` avoidance, wake-up `/ping` and `/command` latency delta, post-wake regrowth safety (`0` OOM), and inflated-state `Pause/Resume` & `Full Snapshot` coordination |
| `mixed-workload` | **Opt-in** (excluded from `--suite all`; run via `--suite mixed-workload`): single-Fastlet realistic production workload mix (`50%` sustained coding/agent load + `30%` dynamic concurrent create-stress-destroy burst waves + `20%` resident idle) across multi-minute capacity tiers (`200 / 500 / 800`, default `300s` per tier, `0` OOM expected), measuring burst create/exec/teardown throughput & tail latency, resident active/idle `/ping` & `exec` isolation, and single-node CPU/memory/PSI/component overhead |
| `mixed-oom-isolation` | **Opt-in** (excluded from `--suite all`; run via `--suite mixed-oom-isolation`): single-Fastlet `50% / 30% / 20%` mixed workload on an isolated temporary bounded-budget `ResourceAware` `SandboxPool` (`32x` memory overcommit, `100 GiB` `<PodSlice>/fast-sandbox/memory.max`, default `steps: [120, 240]`), triggering real Sandbox runtime cgroup OOM kills during `30%` burst spikes and asserting strict daemon/host blast-radius isolation (`0` `fastlet`/`egress`/`fastlet-proxy`/host OOM escapes, `0` daemon restarts), `ResourceAware` `429` circuit-breaking + `OPEN` recovery, and `100%` post-OOM self-healing |
| `runtime-init-overhead` | **Opt-in** (excluded from `--suite all`; run via `--suite runtime-init-overhead`): matched A/B wrapper that reuses existing suites (`schedule-burst`, `steady-churn`, `pause-resume`, `full-snapshot`, `rootfs-only-restore`, configurable via `suites.runtimeInitOverhead.suites`) by injecting `extensions["bootstrap.execd.runtime-init"]="enable"` (and optional `env`) through `BenchHooks`, reporting per-suite `OFF` vs `ON` latency and throughput deltas under `extra.comparisons` (requires `stack.fastSandbox.pool.runtimeInitEnabled: true` or a pool declaring the `runtime-init` action handler) |
| `volume-benchmark` | **Opt-in** (excluded from `--suite all`; run via `--suite volume-benchmark`): driver-agnostic shared-filesystem `virtio-blk` volume benchmark covering lifecycle & cross-node latency (`lifecycle`), guest data-plane I/O (`dataplane-io`: 5k small files, `fio` matrix when present, SQLite WAL, offline `e2fsck`), concurrent RWO burst (`burst-rwo`), single-volume `ReadOnlyMany` fanout (`rox-fanout`), high-density ramp (`density-ramp`), and 4-stream mixed soak (`mixed-soak`); configurable via `suites.volumeBenchmark` |
| `volume-fault` | **Opt-in** (excluded from `--suite all`; run via `--suite volume-fault`): Kubernetes-level `virtio-blk` volume fault-recovery and self-healing suite covering busy-detached RWO per-volume isolation (`busy-rwo-isolation`), Fastlet `--force` kill `0s` immediate lease/`autoDelete` reclamation + `fast-sandbox-controller` restart `Paused` RWO `409` fencing (`fastlet-kill-recovery`), and `NodeJanitor` periodic `5m` stale vs. fresh orphan sweep (`janitor-orphan-sweep`); configurable via `suites.volumeFault` |

Each `density-ramp` stage reports `memory_delta_covered_sandboxes` alongside `live_sandboxes`. A sandbox is covered when its node is known and that node has valid `MemAvailable`, `Slab`, and `SUnreclaim` readings at both baseline and the stage. Coverage uses placements from the batch lookup and successful GET requests for unresolved sandboxes in the stage's telemetry sample of up to 32 sandboxes. The three per-sandbox delta fields (`delta_mem_available_mib_per_sbx`, `delta_slab_mib_per_sbx`, and `delta_sunreclaim_mib_per_sbx`) are present only when every live sandbox is covered and at least one is live. A reported `0` is a valid delta. When a delta is missing, Markdown and HTML reports show `N/A (covered/total)` where coverage is available.

If any final sandbox placements are unknown, the placement summary merges the known nodes with GET results for unresolved sandboxes in a sample of up to 64 live sandboxes.

### Settled same-node warm resume (`warm-settled`)

The `pause-resume` suite supports a `warm-settled` mode (for both `modes` matrix cells and `heavyCases`) that waits for `PublishWaiter.WaitSandboxPublished` (`status.runtime.state == Paused`) after `Pause` returns before issuing a same-node `Resume`. Under provisional checkpoints and async pause teardown, this separates settled idle-pause warm restores from immediate resumes that overlap in-flight background packing or reaping. `warm-settled` requires an in-cluster `PublishWaiter` hook (failing explicitly rather than silently skipping the wait when unavailable) and asserts that before/after nodes are resolved and equal so soft-affinity cross-node drift never skews same-node warm timings.

The reference profile (`fast-sandbox-overlaybd-ref.yaml`) adds `warm-settled` to `pauseResume.modes` (+3 matrix cells) and `incompressible-512m-1g-warm-settled` to `pauseResume.heavyCases` (+1 heavy case), so `pause-resume` operation counts, latency distributions, duration, and throughput differ from archived baselines recorded before this mode existed: account for the extra settled cases when comparing `report.json` bundles across releases.

### Rapid same-host loop (`rapidImmediateLoop`)

The `pause-resume` suite accepts an optional `rapidImmediateLoop` profile block (`rounds`, `initialDirtyUpperMiB`, `deltaDirtyUpperMiB`, `initialDirtyMemoryMiB`, `deltaDirtyMemoryMiB`, `incompressible`) that runs repeated `pause -> immediate-resume` cycles against a single sandbox pinned to its initial node. Each round after the first writes a per-round disk marker plus incremental dirty upper (and dirty guest RAM with a live marker process) before pausing, resumes immediately while the background upload is still in flight (FSEP-0007 back-to-back `Publishing` handoffs and upload cancellations), and verifies cumulative state after the restore: the base disk marker plus every prior round's disk marker and memory process. A round whose node lookup is unresolved or whose post-resume placement differs from the initial node fails the round rather than contributing timings to the same-host latency aggregates.

The reference profile (`fast-sandbox-overlaybd-ref.yaml`) enables a default 5-round `rapidImmediateLoop` (`128 MiB` initial + `32 MiB`/round incompressible dirty upper, `512 MiB` initial + `64 MiB`/round dirty guest memory), so `pause-resume` operation counts, duration, and throughput differ from archived baselines recorded before this scenario existed: account for the extra counted rounds when comparing `report.json` bundles across releases.

The suite reports a `rapid_immediate_loop` extra containing `rounds_configured`, `rounds_completed`, `same_node_all_rounds`, the dirty-state configuration, per-round results (`round`, `node`, `same_node`, `pause_api_ack_ms`, `pause_total_ms`, `resume_api_ack_ms`, `resume_first_ping_ms`, `resume_first_exec_ms`, `disk_marker_verified`, `mem_process_verified`, `status`), and the aggregates `round1_pause_ack_ms`, `subsequent_pause_ack_p50_ms`, `subsequent_pause_ack_max_ms`, `resume_ping_p50_ms`, and `resume_ping_p99_ms`.

### Repeated live snapshots (`repeatedSnapshots`)

The `full-snapshot` suite accepts an optional `repeatedSnapshots` profile block (`rounds`, `initialDirtyUpperMiB`, `deltaDirtyUpperMiB`, `initialDirtyMemoryMiB`, `deltaDirtyMemoryMiB`, `incompressible`, `cloneLast`) that takes consecutive Full snapshots against the same live sandbox. Each round after the first writes a per-round disk marker plus incremental dirty upper (and dirty guest RAM with a live marker process) before snapshotting, so the suite measures repeated-snapshot latency degradation directly — including the `diffMemory=true` -> `false` fallback observed on the 2nd+ snapshot of the same live VM. With `cloneLast: true` the suite clones a sandbox from the final snapshot and verifies disk and live-memory continuity, reporting the clone's first ping and first exec latencies; a clone whose verification fails marks the final round as errored.

The reference profile (`fast-sandbox-overlaybd-ref.yaml`) enables a default 5-round `repeatedSnapshots` case (`128 MiB` initial + `32 MiB`/round incompressible dirty upper, `512 MiB` initial + `64 MiB`/round dirty guest memory, `cloneLast: true`), so `full-snapshot` operation counts, duration, and throughput differ from archived baselines recorded before this scenario existed: account for the extra counted rounds when comparing `report.json` bundles across releases.

The suite reports a `repeated_snapshots` extra containing `source_sandbox_id`, `source_node`, `rounds_configured`, `rounds_completed`, the dirty-state configuration, per-round results (`round`, `snapshot_id`, `snapshot_initial_reason`, `snapshot_api_ack_ms`, `snapshot_published_ms`, `status`), the aggregates `round1_snapshot_ack_ms`, `subsequent_snapshot_ack_p50_ms`, `subsequent_snapshot_ack_max_ms`, `round1_published_ms`, `subsequent_published_p50_ms`, `subsequent_published_max_ms`, `ack_degradation_ratio`, and the last-clone verification fields `last_clone_sandbox_id`, `last_clone_first_ping_ms`, `last_clone_first_exec_ms`, `last_clone_disk_verified`, and `last_clone_mem_verified`.

### Rollout disruption (`rollout-disruption`)

The opt-in `rollout-disruption` suite evaluates both existing (survivor) and incremental sandboxes across seven rollout scenarios (`suites.rolloutDisruption.scenarios`, default `["controller_rollout", "pool_rollout_blocked", "pool_rollout", "pool_rollout_inplace", "multi_fastlet_colocation", "daemonset_rollout", "node_drain"]`), backed by the corresponding `worker rollout controller|pool-blocked|pool|colocation|daemonset|node-drain` primitives (`worker rollout pool` defaults to `--relax-anti-affinity=false`, executing an in-place rollout with `podAntiAffinity` intact; pass `--relax-anti-affinity` to match the suite's Surge/temporary-pool `pool_rollout` mode). Every survivor runs a configurable in-VM background `write+fsync` loop (`diskIoProbeIntervalMs`, default `200ms`; `diskIoWriteKiB`, default `4`) alongside periodic `/ping` probes and optional Egress `NetworkPolicy` (default-deny + allowlist + zero-escape deny canary) and `CredentialVault` HTTPS binding persistence + live secret-rotation (`GET`/`PATCH` revision-advance) checks (`egressVerify`, default `true` via the Runner Pod echo service), reporting `survivor_alive_after`, `survivor_long_proc_alive`, `survivor_ping_ok_pct`, `survivor_disk_io_ops`, `survivor_disk_io_errors`, `survivor_disk_io_ms`, and `egress_continuity`. `controller_rollout` rolls only `fast-sandbox-controller` without touching `SandboxPool`, asserting zero unexpected Fastlet Pod / `fastletRevision` churn, zero survivor disruption, pre-SIGTERM in-flight FastPath RPC preservation (`controller_inflight.aborted == 0` across concurrent `Pause`, `Full Snapshot`, and `Create` RPCs plus cross-restart async `Publishing -> Published` handoff), and create-path recovery (`post_ready_recovered == true` and `post_reconnect_create_failures == 0`). `pool_rollout_blocked` keeps `podAntiAffinity` intact for `blockedObserveSeconds` (default `45s`) to surface full-node `Blocked` livelocks before cleanly rolling back. `pool_rollout` (Surge / temporary pool) and `pool_rollout_inplace` (full-node primary pool with `podAntiAffinity` intact and occupied pre-drain waves) run staged `ResourceAware` rollouts with configurable concurrent Pause-Drain migration (`pauseDirtyMiB`, `pauseDirtyMemoryMiB`, `pauseConcurrency`), confirming `creates_on_old_pods == 0`, `pause_migration.old_pod_preserved_until_publish == true`, old Pod GC (`Completed`), and post-Resume continuity of disk markers, live dirty-memory processes, Egress policy, and Credential Vault on new-revision Fastlets. `node_drain` cordons a Firecracker node hosting live survivors, migrates them via Pause-Drain, gracefully evicts the node's Fastlet Pod (`SIGTERM`), verifies zero creates route to the cordoned node while the peer serves 100%, resumes survivors onto the healthy peer node, and uncordons to verify clean Fastlet recovery.

### Soft memory reclamation (`soft-memory-reclaim`)

The opt-in `soft-memory-reclaim` suite evaluates Fastlet's experimental L1 soft memory reclaimer (`FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM`) without mutating the primary `SandboxPool`. For each mode in `suites.softMemoryReclaim.modes` (default `["baseline", "reclaim"]`), it clones the base pool (inheriting live `sandboxResources` and CPU overcommit ratio) into a temporary bounded-budget single-Fastlet `ResourceAware` pool scheduled on the Ready Firecracker node with the most unallocated CPU (configurable via `targetBudgetMiB`, `fleetSize`, `quietHoldSeconds`, and optional `fastletImage`), routes test sandboxes via `extensions.poolRef`, runs four phases (fleet creation + cold ext4 `/var/tmp/reclaim-bench` page-cache ramp & quiet hold, `+4` admission `429` probe, inflated `Pause/Resume` + `Full Snapshot` on the earliest-prepared sandboxes, and wake `/ping`/`/command` + deflate convergence + regrowth `0`-OOM check on untouched sandboxes), and cleans up all sandboxes and temporary pools before exit. It records `cohorts`, `ab_comparison`, `fastlet_image`, and `memory_basis` (effective `withoutReclaimableFileCache` memory matching Fastlet's admission/reclaim observer) under `suites["soft-memory-reclaim"].extra` plus `fast_sandbox_soft_memory_*` entries captured from the temporary `reclaim` Fastlet in `prom_metric_deltas` (set `stack.fastSandbox.pool.softMemoryReclaim: true` to enable the flag on `env up --only pool`). Requires `sandboxpools` `create`/`delete` plus `nodes` `patch` and `pods` `delete` RBAC (same as `rollout-disruption` / `egress-scale`, to temporarily isolate the target node's idle primary Fastlet Pod and restore it on exit).

### Realistic mixed workload & Sandbox OOM isolation (`mixed-workload`, `mixed-oom-isolation`)

The opt-in `mixed-workload` suite (`suites.mixedWorkload`) benchmarks a single-Fastlet node on the primary `SandboxPool` under a realistic production occupancy split (`activeRatio: 0.50`, `burstRatio: 0.30`, `idleRatio: 0.20` across `steps: [200, 500, 800]`, `durationSecondsPerTier: 300`, requiring `0` OOM kills so throughput and tail-latency distributions remain directly comparable across releases). Unless `skipSingleNodeIsolation: true` is set, it temporarily isolates non-target Fastlet nodes and restores them on exit. At each tier `N`, it first stabilizes the `70%` resident base (`50%` active sandboxes holding non-zero resident anonymous memory `activeMemoryMiB: 320`, `activeCpuCores: 0.20`, rotating writable-layer files `activeDiskMiB: 16`, and periodic outbound HTTP requests through `egress` to the in-cluster Runner echo service, plus `20%` genuinely idle sandboxes), samples pre-burst `70%` steady host/component telemetry and baseline active `exec` + idle `/ping` latencies, and then drives continuous `30%` dynamic burst waves (`concurrent create -> burstStressSeconds heavy spike at burstCpuCores: 1.25 + burstMemoryMiB: 1024 + burstDiskMiB: 64 -> destroy & teardown convergence`) while continuously probing resident active (`exec` + `/ping`) and idle (`/ping`) tail latencies.

The companion opt-in `mixed-oom-isolation` suite (`suites.mixedOomIsolation`, defaulting to `verifyOomIsolation: true`, `steps: [120, 240]`, `durationSecondsPerTier: 300`, `overcommitMemoryRatio: 32`, `targetBudgetMiB: 102400`, `postOomProbeCount: 8`) reuses the same `50% / 30% / 20%` workload engine on a temporary single-Fastlet bounded-budget `ResourceAware` `SandboxPool` routed via `extensions.poolRef` without mutating the primary pool. It validates a sub-budget steady control tier (`N = 120`, `0` OOMs) followed by an over-budget OOM tier (`N = 240`) that triggers real Sandbox runtime cgroup (`<PodSlice>/fast-sandbox/memory.max`) OOM kills during synchronized `30%` burst spikes, asserting strict blast-radius isolation (`0` sibling `fastlet`/`egress`/`fastlet-proxy` container OOM kills, `0` outer Pod OOM kills, `0` daemon container restarts, `0` non-sandbox host OOM kills, `ResourceAware` OOM circuit-breaking + automatic `OPEN` recovery, and `100%` post-OOM self-healing across fresh recovery sandboxes; confirmed isolated sandbox cgroup OOM deltas are passed to post-run `LeakAudit` via `expected_sandbox_oom_kills`). Both suites record `target_node`, `target_fastlet_pod`, `tiers`, `peak_active_sandboxes`, `outbound_echo_requests`, and `baseline_telemetry` (plus `oom_isolation` on `mixed-oom-isolation`) under `suites[name].extra`.

### Runtime-init overhead (`runtime-init-overhead`)

The opt-in `runtime-init-overhead` suite is excluded from `--suite all` and requires a target `SandboxPool` declaring the `runtime-init` exec action handler (set `stack.fastSandbox.pool.runtimeInitEnabled: true`, default `false`, and run `env up --only pool`; note that `fast-sandbox` rejects removing already-declared `actionHandlers` names on update via `ErrActionHandlersRemoved`, so toggling `runtimeInitEnabled` back to `false` on an existing pool requires recreating the pool). Rather than duplicating workload logic, it runs each configured child suite in `suites.runtimeInitOverhead.suites` (default `["schedule-burst", "steady-churn", "pause-resume", "full-snapshot", "rootfs-only-restore"]`) in matched `OFF` vs `ON` pairs, injecting `extensions["bootstrap.execd.runtime-init"] = "enable"` (and optional `env` generated from `envCount` / `envValBytes`) through `BenchHooks` on the `ON` cohort only. Optional profile fields under `suites.runtimeInitOverhead` are `suites` (unique names from the allowed list), `envCount` (default `0`), `envValBytes` (clamped to `>= 1` when `envCount > 0`; serialized `init_input` payload must fit within `64 KiB`), `cooldownSeconds` (default `15`), and `traceSamplerArg`.

Because paired measurements are scoped per cohort, top-level `suites["runtime-init-overhead"].latencies` is empty and `throughput_rps` is `0` (`summary.md` renders `-` / `0.00` for those columns). Consumers should read `suites["runtime-init-overhead"].extra`:

- `template_id` (`string`): server catalog template ID used for both cohorts.
- `suites` (`[]string`): ordered list of child suites executed.
- `config` (`object`): effective resolved configuration for the run — `extension_key`, `extension_value`, `env_count`, `env_val_bytes`, `cooldown_seconds`, `warmup_runs`, `trace_sampler_arg` (when a profile is present), and `child_specs` (map of each selected child suite name to its resolved profile spec when set, preserving overrides such as `readinessPollMs`, `targetRps`, `durationSeconds`, and `modes`).
- `cohorts` (`map[string]SuiteResult`): full child suite result keyed by `"<suite>:off"` and `"<suite>:on"`, including each cohort's own `latencies`, `throughput_rps`, and `extra`.
- `comparisons` (`[]object`): one entry per child suite containing `suite`, `off_status`, `on_status`, `off_rps` (ops/s), `on_rps` (ops/s), `delta_rps_pct` (`%`, omitted when either RPS is `0`), and `latency_deltas_p50` (map of child latency metric name to `{off_ms, on_ms, delta_ms, delta_pct}` with latencies in `ms` and deltas in `ms` / `%`). For `pause-resume`, `t_api_ack`, `t_first_ping`, and `t_first_exec` are resume timings while `t_pause_api_ack` and `t_pause_total` are pause timings.

### Shared-filesystem virtio-blk volumes (`volume-benchmark`, `volume-fault`)

Both suites are **opt-in** (excluded from `--suite all`) and require runtime nodes labeled `fast-sandbox.io/volume-store-ready=true` with shared-filesystem `virtio-blk` StorageClasses configured (default `fsb-blk` and optional `fsb-blk-sync`). All white-box volume-store checks (`e2fsck -fn`, `meta.json` / `leases/` inspection, orphan artifact injection, and claim cleanup) execute inside an existing `firecracker-runtime` Pod (`firecracker-agent` container) with zero host-privileged Pods or extra Runner Pod mounts, making both suites storage-driver agnostic (JuiceFS, NFS, Lustre, etc.). Host-level `systemd` or storage-daemon operations (such as `SIGHUP` upgrades, daemon `SIGKILL`, or `juicefs gc`) remain outside these suites by design.

- **`volume-benchmark`** (`suites.volumeBenchmark`): non-destructive performance, concurrency, density, and soak suite supporting selective `scenarios` (`["lifecycle", "dataplane-io", "burst-rwo", "rox-fanout", "density-ramp", "mixed-soak"]`), `storageClass`, `syncStorageClass` (or `skipSyncStorageClass: true`), `mountPath`, `volumeStoreRoot`, `lifecycleSamples`, `crossNodeSamples`, `crossNodePayloadMiB`, `burstConcurrencies`, `roxConcurrencies`, `roxVolumeSize`, `roxSeedMiB`, `roxReadMiB`, `densitySteps`, `densityHoldSeconds`, `densityBatchConcurrency`, `soakDurationSeconds`, `soakStream1Workers`, `soakStream2Workspaces`, `soakStream3Readers`, `soakStream4ClaimsPerClass`, optional `metricsPort` (e.g. `9567` to capture per-window JuiceFS Prometheus deltas), and `traceSamplerArg`. Results are stored under `suites["volume-benchmark"].extra.scenarios`.
- **`volume-fault`** (`suites.volumeFault`): Kubernetes-level fault-recovery and self-healing suite supporting selective `scenarios` (`["busy-rwo-isolation", "fastlet-kill-recovery", "janitor-orphan-sweep"]`), `storageClass`, `mountPath`, `volumeStoreRoot`, `controllerDeploymentName`, `janitorSweepTimeoutSeconds` (default `360`), `staleAgeMinutes` (default `25`), `freshAgeMinutes` (default `2`), and `traceSamplerArg`. `fastlet-kill-recovery` requires at least two `volume-store-ready` nodes plus `pods/delete` and `deployments/patch` RBAC (already granted to `opensandbox-bench-runner`). Results are stored under `suites["volume-fault"].extra.scenarios`.

## Quick Start (`opensandbox-bench`)

Build locally, validate profiles, and compare or plot archived bundles:

```bash
cd benchmark/tools
make build                  # host binary (use `make build-linux` for static Linux worker)
./bin/opensandbox-bench profile validate

# Compare two runs or render interactive HTML reports
./bin/opensandbox-bench compare ../reports/<base>/report.json ../reports/<cand>/report.json
./bin/opensandbox-bench plot ../reports/<run>/report.json --output report.html
```

## Building Full-Stack x86 Images In-Cluster (`opensandbox-bench build`)

`opensandbox-bench build` compiles full-stack `linux/amd64` OpenSandbox and `fast-sandbox` container images inside the target Kubernetes/ACK cluster using a temporary privileged `moby/buildkit` Pod, then pushes them directly to ACR or any OCI registry authenticated by an existing cluster `kubernetes.io/dockerconfigjson` Secret. This avoids slow local ARM64-to-AMD64 QEMU builds and leverages VPC-local push/pull bandwidth.

```bash
# Preview the resolved full-stack component matrix without launching a Pod
./bin/opensandbox-bench build --list --tag dev-rc5

# Build and push all 11 Firecracker-stack components (+ shared oci-tools base)
./bin/opensandbox-bench build \
  --kubeconfig ~/.kube/config \
  --opensandbox-dir /path/to/OpenSandbox \
  --fast-sandbox-dir /path/to/fast-sandbox \
  --components all \
  --tag dev-rc5 \
  --cache-host-path /var/lib/opensandbox-bench/buildkit-cache \
  --concurrency 3 \
  --write-manifest ./build-manifest.json \
  --write-values ./helm-overrides.yaml \
  --verbose
```

### Prerequisites & Operational Behavior

- **RBAC & node requirements**: The `kubeconfig` user needs `namespaces` (`get`, `create`), `pods` (`get`, `create`, `delete`), `pods/exec` (`create`), and `secrets` (`get`, `create`, `delete`) in `--namespace` (default `opensandbox-bench-run`), plus `secrets` (`get`) in `--registry-secret-namespace`. At least one `kubernetes.io/arch=amd64` node must permit a privileged `moby/buildkit` Pod (soft anti-affinity prefers non-`fast-sandbox.io/firecracker-node=true` nodes when available).
- **Registry authentication & plain-HTTP registries**: By default, `build` looks up `--registry-secret` (default `template-oci-publish-secret`) across `--namespace`, `opensandbox-system`, `opensandbox-dataplane`, and `default`, auto-detects the target registry host from `.dockerconfigjson` when `--registry` is omitted, and temporarily mirrors the secret into `--namespace` if needed (cleaned up on exit unless `--keep-builder` is set). For in-cluster plain-HTTP registries (such as `opensandbox-bench-registry.<ns>.svc:5000`), BuildKit is automatically configured with `http = true` and `registry.insecure=true` (or pass `--plain-http` explicitly).
- **Source checkouts & `.dockerignore` filtering**: Pass `--opensandbox-dir` (auto-detected from cwd) and `--fast-sandbox-dir` (auto-detected from `.fast-sandbox/src` or `../fast-sandbox`). Each component's `<Dockerfile>.dockerignore` (or `.dockerignore`) is applied locally before archiving so ignored files (such as `.env` files or local credentials) are never uploaded to the cluster. `fast-sandbox` components only support `--platform linux/amd64`; binaries expected under `.build/linux-amd64/` are cross-compiled in a temp directory and injected into the tar stream without modifying the local checkout.
- **Auto-tagging & Helm overrides**: When `--tag` is omitted, the generated tag embeds the short commit SHA(s) of all selected source repositories plus a `-dirty-<timestamp>` suffix when uncommitted edits exist. Passing `--write-values` emits a ready-to-apply Helm override file with `enabled: true` set for optional charts (`ingress-gateway`, `fast-sandbox`).

## Running Benchmarks In-Cluster (`opensandbox-bench run`)

Run a suite inside a Kubernetes cluster (`opensandbox-bench run` launches an isolated Runner Pod in `environment.benchNamespace` via `pods/exec`, runs `worker run` in-cluster, and pulls the bundle into `--output`):

```bash
./bin/opensandbox-bench run \
  --kubeconfig ~/.kube/config \
  --profile my-profile.yaml \
  --suite schedule-burst \
  --api-key "$OPEN_SANDBOX_API_KEY" \
  --output ../reports/v1.3.0-abc1234
```

Key operational behavior:

- **Runner lifecycle**: Creates `opensandbox-bench-runner-<id>` (avoiding `fast-sandbox.io/firecracker-node=true` nodes) and deletes it automatically on exit unless `--keep-runner` is set; pass `--worker-binary` to skip local cross-compilation. `--runner-pod <name>` reuses (or creates) a named Runner Pod across runs and keeps it on exit unless `--keep-runner=false` is passed explicitly.
- **Target & credentials**: Defaults to `opensandbox-server.<environment.systemNamespace>.svc.cluster.local:80` (override with `--server`); `--api-key` is written into the pod as a `0600` file rather than exposed on process argv.
- **Output safety & RBAC**: `--output` must be a new or empty non-symlink directory. `kubeconfig` needs `namespaces`, `pods` (`get`/`create`/`patch`/`delete`), `pods/exec`, and `nodes` (`get`) access (plus `services` `get`/`create`/`update`/`delete` in `environment.benchNamespace` when running `egress-scale`, `rollout-disruption` with `egressVerify: true`, or `mixed-workload`/`mixed-oom-isolation` to manage the temporary ClusterIP echo Service); full host telemetry (`LoadSampler` / `LeakAudit`) requires read access to `pods/log`, `daemonsets`, `deployments`, `sandbox.fast.io`, and `sandbox.opensandbox.io` resources, `rollout-disruption` / `worker rollout` additionally require `deployments` `patch` (in `environment.systemNamespace`), `daemonsets` `patch`, `sandboxpools` `create`/`update`/`patch`/`delete`, `nodes` `patch`, and `pods` `delete`, and `egress-scale` temporarily isolates non-target Fastlet nodes (`nodes` `patch` and `pods` `delete`, restored on exit unless `suites.egressScale.skipSingleNodeIsolation: true`).

## CLI Contract for Automation

Every command is designed to be composed by an agent or script: each one does a single thing, speaks JSON, and reports its outcome through the exit code.

- **Machine-readable output**: every command accepts `--json` and then prints exactly one JSON document on stdout; logs stay on stderr. A command that fails before producing its document prints `{"error": …, "exit_code": …}` instead, so stdout is never silently empty. `run --json` prints JSON Lines instead, one object per line in execution order; dispatch on `type`: `preflight` and `env_up` (with `--provision`), `runner`, `worker_run` (the worker's summary, which carries `status` and, on failure, `error`), then `env_down` (with `--teardown`). `env plan`, `env status`, `env audit`, and the `worker` subcommands other than `run` are JSON-only and reject `--json=false`.
- **Exit codes**: `0` success, `1` usage or infrastructure error, `2` a check ran and failed (`preflight`, `env status`, a benchmark suite, a leak audit), `3` `compare --fail-on-regression` detected a regression, `130` interrupted. `run` propagates the in-cluster worker's exit code.

| Exit | Meaning |
|---|---|
| `0` | Success (all checks that ran passed) |
| `1` | Usage, input, or infrastructure error |
| `2` | Verification failed: preflight, stack readiness, suite, or leak audit |
| `3` | Regression detected by `compare --fail-on-regression` |
| `130` | Interrupted (SIGINT/SIGTERM) |

### Environment primitives

`env up` runs a fixed pipeline of idempotent steps, in this order: `namespaces`, `runner-rbac`, `logging-config`, `secure-access-secret`, `prepare-nodes`, `registry`, `registry-config`, `redis`, `otel`, `kernel`, `helm`, `controller-cidr`, `otel-wiring`, `wait-ready`, `pull-secrets`, `overlaybd-creds`, `template`, `pool`. `prepare-nodes` is opt-in (`--prepare-nodes`); `redis` and `otel` follow the profile (`environment.tracing.inCluster: true` by default in the reference profile, deploying the in-cluster OTel Collector + Jaeger gateway in `opensandbox-bench-obs` with `checksum/config` rollout tracking). `otel-wiring` always runs to reconcile OTLP tracing/metrics on `fast-sandbox-controller` and `firecracker-runtime` — upserting `OTEL_*` env vars when tracing is enabled (alongside `opensandbox-server`, `opensandbox-ingress-gateway`, `fastlet`/`fastlet-proxy`, and `egress`), and stripping managed `OTEL_*` keys when tracing is disabled so OTel-OFF baselines leave zero residual exporters. External collectors can configure `environment.tracing.endpoint` (automatically mapped to `:4317` gRPC / `:4318` HTTP) or set `endpointGrpc` and `endpointHttp` explicitly.

```bash
# What would run for this profile, and the exact Helm values? (no cluster access)
opensandbox-bench env plan --profile my-profile.yaml
opensandbox-bench env up --dry-run --skip otel            # same plan as text

# Provision or repair one stage at a time; extra Helm values close the `build --write-values` seam
opensandbox-bench env up --values build/helm-overrides.yaml --json
opensandbox-bench env up --only template,pool --json      # steps: [{name, status, duration_ms, error, warnings}]

# Inspect what is actually running (image digests, template phase, pool fastlets, leaked isolation taints)
opensandbox-bench env status --json                       # exits 2 when not ready
opensandbox-bench env status --wait --timeout 15m         # poll until ready; a timeout is still exit 2 with the last status document

# Separate teardown from verification
opensandbox-bench env down --skip-audit --json
opensandbox-bench env audit --json                        # post-teardown audit: exits 2 on any leak gate
opensandbox-bench env audit --baseline baseline.json --json   # while the stack is running (see below)
```

A step that fails stops the pipeline; the `--json` result lists every later step as `skipped` so the next invocation can resume with `--only`. `--only` selects exactly the named steps and never opts into a gated one: `--only prepare-nodes` is rejected unless `--prepare-nodes` is passed as well, and `redis` / `otel` must be enabled by the profile. A step re-derives whatever an earlier step would have produced (the `pool` step resolves the dataplane pull secrets itself when `pull-secrets` did not run), so any `--only` combination applies the same objects as the full pipeline.

`env plan` prints the full resolved Helm values, including everything passed with `--values`, with credential-like values redacted: keys ending in `password`, `token`, `api_key`, `secret`, `credentials`, or `dsn` (case and punctuation ignored), the `value` of a `{name, value}` pair whose `name` looks like a credential, and `key = value` / `key: value` assignments with such keys inside multi-line strings such as `opensandbox-server.configToml`. Pass `--show-secrets` to print them verbatim. Redaction goes by key name only, so review plan output before pasting it anywhere. `env down` runs every step before the Helm uninstall best-effort: problems are logged and listed under `warnings` in the `--json` result instead of failing the teardown, and leftover isolation taints are cleared before the uninstall so they cannot be skipped by a failed uninstall.

### Run primitives

`run` (and the in-cluster `worker run` it drives) hides three side effects by default; each has an opt-out so the step can be done explicitly instead:

- `--template-id <id>` uses that server-catalog template as-is, after checking that it exists and is `Succeeded` (skipped only when the server does not expose the catalog API); without it the worker lists, adopts, or creates the golden OverlayBD template.
- `--no-leak-audit` skips the post-run leak audit; audit several runs together with `worker leak-audit baseline` before and `worker leak-audit check --baseline` after.
- `--warmup <n>` controls the unmeasured warm-up sandbox creations per suite (default `2`, `0` disables).
- `worker run --egress-echo-host <host>` passes an in-cluster Service DNS host (port 80) to `egress-scale` for in-guest dataplane enforcement verification; `opensandbox-bench run` automatically provisions and cleans up a temporary ClusterIP echo Service targeting the Runner Pod when `suites.egressScale.echoServiceHost` is unset (the same lifecycle is exposed standalone via `worker egress-echo ensure|delete`).

`env audit` has two modes. After `env down` it is the post-teardown audit: any ublk device, Firecracker PID, or OOM kill is a leak. While the stack is still running that would miscount the warm ublk pool and pre-run OOM kills, so it then behaves like `worker leak-audit check`: with `--baseline <file>` (counters captured by `worker leak-audit baseline` before the runs) it reports true deltas; without one it captures the counters immediately before measuring, so the OOM-kill, ublk-device, and clean-slot gates compare the cluster with itself and are reported as `checks.*: "not_evaluated"` with `incomplete: true` and a warning, while residual CRs, deleting slots, Firecracker PIDs, and StateRoot headroom are still judged. When the fastlet image exports no per-state admission slot series, the slot-leak gate cannot be evaluated: the audit then reports `checks.admission_slots: "unknown"` and `incomplete: true` with a warning instead of passing silently.

Inside the Runner Pod, `opensandbox-bench worker` exposes the remaining steps on their own (all JSON on stdout): `preflight` (RBAC/CRD/exec probe), `template list|ensure`, `cache evict [--node] [--no-rewarm]` (wipes OverlayBD caches and restarts `firecracker-runtime` pods on the target nodes), `node isolate|restore --node` (the `bench.opensandbox.io/isolated` taint used by cross-node suites and by `egress-scale` single-Fastlet isolation), `egress-echo ensure|delete [--pod <name>] [--port <n>]` (reconciles or deletes the `benchNamespace` ClusterIP echo Service and Runner Pod selector label used by `egress-scale`), `rollout controller|pool-blocked|pool|daemonset|colocation|node-drain` (atomic upgrade/co-location disruption triggers with pending surge-pod storm abort, template rollback, and structured stall diagnostics; exits `2` on stall/timeout/storm/unexpected Fastlet churn), `registry-gc`, and `leak-audit baseline|check`. `env down` also removes any leftover isolation taint, and `env status` reports nodes that still carry one.

### Trace collection & inspection (`opensandbox-bench trace`)

When the OTel gateway is deployed (`environment.tracing.inCluster: true`), `opensandbox-bench trace` supports both offline waterfall inspection and live trace pulling/probing over the Kubernetes API Service Proxy (no manual `port-forward` required):

```bash
# Pull recent traces from in-cluster Jaeger to a local bundle directory (<out>/traces/<trace_id>.json)
opensandbox-bench trace pull --kubeconfig ~/.kube/config --output ./traces-dump --lookback 1h --limit 50 --json

# Pull specific trace IDs or filter by service/operation (pass --raw to also save jaeger-raw.json)
opensandbox-bench trace pull --kubeconfig ~/.kube/config --service opensandbox-server --output ./traces-dump --raw

# Run a lightweight E2E lifecycle trace probe (Create, Ingress /ping, Egress policy, RootfsOnly Snapshot, Delete; add --full for Full Snapshot + Pause/Resume/Wake) and optionally pull the recorded traces locally
opensandbox-bench trace probe --kubeconfig ~/.kube/config --profile my-profile.yaml --output ./probe-traces --json

# Inspect waterfalls offline from any run bundle or pulled trace directory
opensandbox-bench trace ./traces-dump --top-slow 5
opensandbox-bench trace ./traces-dump --trace-id <trace_id> --json
```

`trace pull` writes normalized `<output>/traces/<trace_id>.json` files (compatible with `opensandbox-bench trace <dir>`) and emits `{output, namespace, jaeger_service, services_queried, traces_pulled, total_spans, files}` with `--json`. `trace probe` exits `2` (`passed: false`) if any probed lifecycle operation fails or, when `--output` is set, if pulling from Jaeger fails or any probed trace ID is missing, and emits `{template_id, passed, operations, pulled_traces}` with `--json`. Capturing end-to-end traces requires tracing-capable component images (for example candidate images built via `opensandbox-bench build --write-values` and passed to `env up --values`); older pinned baseline images (`release-1.3.0-rc.3`) safely ignore the `[otel]` config section and `OTEL_*` variables.

## Reference ACK Environment

Archived `fast-sandbox` OverlayBD baselines run on a standardized two-node ACK bare-metal environment (`2× ecs.ebmg9ae.48xlarge`, 192 vCPU / ~755 GiB RAM, Lifsea 3, KVM + `ublk_drv.ublks_max=65535`, kubelet `podPidsLimit >= 65536` or `-1`):

```mermaid
flowchart TB
    CLI["Local CLI: opensandbox-bench"] -->|"kubeconfig + pods/exec"| APIServer["Kubernetes API Server"]

    subgraph BenchNS["Namespace: opensandbox-bench-run"]
        Runner["Runner Pod (opensandbox-bench worker)"]
        Reg["Local OCI Registry (registry:2 :5000)"]
    end

    subgraph SysNS["Namespace: opensandbox-system"]
        Server["opensandbox-server"]
        Ingress["opensandbox-ingress-gateway (x2)"]
        FSBCtrl["fast-sandbox-controller (/20 guest CIDR)"]
    end

    subgraph DataPlane["2x Bare-Metal ACK Nodes (192 vCPU / 755 GiB RAM each)"]
        subgraph RuntimeDS["firecracker-runtime DaemonSet"]
            FCAgent["firecracker-agent + overlaybd-ublkd + janitor"]
        end
        subgraph PoolPod["SandboxPool Fastlet Pod (1 per node)"]
            Fastlet["fastlet + fastlet-proxy + egress (dns+nft)"]
            MicroVMs["fsb0 Bridge -> Firecracker MicroVMs (OverlayBD)"]
        end
    end

    APIServer --> Runner
    Runner -->|"POST /v1/sandboxes"| Server
    Runner -->|"Health & Exec Probes"| Ingress
    Runner -->|"Host Telemetry"| FCAgent
    Server -->|"FastPath gRPC"| FSBCtrl
    Ingress -->|"Proxy"| Fastlet
    FSBCtrl -->|"Placement & CIDR"| Fastlet
    Fastlet --> MicroVMs
    Fastlet --> FCAgent -->|"Plain HTTP OCI"| Reg
```

- **Kubelet `podPidsLimit` (`>= 65536` or `-1`)**: All Firecracker MicroVM sub-cgroups (`<pod-slice>/fast-sandbox/fsb-*`) and Fastlet sidecars (`fastlet`, `fastlet-proxy`, `egress`) share the parent Fastlet Pod slice's cgroup v2 `pids.max`. ACK bare-metal nodes default to `podPidsLimit: 16384` (`/var/lib/kubelet/ack-managed-config.yaml`), which exhausts the Pod PID ceiling at `500–1,000` MicroVMs per Fastlet (`cgroup: fork rejected by pids controller`, `EAGAIN` / `fatal error: newosproc`, and stalled burst teardown). Raise `podPidsLimit` to `>= 65536` (or `-1` / unlimited) and verify `<pod-slice>/pids.max` on each runtime node — see [ACK Deployment](../docs/deployment/ack.md#2-sandbox-workload-node-pools). `opensandbox-bench preflight` records each candidate node's `pod_pids_max` and emits a warning when `pids.max <= 16384` while `maxSandboxesPerPod >= 500`.
- **Guest network CIDR**: `FAST_SANDBOX_NETWORK_CIDR` uses a `/20` block (4,094 IPs) propagated by `fast-sandbox-controller` to remove the default `/24` ceiling; each Fastlet `fsb0` bridge remains bounded by Linux `BR_MAX_PORTS=1024` (max 1,023 sandboxes/pod).
- **Local registry & warm caches**: In-cluster `registry:2` (`plainHTTP: true`) keeps template/snapshot pulls on the cluster network, paired with pre-warmed `overlaybd-ublkd` device pools, OCI blob caches, and `WarmupRuns=2` before timed measurements. See each report's methodology card and [`tools/Makefile`](./tools/Makefile) for exact parameters and build targets.
