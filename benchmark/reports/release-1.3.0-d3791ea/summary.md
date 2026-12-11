# OpenSandbox `release-1.3.0` Benchmark Report — Firecracker + OverlayBD on Bare-Metal Kubernetes

This report summarizes the 6-suite Firecracker + OverlayBD performance baseline for OpenSandbox `release-1.3.0` (`d3791ea15`) on a two-node bare-metal Kubernetes cluster (`2 × 192 vCPU / 742.4 GiB RAM`) using the unified `maxSandboxesPerPod=1000` Fastlet pool configuration. View the [interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.0-d3791ea/) or inspect the [raw data](./report.json).

## Executive Summary

- **Fast, predictable startup up to 512 concurrent creates**: At `c=4`, sandbox creation completes in **65.8 ms** P50 (Create API response) and becomes reachable for its first health ping in **78.1 ms** P50. Across isolated concurrency bursts from `c=4` through `c=512`, all **1,536 / 1,536** operations succeeded (`100%`, zero HTTP `429` errors), peaking at **131.2 RPS** at `c=128` and sustaining **102.7 RPS** at `c=512`. Under sustained `10 RPS` create/delete churn on the same `2 Fastlets × 1,000` pool, all **1,200 / 1,200** operations succeeded (`9.98 RPS`) with **63.4 ms** P50 / **116.0 ms** P99 Create API latency and zero errors.
- **Full 2,000-slot multi-node capacity**: In the high-density soak test (`2 Fastlets × 1,000` slots), the cluster scaled cleanly across `0.50x` (**371**), `1.00x` (**742**), `2.00x` (**1,485**), and `2.69x` (**1,994** concurrent live sandboxes, `99.92%` overall op success across `4,931` ops) with **zero OOM kills**, `10.57 MiB/sbx` Firecracker PSS, and `285.4 ms` P99 exec latency at near-full 2,000-slot saturation.
- **Low per-sandbox memory overhead**: Each 2 GiB Firecracker MicroVM consumes **~10 MiB** of Firecracker PSS (**~17.5 MiB** net host memory delta) at scale, with clean `fastlet` / `fastlet-proxy` memory separation and steady sub-13 ms health-ping P99 near 800 live sandboxes on a single Fastlet.
- **Clean resource reclamation**: Post-run leak audits passed with zero host or cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `ublk` devices, and `97.79 GiB` remaining stateroot headroom.
- **Single-Fastlet density boundary**: Steps `50` through `600` completed with `100%` success (`600 / 600`); rapid single-Fastlet scale-up to `800` reached **778** concurrent live sandboxes (`178 / 200`, `22` create timeouts, `100.1 s` step duration).

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

Both lifecycle suites ran on the unified two-node pool (`2 Fastlets × 1,000` slots).

### Burst Concurrency (`schedule-burst`)

Every concurrency tier from `c=4` through `c=512` runs in clean isolation after full Sandbox drain and slot replenishment, exercising at least `max(128, c)` requests per tier. All **1,536 / 1,536** requests passed (`100.0%`, zero HTTP `429` rejections), reaching **96.5 RPS** at `c=64`, **131.2 RPS** peak at `c=128`, and **102.7 RPS** across 512 concurrent creates at `c=512`.

| Concurrency | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 4 | 128 / 0 | 100.0% | 0 | 12.33 | 65.8 / 119.5 / 174.5 | 78.1 / 130.4 / 184.6 |
| 8 | 128 / 0 | 100.0% | 0 | 21.57 | 96.6 / 210.4 / 474.6 | 107.4 / 281.1 / 486.3 |
| 16 | 128 / 0 | 100.0% | 0 | 32.67 | 140.3 / 731.4 / 908.8 | 158.5 / 738.2 / 920.5 |
| 32 | 128 / 0 | 100.0% | 0 | 54.07 | 184.7 / 355.7 / 461.3 | 230.0 / 375.2 / 493.5 |
| 64 | 128 / 0 | 100.0% | 0 | 96.54 | 196.5 / 269.6 / 292.1 | 216.8 / 282.4 / 302.3 |
| 128 | 128 / 0 | 100.0% | 0 | 131.19 | 370.0 / 662.7 / 668.7 | 407.7 / 726.1 / 729.3 |
| 256 | 256 / 0 | 100.0% | 0 | 88.81 | 797.0 / 1770.5 / 1808.5 | 954.1 / 1782.8 / 1822.6 |
| 512 | 512 / 0 | 100.0% | 0 | 102.71 | 1391.9 / 4587.7 / 4667.8 | 1457.8 / 4598.4 / 4675.5 |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds on the same `2 Fastlets × 1,000` pool completed all **1,200 / 1,200** requests without a single error while using only `1.96` avg / `2.47` max host CPU cores (under `1.3%` of 192 vCPUs).

| OK / Fail | Success % | Achieved RPS | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 63.4 / 94.5 / 116.0 | 74.0 / 105.0 / 126.6 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 1,000` slots), the cluster sustained `0.50x` (`371`), `1.00x` (`742`), `2.00x` (`1,485`), and `2.69x` (**`1,994` active sandboxes**) with **zero OOM kills** across all 4 tiers (`4,927 / 4,931` ops = `99.92%`; `0` admission denials through `2.00x`, `1` denial at `2.69x`). Firecracker PSS stayed flat at `9.96–10.57 MiB/sbx`, and exec P99 scaled smoothly from `221.1 ms` (`1.00x`) to `285.4 ms` at `1,994` live sandboxes.

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 10.23 | 74.36 | 221.5 | 16.91 |
| `1.00x` | 742 | 0 | 0 | 9.96 | 74.52 | 221.1 | 29.87 |
| `2.00x` | 1485 | 0 | 0 | 10.04 | 75.16 | 254.0 | 130.96 |
| `2.69x` | 1994 | 1 | 0 | 10.57 | 75.84 | 285.4 | 248.16 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`1,000`-slot capacity) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Steps `50` through `600` passed `100%` (`600 / 600`), and step `800` reached **778** concurrent live sandboxes (`178 / 200` created, `22` create timeouts; all `20 / 20` sampled health-ping probes remained healthy at `12.81 ms` P99). Per-sandbox overhead stabilized at **10.29 MiB** Firecracker PSS and **17.51 MiB** net host memory delta.

| Target Live | Batch OK / Fail | Step Time (s) | Health Ping P99 (ms) | Host Memory Delta (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Kernel Slab Delta (MiB/sbx) | Fastlet / Proxy RSS (MiB) | Host 1m Load |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.62 | 6.14 | 11.60 | 7.73 | 41.70 | 0.00 | 62.6 / 23.3 | 6.88 |
| 100 | 50 / 0 | 0.84 | 5.01 | 13.16 | 8.57 | 53.06 | 0.96 | 61.5 / 24.2 | 6.33 |
| 150 | 50 / 0 | 0.99 | 5.57 | 13.97 | 9.07 | 61.14 | 1.28 | 69.7 / 27.4 | 5.35 |
| 200 | 50 / 0 | 1.22 | 4.79 | 14.50 | 9.26 | 64.32 | 1.46 | 66.0 / 30.5 | 5.16 |
| 230 | 30 / 0 | 1.05 | 4.24 | 15.06 | 9.63 | 68.68 | 1.52 | 64.8 / 32.9 | 4.91 |
| 400 | 170 / 0 | 9.28 | 4.50 | 15.21 | 9.58 | 69.16 | 1.81 | 69.4 / 39.3 | 4.34 |
| 600 | 200 / 0 | 29.20 | 8.65 | 16.15 | 9.91 | 73.55 | 1.88 | 72.0 / 50.1 | 6.79 |
| 800 | 178 / 22 | 100.05 | 12.81 | 17.51 | 10.29 | 74.72 | 2.02 | 73.9 / 36.8 | 4.56 |

## 4. Data-Plane Performance & Multi-Tenant Isolation

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS, single Fastlet `1,000` slots)**: Single-sandbox CPU throughput measured `2,294.1 events/s` vs. `2,091.7 events/s` mean across 4 concurrent sandboxes (`0.912×` scaling efficiency). Direct-I/O writable-layer storage achieved **843.1k IOPS** (4K random read), **703.3k IOPS** (4K random write), **7,498 MiB/s** (1M sequential cold read), **19,637 MiB/s** (1M sequential hot read), and **918 MiB/s** (1M sequential write). External network throughput was intentionally skipped in this air-gapped cluster profile.
- **Same-node noisy neighbor (`noisy-neighbor`, `191 / 191` PASS, single Fastlet `1,000` slots)**: Co-locating 1 CPU+disk aggressor with 9 victim sandboxes on the same Fastlet produced no tail degradation — victim exec P99 was `210.2 ms` under stress vs. `219.3 ms` baseline (**`0.958×`** degradation ratio, `0%` failures).

## 5. Stability & Leak Audit

Post-run leak audits passed with full cluster telemetry: zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, and `97.79 GiB` remaining stateroot headroom.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.0`** matching `docs/releases/1.3.0.yaml` across all 10 deployed components |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.2`, `containerd://2.1.9`, `ublks_max=65535` |
| Pool sizing | Unified `maxSandboxesPerPod=1000` (`2 Fastlets × 1,000` for lifecycle and soak suites; `1 Fastlet × 1,000` for single-node density and isolation suites) |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.0`, `2 vCPU / 2048 MiB / 2 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=2`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=16 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled |
| Harness | `opensandbox-bench` from `main` (`13c6f4cea`), full RBAC (`opensandbox-bench-runner` SA), 2 warmup runs, 10 ms readiness polling |

<details>
<summary>Deployed <code>release-1.3.0</code> component image digests (10 components)</summary>

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `docker.io/opensandbox/server:release-1.3.0` | `sha256:7b7b314cc7e5e9c04f315d7b159ea2fd23cf473b09e9a50079991062a422c160` |
| `opensandbox-controller-manager` | `docker.io/opensandbox/controller:release-1.3.0` | `sha256:753d4a56ea4efe632dcbcc0efc27658ec351014b852a797b16e1e653dd9f9048` |
| `opensandbox-ingress-gateway` | `docker.io/opensandbox/ingress:release-1.3.0` | `sha256:0a141106c6b2e47b264d96ff5dd93a9a6bd4a1867f21e92a896e16d235ecb98a` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.0` | `sha256:a870807612f7426bb79e37ad7c1f00340abc6c06513d35eda77011270e070c4d` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.0` | `sha256:85e5b563c1b581bdb42e81d0bb29b322e11f0fd94b2f030604d50eb558f20553` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.0` | `sha256:90b4e334486500aaae58557b4504d234ee07980a2cc040bead7e6a1d96104c7f` |
| `fsb-fastlet` | `docker.io/opensandbox/fsb-fastlet:release-1.3.0` | `sha256:4c321df035488ba934abbd9ec4dfb1b419cf6023d8cb5c451596daba79701508` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.0` | `sha256:ec04d172fd99a9a9ceec47d782d5092f7090f7dfda3c6004acfe802c6cadfe48` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.0` | `sha256:754647d1dd87a177b53e724bfab15ca1d631251489b44283f3296e5423bcb67d` |
| `execd` | `docker.io/opensandbox/execd:release-1.3.0` | Built into OverlayBD `Full` template |

</details>
