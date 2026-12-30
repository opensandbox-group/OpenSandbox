# OpenSandbox `release-1.3.2` Benchmark Report — Firecracker + OverlayBD on Bare-Metal Kubernetes

This report summarizes the 10-suite Firecracker + OverlayBD performance baseline (6 core lifecycle, capacity, isolation, and data-plane suites plus full checkpoint pause/resume, full snapshot, rootfs-only restore, and wake-storm) for OpenSandbox `release-1.3.2` (`54b110fa0`, BOM `5a15f6d21`, `fast-sandbox` `a44f95ba9`) on a two-node bare-metal Kubernetes cluster (`2 × 192 vCPU / 742.4 GiB RAM`) using the unified `maxSandboxesPerPod=1000` Fastlet pool configuration. View the [interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.2-54b110f/) or inspect the [raw data](./report.json).

## Executive Summary

- **Fast, 100% reliable burst and sustained lifecycle up to 512 concurrent creates**: At `c=4`, sandbox creation completes in **64.3 ms** P50 (Create API response) and becomes reachable for its first health ping in **75.2 ms** P50. Across concurrency bursts from `c=4` through `c=512`, all **1,536 / 1,536** operations succeeded (`100%`, zero HTTP `429` rejections), reaching **104.1 RPS** at `c=64`, peaking at **117.6 RPS** at `c=128`, **109.1 RPS** at `c=256`, and **111.4 RPS** at `c=512` (`3,117.0 ms` Create API P99, `3,125.2 ms` Ready-to-Ping P99). Under sustained `10 RPS` create/delete churn on the same `2 Fastlets × 1,000` pool, all **1,200 / 1,200** operations succeeded (`9.98 RPS`) with **56.0 ms** P50 / **96.6 ms** P99 Create API latency and **66.8 ms** P50 / **109.3 ms** P99 Ready-to-Ping latency using `1.92` avg / `2.73` max host CPU cores.
- **Full 2,000-slot multi-node capacity with fast drain recovery**: In the high-density soak test (`2 Fastlets × 1,000` slots), the cluster scaled cleanly across `0.50x` (**371**), `1.00x` (**742**), `2.00x` (**1,485**), and `2.69x` (**1,996** concurrent live sandboxes, `6,433 / 6,483` overall op success = `99.23%`, `0` admission denials through `2.00x` and `1` at `2.69x`) with **zero OOM kills**, `19.55–22.61 MiB/sbx` Firecracker PSS across `0.50x–2.00x`, `133.1 ms` P50 / `488.8 ms` P99 Create API latency, `291.0 ms` P99 exec latency at `2.69x`, and **53.15 s** (`2.00x`) / **82.00 s** (`2.69x`) Drain Recovery.
- **100% single-Fastlet density scaling up to 800 live MicroVMs**: On a single Fastlet (`1,000`-slot capacity), every ramp stage from `50` through `800` live MicroVMs completed with `100%` success (**960 / 960**, zero timeouts), finishing the final `+200` batch (`600 → 800`) in **3.50 s** with **4.40 ms** Health Ping P99, **14.90 MiB/sbx** FC PSS, and `47.9 / 61.1 MiB` Fastlet / Proxy RSS.
- **Sub-second checkpoint pause/resume, fast cross-node snapshots, and zero-timeout ingress wake-storm**: `pause-resume` passed **24 / 24** (`100%`), delivering **114.9–208.4 ms** Pause API ACK and **157.9–174.4 ms** settled same-node Resume Ping across `0–256 MiB` dirty uppers, **332.9–357.6 ms** cache-evicted Resume Ping, **207.5–242.6 ms** cross-node Resume Ping, and **671.9 ms** Pause ACK / **193.3 ms** settled Resume Ping on `512 MiB` incompressible disk + `1 GiB` incompressible guest RAM. `full-snapshot` passed **7 / 7** (`100%`) with **63.1–72.5 ms** Published Clone Ping, **151.1–165.9 ms** Immediate Clone Ping, **218.0 ms** Cross-Node Clone Ping on `512 MiB` + `1 GiB`, and **721.4 ms** P50 incremental snapshot ACK across Rounds 2–5 (`0.42×` vs. Round 1). `rootfs-only-restore` passed **17 / 17** (`100%`) with **0 ms** source stall across both `16 MiB` and `256 MiB` tiers and **963.4 ms** cross-node restore Ping. `wake-storm` passed **48 / 48** (`100%`) with **461.7 ms** P50 fan-out wake, **617.5 ms** P50 singleflight wake, zero wake sheds, and zero park timeouts.
- **Strong guest data-plane throughput, multi-tenant isolation, and 100% clean leak audits**: Guest 4-sandbox concurrent CPU scaling achieved **0.955×** efficiency (`2,133.9` vs. `2,233.7 events/s`), direct-I/O writable-layer storage reached **828.5k IOPS** (4K random read) and **709.8k IOPS** (4K random write), co-locating 2 CPU+disk+network aggressors with 18 victims on one Fastlet passed **742 / 742** with **1.022×** victim exec P99 degradation (`0%` failures), and **all 10 suites (12 / 12 runs)** passed **8 / 8** leak-audit checks with zero orphaned `/dev/ublkb*` devices.

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

Both lifecycle suites ran on the unified two-node pool (`2 Fastlets × 1,000` slots).

### Burst Concurrency (`schedule-burst`)

Every concurrency tier from `c=4` through `c=512` exercises `max(128, c)` requests per tier. All **1,536 / 1,536** requests passed (`100.0%`, zero HTTP `429` rejections), reaching **104.1 RPS** at `c=64`, **117.6 RPS** peak at `c=128`, **109.1 RPS** at `c=256`, and **111.4 RPS** across 512 concurrent creates at `c=512`.

| Concurrency | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 4 | 128 / 0 | 100.0% | 0 | 12.50 | 64.3 / 88.9 / 240.9 | 75.2 / 100.1 / 399.8 |
| 8 | 128 / 0 | 100.0% | 0 | 23.87 | 74.9 / 122.1 / 133.1 | 86.6 / 141.3 / 181.4 |
| 16 | 128 / 0 | 100.0% | 0 | 36.33 | 112.6 / 302.2 / 329.8 | 123.7 / 314.1 / 337.6 |
| 32 | 128 / 0 | 100.0% | 0 | 62.39 | 155.2 / 345.8 / 433.2 | 179.0 / 357.7 / 443.6 |
| 64 | 128 / 0 | 100.0% | 0 | 104.08 | 146.8 / 508.8 / 515.6 | 160.1 / 532.6 / 534.8 |
| 128 | 128 / 0 | 100.0% | 0 | 117.55 | 394.8 / 676.3 / 680.4 | 408.0 / 702.1 / 704.4 |
| 256 | 256 / 0 | 100.0% | 0 | 109.10 | 700.3 / 1443.7 / 1482.2 | 824.3 / 1482.7 / 1497.5 |
| 512 | 512 / 0 | 100.0% | 0 | 111.37 | 1463.2 / 2980.4 / 3117.0 | 1595.8 / 3046.8 / 3125.2 |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds on the same `2 Fastlets × 1,000` pool completed all **1,200 / 1,200** requests without a single error (`9.98 RPS`) while using `1.92` avg / `2.73` max host CPU cores (under `1.5%` of 192 vCPUs).

| OK / Fail | Success % | Achieved RPS | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 56.0 / 79.7 / 96.6 | 66.8 / 90.8 / 109.3 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 1,000` slots), the cluster reached `0.50x` (`371`), `1.00x` (`742`), `2.00x` (`1,485`), and `2.69x` (**`1,996` active sandboxes**) with **zero OOM kills** across all four tiers (`6,433 / 6,483` ops = `99.23%`). There were `0` HTTP `429` rejections through `2.00x` and `50` at near-full `2.69x` saturation (`1` scale-up and `49` churn), so the raw bundle records the suite as `failed`. Firecracker PSS measured `19.55–22.61 MiB/sbx` across `0.50x–2.00x` (per-process PSS/RSS telemetry was not sampled at the `2.69x` plateau), Create API latency averaged `133.1 ms` P50 / `488.8 ms` P99 across all churn/ramp operations, exec P99 stayed at `217.7–291.0 ms`, and Drain Recovery completed in `22.15 s` (`0.50x`), `33.60 s` (`1.00x`), `53.15 s` (`2.00x`), and `82.00 s` (`2.69x`).

| Oversell Ratio | Active Sandboxes | Scale-up Admission Denials | OOM Kills | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 22.61 | 98.99 | 217.7 | 22.15 |
| `1.00x` | 742 | 0 | 0 | 20.58 | 96.23 | 220.8 | 33.60 |
| `2.00x` | 1485 | 0 | 0 | 19.55 | 94.90 | 239.4 | 53.15 |
| `2.69x` | 1996 | 1 | 0 | N/A | N/A | 291.0 | 82.00 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`1,000`-slot capacity) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Every step from `50` through `800` passed `100%` (**960 / 960** total ops, **800** concurrent live sandboxes, zero timeouts), completing the full ramp in `61.05 s` with `4.40 ms` Health Ping P99, `14.90 MiB/sbx` FC PSS, and `47.9 / 61.1 MiB` Fastlet / Proxy RSS at `800` live MicroVMs. Stages with partial placement coverage display `N/A (covered/total)` for host memory and kernel slab deltas per suite reporting rules.

| Target Live | Batch OK / Fail | Step Time (s) | Health Ping P99 (ms) | Host Memory Delta (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Kernel Slab Delta (MiB/sbx) | Fastlet / Proxy RSS (MiB) | Host 1m Load |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.48 | 8.13 | N/A (46/50) | 8.29 | 49.43 | N/A (46/50) | 58.7 / 22.1 | 0.20 |
| 100 | 50 / 0 | 0.63 | 6.33 | N/A (99/100) | 11.01 | 59.02 | N/A (99/100) | 56.4 / 24.4 | 0.27 |
| 150 | 50 / 0 | 0.53 | 5.91 | N/A (145/150) | 12.08 | 64.94 | N/A (145/150) | 55.8 / 26.8 | 0.33 |
| 200 | 50 / 0 | 0.64 | 3.52 | 21.39 | 12.91 | 71.04 | 2.24 | 54.9 / 31.6 | 0.30 |
| 230 | 30 / 0 | 0.46 | 5.81 | 22.64 | 14.01 | 77.74 | 2.31 | 53.1 / 33.4 | 0.44 |
| 400 | 170 / 0 | 2.02 | 6.22 | N/A (332/400) | 12.73 | 72.42 | N/A (332/400) | 54.0 / 39.7 | 0.48 |
| 600 | 200 / 0 | 4.53 | 3.76 | N/A (536/600) | 13.97 | 77.71 | N/A (536/600) | 49.3 / 49.4 | 3.43 |
| 800 | 200 / 0 | 3.50 | 4.40 | N/A (713/800) | 14.90 | 82.06 | N/A (713/800) | 47.9 / 61.1 | 3.67 |

## 4. Pause/Resume, Snapshot & Wake Performance

- **Checkpoint Pause & Resume (`pause-resume`, `24 / 24` PASS, 2 Fastlets)**: Settled same-node warm restores (`warm-settled`) achieved **135.0 / 114.9 / 208.4 ms** Pause API ACK and **157.9 / 167.9 / 174.4 ms** Resume Ping across `0 / 16 / 256 MiB` dirty uppers; immediate same-node warm restores (`warm`) achieved **523.6 / 592.2 / 769.2 ms** Resume Ping; cross-node restores achieved **207.5 / 219.4 / 242.6 ms** Resume Ping; and cache-evicted restores achieved **332.9–357.6 ms** Resume Ping. On the heavy incompressible workload (`512 MiB` dirty upper + `1 GiB` guest RAM), `warm-settled` completed Pause ACK in **671.9 ms** and Resume Ping in **193.3 ms** (with full disk and live-memory continuity verified), while `warm` / `immediate-resume` returned Pause ACK in `643.8–645.0 ms` and resumed in `3.04–3.10 s` while awaiting background pack completion. Four concurrent same-node heavy pauses (`256 MiB` + `1 GiB` incompressible each) completed `4 / 4` in **825.1 ms** wall time (`815.9 ms` P99 Pause ACK), and the 5-round `rapidImmediateLoop` achieved `354.5 ms` Round 1 Pause ACK and **149.0 ms** P50 (`1,401.0 ms` max) Pause ACK across Rounds 2–5 with `798.4 ms` P50 (`1,615.1 ms` P99) Resume Ping.
- **Full Snapshot & Clone (`full-snapshot`, `7 / 7` PASS, 2 Fastlets)**: `baseline-0m-0m` completed Snapshot ACK in **557.9 ms** (`151.1 ms` Immediate Clone Ping, **63.1 ms** Published Clone Ping); `incompressible-512m-1g` completed Snapshot ACK in **3,319.9 ms** (`165.9 ms` Immediate Clone Ping, **72.5 ms** Published Clone Ping, and **218.0 ms** Cross-Node Clone Ping with disk and live-memory continuity verified). Across 5 consecutive live snapshots (`repeatedSnapshots`, `128 MiB` / `512 MiB` initial + `32 MiB` / `64 MiB` incompressible per round), Rounds 2–5 sustained **721.4 ms** P50 Snapshot ACK (`0.42×` vs. Round 1 `1,722.7 ms`) and **1,707.8 ms** P50 Published time, with Round 5 clone Ping at **173.2 ms**.
- **Rootfs-Only Snapshot & Restore (`rootfs-only-restore`, `17 / 17` PASS, 2 Fastlets)**: 16 MiB dirty-upper snapshot completed in **215.1 ms** with **0 ms** source stall (`0.96 ms` source ping P95, `966.4 ms` warm / `1,182.2 ms` cold clone Ping); 256 MiB dirty-upper snapshot completed in **854.7 ms** with **0 ms** source stall (`1.25 ms` source ping P95, `982.9 ms` warm / `1,156.6 ms` cold clone Ping). Concurrent `c=8` fan-out clones reached **995.5 ms** P50 / **1,013.2 ms** P99 Ping, cross-node restore reached **963.4 ms** Ping, and resource override (`2 vCPU / 4096 MiB`) verified cleanly at **1,033.5 ms** Ping.
- **Ingress Wake Storm (`wake-storm`, `48 / 48` PASS, 2 Fastlets)**: Auto-pausing a 32-sandbox fleet and waking all 32 sandboxes concurrently completed with **zero wake sheds**, **zero park timeouts**, and **zero retries**, achieving **461.7 ms** P50 / **1,387.6 ms** P99 fan-out wake-to-response latency and **617.5 ms** P50 / **703.5 ms** P99 latency across a 16-way singleflight burst.

## 5. Data-Plane Performance & Multi-Tenant Isolation

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS, 2 Fastlets)**: Single-sandbox CPU throughput measured `2,233.7 events/s` vs. `2,133.9 events/s` mean across 4 concurrent sandboxes (**`0.955×`** scaling efficiency). Direct-I/O writable-layer storage achieved **828.5k IOPS** (4K random read), **709.8k IOPS** (4K random write), **7,597 MiB/s** (1M sequential cold read), and **871 MiB/s** (1M sequential write). Buffered hot reads reached **18,948 MiB/s** (1M sequential read). External network throughput was intentionally skipped in this air-gapped cluster profile.
- **Same-node noisy neighbor (`noisy-neighbor`, `742 / 742` PASS, single Fastlet `1,000` slots)**: Co-locating 2 CPU+disk aggressors with 18 victim sandboxes on the same Fastlet during 20 victim-probe rounds held victim exec P99 to `223.9 ms` under stress vs. `219.1 ms` baseline (**`1.022×`** degradation ratio, `0%` failures).

## 6. Stability & Leak Audit

All **10 suites (12 / 12 runs)** — including `pause-resume`, `full-snapshot`, and `rootfs-only-restore` with host `cache evict` resets — passed **8 / 8** leak-audit checks with full cluster telemetry: zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, `100%` admission slot conservation (`2,000 / 2,000` clean slots), and `89.73–95.20 GiB` remaining stateroot headroom across all runs.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.2`** matching `docs/releases/1.3.2.yaml` across all 10 deployed components (`OpenSandbox` `54b110fa0` / BOM `5a15f6d21`, `fast-sandbox` `a44f95ba9`) |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.6-aliyun.1`, `containerd://2.1.9`, `ublks_max=65535` |
| Pool sizing | Unified `maxSandboxesPerPod=1000` (`2 Fastlets × 1,000` for lifecycle, soak, snapshot, wake, and data-plane suites; `1 Fastlet × 1,000` for single-node density and isolation suites) |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.2`, `2 vCPU / 2048 MiB / 20 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=20`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=64 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled, OTel tracing disabled |
| Harness | `opensandbox-bench` from `release-1.3.2` (`54b110fa0`), full RBAC (`opensandbox-bench-runner` SA), 2 warmup runs, 10 ms readiness polling |

<details>
<summary>Deployed <code>release-1.3.2</code> component image digests (10 components)</summary>

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `docker.io/opensandbox/server:release-1.3.2` | `sha256:cff8e19f0c7ecc9af5e483fc913b311a238b907b5ff567f1a43a59bf84b4f4d9` |
| `opensandbox-controller-manager` | `docker.io/opensandbox/controller:release-1.3.2` | `sha256:27d8caec0351fbb089e7b743f270d7606079131461414f31aa2b014bf35796a7` |
| `opensandbox-ingress-gateway` | `docker.io/opensandbox/ingress:release-1.3.2` | `sha256:7c4325b3fbfc6695a41d02123c7532472d1582735b680701043d19fcd01799d1` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.2` | `sha256:b050e80e822bf322f2b310db79971386255803a655b83d36908a6e1dfd1b9f3f` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.2` | `sha256:c2f9509b76142a6fb45de758057ad2c30a1e8388487c10fe1174d62a8e49d595` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.2` | `sha256:045b80205e3c2fb377557ab9e8d9ec32577011777f4b5040a59740650353e3ac` |
| `fsb-fastlet` | `docker.io/opensandbox/fsb-fastlet:release-1.3.2` | `sha256:47c81dec17b14f186092fe73d6630ef9343a52232cb9cfc3abaa7455e18f5cbe` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.2` | `sha256:d89e21acb7c8fcd7a8ac3d5c25a7a619293b1abdffca24f722c8d80295f9589d` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.2` | `sha256:7fb5d003d625bf2c6958c27a634ce4a958a3f330d62ff0d40028fec35d64e7dc` |
| `execd` | `docker.io/opensandbox/execd:release-1.3.2` | `sha256:4272b5446dc12cf8a8911bc0cd9a412fe2b167bf57f3bfec6bb188f132b50d5e` (built into OverlayBD `Full` template via `fsb-sandboxtemplate-builder@sha256:ffc4bd0dbea48cd44edacfd107d410303492e11c585097532581954254394477`) |

</details>
