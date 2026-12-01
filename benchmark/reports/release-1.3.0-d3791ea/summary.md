# OpenSandbox `release-1.3.0` Benchmark Report — Firecracker + OverlayBD on Bare-Metal Kubernetes

This report summarizes the 6-suite Firecracker + OverlayBD performance baseline for OpenSandbox `release-1.3.0` (`d3791ea15`) on a two-node Alibaba Cloud ACK bare-metal cluster (`2 × 192 vCPU / 742.4 GiB RAM`). Interactive MATLAB-style charts and raw data are available in [`plot.html`](./plot.html) and [`report.json`](./report.json).

## Executive Summary

- **Fast, predictable startup up to 512 concurrent creates**: Serial sandbox creation completes in **77.1 ms** P50 (Create API response) and becomes reachable for its first health ping in **87.7 ms** P50. Across stepped concurrency bursts from `c=1` through `c=512`, all **1,664 / 1,664** operations succeeded (`100%`, zero HTTP `429` errors), peaking at **131.2 RPS** at `c=128` and sustaining **102.7 RPS** at `c=512`. Under sustained `10 RPS` create/delete churn, all **1,200 / 1,200** operations succeeded (`9.98 RPS`) with **45.6 ms** P50 / **87.3 ms** P99 Create API latency and zero errors.
- **High multi-node capacity**: In the high-density soak test (`2 Fastlets × 400` slots), the cluster sustained **371** (`0.50x`) and **742** (`1.00x`) concurrent live sandboxes with **100% pass rate (`1,290 / 1,290`), zero admission denials, and zero OOM kills**, draining cleanly in `21.9 s`.
- **Low per-sandbox memory overhead**: Each 2 GiB Firecracker MicroVM consumes **~10 MiB** of Firecracker PSS (**~18 MiB** net host memory delta) at scale, with clean `fastlet` / `fastlet-proxy` memory separation and steady sub-12 ms health-ping P99 even near 800 live sandboxes on a single Fastlet.
- **Clean resource reclamation**: All 6 suites passed (`6 / 6`) with zero host or cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, and zero orphaned `ublk` devices.
- **Single-Fastlet density boundary**: Steps `50` through `600` completed with `100%` success (`600 / 600`); rapid single-Fastlet scale-up to `800` reached **794** concurrent live sandboxes (`194 / 200`, `6` create timeouts, `81.3 s` step duration).

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

This section measures cold-to-ready creation latency across isolated concurrency bursts (`2 Fastlets × 1,000` slots) and sustained create/delete churn (`2 Fastlets × 120` slots).

### Burst Concurrency (`schedule-burst`)

Every concurrency tier from `c=1` through `c=512` runs in clean isolation after full Sandbox drain and slot replenishment, exercising at least `max(128, c)` requests per tier. All **1,664 / 1,664** requests passed (`100.0%`, zero HTTP `429` rejections), reaching **96.5 RPS** at `c=64`, **131.2 RPS** peak at `c=128`, and **102.7 RPS** across 512 concurrent creates at `c=512`.

| Concurrency | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 128 / 0 | 100.0% | 0 | 3.07 | 77.1 / 109.7 / 118.6 | 87.7 / 121.0 / 129.5 |
| 4 | 128 / 0 | 100.0% | 0 | 12.33 | 65.8 / 119.5 / 174.5 | 78.1 / 130.4 / 184.6 |
| 8 | 128 / 0 | 100.0% | 0 | 21.57 | 96.6 / 210.4 / 474.6 | 107.4 / 281.1 / 486.3 |
| 16 | 128 / 0 | 100.0% | 0 | 32.67 | 140.3 / 731.4 / 908.8 | 158.5 / 738.2 / 920.5 |
| 32 | 128 / 0 | 100.0% | 0 | 54.07 | 184.7 / 355.7 / 461.3 | 230.0 / 375.2 / 493.5 |
| 64 | 128 / 0 | 100.0% | 0 | 96.54 | 196.5 / 269.6 / 292.1 | 216.8 / 282.4 / 302.3 |
| 128 | 128 / 0 | 100.0% | 0 | 131.19 | 370.0 / 662.7 / 668.7 | 407.7 / 726.1 / 729.3 |
| 256 | 256 / 0 | 100.0% | 0 | 88.81 | 797.0 / 1770.5 / 1808.5 | 954.1 / 1782.8 / 1822.6 |
| 512 | 512 / 0 | 100.0% | 0 | 102.71 | 1391.9 / 4587.7 / 4667.8 | 1457.8 / 4598.4 / 4675.5 |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds completed all **1,200 / 1,200** requests without a single error while using only `1.24` avg / `5.91` max host CPU cores (under `3.1%` of 192 vCPUs).

| OK / Fail | Success % | Achieved RPS | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 45.6 / 74.3 / 87.3 | 56.2 / 85.4 / 98.7 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 400` slots), the cluster absorbed both `0.50x` (`371` active sandboxes) and `1.00x` (`742` active sandboxes) target densities with **100% pass rate (`1,290 / 1,290`), zero admission denials, and zero OOM kills**. Exec latency stayed flat around `220–225 ms` P99, and full teardown drained in `21.9 s`.

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 10.31 | 74.08 | 225.0 | 13.15 |
| `1.00x` | 742 | 0 | 0 | 9.94 | 74.28 | 219.9 | 21.93 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`900`-slot capacity) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Steps `50` through `600` passed `100%` (`600 / 600`), and step `800` reached **794** concurrent live sandboxes (`194 / 200` created, `6` create timeouts; all `20 / 20` sampled health-ping probes remained healthy at `11.65 ms` P99). Per-sandbox overhead stabilized at **10.24 MiB** Firecracker PSS and **18.08 MiB** net host memory delta.

| Target Live | Batch OK / Fail | Step Time (s) | Health Ping P99 (ms) | Host Memory Delta (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Kernel Slab Delta (MiB/sbx) | Fastlet / Proxy RSS (MiB) | Host 1m Load |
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

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS)**: Single-sandbox CPU throughput measured `2,005.5 events/s` vs. `2,214.7 events/s` mean across 4 concurrent sandboxes (`1.104×` scaling efficiency). Direct-I/O writable-layer storage achieved **872.7k IOPS** (4K random read), **641.5k IOPS** (4K random write), **7,493 MiB/s** (1M sequential cold read), **19,577 MiB/s** (1M sequential hot read), and **919 MiB/s** (1M sequential write). External network throughput was intentionally skipped in this air-gapped cluster profile.
- **Same-node noisy neighbor (`noisy-neighbor`, `191 / 191` PASS)**: Co-locating 1 CPU+disk aggressor with 9 victim sandboxes on the same Fastlet produced no tail degradation — victim exec P99 was `210.8 ms` under stress vs. `228.5 ms` baseline (**`0.923×`** degradation ratio, `0%` failures).

## 5. Stability & Leak Audit

All post-run checks passed with full cluster telemetry: zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources (converging in `2.02 s` after Bundle 1), zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, and `97.79 GiB` remaining stateroot headroom.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.0`** matching `docs/releases/1.3.0.yaml` across all 10 deployed components |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.2`, `containerd://2.1.9`, `ublks_max=65535` |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.0`, `2 vCPU / 2048 MiB / 2 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=2`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=16 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled |
| Harness | `opensandbox-bench` from `main` (`13c6f4cea`), full RBAC (`opensandbox-bench-runner` SA), 2 warmup runs, 10 ms readiness polling |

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
