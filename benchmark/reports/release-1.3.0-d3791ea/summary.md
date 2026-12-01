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
| Harness & telemetry (`13c6f4cea`) | Full RBAC (`opensandbox-bench-runner` SA, zero `--allow-degraded-telemetry`, `telemetry_status: "ok"` across all 4 bundles), real `host.cpu_cores` (`1.38 / 4.21 / 6.05 cores` in Bundle 1), separated `fastlet_rss_mib` vs `proxy_rss_mib`, and `O_DIRECT` upper-layer storage microbench (`io_path: "direct_io"`, `storage_layer: "upper_rw"`) |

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
| `schedule-burst` success (`768` attempts) | `559 / 768` (`72.8%`, `c=32` `59.4%`) | **`719 / 768` (`93.6%`, `c=1..32` `100.0%`)** | +20.8 pp (`c=32` fixed) |
| `schedule-burst` `t_api_ack` P50 / P95 / P99 (ms) | 74.4 / 278.0 / 370.3 | **68.8 / 240.0 / 406.2** | -7.5% / -13.7% / +9.7% |
| `steady-churn` (`10 RPS × 120 s`) success & throughput | `427 / 1200` (`35.6%`, `2.58 RPS`) | **`1200 / 1200` (`100.0%`, `9.98 RPS`)** | **+287.7% RPS (`#289` fixed)** |
| `steady-churn` `t_api_ack` P50 / P95 / P99 (ms) | 44.4 / 70.5 / 93.8 | **44.7 / 74.0 / 91.8** | +0.5% / +4.9% / -2.1% |
| `steady-churn` `t_first_exec` P95 / P99 (ms) | 1535.1 / 3615.0 | **304.2 / 322.4** | **-80.2% / -91.1%** |
| `high-density-soak` `0.50x` / `1.00x` live sandboxes | 371 / 413 (329 denials, 61.0s drain) | **371 (0 denials) / 626 (116 denials, 14.5s drain)** | **+51.6% peak live, -76.2% drain** |
| `density-ramp` single-Fastlet peak live sandboxes | 800 (`960/960`, `/ping` P99 `4.24 ms`) | **789 (`949/960`, 11 timeouts at `800`, `/ping` P99 `12.57 ms`)** | `50..600` 100% PASS; `800` tailed |
| `noisy-neighbor` same-node P99 degradation ratio | 0.908× (9 victims, 0% fail) | **0.947× (9 victims, 0% fail)** | Stable isolation |

## Bundle 1: Lifecycle (`schedule-burst` + `steady-churn`, 2 Fastlets × 120 Slots)

### `schedule-burst` (`719 / 768` succeeded, `93.6%`, `9.87 RPS`, overall `t_api_ack` P50/P95/P99 `68.8 / 240.0 / 406.2 ms`, `t_first_ping` `80.0 / 251.3 / 443.8 ms`)

| Concurrency `c` | N (OK / Fail) | Success % | Pending Fallback % | HTTP 429 | Throughput (RPS) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 128 / 0 | 100.0% | 0.0% | 0 | 3.03 | 63.2 / 72.3 / 88.0 | 74.3 / 84.5 / 952.1 |
| 4 | 128 / 0 | 100.0% | 0.0% | 0 | 12.63 | 52.1 / 92.4 / 115.1 | 63.0 / 102.9 / 128.3 |
| 8 | 128 / 0 | 100.0% | 0.0% | 0 | 16.60 | 48.4 / 96.5 / 102.5 | 58.8 / 108.0 / 113.6 |
| 16 | 128 / 0 | 100.0% | 0.0% | 0 | 20.07 | 79.2 / 152.4 / 158.1 | 94.0 / 169.6 / 181.0 |
| 32 | 128 / 0 | 100.0% | 0.0% | 0 | 54.13 | 114.8 / 162.9 / 220.1 | 127.9 / 211.1 / 254.4 |
| 64 | 79 / 49 | 61.7% | 0.0% | 49 | 19.61 | 229.5 / 410.7 / 412.8 | 240.9 / 448.1 / 449.1 |

### `steady-churn` (`10 RPS × 120 s`, `1200 / 1200` succeeded, `100.0%`, `9.98 RPS`)

| N (OK / Fail) | Success % | Errors | Achieved RPS | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---|---:|---:|---:|
| 1200 / 0 | 100.0% | None | 9.98 | 44.7 / 74.0 / 91.8 | 55.3 / 84.7 / 102.3 |

Host CPU during Bundle 1 measured `1.38 / 4.21 / 6.05 cores` (`0.72% / 2.19% / 3.15%` of 192 vCPU). The `fast-sandbox#289` `cleanSlots` leak observed in `rc.4` is resolved in `release-1.3.0`: `c=1..32` in `schedule-burst` and all `1200 / 1200` operations in `steady-churn` completed with zero HTTP 429 errors.

## Bundle 2: `high-density-soak` (2 Fastlets × 400 Slots, Real Node Memory, `egressProbeUrl: "none"`)

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | P99 Exec Latency (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 10.18 | 73.79 | 226.3 | 11.75 |
| `1.00x` | 626 | 116 | 0 | 9.93 | 74.17 | 219.5 | 14.55 |

## Bundle 3: Single-Fastlet `density-ramp` (`949 / 960`, `placement_scope: "single_fastlet"`, `maxSandboxesPerPod=900`)

Steps `50` through `600` completed with `600 / 600` (`100.0%`) success; step `800` reached **789** concurrent live Firecracker MicroVMs on a single Fastlet (`189 / 200` created, `11` client create timeouts, `20 / 20` sampled `/ping` healthy at `12.57 ms` P99), with cleanly separated `fastlet` (`53.1 → 76.0 MiB`) and `fastlet-proxy` (`22.5 → 51.2 → 39.8 MiB`) RSS.

| Target Live | Delta | Batch (OK / Fail) | Step Dur (s) | `/ping` OK | `/ping` P99 (ms) | Host `ΔMemAvail` (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | `ΔSlab` (MiB/sbx) | `fastlet` / `proxy` RSS (MiB) | Host `load_1m` |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | +50 | 50 / 0 | 0.49 | 20 / 20 | 10.26 | 11.75 | 7.73 | 41.78 | 0.64 | 53.1 / 22.5 | 2.92 |
| 100 | +50 | 50 / 0 | 0.61 | 20 / 20 | 3.42 | 13.26 | 8.66 | 54.34 | 1.29 | 58.6 / 24.0 | 2.76 |
| 150 | +50 | 50 / 0 | 0.94 | 20 / 20 | 4.65 | 14.14 | 9.08 | 61.16 | 1.55 | 60.6 / 28.0 | 2.62 |
| 200 | +50 | 50 / 0 | 1.24 | 20 / 20 | 3.27 | 14.86 | 9.31 | 65.28 | 1.79 | 62.4 / 30.5 | 2.37 |
| 230 | +30 | 30 / 0 | 1.06 | 20 / 20 | 6.94 | 15.65 | 9.63 | 68.92 | 1.92 | 63.2 / 33.0 | 2.40 |
| 400 | +170 | 170 / 0 | 9.41 | 20 / 20 | 3.63 | 16.23 | 9.55 | 68.91 | 2.20 | 72.4 / 39.8 | 3.87 |
| 600 | +200 | 200 / 0 | 29.94 | 20 / 20 | 5.16 | 17.44 | 9.91 | 73.63 | 2.39 | 71.9 / 51.2 | 2.66 |
| 800 | +200 | 189 / 11 | 98.72 | 20 / 20 | 12.57 | 18.53 | 10.29 | 74.81 | 2.55 | 76.0 / 39.8 | 4.22 |

## Bundle 4: `dataplane-microbench` & `noisy-neighbor`

- **`dataplane-microbench`** (`11 / 11` PASS, `measurement_scope: "guest_absolute"`, `11.36 s`, `networkTargetUrl: "none"`): CPU (`python3-fallback`) single `2181.4 events/s`, 4-way concurrent mean `2189.5 events/s` (`scaling_efficiency_ratio = 1.004x`); Storage (`python3-dd-fallback`, 64 MiB, `io_path: "direct_io"`, `storage_layer: "upper_rw"`) 4K rand read `850,643 IOPS`, 4K rand write `675,974 IOPS`, 1M seq cold read `7424.7 MiB/s`, 1M seq hot read `19694.5 MiB/s`, 1M seq write `940.4 MiB/s`; Network explicitly skipped via `networkTargetUrl: "none"`.
- **`noisy-neighbor`** (`191 / 191` PASS, `4.98 s`, single-Fastlet 100% same-node co-located `colocated_victim_count=9`, 1 aggressor [10%] + 9 victims [90%], `cpu+disk`): Baseline victim exec P50/P95/P99 `209.3 / 222.8 / 223.0 ms` vs Under-stress `208.7 / 210.2 / 211.3 ms`, **`same_node_p99_degradation_ratio = 0.947x`** (0% failure).

## Leak & Stability Audit

| Check | Bundle 1 (2-node) | Bundle 4 (1-node) | Notes |
|---|---|---|---|
| Host / Pod cgroup OOM | `pass` (0 / 0) | `pass` (0 / 0) | Zero OOM kills across all 6 suites |
| Residual Sandbox / Snapshot CRs | `pass` (0 / 0) | `pass` (0 / 0) | Bundle 3 left 11 timed-out CRs from step 800 which were cleaned to 0 before Bundle 4; final cluster state verified at 0 residual CRs |
| Leaked Firecracker PIDs | `pass` (0) | `pass` (0) | Zero leaked Firecracker processes after teardown |
| StateRoot free headroom | `pass` (`97.86 GiB`) | `pass` (`97.81 GiB`) | Healthy free capacity on both nodes |
| `ublk_devices` | `2` (2-node) | `1` (1-node) | Dynamic OverlayBD warm-pool expansion retains 1 non-idle `/dev/ublkb*` device per node (`0` leaked Firecracker PIDs / `0` residual CRs), identical to `rc.4` |
