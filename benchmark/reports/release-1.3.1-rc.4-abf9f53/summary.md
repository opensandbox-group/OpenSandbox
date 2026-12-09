# OpenSandbox `release-1.3.1-rc.4` Benchmark Report — Firecracker + OverlayBD on Bare-Metal Kubernetes

This report summarizes the 9-suite Firecracker + OverlayBD performance baseline (6 core lifecycle/capacity/isolation/data-plane suites plus full checkpoint pause/resume, full snapshot, and rootfs-only restore) for OpenSandbox `release-1.3.1-rc.4` (`abf9f5393`, `fast-sandbox` `7ae27d705`) on a two-node bare-metal Kubernetes cluster (`2 × 192 vCPU / 742.4 GiB RAM`) using the unified `maxSandboxesPerPod=1000` Fastlet pool configuration. View the [interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.1-rc.4-abf9f53/) or inspect the [raw data](./report.json).

## Executive Summary

- **100% burst and sustained lifecycle reliability up to 512 concurrent creates**: At `c=4`, sandbox creation completes in **77.1 ms** P50 (Create API response) and becomes reachable for its first health ping in **90.0 ms** P50. Across isolated concurrency bursts from `c=4` through `c=512`, all **1,536 / 1,536** operations succeeded (`100%`, zero HTTP `429` errors), peaking at **121.5 RPS** at `c=128`, **107.6 RPS** at `c=256`, and **97.2 RPS** at `c=512`. Under sustained `10 RPS` create/delete churn on the same `2 Fastlets × 1,000` pool, all **1,200 / 1,200** operations succeeded (`9.98 RPS`) with **68.1 ms** P50 / **120.3 ms** P99 Create API latency and **78.7 ms** P50 / **131.3 ms** P99 Ready-to-Ping latency.
- **Full 2,000-slot multi-node capacity with zero admission denials**: In the high-density soak test (`2 Fastlets × 1,000` slots), the cluster scaled cleanly across `0.50x` (**371**), `1.00x` (**742**), `2.00x` (**1,485**), and `2.69x` (**1,995** concurrent live sandboxes, **zero admission denials** across all four tiers) with **zero OOM kills**, `16.37 MiB/sbx` Firecracker PSS, and **247.9 ms** P99 exec latency at near-full 2,000-slot saturation.
- **Sub-second checkpoint pause/resume and incremental live snapshots**: With provisional checkpoint packing and async paused runtime teardown, `pause-resume` passed **24 / 24** (`100%`), delivering **121.6–202.0 ms** Pause API ACK and **236.5–242.9 ms** settled same-node Resume Ping across `0–256 MiB` dirty uppers, **656.3 ms** Pause ACK / **264.5 ms** settled Resume Ping on `512 MiB` incompressible disk + `1 GiB` incompressible guest RAM, and **852.7 ms** wall time for 4 concurrent same-node heavy pauses. `full-snapshot` passed **7 / 7** (`100%`), delivering **75.8–78.5 ms** Published Clone Ping, **144.0–184.3 ms** Immediate Clone Ping, **240.1 ms** Cross-Node Clone Ping (`512 MiB` + `1 GiB` incompressible), and **709.3 ms** P50 incremental snapshot ACK across 5 repeated live snapshots (`0.41×` vs. Round 1). `rootfs-only-restore` passed **17 / 17** (`100%`) with zero source downtime (`0 ms`).
- **Low per-sandbox memory overhead and tight multi-tenant isolation**: On a single Fastlet (`1,000`-slot capacity), steps `50` through `600` completed `100%` (`600 / 600`, `5.20 ms` Health Ping P99, `10.99 MiB` FC PSS, `37.1 MiB` Fastlet RSS) and step `800` reached **739** concurrent live sandboxes (`11.63 ms` Health Ping P99). Co-locating 2 CPU+disk aggressors with 18 victim sandboxes on one Fastlet passed **742 / 742** with **0.996×** victim exec P99 degradation (`0%` failures), and `O_DIRECT` writable-layer storage reached **862.0k IOPS** (4K random read) and **516.9k IOPS** (4K random write).
- **Clean resource reclamation**: Final post-run leak audit passed all 8/8 checks with zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, and `94.02 GiB` remaining stateroot headroom.

## 1. Lifecycle Performance (`schedule-burst` & `steady-churn`)

Both lifecycle suites ran on the unified two-node pool (`2 Fastlets × 1,000` slots).

### Burst Concurrency (`schedule-burst`)

Every concurrency tier from `c=4` through `c=512` runs in clean isolation after full Sandbox drain and slot replenishment, exercising at least `max(128, c)` requests per tier. All **1,536 / 1,536** requests passed (`100.0%`, zero HTTP `429` rejections), reaching **89.7 RPS** at `c=64`, **121.5 RPS** peak at `c=128`, **107.6 RPS** at `c=256`, and **97.2 RPS** across 512 concurrent creates at `c=512`.

| Concurrency | OK / Fail | Success % | HTTP 429 | Throughput (RPS) | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|
| 4 | 128 / 0 | 100.0% | 0 | 12.07 | 77.1 / 133.2 / 202.8 | 90.0 / 143.6 / 212.6 |
| 8 | 128 / 0 | 100.0% | 0 | 22.61 | 87.4 / 164.5 / 183.8 | 99.6 / 175.6 / 194.7 |
| 16 | 128 / 0 | 100.0% | 0 | 36.27 | 147.8 / 296.9 / 357.6 | 159.6 / 319.6 / 377.7 |
| 32 | 128 / 0 | 100.0% | 0 | 54.63 | 192.9 / 447.8 / 513.6 | 207.5 / 490.9 / 526.1 |
| 64 | 128 / 0 | 100.0% | 0 | 89.67 | 226.2 / 390.7 / 475.8 | 248.5 / 428.0 / 486.0 |
| 128 | 128 / 0 | 100.0% | 0 | 121.53 | 406.4 / 717.6 / 723.5 | 481.7 / 767.2 / 778.6 |
| 256 | 256 / 0 | 100.0% | 0 | 107.55 | 905.4 / 1568.1 / 1612.4 | 974.5 / 1650.1 / 1680.4 |
| 512 | 512 / 0 | 100.0% | 0 | 97.18 | 1688.4 / 4874.5 / 5007.0 | 1776.0 / 4893.0 / 5015.1 |

### Sustained Churn (`steady-churn`)

Running continuous create-exec-delete cycles at `10 RPS` for 120 seconds on the same `2 Fastlets × 1,000` pool completed all **1,200 / 1,200** requests without a single error (`9.98 RPS`).

| OK / Fail | Success % | Achieved RPS | Create API P50 / P95 / P99 (ms) | Ready-to-Ping P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|
| 1200 / 0 | 100.0% | 9.98 | 68.1 / 96.7 / 120.3 | 78.7 / 107.5 / 131.3 |

## 2. Multi-Node Capacity (`high-density-soak`)

With two Fastlets (`2 × 1,000` slots), the cluster sustained `0.50x` (`371`), `1.00x` (`742`), `2.00x` (`1,485`), and `2.69x` (**`1,995` active sandboxes**) with **zero admission denials** and **zero OOM kills** across all 4 tiers (external egress DNS probes exited with `exit_6_dns` in this air-gapped cluster, and `2.00x`/`2.69x` hit the 240 s drain wait cap while completing async teardown). Firecracker PSS stayed steady at `15.87–18.03 MiB/sbx`, and exec P99 remained tightly bounded at `219.2–259.7 ms` up to `1,995` live sandboxes.

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | Firecracker PSS (MiB/sbx) | Firecracker RSS (MiB/sbx) | Exec P99 (ms) | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|
| `0.50x` | 371 | 0 | 0 | 18.03 | 93.45 | 221.4 | 20.01 |
| `1.00x` | 742 | 0 | 0 | 16.08 | 91.12 | 219.2 | 37.07 |
| `2.00x` | 1485 | 0 | 0 | 15.87 | 90.34 | 259.7 | 245.65 |
| `2.69x` | 1995 | 0 | 0 | 16.37 | 90.43 | 247.9 | 247.16 |

## 3. Single-Fastlet Memory & Density Scaling (`density-ramp`)

This suite ramps a single Fastlet (`1,000`-slot capacity) from `50` to `800` live MicroVMs without deleting previous batches, isolating per-sandbox memory cost and host load on one node. Steps `50` through `600` passed `100%` (`600 / 600`, `5.20 ms` Health Ping P99, `10.99 MiB` FC PSS, `37.1 MiB` Fastlet RSS), and step `800` reached **739** concurrent live sandboxes (`139 / 200` created, `61` create timeouts; all `20 / 20` sampled health-ping probes remained healthy at `11.63 ms` P99).

| Target Live | Batch OK / Fail | Step Time (s) | Health Ping P99 (ms) | Host Memory Delta (MiB/sbx) | FC PSS (MiB/sbx) | FC RSS (MiB/sbx) | Kernel Slab Delta (MiB/sbx) | Fastlet / Proxy RSS (MiB) | Host 1m Load |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.51 | 10.41 | 11.57 | 7.37 | 43.66 | 0.28 | 37.1 / 29.8 | 0.12 |
| 100 | 50 / 0 | 0.57 | 3.94 | 12.57 | 7.67 | 48.30 | 0.65 | 37.1 / 31.3 | 0.43 |
| 150 | 50 / 0 | 0.93 | 3.02 | 13.35 | 8.67 | 57.62 | 0.84 | 37.1 / 34.8 | 0.56 |
| 200 | 50 / 0 | 1.19 | 5.30 | 14.41 | 9.18 | 64.31 | 1.15 | 37.1 / 36.8 | 1.07 |
| 230 | 30 / 0 | 1.02 | 6.67 | 15.26 | 9.69 | 70.84 | 1.31 | 37.1 / 38.7 | 1.07 |
| 400 | 170 / 0 | 9.75 | 4.54 | 15.92 | 9.98 | 74.32 | 1.78 | 37.1 / 44.0 | 1.13 |
| 600 | 200 / 0 | 30.22 | 5.20 | 17.35 | 10.99 | 81.37 | 2.08 | 37.1 / 54.4 | 1.75 |
| 800 | 139 / 61 | 131.33 | 11.63 | 23.36 | 14.54 | 88.31 | 2.46 | 37.1 / 40.9 | 9.08 |

## 4. Pause/Resume & Snapshot Performance

- **Checkpoint Pause & Resume (`pause-resume`, `24 / 24` PASS, 2 Fastlets)**: Settled same-node warm restores (`warm-settled`) achieved **121.6 / 131.1 / 202.0 ms** Pause API ACK and **236.5 / 238.3 / 242.9 ms** Resume Ping across `0 / 16 / 256 MiB` dirty uppers; cross-node restores achieved **287.7 / 304.6 / 339.5 ms** Resume Ping. On the heavy incompressible workload (`512 MiB` dirty upper + `1 GiB` guest RAM), `warm-settled` completed Pause ACK in **656.3 ms** and Resume Ping in **264.5 ms** (with full disk and live-memory continuity verified), while `warm` / `immediate-resume` returned Pause ACK in `595.5–644.4 ms` and resumed in `4.78–4.86 s` while awaiting background pack completion. Four concurrent same-node heavy pauses (`256 MiB` + `1 GiB` incompressible each) completed `4 / 4` in **852.7 ms** wall time (`845.0 ms` P99), and the 5-round `rapidImmediateLoop` converged to `167.3–178.0 ms` Pause ACK in Rounds 3–5.
- **Full Snapshot & Clone (`full-snapshot`, `7 / 7` PASS, 2 Fastlets)**: `baseline-0m-0m` completed Snapshot ACK in **509.5 ms** (`144.0 ms` Immediate Clone Ping, **75.8 ms** Published Clone Ping); `incompressible-512m-1g` completed Snapshot ACK in **3,330.1 ms** (`184.3 ms` Immediate Clone Ping, **78.5 ms** Published Clone Ping, and **240.1 ms** Cross-Node Clone Ping with disk and live-memory state verified). Across 5 consecutive live snapshots (`repeatedSnapshots`, `128 MiB` / `512 MiB` initial + `32 MiB` / `64 MiB` incompressible per round), Rounds 2–5 sustained **709.3 ms** P50 Snapshot ACK (`0.41×` vs. Round 1 `1,715.3 ms`) and **1,698.2 ms** P50 Published time, with Round 5 clone Ping at **161.0 ms**.
- **Rootfs-Only Snapshot & Restore (`rootfs-only-restore`, `17 / 17` PASS, 2 Fastlets)**: 16 MiB dirty-upper snapshot completed in **222.2 ms** with **0 ms** source downtime (`0.89 ms` source ping P99), `c=8` concurrent fan-out clones reached **974.0 ms** P50 / **998.1 ms** P99 Ping, cross-node restore reached **1,658.7 ms** Ping, and resource override (`2 vCPU / 4096 MiB`) verified cleanly at **1,001.7 ms** Ping.

## 5. Data-Plane Performance & Multi-Tenant Isolation

- **Guest compute & storage (`dataplane-microbench`, `11 / 11` PASS, 2 Fastlets)**: Single-sandbox CPU throughput measured `2,093.7 events/s` vs. `2,178.4 events/s` mean across 4 concurrent sandboxes (`1.040×` scaling efficiency). Direct-I/O writable-layer storage achieved **862.0k IOPS** (4K random read), **516.9k IOPS** (4K random write), **7,528 MiB/s** (1M sequential cold read), **19,440 MiB/s** (1M sequential hot read), and **925 MiB/s** (1M sequential write). External network throughput was intentionally skipped in this air-gapped cluster profile.
- **Same-node noisy neighbor (`noisy-neighbor`, `742 / 742` PASS, single Fastlet `1,000` slots)**: Co-locating 2 CPU+disk aggressors with 18 victim sandboxes on the same Fastlet produced no tail degradation — victim exec P99 was `217.2 ms` under stress vs. `218.2 ms` baseline (**`0.996×`** degradation ratio, `0%` failures).

## 6. Stability & Leak Audit

The final post-run leak audit passed all 8/8 checks with full cluster telemetry: zero host or pod cgroup OOM kills, zero residual Sandbox or Snapshot resources, zero leaked Firecracker processes, zero orphaned `/dev/ublkb*` devices, `100%` admission slot conservation, and `94.02 GiB` remaining stateroot headroom.

## Appendix: Environment & Component Manifest

| Setting | Configuration |
|---|---|
| Release purity | **100% pure `release-1.3.1-rc.4`** matching `docs/releases/1.3.1-rc.4.yaml` across all 10 deployed components |
| Hardware & OS | `2 × ecs.ebmg9ae.48xlarge` (192 vCPU / 742.4 GiB allocatable RAM per node), Lifsea 3 (`5.10.134-19.6.1.lifsea8.x86_64`), Kubernetes `v1.36.6-aliyun.1`, `containerd://2.1.9`, `ublks_max=65535` |
| Pool sizing | Unified `maxSandboxesPerPod=1000` (`2 Fastlets × 1,000` for lifecycle, soak, snapshot, and data-plane suites; `1 Fastlet × 1,000` for single-node density and isolation suites) |
| Guest network | `FAST_SANDBOX_NETWORK_CIDR=172.30.0.0/20` (4,094 IPs) configured on `Deployment/fast-sandbox-controller` |
| Template & registry | Local in-cluster `registry:2` (`plainHTTP: true`), OverlayBD `Full` template (`python:3.12-bookworm` + `execd:release-1.3.1-rc.4`, `2 vCPU / 2048 MiB / 20 GiB rootfs`) |
| Prewarm & cache | `OVERLAYBD_POOL_LOW=64`, `OVERLAYBD_POOL_HIGH=80`, `OVERLAYBD_POOL_SIZE_GB=20`, `OVERLAYBD_CACHE_SIZE_GB=32`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=64 GiB`, spill dir `/dev/shm/fsb-spill`, DART P2P disabled, OTel tracing disabled |
| Harness | `opensandbox-bench` (with `full-snapshot` cpu/memory-only clone limits), full RBAC (`opensandbox-bench-runner` SA), 2 warmup runs, 10 ms readiness polling |

<details>
<summary>Deployed <code>release-1.3.1-rc.4</code> component image digests (10 components)</summary>

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `docker.io/opensandbox/server:release-1.3.1-rc.4` | `sha256:918b2fd08cb5cb17b6e7e050a81ddf4d8745401efca54b201cf0653a1a56fe05` |
| `opensandbox-controller-manager` | `docker.io/opensandbox/controller:release-1.3.1-rc.4` | `sha256:96d2828a5cbe54639b2eb83850bfbd691584b5ab64b864d4fdcc5da59989d7d0` |
| `opensandbox-ingress-gateway` | `docker.io/opensandbox/ingress:release-1.3.1-rc.4` | `sha256:8ec51c0bf07f0587a263fd4f79e948bd705156d3ade73b441b98d26161da05c5` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.1-rc.4` | `sha256:9088946890861c1c45c470f74ef63e445d73d33214db82b1795787302e06d103` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.1-rc.4` | `sha256:2500aa0bda59efdd0b8588134e6a6eca4c1d8a701566ebd01075dbff61a2c6b6` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.1-rc.4` | `sha256:7aad2a239c0b7543ead2032b85ecd87d0627cc5d56f668be285c3aa42442b738` |
| `fsb-fastlet` | `docker.io/opensandbox/fsb-fastlet:release-1.3.1-rc.4` | `sha256:bd8ace2c86a2b41fb25c6e458e660b50158a8b062a0e9a1ffa9e1fe141b2b043` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.1-rc.4` | `sha256:bc5376bc367a5498f40ccde9f00a175d437c7820f85fad7c7a2803793891d544` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.1-rc.4` | `sha256:8de79a018460faabd014791822c1f4e24e65d3655240c15f4a2238b09fafbbe0` |
| `execd` | `docker.io/opensandbox/execd:release-1.3.1-rc.4` | Built into OverlayBD `Full` template (`fsb-sandboxtemplate-builder@sha256:2241b466b4cc21de0c3621ec4e025cdeace77a9b9ff930e68d9a1472d37a0ad2`) |

</details>
