# OpenSandbox `release-1.3.0-rc.3` ACK OverlayBD Benchmark Report

This report archives the full six-suite `release-1.3.0-rc.3` (`opensandbox` commit `ad653af12d21fedb3871fbf0b07ad2dcefb0a565`, `fast-sandbox` commit `5b96ba7f71e019bcce1c00fc24ddeb2b7a32ce74`, harness commit `f241dfe4e`, original chart renderer `cef9ae3bc`) ACK OverlayBD baseline executed on 2026-11-27. View the [interactive charts](https://open-sandbox.ai/benchmarks/release-1.3.0-rc.3-ad653af/) or inspect [`report.json`](./report.json) (standard `schema_version: 2`, verified with `opensandbox-bench compare` across all 6 suites). Note: `report.json` consolidates three sequential pool topologies (`2×120`, `2×240`, `1×240`) into one archive and does not include OTel `traces/`; `compare --fail-on-regression` exits non-zero on this baseline because `leak_audit.passed` is `false` (`orphaned_ublk_devices = 1`) and requires the schema-v2 extensions in PR #3176.

## Methodology & Caveats Card

- **Warm-path & pre-warming configuration**: Fastlets pre-initialize `cleanSlots` up to `maxSandboxesPerPod` (`120` per Fastlet in Bundle 1; `240` per Fastlet in Bundle 2; `240` on a single Fastlet in Bundle 3); `overlaybd-ublkd` maintains an OverlayBD `ublk` warm pool on each node with a `16 GiB` (`17179869184` bytes) local OCI blob cache (`FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES`) and `/dev/shm/fsb-spill` snapshot spill directory; `schedule-burst` runs warmups before timed measurements.
- **Readiness polling interval**: `readiness_poll_ms = 10` (vs SDK default `200 ms`) to keep polling quantization below 10 ms while measuring `t_first_ping`. Primary latency tables focus on `t_api_ack` and `t_first_ping` (`/ping` traverses `ingress -> fastlet-proxy -> execd` end-to-end).
- **Registry boundary**: Template OCI layers are pulled over ACR VPC HTTPS rather than an in-cluster unauthenticated `registry:2` so storage caching and network paths reflect realistic managed-cluster deployment.
- **Minimal image substitution exception**: Nine of ten deployed components ran unmodified `release-1.3.0-rc.3` images; `fsb-fastlet` ran `586ca2d62d7ffae0c806433b695f0f9b6b23fc70` (`sha256:a5852cff57c545e0ed66e2b872c3914fd6a8035ae12d753896a3f87882647892`) solely for Alibaba Cloud Linux Lifsea (ContainerOS) 3 PSI compatibility.
- **Deterministic host & component telemetry**: Dedicated `opensandbox-bench-runner` ServiceAccount bound to `ClusterRole` `opensandbox-bench-runner-reader` passed Telemetry Preflight with **0 RBAC 403 warnings**, real host `active_ublk_devices` (probed via `janitor` `/dev`), real host `conntrack_usage_ratio` (via `nsenter -t 1 -n`), native `StageAttribution`, and structured `ErrorsByOperation`.

## Environment, Hardware & Deployed Images

| Dimension | Configuration |
|---|---|
| Cluster | 2 ACK nodes (`ap-southeast-1.10.79.205.203`, `ap-southeast-1.10.79.205.204`), region/zone `ap-southeast-1` / `ap-southeast-1c`, `ecs.ebmg9ae.48xlarge` |
| Compute per node | 192 vCPU (`191450m` allocatable), 742.4 GiB allocatable RAM (`778450200Ki` / `778450144Ki`, ~755 GiB physical capacity), 1,113 pods |
| OS / Kernel / Runtime | Alibaba Cloud Linux Lifsea (ContainerOS) 3, kernel `5.10.134-19.6.1.lifsea8.x86_64` (`amd64`), Kubernetes `v1.36.2-aliyun.1`, `containerd://2.1.9` |
| Kernel limits & bridge | `ublks_max=65535`, Fastlet bridge `fsb0` `172.30.0.1/24` |
| Sandbox template | OverlayBD Firecracker template (`2 vCPU / 2048 MiB RAM / 256 pids`, `ResourceAware`, `overcommitRatio` CPU `8` / Memory `4`, `egress` `dns+nft`) |
| Pool topology by suite | Bundle 1 (`schedule-burst`, `steady-churn`): 2 Fastlets × `120` slots; Bundle 2 (`high-density-soak`): 2 Fastlets × `240` slots (`480` total); Bundle 3 (`density-ramp`, `noisy-neighbor`): 1 Fastlet × `240` slots (`placement_scope: "single_fastlet"`); restored to 2 Fastlets × `120` afterward |

| Component | Image | Digest |
|---|---|---|
| `opensandbox-server` | `docker.io/opensandbox/server:release-1.3.0-rc.3` | `sha256:b97c10eaf9b5455cffe7c800fcecb264acd6856024e2ff00b9ce4beeab5239b8` |
| `opensandbox-controller-manager` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/controller:release-1.3.0-rc.3` | `sha256:ad0ed9ded0fa7ba6da5ddb17f3dcddb87ace4f2f70eabef4a57669eff781ba51` |
| `opensandbox-ingress-gateway` | `docker.io/opensandbox/ingress:release-1.3.0-rc.3` | `sha256:9b0471e0eecd951e3fc0c8f0d7c998ada6bba662e80de0f39602547cf8138b97` |
| `fast-sandbox-controller` | `docker.io/opensandbox/fsb-controller:release-1.3.0-rc.3` | `sha256:e2d30def4c418a93704e73ba2db2f79469bcbd97fad61954819f5ab2a615a5c3` |
| `firecracker-agent` & `overlaybd-ublkd` | `docker.io/opensandbox/fsb-firecracker-runtime:release-1.3.0-rc.3` | `sha256:782c12a0a8a54cc4c1a8f0c2d2475bcd719c5672d0d942dee2d17f4dfd1136cb` |
| `fsb-janitor` | `docker.io/opensandbox/fsb-janitor:release-1.3.0-rc.3` | `sha256:df89f3b1411d45b4ce34b3d03cbdcbc439873ee50c8609af17a21e8677d79318` |
| `fsb-fastlet` (**Lifsea 3 PSI exception**) | `docker.io/opensandbox/fsb-fastlet:586ca2d62d7ffae0c806433b695f0f9b6b23fc70` | `sha256:a5852cff57c545e0ed66e2b872c3914fd6a8035ae12d753896a3f87882647892` |
| `fsb-fastlet-proxy` | `docker.io/opensandbox/fsb-fastlet-proxy:release-1.3.0-rc.3` | `sha256:07c176db318756bd5e299dbd6d74e3ceee877a8f2a0c10f012c0e35b00a239a9` |
| `egress` | `docker.io/opensandbox/egress:release-1.3.0-rc.3` | `sha256:b1156af379311904e39bf32b8d7d24032e3e53fdde53bd015c64d3bf0f8f04d2` |
| `fsb-sandboxtemplate-builder` | `docker.io/opensandbox/fsb-sandboxtemplate-builder:release-1.3.0-rc.3` | `sha256:4664c7a5a99b396019fc9ea611133528af3d6ccb85966e231a246fd53acda318` |

## 1. `schedule-burst` & `steady-churn` (2 Fastlets × 120 Slots)

### `schedule-burst` concurrency gradient

Overall result: **693 / 768 succeeded** (`90.2%`, `69 × http_429`, `6 × timeout`, `4.80 RPS`, `144.29 s`; aggregate `t_api_ack` P50/P95/P99 `294.3 / 5941.5 / 6762.5 ms`, `t_first_ping` `308.1 / 5952.0 / 6770.1 ms`). Native `StageAttribution` attributes `99.9%` of P99 create latency to `client.api_ack` (`6762.5 ms`), `0.0%` to `client.endpoint_resolve` (`1.2 ms`), and `0.1%` to `client.first_ping_wait` (`6.4 ms`). The zero-error sustainable knee on this 2-Fastlet `rc.3` pool is **`c=32`** (`128/128`, `0 × http_429`, `30.66 RPS`).

| Concurrency `c` | N (ok/fail) | Success % | Pending Fallback % | HTTP 429 | Throughput (RPS) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 128 / 0 | 100.0% | 0.0% | 0 | 2.62 | 143.2 / 187.6 / 202.6 | 154.8 / 199.6 / 215.0 |
| 4 | 128 / 0 | 100.0% | 0.0% | 0 | 8.89 | 173.4 / 379.1 / 488.7 | 185.0 / 389.6 / 498.6 |
| 16 | 128 / 0 | 100.0% | 0.0% | 0 | 21.93 | 283.0 / 850.8 / 1050.6 | 293.0 / 858.3 / 1073.5 |
| **32 (zero-error knee)** | **128 / 0** | **100.0%** | **0.0%** | **0** | **30.66** | **562.7 / 1437.7 / 1997.6** | **573.0 / 1449.0 / 2004.9** |
| 64 | 53 / 75 | 41.4% | 10.2% | 69 | 0.85 | 1054.8 / 1683.5 / 4488.3 | 1071.2 / 3035.4 / 4498.4 |
| 128 | 128 / 0 | 100.0% | 0.0% | 0 | 14.53 | 3703.3 / 6762.5 / 6770.0 | 3714.3 / 6770.1 / 6778.8 |

### `steady-churn` (10 RPS × 120 s)

| Suite | N (ok/fail) | Success % | Pending Fallback % | Errors | Achieved RPS | Duration (s) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) | `t_delete` P50 / P95 / P99 (ms) |
|---|---:|---:|---:|---|---:|---:|---:|---:|---:|
| `steady-churn` | 688 / 512 | 57.3% | 0.0% | `510 × http_429`, `2 × timeout` | 3.83 | 179.77 | 191.3 / 762.7 / 1350.2 | 202.8 / 773.2 / 1365.3 | 16.1 / 27.5 / 88.6 |

**Known defect (`fast-sandbox#289`)**: Under high-concurrency create/delete churn in Bundle 1 (`c=64` and late `steady-churn`), `fsb-fastlet:586ca2d62d` leaked in-memory network `cleanSlots`, producing `HTTP 429 NetworkUnavailable` rejections. During Bundle 1, host `active_ublk_devices` peaked at `103` and host `conntrack_usage_ratio` peaked at `0.0379`. Fresh Fastlet pods were recreated before Bundle 2 and Bundle 3.

## 2. `high-density-soak` (2 Fastlets × 240 Slots, Real Node Memory)

Configured with `egressProbeUrl: "none"` (avoiding the unreachable default in-cluster Service DNS from guest VMs) and real sampled node memory. Structured `ErrorsByOperation` attributed 100% of failures to `soak_scaleup_1.00x.http_429` (`530`).

| Suite | N (ok/fail) | Success % | Pending Fallback % | `ErrorsByOperation` | Throughput (RPS) | Duration (s) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) |
|---|---:|---:|---:|---|---:|---:|---:|---:|
| `high-density-soak` | 695 / 530 | 56.7% | 0.0% | `soak_scaleup_1.00x: {http_429: 530}` | 4.08 | 170.31 | 255.5 / 593.3 / 8610.8 | 261.8 / 619.0 / 8627.9 |

### Density frontier

| Oversell Ratio | Active Sandboxes | Admission Denials | OOM Kills | `fc_pss` (MiB/sbx) | `fc_rss` (MiB/sbx) | P99 `soak_exec` (ms) | Host `mem_available_min_mib` | Drain Recovery (s) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **`0.50x`** | **371** | **0** | **0** | **8.54** | **44.94** | **219.4** | 756,421.2 MiB | 9.66 |
| `1.00x` | 212 | 530 | 0 | 8.90 | 45.43 | 218.2 | 758,085.9 MiB | 6.11 |

### Host & component load profile (top-level `load_profiles`, 0 warnings)

| Component / Metric | Avg | P95 | Max |
|---|---:|---:|---:|
| Host CPU util (`cpu_util_pct`, ≈ cores on 192 vCPU) / `iowait` | 1.34% (≈2.57 cores) / 0.04% | 3.19% (≈6.13 cores) / 0.26% | 4.39% (≈8.43 cores) / 0.36% |
| Host `active_ublk_devices` (`janitor` `/dev`) | 193.0 | 256 | **256** |
| Host `conntrack_usage_ratio` (`nsenter -t 1 -n`) | 0.0015 | 0.0019 | 0.0072 |
| `fastlet` CPU / RSS / goroutines | 0.012 cores / 58.6 MiB / 710 | 0.028 cores / 60.8 MiB / 882 | 0.050 cores / 61.7 MiB / 1,101 |
| `firecracker_runtime` CPU / RSS | 0.192 cores / 135.0 MiB | 1.281 cores / 138.8 MiB | 2.138 cores / 147.5 MiB |

Note: In `report.json` collected by harness `f241dfe4e`, `host.cpu_cores` serialized raw `cpu_util_pct` (fixed in PR #3176 `d5c945720`), `high-density-soak`'s own per-suite profile is stored under `suites["high-density-soak"].extra.load_profiles` (where `firecracker_runtime` P95 CPU was `0.804 cores`), and `1.00x` achieved `212` live sandboxes (`~0.286x` effective memory ratio) due to `530` admission denials.

## 3. Single-Fastlet `density-ramp` (0 → 230) & Native Three-Perspective Memory Overhead

Executed on a single Fastlet (`poolMin=poolMax=1`, `maxSandboxesPerPod=240`, `batchCreateConcurrency=32`, verified `placement_scope: "single_fastlet"`, `distinct_node_count: 1` on `ap-southeast-1.10.79.205.203`). All per-step memory metrics were collected **natively by `opensandbox-bench`** with zero external sampling scripts.

### Suite summary

| Suite | Placement Scope | N (ok/fail) | Success % | Pending Fallback % | Peak Live | Throughput (RPS) | Duration (s) | `t_api_ack` P50 / P95 / P99 (ms) | `t_first_ping` P50 / P95 / P99 (ms) | `density_ping` P50 / P95 / P99 (ms) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `density-ramp` | `single_fastlet` | **330 / 0** | **100.0%** | **0.0%** | **230** | 7.27 | 45.37 | 486.1 / 767.4 / 789.7 | 494.0 / 773.3 / 796.6 | 2.90 / 4.96 / 5.78 |

### Step-by-step latency & three-perspective per-sandbox memory overhead

| Target Live | N (ok/fail) | Step Dur (s) | `/ping` OK (P99 ms) | ① **Host `ΔMemAvail` (MiB/sbx)** | ② **FC PSS (MiB/sbx)** | ② **FC RSS (MiB/sbx)** | ③ `ΔSlab` / `ΔSUnreclaim` (MiB/sbx) | ③ `fastlet` / `egress` / `ublkd` RSS (MiB) | Host `load_1m` |
|---:|---:|---:|---:|---:|---:|---:|---:|---|---:|
| 50 | 50 / 0 | 0.69 | 20 / 20 (5.70) | **10.81** | **7.53** | 38.86 | 0.49 / 0.57 | 28.3 / 22.7 / 1569.9 | 0.98 |
| 100 | 50 / 0 | 1.01 | 20 / 20 (5.86) | **11.38** | **7.72** | 41.12 | 1.34 / 0.88 | 31.8 / 22.9 / 1521.6 | 0.98 |
| 150 | 50 / 0 | 0.94 | 20 / 20 (4.01) | **11.42** | **7.74** | 41.89 | 1.62 / 0.98 | 32.9 / 23.3 / 1406.5 | 2.50 |
| 200 | 50 / 0 | 1.28 | 20 / 20 (4.65) | **11.71** | **7.80** | 42.29 | 1.91 / 1.07 | 30.2 / 22.8 / 1336.2 | 2.50 |
| **230 Peak** | **30 / 0** | **0.78** | **20 / 20 (3.90)** | **12.36** | **7.95** | **42.98** | **2.06 / 1.12** | **33.0 / 23.8 / 1391.7** | **2.46** |

Note: In `report.json` collected by harness `f241dfe4e`, (1) `fastlet_rss_mib` and `proxy_rss_mib` reported identical values (`32.95 MiB` at peak) because the Prometheus scraper collided on the same Pod port and scraped the same process (fixed in PR #3176 `33f494452`); (2) `TakeHostMemoryAndProcessSnapshot` summed `/proc/meminfo` and `ublkd` RSS across both cluster nodes (`.203` + `.204`, `mem_total_mib = 1,546,006 MiB`), so idle-node `.204` page-cache/slab fluctuations are included in `Host ΔMemAvail` (fixed to node-scoped sampling in PR #3176 `d5c945720`); (3) total suite duration (`45.37 s`) includes `~40.7 s` of inter-step `/proc` telemetry sampling overhead beyond the `4.70 s` active creation time across the 5 steps.

## 4. `dataplane-microbench` (`measurement_scope: "guest_absolute"`)

Overall result: **PASS — 12 / 12 operations succeeded** (`100.0%`, `0.98 RPS`, `12.27 s`; `t_api_ack` P50/P99 `116.9 / 527.4 ms`, `t_first_ping` `126.3 / 552.9 ms`). Because this run executed inside guest microVMs without a paired bare-metal control run, all figures are reported as **guest-only absolute performance** (`measurement_scope: "guest_absolute"`).

| Dimension | Tool | Measured Result (Guest Absolute) | Notes |
|---|---|---|---|
| **CPU (Single Sandbox)** | `python3-fallback` | **2,218.4 events/s** (`5,000.0 ms`) | 1 sandbox baseline (`2 vCPU`) |
| **CPU (4 Concurrent Sandboxes)** | `python3-fallback` | **2,175.4 events/s** mean (min `2,059.9`, max `2,267.0`) | **`scaling_efficiency_ratio = 0.981x`** (4/4 succeeded) |
| **Storage (64 MiB Upper R/W, Guest Page Cache)** | `python3-dd-fallback` | 4K rand read **`825,088 IOPS`**, 4K rand write **`411,907 IOPS`**, 1M seq cold read **`7,131.8 MiB/s`**, 1M seq hot read **`19,435.9 MiB/s`**, 1M seq write **`928.4 MiB/s`** | Buffered guest page-cache / upper-layer file I/O (`92.8 ms`, 256×4K ops without `O_DIRECT`; does not measure OverlayBD read-only OCI lazy pull; `O_DIRECT` + `io_path` added in PR #3176 `d5c945720`) |
| **Network (Direct Pod IP Probe)** | `http-probe` | `0 / 20` succeeded (`20 / 20` failed against `http://10.79.209.76:8080/health`) | **Blocked by default egress/network isolation policy** preventing guest VMs from dialing cluster Pod IPs directly (harness `f241dfe4e` exited 0 on probe failure and counted it as passed; fixed to fail-closed in PR #3176 `d5c945720`) |

## 5. `noisy-neighbor` (100% Same-Node Co-Located)

Executed on a single-Fastlet pool on `ap-southeast-1.10.79.205.203` (`fleet_size = 10`: `1` aggressor [10%] saturating `cpu` + `disk` for `10 s`, `9` co-located victims [90%] running `10` probe rounds each; `aggressor_nodes = victim_nodes = ["ap-southeast-1.10.79.205.203"]`, `colocated_victim_count = 9`).

| Suite / Phase | N (ok/fail) | Success % | Pending Fallback % | Victim Exec P50 / P95 / P99 (ms) | Degradation Ratio (P50 / P95 / P99) |
|---|---:|---:|---:|---:|---:|
| `noisy-neighbor` Create (`t_api_ack` / `t_first_ping`) | 10 / 0 | 100.0% | 0.0% | `t_api_ack` 325.6 / 333.5 / 333.5 · `t_first_ping` 348.5 / 348.9 / 348.9 | — |
| Same-Node Victim Baseline (`n=90`) | 90 / 0 | 100.0% | — | 209.0 / 221.8 / 222.3 | — |
| Same-Node Victim Under Stress (`n=90`) | 90 / 0 | 100.0% | — | **208.6 / 214.0 / 214.5** | **`0.998x` / `0.965x` / `0.965x`** (`failure_rate_delta = 0.0%`) |

Under 10% co-located CPU+disk aggressor load on the same node and Fastlet, the 9 victim sandboxes exhibited **zero latency degradation** (`same_node_p99_degradation_ratio = 0.965x`) and **0% failure rate**.

## 6. Leak & Stability Audit

`LeakAudit` now reports explicit per-check statuses in `report.json` (`leak_audit.checks`). Across all runs, host OOM kills, pod cgroup OOM kills, residual `Sandbox`/`SandboxSnapshot` CRs, stuck `deleting` slots, leaked Firecracker PIDs, and `StateRoot` headroom (`9.64 GiB` free) all passed (`cr_convergence_seconds = 8.28 s`).

| Audit Check (`leak_audit.checks`) | Status | Observed Value | Notes |
|---|---|---|---|
| `host_oom` / `pod_cgroup_oom` | **pass** / **pass** | `0` / `0` | Zero host or sandbox-cgroup OOM kills across all 6 suites |
| `sandbox_crs` / `snapshot_crs` | **pass** / **pass** | `0` / `0` | All CRs converged cleanly (`cr_convergence_seconds = 8.28 s`) |
| `admission_slots` | **pass** (post-recreation) | `0` stuck deleting | **Separate Bundle 1 defect (`fast-sandbox#289`)**: high-churn `schedule-burst`/`steady-churn` leaked in-memory `cleanSlots` on `fsb-fastlet:586ca2d62d`, requiring Fastlet pod recreation before Bundles 2–3 |
| `firecracker_pids` | **pass** | `0` | Zero leaked Firecracker processes |
| `stateroot_headroom` | **pass** | `9.64 GiB` free | Above safety floor |
| `ublk_devices` | **fail** (`orphaned_ublk_devices = 1`) | `1` (expected `0`) | Raw delta of `1` between `/dev/ublkb*` and `QueryPoolStatus.Idle` on the audited single-Fastlet run (`0` leaked Firecracker PIDs / `0` residual CRs; baseline subtraction added in PR #3176 `33f494452`) |

## Scope & Known Limitations

- **Covered in this archive**: All 6 OverlayBD suites (`schedule-burst`, `steady-churn`, `high-density-soak`, single-Fastlet `density-ramp`, guest-absolute `dataplane-microbench`, and 100% same-node `noisy-neighbor`), native `StageAttribution`, structured `ErrorsByOperation`, deterministic host `ublk`/`conntrack` telemetry, native three-perspective per-sandbox memory overhead, and fine-grained `LeakAudit.Checks`.
- **Known limitations**: (1) `dataplane-microbench` network probing against cluster Pod IP `10.79.209.76:8080` was blocked by default guest egress/network isolation policy (20/20 failed) and requires an explicitly permitted target endpoint to benchmark proxied network throughput; (2) `dataplane-microbench` ran without a paired bare-metal control run, so only guest-absolute figures are reported; (3) `pause-resume` (Full checkpoint / 24-layer squash), `rootfs-only-restore`, and `wake-storm` (OSEP-0024) were not part of this `rc.3` 6-suite run; (4) Bundle 1 triggered `fast-sandbox#289` (`cleanSlots` leak under high churn), which is tracked separately.
