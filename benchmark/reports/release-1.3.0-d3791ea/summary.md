# OpenSandbox `release-1.3.0` ACK OverlayBD Benchmark Report

This report summarizes the 6-suite Firecracker + OverlayBD performance baseline for OpenSandbox `release-1.3.0` (`d3791ea15`) on a two-node Alibaba Cloud ACK bare-metal cluster (`2 × 192 vCPU / 742.4 GiB RAM`). Interactive MATLAB-style charts and raw data are available in [`plot.html`](./plot.html) and [`report.json`](./report.json).

## Executive Summary

- **Fast, predictable startup**: Serial sandbox creation completes in **63.2 ms** P50 (`t_api_ack`) and reaches first `/ping` in **74.5 ms** P50. Under sustained `10 RPS` create/delete churn (`steady-churn`), all **1,200 / 1,200** operations succeeded with **45.6 ms** P50 / **87.3 ms** P99 `t_api_ack` and zero errors.
- **Major reliability jump over `rc.4`**: Resolving the network slot replenishment race (`fast-sandbox#289`) lifted `steady-churn` from `35.6%` (`2.58 RPS`) to **100% (`9.98 RPS`)** and pushed multi-node `high-density-soak` at `1.00x` oversubscription from `413` to **742 concurrent sandboxes with zero admission denials and zero OOMs** (`1,290 / 1,290` PASS).
- **Low per-sandbox memory overhead**: Each 2 GiB Firecracker MicroVM consumes **~10 MiB** of Firecracker PSS (**~18 MiB** net host `MemAvailable` delta) at scale, with clean `fastlet` / `fastlet-proxy` memory separation and steady sub-12 ms `/ping` P99 even near 800 live sandboxes on a single Fastlet.
- **Clean resource reclamation**: All 6 suites finished with zero host or cgroup OOM kills, zero residual Sandbox/Snapshot CRs, zero leaked Firecracker processes, and zero orphaned `ublk` devices (`leak_audit: PASS`).
- **Known trade-off to watch**: Single-worker network slot replenishment eliminates burst-churn races, but slows rapid single-Fastlet scale-up above 600 live sandboxes (`density-ramp` step `800` took `81.3 s` with `6 / 200` create timeouts, peaking at `794` live sandboxes).

## Comparison with `release-1.3.0-rc.4`

Compared against the [`release-1.3.0-rc.4` baseline](../release-1.3.0-rc.4-8d26739/summary.md) on the same cluster and OverlayBD configuration, `release-1.3.0` delivers substantially higher sustained throughput, tighter burst tail latency, and much cleaner teardown recovery.

| Suite / Metric | `release-1.3.0-rc.4` (`8d26739`) | `release-1.3.0` (`d3791ea`) | Change |
|---|---:|---:|---|
| `steady-churn` (`10 RPS × 120 s`) | `427 / 1200` (`35.6%`, `2.58 RPS`) | **`1200 / 1200` (`100%`, `9.98 RPS`)** | **+287.7% throughput** (`#289` resolved) |
| `high-density-soak` (`0.50x` / `1.00x` live) | `371 / 413` (`329` denials, `61.0 s` drain) | **`371 / 742` (`0` denials, `0` OOM, `21.9 s` drain)** | **+79.7% peak live, -64.0% drain time** |
| `schedule-burst` `t_api_ack` P50 / P95 / P99 | `74.4 / 278.0 / 370.3 ms` (`c=32`: `59.4%`) | **`66.4 / 139.9 / 159.5 ms`** (`c=1..16`: `100%`, `c=32`: `92.2%`) | **-49.7% P95, -56.9% P99** |
| Single-Fastlet `density-ramp` (`50 → 800`) | `800` live (`960 / 960`, `/ping` P99 `4.24 ms`) | **`794` live (`954 / 960` PASS, `/ping` P99 `11.65 ms`)** | `50..600` 100% PASS; `800` step slower (`81.3 s`, 6 timeouts) |
| `noisy-neighbor` P99 degradation ratio | `0.908×` (`9` co-located victims, `0%` fail) | **`0.923×`** (`9` co-located victims, `0%` fail) | Stable isolation |

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

This bundle measures cold-to-ready creation latency and sustained churn on a two-node pool (`2 Fastlets × 120 slots`).

### Burst Concurrency (`schedule-burst`)

Creation scales cleanly from `c=1` through `c=16` with zero errors and reaches **46.1 RPS** at `c=32` (`92.2%` success, `107.1 ms` P50 `t_api_ack`). At `c=64`, concurrent demand exceeds the 240-slot pool replenishment rate and triggers fast HTTP `429` admission backpressure rather than hanging. Overall `t_api_ack` is **66.4 / 139.9 / 159.5 ms** (P50 / P95 / P99), and `t_first_ping` is **77.4 / 152.7 / 172.3 ms**.

| Concurrency `c` | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 128 / 0 | 100.0% | 0 | 2.86 | 63.2 / 72.3 / 91.3 | 74.5 / 84.0 / 131.5 |
| 4 | 128 / 0 | 100.0% | 0 | 12.90 | 56.8 / 91.8 / 120.6 | 69.0 / 105.0 / 133.7 |
| 8 | 128 / 0 | 100.0% | 0 | 23.71 | 58.1 / 102.5 / 122.6 | 69.2 / 114.0 / 132.4 |
| 16 | 128 / 0 | 100.0% | 0 | 22.07 | 91.3 / 140.7 / 146.6 | 103.6 / 151.8 / 160.5 |
| 32 | 118 / 10 | 92.2% | 10 | 46.05 | 107.1 / 159.5 / 163.3 | 121.9 / 172.1 / 227.8 |
| 64 | 0 / 128 | 0.0% | 128 | 0.00 | — | — |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds completed all **1,200 / 1,200** requests without a single error while using only `1.24` avg / `5.91` max host CPU cores (under `3.1%` of 192 vCPUs).

| OK / Fail | Success % | Achieved RPS | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 45.6 / 74.3 / 87.3 | 56.2 / 85.4 / 98.7 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 400` slots), the cluster absorbed both `0.50x` (`371` active sandboxes) and `1.00x` (`742` active sandboxes) target densities with **100% pass rate (`1,290 / 1,290`), zero admission denials, and zero OOM kills**. Exec latency stayed flat around `220–225 ms` P99, and full teardown drained in `21.9 s`.

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 10.31 | 74.08 | 225.0 | 13.15 |
| `1.00x` | 742 | 0 | 0 | 9.94 | 74.28 | 219.9 | 21.93 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`maxSandboxesPerPod=900`) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Steps `50` through `600` passed `100%` (`600 / 600`), and step `800` reached **794** concurrent live sandboxes (`194 / 200` created, `6` create timeouts; all `20 / 20` sampled `/ping` probes remained healthy at `11.65 ms` P99). Per-sandbox overhead stabilized at **10.24 MiB** Firecracker PSS and **18.08 MiB** net host `ΔMemAvailable`.

| Target Live | Batch OK / Fail | Step Time (s) | `/ping` P99 (ms) | Host `ΔMemAvail` (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | `ΔSlab` (MiB/sbx) | `fastlet` / `proxy` RSS (MiB) | Host `load_1m` |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.49 | 8.52 | 12.31 | 7.68 | 41.94 | 1.01 | 58.4 / 104.9 | 3.80 |
| 100 | 50 / 0 | 0.81 | 3.94 | 14.32 | 8.36 | 50.94 | 1.71 | 60.6 / 108.9 | 3.65 |
| 150 | 50 / 0 | 0.92 | 3.97 | 15.31 | 9.03 | 60.78 | 1.98 | 59.9 / 112.6 | 3.32 |
| 200 | 50 / 0 | 1.21 | 3.83 | 15.70 | 9.23 | 64.32 | 2.12 | 62.5 / 117.1 | 3.14 |
| 230 | 30 / 0 | 1.12 | 4.41 | 16.48 | 9.60 | 68.55 | 2.22 | 65.5 / 117.7 | 5.28 |
| 400 | 170 / 0 | 9.32 | 4.90 | 16.44 | 9.54 | 68.76 | 2.38 | 68.7 / 128.1 | 4.41 |
| 600 | 200 / 0 | 32.85 | 8.59 | 17.49 | 9.95 | 73.97 | 2.53 | 73.7 / 142.7 | 4.82 |
| 800 | 194 / 6 | 81.30 | 11.65 | 18.08 | 10.24 | 74.75 | 2.56 | 74.3 / 140.3 | 4.12 |

## 4. Data-Plane Performance & Multi-Tenant Isolation

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS)**: Single-sandbox CPU throughput measured `2,005.5 events/s` vs. `2,214.7 events/s` mean across 4 concurrent sandboxes (`1.104×` scaling efficiency). Upper-layer `O_DIRECT` storage achieved **872.7k IOPS** (4K random read), **641.5k IOPS** (4K random write), **7,493 MiB/s** (1M sequential cold read), **19,577 MiB/s** (1M sequential hot read), and **919 MiB/s** (1M sequential write). Network throughput was intentionally skipped (`networkTargetUrl: "none"`).
- **Same-node noisy neighbor (`noisy-neighbor`, `191 / 191` PASS)**: Co-locating 1 CPU+disk aggressor with 9 victim sandboxes on the same Fastlet produced no tail degradation — victim exec P99 was `210.8 ms` under stress vs. `228.5 ms` baseline (**`0.923×`** degradation ratio, `0%` failures).

## 5. Stability & Leak Audit

All post-run checks passed with full telemetry (`telemetry_status: "ok"`): zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot CRs (converging in `2.02 s` after Bundle 1), zero leaked Firecracker PIDs, zero orphaned `/dev/ublkb*` devices, and `97.79 GiB` remaining stateroot headroom.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.0`** matching `docs/releases/1.3.0.yaml` across all 10 deployed components |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.2`, `containerd://2.1.9`, `ublks_max=65535` |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.0`, `2 vCPU / 2048 MiB / 2 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=2`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=16 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled |
| Harness | `opensandbox-bench` from `main` (`13c6f4cea`), full RBAC (`opensandbox-bench-runner` SA), `WarmupRuns=2`, `readinessPollMs=10` |

<details>
<summary>Deployed <code>release-1.3.0</code> component image digests (10 components)</summary>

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

</details>
