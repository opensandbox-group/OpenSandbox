---
title: Fast Sandbox VirtIO-BLK Shared Volumes Benchmark (JuiceFS)
description: End-to-end lifecycle latency, guest data-plane I/O, burst concurrency, 256-way ROX fanout, 1,000-sandbox density, 2-hour mixed soak, and fault-recovery measurements for shared-filesystem virtio-blk volumes backed by JuiceFS CE (OSS + Redis).
---

# Fast Sandbox VirtIO-BLK Shared Volumes Benchmark (JuiceFS)

**On a 2-node bare-metal ACK cluster backed by JuiceFS CE `v1.4.2` (in-region VPC object storage + Redis 7.0), attaching a fresh `1 GiB` `fsb-blk` virtio-blk volume adds `+188.2 ms` to cold sandbox Ready P50 (`67.44 → 255.59 ms`) and `+95.1 ms` on warm reattach (`162.52 ms`), while cross-node cold reattach (`50 MiB` data) reaches Ready in `204.94 ms` P50 (`10/10` SHA-256 verified). Single-volume `10 GiB` `ReadOnlyMany` (ROX) fanout scales to `c=256` concurrent MicroVMs in `12.25 s` (`100%` success, `99.998%` byte-cache hit ratio with `0.05 MiB` object GET across `16,384 MiB` aggregate guest reads), dual-node capacity scales cleanly to `1,000 / 1,000` live volume-backed MicroVMs (`3.15 ms` `/ping` P50, `2.18 GiB` combined JuiceFS RSS across both hosts), and a 2-hour 4-stream mixed soak completed `43,026` lifecycle and I/O operations with `0` business, API, or `e2fsck -fn` integrity errors.**

All measurements ran against a unified full-stack build (`OpenSandbox` [`e2798d4f5`](https://github.com/opensandbox-group/OpenSandbox/commit/e2798d4f5e1dc758648c6bd54e0aa46b6074d2fe) and `fast-sandbox` [`73595261`](https://github.com/opensandbox-group/fast-sandbox/commit/73595261578818bfdd81a248fa292c361d9cf0b9)) with VirtIO-PCI (`overlaybd`) MicroVMs and host-systemd JuiceFS mounts (`--open-cache=0`, writeback disabled) propagated into runtime and Fastlet containers via parent-directory `HostToContainer` mounts.

## Lifecycle and Cross-Node Latency

All latencies are in `ms`. Create scenarios measure elapsed time from `POST /v1/sandboxes` to sandbox `Ready` (with `bootstrap.execd.runtime-init` enabled on the pool); cross-node runs force placement onto the peer bare-metal node before verifying a `50 MiB` SHA-256 payload written prior to teardown or `Pause`.

| Scenario | Samples | Ready / Op P50 | P95 | P99 | Mean | Delete Gone P50 | Notes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| No-volume baseline | 20 | 67.44 | 70.78 | 71.74 | 65.93 | 230.66 | VirtIO-PCI `overlaybd` rootfs only |
| Cold new `1 GiB` (`fsb-blk`) | 20 | **255.59** | 277.30 | 282.48 | 255.15 | 338.81 | `+188.15 ms` P50 vs. no-volume; `222` object PUTs |
| Cold new `1 GiB` (`fsb-blk-sync`) | 20 | **269.90** | 308.37 | 322.10 | 273.79 | 444.11 | `+202.46 ms` P50 vs. no-volume; `314` object PUTs |
| Warm reattach (same node) | 20 | **162.52** | 184.86 | 211.53 | 167.40 | 231.19 | `+95.08 ms` P50 vs. no-volume |
| Cross-node cold reattach (`50 MiB`) | 10 | **204.94** | 216.13 | 220.87 | 204.31 | — | `50 MiB` Read+SHA P50 `447.64 ms` (`10/10` match) |
| Cross-node Pause (no-volume) | 10 | 134.65 | 139.96 | 140.70 | 134.85 | — | Baseline checkpoint + release |
| Cross-node Resume (no-volume) | 10 | 221.84 | 227.69 | 228.70 | 220.42 | — | Peer-node restore |
| Cross-node Pause (`fsb-blk`, `50 MiB` dirty) | 10 | **339.98** | 407.76 | 414.92 | 349.22 | — | `+205.33 ms` P50 vs. no-volume Pause |
| Cross-node Resume (`fsb-blk`, `50 MiB` dirty) | 10 | **320.88** | 412.34 | 428.76 | 336.46 | — | `+99.04 ms` P50 vs. no-volume Resume |
| Cross-node Pause (`fsb-blk-sync`, `50 MiB` dirty) | 10 | **495.32** | 562.75 | 569.77 | 506.06 | — | `+360.67 ms` P50 (host `fsync` flush) |
| Cross-node Resume (`fsb-blk-sync`, `50 MiB` dirty) | 10 | **332.64** | 425.32 | 428.88 | 352.00 | — | `+110.80 ms` P50 vs. no-volume Resume |

- **Seed-copy provisioning:** Pre-formatted `ext4` seeds (`1 / 10 / 20 / 50 GiB`) keep new-claim cold attachment within `256–270 ms` P50 without running `mkfs.ext4` on the critical path.
- **Tight tail distribution:** Cold and warm create P99 stayed within `212–322 ms`, and cross-node `50 MiB` dirty Pause/Resume P99 stayed below `570 ms` across both StorageClasses.
- **Fastlet OTel span profile (`100%` sampling):** Across the lifecycle and cross-node latency runs, `fastlet.volume.prepare` measured `146.53 ms` P50 (`176.95 ms` P99, `n=121`), `fastlet.firecracker.volume.mount` measured `37.17 ms` P50 (`79.92 ms` P99, `n=101`), `fastlet.firecracker.volume.quiesce` measured `157.73 ms` P50 (`348.19 ms` P99, `n=20`), `fastlet.volume.sync_pause` measured `63.66 ms` P50 (`66.63 ms` P99, `n=20`), `fastlet.firecracker.volume.thaw` measured `15.01 ms` P50 (`25.21 ms` P99, `n=20`), `fastlet.create.ready_wait` measured `1.50 ms` P50 (`3.42 ms` P99, `n=161`), `action.handler.invoke` measured `0.37 ms` P50 (`2.07 ms` P99, `n=603`), and `fastlet.delete.reaper` measured `111.18 ms` P50 (`133.36 ms` P99, `n=30`).

![Lifecycle and Cross-Node Latency](../docs/public/images/virtio-blk-juicefs-20261225-lifecycle.png)

## Guest Data-Plane I/O and Backend Amplification

Because each volume is an `ext4` loopback image file stored on JuiceFS and exposed to the guest kernel as a block device (`/dev/vd*`), guest page-cache and JuiceFS block-cache hits deliver near-local-NVMe read and metadata burst throughput, whereas synchronous random writes translate into JuiceFS `4 MiB` slice flushes to object storage. Offline `e2fsck -fn` returned `exit=0` on both volumes after completion.

| Workload | `fsb-blk` (Default, `Unsafe` cache) | `fsb-blk-sync` (`Writeback` / `VIRTIO_BLK_F_FLUSH`) | Backend / Amplification Profile |
| --- | --- | --- | --- |
| `5,000 × 4 KiB` small files | **32,198.3 files/s** (`0.155 s` write, `0.165 s` sync) | **29,407.1 files/s** (`0.170 s` write, `0.317 s` sync) | Coalesced inside guest `ext4` journal: `31–40` Redis meta ops, `33–38` object PUTs |
| `fio` 4K random read | **78,063.3 IOPS** (`304.93 MiB/s`, P99 `0.610 ms`) | **80,118.1 IOPS** (`312.96 MiB/s`, P99 `0.610 ms`) | Served from guest/JuiceFS cache (`63–65` object GETs) |
| `fio` 1M sequential read | **2,929.55 MiB/s** (`2,929.6 IOPS`, P99 `23.20 ms`) | **2,097.20 MiB/s** (`2,097.2 IOPS`, P99 `22.68 ms`) | High sequential prefetch throughput (`119–122` object GETs) |
| `fio` 4K random write | 349.8 IOPS (`1.37 MiB/s`, P99 `59.51 ms`) | 350.2 IOPS (`1.37 MiB/s`, P99 `59.51 ms`) | Object-PUT bounded (`7,890–7,892` PUTs, `836–837` GETs) |
| `fio` 4K random write + `fsync` | **307.5 IOPS** (`1.20 MiB/s`) | **20.6 IOPS** (`0.08 MiB/s`) | `fsb-blk-sync` passes guest flushes to host `fsync` (`7,258` PUTs on `fsb-blk` vs. `1,525` PUTs on `fsb-blk-sync`, capped by `20.6 IOPS`) |
| `fio` 4K mixed randrw (`70/30`) | R `31.7` / W `14.5 IOPS` (P99 `3,271.6 ms`) | R `38.3` / W `17.3 IOPS` (P99 `467.7 ms`) | Read-modify-write across dirty slices (`1,943–2,124` PUTs, `1,636–1,780` GETs) |
| `fio` 1M sequential write | `3.13 MiB/s` (`3.1 IOPS`, P99 `3,472.9 ms`) | `2.52 MiB/s` (`2.5 IOPS`, P99 `3,875.5 ms`) | Direct `O_DIRECT` slice upload ceiling (`7,694–7,763` PUTs) |
| SQLite WAL (`1,000` txns) | **6,201.5 TPS** (P50 `0.095 ms`, P99 `0.308 ms`) | **32.8 TPS** (P50 `24.01 ms`, P99 `74.88 ms`) | `18` object PUTs (`fsb-blk`) vs. `2,041` object PUTs (`fsb-blk-sync`, ~2 PUTs/txn) |

## Burst Concurrency, 256-Way ROX Fanout, and 1,000-Sandbox Density

### Concurrent RWO Burst (`c=16 → 128`)

Each wave concurrently provisioned `c` new `1 GiB` `fsb-blk` claims, executed an in-guest write/verify command, and tore down all sandboxes before the next wave. Every tier achieved a **100%** success rate (`0` object-store errors).

| Concurrency | Success | Wave Wall | API ACK P50 | Ready P50 | Ready P95 | Ready P99 | Delete Wall | Object PUTs | Redis Meta Ops |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=16` | 16/16 | 0.69 s | 417.52 ms | **434.83 ms** | 451.52 ms | 455.71 ms | 1.50 s | 176 | 2,249 |
| `c=32` | 32/32 | 0.92 s | 578.14 ms | **602.24 ms** | 672.26 ms | 679.69 ms | 3.02 s | 352 | 4,545 |
| `c=64` | 64/64 | 1.52 s | 697.09 ms | **720.08 ms** | 1,235.30 ms | 1,260.37 ms | 5.89 s | 706 | 9,167 |
| `c=128` | 128/128 | 5.57 s | 884.58 ms | **2,612.62 ms** | 5,115.74 ms | 5,277.11 ms | 12.36 s | 1,410 | 18,795 |

### Single-Volume 10 GiB ROX Fanout (`c=32 → 256`)

A single `10 GiB` volume seeded with `512 MiB` (`128 × 4 MiB` SHA-verified blocks) was mounted `ReadOnlyMany` across `32` to `256` concurrent sandboxes spanning both nodes, with every sandbox reading and hashing `64 MiB`. Post-fanout offline `e2fsck -fn` returned `exit=0`.

| Concurrency | Success (Node A / Node B) | Wave Wall | Ready P50 | Ready P95 | Ready P99 | `64 MiB` Read P50 | Aggregate Guest Read | Object GET | Byte Cache Hit Ratio |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=32` | 32/32 (13 / 19) | 1.42 s | **694.73 ms** | 824.79 ms | 834.22 ms | 335.5 ms | 2,048 MiB | 1,028.13 MiB | 67.09% (cold fill) |
| `c=64` | 64/64 (26 / 38) | 2.10 s | **1,071.29 ms** | 1,635.09 ms | 1,651.80 ms | 109.0 ms | 4,096 MiB | 0.12 MiB | **99.36%** |
| `c=128` | 128/128 (64 / 64) | 4.77 s | **2,136.15 ms** | 4,052.83 ms | 4,276.19 ms | 106.0 ms | 8,192 MiB | 0.02 MiB | **99.87%** |
| `c=256` | 256/256 (138 / 118) | 12.25 s | **7,066.23 ms** | 11,489.80 ms | 11,546.48 ms | 106.0 ms | 16,384 MiB | 0.05 MiB | **99.998%** |

![Burst Concurrency and Single-Volume ROX Fanout](../docs/public/images/virtio-blk-juicefs-20261225-scale.png)

### Dual-Node High-Density Ramp (`200 → 600 → 1,000` Live Sandboxes)

Live volume-backed sandboxes were ramped in batches of `50` across the two Fastlets (`maxSandboxesPerPod=1000`) and held for `45 s` at each plateau while probing `/ping` and volume I/O across `20` sampled sandboxes. Full teardown of all `1,000` sandboxes completed in **`102.66 s`** with `0` residual claims or processes.

| Plateau | Live Sandboxes | Step Ramp Time | Step Ready P50 / P99 | Health `/ping` P50 / P99 | Vol I/O Probe P50 | JuiceFS RSS (Node A / B) | FUSE Open Handlers (Node A / B) | JuiceFS Open FDs (Node A / B) | Object Errors |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `200` | 200/200 | 3.70 s | 662.20 / 1,109.34 ms | 2.58 / 8.87 ms | 209.83 ms | 1,526.6 / 1,135.9 MiB | 208 / 192 | 74 / 93 | 0 |
| `600` | 600/600 | 7.26 s | 692.83 / 927.62 ms | 3.55 / 7.75 ms | 209.01 ms | 979.7 / 1,223.5 MiB | 608 / 592 | 80 / 82 | 0 |
| `1,000` | **1,000/1,000** | 7.75 s | 746.44 / 1,152.05 ms | **3.15 / 10.66 ms** | 209.70 ms | **1,003.9 / 1,225.0 MiB** | 998 / 1,002 | 74 / 80 | 0 |

## 2-Hour 4-Stream Mixed Soak

Four concurrent workload streams ran continuously for `2.0 hours` (`~62` active volume sandboxes steady-state across both nodes), completing **`43,026` operations** with **`0` business, API, SHA-256, or `e2fsck -fn` failures**:

| Stream | Workload Profile | Completed Operations | Latency P50 / P95 / P99 | Integrity & Fencing Outcome |
| --- | --- | ---: | ---: | --- |
| Stream 1 (Lifecycle churn) | 4 workers: `50%` fresh `1 GiB` `autoDelete` + `50%` 120-claim back-to-back Delete→Create | `18,153` autoDelete + `18,150` pool (`4,491` immediate B2B) | Auto Ready: `268.28 / 318.88 / 393.24 ms` · Pool Ready: `216.02 / 485.03 / 571.09 ms` | **`0` false `409`**, `0` `.deleting-*` accumulation |
| Stream 2 (Persistent workspaces) | 24 claims: SHA chain + `2 MiB` append + open-fd Pause/Resume + `rootfsOnly` snapshot restore | `318` Pause/Resume cycles (incl. `72` `rootfsOnly` restores) | Pause: `316.42 / 762.89 / 775.29 ms` · Resume: `290.87 / 332.39 / 370.75 ms` · Snap: `211.31 / 247.33 / 257.99 ms` | `100%` SHA chain and open-fd continuity |
| Stream 3 (Shared ROX dataset) | `10 GiB` ROX (`24` rotating readers) + RWO version bumps every `40 min` (`v1→v2→v3`) | `1,872` ROX reads + `2` RWO version bumps | ROX Ready: `563.27 / 779.41 / 821.22 ms` · Read: `38.20 / 107.89 / 138.70 ms` | `2/2` bumps `e2fsck=0` (`1–2 s`), **`0` stale reads** |
| Stream 4 (Heavy write & WAL) | `5 × fsb-blk` + `5 × fsb-blk-sync` (`10 GiB`): random 4K overwrite + SQLite WAL + hourly `e2fsck` | `2,345` `fsb-blk` + `2,186` `fsb-blk-sync` | Cycle: `121.57 / 1,256.61 / 1,327.90 ms` | **`10/10` hourly `e2fsck=0`**, `100%` SQLite `integrity_check` |

- **Backend traffic & resource envelope (2 hours):** `28,032,506` FUSE operations, `4,806,396` Redis metadata operations, `1,152,548` object PUTs (`122.33 GiB`), `260,878` object GETs (`118.50 GiB`), and `1,144,433` object DELETEs. Seven transient object-store HTTP errors (`+4` on Node A, `+3` on Node B) were retried transparently by JuiceFS with `0` guest I/O errors.
- **Bounded memory and disk:** Steady-state JuiceFS daemon RSS stayed within `1,721–2,041 MiB` (median `1,878 MiB`) on Node A and `1,026–2,098 MiB` (median `1,842 MiB`) on Node B (`max open_fds = 109 / 123`). With `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=17179869184` (`16 GiB`), host `/var` usage grew by only `+3%` on Node A (`40% → 43%`, `107 GiB` free) and `+7%` on Node B (`31% → 38%`, `117 GiB` free) with `0` Pod restarts.

![2-Hour Mixed Soak and 1,000-Sandbox Density Ramp](../docs/public/images/virtio-blk-juicefs-20261225-soak.png)

## Fault Recovery, Self-Healing, and Online Maintenance

| Drill | Workload & Fault | Measured Behavior | Integrity & Resource Audit |
| --- | --- | --- | --- |
| Negative mount admission | Inject `--writeback`, `--open-cache=5`, and `deliveryMode=csi-pvc` on Node B | `fast-sandbox.io/volume-store-ready` withdrawn in `36 s` under `--writeback` and kept withdrawn under `--open-cache=5` (`10 s` probe cadence); `csi-pvc` Fastlet probe exited fail-fast (`exitCode=1`, `FUSEOverCSIPVCRejected`); clean restore re-admitted Node B in `18 s` | **`0` runtime / Fastlet Pod restarts** |
| Live JuiceFS `SIGHUP` hot-upgrade | `56` live VMs (`25` Node A, `31` Node B) running `100 ms` `64 KiB` `pwrite+fdatasync+pread+SHA256`; `SIGHUP` `/dev/fuse` fd handoff on Node A | `26,318` total I/O ops, **`0` I/O errors**; Node A median pause **`1,561.81 ms`** (`1,609.88 ms` max), post-upgrade P50 `0.24 ms`; Node B max `0.41 ms` | `st_dev` unchanged, **`56/56` `e2fsck -fn` `exit=0`** |
| Fastlet force-kill & controller restart | `kill -9` / `--force` delete Node B Fastlet + rolling restart `fast-sandbox-controller` across Running RWO, `autoDelete`, shared ROX, and `Paused` RWO claims | Deleted Running RWO (`6/6`), dead ROX siblings (`4/4` while `1/1` live Node A sibling held `LOCK_SH`), and `autoDelete` (`5/5`) claims reclaimed immediately (`0 s` janitor wait); dirty RWO blocked ROX (`409 VOLUME::IN_USE`) until RWO auto-heal; `Paused` RWO (`4/4`) preserved `409` fencing and resumed cleanly | `4/4` Node A survivors uninterrupted; **`100%` `e2fsck -fn` `exit=0`** |
| Busy-detached RWO isolation | Open+unlinked file held across abrupt RWO detach alongside clean sibling RWO and busy ROX | Busy RWO marked `needsRecovery=true` (`e2fsck=4` pre-heal), fenced ROX (`409`), and self-healed on next RWO mount (`e2fsck=0`); sibling clean RWO and busy ROX stayed `needsRecovery=false` | Per-volume isolation verified (`5/5` cases) |
| `NodeJanitor` periodic `5m` sweep | Inject `25 min` stale vs. `2 min` fresh foreign dead `rw.json` leases and `.deleting-*` directories | Stale foreign lease and `.deleting-*` swept in `42.1 s` on scheduled tick (`needsRecovery=true` set and healed via RWO); both `2 min` fresh controls preserved | `NodeJanitor` CPU **`8.9%` / `10.4%` of 1 core** (`70.1 / 67.4 MiB` RSS) over 2.7 hours |
| JuiceFS `SIGKILL` & prolonged outage | `kill -9` JuiceFS daemon on Node B, followed by `systemctl stop` outage and `systemctl start` recovery | `systemd` auto-restart recovered in `6 s`; prolonged stop withdrew `volume-store-ready` in `17 s` (`fast-sandbox.io/firecracker-node=true` kept), routing `4/4` volume creates to Node A; `start` restored `volume-store-ready=true` in `9 s` | **`0` runtime / Fastlet Pod restarts** via parent-dir `HostToContainer` |
| Online `juicefs gc --delete` & `--compact` | `32` live VMs (`21` Node A, `11` Node B) running `100 ms` `fdatasync + SHA-256` during online `--delete` and `--compact --threads=8` (`5.02 s`, `224` chunks / `404` slices / `672.9 MB` compacted) | `15,747` I/O ops, **`0` errors**; pre / during / post P50 **`0.27 / 0.27 / 0.27 ms`** (`+0.00 ms` P50 impact), during P99 `0.34 ms`, max `0.41 ms` | **`32/32` `e2fsck -fn` `exit=0`** |

## Test Configuration and Limits

| Item | Configuration |
| --- | --- |
| Cluster topology | 2 ACK bare-metal KVM nodes (`ecs.ebmg9ae.48xlarge`, 192 vCPU / ~755 GiB RAM, ContainerOS, Kubernetes `v1.36.6`), 2 Fastlet Pods (`ResourceAware`, `maxSandboxesPerPod=1000`) |
| Software versions | OpenSandbox `main` [`e2798d4f5`](https://github.com/opensandbox-group/OpenSandbox/commit/e2798d4f5e1dc758648c6bd54e0aa46b6074d2fe); `fast-sandbox` `main` [`73595261`](https://github.com/opensandbox-group/fast-sandbox/commit/73595261578818bfdd81a248fa292c361d9cf0b9); Firecracker `v1.16.1`; JuiceFS CE `v1.4.2` |
| Template & pool | VirtIO-PCI OverlayBD `python:3.12-bookworm`, `2 vCPU / 2048 MiB / 20 GiB` (`pids=256`, `overcommitRatio: cpu=12, memory=6`), `EXECD_INIT=1`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=17179869184` (`16 GiB`) |
| JuiceFS mount flags | `GOMEMLIMIT=9GiB`, `MemoryMax=12G`, `--cache-size=10240`, `--free-space-ratio=0.20`, `--buffer-size=512`, `--max-uploads=32`, `--prefetch=1`, `--open-cache=0`, `--attr-cache=1`, `--entry-cache=1`, `--heartbeat=12`, `-o allow_other` |
| Storage backends | In-region VPC object storage (data) + managed Redis 7.0 (`noeviction`, metadata); parent directory `/var/lib/fast-sandbox-volumes` mounted with `mountPropagation: HostToContainer` |

**Limits and unvalidated scope:**
- Measurements reflect an in-region VPC object-store + Redis 7.0 deployment; cross-AZ or higher-RTT metadata/object backends will increase synchronous `fsb-blk-sync` write and cold-miss latencies proportionally.
- Steady-state mixed soak ran for `2.0 hours` (`43,026` operations); multi-day object-store compaction aging and metadata growth beyond tens of millions of Redis operations are outside this run.
- During negative-admission and prolonged-outage drills, `nodeReadiness.interval` was temporarily lowered from the `5m` production default to `10s` so label withdrawal and re-admission timings reflect the `10s` probe cadence (restored to `5m` after the drills).
- Post-run leak audit confirmed `0` active `Sandbox` or `SandboxSnapshot` CRs, `0` remaining claims or `.deleting-*` directories, `0` stray `firecracker` processes, `0` kernel OOM kills, and intact `1 / 10 / 20 / 50 GiB` seed images across both nodes. Raw JSON logs remain local and are not archived in the repository.

## Operating Envelope

**Use `fsb-blk` (default) for general workspaces, package caches, agent scratch disks, and SQLite WAL workloads (`6,202 TPS`, `+188 ms` cold Ready P50), and reserve `fsb-blk-sync` for workloads requiring per-flush host `fsync` pass-through (`VIRTIO_BLK_F_FLUSH`) across sudden host power or FUSE loss (`32.8 TPS`, `~2` object PUTs per SQLite transaction).** For shared datasets (`ReadOnlyMany`), JuiceFS local block caching absorbs `99.998%` of read bytes up to `c=256` concurrent MicroVMs once warmed; pair high-churn deployments with periodic online `juicefs gc --compact` / `--delete` and bound `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES` to available host `/var` headroom.
