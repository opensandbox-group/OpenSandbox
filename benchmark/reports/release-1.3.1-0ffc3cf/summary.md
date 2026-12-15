# OpenSandbox `release-1.3.1` Benchmark Report — Firecracker + OverlayBD on Bare-Metal Kubernetes

This report summarizes the 10-suite Firecracker + OverlayBD performance baseline (6 core lifecycle, capacity, isolation, and data-plane suites plus full checkpoint pause/resume, full snapshot, rootfs-only restore, and wake-storm) for OpenSandbox `release-1.3.1` (`0ffc3cf1b`, BOM `32f4a2d71`, `fast-sandbox` `7ae27d705`) on a two-node bare-metal Kubernetes cluster (`2 × 192 vCPU / 742.4 GiB RAM`) using the unified `maxSandboxesPerPod=1000` Fastlet pool configuration. View the [interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.1-0ffc3cf/) or inspect the [raw data](./report.json).

## Executive Summary

- **Fast, 100% reliable burst and sustained lifecycle up to 512 concurrent creates**: At `c=4`, sandbox creation completes in **62.6 ms** P50 (Create API response) and becomes reachable for its first health ping in **75.2 ms** P50. Across concurrency bursts from `c=4` through `c=512`, all **1,536 / 1,536** operations succeeded (`100%`, zero HTTP `429` rejections), peaking at **123.6 RPS** at `c=128`, **111.7 RPS** at `c=256`, and **105.9 RPS** at `c=512` (`3,123.8 ms` Create API P99, `3,421.6 ms` Ready-to-Ping P99). Under sustained `10 RPS` create/delete churn on the same `2 Fastlets × 1,000` pool, all **1,200 / 1,200** operations succeeded (`9.98 RPS`) with **62.4 ms** P50 / **99.5 ms** P99 Create API latency and **73.9 ms** P50 / **112.4 ms** P99 Ready-to-Ping latency using `2.38` avg / `3.26` max host CPU cores.
- **Full 2,000-slot multi-node capacity with fast drain recovery**: In the high-density soak test (`2 Fastlets × 1,000` slots), the cluster scaled cleanly across `0.50x` (**371**), `1.00x` (**742**), `2.00x` (**1,485**), and `2.69x` (**1,993** concurrent live sandboxes, `5,983 / 6,026` overall op success = `99.29%`, `0` admission denials through `2.00x` and `4` at `2.69x`) with **zero OOM kills**, `14.04 MiB/sbx` Firecracker PSS, `141.6 ms` P50 / `483.2 ms` P99 Create API latency, `297.5 ms` P99 exec latency, and **56.8 s** (`2.00x`) / **74.2 s** (`2.69x`) Drain Recovery.
- **100% single-Fastlet density scaling up to 800 live MicroVMs**: On a single Fastlet (`1,000`-slot capacity), every ramp stage from `50` through `800` live MicroVMs completed with `100%` success (**960 / 960**, zero timeouts), finishing the final `+200` batch (`600 → 800`) in **5.33 s** with **4.70 ms** Health Ping P99, **10.10 MiB/sbx** FC PSS, and `92.7 / 63.3 MiB` Fastlet / Proxy RSS.
- **Sub-second checkpoint pause/resume, incremental live snapshots, and ingress wake-storm**: `pause-resume` passed **24 / 24** (`100%`), delivering **110.1–214.5 ms** Pause API ACK and **192.3–210.9 ms** settled same-node Resume Ping across `0–256 MiB` dirty uppers, **686.3 ms** Pause ACK / **244.5 ms** settled Resume Ping on `512 MiB` incompressible disk + `1 GiB` incompressible guest RAM, and **750.6 ms** wall time for 4 concurrent same-node heavy pauses. `full-snapshot` passed **7 / 7** (`100%`) with **73.4–74.9 ms** Published Clone Ping, **163.6–164.3 ms** Immediate Clone Ping, and **729.4 ms** P50 incremental snapshot ACK across Rounds 2–5 (`0.41×` vs. Round 1). `rootfs-only-restore` passed **17 / 17** (`100%`), and `wake-storm` passed **48 / 48** (`100%`, zero wake sheds).
- **Strong guest data-plane throughput and multi-tenant isolation**: Guest 4-sandbox concurrent CPU scaling achieved **0.990×** efficiency (`2,188.6` vs. `2,211.7 events/s`), direct-I/O writable-layer storage reached **862.2k IOPS** (4K random read) and **518.8k IOPS** (4K random write), and co-locating 2 CPU+disk+network aggressors with 18 victims on one Fastlet passed **742 / 742** with **0.978×** victim exec P99 degradation (`0%` failures).

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

Both lifecycle suites ran on the unified two-node pool (`2 Fastlets × 1,000` slots).

### Burst Concurrency (`schedule-burst`)

Every concurrency tier from `c=4` through `c=512` exercises `max(128, c)` requests per tier. All **1,536 / 1,536** requests passed (`100.0%`, zero HTTP `429` rejections), reaching **91.6 RPS** at `c=64`, **123.6 RPS** peak at `c=128`, **111.7 RPS** at `c=256`, and **105.9 RPS** across 512 concurrent creates at `c=512`.

| Concurrency | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 4 | 128 / 0 | 100.0% | 0 | 11.83 | 62.6 / 96.0 / 671.3 | 75.2 / 117.4 / 972.1 |
| 8 | 128 / 0 | 100.0% | 0 | 23.42 | 85.6 / 145.3 / 154.7 | 98.7 / 160.0 / 218.0 |
| 16 | 128 / 0 | 100.0% | 0 | 34.46 | 128.5 / 308.3 / 332.3 | 149.4 / 321.9 / 383.6 |
| 32 | 128 / 0 | 100.0% | 0 | 34.49 | 182.3 / 495.7 / 635.6 | 209.0 / 513.0 / 650.9 |
| 64 | 128 / 0 | 100.0% | 0 | 91.62 | 174.0 / 307.7 / 488.0 | 193.4 / 321.7 / 498.8 |
| 128 | 128 / 0 | 100.0% | 0 | 123.55 | 314.0 / 596.1 / 600.3 | 333.3 / 679.8 / 693.5 |
| 256 | 256 / 0 | 100.0% | 0 | 111.74 | 590.8 / 1482.4 / 1629.0 | 751.5 / 1503.2 / 1673.9 |
| 512 | 512 / 0 | 100.0% | 0 | 105.91 | 1494.1 / 2997.0 / 3123.8 | 1584.6 / 3409.8 / 3421.6 |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds on the same `2 Fastlets × 1,000` pool completed all **1,200 / 1,200** requests without a single error (`9.98 RPS`) while using `2.38` avg / `3.26` max host CPU cores (under `1.7%` of 192 vCPUs).

| OK / Fail | Success % | Achieved RPS | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 62.4 / 86.5 / 99.5 | 73.9 / 98.4 / 112.4 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 1,000` slots), the cluster sustained `0.50x` (`371`), `1.00x` (`742`), `2.00x` (`1,485`), and `2.69x` (**`1,993` active sandboxes**) with **zero OOM kills** across all four tiers (`5,983 / 6,026` ops = `99.29%`; `0` admission denials through `2.00x`, `4` denials at near-full `2.69x` saturation). Firecracker PSS stayed flat at `14.04–14.70 MiB/sbx`, Create API latency averaged `141.6 ms` P50 / `483.2 ms` P99 across all churn/ramp operations, exec P99 stayed at `219.3–297.5 ms`, and Drain Recovery completed in `19.84 s` (`0.50x`), `35.89 s` (`1.00x`), `56.77 s` (`2.00x`), and `74.18 s` (`2.69x`).

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 14.70 | 89.29 | 219.3 | 19.84 |
| `1.00x` | 742 | 0 | 0 | 14.33 | 88.78 | 233.8 | 35.89 |
| `2.00x` | 1485 | 0 | 0 | 14.06 | 88.37 | 221.1 | 56.77 |
| `2.69x` | 1993 | 4 | 0 | 14.04 | 88.32 | 297.5 | 74.18 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`1,000`-slot capacity) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Every step from `50` through `800` passed `100%` (**960 / 960** total ops, **800** concurrent live sandboxes, zero timeouts), completing the full ramp in `71.78 s` with `4.70 ms` Health Ping P99 and `10.10 MiB/sbx` FC PSS at `800` live MicroVMs. Stages with partial placement coverage display `N/A (covered/total)` for host memory and kernel slab deltas per suite reporting rules.

| Target Live | Batch OK / Fail | Step Time (s) | Health Ping P99 (ms) | Host Memory Delta (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Kernel Slab Delta (MiB/sbx) | Fastlet / Proxy RSS (MiB) | Host 1m Load |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.37 | 7.38 | N/A (40/50) | 7.87 | 46.81 | N/A (40/50) | 141.9 / 27.0 | 5.43 |
| 100 | 50 / 0 | 0.56 | 5.01 | N/A (95/100) | 8.73 | 56.25 | N/A (95/100) | 154.4 / 30.7 | 5.16 |
| 150 | 50 / 0 | 0.54 | 3.63 | 15.24 | 9.27 | 64.06 | 1.37 | 142.7 / 32.5 | 4.90 |
| 200 | 50 / 0 | 0.57 | 4.39 | 15.91 | 9.54 | 68.08 | 1.59 | 139.1 / 34.8 | 7.25 |
| 230 | 30 / 0 | 0.44 | 4.16 | 16.70 | 9.98 | 72.64 | 1.69 | 135.1 / 36.5 | 6.83 |
| 400 | 170 / 0 | 1.77 | 3.44 | N/A (324/400) | 9.30 | 65.81 | N/A (324/400) | 121.4 / 44.0 | 6.60 |
| 600 | 200 / 0 | 4.32 | 5.39 | N/A (536/600) | 9.70 | 70.53 | N/A (536/600) | 108.1 / 52.6 | 8.28 |
| 800 | 200 / 0 | 5.33 | 4.70 | N/A (729/800) | 10.10 | 73.66 | N/A (729/800) | 92.7 / 63.3 | 10.41 |

## 4. Pause/Resume, Snapshot & Wake Performance

- **Checkpoint Pause & Resume (`pause-resume`, `24 / 24` PASS, 2 Fastlets)**: Settled same-node warm restores (`warm-settled`) achieved **110.1 / 120.5 / 214.5 ms** Pause API ACK and **210.9 / 207.1 / 192.3 ms** Resume Ping across `0 / 16 / 256 MiB` dirty uppers; cross-node restores achieved **292.5 / 338.2 / 299.7 ms** Resume Ping, and cache-evicted restores achieved **1,059.2–1,143.0 ms** Resume Ping. On the heavy incompressible workload (`512 MiB` dirty upper + `1 GiB` guest RAM), `warm-settled` completed Pause ACK in **686.3 ms** and Resume Ping in **244.5 ms** (with full disk and live-memory continuity verified), while `warm` / `immediate-resume` returned Pause ACK in `649.4–651.8 ms` and resumed in `4.81–4.93 s` while awaiting background pack completion. Four concurrent same-node heavy pauses (`256 MiB` + `1 GiB` incompressible each) completed `4 / 4` in **750.6 ms** wall time (`743.2 ms` P99 Pause ACK), and the 5-round `rapidImmediateLoop` achieved `369.1 ms` Round 1 Pause ACK and **174.2 ms** P50 (`177.0 ms` max) Pause ACK across Rounds 2–5 with `918.6 ms` P50 Resume Ping.
- **Full Snapshot & Clone (`full-snapshot`, `7 / 7` PASS, 2 Fastlets)**: `baseline-0m-0m` completed Snapshot ACK in **561.2 ms** (`163.6 ms` Immediate Clone Ping, **73.4 ms** Published Clone Ping); `incompressible-512m-1g` completed Snapshot ACK in **3,411.3 ms** (`164.3 ms` Immediate Clone Ping, **74.9 ms** Published Clone Ping, and **1,236.7 ms** Cross-Node Clone Ping with disk and live-memory continuity verified). Across 5 consecutive live snapshots (`repeatedSnapshots`, `128 MiB` / `512 MiB` initial + `32 MiB` / `64 MiB` incompressible per round), Rounds 2–5 sustained **729.4 ms** P50 Snapshot ACK (`0.41×` vs. Round 1 `1,794.2 ms`) and **1,718.5 ms** P50 Published time, with Round 5 clone Ping at **315.7 ms**.
- **Rootfs-Only Snapshot & Restore (`rootfs-only-restore`, `17 / 17` PASS, 2 Fastlets)**: 16 MiB dirty-upper snapshot completed in **239.6 ms** with **0 ms** source downtime (`1.33 ms` source ping P99, `938.9 ms` warm / `1,689.8 ms` cold clone Ping); 256 MiB dirty-upper snapshot completed in **802.9 ms** (`381.7 ms` source pause stall, `942.8 ms` warm / `1,725.6 ms` cold clone Ping). Concurrent `c=8` fan-out clones reached **1,042.9 ms** P50 / **1,053.0 ms** P99 Ping, cross-node restore reached **1,804.7 ms** Ping, and resource override (`2 vCPU / 4096 MiB`) verified cleanly at **1,001.0 ms** Ping.
- **Ingress Wake Storm (`wake-storm`, `48 / 48` PASS, 2 Fastlets)**: Auto-pausing a 32-sandbox fleet and waking all 32 sandboxes concurrently completed with **zero wake sheds**, achieving **993.7 ms** P50 / **2,260.2 ms** P99 fan-out wake-to-response latency and **1,251.7 ms** P50 / **1,254.9 ms** P99 latency across a 16-way singleflight burst.

## 5. Data-Plane Performance & Multi-Tenant Isolation

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS, 2 Fastlets)**: Single-sandbox CPU throughput measured `2,211.7 events/s` vs. `2,188.6 events/s` mean across 4 concurrent sandboxes (**`0.990×`** scaling efficiency). Direct-I/O writable-layer storage achieved **862.2k IOPS** (4K random read), **518.8k IOPS** (4K random write), **7,526 MiB/s** (1M sequential cold read), **19,397 MiB/s** (1M sequential hot read), and **912 MiB/s** (1M sequential write). External network throughput was intentionally skipped in this air-gapped cluster profile.
- **Same-node noisy neighbor (`noisy-neighbor`, `742 / 742` PASS, single Fastlet `1,000` slots)**: Co-locating 2 CPU+disk+network aggressors with 18 victim sandboxes on the same Fastlet for 30 s produced no tail degradation — victim exec P99 was `214.1 ms` under stress vs. `218.8 ms` baseline (**`0.978×`** degradation ratio, `0%` failures).

## 6. Stability & Leak Audit

All seven steady-state, lifecycle, capacity, wake, data-plane, and isolation suites (`schedule-burst`, `steady-churn`, `high-density-soak`, `density-ramp`, `wake-storm`, `dataplane-microbench`, and `noisy-neighbor`) passed **8 / 8** leak-audit checks with full cluster telemetry: zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, `100%` admission slot conservation (`2,000 / 2,000` clean slots), and `92.93 GiB` remaining stateroot headroom. The three checkpoint/snapshot suites that execute host cache-directory eviction (`pause-resume`, `full-snapshot`, and `rootfs-only-restore`) passed 7 / 8 checks with zero OOM kills, zero residual CRs, and zero leaked Firecracker processes, leaving `3` orphaned `/dev/ublkb*` devices following `cache evict` resets of `overlaybd-ublkd` daemon state on `fast-sandbox` `7ae27d705`.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.1`** matching `docs/releases/1.3.1.yaml` across all 10 deployed components (`OpenSandbox` `0ffc3cf1b` / BOM `32f4a2d71`, `fast-sandbox` `7ae27d705`) |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.6-aliyun.1`, `containerd://2.1.9`, `ublks_max=65535` |
| Pool sizing | Unified `maxSandboxesPerPod=1000` (`2 Fastlets × 1,000` for lifecycle, soak, snapshot, wake, and data-plane suites; `1 Fastlet × 1,000` for single-node density and isolation suites) |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.1`, `2 vCPU / 2048 MiB / 20 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=20`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=64 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled, OTel tracing disabled |
| Harness | `opensandbox-bench` from `release-1.3.1` (`0ffc3cf1b`), full RBAC (`opensandbox-bench-runner` SA), 2 warmup runs, 10 ms readiness polling |

<details>
<summary>Deployed <code>release-1.3.1</code> component image digests (10 components)</summary>

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `docker.io/opensandbox/server:release-1.3.1` | `sha256:2e529fbadc4ac4758303a08020bb4661b98f2d594b758fa895d30d7b2aaa2985` |
| `opensandbox-controller-manager` | `docker.io/opensandbox/controller:release-1.3.1` | `sha256:fd5d485a4c3e409f72971812f4c3634a8b266acc4c26ce6537baa39bc3cc9b18` |
| `opensandbox-ingress-gateway` | `docker.io/opensandbox/ingress:release-1.3.1` | `sha256:5a1d5b02845ff9624fa4d7670fbaa37db8833c05a3cbbbdceb37d9f2e8d799b3` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.1` | `sha256:1913bf1edff7334b24253d3ca5a4eeb69ee85d684cc3d65e4491eb0ae24747a1` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.1` | `sha256:0ba1125270b04662ee785e733fe966073567e2d2f2f379c396565d16463df118` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.1` | `sha256:844caf7a0ebf9a6f493cd73137cc32aebfb7fdac3c44169928ffcf5c2d41ebcc` |
| `fsb-fastlet` | `docker.io/opensandbox/fsb-fastlet:release-1.3.1` | `sha256:9b1f6036d37515b73ea74095e649e663465ae76ff2e6956bbb6332ded340bcd4` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.1` | `sha256:adb7baa9d06f173ab6f5db99a1d6a58ecb6ea149bdc96442e7e89fd666b6d6e0` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.1` | `sha256:848590c0e39639f6054337834b200bbc610e3cb3a0769bad5faf978b2956c9dd` |
| `execd` | `docker.io/opensandbox/execd:release-1.3.1` | `sha256:773e18fdef801f446f084bda3ed38271731e79549abf27e505a3e8cc8915cda8` (built into OverlayBD `Full` template via `fsb-sandboxtemplate-builder@sha256:fde00be3f97fc39d96f5904cb7a1be89aa6889fec0bdfa4c006cc90726c3aba2`) |

</details>
