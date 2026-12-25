---
title: Fast Sandbox VirtIO-BLK Shared Volumes Benchmark (JuiceFS)
description: End-to-end lifecycle latency, guest data-plane I/O, burst concurrency, 256-way ROX fanout, 1,000-sandbox density, 2-hour mixed soak, and fault-recovery measurements for shared-filesystem virtio-blk volumes backed by JuiceFS CE (OSS + Redis).
---

# Fast Sandbox VirtIO-BLK Shared Volumes Benchmark (JuiceFS)

**On a 2-node bare-metal ACK cluster backed by JuiceFS CE `v1.4.2` (in-region VPC object storage + Redis 7.0), attaching a fresh `1 GiB` `fsb-blk` virtio-blk volume adds `+251.0 ms` to cold sandbox Ready P50 (`70.30 → 321.28 ms`) and `+154.8 ms` on warm reattach (`225.14 ms`), while cross-node cold reattach (`50 MiB` data) reaches Ready in `254.41 ms` P50 (`10/10` SHA-256 verified). Single-volume `10 GiB` `ReadOnlyMany` (ROX) fanout scales to `c=256` concurrent MicroVMs in `12.18 s` (`100%` success, `99.96%` object-cache hit ratio with `0.00 MiB` object GET across `16,384 MiB` aggregate guest reads), dual-node capacity scales cleanly to `1,000 / 1,000` live volume-backed MicroVMs (`3.16 ms` `/ping` P50, `2.20 GiB` combined JuiceFS RSS across both hosts), and a 2-hour 4-stream mixed soak completed `36,903` lifecycle and I/O operations with `0` business, API, or `e2fsck -fn` integrity errors.**

All measurements ran against a unified full-stack build (`OpenSandbox` [`c98834d1f`](https://github.com/opensandbox-group/OpenSandbox/commit/c98834d1fa8b065a96ddc425466b7f5544576c57) and `fast-sandbox` [`60ddd4a2`](https://github.com/opensandbox-group/fast-sandbox/commit/60ddd4a2)) with VirtIO-PCI (`overlaybd`) MicroVMs and host-systemd JuiceFS mounts (`--open-cache=0`, writeback disabled) propagated into runtime and Fastlet containers via parent-directory `HostToContainer` mounts.

## Lifecycle and Cross-Node Latency

All latencies are in `ms`. Create scenarios measure elapsed time from `POST /v1/sandboxes` to sandbox `Ready` (with `bootstrap.execd.runtime-init` enabled on the pool); cross-node runs force placement onto the peer bare-metal node before verifying a `50 MiB` SHA-256 payload written prior to teardown or `Pause`.

| Scenario | Samples | Ready / Op P50 | P95 | P99 | Mean | Delete Gone P50 | Notes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| No-volume baseline | 20 | 70.30 | 77.24 | 79.14 | 69.30 | 1,080.75 | VirtIO-PCI `overlaybd` rootfs only |
| Cold new `1 GiB` (`fsb-blk`) | 20 | **321.28** | 335.72 | 351.42 | 321.81 | 553.36 | `+250.98 ms` P50 vs. no-volume; `247` object PUTs |
| Cold new `1 GiB` (`fsb-blk-sync`) | 20 | **342.46** | 366.62 | 373.72 | 343.62 | 552.58 | `+272.16 ms` P50 vs. no-volume; `342` object PUTs |
| Warm reattach (same node) | 20 | **225.14** | 255.46 | 267.06 | 230.15 | 868.80 | `+154.84 ms` P50 vs. no-volume |
| Cross-node cold reattach (`50 MiB`) | 10 | **254.41** | 259.84 | 260.26 | 252.59 | — | `50 MiB` Read+SHA P50 `450.84 ms` (`10/10` match) |
| Cross-node Pause (no-volume) | 10 | 115.53 | 138.94 | 147.34 | 120.04 | — | Baseline checkpoint + release |
| Cross-node Resume (no-volume) | 10 | 207.16 | 212.58 | 212.98 | 206.45 | — | Peer-node restore |
| Cross-node Pause (`fsb-blk`, `50 MiB` dirty) | 10 | **355.57** | 400.95 | 420.03 | 358.44 | — | `+240.04 ms` P50 vs. no-volume Pause |
| Cross-node Resume (`fsb-blk`, `50 MiB` dirty) | 10 | **338.77** | 425.53 | 438.91 | 359.93 | — | `+131.61 ms` P50 vs. no-volume Resume |
| Cross-node Pause (`fsb-blk-sync`, `50 MiB` dirty) | 10 | **509.04** | 562.47 | 564.33 | 516.65 | — | `+393.51 ms` P50 (host `fsync` flush) |
| Cross-node Resume (`fsb-blk-sync`, `50 MiB` dirty) | 10 | **354.31** | 399.00 | 425.87 | 358.40 | — | `+147.15 ms` P50 vs. no-volume Resume |

- **Seed-copy provisioning:** Pre-formatted `ext4` seeds (`1 / 10 / 20 / 50 GiB`) keep new-claim cold attachment within `321–342 ms` P50 without running `mkfs.ext4` on the critical path.
- **Tight tail distribution:** Cold and warm create P99 stayed within `260–374 ms`, and cross-node `50 MiB` dirty Pause/Resume P99 stayed below `565 ms` across both StorageClasses.
- **Fastlet OTel span profile (`100%` sampling):** Across the lifecycle and cross-node latency runs, `fastlet.create.ready_wait` measured `1.52 ms` P50 (`3.45 ms` P99, `n=161`), `action.handler.invoke` measured `0.37 ms` P50 (`2.10 ms` P99, `n=603`), and `fastlet.delete.reaper` measured `119.42 ms` P50 (`151.46 ms` P99, `n=30`).

![Lifecycle and Cross-Node Latency](../docs/public/images/virtio-blk-juicefs-20261225-lifecycle.png)

## Guest Data-Plane I/O and Backend Amplification

Because each volume is an `ext4` loopback image file stored on JuiceFS and exposed to the guest kernel as a block device (`/dev/vd*`), guest page-cache and JuiceFS block-cache hits deliver near-local-NVMe read and metadata burst throughput, whereas synchronous random writes translate into JuiceFS `4 MiB` slice flushes to object storage. Offline `e2fsck -fn` returned `exit=0` on both volumes after completion.

| Workload | `fsb-blk` (Default, `Unsafe` cache) | `fsb-blk-sync` (`Writeback` / `VIRTIO_BLK_F_FLUSH`) | Backend / Amplification Profile |
| --- | --- | --- | --- |
| `5,000 × 4 KiB` small files | **32,188.3 files/s** (`0.155 s` write, `0.154 s` sync) | **32,373.3 files/s** (`0.154 s` write, `0.204 s` sync) | Coalesced inside guest `ext4` journal: `10–42` Redis meta ops, `10–43` object PUTs |
| `fio` 4K random read | **78,037.1 IOPS** (`304.83 MiB/s`, P99 `0.618 ms`) | **75,815.7 IOPS** (`296.16 MiB/s`, P99 `0.602 ms`) | Served from guest/JuiceFS cache (`63–65` object GETs) |
| `fio` 1M sequential read | **1,699.97 MiB/s** (`1,700.0 IOPS`, P99 `25.04 ms`) | **2,102.59 MiB/s** (`2,102.6 IOPS`, P99 `23.46 ms`) | High sequential prefetch throughput (`107–131` object GETs) |
| `fio` 4K random write | 346.5 IOPS (`1.35 MiB/s`, P99 `61.08 ms`) | 347.8 IOPS (`1.36 MiB/s`, P99 `60.56 ms`) | Object-PUT bounded (`7,831–7,847` PUTs, `836–837` GETs) |
| `fio` 4K random write + `fsync` | **303.4 IOPS** (`1.18 MiB/s`) | **20.0 IOPS** (`0.08 MiB/s`) | `fsb-blk-sync` passes guest flushes to host `fsync` (`7,146` PUTs on `fsb-blk` vs. `1,490` PUTs on `fsb-blk-sync`, capped by `20.0 IOPS`) |
| `fio` 4K mixed randrw (`70/30`) | R `31.7` / W `14.6 IOPS` (P99 `3,003.1 ms`) | R `38.8` / W `17.7 IOPS` (P99 `429.9 ms`) | Read-modify-write across dirty slices (`1,980–2,195` PUTs, `1,665–1,835` GETs) |
| `fio` 1M sequential write | `2.43 MiB/s` (`2.4 IOPS`, P99 `4,395.6 ms`) | `2.68 MiB/s` (`2.7 IOPS`, P99 `4,244.6 ms`) | Direct `O_DIRECT` slice upload ceiling (`7,688–7,689` PUTs) |
| SQLite WAL (`1,000` txns) | **6,039.2 TPS** (P50 `0.11 ms`, P99 `0.301 ms`) | **31.6 TPS** (P50 `25.00 ms`, P99 `80.11 ms`) | `24` object PUTs (`fsb-blk`) vs. `2,053` object PUTs (`fsb-blk-sync`, ~2 PUTs/txn) |

## Burst Concurrency, 256-Way ROX Fanout, and 1,000-Sandbox Density

### Concurrent RWO Burst (`c=16 → 128`)

Each wave concurrently provisioned `c` new `1 GiB` `fsb-blk` claims, executed an in-guest write/verify command, and tore down all sandboxes before the next wave. Every tier achieved a **100%** success rate (`0` object-store errors).

| Concurrency | Success | Wave Wall | API ACK P50 | Ready P50 | Ready P95 | Ready P99 | Delete Wall | Object PUTs | Redis Meta Ops |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=16` | 16/16 | 0.86 s | 535.16 ms | **554.93 ms** | 623.42 ms | 624.49 ms | 1.51 s | 186 | 2,774 |
| `c=32` | 32/32 | 1.01 s | 597.97 ms | **617.06 ms** | 767.35 ms | 773.04 ms | 2.59 s | 369 | 5,567 |
| `c=64` | 64/64 | 1.87 s | 811.83 ms | **1,187.61 ms** | 1,547.20 ms | 1,614.35 ms | 4.38 s | 744 | 11,316 |
| `c=128` | 128/128 | 6.21 s | 1,062.28 ms | **3,296.22 ms** | 5,680.06 ms | 5,919.95 ms | 9.10 s | 1,462 | 22,551 |

### Single-Volume 10 GiB ROX Fanout (`c=32 → 256`)

A single `10 GiB` volume seeded with `512 MiB` (`128 × 4 MiB` SHA-verified blocks) was mounted `ReadOnlyMany` across `32` to `256` concurrent sandboxes spanning both nodes, with every sandbox reading and hashing `64 MiB`. Post-fanout offline `e2fsck -fn` returned `exit=0`.

| Concurrency | Success (Node A / Node B) | Wave Wall | Ready P50 | Ready P95 | Ready P99 | `64 MiB` Read P50 | Aggregate Guest Read | Object GET | Cache Hit Ratio |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=32` | 32/32 (18 / 14) | 1.62 s | **870.07 ms** | 1,012.28 ms | 1,024.43 ms | 242.0 ms | 2,048 MiB | 1,028.15 MiB | 73.00% (cold fill) |
| `c=64` | 64/64 (29 / 35) | 2.16 s | **1,258.19 ms** | 1,697.91 ms | 1,707.25 ms | 116.0 ms | 4,096 MiB | 0.10 MiB | **99.68%** |
| `c=128` | 128/128 (67 / 61) | 4.65 s | **2,183.86 ms** | 3,955.74 ms | 4,161.96 ms | 113.0 ms | 8,192 MiB | 0.00 MiB | **99.96%** |
| `c=256` | 256/256 (136 / 120) | 12.18 s | **8,121.10 ms** | 11,406.34 ms | 11,534.89 ms | 110.0 ms | 16,384 MiB | 0.00 MiB | **99.96%** |

![Burst Concurrency and Single-Volume ROX Fanout](../docs/public/images/virtio-blk-juicefs-20261225-scale.png)

### Dual-Node High-Density Ramp (`200 → 600 → 1,000` Live Sandboxes)

Live volume-backed sandboxes were ramped in batches of `50` across the two Fastlets (`maxSandboxesPerPod=1000`) and held for `45 s` at each plateau while probing `/ping` and volume I/O across `20` sampled sandboxes. Full teardown of all `1,000` sandboxes completed in **`88.37 s`** with `0` residual claims or processes.

| Plateau | Live Sandboxes | Step Ramp Time | Step Ready P50 / P99 | Health `/ping` P50 / P99 | Vol I/O Probe P50 | JuiceFS RSS (Node A / B) | FUSE Open Handlers (Node A / B) | JuiceFS Open FDs (Node A / B) | Object Errors |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `200` | 200/200 | 4.38 s | 851.20 / 1,209.54 ms | 4.04 / 9.94 ms | 209.69 ms | 1,465.9 / 977.1 MiB | 188 / 212 | 100 / 95 | 0 |
| `600` | 600/600 | 8.48 s | 841.39 / 1,095.89 ms | 2.77 / 7.51 ms | 209.70 ms | 1,469.8 / 1,037.4 MiB | 602 / 598 | 96 / 88 | 0 |
| `1,000` | **1,000/1,000** | 8.87 s | 887.48 / 1,187.79 ms | **3.16 / 8.73 ms** | 208.86 ms | **1,196.4 / 1,054.7 MiB** | 1,010 / 990 | 94 / 89 | 0 |

## 2-Hour 4-Stream Mixed Soak

Four concurrent workload streams ran continuously for `2.0 hours` (`~62` active volume sandboxes steady-state across both nodes), completing **`36,903` operations** with **`0` business, API, SHA-256, or `e2fsck -fn` failures**:

| Stream | Workload Profile | Completed Operations | Latency P50 / P95 / P99 | Integrity & Fencing Outcome |
| --- | --- | ---: | ---: | --- |
| Stream 1 (Lifecycle churn) | 4 workers: `50%` fresh `1 GiB` `autoDelete` + `50%` 120-claim back-to-back Delete→Create | `15,107` autoDelete + `15,105` pool (`3,736` immediate B2B) | Auto Ready: `341.57 / 407.34 / 470.91 ms` · Pool Ready: `272.50 / 843.76 / 903.02 ms` | **`0` false `409`**, `0` `.deleting-*` accumulation |
| Stream 2 (Persistent workspaces) | 24 claims: SHA chain + `2 MiB` append + open-fd Pause/Resume + `rootfsOnly` snapshot restore | `318` Pause/Resume cycles (incl. `72` `rootfsOnly` restores) | Pause: `320.62 / 779.65 / 808.94 ms` · Resume: `319.69 / 374.64 / 466.83 ms` · Snap: `207.30 / 248.95 / 291.75 ms` | `100%` SHA chain and open-fd continuity |
| Stream 3 (Shared ROX dataset) | `10 GiB` ROX (`24` rotating readers) + RWO version bumps every `40 min` (`v1→v2→v3`) | `1,848` ROX reads + `2` RWO version bumps | ROX Ready: `620.79 / 820.90 / 939.06 ms` · Read: `38.02 / 74.32 / 120.71 ms` | `2/2` bumps `e2fsck=0` (`1–2 s`), **`0` stale reads** |
| Stream 4 (Heavy write & WAL) | `5 × fsb-blk` + `5 × fsb-blk-sync` (`10 GiB`): random 4K overwrite + SQLite WAL + hourly `e2fsck` | `2,344` `fsb-blk` + `2,179` `fsb-blk-sync` | Cycle: `123.09 / 1,309.02 / 1,380.10 ms` | **`10/10` hourly `e2fsck=0`**, `100%` SQLite `integrity_check` |

- **Backend traffic & resource envelope (2 hours):** `26,635,979` FUSE operations, `5,237,480` Redis metadata operations, `1,100,069` object PUTs (`119.87 GiB`), `234,591` object GETs (`117.05 GiB`), and `1,092,407` object DELETEs. Eight transient object-store HTTP errors (`+2` on Node A, `+6` on Node B during one 5-minute window) were retried transparently by JuiceFS with `0` guest I/O errors.
- **Bounded memory and disk:** JuiceFS daemon RSS stayed within `1,034–1,844 MiB` (median `1,550 MiB`) on Node A and `828–2,056 MiB` (median `1,874 MiB`) on Node B (`max open_fds = 126 / 136`). With `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=17179869184` (`16 GiB`), host `/var` usage grew by only `+6%` on Node A (`27% → 33%`, `126 GiB` free) and `+10%` on Node B (`12% → 22%`, `147 GiB` free) with `0` Pod restarts.

![2-Hour Mixed Soak and 1,000-Sandbox Density Ramp](../docs/public/images/virtio-blk-juicefs-20261225-soak.png)

## Fault Recovery, Self-Healing, and Online Maintenance

| Drill | Workload & Fault | Measured Behavior | Integrity & Resource Audit |
| --- | --- | --- | --- |
| Negative mount admission | Inject `--writeback`, `--open-cache=5`, and `deliveryMode=csi-pvc` on Node B | `fast-sandbox.io/volume-store-ready` withdrawn in `2 s` (`10 s` probe cadence); `csi-pvc` Fastlet probe exited fail-fast (`exitCode=1`); clean restore re-admitted Node B in `3 s` | **`0` runtime / Fastlet Pod restarts** |
| Live JuiceFS `SIGHUP` hot-upgrade | `56` live VMs (`26` Node A, `30` Node B) running `100 ms` `64 KiB` `pwrite+fdatasync+pread+SHA256`; `SIGHUP` `/dev/fuse` fd handoff on Node A | `49,586` total I/O ops, **`0` I/O errors**; Node A median pause **`1,613.94 ms`** (`1,663.93 ms` max), post-upgrade P50 `0.22 ms`; Node B max `0.38 ms` | `st_dev` unchanged, **`56/56` `e2fsck -fn` `exit=0`** |
| Fastlet force-kill & controller restart | `kill -9` / `--force` delete Node B Fastlet + rolling restart `fast-sandbox-controller` across Running RWO, `autoDelete`, shared ROX, and `Paused` RWO claims | Deleted Running RWO (`4/4`), dead ROX sibling (`1/1`), and `autoDelete` (`3/3`) claims reclaimed immediately (`0 s` janitor wait); dirty RWO blocked ROX (`409 VOLUME::IN_USE`) until RWO auto-heal; `Paused` RWO (`4/4`) preserved `409` fencing and resumed cleanly | `4/4` Node A survivors uninterrupted; **`100%` `e2fsck -fn` `exit=0`** |
| Busy-detached RWO isolation | Open+unlinked file held across abrupt RWO detach alongside clean sibling RWO and busy ROX | Busy RWO marked `needsRecovery=true` (`e2fsck=4` pre-heal), fenced ROX (`409`), and self-healed on next RWO mount (`e2fsck=0`); sibling clean RWO and busy ROX stayed `needsRecovery=false` | Per-volume isolation verified (`4/4` cases) |
| `NodeJanitor` periodic `5m` sweep | Inject `25 min` stale vs. `2 min` fresh foreign dead `rw.json` leases and `.deleting-*` directories | Stale foreign lease and `.deleting-*` swept in `6.0 s` on scheduled tick (`needsRecovery=true` set and healed via RWO); both `2 min` fresh controls preserved | `NodeJanitor` CPU **`6.6%` / `7.4%` of 1 core** (`68.7 / 72.2 MiB` RSS) over 3 hours |
| JuiceFS `SIGKILL` & prolonged outage | `kill -9` JuiceFS daemon on Node B, followed by `systemctl stop` outage and `systemctl start` recovery | `systemd` auto-restart recovered in `16 s`; prolonged stop withdrew `volume-store-ready` in `11 s` (`fast-sandbox.io/firecracker-node=true` kept), routing `4/4` volume creates to Node A; `start` restored `volume-store-ready=true` in `19 s` | **`0` runtime / Fastlet Pod restarts** via parent-dir `HostToContainer` |
| Online `juicefs gc --delete` & `--compact` | `32` live VMs (`16` per node) running `100 ms` `fdatasync + SHA-256` during online `--delete` and `--compact --threads=8` (`6.87 s`, `224` chunks / `703.7 MB` compacted) | `16,763` I/O ops, **`0` errors**; pre / during / post P50 **`0.27 / 0.27 / 0.27 ms`** (`+0.00 ms` P50 impact), during P99 `0.35 ms`, max `0.40 ms` | **`32/32` `e2fsck -fn` `exit=0`** |

## Test Configuration and Limits

| Item | Configuration |
| --- | --- |
| Cluster topology | 2 ACK bare-metal KVM nodes (`ecs.ebmg9ae.48xlarge`, 192 vCPU / ~755 GiB RAM, ContainerOS, Kubernetes `v1.36.6`), 2 Fastlet Pods (`ResourceAware`, `maxSandboxesPerPod=1000`) |
| Software versions | OpenSandbox `main` [`c98834d1f`](https://github.com/opensandbox-group/OpenSandbox/commit/c98834d1fa8b065a96ddc425466b7f5544576c57); `fast-sandbox` `main` [`60ddd4a2`](https://github.com/opensandbox-group/fast-sandbox/commit/60ddd4a2); Firecracker `v1.16.1`; JuiceFS CE `v1.4.2` |
| Template & pool | VirtIO-PCI OverlayBD `python:3.12-bookworm`, `2 vCPU / 2048 MiB / 20 GiB` (`pids=256`, `overcommitRatio: cpu=12, memory=6`), `EXECD_INIT=1`, `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES=17179869184` (`16 GiB`) |
| JuiceFS mount flags | `GOMEMLIMIT=9GiB`, `MemoryMax=12G`, `--cache-size=10240`, `--free-space-ratio=0.20`, `--buffer-size=512`, `--max-uploads=32`, `--prefetch=1`, `--open-cache=0`, `--attr-cache=1`, `--entry-cache=1`, `--heartbeat=12`, `-o allow_other` |
| Storage backends | In-region VPC object storage (data) + managed Redis 7.0 (`noeviction`, metadata); parent directory `/var/lib/fast-sandbox-volumes` mounted with `mountPropagation: HostToContainer` |

**Limits and unvalidated scope:**
- Measurements reflect an in-region VPC object-store + Redis 7.0 deployment; cross-AZ or higher-RTT metadata/object backends will increase synchronous `fsb-blk-sync` write and cold-miss latencies proportionally.
- Steady-state mixed soak ran for `2.0 hours` (`36,903` operations); multi-day object-store compaction aging and metadata growth beyond tens of millions of Redis operations are outside this run.
- During negative-admission and prolonged-outage drills, `nodeReadiness.interval` was temporarily lowered from the `5m` production default to `10s` so label withdrawal and re-admission timings reflect the `10s` probe cadence (restored to `5m` after the drill).
- Post-run leak audit confirmed `0` active `Sandbox` or `SandboxSnapshot` CRs, `0` remaining claims or `.deleting-*` directories, `0` stray `firecracker` processes, `0` kernel OOM kills, and intact `1 / 10 / 20 / 50 GiB` seed images across both nodes. Raw JSON logs remain local and are not archived in the repository.

## Operating Envelope

**Use `fsb-blk` (default) for general workspaces, package caches, agent scratch disks, and SQLite WAL workloads (`6,039 TPS`, `+251 ms` cold Ready P50), and reserve `fsb-blk-sync` for workloads requiring per-flush host `fsync` pass-through (`VIRTIO_BLK_F_FLUSH`) across sudden host power or FUSE loss (`31.6 TPS`, `~2` object PUTs per SQLite transaction).** For shared datasets (`ReadOnlyMany`), JuiceFS local block caching absorbs `99.96%` of read bandwidth up to `c=256` concurrent MicroVMs once warmed; pair high-churn deployments with periodic online `juicefs gc --compact` / `--delete` and bound `FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES` to available host `/var` headroom.
