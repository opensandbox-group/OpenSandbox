---
name: opensandbox-benchmark
version: 1.0.0
description: Operational playbook for running OpenSandbox performance benchmarks with opensandbox-bench on Kubernetes (Firecracker + OverlayBD), verifying release purity, running full 6-suite or single-suite baselines, analyzing traces and regressions offline, and archiving reports under benchmark/reports/. Triggered when users ask to run opensandbox-bench, execute performance benchmarks, generate benchmark plots or comparisons, archive release performance reports, or 跑 benchmark / 性能压测 / 基准测试 / 归档性能报告.
---

# OpenSandbox Benchmark Playbook (`opensandbox-bench`)

End-to-end operational guide for running, analyzing, and archiving OpenSandbox Firecracker + OverlayBD benchmarks using `opensandbox-bench` (`benchmark/tools/`). Per `benchmark/AGENTS.md`, correctness in `benchmark/` is established by real-cluster runs and offline verification against archived bundles — never add `*_test.go` unit tests or fake Kubernetes/Helm mocks under `benchmark/`.

## 1. Prerequisites & Security Guardrails

- **Kubeconfig & secrets hygiene**: NEVER print, echo, log, paste into chat, or commit kubeconfig contents, bearer tokens, client certificates, or API keys. Pass `--kubeconfig <path>` and `--api-key "$OPEN_SANDBOX_API_KEY"` (which `run` injects into the Runner Pod as a `0600` file rather than argv). Never pass `--show-secrets` to `env plan` when sharing output.
- **Full RBAC required (no degraded baselines)**: Provision the `opensandbox-bench-runner` ServiceAccount and RBAC bindings via `opensandbox-bench env up --only runner-rbac`. NEVER pass `--allow-degraded-telemetry` for baseline or release runs — degraded telemetry marks `telemetry_status=degraded` and blinds host memory, cgroup OOM, and leak-audit checks.
- **Release purity verification**: Before running a release baseline (e.g., `release-1.3.0`), compare every deployed workload's running image digest (`opensandbox-bench env status --json`) against the authoritative BOM in `docs/releases/<ver>.yaml`. All 10 deployed components must match the canonical Docker Hub images (`docker.io/opensandbox/...`) with zero mixed commits or dev tags.
- **Working directory**: Run cluster commands from the repository root so `stack.chartPath` (`manifests/charts/opensandbox`) resolves cleanly.

## 2. Build

Build the host CLI and cross-compile the static Linux `amd64` worker binary from `benchmark/tools/`:

```bash
cd benchmark/tools
go vet ./...
make build        # -> benchmark/tools/bin/opensandbox-bench
make build-linux  # -> benchmark/tools/bin/opensandbox-bench-linux-amd64 (CGO_ENABLED=0 GOOS=linux GOARCH=amd64)
```

Verify the binary and embedded profile offline before touching a cluster:

```bash
./benchmark/tools/bin/opensandbox-bench version --json
./benchmark/tools/bin/opensandbox-bench profile validate
./benchmark/tools/bin/opensandbox-bench suites --json
```

## 3. Cluster & Profile Setup

Export and customize the embedded reference profile (`benchmark/tools/profiles/fast-sandbox-overlaybd-ref.yaml`):

```bash
./benchmark/tools/bin/opensandbox-bench profile init -o /tmp/bench-profile.yaml
./benchmark/tools/bin/opensandbox-bench profile validate --profile /tmp/bench-profile.yaml
```

Critical cluster and profile invariants:

- **`FAST_SANDBOX_NETWORK_CIDR` placement**: MUST be set on `Deployment/fast-sandbox-controller` (the controller validates and propagates it to Fastlets). NEVER place `FAST_SANDBOX_NETWORK_CIDR` on the `SandboxPool` pod template env, where the controller strips it. Use a `/20` block (4,093 usable guest IPs after network, gateway, and broadcast) via `stack.fastSandbox.pool.networkCIDR` and the `env up --only controller-cidr` step.
- **Default pool sizing**: Use `2 Fastlets × maxSandboxesPerPod: 1000` (`minFastlets: 2`, `maxFastlets: 2`, `mode: ResourceAware`). This stays within both the `/20` CIDR ceiling (4,093 usable IPs) and the Linux kernel bridge hard ceiling `BR_MAX_PORTS=1024` (maximum `1,023` attached sandbox tap ports per Fastlet `fsb0` bridge).
- **OverlayBD warm pool & local registry**: Configure the reference warm pool (`OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80` for standard baseline tuning or embedded default `poolHigh: 96`, `OVERLAYBD_POOL_SIZE_GB=2`, `OVERLAYBD_CACHE_SIZE_GB=32` or `64`), an in-cluster `registry:2` with `plainHTTP: true` (`environment.registry.ephemeralInCluster: true`), spill dir `/dev/shm/fsb-spill`, and DART P2P disabled.

Plan, provision, and verify the stack:

```bash
# Dry-run plan (no cluster access; credentials redacted by key name)
./benchmark/tools/bin/opensandbox-bench env plan --profile /tmp/bench-profile.yaml

# Node readiness probe (KVM, ublk_drv, XFS reflink, spill dir, CPU homogeneity)
./benchmark/tools/bin/opensandbox-bench preflight --kubeconfig "$KUBECONFIG" --profile /tmp/bench-profile.yaml --json

# Full pipeline (or resume/repair specific steps with --only / --skip)
./benchmark/tools/bin/opensandbox-bench env up --kubeconfig "$KUBECONFIG" --profile /tmp/bench-profile.yaml --json

# Poll until all Deployments, DaemonSets, template, and SandboxPool are ready
./benchmark/tools/bin/opensandbox-bench env status --kubeconfig "$KUBECONFIG" --profile /tmp/bench-profile.yaml --wait --timeout 15m
```

`env up` executes idempotent steps in fixed order: `namespaces`, `runner-rbac`, `logging-config`, `secure-access-secret`, `prepare-nodes` (opt-in `--prepare-nodes`), `registry`, `registry-config`, `redis`, `otel`, `kernel`, `helm`, `controller-cidr`, `wait-ready`, `pull-secrets`, `overlaybd-creds`, `template`, `pool`. Use `--values <file>` to layer Helm overrides (for example, output from `opensandbox-bench build --write-values`).

## 4. Running Benchmarks (`env`, `run`, `worker`)

### CLI Exit Codes & Machine Output

Every command supports `--json` (logs always stay on `stderr`; `run --json` emits JSON Lines with `type` values `preflight`, `env_up`, `runner`, `worker_run`, `env_down`).

| Exit Code | Meaning |
|---|---|
| `0` | Success (all checks passed) |
| `1` | Usage, input, or infrastructure error |
| `2` | Verification failure (`preflight`, `env status`, suite failure, or leak audit) |
| `3` | Regression detected by `compare --fail-on-regression` |
| `130` | Interrupted (`SIGINT`/`SIGTERM`) |

### Full 6-Suite Baseline vs. Single-Suite Execution

Pass `--worker-binary` to skip per-run cross-compilation, and optionally `--runner-pod <name>` to reuse a named Runner Pod across suites (note: `--runner-pod` preserves the pod on exit unless `--keep-runner=false` is explicitly passed). `--output` must be a new or empty non-symlink directory.

```bash
# Run a single suite (e.g. schedule-burst)
./benchmark/tools/bin/opensandbox-bench run \
  --kubeconfig "$KUBECONFIG" \
  --profile /tmp/bench-profile.yaml \
  --suite schedule-burst \
  --worker-binary ./benchmark/tools/bin/opensandbox-bench-linux-amd64 \
  --runner-pod bench-runner \
  --api-key "$OPEN_SANDBOX_API_KEY" \
  --output /tmp/run-schedule-burst \
  --json

# Run multiple suites in one bundle
./benchmark/tools/bin/opensandbox-bench run \
  --kubeconfig "$KUBECONFIG" \
  --profile /tmp/bench-profile.yaml \
  --suite schedule-burst,steady-churn,high-density-soak,dataplane-microbench \
  --worker-binary ./benchmark/tools/bin/opensandbox-bench-linux-amd64 \
  --api-key "$OPEN_SANDBOX_API_KEY" \
  --output /tmp/run-baseline \
  --json
```

Useful `run` flags: `--template-id <id>` (pin an existing `Succeeded` template without touching the catalog), `--warmup <n>` (default `2`, `0` disables), `--cycles <n>` (repeat and aggregate), `--no-leak-audit` (skip per-run audit when wrapping multiple runs with `worker leak-audit`), `--leak-audit-grace <duration>`, `--server <host:port>`, `--run-id <id>`, `--provision`, `--teardown`, `--keep-runner`.

### Inter-Suite Cooldown (Mandatory)

Between every two suites (not only between `schedule-burst` concurrency tiers), enforce a mandatory cooldown period before launching the next suite so asynchronous teardown, GC, and slot reclamation from the previous suite never skew the next suite's measurements:

1. **Wait for full Sandbox drain**: Confirm `0` active or terminating `Sandbox` CRs remain in `resourceNamespace`.
2. **Wait for pool & OverlayBD warm-pool replenishment**: Confirm `SandboxPool` slots have returned to idle/replenished state (`opensandbox-bench env status --wait`) and `overlaybd-ublkd` idle device pools have recovered to `>= POOL_LOW` on every runtime node.
3. **Settle cooldown window**: Wait an additional `15–30 s` after drain and warm-pool recovery complete before starting the next suite so host page cache, kernel slab reclaim, and CPU load settle.

### Key Suite Semantics (6-Suite Baseline)

1. **`schedule-burst`**: Runs stepped concurrency waves `[4, 8, 16, 32, 64, 128, 256, 512]` (starting at `c=4` to avoid idle bare-metal C-state cold-wake skew at `c=1`) with `max(128, c)` attempts per tier (`attemptsPerLevel: 128`, `readinessPollMs: 10`) on `2 Fastlets × 1,000` slots. Automatically runs `WaitForPoolReplenished` + a 3-second settle between tiers after full Sandbox drain so each tier starts from a clean warm pool.
2. **`steady-churn`**: Sustained fixed-RPS create-exec-delete loop (`targetRps`, `durationSeconds`, `readinessPollMs`) measuring tail latency, host CPU, and slot conservation.
3. **`high-density-soak`**: Multi-node active sandbox capacity (`oversellTiers`, `durationSecondsPerTier`, `measureRecovery`, `minStateRootFreeGiB`, `samplerIntervalSeconds`) measuring admission denials, Firecracker PSS/RSS, exec P99, OOM kills, and drain recovery.
4. **`density-ramp`** *(single-Fastlet)*: Scale `SandboxPool` to 1 Fastlet (for example `minFastlets: 1`, `maxFastlets: 1`, `maxSandboxesPerPod: 900`) and wait until the Fastlet is Ready and `overlaybd-ublkd` has prewarmed to `POOL_LOW` before running. Retains all live sandboxes across `steps` (e.g. `[50, 100, 150, 200, 230, 400, 600, 800]`), sampling `/ping` P99 and host memory deltas at each step.
5. **`noisy-neighbor`** *(single-Fastlet)*: Scale `SandboxPool` to 1 Fastlet and wait for prewarm so aggressors and victims are guaranteed to co-locate on the same node (`fleetSize`, `aggressorRatio`, `probeRounds`, `stressModes`, `stressDurationSeconds`).
6. **`dataplane-microbench`**: Measures single vs. concurrent guest CPU scaling (`concurrentSandboxes`, `cpuSeconds`), `O_DIRECT` writable-layer storage (`storageFileSizeMiB`), and egress/proxy network RTT. In air-gapped clusters, set `suites.dataplaneMicrobench.networkTargetUrl: "none"` to skip external network probes cleanly.

### In-Cluster `worker` Primitives

Inside a running Runner Pod (`kubectl -n <benchNamespace> exec <pod> -- /tmp/opensandbox-bench worker ...`), all subcommands except `worker run` are JSON-only:

- `worker preflight --profile <path>`: Verifies RBAC, CRDs, and `firecracker-runtime` pod exec access (exits `2` if degraded).
- `worker template list|ensure [--template-id <id>]`: Lists or resolves the golden OverlayBD template.
- `worker cache evict [--node <name>] [--pool-low <n>] [--no-rewarm]`: Wipes OverlayBD caches and restarts `firecracker-runtime` pods on target nodes.
- `worker node isolate|restore --node <name>`: Toggles the `bench.opensandbox.io/isolated` NoSchedule taint for cross-node suites.
- `worker registry-gc`: Runs `garbage-collect --delete-untagged` in the ephemeral registry in `benchNamespace`.
- `worker leak-audit baseline --output <file>` and `worker leak-audit check --baseline <file> [--grace <dur>]`: Captures pre-run OOM/ublk/slot counters and diffs after one or more `--no-leak-audit` runs.

## 5. Offline Analysis & Visualization (`plot`, `compare`, `trace`)

All offline commands operate locally without cluster access and must produce deterministic output on identical inputs:

```bash
# 1. Generate standalone interactive HTML report (for archiving)
./benchmark/tools/bin/opensandbox-bench plot \
  benchmark/reports/<tag>-<short-sha>/report.json \
  --output benchmark/reports/<tag>-<short-sha>/plot.html

# 2. Local regression check against a previous baseline (exits 3 on regression)
./benchmark/tools/bin/opensandbox-bench compare \
  benchmark/reports/<baseline>/report.json \
  benchmark/reports/<candidate>/report.json \
  --fail-on-regression \
  --max-latency-regression-pct 15 \
  --max-throughput-drop-pct 10 \
  --max-overhead-regression-pct 15

# Optional: local two-version visual comparison HTML (keep in /tmp, never archive)
./benchmark/tools/bin/opensandbox-bench plot \
  benchmark/reports/<baseline>/report.json \
  benchmark/reports/<candidate>/report.json \
  --output /tmp/compare.html

# 3. Inspect sampled OTel trace waterfalls from a run bundle
./benchmark/tools/bin/opensandbox-bench trace /tmp/run-baseline --top-slow 5
./benchmark/tools/bin/opensandbox-bench trace /tmp/run-baseline --trace-id <trace_id>
```

## 6. Archiving Reports (`benchmark/reports/<tag>-<short-sha>/`)

Create a directory named `benchmark/reports/<tag>-<short-sha>/` (for example `benchmark/reports/release-1.3.0-d3791ea/`) containing:

- `report.json`: Full `schema_version: 2` JSON bundle stamped with exact `OpenSandbox` and `fast-sandbox` commit SHAs and tags.
- `summary.md`: Standalone executive report authored to the repository's publication rules.
- `plot.html`: Standalone interactive HTML report generated by `opensandbox-bench plot` with an Apache 2.0 license header at the top of the file.
- **Do NOT archive `compare*.html`** (comparison HTML files are local-only).

### `summary.md` Style & Publication Rules

- **Standalone only**: Do NOT include cross-version comparison tables or deltas against previous releases inside `summary.md`.
- **Architecture naming**: Use `Firecracker + OverlayBD on Bare-Metal Kubernetes` in the report title and `benchmark/README.md` table.
- **Human-readable metric labels**: Use concise, plain-English column headers and prose labels — `Create API`, `Ready-to-Ping`, `Health Ping P99`, `Host Memory Delta`, `FC PSS`, `FC RSS`, `Kernel Slab Delta`, `Drain Recovery` — instead of raw internal field names (`t_api_ack`, `t_first_ping`, `ΔMemAvail`, `delta_mem_available_mib_per_sbx`).
- **Zero `OSEP-0034` references**: Never mention `OSEP-0034` anywhere in published `summary.md` reports or `benchmark/README.md` entries.
- **Component manifest Appendix**: List the environment configuration table and a collapsible `<details>` block containing all 10 deployed component images and exact `sha256:...` digests using canonical Docker Hub image references (`docker.io/opensandbox/...`) matching `docs/releases/<ver>.yaml`.
- **Index update**: Add a single-line row for the new report to the Published Reports table in `benchmark/README.md`.

## 7. Post-Run Cleanup & Troubleshooting

### Mandatory Post-Run Cleanup Checklist

1. **Restore default pool sizing**: If scaled to 1 Fastlet for `density-ramp` or `noisy-neighbor`, restore `SandboxPool` to `2 Fastlets × 1,000` (`minFastlets: 2`, `maxFastlets: 2`, `maxSandboxesPerPod: 1000`) and verify with `opensandbox-bench env status --wait`.
2. **Verify zero leaks**: Run `opensandbox-bench env audit --kubeconfig "$KUBECONFIG" --profile /tmp/bench-profile.yaml` (or `worker leak-audit check --baseline <file>`) and confirm:
   - `0` residual `Sandbox` and `Snapshot` CRs
   - `0` leaked Firecracker PIDs across all runtime nodes
   - `0` orphaned `/dev/ublkb*` devices (beyond the warm pool while running, or `0` total after `env down`)
   - `0` leftover `bench.opensandbox.io/isolated` node taints
3. **Delete Runner Pod**: If `--runner-pod` or `--keep-runner` was used, delete the Runner Pod in `benchNamespace` once bundles are pulled locally (`kubectl -n <benchNamespace> delete pod <runner-pod>`).
4. **Optional full teardown**: Run `opensandbox-bench env down --kubeconfig "$KUBECONFIG" --profile /tmp/bench-profile.yaml` when the benchmark stack is no longer needed (runs post-teardown leak audit automatically unless `--skip-audit` is passed).

### Common Failure Modes

| Symptom | Root Cause | Fix |
|---|---|---|
| `worker preflight` exits `2` with RBAC `403` on pods/log, nodes, or CRDs | Missing `opensandbox-bench-runner` SA or ClusterRoleBinding | Run `opensandbox-bench env up --only runner-rbac`; NEVER bypass with `--allow-degraded-telemetry` for baselines |
| Sandboxes capped at ~250 IPs or pool CIDR ignored | `FAST_SANDBOX_NETWORK_CIDR` set on `SandboxPool` template env (stripped by controller) | Set `FAST_SANDBOX_NETWORK_CIDR` on `Deployment/fast-sandbox-controller` via `env up --only controller-cidr` |
| Elevated P99, noisy host load, or timeouts on early waves of a subsequent suite | Missing inter-suite cooldown: cold `overlaybd-ublkd` slot prefill contention or asynchronous teardown/reclaim still running from the prior suite | Enforce the mandatory inter-suite cooldown: verify `0` residual Sandboxes, wait for `env status --wait` and idle ublk pool `>= POOL_LOW`, then wait a `15–30 s` settle window before starting the next suite |
| Failures or `ENOBUFS`/`ERANGE` near ~1,023 live MicroVMs on one Fastlet | Linux kernel bridge hard limit `BR_MAX_PORTS=1024` (`1,023` usable tap ports per `fsb0`) | Keep `maxSandboxesPerPod <= 1000` per Fastlet and scale horizontally across multiple Fastlets |
| `dataplane-microbench` network step fails in air-gapped cluster | Default external network probe URL unreachable | Set `suites.dataplaneMicrobench.networkTargetUrl: "none"` in the profile |
