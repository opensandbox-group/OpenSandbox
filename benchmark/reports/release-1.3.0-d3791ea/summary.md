# OpenSandbox `release-1.3.0` ACK OverlayBD Benchmark Baseline

This directory archives the full 6-suite benchmark baseline executed on 2026-12-01 against 100% pure `release-1.3.0` (`opensandbox` tag commit `d3791ea15cf368e004152ebc97fc9fa8646ca74e`) on a two-node ACK bare-metal cluster using the Firecracker + OverlayBD runtime, collected with `main` harness commit `13c6f4cea`. Companion artifacts: [`report.json`](./report.json) (standard `schema_version: 2`) and [`plot.html`](./plot.html).

## Methodology & Caveats Card

| Dimension | Configuration / Disclosure |
|---|---|
| Release purity | **100% pure `release-1.3.0`** across all 10 deployed components matching `docs/releases/1.3.0.yaml` BOM digests (zero `pr294-*` or `rc.*` overrides) |
| Cluster & hardware | 2× ACK bare-metal nodes (`ecs.ebmg9ae.48xlarge`), 192 vCPU / 742.4 GiB allocatable RAM per node, Lifsea (ContainerOS) 3, kernel `5.10.134-19.6.1.lifsea8.x86_64`, Kubernetes `v1.36.2`, `containerd://2.1.9`, `ublks_max=65535` |
| Guest network CIDR | Controller-owned `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` and propagated to both `sandboxtemplate-builder` and `SandboxPool` Fastlets |
| Template & local registry | In-cluster local `registry:2` (`opensandbox-bench-registry.opensandbox-bench-run.svc:5000`, `plainHTTP: true`), OverlayBD `Full` template (`tpl-79fb72b0-e3ed-49b7-ba6c-6ff3c28401de`, `python:3.12-bookworm` + `execd:release-1.3.0`, `2 vCPU / 2048 MiB / 2 GiB rootfs`) |
| Prewarm & cache settings | OverlayBD `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=2`, `OVERLAYBD_CACHE_SIZE_GB=32`; Fastlet `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=16 GiB`, `FAST_SANDBOX_SNAPSHOT_SPILL_DIR=/dev/shm/fsb-spill`; DART P2P disabled; client `WarmupRuns=2`, `readinessPollMs=10` |
| Harness & telemetry (`13c6f4cea`) | Full RBAC (`opensandbox-bench-runner` SA, zero `--allow-degraded-telemetry`, `telemetry_status: "ok"` across all 4 bundles), real `host.cpu_cores` (`1.24 / 3.66 / 5.91 cores` in Bundle 1), separated `fastlet_rss_mib` vs `proxy_rss_mib`, and `O_DIRECT` upper-layer storage microbench (`io_path: "direct_io"`, `storage_layer: "upper_rw"`) |

## Deployed Component Images (`release-1.3.0`)

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/server:release-1.3.0` | `sha256:7b7b314cc7e5e9c04f315d7b159ea2fd23cf473b09e9a50079991062a422c160` |
| `opensandbox-controller-manager` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/controller:release-1.3.0` | `sha256:753d4a56ea4efe632dcbcc0efc27658ec351014b852a797b16e1e653dd9f9048` |
| `opensandbox-ingress-gateway` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/ingress:release-1.3.0` | `sha256:0a141106c6b2e47b264d96ff5dd93a9a6bd4a1867f21e92a896e16d235ecb98a` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.0` | `sha256:a870807612f7426bb79e37ad7c1f00340abc6c06513d35eda77011270e070c4d` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.0` | `sha256:85e5b563c1b581bdb42e81d0bb29b322e11f0fd94b2f030604d50eb558f20553` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.0` | `sha256:90b4e334486500aaae58557b4504d234ee07980a2cc040bead7e6a1d96104c7f` |
| `fsb-fastlet` | `docker.io/opensandbox/fsb-fastlet:release-1.3.0` | `sha256:4c321df035488ba934abbd9ec4dfb1b419cf6023d8cb5c451596daba79701508` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.0` | `sha256:ec04d172fd99a9a9ceec47d782d5092f7090f7dfda3c6004acfe802c6cadfe48` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.0` | `sha256:754647d1dd87a177b53e724bfab15ca1d631251489b44283f3296e5423bcb67d` |
| `execd` | `docker.io/opensandbox/execd:release-1.3.0` | Built into OverlayBD `Full` template |

## `release-1.3.0-rc.4` vs `release-1.3.0` Highlights

| Suite / Metric | `release-1.3.0-rc.4` (`8d26739`) | `release-1.3.0` (`d3791ea`) | Delta |
|---|---:|---:|---:|
| `schedule-burst` success (`768` attempts) | `559 / 768` (`72.8%`, `c=32` `59.4%`) | **`630 / 768` (`82.0%`, `c=1..16` `100.0%`, `c=32` `92.2%`)** | +9.2 pp (`c=32` +32.8 pp) |
| `schedule-burst` `t_api_ack` P50 / P95 / P99 (ms) | 74.4 / 278.0 / 370.3 | **66.4 / 139.9 / 159.5** | **-10.8% / -49.7% / -56.9%** |
| `steady-churn` (`10 RPS × 120 s`) success & throughput | `427 / 1200` (`35.6%`, `2.58 RPS`) | **`1200 / 1200` (`100.0%`, `9.98 RPS`)** | **+287.7% RPS (`#289` fixed)** |
| `steady-churn` `t_api_ack` P50 / P95 / P99 (ms) | 44.4 / 70.5 / 93.8 | **45.6 / 74.3 / 87.3** | +2.5% / +5.4% / -7.0% |
| `steady-churn` `t_first_exec` P95 / P99 (ms) | 1535.1 / 3615.0 | **306.2 / 395.1** | **-80.1% / -89.1%** |
| `high-density-soak` `0.50x` / `1.00x` live sandboxes | 371 / 413 (329 denials, 61.0s drain) | **371 (0 denials) / 742 (0 denials, 0 OOM, 21.9s drain)** | **+79.7% peak live, -64.0% drain (100% PASS)** |
| `density-ramp` single-Fastlet peak live sandboxes | 800 (`960/960`, `/ping` P99 `4.24 ms`) | **794 (`954/960` PASS, 6 timeouts at `800`, `/ping` P99 `11.65 ms`)** | `50..600` 100% PASS; `800` 97.0% |
| `noisy-neighbor` same-node P99 degradation ratio | 0.908× (9 victims, 0% fail) | **0.923× (9 victims, 0% fail)** | Stable isolation |

## Bundle 1: Lifecycle (`schedule-burst` + `steady-churn`, 2 Fastlets × 120 Slots)

### `schedule-burst` (`630 / 768` succeeded, `82.0%`, `9.15 RPS`, overall `t_api_ack` P50/P95/P99 `66.4 / 139.9 / 159.5 ms`, `t_first_ping` `77.4 / 152.7 / 172.3 ms`)

| Concurrency `c` | N (OK / Fail) | Success % | Pending Fallback % | HTTP 429 | Throughput (RPS) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 128 / 0 | 100.0% | 0.0% | 0 | 2.86 | 63.2 / 72.3 / 91.3 | 74.5 / 84.0 / 131.5 |
| 4 | 128 / 0 | 100.0% | 0.0% | 0 | 12.90 | 56.8 / 91.8 / 120.6 | 69.0 / 105.0 / 133.7 |
| 8 | 128 / 0 | 100.0% | 0.0% | 0 | 23.71 | 58.1 / 102.5 / 122.6 | 69.2 / 114.0 / 132.4 |
| 16 | 128 / 0 | 100.0% | 0.0% | 0 | 22.07 | 91.3 / 140.7 / 146.6 | 103.6 / 151.8 / 160.5 |
| 32 | 118 / 10 | 92.2% | 0.0% | 10 | 46.05 | 107.1 / 159.5 / 163.3 | 121.9 / 172.1 / 227.8 |
| 64 | 0 / 128 | 0.0% | 0.0% | 128 | 0.00 | 0.0 / 0.0 / 0.0 | 0.0 / 0.0 / 0.0 |

### `steady-churn` (`10 RPS × 120 s`, `1200 / 1200` succeeded, `100.0%`, `9.98 RPS`)

| N (OK / Fail) | Success % | Errors | Achieved RPS | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---|---:|---:|---:|
| 1200 / 0 | 100.0% | None | 9.98 | 45.6 / 74.3 / 87.3 | 56.2 / 85.4 / 98.7 |

Host CPU during Bundle 1 measured `1.24 / 3.66 / 5.91 cores` (`0.65% / 1.91% / 3.08%` of 192 vCPU). The `fast-sandbox#289` `cleanSlots` leak observed in `rc.4` is resolved in `release-1.3.0`: all `1200 / 1200` operations in `steady-churn` completed with zero HTTP 429 errors at `9.98 RPS`.

## Bundle 2: `high-density-soak` (2 Fastlets × 400 Slots, Real Node Memory, `egressProbeUrl: "none"`, `1290 / 1290` PASS)

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | P99 Exec Latency (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 10.31 | 74.08 | 225.0 | 13.15 |
| `1.00x` | 742 | 0 | 0 | 9.94 | 74.28 | 219.9 | 21.93 |

## Bundle 3: Single-Fastlet `density-ramp` (`954 / 960` PASS, `placement_scope: "single_fastlet"`, `maxSandboxesPerPod=900`)

Steps `50` through `600` completed with `600 / 600` (`100.0%`) success; step `800` reached **794** concurrent live Firecracker MicroVMs on a single Fastlet (`194 / 200` created, `6` client create timeouts, `20 / 20` sampled `/ping` healthy at `11.65 ms` P99), with cleanly separated `fastlet` (`58.4 → 74.3 MiB`) and `fastlet-proxy` (`104.9 → 142.7 → 140.3 MiB`) RSS.

| Target Live | Delta | Batch (OK / Fail) | Step Dur (s) | `/ping` OK | `/ping` P99 (ms) | Host `ΔMemAvail` (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | `ΔSlab` (MiB/sbx) | `fastlet` / `proxy` RSS (MiB) | Host `load_1m` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | +50 | 50 / 0 | 0.49 | 20 / 20 | 8.52 | 12.31 | 7.68 | 41.94 | 1.01 | 58.4 / 104.9 | 3.80 |
| 100 | +50 | 50 / 0 | 0.81 | 20 / 20 | 3.94 | 14.32 | 8.36 | 50.94 | 1.71 | 60.6 / 108.9 | 3.65 |
| 150 | +50 | 50 / 0 | 0.92 | 20 / 20 | 3.97 | 15.31 | 9.03 | 60.78 | 1.98 | 59.9 / 112.6 | 3.32 |
| 200 | +50 | 50 / 0 | 1.21 | 20 / 20 | 3.83 | 15.70 | 9.23 | 64.32 | 2.12 | 62.5 / 117.1 | 3.14 |
| 230 | +30 | 30 / 0 | 1.12 | 20 / 20 | 4.41 | 16.48 | 9.60 | 68.55 | 2.22 | 65.5 / 117.7 | 5.28 |
| 400 | +170 | 170 / 0 | 9.32 | 20 / 20 | 4.90 | 16.44 | 9.54 | 68.76 | 2.38 | 68.7 / 128.1 | 4.41 |
| 600 | +200 | 200 / 0 | 32.85 | 20 / 20 | 8.59 | 17.49 | 9.95 | 73.97 | 2.53 | 73.7 / 142.7 | 4.82 |
| 800 | +200 | 194 / 6 | 81.30 | 20 / 20 | 11.65 | 18.08 | 10.24 | 74.75 | 2.56 | 74.3 / 140.3 | 4.12 |

## Bundle 4: `dataplane-microbench` & `noisy-neighbor`

- **`dataplane-microbench`** (`11 / 11` PASS, `measurement_scope: "guest_absolute"`, `11.20 s`, `networkTargetUrl: "none"`): CPU (`python3-fallback`) single `2005.5 events/s`, 4-way concurrent mean `2214.7 events/s` (`scaling_efficiency_ratio = 1.104x`); Storage (`python3-dd-fallback`, 64 MiB, `io_path: "direct_io"`, `storage_layer: "upper_rw"`) 4K rand read `872,737 IOPS`, 4K rand write `641,488 IOPS`, 1M seq cold read `7493.1 MiB/s`, 1M seq hot read `19577.4 MiB/s`, 1M seq write `919.0 MiB/s`; Network explicitly skipped via `networkTargetUrl: "none"`.
- **`noisy-neighbor`** (`191 / 191` PASS, `5.01 s`, single-Fastlet 100% same-node co-located `colocated_victim_count=9`, 1 aggressor [10%] + 9 victims [90%], `cpu+disk`): Baseline victim exec P50/P95/P99 `209.4 / 220.3 / 228.5 ms` vs Under-stress `209.0 / 210.0 / 210.8 ms`, **`same_node_p99_degradation_ratio = 0.923x`** (0% failure).

## Leak & Stability Audit

| Check | Status | Notes |
|---|---|---|
| Host / Pod cgroup OOM | `pass` (0 / 0) | Zero OOM kills across all 6 suites |
| Residual Sandbox / Snapshot CRs | `pass` (0 / 0) | All residual CRs converged cleanly to 0 (`2.02 s` convergence in Bundle 1; final cluster state verified at 0 residual CRs) |
| Leaked Firecracker PIDs | `pass` (0) | Zero leaked Firecracker processes after teardown |
| Orphaned `ublk` devices | `pass` (0) | `leak_audit.passed: true` with 0 orphaned `/dev/ublkb*` devices |
| StateRoot free headroom | `pass` (`97.79 GiB`) | Healthy free capacity on both nodes |
