---
title: Host-Mounted JuiceFS virtio-blk Volumes for Fast Sandbox
authors:
  - "@Pangjiping"
creation-date: 2026-12-12
last-updated: 2026-12-15
status: draft
---

# OSEP-0037: Host-Mounted JuiceFS virtio-blk Volumes for Fast Sandbox

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Why Firecracker microVMs struggle with small-file persistent volumes](#why-firecracker-microvms-struggle-with-small-file-persistent-volumes)
  - [Why host-mounted JuiceFS + virtio-blk fits Fast Sandbox](#why-host-mounted-juicefs--virtio-blk-fits-fast-sandbox)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Storage relationship topology](#storage-relationship-topology)
  - [Sandbox creation and volume mount sequence](#sandbox-creation-and-volume-mount-sequence)
  - [Sandbox deletion, volume flush, unmount, and cleanup sequence](#sandbox-deletion-volume-flush-unmount-and-cleanup-sequence)
  - [Contract summary](#contract-summary)
  - [Phase 0 bare-metal KVM benchmark evidence](#phase-0-bare-metal-kvm-benchmark-evidence)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [1. Pure consumer boundary and host JuiceFS daemon model (CE and EE)](#1-pure-consumer-boundary-and-host-juicefs-daemon-model-ce-and-ee)
  - [2. Public API mapping on Volume.pvc (OpenAPI and opensandbox-server)](#2-public-api-mapping-on-volumepvc-openapi-and-opensandbox-server)
  - [3. Pool capability discovery via PoolCRReader](#3-pool-capability-discovery-via-poolcrreader)
  - [4. FastPath, Sandbox CRD, and Fastlet volume lifecycle](#4-fastpath-sandbox-crd-and-fastlet-volume-lifecycle)
  - [5. Lease, distributed flock, and volumeEpoch state machine](#5-lease-distributed-flock-and-volumeepoch-state-machine)
  - [6. Guest-side volume mounting via fsb-guest-control vsock and early cold-boot barrier](#6-guest-side-volume-mounting-via-fsb-guest-control-vsock-and-early-cold-boot-barrier)
  - [7. Pause/Resume, snapshots, and janitor recovery](#7-pauseresume-snapshots-and-janitor-recovery)
  - [8. Helm chart and SandboxPool configuration](#8-helm-chart-and-sandboxpool-configuration)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
  - [Legacy template compatibility matrix](#legacy-template-compatibility-matrix)
  - [Rollout steps](#rollout-steps)
<!-- /toc -->

## Summary

[OSEP-0003](0003-volume-and-volumebinding-support.md) introduced the runtime-neutral `CreateSandboxRequest.volumes[]` API across Docker and Kubernetes runtimes, but the Fast Sandbox (`fsb`) Firecracker backend ([OSEP-0007](0007-fast-sandbox-runtime-support.md)) currently rejects `volumes` on both `templateId` and image/snapshot creation paths because upstream Firecracker intentionally omits `virtio-fs` (`vhost-user-fs`) and `virtio-9p`. AI coding agents, package managers (`git`, `uv`, `npm`), and build pipelines rely heavily on metadata-intensive small-file persistent workspaces that survive sandbox termination and cross-node `Pause -> Resume` ([OSEP-0024](0024-auto-pause-and-wake-on-access-for-fast-sandbox.md)).

This OSEP adds high-performance persistent small-file volume support to Fast Sandbox Firecracker microVMs by combining an **operator-mounted host JuiceFS filesystem (Community Edition or Enterprise Edition)** with **sparse `ext4` disk images attached over Firecracker `virtio-blk` (VirtIO-PCI)** and **infrastructure-layer guest mounting via `fast-sandbox`'s `fsb-guest-control` over private `virtio-vsock` (`:1234`, host `CID == 2`) plus an early cold-boot init barrier — requiring zero changes to `components/execd`**:

1. **100% reuse of `Volume.pvc` with zero SDK breaking changes**: Callers request persistent workspaces (`ReadWriteOnce`) or shared read-only datasets (`ReadOnlyMany`) through existing `Volume.pvc` fields (`claimName`, `createIfNotExists`, `deleteOnSandboxTermination`, `storage`, `storageClass`, `accessModes`, `mountPath`, `subPath`, `readOnly`). `ReadWriteMany` (`RWX`) is explicitly rejected with `400 SANDBOX::INVALID_PARAMETER`.
2. **N-file metadata collapse onto a single host inode + `copy_file_range` O(1) provisioning**: Inside the microVM, the guest Linux kernel mounts native `ext4`, absorbing thousands of `open`/`stat`/`create`/`rename`/`unlink` calls in guest VFS (`dcache`/`icache`/page cache) and coalescing dirty data into sequential 4 MiB JuiceFS slices (`99.94%` reduction in metadata engine operations and `84x` faster bulk small-file creation in bare-metal KVM testing). New volumes are cloned from pre-formatted `ext4` seeds (`-O metadata_csum_seed`) via Linux `copy_file_range(2)` (`FUSE_COPY_FILE_RANGE` metadata-only Redirect-on-Write) in ~25–26 ms with zero object-storage PUTs.
3. **Version-agnostic pure consumer boundary + boundary-consistent `juicefs-blk` tier**: OpenSandbox and `fast-sandbox` interact with the host JuiceFS mount exclusively through standard Linux VFS/FUSE syscalls (zero `juicefs` CLI calls or storage credentials in `Fastlet` or the guest), supporting both JuiceFS CE (`>= v1.2.1`) and EE (`>= v5.1+`) managed by a standalone host `systemd` unit. Automated `firecracker-agent` preflight checks enforce `writeback=false` and `OpenCache=0` (on CE), allowing the default `juicefs-blk` class (`cache_type: "Unsafe"` during runtime + mandatory `fdatasync` and `POSIX_FADV_DONTNEED` at `Pause`/`Stop`/`Delete` boundaries) to deliver local-memory small-file speed alongside strict cross-node `Pause -> Resume` durability, while `juicefs-blk-sync` (`cache_type: "Writeback"`) serves per-transaction `fsync` workloads.

## Motivation

### Why Firecracker microVMs struggle with small-file persistent volumes

Unlike QEMU or Cloud Hypervisor, upstream Firecracker (`v1.16+`) excludes `virtio-fs` and `virtio-9p` to keep its VMM device model minimal. Running a FUSE client (such as `juicefs` or `ossfs`) *inside* every Firecracker guest over `virtio-net` breaks down across four production dimensions on Fast Sandbox:

- **Small-file metadata latency**: Every uncached `create`, `unlink`, `chmod`, or `stat` traverses guest FUSE, guest TCP/IP, `virtio-net` TAP, the host Egress namespace ([OSEP-0022](0022-multi-sandbox-egress-control-plane.md)), and the remote metadata engine, limiting 4 KiB bulk file creation to ~300 files/s.
- **High-density memory tax**: Each in-guest FUSE daemon consumes 150–300 MiB of resident memory for Go heap and block buffers, eroding per-node VM density and conflicting with [OSEP-0026](0026-resource-oversubscription-accounting-for-fast-sandbox.md) resource oversubscription.
- **Credential exposure and network-isolation conflict**: In-guest FUSE requires injecting object-storage and metadata credentials into the untrusted sandbox and punching holes through `defaultAction: deny` network policies.
- **POSIX fidelity gaps**: Native tools (`git`, SQLite WAL, `uv`/`pip` hardlinks, `mmap(MAP_SHARED)`, Unix domain sockets, and [OSEP-0036](0036-filesystem-watch-api.md) `inotify` watchers) expect local kernel filesystem semantics.

### Why host-mounted JuiceFS + virtio-blk fits Fast Sandbox

Placing a sparse `ext4` image file on a single node-shared host JuiceFS mount and exposing it to Firecracker as a `virtio-blk` drive combines guest-kernel `ext4` performance with cluster-wide persistence:

- **Single shared host daemon, zero guest overhead**: One host JuiceFS client process (`systemd` service) serves all Firecracker VMs on the node; each VM pays ~0 MiB of extra userspace overhead and holds zero storage credentials.
- **PCI hotplug + private `vsock` guest control**: Building on the PCI hotplug probe ([PR #2941](https://github.com/opensandbox-group/OpenSandbox/issues/2941), `opensandbox-group/fast-sandbox#261`) and `fast-sandbox`'s built-in `fsb-guest-control` daemon (`virtio-vsock` port `1234`, authenticated to host `CID == 2`), `VMMEngine` hot-attaches per-sandbox `virtio-blk` drives via `PUT /drives/{id}` right after restoring a Golden Template snapshot and mounts them over `vsock:1234` by deterministic superblock `UUIDv5` *before* `EnsureSandbox` returns, before network/egress activation, and before `execd` or any user workload executes.
- **Seamless CE-to-EE portability**: Because JuiceFS CE and EE both implement `FUSE_COPY_FILE_RANGE`, distributed BSD `flock`, `FALLOC_FL_PUNCH_HOLE`, virtual `.jfs.config`/`.config` inspection, and zero-downtime `/dev/fuse` fd handoff, a single VFS/FUSE contract works identically across CE and EE without vendor-specific code paths.

### Goals

- Enable `Volume.pvc` (`ReadWriteOnce` and `ReadOnlyMany`, including `subPath`, `createIfNotExists`, and `deleteOnSandboxTermination`) on Fast Sandbox Firecracker pools across Golden Template creates, `RootfsOnly` snapshot restores, and cross-node `Pause -> Resume` cycles.
- Keep guest volume mounting 100% inside the `fast-sandbox` infrastructure layer (`fsb-guest-control` over `vsock:1234` + early cold-boot PID 1 barrier) with **zero modifications to `components/execd`**, preserving identical `execd` behavior across Docker, Kubernetes, and Fast Sandbox as well as full compatibility with prewarmed templates, volume-backed `WORKDIR`s, and `execd`-less templates.
- Keep OpenSandbox and `fast-sandbox` strictly a **pure consumer** of an operator-mounted host JuiceFS directory, requiring zero `juicefs` binaries, zero backend storage credentials, and zero CE/EE branching in runtime containers.
- Enforce host mount safety invariants (`FUSE_SUPER_MAGIC`, distinct `st_dev`, `Writeback=false`, and CE `OpenCache=0`) automatically in `firecracker-agent` `hostready`, advertising eligible nodes via `fast-sandbox.io/juicefs-ready=true`.
- Deliver sub-80 ms total end-to-end sandbox creation overhead on new volumes (~62 ms clone + superblock stamp + hotplug + guest mount, ~32 ms on existing warm volumes) and >20,000 files/s bulk 4 KiB file creation on the default `juicefs-blk` tier without sacrificing cross-node `Pause -> Resume` filesystem integrity.
- Guarantee fail-closed `RWO`/`ROX` mutual exclusion across `Running` and `Paused` sandboxes (`409 VOLUME::IN_USE`) and prevent symlink-based `subPath` escapes inside the guest.

### Non-Goals

- **`ReadWriteMany` (`RWX`) multi-writer sharing**: Concurrent read-write mounting of a single `ext4` block image across multiple VMs corrupts filesystem metadata without a clustered filesystem; `RWX` is explicitly rejected in Phase 1.
- **JuiceFS multi-tenancy, quota enforcement, or per-request backend credentials**: Host JuiceFS is mounted once per node by the cluster operator; tenant isolation in Phase 1 relies on Kubernetes namespace directory scoping enforced by `opensandbox-server`.
- **Lifecycle management or tutorials for third-party JuiceFS backends**: Provisioning Redis/TiKV/PostgreSQL, S3/OSS buckets, or JuiceFS Enterprise clusters remains operator-owned.
- **`Full` memory-checkpoint snapshots (`CreateSandboxSnapshot(mode=Full)`) on sandboxes with attached volumes**: Capturing a `Full` cloneable snapshot of a VM with external `virtio-blk` drives is rejected in Phase 1 (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`) and deferred to Phase 2 coordinated `copy_file_range` disk forking (`Pause -> Resume` and `RootfsOnly` snapshots are supported in Phase 1).
- **`Volume.host` or `Volume.ossfs` backends on Fast Sandbox**: `host` and `ossfs` remain rejected on `fsb` in Phase 1.
- **Any `components/execd` or `components/ingress` modification**: Guest block discovery and `mount(2)` belong to the VM runtime layer, not the user-space execution daemon.

## Requirements

- **Zero cross-node split-brain on `Pause -> Resume`**: After `Fastlet` completes `Pause` on Node A, resuming the sandbox immediately on Node B with a cold local JuiceFS cache must see 100% of committed `ext4` blocks and pass `e2fsck -fn` cleanly.
- **No root-disk write-through on unmounted host paths**: Neither `firecracker-agent` nor `Fastlet` may create `.seeds/` or volume images if the host JuiceFS directory is unmounted or in `ENOTCONN` state (`st_dev` must differ from its parent directory and `statfs.Type` must equal `FUSE_SUPER_MAGIC`).
- **Host JuiceFS upgrade survivability**: Upgrading or reloading the host JuiceFS daemon via `/dev/fuse` fd handoff must not disconnect open `disk.ext4` file descriptors held by running Firecracker VMMs, and mounting JuiceFS inside `firecracker-runtime` or `Fastlet` Pod lifecycles must be prohibited.
- **Fail-closed pre-mount VM readiness and early cold-boot ordering**: `VMMEngine` must finish mounting all attached volumes via `fsb-guest-control` (`vsock:1234`, host `CID == 2`) *before* `EnsureSandbox` returns (and on `RootfsOnly` cold boot, before Guest PID 1 `cd`s into `WORKDIR` or launches `bootstrap.sh` / `execd` / `ENTRYPOINT`), while `FastPath.ResolveEndpoint` remains gated (`Ready=false`) until all sandbox actions complete.
- **Triple-layer `ROX` write protection**: `ReadOnlyMany` attachments must enforce read-only semantics at the host bind mount (`MS_RDONLY`), the Firecracker VMM drive (`is_read_only: true`), and the guest `ext4` mount (`-o ro,noload`).
- **Host page-cache bounding**: `Fastlet` must evict duplicate host page cache (`POSIX_FADV_DONTNEED`) after boundary `fdatasync` calls so guest + host double caching cannot trigger `Fastlet` Pod `memcg` OOM kills.

## Proposal

### Storage relationship topology

The topology below maps how a persistent `Volume.pvc` (`disk.ext4`) flows across all five storage boundaries — from remote object storage and the host `systemd` JuiceFS mount, through `Fastlet`'s single-file Jail bind-mount and Firecracker's VirtIO-PCI block layer, into the guest kernel's two-stage `ext4` + `subPath` VFS tree — while staying completely decoupled from the local `stateRoot` rootfs (`/dev/vda`):

```mermaid
flowchart TB
    subgraph L5["5. Guest MicroVM Linux VFS (Firecracker Guest Kernel)"]
        GUser["User MountPath: /mnt/workspace (Agent / git / uv / SQLite / inotify / execd)"]
        GStage["Staging Root: /.fast/volumes/<fsUuid>/ (ext4 dcache + icache + Page Cache)"]
        GVdb["PCI Block Device: /dev/vdb (matched by raw ext4 superblock UUIDv5)"]
        GCtrl["fsb-guest-control (root helper on virtio-vsock:1234, accepts host CID 2 only)"]
        GRoot["Guest Rootfs: / (mounted from /dev/vda, isolated from persistent volume)"]
    end

    subgraph L4["4. Jailed Firecracker VMM (--enable-pci, v1.17.0+, private CLONE_NEWNS + chroot)"]
        FCVol["Jail File Stub: /volumes/vol-0.img (PUT /drives/vol_0, io_engine=Sync, Unsafe or Writeback)"]
        FCVsock["Jail VSock UDS: /guest-control.sock (PUT /vsock guest_cid=3 <-> port 1234)"]
        FCRoot["Jail Rootfs Drive: /rootfs.img (PUT /drives/rootfs -> /dev/vda)"]
    end

    subgraph L3["3. KVM Host Local Storage & Fastlet Container"]
        StateRoot["Host Local XFS stateRoot: /var/lib/fast-sandbox/firecracker (Golden cache + jails/<uid>/root/)"]
        Fastlet["Fastlet Container (mounts /var/lib/fast-sandbox/juicefs with HostToContainer propagation)"]
        NVMeCache["Host Local NVMe Cache: /var/lib/fast-sandbox/juicefs-cache (--free-space-ratio=0.15)"]
    end

    subgraph L2["2. Host Shared JuiceFS FUSE Mount (/var/lib/fast-sandbox/juicefs, systemd CE or EE, writeback=false)"]
        Seeds[".seeds/ext4-{1Gi..50Gi}.seed (read-only pre-formatted ext4 with metadata_csum_seed)"]
        ClaimImg["volumes/<ns>/<claimName>/disk.ext4 (single host inode, sparse ext4 image stamped with UUIDv5)"]
        ClaimMeta["volumes/<ns>/<claimName>/{lock, meta.json, leases/rw.json, leases/ro-<uid>.json}"]
    end

    subgraph L1["1. Operator-Managed Remote Storage Backends"]
        MetaEngine["JuiceFS Metadata Engine (CE: TiKV / Redis / PG | EE: Raft Meta — slice map + distributed flock)"]
        ObjStore["JuiceFS Object Storage (S3 / OSS — 4 MiB compressed data blocks + optional EE Cache Group)"]
        ArtifactStore["Fast Sandbox Artifact Store (S3 / OCI — Golden templates & checkpoints, excludes disk.ext4)"]
    end

    Seeds -->|"1. copy_file_range O(1) ROW clone + Go UUIDv5 stamp"| ClaimImg
    ClaimImg <-->|"FUSE 4 MiB slice I/O + boundary fdatasync"| NVMeCache
    ClaimImg <-->|"Single-inode metadata txns"| MetaEngine
    ClaimMeta <-->|"Distributed BSD flock + persistent lease"| MetaEngine
    NVMeCache <-->|"Block PUT / GET"| ObjStore

    ClaimImg -->|"2. HostToContainer view"| Fastlet
    Fastlet -->|"3. Pre-jailer single-file MS_BIND (+ MS_RDONLY if ROX)"| FCVol
    Fastlet -->|"CONNECT 1234 (mount_volumes)"| FCVsock
    FCVsock -->|"virtio-vsock (host CID 2)"| GCtrl
    ArtifactStore -->|"DART / OverlayBD pull"| StateRoot
    StateRoot -->|"XFS reflink CoW or ublk"| FCRoot

    FCRoot -->|"virtio-blk root drive"| GRoot
    FCVol -->|"4. VirtIO-PCI drive attach"| GVdb
    GCtrl -.->|"PCI rescan + superblock UUID match"| GVdb
    GVdb -->|"5. Tier-1 mount: ext4 (rw,commit=30 | ro,noload)"| GStage
    GStage -->|"6. Tier-2 subPath & mountPath: os.OpenRoot checks + fd MS_BIND (+ MS_RDONLY)"| GUser

    classDef guest fill:#E8F5E9,stroke:#2E7D32,stroke-width:2px,color:#1B5E20
    classDef vmm fill:#E3F2FD,stroke:#1565C0,stroke-width:2px,color:#0D47A1
    classDef host fill:#FFF8E1,stroke:#F57F17,stroke-width:2px,color:#E65100
    classDef jfs fill:#F3E5F5,stroke:#6A1B9A,stroke-width:2px,color:#4A148C
    classDef remote fill:#ECEFF1,stroke:#455A64,stroke-width:2px,color:#263238

    class GUser,GStage,GVdb,GCtrl,GRoot guest
    class FCVol,FCVsock,FCRoot vmm
    class StateRoot,Fastlet,NVMeCache host
    class Seeds,ClaimImg,ClaimMeta jfs
    class MetaEngine,ObjStore,ArtifactStore remote
```

### Sandbox creation and volume mount sequence

Creating a volume-attached sandbox executes host lease acquisition, zero-copy provisioning, pre-jail single-file `MS_BIND`, VirtIO-PCI drive attachment, and two-stage guest mounting **entirely inside `VMMEngine` over `fsb-guest-control` (`vsock:1234`, host `CID == 2`)** before network/egress activation or user workload execution (`components/execd` remains untouched):

```mermaid
sequenceDiagram
    autonumber
    participant C as SDK / Caller
    participant S as OpenSandbox Server
    participant FP as FastPath / Sandbox CR
    participant FL as Fastlet + VMMEngine
    participant JFS as Host JuiceFS Mount
    participant FC as Jailed Firecracker VMM
    participant GC as Guest fsb-guest-control (vsock:1234)

    C->>S: POST /v1/sandboxes (templateId, volumes=[pvc: ws-1, mountPath: /mnt/workspace, subPath: repo-a])
    S->>S: PoolCRReader check (runtime=firecracker + juicefs) & RWO/ROX validation
    S->>S: Derive deterministic fsUuid = uuid5(NS, "namespace/ws-1")
    S->>FP: CreateSandbox(volumes=[{claim: ws-1, fsUuid, Unsafe, mounts: [/mnt/workspace, repo-a]}])
    FP->>FL: Persist Sandbox CR & dispatch CreateSandbox (ResolveEndpoint gated: Ready=false)

    FL->>JFS: Non-blocking flock(lock, LOCK_EX or LOCK_SH) + inspect leases/
    alt Conflicting active or Paused lease exists (verified live via flock or NodeJanitor uncached K8s GET)
        JFS-->>FL: Lease conflict
        FL-->>S: AlreadyExists (REASON_VOLUME_IN_USE)
        S-->>C: 409 Conflict (VOLUME::IN_USE)
    else Lease acquired (or orphaned dead-CR lease reclaimed via NodeJanitor)
        alt First creation (createIfNotExists=true and disk.ext4 absent)
            FL->>JFS: copy_file_range(.seeds/ext4-20Gi.seed -> disk.ext4.tmp) (0 S3 PUTs)
            FL->>JFS: Pure-Go overwrite superblock s_uuid (+0x68) & s_checksum (+0x3FC, ^CRC32C), fdatasync, write meta.json, rename -> disk.ext4
        else Existing volume
            FL->>JFS: Validate sizeBytes & fsUuid; bump meta.json.volumeEpoch (if RWO)
        end
        FL->>JFS: Write leases/rw.json (or leases/ro-<sandboxUID>.json) & fdatasync
    end

    FL->>FL: Pre-jailer single-file MS_BIND: disk.ext4 -> jailRoot/volumes/vol-0.img (+ MS_RDONLY if ROX)
    FL->>FC: Spawn jailer (unshare CLONE_NEWNS + chroot) & firecracker --enable-pci
    alt Golden Template Restore
        FL->>FC: PUT /snapshot/load + PATCH /vm (Resumed)
        FL->>GC: SyncGuestClock (settime, <1 ms) before volume mount to avoid s.mu contention
        FL->>FC: PUT /drives/vol_0 {path_on_host: "/volumes/vol-0.img", io_engine: "Sync", cache_type: "Unsafe"}
    else RootfsOnly Cold Boot
        FL->>FC: Pre-boot PUT /drives/vol_0 + PUT /vsock + boot_args+="fsb.vol_init=1" -> InstanceStart
        Note over GC: Guest PID 1 starts fsb-guest-control & pauses on /run/fsb-boot-mounts.ready before cd WORKDIR / execd
    end

    FL->>GC: CONNECT 1234 over guest-control.sock -> mount_volumes(epoch, volumes=[{fsUuid, needsRecovery, mounts}])
    GC->>GC: Echo 1 > /sys/bus/pci/rescan, ensure /dev/vd[b-z], read offset 1024 superblock matching fsUuid
    GC->>GC: Optional in-guest e2fsck -fp (if needsRecovery) + Tier-1 mount: ext4 /dev/vdb -> /.fast/volumes/<fsUuid>
    GC->>GC: Tier-2 mount: os.OpenRoot validate/mkdir subPath & mountPath -> fd MS_BIND onto /mnt/workspace (+ MS_RDONLY if ROX)
    alt Any mount step fails
        GC->>GC: Reverse-order umount(/mnt/workspace, /.fast/volumes/<fsUuid>)
        GC-->>FL: Error response -> VMMEngine kills VMM, detaches jail bind & releases lease
        FL-->>S: FailedPrecondition
        S-->>C: 400 / 500 Create Failed
    else All volumes mounted
        GC->>GC: On cold boot (fsb.vol_init=1), touch /run/fsb-boot-mounts.ready to unblock Guest PID 1 (WORKDIR & execd)
        GC-->>FL: mount_volumes OK
        FL->>FL: Complete sandbox.data-plane-ready (activate egress + optional OSEP-0035 runtime-init)
        FL-->>FP: Aggregate Ready = true (open ResolveEndpoint routing)
        FP-->>S: SandboxInfo (Ready = true)
        S-->>C: 201 Created (or 202 Pending converging asynchronously)
    end
```

### Sandbox deletion, volume flush, unmount, and cleanup sequence

Deleting a sandbox enforces a strict six-step teardown barrier — **revoke route → bounded in-guest `quiesce_volumes(unmount)` via `vsock:1234` (flush guest page cache & JBD2 journal to `virtio-blk` before VMM exit, marking `needsRecovery=true` on timeout) → terminate VMM → host `fdatasync` + `POSIX_FADV_DONTNEED` → detach `Fastlet` Jail `MS_BIND` (`MNT_DETACH`) before `RemoveAll` → release lease/`flock` & conditionally reclaim ephemeral claims**:

```mermaid
sequenceDiagram
    autonumber
    participant C as SDK / TTL Sweeper
    participant S as OpenSandbox Server
    participant FP as FastPath / Controller
    participant FL as Fastlet + VMMEngine
    participant GC as Guest fsb-guest-control (vsock:1234)
    participant FC as Jailed Firecracker VMM
    participant JFS as Host JuiceFS Mount
    participant Obj as Metadata + Object Storage

    C->>S: DELETE /v1/sandboxes/{id} (or Sandbox TTL expiration)
    S->>FP: DeleteSandbox(namespace, id)
    FP->>FL: Mark Terminating, revoke ResolveEndpoint route & run egress REMOVE_BINDING

    alt Volume attached in RWO (read-write) mode
        FL->>GC: Bounded quiesce_volumes(action="unmount", timeout=5s) over guest-control.sock
        alt Guest responds within 5s
            GC->>GC: Detach Tier-2 mountPath, syncfs() + umount (or remount,ro + FIFREEZE) /.fast/volumes/*
            GC-->>FL: Guest dirty pages & ext4 journal flushed over virtio-blk
        else Guest unresponsive / timeout
            FL->>JFS: Mark meta.json.needsRecovery = true (triggers in-guest e2fsck -fp on next RWO attach)
        end
    end

    FL->>FC: Stop Firecracker VMM process (SIGTERM / process exit)
    Note over FC: Guest vCPUs halt (no further block writes); kernel auto-destroys VMM private CLONE_NEWNS mounts

    alt Volume attached in RWO (read-write) mode
        FL->>JFS: fdatasync(volFd) on open disk.ext4 descriptor
        JFS->>Obj: Upload remaining dirty 4 MiB slices & commit metadata transaction
        Obj-->>JFS: Durable ACK
        FL->>JFS: posix_fadvise(volFd, 0, 0, POSIX_FADV_DONTNEED) & close(volFd)
    else Volume attached in ROX (read-only) mode
        FL->>JFS: posix_fadvise(volFd, 0, 0, POSIX_FADV_DONTNEED) & close(volFd)
    end

    FL->>FL: umount2(jailRoot/volumes/vol-0.img, MNT_DETACH) in Fastlet mntns (prevents EBUSY)
    FL->>FL: os.RemoveAll(jailRoot) to reclaim local stateRoot directory

    FL->>JFS: Acquire brief LOCK_EX on leases/.ctl.lock & remove leases/rw.json (or ro-<sandboxUID>.json)
    alt deleteOnSandboxTermination == true AND createdBySandboxUID == sandbox.UID AND leases/ is empty
        FL->>JFS: Atomic rename <claimDir> -> .deleting-<claimName>-<uid> & os.RemoveAll
        JFS->>Obj: Unlink inode & asynchronously reclaim object-storage slices
        FL->>JFS: Close lock fd & remove .deleting directory
    else Retain persistent volume (default, pre-existing claim, or active ROX readers remain)
        FL->>JFS: Close lock fd (releases distributed flock; disk.ext4 stays ready for cross-node attach)
    end

    FL-->>FP: Sandbox terminated & volume cleaned up
    FP-->>S: Delete complete
    S-->>C: 204 No Content
```

> **Note on `Pause` vs `Delete` teardown**: Because guest `ext4` mounts use `commit=30` and `cache_type: "Unsafe"`, host `fdatasync(volFd)` alone cannot flush dirty pages still resident in the guest kernel's page cache. Before `Pause` (manual or [OSEP-0024](0024-auto-pause-and-wake-on-access-for-fast-sandbox.md) idle auto-pause) calls `PATCH /vm (Paused)`, `VMMEngine` invokes `quiesce_volumes(action="freeze", leaseMillis=15000)` over `vsock:1234` (`FIFREEZE` on each RW `/.fast/volumes/<fsUuid>`, keeping guest file descriptors open while flushing dirty pages and checkpointing the JBD2 journal to `virtio-blk`), captures `memory.snap`, runs host `fdatasync(volFd)` + `POSIX_FADV_DONTNEED`, detaches `jailRoot/volumes/*`, and **retains** `leases/rw.json` (or `leases/ro-<sandboxUID>.json`) stamped with `state: "Paused"` and `volumeEpoch` (guaranteeing clean `e2fsck -fn` and zero data loss even on `Pause -> Delete`, while `Resume` issues `quiesce_volumes(action="thaw")` right after `SyncGuestClock`).

### Contract summary

| Layer | Owner | Responsibility in This OSEP |
| --- | --- | --- |
| Host JuiceFS mount | Cluster operator (`systemd` recommended) | Mounts CE (`>= v1.2.1`) or EE (`>= v5.1+`) at `runtime.juicefs.mountPath` (default `/var/lib/fast-sandbox/juicefs`) with `writeback=false` and CE `--open-cache=0` |
| Node admission & seeds | `firecracker-agent` (`fast-sandbox`) | Runs `CheckJuiceFSMount` (`FUSE_SUPER_MAGIC`, distinct `st_dev`, `.jfs.config`/`.config` flag audit, `copy_file_range` probe, `.seeds/` init) and manages node label `fast-sandbox.io/juicefs-ready=true` |
| Public API & pool check | `opensandbox-server` (`schema.py`, `cr_reader.py`, `create_mapping.py`, `constants.py`, `config.py`) | Accepts `Volume.pvc` (`RWO`/`ROX`) on `fsb` Firecracker pools advertising `juicefs`, scopes `OSEP-0003` with block-volume `RWO`/`ROX` lease error codes (`VOLUME::IN_USE`, `VOLUME::CAPACITY_MISMATCH`), computes deterministic `UUIDv5`, and emits a single authoritative `FastPath` `volumes[]` spec (zero `ActionBinding` duplication) |
| Block image & VMM lifecycle | `Fastlet` + `VMMEngine` + `NodeJanitor` (`fast-sandbox`) | Enforces `flock` + `leases/` + `volumeEpoch` (including same-Pod `Fastlet` restart `flock`/`volFd` re-adoption and zero-delay `NodeJanitor` uncached K8s `GET` reclamation on `Paused` delete), clones `.seeds/` via `copy_file_range`, stamps `ext4` `UUIDv5` + `^CRC32C`, pre-binds into `jailRoot/volumes/`, invokes `PUT /drives`, serializes `SyncGuestClock` -> `vsock` mount/quiesce, and runs boundary `fdatasync` + `FADV_DONTNEED` |
| Guest filesystem mount & quiesce | `fsb-guest-control` + `sandbox-init` (`fast-sandbox`) | Receives `mount_volumes` and `quiesce_volumes` (`freeze`/`thaw`/`unmount`) over private `virtio-vsock:1234` (host `CID == 2`, dynamic `ServeOne` deadline), rescans PCI, matches `/dev/vd[b-z]` raw `ext4` superblock UUID in pure Go, runs in-guest `e2fsck -fp` when `needsRecovery` is set, mounts/freezes/flushes `/.fast/volumes/<fsUuid>`, and validates `subPath` & `mountPath` via `os.OpenRoot` (`components/execd` untouched) |

### Phase 0 bare-metal KVM benchmark evidence

Before drafting this OSEP, all nine functional, small-file, and lifecycle gates were verified on a bare-metal KVM host running the two-node `fast-sandbox` integration environment (standalone harness submitted in companion [PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593), `scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`, to land before advancing this OSEP past `draft`) with JuiceFS CE `v1.3.0` (`--block-size 4096`) backed by Redis + RustFS S3 and a PCI-enabled Firecracker build (`opensandbox-group/fast-sandbox#261`) on a `4 GiB` volume (`5,000 × 4 KiB` small files with full SHA-256 verification + `200` explicit `fsync`s):

| Stage / Metric | Host Direct JuiceFS POSIX | **Firecracker `virtio-blk` (`juicefs-blk` Default)** | Firecracker `virtio-blk` (`juicefs-blk-sync`) |
| --- | --- | --- | --- |
| `copy_file_range` `4 GiB` Seed Clone + Raw `UUIDv5` / `^CRC32C` Stamp | — | **`25 ms` (`0` S3 PUTs) + `5.28–7.25 ms` stamp** | `25 ms` (`0` S3 PUTs) + `5.28–7.25 ms` stamp |
| Firecracker `PUT /drives` + `vsock` In-Guest PCI Rescan & `subPath` Mount | — | **`8.27 ms` + `21.99 ms` (`in_guest=21.51 ms`, `30.26 ms` total)** | `8.27 ms` + `21.99 ms` |
| Bulk Create (`5,000 × 4 KiB` files) | `15,543.1 ms` (`321.7 files/s`) | **`185.1 ms` (`27,016.9 files/s`, ~84x)** | `163.9 ms` (`30,500.6 files/s`) |
| Warm `stat` Traversal (`5,000` files) | `63.1 ms` (`79,279 ops/s`) | **`15.9 ms` (`314,645 ops/s`, ~4.0x)** | `15.9 ms` (`315,397 ops/s`) |
| Full `4 KiB` Small-File Read + SHA-256 (`5,000` files) | `1,155.5 ms` (`4,327.2 files/s`) | **`126.7 ms` (`39,462.1 files/s`, ~9.1x)** | `127.8 ms` (`39,138.3 files/s`) |
| Explicit `fsync` Latency (`200` ops) | `3.137 ms/op` | **`0.371 ms/op` (~8.5x)** | `6.044 ms/op` |
| FUSE Operations (`fuse.ops`) | `52,799` | **`7,947` (-84.9%)** | `2,597` |
| Metadata Engine Transactions (`meta.txn`) / S3 `PUT`s | `31,939` / `5,200` | **`18` (-99.94%) / `18` (-99.65%)** | `605` / `617` |
| Lifecycle Boundary `fdatasync` + `FADV_DONTNEED` (`4 MiB` vs `1 MiB` block) | — | **`34 ms` at `4 MiB` default** (`191 ms` at `1 MiB`) | `0 ms` (already flushed) |
| Live Smooth Hot-Upgrade (`juicefs mount -d` `/dev/fuse` fd handoff, per-op `fdatasync` + `FADV_DONTNEED`) | — | **`426` forced-backend live ops, `0` errors, `3,617` FUSE ops on new PID (`273.8 ms` handoff peak)** | — |

**End-to-end sandbox lifecycle overhead (`Create` / `Pause` / `Resume` / `Delete` on a `4 GiB` `juicefs-blk` volume over `virtio-vsock`)**:

| Lifecycle Chain | Volume Overhead Delta (`Δ`) | Per-Step Breakdown | Baseline VMM / Sandbox Reference |
| --- | --- | --- | --- |
| **`Create` (First-Time New Volume)** | **`+78.59 ms`** | `lease=16.52 ms` + `copy_file_range=25.92 ms` (`0` S3 PUTs) + `raw_sb_uuid_crc32c=5.28 ms` + `prebind=0.61 ms` + `PUT /drives=8.27 ms` + `vsock_mount_rpc=21.99 ms` (`in_guest=21.51 ms`) | Sandbox E2E Create (no volume): `1,550 ms` (`+5.1%`) |
| **`Create` (Existing Volume — Warm Cache)** | **`+32.00 ms`** | `lease=10.01 ms` + `prebind=0.61 ms` + `PUT /drives=8.27 ms` + `vsock_mount_rpc=13.11 ms` | Sandbox E2E Create (no volume): `1,550 ms` (`+2.1%`) |
| **`Create` (Existing Volume — Cross-Node Cold Cache)** | **`+52.25 ms`** | `lease=13.92 ms` + `prebind=0.61 ms` + `PUT /drives=12.03 ms` + `vsock_mount_rpc=25.69 ms` | Sandbox E2E Create (no volume): `1,550 ms` (`+3.4%`) |
| **`Pause` (`FIFREEZE` + Host `fdatasync`, `500 × 4 KiB` = `2 MiB` dirty + open un-`fsync`ed fd)** | **`+35.09 ms`** | `vsock_fifreeze_rpc=27.73 ms` (`in_guest=27.18 ms`) + `host_fdatasync_and_paused_lease=7.36 ms` (immediate cold-cache `e2fsck -fn` PASS) | Firecracker `Paused` + `snapshot/create`: `641.58 ms` (`+5.5%`) |
| **`Resume` (Cross-Node Cold Cache, zero `PUT /drives` / `mount`)** | **`+46.43 ms`** (`~27.6 ms` pure thaw) | `lease_epoch=26.01 ms` + `prebind=0.61 ms` + `vsock_fithaw_and_cold_verify=19.81 ms` (`in_guest_fithaw=0.49 ms`; includes cold-fetching & SHA-256 verifying `500` pre-pause files + open-fd append) | Firecracker `snapshot/load` + `Resumed`: `29.84 ms` |
| **`Delete` (Pre-Stop `syncfs+umount` + Host `fdatasync`, `100 × 4 KiB` = `400 KiB` un-`fsync`ed `commit=30` dirty pages)** | **`+20.82 ms`** | `vsock_quiesce_unmount_rpc=19.67 ms` (`in_guest=13.37 ms`) + `host_fdatasync_and_lease_release=1.15 ms` (post-delete cold `e2fsck -fn` + `debugfs` durability PASS) | Firecracker VMM `SIGTERM` exit: `61.40 ms` |

### Notes/Constraints/Caveats

- **Stock `4 MiB` JuiceFS `--block-size` is optimal**: Bare-metal KVM testing compared `--block-size 1024` (`1 MiB`) against JuiceFS's default `--block-size 4096` (`4 MiB`). Small-file throughput inside the guest was identical, while boundary `fdatasync` on `4 MiB` blocks completed `5.5x` faster (`34–35 ms` / `18–21` S3 PUTs vs `191 ms` / `68` S3 PUTs). Operators do not need to reformat existing `4 MiB`-block JuiceFS volumes.
- **Durability contract of `juicefs-blk` vs `juicefs-blk-sync`**: Under the default `juicefs-blk` class (`cache_type: "Unsafe"`), guest `fsync()` calls commit into guest/host kernel page cache during normal execution and become durable in object storage at clean lifecycle transitions (`Pause`, `Stop`, `Delete`) plus periodic Linux writeback. An ungraceful bare-metal host kernel panic or power loss can lose recent seconds of in-flight writes (analogous to `ext4` delayed allocation without battery-backed cache), though cross-node `Pause -> Resume` is 100% durable because `Pause` blocks on host `fdatasync(fd)`. Workloads requiring crash durability against sudden host power failure on every transaction (e.g., financial ledgers or critical SQLite WALs) can select `storageClass: "juicefs-blk-sync"` (`cache_type: "Writeback"`).
- **Per-sandbox drive limit and immutable volume size**: Phase 1 caps `volumes[]` on `fsb` at **8 `Volume.pvc` mounts per sandbox** (`/dev/vdb` through `/dev/vdi`, leaving ample PCI slots within Firecracker's 32-device PCI bus). Once a `claimName` is provisioned, its `disk.ext4` capacity is fixed; if a subsequent request specifies `createIfNotExists: true` with a *larger* `storage` hint than `meta.json.sizeBytes`, `Fastlet` rejects the request with `400 VOLUME::CAPACITY_MISMATCH` rather than silently mounting a smaller disk (omitting `storage` or specifying `<= meta.json.sizeBytes` succeeds).
- **Multiple mounts of the same `claimName` within one sandbox**: Matching `KubernetesService` (`kubernetes_service.py`), a single sandbox may mount different `subPath` directories of the same `claimName` at multiple `mountPath` targets (provided `createIfNotExists`, `deleteOnSandboxTermination`, and `storageClass` match across entries): `opensandbox-server` deduplicates `FastPath` `volumes[]` to **one** `SandboxVolume` (`virtio-blk` drive) per `claimName` (read-write if any entry has `readOnly: false`, else read-only) carrying all requested `mounts[]` targets so `fsb-guest-control` bind-mounts each `subPath` (re-applying `MS_RDONLY` on read-only `mountPath` entries even when the underlying drive is RW).

### Risks and Mitigations

- **Host JuiceFS `--writeback` or CE `--open-cache > 0` causing cross-node `ext4` corruption**: Mitigated by code, not documentation alone — `CheckJuiceFSMount` parses `.jfs.config` / `.config` on the mount root and refuses to mark the node `fast-sandbox.io/juicefs-ready=true` whenever `Writeback == true` or (on CE) `OpenCache > 0`.
- **Host JuiceFS daemon OOM kill or Pod-lifecycle coupling**: Embedding JuiceFS inside `firecracker-runtime` or `Fastlet` Pods is prohibited; the reference `systemd` unit runs with `OOMScoreAdjust=-999`, bounded `MemoryMax` + `GOMEMLIMIT` (on CE), and `Before=kubelet.service`, while `helm` chart documentation raises `nodeReadiness.minMemory` to `6GiB–8GiB` when `runtime.juicefs.enabled=true`.
- **Local NVMe cache starving `stateRoot` (`minFree: 10GiB`)**: When JuiceFS `--cache-dir` shares a disk with `runtime.stateRoot`, operators configure explicit `--cache-size` alongside `--free-space-ratio=0.15` so JuiceFS LRU eviction triggers well above `firecracker-agent`'s `10GiB` readiness floor.
- **JuiceFS CE local background compaction noisy-neighbor spikes**: Using `juicefs-blk` (`cache_type: "Unsafe"`) coalesces random 4 KiB guest writes into contiguous slices before hitting object storage (`18` S3 PUTs / `18` metadata transactions vs `5,200` PUTs / `31,939` transactions on direct POSIX), eliminating >99.6% of small-slice fragmentation at the source; operators running heavy random-overwrite workloads on CE can offload `juicefs gc --compact` to non-compute maintenance hosts or adopt JuiceFS EE centralized compaction workers.
- **Malicious symlink inside a pre-existing volume or custom guest rootfs escaping onto protected guest paths**: `fsb-guest-control` resolves and creates `subPath` strictly inside `os.OpenRoot("/.fast/volumes/<fsUuid>")` **and** resolves/creates `target.MountPath` strictly inside `os.OpenRoot("/")`, re-verifying the canonical target path against reserved guest prefixes (`/`, `/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`) before bind-mounting `/proc/self/fd/<srcFd>` onto `/proc/self/fd/<dstFd>`.
- **Crafted `ext4` block image attacking privileged host userspace tools (`libext2fs`)**: Once `disk.ext4` has been exposed to any microVM, neither host `Fastlet` nor `NodeJanitor` ever mounts it or runs `e2fsck`/`resize2fs` on the host (offline `resize2fs` runs solely on freshly cloned, never-mounted trusted `.seeds/` files during initial creation); post-crash filesystem checks (`e2fsck -fp` / kernel JBD2 replay) execute strictly inside the target Firecracker microVM via `fsb-guest-control`.

## Design Details

### 1. Pure consumer boundary and host JuiceFS daemon model (CE and EE)

OpenSandbox and `fast-sandbox` adopt the same storage ownership boundary established in `docs/architecture/fast-sandbox/storage.md` for `stateRoot` and S3 artifact stores: **the platform consumes a pre-mounted host directory (`runtime.juicefs.mountPath`, default `/var/lib/fast-sandbox/juicefs`) and never provisions, upgrades, or holds credentials for the underlying JuiceFS metadata engine or object store**.

#### Host daemon operational contract

| Requirement | Community Edition (`CE >= v1.2.1`) | Enterprise Edition (`EE >= v5.1+`) | Enforcement |
| --- | --- | --- | --- |
| Write mode | `writeback=false` (default; omit `--writeback`) | `writeback=false` (default; omit `--writeback`) | Verified by `CheckJuiceFSMount` via `.jfs.config` / `.config` |
| Cross-node cache coherence | `--open-cache=0` (default; never set `> 0`) | Server-pushed active cache invalidation (`--open-cache=0` recommended) | Verified by `CheckJuiceFSMount` (`OpenCache == 0` when CE config present) |
| Daemon lifecycle | Standalone host `systemd` unit (`juicefs mount -d`); reload via `juicefs mount -d` `/dev/fuse` fd handoff | Standalone host `systemd` unit (`jfsmount`); reload via smooth fd handoff or `kubectl jfs upgrade` | Never co-located in `firecracker-runtime` or `Fastlet` Pods |
| Memory isolation | `OOMScoreAdjust=-999`, `GOMEMLIMIT` (`~0.75 × MemoryMax`), `bdi/max_ratio=15` | `OOMScoreAdjust=-999`, bounded `MemoryMax`, `bdi/max_ratio=15` | Node `minMemory` raised to `6GiB–8GiB` |
| Crash self-healing | `ExecStartPre` checks `! stat <mountPath>` (`ENOTCONN`) -> `umount -l` before remounting; `HostToContainer` propagation heals live `Fastlet` Pods automatically | Identical `ExecStartPre` `ENOTCONN` cleanup + `HostToContainer` propagation | `CheckJuiceFSMount` withdraws `juicefs-ready` label while unhealthy |

#### Automated node admission (`CheckJuiceFSMount` in `firecracker-agent`)

When `juicefs.mountPath` is configured in `agent.yaml`, `firecracker-agent`'s `hostready` loop runs `CheckJuiceFSMount` on startup and every readiness interval:

1. **Active FUSE mount verification**: Calls `unix.Statfs(mountPath)` and `os.Stat` on both `mountPath` and `filepath.Dir(mountPath)`. Requires `statfs.Type == 0x65735546` (`FUSE_SUPER_MAGIC`) and `st_mp.Dev != st_parent.Dev` (preventing silent writes to the host root disk when unmounted or `ENOTCONN`).
2. **Client flag audit**: Probes `filepath.Join(mountPath, ".jfs.config")` then `filepath.Join(mountPath, ".config")` (covering JuiceFS CE `v1.2+` `--prefix-internal` defaults as well as older CE and EE layouts). Because JuiceFS CE serializes `vfs.Config` with nested `Chunk.Writeback` and `Meta.OpenCache` fields, `CheckJuiceFSMount` reads `Chunk.Writeback` (falling back to top-level `Writeback`) and `Meta.OpenCache` (falling back to top-level `OpenCache`), rejecting readiness with an actionable diagnostic if `Writeback == true` or (when CE fields are present without EE active invalidation) `OpenCache > 0`.
3. **Seed pool initialization and `copy_file_range` probe**: Under an advisory `flock` on `<mountPath>/.seeds/.init.lock`, ensures `<mountPath>/.seeds/` contains read-only sparse `ext4` seed files for configured standard tiers (e.g., `1Gi`, `10Gi`, `20Gi`, `50Gi`, formatted once with `mkfs.ext4 -F -m 0 -O metadata_csum,metadata_csum_seed -E lazy_itable_init=1,lazy_journal_init=1` and atomically renamed from `.tmp`), and verifies a 4 KiB `unix.CopyFileRange` probe succeeds.
4. **Node scheduling label**: Publishes `fast-sandbox.io/juicefs-ready=true` on the Kubernetes `Node` object when all checks pass, and removes the label (without tearing down `fast-sandbox.io/firecracker-node=true` for non-volume pools) whenever the mount becomes unhealthy.

### 2. Public API mapping on Volume.pvc (OpenAPI and opensandbox-server)

#### OpenAPI contract (`specs/sandbox-lifecycle.yml`) and request schema (`api/schema.py`)

No new request structs or fields are added to `specs/sandbox-lifecycle.yml`:

- Update description prose on `PVC` (`specs/sandbox-lifecycle.yml`) and `CreateSandboxRequest.template_id` (`api/schema.py`) to document Fast Sandbox (`fsb`) behavior:
  - In `schema.py`, remove `"volumes": self.volumes is not None` from `CreateSandboxRequest.validate_source_and_entrypoint`'s `templateId` static conflict map. Because attached data volumes are mounted outside the Golden rootfs (`/dev/vda`) by `fsb-guest-control` after snapshot load, they do not mutate the Golden template's baked rootfs shape.
  - Backend-specific restrictions (`Volume.pvc` supported on `juicefs`-enabled `fsb` pools; `Volume.host` and `Volume.ossfs` rejected with `400 FSB::API_NOT_SUPPORTED`) remain enforced authoritatively in `create_mapping.py`.
- Scoped refinement of [OSEP-0003](0003-volume-and-volumebinding-support.md) non-goals and new server surface: while `OSEP-0003` left cross-sandbox locking out of scope for directory/CSI container mounts, raw `ext4` block images on `fsb` physically require single-writer / multi-reader fencing to prevent filesystem corruption. `opensandbox-server` therefore adds `SandboxErrorCodes.VOLUME_IN_USE = "VOLUME::IN_USE"` (`409 Conflict`) and `SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH = "VOLUME::CAPACITY_MISMATCH"` (`400 Bad Request`) in `services/constants.py`, plus `[storage].fsb_volume_max_size = "200Gi"` (paired with existing `[storage].volume_default_size`) in `config.py`.

#### `Volume.pvc` field semantics on Fast Sandbox

| Field | `fsb` Behavior | Validation / Error |
| --- | --- | --- |
| `pvc.claimName` | Maps to `<jfsMountPath>/volumes/<k8s-namespace>/<claimName>/` | Existing DNS-label regex (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, max 63 chars on `fsb` so path components stay compact) |
| `pvc.createIfNotExists` | `true` (default): clones `disk.ext4` from `.seeds/` on first use; `false`: requires existing `meta.json` + `disk.ext4` | Missing claim when `false` fails create with `404 VOLUME::PVC_NOT_FOUND` |
| `pvc.deleteOnSandboxTermination` | `true`: removes the claim directory on sandbox `Delete`/TTL expiry **only if** this sandbox created the claim (`meta.json.createdBySandboxUID == sandbox.UID`) | Conflicting flags across multiple `volumes[]` entries referencing the same `claimName` fail with `400 SANDBOX::INVALID_PARAMETER` |
| `pvc.storage` | Sparse `ext4` capacity (e.g., `"10Gi"`, `"20Gi"`); defaults to `[storage].volume_default_size` (`"1Gi"`) when omitted | Must be `>= 64Mi`, `<= [storage].fsb_volume_max_size` (default `"200Gi"`), whole MiB multiple; requesting `> existing sizeBytes` fails with `400 VOLUME::CAPACITY_MISMATCH` |
| `pvc.storageClass` | `null` / `""` / `"juicefs-blk"` -> `cache_type: "Unsafe"` + boundary `fdatasync`; `"juicefs-blk-sync"` -> `cache_type: "Writeback"` | Any other `storageClass` value fails fast with `400 SANDBOX::INVALID_PARAMETER` |
| `pvc.accessModes` & `readOnly` | `["ReadWriteOnce"]` (default when `readOnly: false`); `["ReadOnlyMany"]` (or omitted `accessModes` when `readOnly: true`) -> shared `ROX` reader lease | `"ReadWriteMany"` -> `400 SANDBOX::INVALID_PARAMETER`; `["ReadOnlyMany"]` with `readOnly: false` -> `400 SANDBOX::INVALID_PARAMETER` |
| `mountPath` & `subPath` | Mounted inside guest by `fsb-guest-control` (`vsock:1234`) | `mountPath` must be normalized absolute path, must not be `/` or collide with reserved guest paths (`/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`), and must be unique across `volumes[]` (re-verified canonically inside the guest via `os.OpenRoot("/")` against image symlinks); `subPath` must be relative without `..` |

#### Deterministic filesystem UUID derivation

`opensandbox-server` computes a deterministic RFC 4122 `UUIDv5` per `(namespace, claimName)` using a fixed constant namespace UUID (`FSB_VOLUME_UUID_NS = UUID("6f70656e-7361-6e64-626f-782d6a667331")`):

```python
fs_uuid = str(uuid.uuid5(FSB_VOLUME_UUID_NS, f"{namespace}/{claim_name}"))
```

Both `Fastlet` (which stamps `fs_uuid` into `disk.ext4`'s superblock on creation and verifies it on existing claims) and `fsb-guest-control` (which receives `fs_uuid` in `SandboxVolume` over `vsock:1234`) agree on the exact UUID without an extra pre-create RPC or mutable device-letter assumptions (`/dev/vdb` vs `/dev/vdc`).

### 3. Pool capability discovery via PoolCRReader

Extend `PoolSnapshot` in `server/opensandbox_server/services/fast_sandbox/cr_reader.py` (which already watches `sandboxpools.sandbox.fast.io/v1alpha2` in `O(1)` memory) with two new projected fields (`runtime` and `juicefs_volumes_enabled`):

```python
@dataclass(frozen=True)
class PoolSnapshot:
    name: str
    namespace: str
    runtime: str                       # NEW: spec.runtime (e.g. "firecracker", "container")
    is_resource_aware: bool
    resources: dict[str, str]
    action_handlers: tuple[str, ...]
    juicefs_volumes_enabled: bool      # NEW: True iff fastlet declares FAST_SANDBOX_JUICEFS_MOUNT_PATH
```

- When `request.volumes` is non-empty on `fsb`, `create_mapping.py` verifies `pool_snapshot.runtime == "firecracker"` and `pool_snapshot.juicefs_volumes_enabled` — returning HTTP `400 FSB::API_NOT_SUPPORTED` with an explicit diagnostic (`"SandboxPool '<name>' does not enable JuiceFS virtio-blk volumes"`) if either prerequisite is absent. Volume mounting does not depend on `runtime-init` being declared on the pool, and composes seamlessly before `runtime-init` when both are enabled.
- Source compatibility: `Volume.pvc` is accepted on **Golden Template creates** (templates built with PCI enabled and `mount_volumes`-capable `fsb-guest-control` on Firecracker `v1.17.0+`; legacy MMIO templates are rejected with `400`) and **`RootfsOnly` snapshot restores**, and rejected on **`Full` snapshot restores** (`400 FSB::API_NOT_SUPPORTED`) in Phase 1.

### 4. FastPath, Sandbox CRD, and Fastlet volume lifecycle

#### Additive `FastPath` v2 and `Sandbox` CRD schema (`fast-sandbox`)

Add `volumes` to `FastPath` `CreateSandboxRequest` and `Sandbox.spec.volumes` (`api/v1alpha2/sandbox_types.go`, immutable after creation, max 8 drives) as the single authoritative representation for both host provisioning and guest mounting:

```protobuf
message SandboxVolumeMount {
  string mount_path = 1;                   // normalized absolute guest path (e.g. "/mnt/workspace")
  string sub_path = 2;                     // optional relative subdirectory inside the volume
  bool read_only = 3;                      // per-mount read-only flag
}

message SandboxVolume {
  string name = 1;                         // unique DNS label per sandbox
  string claim_name = 2;                   // DNS label scoped to Sandbox.namespace
  string fs_uuid = 3;                      // deterministic UUIDv5
  int64 size_bytes = 4;                    // requested capacity in bytes
  bool read_only = 5;                      // drive-level: true => ROX shared reader; false => RWO exclusive writer
  bool create_if_not_exists = 6;
  bool delete_on_termination = 7;
  VolumeCacheMode cache_mode = 8;          // VOLUME_CACHE_UNSAFE (default) | VOLUME_CACHE_WRITEBACK
  repeated SandboxVolumeMount mounts = 9;  // 1..N guest mount targets backed by this drive
}
```

#### Host directory layout under `<jfsMountPath>`

```text
/var/lib/fast-sandbox/juicefs/
├── .seeds/
│   ├── .init.lock
│   └── ext4-{1Gi,10Gi,20Gi,50Gi}.seed     # pre-formatted with mkfs.ext4 -O metadata_csum_seed (0444)
└── volumes/
    └── <k8s-namespace>/
        └── <claimName>/
            ├── lock                       # distributed BSD flock (LOCK_EX for RWO, LOCK_SH for ROX)
            ├── meta.json                  # {"fsUuid":"...","sizeBytes":...,"volumeEpoch":3,"createdBySandboxUID":"...","autoDelete":false,"needsRecovery":false}
            ├── leases/
            │   ├── rw.json                # active or Paused RWO holder {"sandboxUID":"...","sandboxName":"...","node":"...","state":"Running","epoch":3,"updatedAt":"..."}
            │   └── ro-<sandboxUID>.json   # active or Paused ROX holders (0..N concurrent files when rw.json is absent)
            └── disk.ext4                  # sparse ext4 block image
```

#### Fast zero-copy provisioning (`copy_file_range` + pure-Go superblock UUID stamp)

When `create_if_not_exists` is `true` and `disk.ext4` does not exist:

1. **Seed selection or on-demand fallback**: If `.seeds/ext4-<exactSize>.seed` exists, `Fastlet` clones it into `disk.ext4.tmp` via `unix.CopyFileRange(seedFd, nil, dstFd, nil, sizeBytes, 0)` (~26 ms for 4 GiB, `0` S3 PUTs). For arbitrary sizes between seed tiers, `Fastlet` clones the largest seed `<= sizeBytes`, calls `os.Truncate(dstFd, sizeBytes)` + offline `resize2fs` on that freshly cloned, never-guest-mounted `.tmp` seed copy (or runs `mkfs.ext4 -F -m 0 -O metadata_csum,metadata_csum_seed -E lazy_itable_init=1,lazy_journal_init=1` for `< 1Gi` custom sizes). Once `disk.ext4` has been attached to any guest VM, host processes never run `resize2fs` or `e2fsck` on it.
2. **Pure-Go `UUIDv5` superblock stamp (`< 0.1 ms`)**: Because `.seeds/` images are formatted with `EXT4_FEATURE_RO_COMPAT_METADATA_CSUM` (`0x0400` in `s_feature_ro_compat` at `+0x64`) and `EXT4_FEATURE_INCOMPAT_CSUM_SEED` (`0x2000` in `s_feature_incompat` at `+0x60`, storing `s_checksum_seed` at superblock offset `+0x270`), block-group descriptor checksums remain anchored to the original seed checksum seed rather than `s_uuid`. `Fastlet` reads the 1024-byte (`0x400`-byte) `ext4` primary superblock at file offset `1024`, verifies magic `0xEF53` (`+0x38`) plus `INCOMPAT_CSUM_SEED` and `RO_COMPAT_METADATA_CSUM`, overwrites the 16-byte `s_uuid` (`+0x68`) with `fs_uuid`, recomputes little-endian `s_checksum` at `+0x3FC` using `^crc32.Checksum(sb[:0x3FC], crc32cTable)` (inverting Go `hash/crc32`'s post-XOR to match Linux `ext4`'s raw `crc32c(~0, sb, 0x3FC)`), `pwrite`s those 1024 bytes back, `fdatasync`s `disk.ext4.tmp`, writes `meta.json`, and atomically `rename`s `disk.ext4.tmp` -> `disk.ext4`.

#### Jail preparation and Firecracker VMM attachment across all three boot modes

Because `Fastlet` is a multi-threaded Go process (where Linux `setns(CLONE_NEWNS)` returns `EINVAL` due to shared `CLONE_FS`), `Fastlet` prepares volume bind-mounts inside `jailRoot/volumes/vol-<i>.img` **before** `jailer` spawns Firecracker (`jailer`'s `unshare(CLONE_NEWNS)` + `pivot_root` then inherits the file bind-mounts cleanly, and `removeJailRootDir` detaches `jailRoot/volumes/*` with `unix.Unmount(..., unix.MNT_DETACH)` prior to `os.RemoveAll`):

1. **Golden Template Restore (`VMMEngine.Restore` from template)**:
   - Pre-binds `disk.ext4` -> `jailRoot/volumes/vol-<i>.img` (`MS_BIND`, followed by `MS_BIND|MS_REMOUNT|MS_RDONLY` when `read_only == true`).
   - Launches Firecracker (`v1.17.0+`) with `--enable-pci`, executes `PUT /snapshot/load` (the Golden `vmstate`, which contains `/dev/vda`, `eth0`, and `vsock` `guest_cid: 3`), `PATCH /vm` (`Resumed`), and runs `SyncGuestClock` (`settime`, `< 1 ms`) **before** volume mounting so multi-second cold-cache journal replay or in-guest `e2fsck -fp` inside `mount_volumes` never holds `Service.mu` and stalls `SyncGuestClock`'s `5s` deadline.
   - Calls `PUT /drives/vol_<i>` (`path_on_host: "/volumes/vol-<i>.img"`, `is_root_device: false`, `is_read_only: vol.ReadOnly`, `io_engine: "Sync"`, `cache_type: "Unsafe" | "Writeback"`) over the jail's `api.sock` (~7 ms), then serially invokes `fsb-guest-control` `mount_volumes` over `guest-control.sock` (`vsock:1234`) before `VMMEngine.Restore` returns.
2. **`RootfsOnly` Cold Boot (`VMMEngine.Start`)**:
   - Pre-binds `jailRoot/volumes/vol-<i>.img`, configures `PUT /drives/vol_<i>` and `PUT /vsock` (`guest_cid: 3, uds_path: "guest-control.sock"`) alongside `/dev/vda` *before* `InstanceStart`, appends `fsb.vol_init=1` to kernel `boot_args` (only when `len(spec.Volumes) > 0`), starts the VM with `--enable-pci`, and delivers `mount_volumes` over `vsock:1234` as soon as `fsb-guest-control` comes online during early guest PID 1 boot.
3. **`Pause -> Resume` Checkpoint Restore (`VMMEngine.Restore` from sandbox checkpoint)**:
   - Pre-binds `disk.ext4` at the **exact same** `jailRoot/volumes/vol-<i>.img` path during `prepareRestoreJail` after verifying `meta.json.volumeEpoch` matches the checkpoint's recorded epoch.
   - Calls `PUT /snapshot/load` + `PATCH /vm` (`Resumed`) **without** calling `PUT /drives/vol_<i>` or `mount_volumes` again (because the paused VM's `vmstate` and guest RAM already hold the active PCI `virtio-blk` device and mounted VFS tree), runs `SyncGuestClock`, and serially invokes `quiesce_volumes(action="thaw")` (`FITHAW` on each RW `/.fast/volumes/<fsUuid>`) before returning.
4. **Same-Pod `Fastlet` Restart Adoption (`directvm.Coordinator.Recover`)**:
   - When a `Fastlet` process restarts in place (`internal/runtime/directvm/recovery.go`) while live Firecracker VMMs keep running, the Linux kernel closes the previous `Fastlet` process's `flock` and `volFd` descriptors. During `recoverActiveLocked`, `Coordinator.Recover` invokes `JuiceFSVolumeManager.RecoverSandboxVolumes` to re-acquire the non-blocking `flock` (`LOCK_EX` for `RWO`, `LOCK_SH` for `ROX`), verify `meta.json.volumeEpoch` matches the persisted instance record, and re-open `volFd` on `disk.ext4` so active fencing and subsequent `Pause`/`Delete` `fdatasync(volFd)` calls remain unbroken (while `recoverPreparingLocked`, `recoverReapingLocked`, and `recoverTerminalFailedLocked` perform idempotent `fdatasync` + `MNT_DETACH` + lease release).

### 5. Lease, distributed flock, and volumeEpoch state machine

`Fastlet` combines an active distributed BSD `flock` (held on an open file descriptor to `<claimDir>/lock` for as long as the Firecracker VMM is `Running`) with persistent lease files under `<claimDir>/leases/` (which survive `Paused` state when no VMM process is running):

| Requested Mode | Active `flock` Acquired | Persistent Lease Condition (evaluated under brief `LOCK_EX` on `leases/.ctl.lock`) | On Conflict |
| --- | --- | --- | --- |
| **`RWO` (`read_only=false`)** | Non-blocking `flock(LOCK_EX \| LOCK_NB)` on `lock` | Allowed iff `leases/rw.json` is absent (or already owned by the same `sandbox.UID` on `Resume`/idempotent retry) **and** zero `leases/ro-*.json` files exist. Increments `meta.json.volumeEpoch`, writes `leases/rw.json`, `fdatasync`s both. | Returns `FastPath` `AlreadyExists` (`REASON_VOLUME_IN_USE`) -> `opensandbox-server` HTTP `409 VOLUME::IN_USE` |
| **`ROX` (`read_only=true`)** | Non-blocking `flock(LOCK_SH \| LOCK_NB)` on `lock` | Allowed iff `leases/rw.json` is absent. Writes `leases/ro-<sandboxUID>.json` recording `meta.json.volumeEpoch`. | Returns HTTP `409 VOLUME::IN_USE` |

- **Stale and deleted-`Paused` lease self-healing via `NodeJanitor` (zero K8s RBAC in `Fastlet`, zero recreate delay)**: `Fastlet` (`cmd/fastlet/main.go`) intentionally holds zero Kubernetes `client-go` informers or RBAC credentials, and once a sandbox finishes `Pause` (`StopAndMarkReaping` + `ReapSandbox`), no `Fastlet` owns it when a subsequent `DELETE` removes its `Sandbox` CR. Because `FastPath` always persists the `Sandbox` CR in etcd *before* dispatching `CreateSandbox` to `Fastlet`, a legitimately `Paused` sandbox's `Sandbox` CR is guaranteed to exist in the Kubernetes API for the entire lifetime of its `state: "Paused"` lease — no blind wall-clock settle refusal is needed. Whenever `Fastlet` encounters a conflicting `leases/*.json` owned by another `sandboxUID`, if a live `flock` blocks acquisition, `Fastlet` immediately returns `REASON_VOLUME_IN_USE` (`409 VOLUME::IN_USE`); if no live `flock` is held, `Fastlet` immediately requests fenced orphan verification from node-local `NodeJanitor` over `/run/fast-sandbox/janitor/control.sock` (`internal/nodecleanup`). `NodeJanitor` (`cmd/janitor/main.go`, which holds Kubernetes `Sandbox` API access and mounts `juicefs.mountPath`) acquires non-blocking `flock(LOCK_EX | LOCK_NB)` on `<claimDir>/lock` and executes a **direct uncached Kubernetes API `GET`** on `(namespace, sandboxName)`: if the `Sandbox` CR still exists with matching `UID` (e.g., `Paused`, or a peer `Fastlet` currently restarting), `NodeJanitor` leaves the lease intact (`409 VOLUME::IN_USE`); if the API returns `404 NotFound` or a different `UID` (including immediately after `DELETE` of a `Paused` sandbox), `NodeJanitor` removes the dead lease file (setting `meta.json.needsRecovery = true` when reclaiming a crashed `state == "Running"` `RWO` lease, without running `e2fsck` on the host) so `Pause -> Delete -> immediate recreate` succeeds without false `409` conflicts.
- **Pause transition (guest `FIFREEZE` before vCPU pause)**: Before `VMMEngine` calls `PATCH /vm (Paused)` to capture `memory.snap`, it invokes `fsb-guest-control` `quiesce_volumes(action="freeze", leaseMillis=15000)` over `vsock:1234` so the guest kernel flushes all dirty page-cache buffers and checkpoints the `ext4` JBD2 journal over `virtio-blk` (`Pause` aborts cleanly with best-effort `thaw` if freeze fails; `rollbackPausedCaptureClient` and `Resume` both invoke `quiesce_volumes(action="thaw")` after resuming vCPUs). `Fastlet` then captures `memory.snap`, calls `fdatasync(volFd)` + `unix.Fadvise(volFd, 0, 0, unix.FADV_DONTNEED)` on every RW drive, terminates the VMM via `StopAndMarkReaping` (releasing the active `flock`), and **retains** `leases/rw.json` (or `leases/ro-<sandboxUID>.json`) stamped with `state: "Paused"` and `volumeEpoch`.
- **Delete / Termination transition (guest flush/unmount before VMM stop, plus `Paused`-delete GC)**: On `Delete` or TTL expiry of a `Running` sandbox, `VMMEngine` first invokes `quiesce_volumes(action="unmount")` (`5s` RPC timeout) over `vsock:1234` to flush guest dirty pages and unmount/remount-RO `/.fast/volumes/*` before sending `SIGTERM` to Firecracker (falling back to forced VMM stop + `meta.json.needsRecovery = true` only if the guest is unresponsive), followed by final host `fdatasync(volFd)` + `FADV_DONTNEED` and removal of `leases/rw.json` (or `leases/ro-<sandboxUID>.json`). If `delete_on_termination == true` and `meta.json.createdBySandboxUID == sandbox.UID` and no other `leases/*` remain, `Fastlet` (or `NodeJanitor` upon observing deletion of an unassigned `Paused` `Sandbox` CR) removes `<claimDir>` atomically (renaming `<claimName>` -> `.deleting-<claimName>-<uid>` under `LOCK_EX` before `os.RemoveAll`).

### 6. Guest-side volume mounting via fsb-guest-control vsock and early cold-boot barrier

`fast-sandbox` already injects the statically linked root helper `/usr/local/sbin/fsb-guest-control` into every native and OverlayBD Firecracker template (`cmd/sandboxtemplate-builder/guest_control.go`), serving single-line JSON requests on `virtio-vsock` port `1234` (`ServeVSock` accepts only host `CID == 2`, unreachable from guest processes or external networks) and dialed from `VMMEngine` through `resolveCaptureGuestByPID` (`internal/runtime/firecracker/rootfs_coordinator.go`). Extending `fsb-guest-control` with stateless, idempotent `mount_volumes` and `quiesce_volumes` (`freeze` / `thaw` / `unmount`) methods keeps block mounting and pre-teardown guest page-cache flushing 100% inside `fast-sandbox`'s lifecycle boundary (matching `settime` in `internal/runtime/firecracker/clock.go`) and leaves `components/execd` completely untouched.

#### `fsb-guest-control` wire extension (`internal/guestcontrol/protocol.go`)

Raise `MaxRequestBytes` from `4096` to `16384` (16 KiB). Because `ServeVSock` (`internal/guestcontrol/vsock_linux.go`) sets its initial `5s` deadline on the accepted socket *before* reading the request line, `ServeOne` (`internal/guestcontrol/protocol.go`) inspects the underlying stream for `SetDeadline(time.Time) error` immediately after JSON-decoding `req.Method` (and before acquiring `s.mu` in `s.Handle(req)`), extending the deadline to **`30s`** for `mount_volumes` (covering up to 8 cold-cache drives + PCI rescan + journal recovery) and **`15s`** for `quiesce_volumes`. Extend `Request` with `Volumes` and `QuiesceAction` (echoing the discovered agent `Epoch`, identical to `settime`):

```go
type VolumeMountTarget struct {
	MountPath string `json:"mountPath"`
	SubPath   string `json:"subPath,omitempty"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type VolumeSpec struct {
	FSUUID        string              `json:"fsUuid"`
	ReadOnly      bool                `json:"readOnly,omitempty"`
	NeedsRecovery bool                `json:"needsRecovery,omitempty"`
	Mounts        []VolumeMountTarget `json:"mounts"`
}

type VolumeQuiesceAction string // "freeze" | "thaw" | "unmount"
```

When `fsb-guest-control` handles `mount_volumes` under `s.mu`:

1. **PCI rescan & block-node assurance**: Writes `"1\n"` to `/sys/bus/pci/rescan` (no-op if drives were pre-attached before cold boot). Polls `/sys/block/vd[b-z]` (up to 3 s, 25 ms backoff); if `devtmpfs` has not populated `/dev/vdX` yet, parses `major:minor` from `/sys/block/vdX/dev` and calls `unix.Mknod("/dev/vdX", unix.S_IFBLK|0660, dev)`.
2. **Pure-Go raw `ext4` superblock matching**: Reads 256 bytes at offset `1024` from each `/dev/vd[b-z]`, checks `uint16(sb[0x38:0x3A]) == 0xEF53`, formats `sb[0x68:0x78]` as a canonical UUID string, and matches each `VolumeSpec.FSUUID` deterministically with zero external `blkid` dependency.
3. **In-guest crash recovery & Tier-1 staging mount**: Creates `stagingDir := "/.fast/volumes/" + fsUUID` (`0755`). Checks `/proc/self/mountinfo` for idempotency; if not yet mounted:
   - When `!ReadOnly && NeedsRecovery` (flagged after reclaiming an ungracefully crashed `Running` `RWO` lease), executes `e2fsck -fp /dev/vdX` **inside the Firecracker guest microVM** if `/sbin/e2fsck` or `/usr/sbin/e2fsck` exists (treating exit codes `0`, `1`, `2` as recovered and `>= 4` as fatal error, and falling back to guest-kernel `ext4` JBD2 journal replay during `mount(2)` on minimal images without `e2fsck`) so untrusted `ext4` metadata is never parsed in host userspace. Once `mount_volumes` returns success, `Fastlet` clears `meta.json.needsRecovery`.
   - Mounts `/dev/vdX` onto `stagingDir` (`fstype: "ext4"`, flags `MS_NOATIME|MS_NODIRATIME` plus `MS_RDONLY` and data `"noload"` when drive-level `ReadOnly`, or data `"commit=30"` when RW).
4. **Tier-2 symlink-safe `subPath` and `mountPath` bind-mount via `os.OpenRoot`**: Opens `guestRoot, err := os.OpenRoot("/")` once and, for each target in `VolumeSpec.Mounts`:
   - Resolves the source directory fd (`srcFdPath`): when `SubPath != ""`, opens `volRoot, err := os.OpenRoot(stagingDir)`, calls `volRoot.MkdirAll(cleanSubPath, 0755)` when `!target.ReadOnly` (refusing escaping symlinks), opens `subFile, err := volRoot.Open(cleanSubPath)`, verifies `Fstat` is a directory, and sets `srcFdPath = fmt.Sprintf("/proc/self/fd/%d", subFile.Fd())`; when `SubPath == ""`, sets `srcFdPath = stagingDir`.
   - Resolves and creates the guest mountpoint safely (`dstFdPath`): computes `relTarget := strings.TrimPrefix(target.MountPath, "/")`, calls `guestRoot.MkdirAll(relTarget, 0755)` and `dstFile, err := guestRoot.Open(relTarget)` (preventing `ENOENT` on missing directories and refusing escaping symlinks), verifies `Fstat` is a directory, sets `dstFdPath = fmt.Sprintf("/proc/self/fd/%d", dstFile.Fd())`, reads `os.Readlink(dstFdPath)` to re-verify the resolved canonical path does not equal `/` or fall under reserved guest prefixes (`/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`), and executes `unix.Mount(srcFdPath, dstFdPath, "", unix.MS_BIND, "")` (followed immediately by `unix.Mount("", dstFdPath, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, "")` when `target.ReadOnly`).
5. **Cold-boot barrier release & fail-closed rollback**:
   - If every volume mounts cleanly and `/proc/cmdline` contains `fsb.vol_init=1`, atomically writes `/run/fsb-boot-mounts.ready` (`0600` on `/run` tmpfs) before returning `{ "protocol": "fsb-freeze-v1", "epoch": ... }`.
   - If any step fails, unmounts all mounts created during this call in reverse order and returns `{ "error": "..." }` over `vsock`; `VMMEngine` treats any `mount_volumes` error as a fatal boot/restore failure, terminating the VMM via its existing `defer` cleanup, detaching `jailRoot/volumes/*`, and releasing the JuiceFS volume lease.

When `fsb-guest-control` handles `quiesce_volumes` under `s.mu` (operating strictly on `/.fast/volumes/*` mounts in `/proc/self/mountinfo` so it never collides with `Manager`'s rootfs `/` capture state machine):

- **`action == "freeze"` (pre-`Pause` flush & write barrier)**: Calls `FIFREEZE` (`ioctl(fd, fsFreeze, 0)`) on each RW `/.fast/volumes/<fsUuid>` mountpoint (atomically flushing dirty guest page-cache buffers and checkpointing the `ext4` JBD2 journal over `virtio-blk` while keeping guest file descriptors open) and arms an in-guest `time.AfterFunc` auto-thaw lease (`leaseMillis`, default `15s`) so any rolled-back pause self-recovers.
- **`action == "thaw"` (post-`Resume` / rollback release)**: Calls `FITHAW` (`ioctl(fd, fsThaw, 0)`, ignoring `EINVAL` if already thawed) on every `/.fast/volumes/<fsUuid>` mountpoint and cancels the auto-thaw timer.
- **`action == "unmount"` (pre-`Delete` flush & clean detach)**: Detaches Tier-2 bind-mounts (`MNT_DETACH`), calls `unix.Syncfs(fd)` on every RW `/.fast/volumes/<fsUuid>`, and executes `unix.Unmount(stagingDir, 0)` (falling back to `MS_REMOUNT|MS_RDONLY` + `FIFREEZE` if a running guest process holds an open fd) so all dirty guest blocks and clean journal state reach `virtio-blk` before `VMMEngine.Stop` terminates Firecracker.

#### Early cold-boot PID 1 barrier (`cmd/sandboxtemplate-builder/inject.go`)

In `renderGuestInitWithControl` (`cmd/sandboxtemplate-builder/inject.go`, refactored from `convert.go`), Guest PID 1 (`/usr/local/sbin/sandbox-init`) starts `fsb-guest-control` right before evaluating `cd $workingDir` and launching `/opt/opensandbox/bootstrap.sh` (`execd`) or `$ENTRYPOINT`. Adding a conditional check gated on `fsb.vol_init=1` — polling with the builder-injected static BusyBox (`guestBusyboxPath = "/usr/local/lib/sandbox-busybox/busybox"`) `usleep 20000` inside an `if` guard so strict POSIX `set -eu` images without fractional `sleep` cleanly fall back to `sleep 1` up to the `30s` deadline — ensures cold-booted `RootfsOnly` VMs wait for `mount_volumes` *before* `WORKDIR` evaluation and process launch (while adding `0 ms` to volume-less boots):

```sh
case " $(cat /proc/cmdline) " in
  *" fsb.vol_init=1 "*)
    ms=0; until [ -f /run/fsb-boot-mounts.ready ]; do
      [ "$ms" -lt 30000 ] || { echo "SANDBOX_STARTUP_FAILED volume_mount_timeout"; exit 1; }
      if /usr/local/lib/sandbox-busybox/busybox usleep 20000 2>/dev/null || sleep 0.02 2>/dev/null; then ms=$((ms+20)); else sleep 1; ms=$((ms+1000)); fi
    done ;;
esac
```

Because Firecracker `v1.17.0` fixes the `v1.16.1` ARM64 bare-Resume `vsock` reset issue documented in `internal/guestcontrol/README.md`, `sandboxtemplate-builder` builds PCI- and volume-capable templates against `v1.17.0+` via `fast-sandbox`'s multi-version VMM delivery (`FSEP-0002`), while `v1.16.1` remains installed side-by-side on the same node to serve unmigrated legacy templates without volumes.

### 7. Pause/Resume, snapshots, and janitor recovery

| Lifecycle Operation | Behavior with Attached `Volume.pvc` |
| --- | --- |
| **Manual `Pause` & `OSEP-0024` Idle Auto-Pause** | **Supported**. `VMMEngine` first runs `quiesce_volumes(action="freeze", leaseMillis=15000)` over `vsock:1234` (flushing guest dirty pages + JBD2 journal to `virtio-blk`), pauses vCPUs, captures VM memory + rootfs delta (`disk.ext4` is **excluded** from checkpoint artifact upload), calls `fdatasync` + `POSIX_FADV_DONTNEED` on all RW volume fds, records `{claimName -> volumeEpoch}` in checkpoint metadata, and retains `leases/*.json` (`disk.ext4` passes `e2fsck -fn` immediately and loses zero data even on `Pause -> Delete`). |
| **Manual `Resume` & `OSEP-0024` Wake-on-Access** | **Supported (same-node or cross-node)**. Target `Fastlet` re-acquires `flock`, verifies `meta.json.volumeEpoch` equals checkpoint `volumeEpoch` (failing closed if tampered externally), pre-binds `jailRoot/volumes/vol-<i>.img`, restores `vmstate` (neither `PUT /drives` nor `mount_volumes` re-runs), runs `SyncGuestClock`, and serially invokes `quiesce_volumes(action="thaw")` (`FITHAW`) so open guest file handles resume seamlessly. |
| **`CreateSandboxSnapshot(mode=RootfsOnly)`** | **Supported**. Freezes and publishes only `/dev/vda` (`rootfs`); `productionCaptureLease.VerifyIdentity` (`internal/runtime/firecracker/rootfs_coordinator.go`, which currently checks `len(config.Drives) != 1`) is updated to match the single writable rootfs drive against `l.device` while permitting attached `/volumes/vol-*.img` drives excluded from the snapshot image, matching `OSEP-0003` decoupling between container image snapshots and external PVCs. |
| **`CreateSandboxSnapshot(mode=Full)`** | **Rejected in Phase 1 (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`)**. A `Full` memory checkpoint encodes live guest `ext4` superblock/journal buffers in RAM; restoring `N` clones from that memory image against one `disk.ext4` would cause immediate block corruption. Phase 2 unlocks this via coordinated `copy_file_range` volume snapshots. |
| **`NodeJanitor` Orphaned & Deleted-`Paused` Lease Sweep** | When `runtime.juicefs.enabled=true`, the `janitor` container in `firecracker-runtime` mounts `juicefs.mountPath` (`HostToContainer`), serves immediate on-demand fenced orphan checks to `Fastlet` over `/run/fast-sandbox/janitor/control.sock` (zero artificial settle delay), reacts to unassigned `Paused` `Sandbox` CR deletions, and periodically scans `volumes/*/*/leases/*.json` (default `5m`). Using non-blocking `flock` plus a **direct uncached Kubernetes API `GET`** on `(namespace, sandboxName)`, it removes leases whose `Sandbox` CR returns `404 NotFound` or a different `UID` (flagging `meta.json.needsRecovery = true` for crashed `Running` `RWO` leases without running host `e2fsck`, and removing auto-delete claim dirs whose creator sandbox was deleted while `Paused` or while a node was offline). |

### 8. Helm chart and SandboxPool configuration

#### `manifests/charts/fast-sandbox/values.yaml`

Add an opt-in `runtime.juicefs` block (disabled by default so non-JuiceFS clusters change nothing):

```yaml
runtime:
  juicefs:
    enabled: false
    # Host directory where the operator's systemd / CSI JuiceFS daemon is mounted.
    mountPath: /var/lib/fast-sandbox/juicefs
    # Pre-formatted sparse ext4 seed sizes initialized by firecracker-agent.
    seedSizes: ["1Gi", "10Gi", "20Gi", "50Gi"]
```

When `runtime.juicefs.enabled=true`:
- `firecracker-runtime` DaemonSet mounts `hostPath: {{ .Values.runtime.juicefs.mountPath }}` (`type: DirectoryOrCreate`, `mountPropagation: HostToContainer`) into `firecracker-agent` (for `CheckJuiceFSMount` and `.seeds/`) and `janitor` (for orphaned lease GC), and defaults `nodeReadiness.minMemory` to `6GiB` unless explicitly overridden.
- A volume-enabled `SandboxPool` mounts the same `hostPath` (`mountPropagation: HostToContainer`) into its `fastlet` container, sets `FAST_SANDBOX_JUICEFS_MOUNT_PATH=/var/lib/fast-sandbox/juicefs`, and adds `fast-sandbox.io/juicefs-ready: "true"` to `spec.fastletTemplate.spec.nodeSelector`.

## Test Plan

- **Unit Tests (`OpenSandbox`)**:
  - Update existing blanket `volumes` rejection coverage in `server/tests/test_fsb_mapping.py` (`test_map_create_request_rejects_unsupported_fields`: keep rejecting `Volume.host` / `Volume.ossfs` and unconfigured pools with `400 FSB::API_NOT_SUPPORTED` while permitting `Volume.pvc` on `juicefs`-enabled Firecracker pools) and add `server/tests/test_fsb_volumes_mapping.py`: `schema.py` accepts `templateId + volumes`; deterministic `UUIDv5` stability; multi-mount same-claim deduplication into 1 `SandboxVolume` with N `SandboxVolumeMount` entries; conflicting `createIfNotExists`/`deleteOnSandboxTermination` rejection (`400`); 8-drive cap and `[storage].fsb_volume_max_size` enforcement (`400 VOLUME::CAPACITY_MISMATCH`); `VOLUME::IN_USE` mapping (`409`); `PoolSnapshot.runtime` and `PoolSnapshot.juicefs_volumes_enabled` capability gating (independent of `runtime-init`); `Full` snapshot preflight rejection (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`) vs `RootfsOnly` allowance on volume-attached sandboxes.
- **Unit Tests (`fast-sandbox`)**:
  - `internal/guestcontrol/mount_volumes_linux_test.go`: `mount_volumes` & `quiesce_volumes` (`freeze`/`thaw`/`unmount`) wire framing (`16 KiB` cap, dynamic `ServeOne` `SetDeadline` extension to `30s`/`15s` after decoding `req.Method`, `Epoch` check), `SyncGuestClock` -> `mount_volumes` serial ordering in `VMMEngine.Restore`, pure-Go raw `ext4` superblock parser (valid `0xEF53` + UUID extraction, corrupt magic rejection, short file rejection), in-guest `NeedsRecovery` `e2fsck -fp` exit-code gating (`0/1/2` pass, `>= 4` fail-closed), `os.OpenRoot` `subPath` **and** `os.OpenRoot("/")` `target.MountPath` auto-creation and symlink-escape rejection (`../`, absolute symlinks, image symlinks pointing into `/opt/opensandbox` or `/.fast`), idempotent retry detection via `mountinfo`, reverse-order unmount rollback on partial failure, and `/run/fsb-boot-mounts.ready` cold-boot barrier release (including POSIX `set -eu` fallback when fractional `sleep` is unavailable).
  - `CheckJuiceFSMount` preflight tests: rejects non-FUSE `statfs.Type`, rejects `st_dev == parent.st_dev`, parses both `.jfs.config` and `.config` reading nested `Chunk.Writeback` and `Meta.OpenCache` (with top-level fallback) and rejects `Writeback: true` or CE `OpenCache > 0`.
  - Pure-Go superblock `UUIDv5` + `+0x3FC` `^crc32.Checksum` stamper (`s_checksum_seed` at `+0x270`) verified against `e2fsck -fn` and offline `resize2fs` on `metadata_csum,metadata_csum_seed` images, plus `rootfs_coordinator.go` `VerifyIdentity` unit tests allowing `/volumes/vol-*.img` drives during `RootfsOnly` capture while rejecting unknown writable drives.
  - `RWO`/`ROX` lease manager, `directvm.Coordinator.Recover` restart re-adoption (`flock` + `volFd` re-acquisition), & `NodeJanitor` orphan-reclamation matrix (`RWO` blocks `RWO` and `ROX`; `ROX` allows concurrent `ROX` and blocks `RWO`; `Paused` retains flock-free lease while its `Sandbox` CR exists; `Pause -> Delete -> immediate recreate` reclaims the deleted `Paused` lease via `NodeJanitor` uncached `GET` with zero settle-window `409`; timeout on pre-`Delete` `quiesce_volumes(unmount)` or crashed `Running` `RWO` lease reclamation sets `needsRecovery = true` without host `e2fsck`; `deleteOnTermination` honors `createdBySandboxUID` across both `Running` and `Paused` deletes).
- **Bare-Metal KVM Integration & E2E (`scripts/fast-sandbox-env`)**:
  - Standalone probe (`scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`, [PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593)) already passing all 9 functional, small-file, and 4-chain lifecycle (`Create` / `Pause` / `Resume` / `Delete`) benchmark stages on `runs-on: kvm`.
  - Add SDK-driven E2E suite (`tests/python/tests/test_fsb_volumes_e2e.py`) exercising `POST /v1/sandboxes` with `Volume.pvc` (`RWO` create on both Golden Template and `RootfsOnly` cold boot with `WORKDIR` inside the mounted volume -> write 5,000 files -> cross-node `Pause -> Resume` -> digest check -> stop -> mount same `claimName` concurrently across 2 sandboxes as `ROX` -> verify `EROFS` & `409 VOLUME::IN_USE` against concurrent `RWO` -> `inotify` watch events via [OSEP-0036](0036-filesystem-watch-api.md) on mounted volume -> `deleteOnSandboxTermination` cleanup).

## Drawbacks

- **No `ReadWriteMany` (`RWX`) live directory sharing**: Workloads that genuinely require multiple concurrent writers mutating the same directory tree in real time cannot share a single `ext4` block image (mitigated by `RWO` build -> `ROX` fan-out in Phase 1, and `copy_file_range` O(1) writable workspace forking in Phase 2).
- **Fixed capacity at volume creation in Phase 1**: Unlike POSIX directory trees, an `ext4` block image has a bounded virtual filesystem size (`storage`, sparse on JuiceFS so unused blocks consume zero object-storage bytes); online growth requires Phase 3 `PATCH /drives` + `resize2fs`.
- **Host JuiceFS daemon becomes a shared per-node dependency for volume-bearing sandboxes**: An unrecovered crash of the host JuiceFS daemon causes block-level `EIO` for active volume-attached VMs on that node (stateless compute-only VMs are unaffected). Mitigated by `systemd` `OOMScoreAdjust=-999`, smooth `/dev/fuse` fd handoff upgrades, and `ExecStartPre` + `HostToContainer` automatic remount recovery.

## Alternatives

- **Run JuiceFS / `ossfs` FUSE inside each Firecracker guest over `virtio-net`** — rejected: `84x` slower bulk small-file creation, +150–300 MiB RSS overhead per microVM, incompatible with `defaultAction: deny` network isolation, and exposes storage credentials inside untrusted guest memory.
- **Switch Fast Sandbox microVMs from Firecracker to Cloud Hypervisor / Kata + `virtio-fs` (`virtiofsd`)** — rejected: abandons Fast Sandbox's Firecracker snapshot/restore pipeline, adds a per-VM `virtiofsd` host process, and still incurs VM-exit + host FUSE metadata round-trips on uncached small-file operations.
- **Build a custom `virtio-vsock` 9p/NFS/RPC file proxy** — rejected: high custom guest/host maintenance burden and weaker POSIX/mmap/`inotify` performance than native guest-kernel `ext4` over `virtio-blk`.
- **Introduce a new `Volume.juicefs` public API struct instead of reusing `Volume.pvc`** — rejected: leaks host infrastructure details into SDK requests and breaks cross-runtime portability across Docker, Kubernetes, and Fast Sandbox when multi-tenant user credentials are not passed in the request.
- **Embed JuiceFS client as a sidecar container inside `firecracker-runtime` or `Fastlet` Pods** — rejected: routine Helm upgrades or Pod rollouts terminate the container and sever `/dev/fuse`, causing catastrophic `ENOTCONN` across all running volume-attached VMs on the node.
- **Trigger guest-side `mount(2)` via `execd` `POST /internal/init` ([OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md)) over TCP `:44772`** — rejected: breaks runtime layering (`execd` has zero block-device or `mount(2)` awareness on Docker/Kubernetes, and `OSEP-0035` explicitly keeps `components/execd` unchanged), executes too late in the boot sequence for `RootfsOnly` images whose `WORKDIR` resides inside a mounted volume (Guest PID 1 evaluates `cd $WORKDIR` before starting `execd`), leaves prewarmed or `execd`-less templates unsupported, duplicates mount metadata across `FastPath` and `ActionBinding`, and unnecessarily exposes privileged block-mount operations on the user TCP loopback data plane instead of `fast-sandbox`'s host-authenticated `virtio-vsock:1234` (`CID == 2`) lifecycle channel.

## Infrastructure Needed

- Companion Phase 0 benchmark & verification harness in `OpenSandbox` ([PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593), `scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`; land prior to advancing this OSEP from `draft` to `provisional`/`implementable`, and reconcile the final sequential OSEP number against any concurrently merged `oseps/` PRs at merge time).
- Upstream `opensandbox-group/fast-sandbox` PRs for:
  1. VirtIO-PCI template build & `--enable-pci` restore support (`opensandbox-group/fast-sandbox#261`, retaining MMIO backward compatibility via `VMManifest.pciEnabled`) on Firecracker `v1.17.0`.
  2. `fsb-guest-control` `mount_volumes` and `quiesce_volumes` (`freeze`/`thaw`/`unmount`) over `virtio-vsock:1234` (dynamic `ServeOne` `30s`/`15s` deadline extension, serialized after `SyncGuestClock`, in-guest `NeedsRecovery` `e2fsck -fp`, `os.OpenRoot` `subPath` & `mountPath` hardening) + `fsb.vol_init=1` cold-boot PID 1 barrier in `cmd/sandboxtemplate-builder/inject.go`.
  3. `firecracker-agent` `CheckJuiceFSMount` preflight (nested `Chunk.Writeback` / `Meta.OpenCache` audit), `FastPath` v2 `SandboxVolume` wiring, `Fastlet` `JuiceFSVolumeManager` (`+0x270`/`+0x3FC` `^crc32.Checksum` stamper + `directvm.Coordinator.Recover` `flock`/`volFd` re-adoption), `rootfs_coordinator.go` `VerifyIdentity` multi-drive `RootfsOnly` capture allowance, and `NodeJanitor` zero-delay uncached-`GET` orphaned/`Paused`-delete lease reclamation (`/run/fast-sandbox/janitor/control.sock` + CR-delete/periodic sweep).
- `OpenSandbox` server, spec, chart, and doc PRs for:
  1. Vendored CRD & Protobuf sync (`manifests/charts/base/files/fast-sandbox-crds.yaml` and `server/opensandbox_server/services/fast_sandbox/generated/fastpath_pb2*.py`).
  2. New volume error codes (`VOLUME::IN_USE`, `VOLUME::CAPACITY_MISMATCH` in `services/constants.py`), `[storage].fsb_volume_max_size` (`config.py`), `PoolSnapshot.runtime` & `PoolSnapshot.juicefs_volumes_enabled` (`cr_reader.py`), `Volume.pvc` mapping (`schema.py`, `create_mapping.py`), and `409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED` `Full` snapshot guard (`snapshot_runtime.py`).
  3. `manifests/charts/fast-sandbox` `runtime.juicefs` values/templates, `specs/sandbox-lifecycle.yml` description updates, and `docs/architecture/fast-sandbox/storage.md` host JuiceFS mount-contract checklist.

## Upgrade & Migration Strategy

### Legacy template compatibility matrix

| Template Provenance | `POST /v1/sandboxes` without `volumes` | `POST /v1/sandboxes` with `Volume.pvc` | Why |
| --- | --- | --- | --- |
| **Legacy Golden / `RootfsOnly` Template** (built with `pci=off` and pre-`mount_volumes` `fsb-guest-control`) | **100% compatible (no rebuild needed)**, even on volume-enabled pools and nodes | **Rejected fail-fast (`400 FSB::API_NOT_SUPPORTED`)** with actionable rebuild guidance | Multi-version VMM delivery (`FSEP-0002`) keeps `v1.16.1` alongside `v1.17.0` and `VMMEngine.Restore` omits `--enable-pci` when `manifest` lacks PCI; however, `pci=off` and the older `fsb-guest-control` binary are frozen inside `memory.snap`/`vmstate.snap` (and immutable `rootfs.ext4`), so PCI hotplug physically requires a rebuilt template |
| **Rebuilt PCI-capable Template** (built with updated `sandboxtemplate-builder` on `v1.17.0+`; no user `SBX_IMAGE` or `execd` change required) | **100% compatible** | **Supported (`RWO` & `ROX`)** | `manifest` advertises PCI + `mount_volumes`-capable `guestControl`; `VMMEngine` enables `--enable-pci` and invokes `PUT /drives` + `vsock:1234` `mount_volumes` only when `volumes` are requested |

### Rollout steps

1. **Zero impact on existing clusters (default off)**: `runtime.juicefs.enabled` defaults to `false`. Existing `SandboxPool`s without `FAST_SANDBOX_JUICEFS_MOUNT_PATH` and legacy MMIO Golden Templates (`pci=off`) continue running unchanged, and `opensandbox-server` continues rejecting `volumes[]` on pools that do not advertise JuiceFS volume capability.
2. **Step 1 — Host JuiceFS mount preparation**: Operators deploy JuiceFS CE (`>= v1.2.1`) or EE (`>= v5.1+`) on target KVM nodes via `systemd` (`Before=kubelet.service`, `writeback=false`, CE `--open-cache=0`, `/var/lib/fast-sandbox/juicefs`), following the concise mount-contract checklist in `docs/architecture/fast-sandbox/storage.md`.
3. **Step 2 — Upgrade `fast-sandbox` & enable `runtime.juicefs.enabled=true`**: `firecracker-agent` (shipping `v1.16.1` + `v1.17.0` side-by-side per `FSEP-0002`) verifies the mount contract, populates `.seeds/`, and labels passing nodes `fast-sandbox.io/juicefs-ready=true`.
4. **Step 3 — Rebuild templates that need volumes and configure a volume-enabled `SandboxPool`**: Re-run `POST /v1/templates` for templates that will attach volumes (neither the user's base `SBX_IMAGE` nor `components/execd` needs modification); create or update a `SandboxPool` selecting `fast-sandbox.io/juicefs-ready: "true"` with the `HostToContainer` `/var/lib/fast-sandbox/juicefs` mount (unrebuilt legacy templates without `volumes` continue running on the same pool uninterrupted).
5. **Step 4 — Upgrade `opensandbox-server`**: `PoolCRReader` automatically discovers volume-capable `SandboxPool`s and begins serving `Volume.pvc` (`RWO` / `ROX`) requests.
6. **Rollback**: Route traffic back to a non-volume `SandboxPool` or set `runtime.juicefs.enabled=false`; existing persistent volume directories under `/var/lib/fast-sandbox/juicefs/volumes/` remain intact on object storage and untouched by rollback.
