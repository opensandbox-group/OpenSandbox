---
title: Shared-Filesystem virtio-blk Volumes for Fast Sandbox
authors:
  - "@Pangjiping"
  - "@Yeaury"
creation-date: 2026-12-12
last-updated: 2026-12-20
status: implementing
---

# OSEP-0037: Shared-Filesystem virtio-blk Volumes for Fast Sandbox

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Why Firecracker microVMs struggle with small-file persistent volumes](#why-firecracker-microvms-struggle-with-small-file-persistent-volumes)
  - [Why shared-filesystem block images + virtio-blk fit Fast Sandbox](#why-shared-filesystem-block-images--virtio-blk-fit-fast-sandbox)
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
  - [1. Pluggable shared-filesystem volumeStore contract, driver selection, and reference profiles](#1-pluggable-shared-filesystem-volumestore-contract-driver-selection-and-reference-profiles)
  - [2. Public API mapping on Volume.pvc (OpenAPI and opensandbox-server)](#2-public-api-mapping-on-volumepvc-openapi-and-opensandbox-server)
  - [3. Pool capability discovery via PoolCRReader](#3-pool-capability-discovery-via-poolcrreader)
  - [4. FastPath, Sandbox CRD, and Fastlet VolumeDriver abstraction](#4-fastpath-sandbox-crd-and-fastlet-volumedriver-abstraction)
  - [5. Control-plane RWO/ROX admission, data-plane lock seatbelt, and first-class Volume evolution](#5-control-plane-rworox-admission-data-plane-lock-seatbelt-and-first-class-volume-evolution)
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

This OSEP adds high-performance persistent small-file volume support to Fast Sandbox Firecracker microVMs by combining a **pluggable `Fastlet` `VolumeDriver` subsystem (`runtime.volumeStore` with `driver: auto` mount detection, shipping file-backed `fsimage` drivers for managed Cloud NAS / NFSv4.0+ [`nfs4`], host-mounted JuiceFS CE/EE [`juicefs`], kernel CephFS [`cephfs`], and Lustre/3FS/local POSIX [`posix`] in Phase 1)** with **sparse `ext4` disk images attached over Firecracker `virtio-blk` (VirtIO-PCI)** and **guest mounting/quiescing via `fsb-guest-control` over private `virtio-vsock` (`:1234`, host `CID == 2`) — requiring zero changes to `components/execd`**:

1. **100% reuse of `Volume.pvc` with vendor-neutral `fsb-blk` tiers and first-class Volume forward compatibility**: Callers request persistent workspaces (`ReadWriteOnce`) or shared read-only datasets (`ReadOnlyMany`) via existing `Volume.pvc` fields (`storageClass` = `"fsb-blk"` default or `"fsb-blk-sync"`; `RWX` rejected with `400`). Self-describing `meta.json` (`schemaVersion: 1`, `createdAt`, authoritative `fsUuid` decoupled from `claimName`) enables zero-copy in-place adoption when `Volume` is promoted to a top-level `/v1/volumes` resource in Phase 2.
2. **N-file metadata collapse onto a single host inode + adaptive O(1) seed cloning**: Native guest-kernel `ext4` absorbs small-file metadata traffic in guest VFS (`84x` faster bulk 4 KiB creation and `99.94%` fewer metadata transactions on bare-metal KVM) and clones pre-formatted `.seeds/` (`-O metadata_csum,metadata_csum_seed`) via `copy_file_range` / `FICLONE` (~25 ms, `0` S3 PUTs on JuiceFS) with automatic `SEEK_DATA` sparse-extent fallback (<30 ms).
3. **`FSEP-0006`-style `VolumeDriver` + control-plane `RWO`/`ROX` admission + boundary-consistent `fsb-blk` tier**: `FastPath` `VolumeClaimTracker` enforces backend-independent `RWO`/`ROX` admission (`409 VOLUME::IN_USE`), paired with per-driver data-plane file locks and `volumeEpoch` fencing as a `virtlockd`-style seatbelt, driver-specific readiness probes (`auto | nfs4 | juicefs | cephfs | posix`, plus a clean seam for Phase 2+ CSI-style node-local UDS external plugins), and guest `FIFREEZE`/`syncfs` + host `fdatasync` + `POSIX_FADV_DONTNEED` at `Pause`/`Stop`/`Delete` boundaries.

## Motivation

### Why Firecracker microVMs struggle with small-file persistent volumes

Unlike QEMU or Cloud Hypervisor, upstream Firecracker (`v1.16+`) excludes `virtio-fs` and `virtio-9p` to keep its VMM device model minimal. Running a FUSE client (such as `juicefs` or `ossfs`) *inside* every Firecracker guest over `virtio-net` breaks down across four production dimensions on Fast Sandbox:

- **Small-file metadata latency**: Every uncached `create`, `unlink`, `chmod`, or `stat` traverses guest FUSE, guest TCP/IP, `virtio-net` TAP, the host Egress namespace ([OSEP-0022](0022-multi-sandbox-egress-control-plane.md)), and the remote metadata engine, limiting 4 KiB bulk file creation to ~300 files/s.
- **High-density memory tax**: Each in-guest FUSE daemon consumes 150–300 MiB of resident memory for Go heap and block buffers, eroding per-node VM density and conflicting with [OSEP-0026](0026-resource-oversubscription-accounting-for-fast-sandbox.md) resource oversubscription.
- **Credential exposure and network-isolation conflict**: In-guest FUSE requires injecting object-storage and metadata credentials into the untrusted sandbox and punching holes through `defaultAction: deny` network policies.
- **POSIX fidelity gaps**: Native tools (`git`, SQLite WAL, `uv`/`pip` hardlinks, `mmap(MAP_SHARED)`, Unix domain sockets, and [OSEP-0036](0036-filesystem-watch-api.md) `inotify` watchers) expect local kernel filesystem semantics.

### Why shared-filesystem block images + virtio-blk fit Fast Sandbox

Placing a sparse `ext4` image file on a single node-shared POSIX filesystem mount (supporting zero-daemon Cloud NAS / NFSv4.0+ via the Linux kernel client & CSI `existingClaim`, object-storage-backed host `systemd` JuiceFS CE/EE, kernel CephFS, Lustre/GPFS/3FS, or single-node local XFS/ext4 under `driver: auto`) and exposing it to Firecracker as a `virtio-blk` drive combines guest-kernel `ext4` performance with cluster-wide persistence:

- **Single shared host mount, zero guest overhead**: One shared host mount serves all Firecracker VMs on the node; each VM pays ~0 MiB of extra userspace overhead and holds zero storage credentials.
- **PCI hotplug + private `vsock` guest control**: Building on the PCI hotplug probe ([PR #2941](https://github.com/opensandbox-group/OpenSandbox/issues/2941), `opensandbox-group/fast-sandbox#261`) and `fast-sandbox`'s built-in `fsb-guest-control` daemon (`virtio-vsock` port `1234`, authenticated to host `CID == 2`), `VMMEngine` hot-attaches per-sandbox `virtio-blk` drives via `PUT /drives/{id}` right after restoring a Golden Template snapshot and mounts them over `vsock:1234` by superblock `fsUuid` *before* `EnsureSandbox` returns, before network/egress activation, and before `execd` or `runtime-init` starts user workloads.
- **Backend-agnostic VFS engine with two complementary reference profiles (`nfs4` and `juicefs`)**: Because the runtime layer relies only on standard POSIX sparse-file, close-to-open (`cto`) cache coherence, and synchronous `fdatasync` semantics — while delegating primary `RWO`/`ROX` scheduling mutual exclusion to the `FastPath` control plane and adapting `copy_file_range` to `SEEK_DATA` sparse copies when needed — teams on cloud Kubernetes can start immediately with managed NAS (`nfs4`, NFSv4.0+ kernel client + CSI `PVC`) without operating host daemons, while object-storage-centric clusters can deploy host `systemd` JuiceFS (`juicefs`, CE/EE) without locking user requests (`storageClass: "fsb-blk"`), Helm contracts (`runtime.volumeStore`), or CI environments to a single vendor.

### Goals

- Enable `Volume.pvc` (`ReadWriteOnce` and `ReadOnlyMany`, including `subPath`, `createIfNotExists`, and `deleteOnSandboxTermination`) on Fast Sandbox Firecracker pools across Golden Template creates, `RootfsOnly` snapshot restores, and cross-node `Pause -> Resume` cycles.
- Keep guest volume mounting 100% inside the `fast-sandbox` infrastructure layer (`fsb-guest-control` over `vsock:1234` + early cold-boot PID 1 barrier) with **zero modifications to `components/execd`**, preserving identical `execd` behavior across Docker, Kubernetes, and Fast Sandbox as well as full compatibility with prewarmed templates, volume-backed `WORKDIR`s, and `execd`-less templates.
- Decouple the volume runtime from any single storage vendor via a **pure-consumer `volumeStore` contract** (`driver: auto`, `storageClass: "fsb-blk"` / `"fsb-blk-sync"`, zero storage CLIs or backend credentials in runtime containers), documenting **managed Cloud NAS (`nfs4`, NFSv4.0+)** as the zero-extra-component cloud reference profile and **JuiceFS (`juicefs`, CE and EE)** as the bare-metal-benchmarked object-storage reference profile alongside `cephfs` and `posix`.
- Enforce host mount safety invariants (mountpoint `st_dev` isolation and driver-specific cache-coherence checks such as NFSv4 `vers>=4.0` & `cto` & non-local POSIX locks, or JuiceFS `Writeback=false` & CE `OpenCache=0`) automatically in `firecracker-agent` `hostready`, advertising eligible nodes via `fast-sandbox.io/volume-store-ready=true`.
- Deliver sub-80 ms total end-to-end sandbox creation overhead on new volumes (~62 ms clone + superblock stamp + hotplug + guest mount, ~32 ms on existing warm volumes) and >20,000 files/s bulk 4 KiB file creation on the default `fsb-blk` tier without sacrificing cross-node `Pause -> Resume` filesystem integrity.
- Guarantee fail-closed `RWO`/`ROX` mutual exclusion across `Running` and `Paused` sandboxes (`409 VOLUME::IN_USE`) via `FastPath` control-plane admission plus data-plane file-lock fencing, prevent symlink-based `subPath`/`mountPath` escapes inside the guest, and preserve zero-copy forward compatibility with a future top-level `/v1/volumes` first-class resource.

### Non-Goals

- **`ReadWriteMany` (`RWX`) multi-writer sharing**: Concurrent read-write mounting of a single `ext4` block image across multiple VMs corrupts filesystem metadata without a clustered filesystem; `RWX` is explicitly rejected in Phase 1.
- **Top-level `/v1/volumes` CRUD API, storage multi-tenancy quotas, or per-request backend credentials in Phase 1**: Host shared storage is mounted once per node by the cluster operator and tenant isolation in Phase 1 relies on Kubernetes namespace directory scoping enforced by `opensandbox-server`; elevating `Volume` to a standalone `/v1/volumes` API (and `SandboxVolume` CRD) is deferred to Phase 2 with in-place metadata compatibility preserved from day one.
- **Lifecycle management or deployment tutorials for third-party shared storage backends**: Provisioning JuiceFS metadata/object stores, Cloud NAS exports, or CephFS/Lustre/3FS clusters remains operator-owned.
- **`Full` memory-checkpoint snapshots (`CreateSandboxSnapshot(mode=Full)`) on sandboxes with attached volumes**: Capturing a `Full` cloneable snapshot of a VM with external `virtio-blk` drives is rejected in Phase 1 (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`) and deferred to Phase 2 coordinated volume forking (`Pause -> Resume` and `RootfsOnly` snapshots are supported in Phase 1).
- **`Volume.host` or `Volume.ossfs` backends on Fast Sandbox**: `host` and `ossfs` remain rejected on `fsb` in Phase 1.
- **Any `components/execd` or `components/ingress` modification**: Guest block discovery and `mount(2)` belong to the VM runtime layer, not the user-space execution daemon.

## Requirements

- **Zero cross-node split-brain on `Pause -> Resume`**: After `Fastlet` completes `Pause` on Node A, resuming the sandbox immediately on Node B with a cold local cache must see 100% of committed `ext4` blocks and pass `e2fsck -fn` cleanly under any compliant Close-to-Open (`cto`) shared filesystem backend.
- **No root-disk write-through on unmounted host paths**: Neither `firecracker-agent` nor `Fastlet` may create `.seeds/` or volume images if `runtime.volumeStore.mountPath` is unmounted or in `ENOTCONN` state (`st_dev` must differ from its parent directory unless explicitly exempted for single-node `posix` dev/CI).
- **Host storage daemon upgrade survivability**: For FUSE-backed deployments (such as the JuiceFS profile), upgrading or reloading the host daemon via `/dev/fuse` fd handoff must not disconnect open `disk.ext4` file descriptors held by running Firecracker VMMs, and co-locating the storage client inside `firecracker-runtime` or `Fastlet` Pod lifecycles must be prohibited.
- **Fail-closed pre-mount VM readiness and workload `cwd` consistency**: `VMMEngine` must finish mounting all attached volumes via `fsb-guest-control` (`vsock:1234`, host `CID == 2`) *before* `EnsureSandbox` returns; on `RootfsOnly` cold boot Guest PID 1 waits before `cd WORKDIR` / `execd` / `ENTRYPOINT`, and on Golden Template restores pre-booted user workloads must not hold stale pre-mount `cwd`/file handles beneath `mountPath` (restarting via `OSEP-0035` `runtime-init` `entrypointPolicy="restart"` on `execd --init` templates when deferred launch is used or `mountPath` overlaps `workingDir`, and failing closed whenever an active non-restarted guest process holds handles under `mountPath`).
- **Triple-layer `ROX` write protection and post-crash recovery fencing**: `ReadOnlyMany` attachments must enforce read-only semantics at the host bind mount (`MS_RDONLY`), the Firecracker VMM drive (`is_read_only: true`), and the guest mounts (`ext4 -o ro,noload` + atomic `MOUNT_ATTR_RDONLY` target mount), and must be rejected while `meta.json.needsRecovery == true` until an `RWO` mount replays and verifies the journal.
- **Host page-cache bounding**: `Fastlet` must evict duplicate host page cache (`POSIX_FADV_DONTNEED`) after boundary `fdatasync` calls so guest + host double caching cannot trigger `Fastlet` Pod `memcg` OOM kills.

## Proposal

### Storage relationship topology

The topology below maps how a persistent `Volume.pvc` (`disk.ext4`) flows across all five storage boundaries — from the operator's shared storage backend and `volumeStore` mount (auto-detected via `driver: auto` across managed Cloud NAS / NFSv4.0+, host `systemd` JuiceFS CE/EE, CephFS, Lustre/GPFS/3FS, or single-node local XFS), through `Fastlet`'s single-file Jail bind-mount and Firecracker's VirtIO-PCI block layer, into the guest kernel's two-stage `ext4` + `subPath` VFS tree — while staying completely decoupled from the local `stateRoot` rootfs (`/dev/vda`):

```mermaid
flowchart TB
    subgraph L5["5. Guest MicroVM Linux VFS (Firecracker Guest Kernel)"]
        GUser["User MountPath: /mnt/workspace (Agent / git / uv / SQLite / inotify / execd)"]
        GStage["Transient Tier-1 Staging: /.fast/volumes/{fsUuid}/ (0700, MS_NOSUID|MS_NODEV, MNT_DETACHed)"]
        GVdb["PCI Block Device: /dev/vdb (matched by raw ext4 superblock fsUuid)"]
        GCtrl["fsb-guest-control (root helper on virtio-vsock:1234, accepts host CID 2 only)"]
        GRoot["Guest Rootfs: / (mounted from /dev/vda, isolated from persistent volume)"]
    end

    subgraph L4["4. Jailed Firecracker VMM (--enable-pci, v1.17.0+, private CLONE_NEWNS + chroot)"]
        FCVol["Jail File Stub: /volumes/vol-0.img (PUT /drives/vol_0, io_engine=Sync, Unsafe or Writeback)"]
        FCVsock["Jail VSock UDS: /guest-control.sock (PUT /vsock guest_cid=3 <-> port 1234)"]
        FCRoot["Jail Rootfs Drive: /rootfs.img (PUT /drives/rootfs -> /dev/vda)"]
    end

    subgraph L3["3. KVM Host Local Storage & Fastlet / Runtime Pods"]
        StateRoot["Host Local XFS stateRoot: /var/lib/fast-sandbox/firecracker (Golden cache + jails/{uid}/root/)"]
        Fastlet["Fastlet Container (mounts volumeStore via Pod Kernel-CSI RWX PVC or HostToContainer hostPath)"]
        NVMeCache["Optional Host Read/Slice Cache (e.g. JuiceFS NVMe cache with --free-space-ratio=0.15)"]
    end

    subgraph L2["2. Shared volumeStore Mount (/var/lib/fast-sandbox/volumes — driver=auto: Managed NAS NFSv4.0+ | Host JuiceFS CE/EE | CephFS | Lustre/3FS)"]
        Seeds[".seeds/ext4-{1Gi..50Gi}.seed (read-only pre-formatted ext4 with metadata_csum_seed)"]
        ClaimImg["claims/{ns}/{claimName}/disk.ext4 (single host inode, sparse ext4 image)"]
        ClaimMeta["claims/{ns}/{claimName}/{lock, meta.json (schemaVersion=1, fsUuid), leases/*.json}"]
    end

    subgraph L1["1. Operator-Managed Shared Storage & Artifact Backends"]
        SharedBackend["Shared Filesystem Backend (Managed Cloud NAS NFSv4.0+ | JuiceFS Meta + S3/OSS | Ceph / Lustre / 3FS)"]
        ArtifactStore["Fast Sandbox Artifact Store (S3 / OCI — Golden templates & checkpoints, excludes disk.ext4)"]
    end

    Seeds -->|"1. copy_file_range / FICLONE (or SEEK_DATA fallback) + Go superblock stamp"| ClaimImg
    ClaimImg <-->|"Coalesced block I/O + boundary fdatasync"| NVMeCache
    ClaimImg <-->|"Close-to-open coherent file I/O"| SharedBackend
    ClaimMeta <-->|"Data-plane file-lock seatbelt + persistent metadata"| SharedBackend
    NVMeCache -.->|"4 MiB slice PUT / GET (JuiceFS profile)"| SharedBackend

    ClaimImg -->|"2. Pod Kernel-CSI PVC mount or HostToContainer view"| Fastlet
    Fastlet -->|"3. Pre-jailer single-file MS_BIND (+ MS_RDONLY if ROX)"| FCVol
    Fastlet -->|"CONNECT 1234 (mount_volumes)"| FCVsock
    FCVsock -->|"virtio-vsock (host CID 2)"| GCtrl
    ArtifactStore -->|"DART / OverlayBD pull"| StateRoot
    StateRoot -->|"XFS reflink CoW or ublk"| FCRoot

    FCRoot -->|"virtio-blk root drive"| GRoot
    FCVol -->|"4. VirtIO-PCI drive attach"| GVdb
    GCtrl -.->|"PCI rescan + superblock UUID match"| GVdb
    GVdb -->|"5. Tier-1 mount: ext4 (0700, MS_NOSUID|MS_NODEV)"| GStage
    GStage -->|"6. Tier-2 subPath & mountPath: open_tree/mount_setattr + MNT_DETACH Tier-1"| GUser

    classDef guest fill:#E8F5E9,stroke:#2E7D32,stroke-width:2px,color:#1B5E20
    classDef vmm fill:#E3F2FD,stroke:#1565C0,stroke-width:2px,color:#0D47A1
    classDef host fill:#FFF8E1,stroke:#F57F17,stroke-width:2px,color:#E65100
    classDef jfs fill:#F3E5F5,stroke:#6A1B9A,stroke-width:2px,color:#4A148C
    classDef remote fill:#ECEFF1,stroke:#455A64,stroke-width:2px,color:#263238

    class GUser,GStage,GVdb,GCtrl,GRoot guest
    class FCVol,FCVsock,FCRoot vmm
    class StateRoot,Fastlet,NVMeCache host
    class Seeds,ClaimImg,ClaimMeta jfs
    class SharedBackend,ArtifactStore remote
```

### Sandbox creation and volume mount sequence

Creating a volume-attached sandbox executes host lease acquisition, zero-copy provisioning, pre-jail single-file `MS_BIND`, VirtIO-PCI drive attachment, and two-stage guest mounting **entirely inside `VMMEngine` over `fsb-guest-control` (`vsock:1234`, host `CID == 2`)** before network/egress activation or user workload execution (`components/execd` remains untouched):

```mermaid
sequenceDiagram
    autonumber
    participant C as SDK / Caller
    participant S as OpenSandbox Server
    participant FP as FastPath / VolumeClaimTracker
    participant FL as Fastlet + VMMEngine
    participant VS as Host volumeStore Mount
    participant FC as Jailed Firecracker VMM
    participant GC as Guest fsb-guest-control (vsock:1234)

    C->>S: POST /v1/sandboxes (templateId, volumes=[pvc: ws-1, storageClass: fsb-blk, mountPath: /mnt/workspace, subPath: repo-a])
    S->>S: PoolCRReader check (runtime=firecracker + volumes_enabled) & RWO/ROX validation
    S->>S: Derive initial defaultFsUuid = uuid5(NS, "namespace/ws-1")
    S->>FP: CreateSandbox(volumes=[{claim: ws-1, defaultFsUuid, Unsafe, mounts: [/mnt/workspace, repo-a]}])
    alt Control-plane VolumeClaimTracker detects conflicting Running or Paused RWO/ROX claim
        FP-->>S: AlreadyExists (REASON_VOLUME_IN_USE)
        S-->>C: 409 Conflict (VOLUME::IN_USE)
    else Claim reserved in VolumeClaimTracker
        FP->>FL: Persist Sandbox CR & dispatch CreateSandbox (ResolveEndpoint gated: Ready=false)
    end

    FL->>VS: Data-plane lock seatbelt (F_OFD_SETLK / flock) + inspect meta.json & leases/
    alt Data-plane fence or ROX-on-needsRecovery check fails
        VS-->>FL: Fence conflict or RWO recovery required
        FL-->>FP: AlreadyExists (REASON_VOLUME_IN_USE) -> release VolumeClaimTracker reservation
        FP-->>S: AlreadyExists (REASON_VOLUME_IN_USE)
        S-->>C: 409 Conflict (VOLUME::IN_USE)
    else Data-plane fence acquired
        alt First creation (createIfNotExists=true and disk.ext4 absent)
            FL->>VS: copy_file_range / FICLONE (or SEEK_DATA fallback) .seeds/ext4-20Gi.seed -> disk.ext4.tmp
            FL->>VS: Pure-Go stamp defaultFsUuid (+0x68) & ^CRC32C (+0x3FC), fdatasync, write meta.json (schemaVersion=1, fsUuid), rename -> disk.ext4
        else Existing volume
            FL->>VS: Validate sizeBytes, load authoritative meta.json.fsUuid, bump volumeEpoch (if RWO)
        end
        FL->>VS: Write leases/rw.json (or leases/ro-{sandboxUID}.json) & fdatasync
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

    FL->>GC: CONNECT 1234 over guest-control.sock -> mount_volumes(epoch, volumes=[{fsUuid: meta.fsUuid, needsRecovery, mounts}])
    GC->>GC: Echo 1 > /sys/bus/pci/rescan, ensure /dev/vd[b-z], read offset 1024 superblock matching fsUuid
    GC->>GC: Optional in-guest e2fsck -fp (if !ReadOnly && needsRecovery) + Tier-1 mount (0700, MS_NOSUID|MS_NODEV) -> /.fast/volumes/{fsUuid}
    GC->>GC: Tier-2 mount: os.OpenRoot + open_tree/mount_setattr(NOSUID|NODEV[|RDONLY]) + move_mount -> hold superblock fd & MNT_DETACH Tier-1
    alt Any mount step fails
        GC->>GC: Close superblock fd & reverse-order umount(/mnt/workspace, /.fast/volumes/{fsUuid})
        GC-->>FL: Error response -> VMMEngine kills VMM, detaches jail bind & releases lease
        FL-->>FP: FailedPrecondition -> release VolumeClaimTracker reservation
        FP-->>S: FailedPrecondition
        S-->>C: 400 / 500 Create Failed
    else All volumes mounted
        GC->>GC: On cold boot (fsb.vol_init=1), touch /run/fsb-boot-mounts.ready to unblock Guest PID 1 (WORKDIR & execd)
        GC-->>FL: mount_volumes OK (Fastlet clears meta.json.needsRecovery iff !ReadOnly)
        FL->>FL: Complete sandbox.data-plane-ready (activate egress + OSEP-0035 runtime-init)
        FL-->>FP: Aggregate Ready = true (open ResolveEndpoint routing)
        FP-->>S: SandboxInfo (Ready = true)
        S-->>C: 201 Created (or 202 Pending converging asynchronously)
    end
```

### Sandbox deletion, volume flush, unmount, and cleanup sequence

Deleting a sandbox preserves `FastPath.DeleteSandbox`'s non-blocking `204 No Content` contract (setting `DeletionTimestamp` on the `Sandbox` CR and transitioning owned claims in `VolumeClaimTracker` to `Releasing` so any immediate same-claim `CreateSandbox` awaits teardown completion rather than hitting a false `409`) while `SandboxReconciler` and `Fastlet` asynchronously execute a strict six-step teardown barrier — **revoke route → bounded in-guest `quiesce_volumes(unmount)` via `vsock:1234` (flush guest page cache & JBD2 journal to `virtio-blk` before VMM exit, marking `needsRecovery=true` on timeout) → terminate VMM → host `fdatasync` + `POSIX_FADV_DONTNEED` → detach `Fastlet` Jail `MS_BIND` (`MNT_DETACH`) before `RemoveAll` → release `VolumeDriver` lock/lease, remove finalizer, and clear `VolumeClaimTracker` `Releasing` gate (conditionally reclaiming auto-delete claims)**:

```mermaid
sequenceDiagram
    autonumber
    participant C as SDK / TTL Sweeper
    participant S as OpenSandbox Server
    participant FP as FastPath / Reconciler / ClaimTracker
    participant FL as Fastlet + VMMEngine
    participant GC as Guest fsb-guest-control (vsock:1234)
    participant FC as Jailed Firecracker VMM
    participant VS as Host volumeStore Mount
    participant Obj as Shared Storage Backend

    C->>S: DELETE /v1/sandboxes/{id} (or Sandbox TTL expiration)
    S->>FP: DeleteSandbox(namespace, id)
    FP->>FP: Set Sandbox DeletionTimestamp & mark VolumeClaimTracker claims Releasing(sandboxUID)
    FP-->>S: DeleteResponse (async finalizer teardown scheduled)
    S-->>C: 204 No Content
    FP->>FL: Reconcile Terminating sandbox: revoke ResolveEndpoint route & run egress REMOVE_BINDING

    alt Volume attached in RWO (read-write) mode
        FL->>GC: Bounded quiesce_volumes(action="unmount", timeout=5s) over guest-control.sock
        alt Guest responds within 5s
            GC->>GC: syncfs(superblock fd) + close fd + umount Tier-2 mountPaths (or MNT_DETACH + FIFREEZE if busy)
            GC-->>FL: Guest dirty pages & ext4 journal flushed over virtio-blk
        else Guest unresponsive / timeout
            FL->>VS: Mark meta.json.needsRecovery = true (triggers in-guest e2fsck -fp on next RWO attach)
        end
    end

    FL->>FC: Stop Firecracker VMM process (SIGTERM / process exit)
    Note over FC: Guest vCPUs halt (no further block writes), kernel auto-destroys VMM private CLONE_NEWNS mounts

    alt Volume attached in RWO (read-write) mode
        FL->>VS: fdatasync(volFd) on open disk.ext4 descriptor
        VS->>Obj: Flush remaining dirty extents / slices & commit backend metadata
        Obj-->>VS: Durable ACK
        FL->>VS: posix_fadvise(volFd, 0, 0, POSIX_FADV_DONTNEED) & close(volFd)
    else Volume attached in ROX (read-only) mode
        FL->>VS: posix_fadvise(volFd, 0, 0, POSIX_FADV_DONTNEED) & close(volFd)
    end

    FL->>FL: umount2(jailRoot/volumes/vol-0.img, MNT_DETACH) in Fastlet mntns (prevents EBUSY)
    FL->>FL: os.RemoveAll(jailRoot) to reclaim local stateRoot directory

    FL->>VS: Acquire driver exclusive lock on leases/.ctl.lock & remove leases/rw.json (or ro-{sandboxUID}.json)
    alt deleteOnSandboxTermination == true AND createdBySandboxUID == sandbox.UID AND leases/ is empty
        FL->>VS: Atomic rename {claimDir} -> .deleting-{claimName}-{uid} & os.RemoveAll
        VS->>Obj: Unlink inode & reclaim backing storage blocks/slices
        FL->>VS: Close lock fd & remove .deleting directory
    else Retain persistent volume (default, pre-existing claim, or active ROX readers remain)
        FL->>VS: Close lock fd (releases data-plane lock, disk.ext4 stays ready for cross-node attach)
    end

    FL-->>FP: Teardown complete -> remove Sandbox finalizer & close VolumeClaimTracker Releasing channel
```

> **Note on `Pause` vs `Delete` flushing**: Because guest `ext4` mounts use `commit=30` under `cache_type: "Unsafe"`, host `fdatasync(volFd)` alone cannot flush dirty pages still buffered in the guest kernel. Both `Pause` (`quiesce_volumes(action="freeze")`) and `Delete` (`quiesce_volumes(action="unmount")`) flush guest dirty pages and JBD2 journal state over `vsock:1234` *before* halting vCPUs or stopping the VMM (see Sections 6 and 7 for exact state transitions).

### Contract summary

| Layer | Owner | Responsibility in This OSEP |
| --- | --- | --- |
| Shared `volumeStore` mount | Cluster operator (Kernel-CSI `RWX` `PVC` `existingClaim` or `/etc/fstab` for NFSv4.0+ / kernel CephFS; host `systemd` + `hostPath` for JuiceFS CE/EE) | Provides a Close-to-Open (`cto`) coherent shared filesystem at `runtime.volumeStore.mountPath` (default `/var/lib/fast-sandbox/volumes`, `driver: auto`; FUSE backends such as JuiceFS CE `>= v1.2.1` / EE `>= v5.1+` require host `systemd` with `writeback=false` and CE `--open-cache=0`) |
| Node admission & seeds | `firecracker-agent` (`fast-sandbox`) | Runs `CheckVolumeStoreMount` (mount boundary, CSI-FUSE fail-closed guard, shared `VolumeDriver.Probe`, `.seeds/` init) and manages `fast-sandbox.io/volume-store-ready=true` |
| Public API & pool check | `opensandbox-server` (`schema.py`, `cr_reader.py`, `create_mapping.py`, `constants.py`, `config.py`, `template_service.py`) | Accepts `Volume.pvc` (`RWO`/`ROX`, `storageClass` = `"fsb-blk"` / `"fsb-blk-sync"`) on `fsb` Firecracker pools advertising `volumes_enabled`, adds `VOLUME::IN_USE` & `VOLUME::CAPACITY_MISMATCH`, derives initial `UUIDv5` `defaultFsUuid`, coordinates `entrypointPolicy` with `OSEP-0035` (`"restart"` for deferred templates or prewarmed templates whose `workingDir` overlaps a `mountPath`, preserving `"keep"` otherwise), stamps `sandbox.fast.io/pci-enabled: "true"` on server-created `SandboxTemplate` CRs when server-internal `kubernetes.template_pci_enabled` is enabled (without modifying Template OpenAPI), and emits `FastPath` `volumes[]` |
| Control-plane claim admission | `FastPath` + `Orchestrator` (`fast-sandbox`) | Maintains `VolumeClaimTracker` hydrated from non-terminal `Sandbox` CRs' `spec.volumes` to enforce backend-independent `RWO`/`ROX` admission (`409 VOLUME::IN_USE`) across `Running` and `Paused` sandboxes, transitions deleting claims to `Releasing` on `DeleteSandbox` (allowing immediate same-claim `CreateSandbox` calls to perform a bounded wait for finalizer release), and drives unassigned `Paused` delete volume reclamation from the singleton controller |
| Pluggable `VolumeDriver` & VMM lifecycle | `Fastlet` (`internal/volume/{contract,factory,drivers}`) + `directvm` + `VMMEngine` + `NodeJanitor` | Assembles backend-specific `VolumeDriver` + independent `ProbeFunc` + LIFO `Close` (mirroring `FSEP-0006` `runtime/factory`), isolating backend-customized provisioning, locking, flush/cache eviction, and attachment (`file-bind` vs `block-device`, `IOEngine`) behind `PreparedVolume`; `driver: auto` selects among built-in `nfs4`, `juicefs`, `cephfs`, and `posix` drivers (with a Phase 2+ seam for node-local UDS external driver plugins) |
| Guest filesystem mount & quiesce | `fsb-guest-control` + `sandbox-init` (`fast-sandbox`) | Receives `mount_volumes` and `quiesce_volumes` (`freeze`/`thaw`/`unmount`) over private `virtio-vsock:1234` (host `CID == 2`, dynamic `ServeOne` deadline), rescans PCI, matches `/dev/vd[b-z]` raw `ext4` superblock `fsUuid`, runs in-guest `e2fsck -fp` on RW `needsRecovery`, mounts `0700` `/.fast/volumes/<fsUuid>` with `MS_NOSUID\|MS_NODEV`, attaches `subPath` -> `mountPath` via `os.OpenRoot` + `open_tree`/`mount_setattr`, retains an internal superblock fd, and `MNT_DETACH`es Tier-1 staging (`components/execd` untouched) |

### Phase 0 bare-metal KVM benchmark evidence

Before finalizing this OSEP, all nine functional, small-file, and lifecycle gates were verified on a bare-metal KVM host running the two-node `fast-sandbox` integration environment against the **JuiceFS object-storage reference profile** (standalone harness landed in [PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593), `scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`) with JuiceFS CE `v1.3.0` (`--block-size 4096`) backed by Redis + RustFS S3 and a PCI-enabled Firecracker build (`opensandbox-group/fast-sandbox#261`) on a `4 GiB` volume (`5,000 × 4 KiB` small files with full SHA-256 verification + `200` explicit `fsync`s):

| Stage / Metric | Host Direct JuiceFS POSIX | **Firecracker `virtio-blk` (`fsb-blk` Default)** | Firecracker `virtio-blk` (`fsb-blk-sync`) |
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

**End-to-end sandbox lifecycle overhead (`Create` / `Pause` / `Resume` / `Delete` on a `4 GiB` `fsb-blk` volume over `virtio-vsock`, JuiceFS reference profile)**:

| Lifecycle Chain | Volume Overhead Delta (`Δ`) | Per-Step Breakdown | Baseline VMM / Sandbox Reference |
| --- | --- | --- | --- |
| **`Create` (First-Time New Volume)** | **`+78.59 ms`** | `lease=16.52 ms` + `copy_file_range=25.92 ms` (`0` S3 PUTs) + `raw_sb_uuid_crc32c=5.28 ms` + `prebind=0.61 ms` + `PUT /drives=8.27 ms` + `vsock_mount_rpc=21.99 ms` (`in_guest=21.51 ms`) | Sandbox E2E Create (no volume): `1,550 ms` (`+5.1%`) |
| **`Create` (Existing Volume — Warm Cache)** | **`+32.00 ms`** | `lease=10.01 ms` + `prebind=0.61 ms` + `PUT /drives=8.27 ms` + `vsock_mount_rpc=13.11 ms` | Sandbox E2E Create (no volume): `1,550 ms` (`+2.1%`) |
| **`Create` (Existing Volume — Cross-Node Cold Cache)** | **`+52.25 ms`** | `lease=13.92 ms` + `prebind=0.61 ms` + `PUT /drives=12.03 ms` + `vsock_mount_rpc=25.69 ms` | Sandbox E2E Create (no volume): `1,550 ms` (`+3.4%`) |
| **`Pause` (`FIFREEZE` + Host `fdatasync`, `500 × 4 KiB` = `2 MiB` dirty + open un-`fsync`ed fd)** | **`+35.09 ms`** | `vsock_fifreeze_rpc=27.73 ms` (`in_guest=27.18 ms`) + `host_fdatasync_and_paused_lease=7.36 ms` (immediate cold-cache `e2fsck -fn` PASS) | Firecracker `Paused` + `snapshot/create`: `641.58 ms` (`+5.5%`) |
| **`Resume` (Cross-Node Cold Cache, zero `PUT /drives` / `mount`)** | **`+46.43 ms`** (`~27.6 ms` pure thaw) | `lease_epoch=26.01 ms` + `prebind=0.61 ms` + `vsock_fithaw_and_cold_verify=19.81 ms` (`in_guest_fithaw=0.49 ms`; includes cold-fetching & SHA-256 verifying `500` pre-pause files + open-fd append) | Firecracker `snapshot/load` + `Resumed`: `29.84 ms` |
| **`Delete` (Pre-Stop `syncfs+umount` + Host `fdatasync`, `100 × 4 KiB` = `400 KiB` un-`fsync`ed `commit=30` dirty pages)** | **`+20.82 ms`** | `vsock_quiesce_unmount_rpc=19.67 ms` (`in_guest=13.37 ms`) + `host_fdatasync_and_lease_release=1.15 ms` (post-delete cold `e2fsck -fn` + `debugfs` durability PASS) | Firecracker VMM `SIGTERM` exit: `61.40 ms` |

### Notes/Constraints/Caveats

- **Stock `4 MiB` JuiceFS `--block-size` is optimal on the JuiceFS profile**: Bare-metal KVM testing compared `--block-size 1024` (`1 MiB`) against JuiceFS's default `--block-size 4096` (`4 MiB`). Small-file throughput inside the guest was identical, while boundary `fdatasync` on `4 MiB` blocks completed `5.5x` faster (`34–35 ms` / `18–21` S3 PUTs vs `191 ms` / `68` S3 PUTs). Operators do not need to reformat existing `4 MiB`-block JuiceFS volumes.
- **Durability contract of `fsb-blk` vs `fsb-blk-sync`**: Under the default `fsb-blk` class (`cache_type: "Unsafe"`), guest `fsync()` calls commit into guest/host kernel page cache during normal execution and become durable in the shared storage backend at clean lifecycle transitions (`Pause`, `Stop`, `Delete`) plus periodic Linux writeback. An ungraceful bare-metal host kernel panic or power loss can lose recent seconds of in-flight writes (analogous to `ext4` delayed allocation without battery-backed cache), though cross-node `Pause -> Resume` is 100% durable because `Pause` blocks on guest `FIFREEZE` + host `fdatasync(fd)`. Workloads requiring crash durability against sudden host power failure on every transaction (e.g., financial ledgers or critical SQLite WALs) can select `storageClass: "fsb-blk-sync"` (`cache_type: "Writeback"`).
- **Per-sandbox drive limit and immutable volume size**: Phase 1 caps `volumes[]` on `fsb` at **8 `Volume.pvc` mounts per sandbox** (`/dev/vdb` through `/dev/vdi`, leaving ample PCI slots within Firecracker's 32-device PCI bus). Once a `claimName` is provisioned, its `disk.ext4` capacity is fixed; if a subsequent request specifies `createIfNotExists: true` with a *larger* `storage` hint than `meta.json.sizeBytes`, `Fastlet` rejects the request with `400 VOLUME::CAPACITY_MISMATCH` rather than silently mounting a smaller disk (omitting `storage` or specifying `<= meta.json.sizeBytes` succeeds).
- **Multiple mounts of the same `claimName` within one sandbox**: Matching `KubernetesService` (`kubernetes_service.py`), a single sandbox may mount different `subPath` directories of the same `claimName` at multiple `mountPath` targets (provided `createIfNotExists`, `deleteOnSandboxTermination`, and `storageClass` match across entries): `opensandbox-server` deduplicates `FastPath` `volumes[]` to **one** `SandboxVolume` (`virtio-blk` drive) per `claimName` (read-write if any entry has `readOnly: false`, else read-only) carrying all requested `mounts[]` targets so `fsb-guest-control` attaches each `subPath` (applying `MOUNT_ATTR_RDONLY` atomically on read-only `mountPath` entries even when the underlying drive is RW).

### Risks and Mitigations

- **Misconfigured backend cache flags (e.g., JuiceFS `--writeback` / CE `--open-cache > 0`, or NFSv3 / `nocto`) causing cross-node `ext4` corruption**: Mitigated by code, not documentation alone — `CheckVolumeStoreMount` inspects the mounted filesystem (`driver: auto | juicefs | nfs4 | cephfs | posix`) and refuses to mark the node `fast-sandbox.io/volume-store-ready=true` whenever backend coherence flags violate Close-to-Open + synchronous `fdatasync` semantics.
- **Host FUSE storage daemon OOM kill or Pod-lifecycle coupling**: When using FUSE-based shared filesystems such as JuiceFS or `ceph-fuse`, embedding the daemon inside `firecracker-runtime` or `Fastlet` Pods is prohibited; the reference `systemd` unit runs with `OOMScoreAdjust=-999`, bounded `MemoryMax` + `GOMEMLIMIT` (on JuiceFS CE), and `Before=kubelet.service`, while `helm` chart documentation raises `nodeReadiness.minMemory` to `6GiB–8GiB` when host FUSE caching is active.
- **Local NVMe cache starving `stateRoot` (`minFree: 10GiB`)**: When a backend read cache (such as JuiceFS `--cache-dir`) shares a disk with `runtime.stateRoot`, operators configure explicit `--cache-size` alongside `--free-space-ratio=0.15` so LRU eviction triggers well above `firecracker-agent`'s `10GiB` readiness floor.
- **JuiceFS CE local background compaction noisy-neighbor spikes**: Using `fsb-blk` (`cache_type: "Unsafe"`) coalesces random 4 KiB guest writes into contiguous slices before hitting object storage (`18` S3 PUTs / `18` metadata transactions vs `5,200` PUTs / `31,939` transactions on direct POSIX), eliminating >99.6% of small-slice fragmentation at the source; operators running heavy random-overwrite workloads on JuiceFS CE can offload `juicefs gc --compact` to non-compute maintenance hosts or adopt JuiceFS EE centralized compaction workers.
- **Malicious symlink or staging-mount traversal inside a guest rootfs escaping `subPath` or per-mount `readOnly`**: `fsb-guest-control` mounts Tier-1 `/.fast/volumes/<fsUuid>` (`0700`) with `MS_NOSUID|MS_NODEV`, resolves `subPath` and `target.MountPath` strictly inside `os.OpenRoot`, re-verifies the canonical target path against reserved guest prefixes (`/`, `/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`), attaches each Tier-2 target via `open_tree(OPEN_TREE_CLONE)` + `mount_setattr(MOUNT_ATTR_NOSUID|MOUNT_ATTR_NODEV[|MOUNT_ATTR_RDONLY])` + `move_mount`, holds an internal `O_DIRECTORY|O_CLOEXEC` superblock fd for `FIFREEZE`/`syncfs`, and immediately `MNT_DETACH`es `/.fast/volumes/<fsUuid>` so in-guest processes (even `root`) cannot traverse the full volume root to bypass `subPath` isolation or per-mount read-only constraints.
- **Crafted `ext4` block image attacking privileged host userspace tools (`libext2fs`)**: Once `disk.ext4` has been exposed to any microVM, neither host `Fastlet` nor `NodeJanitor` ever mounts it or runs `e2fsck`/`resize2fs` on the host (offline `resize2fs` runs solely on freshly cloned, never-mounted trusted `.seeds/` files during initial creation); post-crash filesystem checks (`e2fsck -fp` / kernel JBD2 replay) execute strictly inside an `RWO` target Firecracker microVM via `fsb-guest-control`, and `ROX` mounts are rejected until recovery completes.

## Design Details

### 1. Pluggable shared-filesystem volumeStore contract, driver selection, and reference profiles

OpenSandbox and `fast-sandbox` adopt the same storage ownership boundary established in `docs/architecture/fast-sandbox/storage.md` for `stateRoot` and S3 artifact stores: **Phase 1 ships file-backed `fsimage` drivers (`driver: auto` by default) that consume an operator-provided shared filesystem mounted at `runtime.volumeStore.mountPath` (default `/var/lib/fast-sandbox/volumes`, delivered via a Kernel-CSI `RWX` `PVC` or host `hostPath`) exclusively through standard Linux VFS syscalls — holding zero storage cluster credentials or vendor CLIs in runtime containers**.

#### Minimum POSIX shared-filesystem backend contract

Any shared host filesystem mounted at `runtime.volumeStore.mountPath` is eligible when it satisfies four VFS invariants:

1. **Sparse files and in-place random `pwrite(2)`**: Must allocate sparse logical capacities without eager zero-filling and overwrite arbitrary 4 KiB blocks in place (satisfied by NFSv4.0+, JuiceFS CE/EE, CephFS, Lustre, GPFS, WekaFS, 3FS, and single-node XFS/ext4; excludes whole-object FUSE wrappers such as `s3fs` or `ossfs 1.0`).
2. **Close-to-Open (`cto`) cross-node cache coherence + synchronous `fdatasync(2)`**: Once Node A completes `fdatasync(volFd)` + `close(volFd)` at a `Pause` or `Delete` boundary, a subsequent `open("disk.ext4")` on Node B must observe 100% of committed blocks without serving stale client cache pages.
3. **Mountpoint device isolation (`st_dev != parent.st_dev`)**: Prevents silent write-through onto the host OS root disk `/` when the shared filesystem is unmounted or disconnected (`ENOTCONN`); single-node development/CI environments using a plain local directory must opt into `driver: posix` with `allowRootDevice: true` explicitly.
4. **Fast seed cloning (zero-copy `copy_file_range` / `FICLONE` with automatic `SEEK_DATA` sparse fallback)**: `Fastlet` attempts `unix.CopyFileRange` / `FICLONE` first (`~25 ms` zero-copy on JuiceFS, XFS `reflink=1`, CephFS, and NFSv4.2) and automatically degrades to `SEEK_DATA` / `SEEK_HOLE` sparse-extent copying + `ftruncate` (`< 30 ms` for the few hundred KiB of `ext4` metadata in a `lazy_itable_init=1,lazy_journal_init=1` seed) when a backend returns `EOPNOTSUPP`, `EXDEV`, or `ENOSYS`.

#### Host mount vs. Kubernetes CSI delivery matrix

A recurring operational question is whether `volumeStore` can be mounted via **Kubernetes CSI** instead of a host-level mount. Per the Kubernetes CSI specification, `kubelet` never mounts a CSI volume onto an arbitrary standalone host directory (such as `/var/lib/fast-sandbox/volumes`) without a consuming Pod — it only publishes mounts under `/var/lib/kubelet/pods/<pod-uid>/volumes/kubernetes.io~csi/...` for scheduled Pods. Furthermore, because Firecracker opens `disk.ext4` once and holds that raw `struct file *` descriptor open for the entire microVM lifetime, **kernel-client CSI drivers and FUSE-based CSI drivers have fundamentally different failure semantics**:

| Delivery Mode | Supported Backends | Verdict | Technical Rationale |
| --- | --- | --- | --- |
| **1. Host `systemd` / `/etc/fstab` mount + `hostPath` (`HostToContainer`)** | **All backends** (`nfs4` NFSv4.0+, `juicefs` CE/EE, kernel `cephfs`, Lustre, 3FS, local XFS) | **Supported (Mandatory for FUSE/JuiceFS)** | Runs outside `kubelet` Pod eviction (`OOMScoreAdjust=-999`), guarantees `Before=kubelet.service` startup/drain ordering (outliving all `Fastlet` `Pause`/`fdatasync` flushes on node shutdown), supports `juicefs mount -d` `/dev/fuse` fd handoff without breaking open VMM `virtio-blk` fds, and shares one path cleanly across `opensandbox-system` (`firecracker-runtime`/`janitor`) and `opensandbox-dataplane` (`SandboxPool` `fastlet` Pods). |
| **2. Kubernetes CSI `RWX` `PersistentVolumeClaim` (`volumeStore.existingClaim`) mounted into `firecracker-runtime` & `Fastlet` Pods** | **Kernel-client CSI drivers only** (Alibaba Cloud NAS / AWS EFS / GCP Filestore / Azure Files NFSv4.0+ CSI, kernel `ceph` CephFS CSI, Lustre CSI) | **Supported (Recommended Zero-Daemon Cloud Default for Kernel CSI)** | `Fastlet` spawns `jailer` inside its own container mount namespace (`internal/runtime/firecracker/launcher.go`), so `jailRoot/volumes/vol-<i>.img` inherits the Pod's CSI mount cleanly; because the filesystem client lives in the host Linux kernel (zero userspace `MountPod`), rolling CSI node DaemonSets or restarting `fastlet` in place causes **zero `ENOTCONN`** on live VMM fds. When `systemNamespace` and `resourceNamespace` differ, operators bind static `PV`/`PVC` pairs in both namespaces pointing to the same export root. |
| **3. Kubernetes CSI `RWX` `PVC` with FUSE-based CSI drivers** (JuiceFS CSI `MountPod` or `Sidecar`, `ceph-fuse` CSI, `ossfs` CSI) | None | **Unsupported / Rejected by Preflight** | **(a) Permanent `ENOTCONN` on open VMM fds**: While CSI `MountPod` auto-recovery heals the mountpoint path for *new* `open()` calls, any `MountPod` restart, OOM eviction, or recreate without `/dev/fuse` fd pass-through permanently disconnects the old kernel FUSE `super_block` (`fc->connected = 0`), causing unrecoverable `ENOTCONN` (`virtio-blk` `EIO`) on already-open Firecracker `disk.ext4` descriptors; **(b) Node-drain race**: `kubectl drain` can evict `MountPod`s before `Fastlet` finishes `Pause` `fdatasync`; **(c) Sidecar isolation**: `Sidecar` mode duplicates FUSE memory per Pod and severs `/dev/fuse` on in-place `Fastlet` container restarts. |
| **4. Privileged Kubernetes DaemonSet (`Bidirectional` propagation) mounting FUSE onto host `/var/lib/fast-sandbox/volumes`** | None | **Unsupported** | A DaemonSet `RollingUpdate` or Pod restart kills the container cgroup/PID namespace and terminates the FUSE process without `/dev/fuse` fd inheritance, triggering the exact same live-VMM `ENOTCONN` / `EIO` failure as CSI `MountPod` restarts. |

To prevent accidental production misconfiguration, when `volumeStore.existingClaim` is used (`FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc`) and `CheckVolumeStoreMount` observes `statfs.Type == 0x65735546` (`FUSE_SUPER_MAGIC`), preflight **fails closed** with an actionable error instructing the operator to mount FUSE on the host via `systemd` (`Before=kubelet.service`) and use `hostPath`.

#### Backend driver selection guide and NFSv4.0+ compatibility

`runtime.volumeStore.driver` defaults to `auto` (detecting the active mount via `statfs.Type` + mount options, while allowing explicit `nfs4 | juicefs | cephfs | posix` selection). Operators can choose the backend profile that matches their existing infrastructure:

| Driver | Good Fit | Trade-offs to Consider |
| --- | --- | --- |
| **`nfs4` (Managed Cloud NAS Reference — NFSv4.0 / 4.1 / 4.2)** | Teams on managed cloud NAS (Alibaba Cloud General-purpose NAS [`vers=4.0`], AWS EFS, GCP Filestore, Azure Files [`vers=4.1+`]) can reuse the built-in Linux kernel client and existing NAS CSI `RWX` `PVC`s (`volumeStore.existingClaim`) or `/etc/fstab` mounts without operating host FUSE daemons or metadata clusters. | Minor-version capabilities, server lock quotas, and metadata IOPS vary across NAS tiers: `v4.0`/`v4.1` lack `v4.2` server-side `CLONE`/`COPY` (relying on `SEEK_DATA` sparse seed copy) and `v4.0` lacks `v4.1` `CREATE_SESSION` slot tables (see note below). Verify provisioning latency and server lock limits at target sandbox density. |
| **`juicefs` (Object-Storage Reference — CE `>= v1.2.1` / EE `>= v5.1+`)** | Teams building on S3/OSS object storage get low storage cost, `~25 ms` `0`-PUT metadata-only `FUSE_COPY_FILE_RANGE` seed cloning, local NVMe read caching, and the `27k files/s` (`84x`) small-file throughput demonstrated in `#3593`. | Requires a host-managed `systemd` FUSE client (`Before=kubelet.service`, `OOMScoreAdjust=-999`, `6GiB+` node `minMemory`; CSI `MountPod` is unsupported). Self-hosted CE deployments also operate a metadata engine (Redis/PostgreSQL/TiKV) and periodic slice compaction. |
| **`cephfs` (Kernel `ceph` Client / CSI)** | On-premises or bare-metal clusters with an existing Ceph deployment can reuse shared storage directly through the Linux kernel `ceph` client and CephFS Kernel-CSI `RWX` `PVC`s. | Standing up a new Ceph cluster solely for sandbox volumes carries high operational overhead; MDS lock and crash-recovery throughput should be validated at target density. |
| **`posix` (Local Host XFS / ext4)** | Zero-dependency single-node development, local evaluation, and fast CI pipelines (`XFS` `reflink=1` `FICLONE`). | `disk.ext4` lives on one host disk, so sandboxes cannot `Resume` or re-attach volumes across different nodes. |

- **Why `NFSv4.0` is supported alongside `NFSv4.1` / `NFSv4.2` (while `NFSv3` is rejected)**: Several cloud NAS offerings — notably Alibaba Cloud General-purpose NAS — support `NFSv3` and `NFSv4.0` (`RFC 7530`) rather than `NFSv4.1`. Unlike `NFSv3` (which relies on stateless `rpc.statd`/NLM locking with weak crash recovery), **`NFSv4.0` satisfies every Phase 1 correctness guarantee**: sparse files with in-place `pwrite(2)`, Close-to-Open (`cto`) cache coherence, synchronous `fdatasync(2)` (`COMMIT`), and stateful lease-backed `fcntl(F_OFD_SETLK)` byte-range locks over the wire (`local_lock=none` by default in the Linux `nfs4` client). Compared with `v4.1+` (`CREATE_SESSION` exactly-once semantics) and `v4.2` (server-side `CLONE`/`COPY`), `v4.0` carries two bounded operational differences: (1) seed cloning falls back automatically to `fsimage.CopySparseExtents` (`SEEK_DATA`/`SEEK_HOLE`, copying only the few hundred KiB of allocated `ext4` metadata blocks in `< 30 ms`), and (2) after an ungraceful hard node panic where `LOCKU` is never sent, an `NFSv4.0` server retains the dead client's byte-range lock until its lease grace period expires (typically `45–90s` on managed NAS, during which new attachments fail closed with `409 VOLUME::IN_USE` rather than risking corruption, while normal `RWO`/`ROX` scheduling mutual exclusion lives in control-plane `FastPath` `VolumeClaimTracker`). Recommended NAS mount options: `vers=4.1` when available or `vers=4.0` on v4.0-only NAS tiers, with `hard,timeo=600,retrans=2,rsize=1048576,wsize=1048576,noresvport` (and never `nocto` or `local_lock=all|posix`).

#### Host-mounted JuiceFS reference profile requirements (CE and EE)

When operators choose the `juicefs` object-storage profile (`driver: auto` / `juicefs`), both Community Edition (`CE >= v1.2.1`) and Enterprise Edition (`EE >= v5.1+`) must run as host-level `systemd` services satisfying the coherence contract below:

| Requirement | Community Edition (`CE >= v1.2.1`) | Enterprise Edition (`EE >= v5.1+`) | Enforcement |
| --- | --- | --- | --- |
| Write mode | `writeback=false` (default; omit `--writeback`) | `writeback=false` (default; omit `--writeback`) | Verified by `CheckVolumeStoreMount` (`juicefs` inspector) via `.jfs.config` / `.config` |
| Cross-node cache coherence | `--open-cache=0` (default; never set `> 0`) | Server-pushed active cache invalidation (`--open-cache=0` recommended) | Verified by `CheckVolumeStoreMount` (`OpenCache == 0` when CE config present) |
| Daemon lifecycle | Standalone host `systemd` unit (`juicefs mount -d`); reload via `juicefs mount -d` `/dev/fuse` fd handoff | Standalone host `systemd` unit (`jfsmount`); reload via smooth fd handoff or `kubectl jfs upgrade` | Never co-located in `firecracker-runtime` or `Fastlet` Pods |
| Memory isolation | `OOMScoreAdjust=-999`, `GOMEMLIMIT` (`~0.75 × MemoryMax`), `bdi/max_ratio=15` | `OOMScoreAdjust=-999`, bounded `MemoryMax`, `bdi/max_ratio=15` | Node `minMemory` raised to `6GiB–8GiB` when FUSE caching is enabled |
| Crash self-healing | `ExecStartPre` checks `! stat <mountPath>` (`ENOTCONN`) -> `umount -l` before remounting; `HostToContainer` propagation heals live `Fastlet` Pods automatically | Identical `ExecStartPre` `ENOTCONN` cleanup + `HostToContainer` propagation | `CheckVolumeStoreMount` withdraws `volume-store-ready` label while unhealthy |

#### Automated pluggable node admission (`CheckVolumeStoreMount` in `firecracker-agent`)

When `volumeStore.mountPath` is configured in `agent.yaml`, `firecracker-agent`'s `hostready` loop runs `CheckVolumeStoreMount` on startup and every readiness interval, reusing the active `VolumeDriver`'s `ProbeFunc` (see Section 4 driver table for per-driver coherence checks):

1. **Mountpoint boundary, CSI-FUSE guard, & driver `Probe`**: Verifies `st_mp.Dev != st_parent.Dev` (unless `driver == "posix" && allowRootDevice == true`), rejects `FUSE_SUPER_MAGIC` when `FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc`, resolves `driver: auto` by `statfs.Type` (`0x65735546` + `.jfs.config`/`.config` -> `juicefs`; `0x6969` -> `nfs4`; `0x00c36400` -> `cephfs`; otherwise `posix`), executes the driver's `ProbeFunc` (including a write + `fdatasync` health check under `<mountPath>/.probe/`), and initializes read-only `.seeds/ext4-<tier>.seed` files (`mkfs.ext4 -F -m 0 -O metadata_csum,metadata_csum_seed -E lazy_itable_init=1,lazy_journal_init=1`) under `<mountPath>/.seeds/.init.lock`.
2. **Node scheduling label**: Publishes `fast-sandbox.io/volume-store-ready=true` on the Kubernetes `Node` when all checks pass, and withdraws it (without affecting `fast-sandbox.io/firecracker-node=true` for non-volume pools) whenever the mount becomes unhealthy.

### 2. Public API mapping on Volume.pvc (OpenAPI and opensandbox-server)

#### OpenAPI contract (`specs/sandbox-lifecycle.yml`) and request schema (`api/schema.py`)

No new request structs or fields are added to `specs/sandbox-lifecycle.yml`:

- Update description prose on `PVC` (`specs/sandbox-lifecycle.yml`) and `CreateSandboxRequest.template_id` (`api/schema.py`) to document Fast Sandbox (`fsb`) behavior:
  - In `schema.py`, remove `"volumes": self.volumes is not None` from `CreateSandboxRequest.validate_source_and_entrypoint`'s `templateId` static conflict map. Because attached data volumes are mounted outside the Golden rootfs (`/dev/vda`) by `fsb-guest-control` after snapshot load, they do not mutate the Golden template's baked rootfs shape.
  - Backend-specific restrictions (`Volume.pvc` supported on `volumeStore`-enabled `fsb` pools; `Volume.host` and `Volume.ossfs` rejected with `400 FSB::API_NOT_SUPPORTED`) remain enforced authoritatively in `create_mapping.py`.
- Scoped refinement of [OSEP-0003](0003-volume-and-volumebinding-support.md) non-goals and new server surface: while `OSEP-0003` left cross-sandbox locking out of scope for directory/CSI container mounts, raw `ext4` block images on `fsb` physically require single-writer / multi-reader fencing to prevent filesystem corruption. `opensandbox-server` therefore adds `SandboxErrorCodes.VOLUME_IN_USE = "VOLUME::IN_USE"` (`409 Conflict`) and `SandboxErrorCodes.VOLUME_CAPACITY_MISMATCH = "VOLUME::CAPACITY_MISMATCH"` (`400 Bad Request`) in `services/constants.py`, and pre-validates `pvc.storage` against a hardcoded `1024Gi` (`1Ti`) ceiling in `create_mapping.py` (no new `[storage]` config knob in Phase 1).
- **Template PCI opt-in without modifying Template OpenAPI (`POST /v1/templates`)**: To keep PCI rollout blast-radius bounded while supporting both **OverlayBD/OCI** (production default) and **Native** templates, Phase 1 does **not** add PCI fields to the public Template OpenAPI schema. Instead:
  - In `fast-sandbox`, `SandboxTemplateReconciler` supports a format-agnostic per-template canary annotation `sandbox.fast.io/pci-enabled: "true" | "false"` (defaulting to `"false"`, fail-closed on invalid values, mirroring `sandbox.fast.io/build-node-selector`, tracked in `opensandbox-group/fast-sandbox#497`), propagating PCI build enablement into both OverlayBD/OCI (`fsb-vm` / `oci_template.go` / `artifact_store_oci.go`, `opensandbox-group/fast-sandbox#492`, refs `#254`) and Native (`opensandbox-group/fast-sandbox#261`) template builds.
  - In `opensandbox-server`, a server-internal config knob `kubernetes.template_pci_enabled: bool = False` (`config.py`, following the `kubernetes.template_mitm_ca_secret` pattern) instructs `FastSandboxTemplateService._build_crd()` (`template_service.py`) to stamp `metadata.annotations["sandbox.fast.io/pci-enabled"] = "true"` on server-created `SandboxTemplate` CRs (OverlayBD and Native) for integration testing and staged cluster opt-in, while operators can still canary individual `SandboxTemplate` CRs directly via annotation.

#### `Volume.pvc` field semantics on Fast Sandbox

| Field | `fsb` Behavior | Validation / Error |
| --- | --- | --- |
| `pvc.claimName` | Maps to `<volumeMountPath>/claims/<k8s-namespace>/<claimName>/` | Existing DNS-label regex (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, max 63 chars on `fsb` so claim names remain 100% valid Kubernetes CR names for future `SandboxVolume` / `/v1/volumes` adoption) |
| `pvc.createIfNotExists` | `true` (default): clones `disk.ext4` from `.seeds/` on first use; `false`: requires existing `meta.json` + `disk.ext4` | Missing claim when `false` fails create with `404 VOLUME::PVC_NOT_FOUND` |
| `pvc.deleteOnSandboxTermination` | `true`: removes the claim directory on sandbox `Delete`/TTL expiry **only if** this sandbox created the claim (`meta.json.createdBySandboxUID == sandbox.UID`) | Conflicting flags across multiple `volumes[]` entries referencing the same `claimName` fail with `400 SANDBOX::INVALID_PARAMETER` |
| `pvc.storage` | Sparse `ext4` capacity (e.g., `"10Gi"`, `"20Gi"`); defaults to `[storage].volume_default_size` (`"1Gi"`) when omitted | Must be `>= 64Mi`, `<= 1024Gi` (hardcoded Phase 1 server pre-validation cap; no config knob), whole MiB multiple; requesting `> existing sizeBytes` fails with `400 VOLUME::CAPACITY_MISMATCH` |
| `pvc.storageClass` | `null` / `""` / `"fsb-blk"` -> `cache_type: "Unsafe"` + boundary `fdatasync`; `"fsb-blk-sync"` -> `cache_type: "Writeback"` | Any other `storageClass` value fails fast with `400 SANDBOX::INVALID_PARAMETER` |
| `pvc.accessModes` & `readOnly` | `["ReadWriteOnce"]` (default when `readOnly: false`); `["ReadOnlyMany"]` (or omitted `accessModes` when `readOnly: true`) -> shared `ROX` reader lease | `"ReadWriteMany"` -> `400 SANDBOX::INVALID_PARAMETER`; `["ReadOnlyMany"]` with `readOnly: false` -> `400 SANDBOX::INVALID_PARAMETER` |
| `mountPath` & `subPath` | Mounted inside guest by `fsb-guest-control` (`vsock:1234`) | `mountPath` must be normalized absolute path, must not be `/` or collide with reserved guest paths (`/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`), and must be unique across `volumes[]` (re-verified canonically inside the guest via `os.OpenRoot("/")` against image symlinks); `subPath` must be relative without `..` |

#### Initial `UUIDv5` derivation and authoritative `meta.json.fsUuid` decoupling

`opensandbox-server` computes a deterministic RFC 4122 `UUIDv5` per `(namespace, claimName)` using a fixed constant namespace UUID (`FSB_VOLUME_UUID_NS = UUID("6f70656e-7361-6e64-626f-782d66736231")`):

```python
default_fs_uuid = str(uuid.uuid5(FSB_VOLUME_UUID_NS, f"{namespace}/{claim_name}"))
```

`default_fs_uuid` is passed in `SandboxVolume.fs_uuid` as the **initial filesystem UUID when creating a brand-new volume** (eliminating any extra pre-create RPC). Once `<claimDir>/meta.json` exists, **`meta.json.fsUuid` is the sole authoritative source of truth**: `Fastlet` stamps `default_fs_uuid` into `disk.ext4` and `meta.json.fsUuid` on initial creation, and on every subsequent attachment reads `meta.json.fsUuid` directly (passing `meta.json.fsUuid` to `fsb-guest-control` over `vsock:1234` without requiring `meta.json.fsUuid == UUIDv5(namespace/claimName)`). Decoupling volume names from `ext4` superblock UUIDs guarantees future first-class `/v1/volumes` capabilities — opaque server-assigned volume IDs (`vol_...`), `Fork`/import of external `ext4` images, or volume renames — require zero superblock rewrites or protocol migrations.

### 3. Pool capability discovery via PoolCRReader

Extend `PoolSnapshot` in `server/opensandbox_server/services/fast_sandbox/cr_reader.py` (which already watches `sandboxpools.sandbox.fast.io/v1alpha2` in `O(1)` memory) with two new projected fields (`runtime` and `volumes_enabled`):

```python
@dataclass(frozen=True)
class PoolSnapshot:
    name: str
    namespace: str
    runtime: str                       # NEW: spec.runtime (e.g. "firecracker", "container")
    is_resource_aware: bool
    resources: dict[str, str]
    action_handlers: tuple[str, ...]
    volumes_enabled: bool              # NEW: True iff fastlet declares FAST_SANDBOX_VOLUME_MOUNT_PATH
```

- When `request.volumes` is non-empty on `fsb`, `create_mapping.py` verifies `pool_snapshot.runtime == "firecracker"` and `pool_snapshot.volumes_enabled` — returning HTTP `400 FSB::API_NOT_SUPPORTED` with an explicit diagnostic (`"SandboxPool '<name>' does not enable shared-filesystem virtio-blk volumes"`) if either prerequisite is absent.
- **Golden Template workload `cwd` ordering with [OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md) `runtime-init`**: In `fast-sandbox` (`cmd/sandboxtemplate-builder/inject.go`), `sandbox-init` keeps `execd`'s own process `cwd` at `/` (which is forbidden as a `mountPath`) while scoping `cd '<workingDir>'` strictly to the user `ENTRYPOINT`. When `runtime-init` is declared on the pool and `request.volumes` is non-empty on a Golden Template create: standard deferred templates (`entrypointPrewarmed: false`, `EXECD_RUNTIME_INIT=1`) already use `entrypointPolicy: "restart"`, while prewarmed service templates (`entrypointPrewarmed: true`, `EXECD_INIT=1`) preserve `entrypointPolicy: "keep"` unless any requested `volume.mountPath` overlaps (equals, is an ancestor of, or resides under) the template's `workingDir`, in which case `create_mapping.py` upgrades `entrypointPolicy` to `"restart"`. Because classic-mode templates without `EXECD_INIT=1` (`--init`) ignore `entrypointPolicy="restart"` with HTTP `200` (`components/execd/pkg/web/controller/init_runtime.go`), `fsb-guest-control` **always** scans `/proc/[0-9]*/cwd` and `/proc/[0-9]*/fd/*` on warm restores and exempts a colliding PID **only** when `ExpectEntrypointRestart == true` *and* in-guest `execd` is verified running in `--init` mode (`EXECD_INIT=1`) as the supervisor of that PID (failing closed otherwise so pre-booted workloads never keep writing to a covered rootfs dentry).
- Source compatibility: `Volume.pvc` is accepted on **Golden Template creates** — across both **OverlayBD/OCI** and **Native** formats — built with PCI enabled (`machine.pciEnabled: true`) and `mount_volumes`-capable `fsb-guest-control` on Firecracker `v1.17.0+` (legacy MMIO templates are rejected with `400`), as well as **`RootfsOnly` snapshot restores**, and rejected on **`Full` snapshot restores** (`400 FSB::API_NOT_SUPPORTED`) in Phase 1.

### 4. FastPath, Sandbox CRD, and Fastlet VolumeDriver abstraction

#### Additive `FastPath` v2 and `Sandbox` CRD schema (`fast-sandbox`)

Add `volumes` to `FastPath` `CreateSandboxRequest` and `Sandbox.spec.volumes` (`api/v1alpha2/sandbox_types.go`, immutable after creation, max 8 drives) as the single authoritative representation for control-plane claim tracking, host provisioning, and guest mounting:

```protobuf
message SandboxVolumeMount {
  string mount_path = 1;                   // normalized absolute guest path (e.g. "/mnt/workspace")
  string sub_path = 2;                     // optional relative subdirectory inside the volume
  bool read_only = 3;                      // per-mount read-only flag
}

message SandboxVolume {
  string name = 1;                         // unique DNS label per sandbox
  string claim_name = 2;                   // DNS label scoped to Sandbox.namespace
  string fs_uuid = 3;                      // initial default UUIDv5 on creation; existing claims use meta.json.fsUuid
  int64 size_bytes = 4;                    // requested capacity in bytes
  bool read_only = 5;                      // drive-level: true => ROX shared reader; false => RWO exclusive writer
  bool create_if_not_exists = 6;
  bool delete_on_termination = 7;
  VolumeCacheMode cache_mode = 8;          // VOLUME_CACHE_UNSAFE ("fsb-blk") | VOLUME_CACHE_WRITEBACK ("fsb-blk-sync")
  repeated SandboxVolumeMount mounts = 9;  // 1..N guest mount targets backed by this drive
}
```

#### `Fastlet` `VolumeDriver` contract and factory assembly (modeled on `FSEP-0006` `runtime/factory`)

Inside `Fastlet`, storage backend differences — mount validation, seed cloning, data-plane lock primitives, host page-cache eviction, Firecracker `io_engine` tuning, and even regular-file vs raw-block-device attachment — are encapsulated behind a first-class **`VolumeDriver`** subsystem (`internal/volume/{catalog,contract,factory,fsimage,drivers}`) modeled directly on `fast-sandbox`'s `SandboxRuntime` and `internal/runtime/factory` architecture:

```go
package contract

type DriverKind string // "auto" | "nfs4" | "juicefs" | "cephfs" | "posix" (extensible in Phase 2+ to "external" UDS plugin, "rbd", "ublk", ...)

type AttachmentKind string

const (
	// AttachmentFileBind bind-mounts a regular block-image file into jailRoot/volumes/vol-<i>.img.
	AttachmentFileBind AttachmentKind = "file-bind"
	// AttachmentBlockDevice binds/exposes a host block device node (e.g. /dev/rbdN, /dev/ublkbN) into the jail.
	AttachmentBlockDevice AttachmentKind = "block-device"
)

type PreparedVolume struct {
	ClaimName     string
	HostSource    string         // host file path (e.g. .../disk.ext4) or block device path (e.g. /dev/rbd0)
	Kind          AttachmentKind // drives jail preparation without leaking storage internals into VMMEngine
	FSUUID        string         // authoritative ext4 superblock UUID matched by fsb-guest-control
	ReadOnly      bool           // drive-level ROX vs RWO
	IOEngine      string         // backend-tuned Firecracker io_engine ("Sync" for FUSE/NFS; "Async" for io_uring-capable block/XFS)
	CacheType     string         // "Unsafe" ("fsb-blk") or "Writeback" ("fsb-blk-sync")
	NeedsRecovery bool           // triggers in-guest e2fsck -fp on RWO mount_volumes
	VolumeEpoch   uint64         // persisted in InstanceRecord & checkpoint metadata
}

// VolumeDriver is the FSEP-0006-style volume lifecycle boundary driven by
// directvm.Coordinator. Every mutating call is fenced by SandboxIdentity.
type VolumeDriver interface {
	Name() DriverKind
	Prepare(ctx context.Context, owner fastletapi.SandboxIdentity, req VolumeRequest) (PreparedVolume, error)
	MarkMounted(ctx context.Context, owner fastletapi.SandboxIdentity, claimName string) error
	SyncPause(ctx context.Context, owner fastletapi.SandboxIdentity, claimName string) (PausedVolumeHandle, error)
	PrepareResume(ctx context.Context, owner fastletapi.SandboxIdentity, handle PausedVolumeHandle) (PreparedVolume, error)
	Recover(ctx context.Context, owner fastletapi.SandboxIdentity, persisted PersistedVolumeAttachment) (PreparedVolume, error)
	Release(ctx context.Context, owner fastletapi.SandboxIdentity, claimName string, opts ReleaseOptions) error
}

// ProbeFunc is wired independently of VolumeDriver (matching runtimecontract.ProbeFunc):
// transient storage daemon reloads report CapabilityDegraded in Fastlet heartbeats/diagnostics
// without crash-looping Fastlet or tearing down running VMs.
type ProbeFunc func(ctx context.Context) CapabilityReport

type AssembledVolumeBackend struct {
	Driver VolumeDriver
	Probe  ProbeFunc
	Close  func() error
}

// Optional capability extensions (mirrors SnapshotCapability / JointRootfsCutterResolver):
type VolumeOrphanReconciler interface {
	ReconcileOrphans(ctx context.Context, isSandboxAlive func(ctx context.Context, ns, name, uid string) (bool, error)) error
}
type VolumeCloner interface {
	CloneVolume(ctx context.Context, namespace, srcClaim, dstClaim string) error // Phase 2 O(1) Fork hook
}
```

- **Startup wiring & LIFO shutdown (`cmd/fastlet/main.go`)**: When `FAST_SANDBOX_VOLUME_MOUNT_PATH` (or `FAST_SANDBOX_VOLUME_DRIVER`) is configured, `runWithDeps` calls `volumefactory.New(volumecatalog.Builtin()).OpenVolumeBackend(ctx, cfg)`, registers `assembled.Close` on `cleanupStack` *before* `SandboxManager` (guaranteeing open volume handles outlive all sandbox teardowns on `SIGTERM`), wires `assembled.Probe` into `Fastlet` capability reporting (and reuses the exact same driver `Probe` in `firecracker-agent` `CheckVolumeStoreMount`), and passes `assembled.Driver` into `runtimefactory.BackendConfig.VolumeDriver` -> `directvm.Config.VolumeDriver`.
- **Clean separation between shared `fsimage` helpers, specialized built-in drivers, and future out-of-process UDS plugins**: Phase 1 ships the built-in file-backed `fsimage` drivers below (`AttachmentFileBind`), composing a common `internal/volume/fsimage` toolkit (`SeedPool`, pure-Go `+0x68` `s_uuid` & `+0x3FC` `^CRC32C` superblock stamper, `meta.json` v1 codec, `SEEK_DATA` sparse-extent cloner) while customizing backend-specific hooks. Because `VolumeDriver` returns a local `HostSource` file or block device (`AttachmentFileBind | AttachmentBlockDevice`) and keeps guest reads/writes on Firecracker's direct `virtio-blk` path (zero per-I/O RPC forwarding), the same contract provides a clean **Phase 2+ CSI-style external plugin seam (`driver: external`)**: `Fastlet` can invoke a vendor-shipped node-local daemon over a Unix domain socket (`/run/fast-sandbox/volume-plugins/<plugin>.sock`) for control-plane lifecycle operations (`Prepare`, `MarkMounted`, `SyncPause`, `PrepareResume`, `Recover`, `Release`, `Probe`), allowing external storage providers to ship and upgrade integrations independently of `Fastlet` without delaying Phase 1:

| Driver (`DriverKind`) | Readiness `Probe` | Provisioning / Clone Strategy | Data-Plane Seatbelt Lock (shared by `Fastlet` & `NodeJanitor`) | Boundary Flush & Host Cache Policy | `PreparedVolume` (`Kind` / `IOEngine`) |
| --- | --- | --- | --- | --- | --- |
| **`nfs4` (Managed NAS Reference)** | `NFS_SUPER_MAGIC`, `st_dev != parent`, `/proc/self/mountinfo` `fstype == "nfs4"` (`vers=4.0\|4.1\|4.2`, rejecting NFSv3), no `nocto`, and no `local_lock=all\|posix` | NFSv4.2 server-side `copy_file_range` (`CLONE`/`COPY`) -> auto-fallback to `fsimage.CopySparseExtents` (`SEEK_DATA`) on NFSv4.0 / NFSv4.1 | Stateful NFSv4 `fcntl(F_OFD_SETLK)` (avoids `local_lock=flock` node-local trap) | `fdatasync(volFd)` (forces NFS `COMMIT`) + `POSIX_FADV_DONTNEED` | `AttachmentFileBind` / `"Sync"` |
| **`juicefs` (Object-Storage Reference)** | `FUSE_SUPER_MAGIC`, `st_dev != parent`, `.jfs.config`/`.config` (`Chunk.Writeback=false`, CE `Meta.OpenCache=0`, nested + top-level fallback) | `unix.CopyFileRange` (`FUSE_COPY_FILE_RANGE` metadata-only zero-copy from `.seeds/`) + Go superblock stamp | Distributed BSD `flock(2)` (`FUSE_FLOCK_LOCKS`) | `fdatasync(volFd)` + `POSIX_FADV_DONTNEED` (bounds `Fastlet` `memcg` while preserving host NVMe slice cache) | `AttachmentFileBind` / `"Sync"` |
| **`cephfs` / `posix`** | `st_dev != parent` (or explicit dev-only `allowRootDevice`), sparse hole & `fdatasync` probe | `FICLONE` ioctl (XFS/Btrfs reflink) -> `copy_file_range` -> `SEEK_DATA` sparse fallback | `fcntl(F_OFD_SETLK)` | `fdatasync(volFd)` + `POSIX_FADV_DONTNEED` (configurable `Async` `io_uring` on local XFS) | `AttachmentFileBind` / `"Sync"` (or `"Async"` on local XFS) |
| **Future external UDS plugin / raw block (`external` / `rbd` / `ublk`, Phase 2+)** | Plugin UDS health RPC (`/run/fast-sandbox/volume-plugins/<name>.sock`) or device mapper check | Out-of-process CSI-NodeStage-style UDS RPC returning a staged local file or `/dev/*` block device without `.seeds/` coupling | Plugin-managed backend lease / block fence token | Plugin `SyncPause` / `Release` RPC + device flush (`zero` data-plane I/O proxy) | `AttachmentFileBind` or `AttachmentBlockDevice` / `"Async"` or `"Sync"` |

#### Reference `fsimage` directory layout under `<volumeMountPath>` (used by `juicefs`, `nfs4`, `cephfs`, and `posix` drivers)

```text
/var/lib/fast-sandbox/volumes/
├── .seeds/
│   ├── .init.lock
│   └── ext4-{1Gi,10Gi,20Gi,50Gi}.seed     # pre-formatted with mkfs.ext4 -O metadata_csum,metadata_csum_seed (0444)
└── claims/
    └── <k8s-namespace>/
        └── <claimName>/
            ├── lock                       # driver-selected data-plane lock seatbelt (flock on juicefs; F_OFD_SETLK on nfs4/cephfs/posix)
            ├── meta.json                  # {"schemaVersion":1,"fsUuid":"...","sizeBytes":...,"volumeEpoch":3,"createdAt":"...","createdBySandboxUID":"...","autoDelete":false,"needsRecovery":false}
            ├── leases/
            │   ├── rw.json                # active or Paused RWO holder {"sandboxUID":"...","sandboxName":"...","node":"...","state":"Running","epoch":3,"updatedAt":"..."}
            │   └── ro-<sandboxUID>.json   # active or Paused ROX holders (0..N concurrent files when rw.json is absent)
            └── disk.ext4                  # sparse ext4 block image
```

#### Adaptive fast provisioning inside `fsimage` drivers (`copy_file_range` / `FICLONE` with `SEEK_DATA` fallback + pure-Go superblock stamp)

When `create_if_not_exists` is `true` and `disk.ext4` does not exist:

1. **Driver-specialized seed cloning or on-demand fallback**: If `.seeds/ext4-<exactSize>.seed` exists, the active `fsimage`-based `VolumeDriver` clones it into `disk.ext4.tmp` using its preferred zero-copy primitive (`unix.CopyFileRange` on `juicefs`/`nfs4`/`cephfs`, `FICLONE` on `posix` XFS/Btrfs; ~25–26 ms for 4 GiB, `0` S3 PUTs on JuiceFS) and automatically degrades to `fsimage.CopySparseExtents` (`SEEK_DATA` / `SEEK_HOLE` + `os.Truncate(dstFd, sizeBytes)`, <30 ms for the few hundred KiB of allocated `ext4` metadata extents) when the underlying filesystem returns `EOPNOTSUPP`, `EXDEV`, or `ENOSYS`. For arbitrary sizes between seed tiers, the driver clones the largest seed `<= sizeBytes`, calls `os.Truncate(dstFd, sizeBytes)` + offline `resize2fs` on that freshly cloned, never-guest-mounted `.tmp` seed copy (or runs `mkfs.ext4 -F -m 0 -O metadata_csum,metadata_csum_seed -E lazy_itable_init=1,lazy_journal_init=1` for `< 1Gi` custom sizes). Once `disk.ext4` has been attached to any guest VM, host processes never run `resize2fs` or `e2fsck` on it.
2. **Pure-Go superblock `UUID` stamp (`< 0.1 ms` CPU, ~5 ms with FUSE I/O)**: Because `.seeds/` images are formatted with `EXT4_FEATURE_RO_COMPAT_METADATA_CSUM` (`0x0400` in `s_feature_ro_compat` at `+0x64`) and `EXT4_FEATURE_INCOMPAT_CSUM_SEED` (`0x2000` in `s_feature_incompat` at `+0x60`, storing `s_checksum_seed` at superblock offset `+0x270`), block-group descriptor checksums remain anchored to the original seed checksum seed rather than `s_uuid`. `fsimage.StampUUID` reads the 1024-byte (`0x400`-byte) `ext4` primary superblock at file offset `1024`, verifies magic `0xEF53` (`+0x38`) plus `INCOMPAT_CSUM_SEED` and `RO_COMPAT_METADATA_CSUM`, overwrites the 16-byte `s_uuid` (`+0x68`) with `vol.fs_uuid`, recomputes little-endian `s_checksum` at `+0x3FC` using `^crc32.Checksum(sb[:0x3FC], crc32cTable)` (inverting Go `hash/crc32`'s post-XOR to match Linux `ext4`'s raw `crc32c(~0, sb, 0x3FC)`), `pwrite`s those 1024 bytes back, `fdatasync`s `disk.ext4.tmp`, writes `meta.json` (`schemaVersion: 1`, `fsUuid`, `sizeBytes`, `createdAt`, `createdBySandboxUID`, `volumeEpoch: 1`), and atomically `rename`s `disk.ext4.tmp` -> `disk.ext4`.

#### Jail preparation and Firecracker VMM attachment across all three boot modes

`directvm.Coordinator` drives `VolumeDriver` and passes the resulting `[]PreparedVolume` into `VMMEngine`, keeping `VMMEngine` agnostic to the backing storage implementation. Because `Fastlet` is a multi-threaded Go process (where Linux `setns(CLONE_NEWNS)` returns `EINVAL` due to shared `CLONE_FS`), `VMMEngine` materializes each `PreparedVolume` inside `jailRoot/volumes/vol-<i>.img` (via file `MS_BIND` for `AttachmentFileBind` or device node bind/`mknod` for `AttachmentBlockDevice`) **before** `jailer` spawns Firecracker (`jailer`'s `unshare(CLONE_NEWNS)` + `pivot_root` inherits the jail attachments cleanly, and `removeJailRootDir` detaches `jailRoot/volumes/*` with `unix.Unmount(..., unix.MNT_DETACH)` prior to `os.RemoveAll`):

1. **Golden Template Restore (`VMMEngine.Restore` from template)**:
   - Calls `VolumeDriver.Prepare` for each requested volume and stages `PreparedVolume.HostSource` -> `jailRoot/volumes/vol-<i>.img` (`MS_BIND`, followed by `MS_BIND|MS_REMOUNT|MS_RDONLY` when `PreparedVolume.ReadOnly`).
   - Launches Firecracker (`v1.17.0+`) with `--enable-pci`, executes `PUT /snapshot/load` (the Golden `vmstate`, which contains `/dev/vda`, `eth0`, and `vsock` `guest_cid: 3`), `PATCH /vm` (`Resumed`), and runs `SyncGuestClock` (`settime`, `< 1 ms`) **before** volume mounting so multi-second cold-cache journal replay or in-guest `e2fsck -fp` inside `mount_volumes` never holds `Service.mu` and stalls `SyncGuestClock`'s `10s` `clockSyncTimeout` budget (or `ServeVSock`'s `5s` initial per-connection deadline).
   - Calls `PUT /drives/vol_<i>` (`path_on_host: "/volumes/vol-<i>.img"`, `is_root_device: false`, `is_read_only: prepared.ReadOnly`, `io_engine: prepared.IOEngine`, `cache_type: prepared.CacheType`) over the jail's `api.sock` (~8 ms), serially invokes `fsb-guest-control` `mount_volumes` (passing `prepared.FSUUID`, `prepared.NeedsRecovery`, and `ExpectEntrypointRestart: effectiveEntrypointPolicy == "restart"`) over `guest-control.sock` (`vsock:1234`), and invokes `VolumeDriver.MarkMounted` before `VMMEngine.Restore` returns.
2. **`RootfsOnly` Cold Boot (`VMMEngine.Start`)**:
   - Calls `VolumeDriver.Prepare`, stages `jailRoot/volumes/vol-<i>.img`, configures `PUT /drives/vol_<i>` and `PUT /vsock` (`guest_cid: 3, uds_path: "guest-control.sock"`) alongside `/dev/vda` *before* `InstanceStart`, appends `fsb.vol_init=1` to kernel `boot_args` (only when `len(spec.Volumes) > 0`), starts the VM with `--enable-pci`, delivers `mount_volumes` over `vsock:1234` during early guest PID 1 boot, and calls `VolumeDriver.MarkMounted`.
3. **`Pause -> Resume` Checkpoint Restore (`VMMEngine.Restore` from sandbox checkpoint)**:
   - Calls `VolumeDriver.PrepareResume` (verifying `volumeEpoch` against the checkpoint's `PausedVolumeHandle`) and stages `PreparedVolume.HostSource` at the **exact same** `jailRoot/volumes/vol-<i>.img` path during `prepareRestoreJail`.
   - Calls `PUT /snapshot/load` + `PATCH /vm` (`Resumed`) **without** calling `PUT /drives/vol_<i>` or `mount_volumes` again (because the paused VM's `vmstate` and guest RAM already hold the active PCI `virtio-blk` device and mounted VFS tree), runs `SyncGuestClock`, and serially invokes `quiesce_volumes(action="thaw")` (`FITHAW` on each RW volume superblock fd) before returning.
4. **Same-Pod `Fastlet` Restart Adoption (`directvm.Coordinator.Recover`)**:
   - When a `Fastlet` process restarts in place (`internal/runtime/directvm/recovery.go`) while live Firecracker VMMs keep running, the Linux kernel closes the previous `Fastlet` process's lock and volume descriptors. During `recoverActiveLocked`, `Coordinator.Recover` invokes `VolumeDriver.Recover` for each persisted `PersistedVolumeAttachment` on the `InstanceRecord` to re-acquire the driver's non-blocking data-plane lock and active descriptors and re-verify `volumeEpoch` (while `recoverPreparingLocked`, `recoverReapingLocked`, and `recoverTerminalFailedLocked` invoke idempotent `MNT_DETACH` + `VolumeDriver.Release`).

### 5. Control-plane RWO/ROX admission, data-plane lock seatbelt, and first-class Volume evolution

To guarantee consistent `RWO` / `ROX` mutual exclusion across **any** shared filesystem backend without relying on storage-specific distributed `flock` implementations as the primary scheduler lock, claim ownership is split into **authoritative control-plane admission in `FastPath`** plus a **`virtlockd`-style data-plane physical seatbelt in `Fastlet`**:

1. **Primary control-plane admission (`VolumeClaimTracker` in `internal/controlplane/fastpath`)**:
   - On controller startup, `VolumeClaimTracker` hydrates an in-memory map keyed by `(namespace, claimName)` from all non-terminal `Sandbox` CRs (runtime not terminal `Stopped`/`Failed`, or finalizer still present) carrying `spec.volumes`, distinguishing `Active` claims (`DeletionTimestamp == nil`, tracking either a single `RWO` owner `(sandboxName, sandboxUID)` or a set of active/paused `ROX` readers) from `Releasing` claims (`DeletionTimestamp != nil`, carrying a close-on-release completion channel keyed by `sandboxUID`).
   - Before `FastPath.CreateSandbox` persists a new `Sandbox` CR in Kubernetes `etcd`, it calls `VolumeClaimTracker.Reserve(ctx, ...)`: if a requested `(namespace, claimName)` conflicts with an `Active` `Running`/`Paused` holder, `FastPath` fails immediately (`< 0.05 ms`) with gRPC `AlreadyExists` (`REASON_VOLUME_IN_USE` -> `opensandbox-server` HTTP `409 VOLUME::IN_USE`); if the prior conflicting holder is in `Releasing`, `Reserve` awaits that holder's completion channel up to `min(ctx.Deadline, 8s)` (typically waking in `~80–120 ms` once `Fastlet` completes `quiesce_volumes` + `fdatasync` + lock release, eliminating false `409`s on back-to-back `delete() -> create(same claimName)` calls), and rolls back the reservation if CR creation or `Fastlet` launch fails.
   - Reservations remain `Active` across `Running -> Paused -> Running` transitions, move to `Releasing` immediately inside `FastPath.DeleteSandbox` (preserving non-blocking `204` delete latency), and clear completely when `SandboxReconciler` removes the `Sandbox` finalizer.
2. **Data-plane physical lock seatbelt, `volumeEpoch`, and fail-closed `ROX` recovery fencing (`VolumeDriver` implementations in `Fastlet`)**:
   - Because Linux VFS and FUSE maintain BSD `flock(2)` and POSIX/OFD `fcntl(F_OFD_SETLK)` in independent lock tables that do not block one another, each `VolumeDriver` uses **one uniform lock primitive** across both `<claimDir>/lock` and `leases/.ctl.lock` in `Fastlet` and `NodeJanitor` (`VolumeOrphanReconciler`): `flock(2)` on `juicefs`, and `fcntl(F_OFD_SETLK)` on `nfs4`/`cephfs`/`posix` (see Section 4 driver table).

| Requested Mode | Data-Plane Lock Seatbelt (`<claimDir>/lock`) | Persistent Lease & Recovery Fence (under brief driver-selected exclusive lock on `leases/.ctl.lock`) | On Conflict / Unrecovered Crash |
| --- | --- | --- | --- |
| **`RWO` (`read_only=false`)** | Driver's non-blocking exclusive lock (`LOCK_EX \| LOCK_NB` or `F_WRLCK`) | Allowed iff `leases/rw.json` is absent (or owned by same `sandbox.UID`) and zero `leases/ro-*.json` exist. Increments `meta.json.volumeEpoch`, writes `leases/rw.json`, `fdatasync`s both. | Returns `AlreadyExists` (`REASON_VOLUME_IN_USE`) -> HTTP `409 VOLUME::IN_USE` |
| **`ROX` (`read_only=true`)** | Driver's non-blocking shared lock (`LOCK_SH \| LOCK_NB` or `F_RDLCK`) | Allowed iff `leases/rw.json` is absent **and `meta.json.needsRecovery == false`**. Writes `leases/ro-<sandboxUID>.json` recording `meta.json.volumeEpoch`. | Returns HTTP `409 VOLUME::IN_USE` (including when an unrecovered crashed `RWO` journal requires an `RWO` recovery mount before read-only `ro,noload` readers may attach) |

- **Orphaned and `Paused`-delete cleanup via `SandboxReconciler` + sharded `NodeJanitor` (zero extra `watch` RBAC, zero `O(N_nodes)` amplification, zero `autoDelete` race)**: `Fastlet` holds zero Kubernetes RBAC credentials, and `fast-sandbox-firecracker-runtime`'s ClusterRole retains its existing `sandboxes` `["get", "list"]` verbs without adding cluster-wide `Sandbox` watches across `N` nodes. Unassigned `Paused` `Sandbox` deletions carrying `spec.volumes` are dispatched once by the singleton control-plane `SandboxReconciler` (targeting the last checkpoint node's `firecracker-agent`/`NodeJanitor` or any `volume-store-ready` runtime node) before removing the `Sandbox` finalizer and closing `VolumeClaimTracker`'s `Releasing` channel. Whenever `VolumeDriver.Prepare` encounters a residual `leases/*.json` whose active holder appears dead, `Fastlet` **first closes (`drop`s) its own `<claimDir>/lock` descriptor** (so a held `ROX` shared lock never causes self-inflicted `EAGAIN` against `NodeJanitor`'s non-blocking exclusive lock), requests synchronous fenced verification from node-local `NodeJanitor` over `/run/fast-sandbox/janitor/control.sock`, and **re-acquires `<claimDir>/lock` to re-verify `leases/` and `meta.json.needsRecovery` upon return**; `NodeJanitor`'s background `5m` sweep likewise shards by `lease.node == NODE_NAME` (reclaiming foreign-node leases only when unlocked and stale `> 15m`). Under the driver's non-blocking exclusive lock on `<claimDir>/lock`, `NodeJanitor` executes a **direct uncached Kubernetes API `GET`** on `(namespace, sandboxName)`: if the `Sandbox` CR returns `404 NotFound`, a different `UID`, or an unassigned deleting `Paused` CR, `NodeJanitor` removes the dead lease (setting `meta.json.needsRecovery = true` for crashed `state == "Running"` `RWO` leases without running host `e2fsck`; and if `meta.json.autoDelete == true && meta.json.createdBySandboxUID == deadSandboxUID` and `leases/` is empty, atomically renaming `<claimName>` -> `.deleting-<claimName>-<deadUID>` before `os.RemoveAll`, preventing an async `Paused` delete from ever deleting a newly recreated claim with a newer `createdBySandboxUID`).
- **Zero-copy forward compatibility with a future first-class `Volume` resource (`/v1/volumes` & `SandboxVolume` CRD)**:
  - Elevating `Volume` to a standalone top-level resource in Phase 2 requires zero breaking changes or data migration: `POST /v1/sandboxes` continues mounting volumes via `volumes[].pvc.claimName` (just as Kubernetes `Pod` mounts first-class `PersistentVolumeClaim`s), `VolumeClaimTracker` naturally transitions to `SandboxVolume` CRD status/controller ownership while `VolumeDriver`'s file lock stays as the data-plane seatbelt, `EXT4_FEATURE_INCOMPAT_CSUM_SEED` + `VolumeCloner` enable O(1) `POST /v1/volumes/{id}/fork` on populated volumes, and `meta.json` (`schemaVersion: 1`, `createdAt`, authoritative `fsUuid`) lets a future controller adopt all Phase 1 volumes in place.

### 6. Guest-side volume mounting via fsb-guest-control vsock and early cold-boot barrier

`fast-sandbox` already injects the statically linked root helper `/usr/local/sbin/fsb-guest-control` into every native and OverlayBD Firecracker template (`cmd/sandboxtemplate-builder/guest_control.go`), serving single-line JSON requests on `virtio-vsock` port `1234` (`ServeVSock` accepts only host `CID == 2`, unreachable from guest processes or external networks) and dialed from `VMMEngine` through `resolveCaptureGuestByPID` (`internal/runtime/firecracker/rootfs_coordinator.go`). Extending `fsb-guest-control` with stateless, idempotent `mount_volumes` and `quiesce_volumes` (`freeze` / `thaw` / `unmount`) methods keeps block mounting and pre-teardown guest page-cache flushing 100% inside `fast-sandbox`'s lifecycle boundary (matching `settime` in `internal/runtime/firecracker/clock.go`) and leaves `components/execd` completely untouched.

#### `fsb-guest-control` wire extension (`internal/guestcontrol/protocol.go`)

Raise `MaxRequestBytes` from `4096` to `16384` (16 KiB). Because `ServeVSock` (`internal/guestcontrol/vsock_linux.go`) sets its initial `5s` deadline on the accepted socket *before* reading the request line, `ServeOne` (`internal/guestcontrol/protocol.go`) inspects the underlying stream for `SetDeadline(time.Time) error` immediately after JSON-decoding `req.Method` (and before acquiring `s.mu` in `s.Handle(req)`), extending the deadline to **`30s`** for `mount_volumes` (covering up to 8 cold-cache drives + PCI rescan + journal recovery) and **`15s`** for `quiesce_volumes`. Extend `Request` with `Volumes`, `ExpectEntrypointRestart`, `QuiesceAction`, and `LeaseMillis` (echoing the discovered agent `Epoch`, identical to `settime`):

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

// Additive fields on guestcontrol.Request:
//   Volumes                 []VolumeSpec        `json:"volumes,omitempty"`
//   ExpectEntrypointRestart bool                `json:"expectEntrypointRestart,omitempty"`
//   QuiesceAction           VolumeQuiesceAction `json:"quiesceAction,omitempty"`
//   LeaseMillis             int64               `json:"leaseMillis,omitempty"`
```

When `fsb-guest-control` handles `mount_volumes` under `s.mu`:

1. **PCI rescan & block-node assurance**: Writes `"1\n"` to `/sys/bus/pci/rescan` (no-op if drives were pre-attached before cold boot). Polls `/sys/block/vd[b-z]` (up to 3 s, 25 ms backoff); if `devtmpfs` has not populated `/dev/vdX` yet, parses `major:minor` from `/sys/block/vdX/dev` and calls `unix.Mknod("/dev/vdX", unix.S_IFBLK|0660, dev)`.
2. **Pure-Go raw `ext4` superblock matching**: Reads 256 bytes at offset `1024` from each `/dev/vd[b-z]`, checks `uint16(sb[0x38:0x3A]) == 0xEF53`, formats `sb[0x68:0x78]` as a canonical UUID string, and matches each `VolumeSpec.FSUUID` deterministically with zero external `blkid` dependency.
3. **In-guest crash recovery & isolated Tier-1 staging mount**: Creates `/.fast/volumes` (`0700`) and `stagingDir := "/.fast/volumes/" + fsUUID` (`0700`). Checks `/proc/self/mountinfo` for idempotency (skipping volumes whose Tier-2 targets are already mounted on `/dev/vdX`); if not yet mounted:
   - When `!ReadOnly && NeedsRecovery` (flagged after reclaiming an ungracefully crashed `Running` `RWO` lease; `ROX` mounts are rejected upstream by `Fastlet` while `needsRecovery == true`), executes `e2fsck -fp /dev/vdX` **inside the Firecracker guest microVM** if `/sbin/e2fsck` or `/usr/sbin/e2fsck` exists (treating exit codes `0`, `1`, `2` as recovered and `>= 4` as fatal error, and falling back to guest-kernel `ext4` JBD2 journal replay during RW `mount(2)` on minimal images without `e2fsck`) so untrusted `ext4` metadata is never parsed in host userspace. `Fastlet` clears `meta.json.needsRecovery = false` **only** when `!vol.ReadOnly` and `mount_volumes` succeeds.
   - Mounts `/dev/vdX` onto `stagingDir` (`fstype: "ext4"`, flags `MS_NOSUID|MS_NODEV|MS_NOATIME|MS_NODIRATIME` plus `MS_RDONLY` and data `"noload"` when drive-level `ReadOnly`, or data `"commit=30"` when RW).
4. **Tier-2 symlink-safe `subPath` and `mountPath` attachment via `os.OpenRoot` + `open_tree`/`mount_setattr` & Tier-1 `MNT_DETACH`**: Opens `guestRoot, err := os.OpenRoot("/")` once and, for each target in `VolumeSpec.Mounts`:
   - Resolves the source directory fd (`srcFd`): when `SubPath != ""`, opens `volRoot, err := os.OpenRoot(stagingDir)`, calls `volRoot.MkdirAll(cleanSubPath, 0755)` when `!target.ReadOnly` (refusing escaping symlinks), opens `subFile, err := volRoot.Open(cleanSubPath)`, and verifies `Fstat` is a directory (`srcFd = int(subFile.Fd())`); when `SubPath == ""`, opens `stagingDir` directly.
   - Resolves and creates the guest mountpoint safely (`dstFd`): computes `relTarget := strings.TrimPrefix(target.MountPath, "/")`, calls `guestRoot.MkdirAll(relTarget, 0755)` and `dstFile, err := guestRoot.Open(relTarget)` (refusing escaping symlinks), verifies `Fstat` is a directory, and checks `os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dstFile.Fd()))` to re-verify the canonical path does not equal `/` or fall under reserved guest prefixes (`/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, `/.fast`). On warm Golden restores, **always** scans `/proc/[0-9]*/cwd` and `/proc/[0-9]*/fd/*` for handles at or beneath the canonical `target.MountPath`, exempting a matched PID **only** when `ExpectEntrypointRestart` is `true` *and* in-guest `execd` is verified running in `--init` mode (`--init` / `EXECD_INIT=1`) as the supervisor of that PID (failing closed on classic-mode templates or `entrypointPolicy="keep"` collisions).
   - Clones and attaches the mount atomically using Linux `5.12+` mount-fd syscalls: calls `treeFd, err := unix.OpenTree(srcFd, "", unix.OPEN_TREE_CLONE|unix.AT_EMPTY_PATH|unix.OPEN_TREE_CLOEXEC)`, applies `MOUNT_ATTR_NOSUID|MOUNT_ATTR_NODEV` (plus `MOUNT_ATTR_RDONLY` when `target.ReadOnly`) on `treeFd` via `unix.MountSetattr` *before* attachment, and attaches via `unix.MoveMount(treeFd, "", int(dstFile.Fd()), "", unix.MOVE_MOUNT_F_EMPTY_PATH)` (falling back on older kernels to `MS_BIND` followed by **re-opening** `relTarget` through `guestRoot.Open` so `MS_BIND|MS_REMOUNT|MS_NOSUID|MS_NODEV` [plus `MS_RDONLY` when `target.ReadOnly`] targets the newly stacked `vfsmount` rather than the pre-bind covered directory fd).
   - Immediately after attaching all Tier-2 targets for `fsUUID`, retains an internal `O_RDONLY|O_DIRECTORY|O_CLOEXEC` superblock descriptor (`s.volumeFds[fsUUID]`) inside `fsb-guest-control` and calls `unix.Unmount(stagingDir, unix.MNT_DETACH)` so the full volume root is detached from the guest path namespace (preventing `subPath` or per-mount `readOnly` bypass even by in-guest `root`).
5. **Cold-boot barrier release & fail-closed rollback**:
   - If every volume mounts cleanly and `/proc/cmdline` contains `fsb.vol_init=1`, atomically writes `/run/fsb-boot-mounts.ready` (`0600` on `/run` tmpfs) before returning `{ "protocol": "fsb-freeze-v1", "epoch": ... }`.
   - If any step fails, closes any newly opened `s.volumeFds` handles, unmounts all mounts created during this call in reverse order, and returns `{ "error": "..." }` over `vsock`; `VMMEngine` treats any `mount_volumes` error as a fatal boot/restore failure, terminating the VMM via its existing `defer` cleanup, detaching `jailRoot/volumes/*`, and releasing both the data-plane lease and control-plane `VolumeClaimTracker` reservation.

When `fsb-guest-control` handles `quiesce_volumes` under `s.mu` (operating strictly on `s.volumeFds` — or re-resolving `/dev/vd[b-z]` Tier-2 mountpoints from `/proc/self/mountinfo` after a helper restart — so it never touches rootfs `/dev/vda` or collides with `Manager`'s rootfs capture state machine):

- **`action == "freeze"` (pre-`Pause` flush & write barrier)**: Calls `FIFREEZE` (`ioctl(volFd, fsFreeze, 0)`) on each RW volume's superblock fd (atomically flushing dirty guest page-cache buffers and checkpointing the `ext4` JBD2 journal over `virtio-blk` while keeping guest file descriptors open) and arms an in-guest `time.AfterFunc` auto-thaw lease (`leaseMillis`, default `15s`) so any rolled-back pause self-recovers.
- **`action == "thaw"` (post-`Resume` / rollback release)**: Calls `FITHAW` (`ioctl(volFd, fsThaw, 0)`, ignoring `EINVAL` if already thawed) on every volume superblock fd and cancels the auto-thaw timer.
- **`action == "unmount"` (pre-`Delete` flush & clean detach)**: Calls `unix.Syncfs(volFd)` on every RW volume superblock fd, closes `s.volumeFds`, and unmounts all Tier-2 mountpoints backed by `/dev/vd[b-z]` (`unix.Unmount(mountPath, 0)`, falling back to `FIFREEZE` prior to fd close + `MNT_DETACH` if a running guest process still holds an open fd) so all dirty guest blocks and clean journal state reach `virtio-blk` before `VMMEngine.Stop` terminates Firecracker.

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
| **Manual `Pause` & `OSEP-0024` Idle Auto-Pause** | **Supported**. `VMMEngine` runs `quiesce_volumes(action="freeze", leaseMillis=15000)` over `vsock:1234` before `PATCH /vm (Paused)` (aborting with best-effort `thaw` on freeze failure), captures VM memory + rootfs delta (`disk.ext4` excluded from checkpoint upload), invokes `VolumeDriver.SyncPause` (`fdatasync` + `POSIX_FADV_DONTNEED`, recording `PausedVolumeHandle` `{claimName, volumeEpoch}` and retaining `leases/*.json` with `state: "Paused"` alongside `VolumeClaimTracker`), and exits the VMM via `StopAndMarkReaping`. |
| **Manual `Resume` & `OSEP-0024` Wake-on-Access** | **Supported (same-node or cross-node)**. Target `Fastlet` invokes `VolumeDriver.PrepareResume` (re-acquiring the driver's data-plane lock and verifying `meta.json.volumeEpoch == handle.VolumeEpoch`), stages `jailRoot/volumes/vol-<i>.img`, restores `vmstate` (neither `PUT /drives` nor `mount_volumes` re-runs), runs `SyncGuestClock`, and serially invokes `quiesce_volumes(action="thaw")` (`FITHAW`) so open guest file handles resume seamlessly. |
| **`CreateSandboxSnapshot(mode=RootfsOnly)`** | **Supported**. Freezes and publishes only `/dev/vda` (`rootfs`); `productionCaptureLease.VerifyIdentity` (`internal/runtime/firecracker/rootfs_coordinator.go`, which currently checks `len(config.Drives) != 1`) is updated to match the single writable rootfs drive against `l.device` while permitting attached `/volumes/vol-*.img` drives excluded from the snapshot image, matching `OSEP-0003` decoupling between container image snapshots and external PVCs. |
| **`CreateSandboxSnapshot(mode=Full)`** | **Rejected in Phase 1 (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`)**. A `Full` memory checkpoint encodes live guest `ext4` superblock/journal buffers in RAM; restoring `N` clones from that memory image against one `disk.ext4` would cause immediate block corruption. Phase 2 unlocks this via coordinated `VolumeCloner` volume snapshots. |
| **`NodeJanitor` & `SandboxReconciler` Orphaned / Deleted-`Paused` Lease Sweep** | When `runtime.volumeStore.enabled=true`, `janitor` mounts `volumeStore` (`hostPath` or `existingClaim`) using its existing `sandboxes` `["get", "list"]` RBAC (zero `watch` expansion) and runs `VolumeDriver`'s `VolumeOrphanReconciler` on demand (`/run/fast-sandbox/janitor/control.sock`), via singleton `SandboxReconciler` dispatch on unassigned `Paused` CR deletion, and on a node-sharded `5m` periodic sweep (`lease.node == NODE_NAME` + `> 15m` dead-node fallback) via uncached K8s `GET` (see Section 5). |

### 8. Helm chart and SandboxPool configuration

#### `manifests/charts/fast-sandbox/values.yaml`

Add an opt-in vendor-neutral `runtime.volumeStore` block (disabled by default so non-volume clusters change nothing):

```yaml
runtime:
  volumeStore:
    enabled: false
    # Shared filesystem mount directory (auto-detected across Cloud NAS NFSv4.0+, host systemd JuiceFS, CephFS, Lustre/3FS, or local POSIX).
    # Used as hostPath (HostToContainer) when existingClaim is empty, and as container mountPath when existingClaim is set.
    mountPath: /var/lib/fast-sandbox/volumes
    # Optional pre-created RWX PersistentVolumeClaim name mounted directly into Pods for KERNEL-CLIENT CSI drivers (recommended zero-daemon path for Cloud NAS NFSv4.0+ CSI or kernel CephFS CSI).
    # When systemNamespace (firecracker-runtime/janitor) and resourceNamespace (SandboxPool fastlet Pods) differ, bind a static PV/PVC pair with this same claim name in both namespaces pointing to the same shared export root.
    # Must remain empty ("") for FUSE-based backends such as JuiceFS (which require host systemd + hostPath; FUSE + existingClaim is rejected by preflight).
    existingClaim: ""
    # VolumeDriver profile: "auto" (default), "nfs4", "juicefs", "cephfs", or "posix".
    driver: auto
    # Pre-formatted sparse ext4 seed sizes initialized by firecracker-agent.
    seedSizes: ["1Gi", "10Gi", "20Gi", "50Gi"]
```

When `runtime.volumeStore.enabled=true`:
- If `existingClaim == ""` (`hostPath` mode, mandatory for JuiceFS / FUSE and also supported for `/etc/fstab` NFSv4.0+, CephFS, Lustre, or local POSIX): `firecracker-runtime` DaemonSet (`systemNamespace`) and volume-enabled `SandboxPool.spec.fastletTemplate` `fastlet` containers (`resourceNamespace`) mount `hostPath: {{ .Values.runtime.volumeStore.mountPath }}` (`type: DirectoryOrCreate`, `mountPropagation: HostToContainer`), setting `FAST_SANDBOX_VOLUME_MOUNT_PATH=/var/lib/fast-sandbox/volumes` and `FAST_SANDBOX_VOLUME_DELIVERY_MODE=hostpath`.
- If `existingClaim != ""` (recommended zero-daemon Kernel-CSI Pod `PVC` mode for Cloud NAS NFSv4.0+ / kernel CephFS / Lustre CSI): `kubelet` mounts `persistentVolumeClaim.claimName: {{ .Values.runtime.volumeStore.existingClaim }}` directly into both `firecracker-runtime` (`firecracker-agent` + `janitor` in `systemNamespace`) and `SandboxPool.spec.fastletTemplate` `fastlet` Pods (`resourceNamespace`, using a same-named static `RWX` `PVC` bound to the identical NAS/CephFS export path when the two namespaces differ; `Fastlet` spawns `jailer` inside its own container mount namespace so Firecracker inherits the single-file `MS_BIND` cleanly with zero host `systemd` mount), setting `FAST_SANDBOX_VOLUME_DELIVERY_MODE=csi-pvc` (which `CheckVolumeStoreMount` rejects fail-closed if `statfs.Type == FUSE_SUPER_MAGIC`).
- Volume-enabled `SandboxPool`s add `fast-sandbox.io/volume-store-ready: "true"` to `spec.fastletTemplate.spec.nodeSelector`; `firecracker-runtime` raises its default `nodeReadiness.minMemory` to `6GiB` only when the active `volumeStore` mount is backed by host FUSE (`existingClaim == ""` and `statfs.Type == FUSE_SUPER_MAGIC` / `driver == "juicefs"`) unless explicitly overridden, keeping `nfs4` (both `existingClaim` CSI and host mounts under `driver: auto`), `cephfs`, and single-node `posix` CI/dev nodes lightweight, and retains its existing `fast-sandbox-firecracker-runtime` ClusterRole (`["get", "list"]` on `sandboxes`) with zero RBAC expansion.

## Test Plan

- **Unit Tests (`OpenSandbox`)**:
  - Update existing blanket `volumes` rejection coverage in `server/tests/test_fsb_mapping.py` (`test_map_create_request_rejects_unsupported_fields`: keep rejecting `Volume.host` / `Volume.ossfs` and unconfigured pools with `400 FSB::API_NOT_SUPPORTED` while permitting `Volume.pvc` with `storageClass` = `None` / `""` / `"fsb-blk"` / `"fsb-blk-sync"` on `volumeStore`-enabled Firecracker pools) and add `server/tests/test_fsb_volumes_mapping.py`: `schema.py` accepts `templateId + volumes`; initial `UUIDv5` stability; multi-mount same-claim deduplication into 1 `SandboxVolume` with N `SandboxVolumeMount` entries; `OSEP-0035` `entrypointPolicy` coordination (`"restart"` on deferred templates or `workingDir`-overlapping prewarmed templates, preserving `"keep"` on disjoint prewarmed mounts); conflicting `createIfNotExists`/`deleteOnSandboxTermination` rejection (`400`); 8-drive cap and hardcoded `1024Gi` max-size enforcement (`400 VOLUME::CAPACITY_MISMATCH`); `VOLUME::IN_USE` mapping (`409`); `PoolSnapshot.runtime` and `PoolSnapshot.volumes_enabled` capability gating; `Full` snapshot preflight rejection (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`) vs `RootfsOnly` allowance on volume-attached sandboxes; and `template_service.py` stamping `sandbox.fast.io/pci-enabled: "true"` on OverlayBD and Native `SandboxTemplate` CRs iff `kubernetes.template_pci_enabled` is enabled.
- **Unit Tests (`fast-sandbox`)**:
  - `internal/guestcontrol/mount_volumes_linux_test.go`: `mount_volumes` & `quiesce_volumes` (`freeze`/`thaw`/`unmount`) wire framing (`16 KiB` cap, dynamic `ServeOne` `SetDeadline` extension to `30s`/`15s` after decoding `req.Method`, `Epoch` check), `SyncGuestClock` -> `mount_volumes` serial ordering in `VMMEngine.Restore`, pure-Go raw `ext4` superblock parser (valid `0xEF53` + UUID extraction, corrupt magic rejection, short file rejection), in-guest `NeedsRecovery` `e2fsck -fp` exit-code gating (`0/1/2` pass, `>= 4` fail-closed), `0700` `MS_NOSUID|MS_NODEV` Tier-1 staging + post-attach `MNT_DETACH` (verifying `/.fast/volumes/<fsUuid>` is inaccessible in-guest while retained superblock fds still satisfy `FIFREEZE`/`FITHAW`/`syncfs`), `os.OpenRoot` `subPath` & `target.MountPath` auto-creation and symlink-escape rejection, atomic `open_tree` + `mount_setattr(MOUNT_ATTR_NOSUID|MOUNT_ATTR_NODEV|MOUNT_ATTR_RDONLY)` + `move_mount` (and post-bind reopen `MS_NOSUID|MS_NODEV|MS_RDONLY` fallback) verifying per-target read-only mounts succeed without `EINVAL`, pre-existing guest process `/proc/[0-9]*/cwd` & `fd` collision detection (verifying classic non-`--init` `execd` and `entrypointPolicy="keep"` are never exempted), idempotent retry detection via `mountinfo`, reverse-order unmount rollback on partial failure, and `/run/fsb-boot-mounts.ready` cold-boot barrier release.
  - `internal/volume/factory` & driver conformance suite (`drivers/nfs4`, `drivers/juicefs`, `drivers/posix`, plus a fake `AttachmentBlockDevice` mock driver verifying `directvm.Coordinator` & `VMMEngine` make zero filesystem-specific assumptions): `OpenVolumeBackend` assembly, LIFO `Close` ordering in `cmd/fastlet`, degraded `ProbeFunc` behavior during daemon hot-reload (no `Fastlet` crash-loop), `CheckVolumeStoreMount` driver auto-detection (`nfs4` `vers=4.0/4.1/4.2` pass vs `NFSv3` / `nocto` / `local_lock=all` fail-closed; `juicefs` `Writeback` / `OpenCache` checks), and `copy_file_range` / `FICLONE` -> `SEEK_DATA` sparse-extent clone fallback.
  - Pure-Go `fsimage.StampUUID` (`+0x270` `s_checksum_seed`, `+0x3FC` `^crc32.Checksum`), authoritative `meta.json.fsUuid` decoupling (mounting an existing image whose `meta.json.fsUuid` intentionally differs from `UUIDv5(ns/claimName)`), and `rootfs_coordinator.go` `VerifyIdentity` unit tests allowing `/volumes/vol-*.img` drives during `RootfsOnly` capture.
  - Control-plane `VolumeClaimTracker` (`FastPath`, including `Releasing` bounded wait across async `DeleteSandbox` finalizer teardown) + data-plane `VolumeDriver` (`Prepare` / `MarkMounted` / `SyncPause` / `PrepareResume` / `Recover` / `Release`, including `ROX` lock drop-and-reacquire around `NodeJanitor` calls) + `SandboxReconciler` / `NodeJanitor` `VolumeOrphanReconciler` matrix (`RWO` blocks `RWO` and `ROX`; `ROX` allows concurrent `ROX` and blocks `RWO`; `ROX` rejected fail-closed while `meta.json.needsRecovery == true` and `needsRecovery` cleared only via `MarkMounted` after RW recovery; `Paused` retains control-plane claim + `PausedVolumeHandle`; immediate `Running`/`Paused` `Delete -> Create(same claimName)` succeeds with zero false `409`; `directvm.Coordinator.Recover` calls `VolumeDriver.Recover` to re-acquire locks & descriptors; `deleteOnTermination` honors `createdBySandboxUID` across `Running` and `Paused` deletes).
- **Bare-Metal KVM Integration & E2E (`scripts/fast-sandbox-env`)**:
  - Standalone probe against the JuiceFS object-storage profile (`scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`, [PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593)) already passing all 9 functional, small-file, and 4-chain lifecycle (`Create` / `Pause` / `Resume` / `Delete`) benchmark stages on `runs-on: kvm`.
  - Add SDK-driven E2E & multi-node acceptance suite (`tests/python/tests/test_fsb_volumes_e2e.py`) exercising `POST /v1/sandboxes` with `Volume.pvc` (`storageClass="fsb-blk"`, `RWO` create across both OverlayBD and Native Golden Templates as well as `RootfsOnly` cold boot with `WORKDIR` inside the mounted volume -> write 5,000 files -> cross-node cold-cache `Pause -> Resume` -> digest & `fdatasync` durability check -> stop -> mount same `claimName` concurrently across 2 sandboxes as `ROX` -> verify `EROFS` & `409 VOLUME::IN_USE` against concurrent `RWO` -> `inotify` watch events via [OSEP-0036](0036-filesystem-watch-api.md) on mounted volume -> `deleteOnSandboxTermination` cleanup; verified across single-node `posix` XFS in fast CI, multi-node `nfs4` [covering `vers=4.0` `SEEK_DATA` seed clone + cross-node `fcntl(F_OFD_SETLK)` locking + `COMMIT` flush durability as well as `vers=4.1+`], and multi-node `juicefs` on bare-metal KVM).

## Drawbacks

- **No `ReadWriteMany` (`RWX`) live directory sharing**: Workloads that genuinely require multiple concurrent writers mutating the same directory tree in real time cannot share a single `ext4` block image (mitigated by `RWO` build -> `ROX` fan-out in Phase 1, and O(1) writable workspace forking in Phase 2).
- **Fixed capacity at volume creation in Phase 1**: Unlike POSIX directory trees, an `ext4` block image has a bounded virtual filesystem size (`storage`, sparse on the backing shared filesystem so unused blocks consume zero storage bytes); online growth requires Phase 3 `PATCH /drives` + `resize2fs`.
- **Host shared-filesystem mount becomes a per-node dependency for volume-bearing sandboxes**: An unrecovered loss of the shared-filesystem mount (e.g., NAS network partition or FUSE daemon crash) causes block-level `EIO` for active volume-attached VMs on that node (stateless compute-only VMs are unaffected). Mitigated on `nfs4` by `hard` kernel mounts (surviving transient server reconnects and CSI DaemonSet rollouts with zero `ENOTCONN`) and on `juicefs` by `systemd` `OOMScoreAdjust=-999`, smooth `/dev/fuse` fd handoff upgrades, and `ExecStartPre` + `HostToContainer` automatic remount recovery.

## Alternatives

- **Run JuiceFS / `ossfs` FUSE inside each Firecracker guest over `virtio-net`** — rejected: `84x` slower bulk small-file creation, +150–300 MiB RSS overhead per microVM, incompatible with `defaultAction: deny` network isolation, and exposes storage credentials inside untrusted guest memory.
- **Hard-bind public `storageClass`, Helm config, and distributed locking exclusively to JuiceFS (`juicefs-blk` / `runtime.juicefs` / FUSE-only `flock`)** — rejected: leaks vendor names into user SDK payloads, blocks clusters running Cloud NAS (`nfs4` NFSv4.0+), CephFS, Lustre, GPFS, 3FS, or local XFS CI environments, and couples `RWO`/`ROX` correctness to backend-specific file-lock semantics instead of control-plane `FastPath` admission.
- **Elevate `Volume` to a brand-new cross-runtime `/v1/volumes` CRUD API as a hard prerequisite for Phase 1** — rejected for Phase 1 sequencing: introducing top-level `/v1/volumes` requires simultaneous Docker, Kubernetes, and Fast Sandbox lifecycle semantics, multi-tenant quota design, 5-language SDK regeneration, and CLI subcommands before any Firecracker workload can mount a persistent volume; keeping `Volume.pvc` in Phase 1 with forward-compatible `meta.json` (`schemaVersion: 1`, decoupled `fsUuid`) and control-plane claim tracking delivers value immediately without blocking Phase 2 promotion to `/v1/volumes`.
- **Switch Fast Sandbox microVMs from Firecracker to Cloud Hypervisor / Kata + `virtio-fs` (`virtiofsd`)** — rejected: abandons Fast Sandbox's Firecracker snapshot/restore pipeline, adds a per-VM `virtiofsd` host process, and still incurs VM-exit + host FUSE metadata round-trips on uncached small-file operations.
- **Build a custom `virtio-vsock` 9p/NFS/RPC file proxy** — rejected: high custom guest/host maintenance burden and weaker POSIX/mmap/`inotify` performance than native guest-kernel `ext4` over `virtio-blk`.
- **Deliver FUSE-backed storage (such as JuiceFS) via Kubernetes CSI (`MountPod` / `Sidecar`) or a `Bidirectional` FUSE DaemonSet** — rejected: routine Pod rollouts, `MountPod` OOM/evictions, or `kubectl drain` terminate the containerized FUSE daemon without `/dev/fuse` fd pass-through, permanently disconnecting the kernel FUSE `super_block` and causing catastrophic `ENOTCONN` (`EIO`) across all already-open `disk.ext4` descriptors held by running Firecracker VMMs (whereas kernel-client CSI `RWX` PVCs such as NFSv4.0+ or kernel CephFS have no userspace `MountPod` and *are* supported via `runtime.volumeStore.existingClaim`).
- **Trigger guest-side `mount(2)` via `execd` `POST /internal/init` ([OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md)) over TCP `:44772`** — rejected: breaks runtime layering (`execd` has zero block-device or `mount(2)` awareness on Docker/Kubernetes, and `OSEP-0035` explicitly keeps `components/execd` unchanged), executes too late in the boot sequence for `RootfsOnly` images whose `WORKDIR` resides inside a mounted volume, leaves `execd`-less templates unsupported, duplicates mount metadata across `FastPath` and `ActionBinding`, and unnecessarily exposes privileged block-mount operations on the user TCP loopback data plane instead of `fast-sandbox`'s host-authenticated `virtio-vsock:1234` (`CID == 2`) lifecycle channel.

## Infrastructure Needed

- Companion Phase 0 benchmark & verification harness in `OpenSandbox` (merged in [PR #3593](https://github.com/opensandbox-group/OpenSandbox/pull/3593), `scripts/fast-sandbox-env/verify/juicefs-virtioblk-poc.sh`).
- Upstream `opensandbox-group/fast-sandbox` PRs for:
  1. VirtIO-PCI template build & `--enable-pci` restore support on Firecracker `v1.17.0` (retaining MMIO backward compatibility via `VMManifest.pciEnabled`): Native support (`opensandbox-group/fast-sandbox#261`), OverlayBD/OCI support (`opensandbox-group/fast-sandbox#492`, refs `#254` Milestone 3: `cmd/fsb-vm`, `cmd/sandboxtemplate-builder/oci_template.go`, `internal/runtime/firecracker/artifact_store_oci.go`), and `SandboxTemplateReconciler` format-agnostic per-template canary annotation `sandbox.fast.io/pci-enabled: "true" | "false"` (`opensandbox-group/fast-sandbox#497`, default `"false"`).
  2. `fsb-guest-control` `mount_volumes` and `quiesce_volumes` (`freeze`/`thaw`/`unmount`) over `virtio-vsock:1234` (dynamic `ServeOne` `30s`/`15s` deadline extension, serialized after `SyncGuestClock`, RW-only in-guest `NeedsRecovery` `e2fsck -fp`, `0700` `MS_NOSUID|MS_NODEV` Tier-1 staging + retained superblock fd + Tier-1 `MNT_DETACH`, `os.OpenRoot` + `open_tree`/`mount_setattr` atomic RO attachment, and `/proc/*/cwd,fd` collision check gated on in-guest `execd --init` verification) + `fsb.vol_init=1` cold-boot PID 1 barrier in `cmd/sandboxtemplate-builder/inject.go`.
  3. `internal/volume/{catalog,contract,factory,fsimage,drivers}` (`FSEP-0006`-style `VolumeDriver` + independent `ProbeFunc` + LIFO `Close` in `cmd/fastlet/main.go`, shipping `nfs4`, `juicefs`, and `posix`/`cephfs` drivers under `driver: auto` with a clean seam for Phase 2+ UDS external driver plugins), `firecracker-agent` `CheckVolumeStoreMount` reusing driver `Probe`, `FastPath` v2 `SandboxVolume` wiring + `VolumeClaimTracker` control-plane `RWO`/`ROX` admission with `Releasing` bounded wait, `directvm.Coordinator` lifecycle/recovery integration, `rootfs_coordinator.go` `VerifyIdentity` multi-drive `RootfsOnly` capture allowance, and singleton `SandboxReconciler` + node-sharded `NodeJanitor` `VolumeOrphanReconciler` reclamation.
- `OpenSandbox` server, spec, chart, and doc PRs for:
  1. Vendored CRD & Protobuf sync (`manifests/charts/base/files/fast-sandbox-crds.yaml` and `server/opensandbox_server/services/fast_sandbox/generated/fastpath_pb2*.py`).
  2. New volume error codes (`VOLUME::IN_USE`, `VOLUME::CAPACITY_MISMATCH` in `services/constants.py`), server-internal `kubernetes.template_pci_enabled` (`config.py`, stamped onto `SandboxTemplate` CRs as `sandbox.fast.io/pci-enabled: "true"` in `template_service.py` without changing Template OpenAPI), `PoolSnapshot.runtime` & `PoolSnapshot.volumes_enabled` (`cr_reader.py`), `Volume.pvc` `fsb-blk`/`fsb-blk-sync` mapping + `OSEP-0035` `entrypointPolicy` coordination (`schema.py`, `create_mapping.py`), and `409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED` `Full` snapshot guard (`snapshot_runtime.py`).
  3. `manifests/charts/fast-sandbox` `runtime.volumeStore` values/templates, `specs/sandbox-lifecycle.yml` description updates, and `docs/architecture/fast-sandbox/storage.md` shared-filesystem `volumeStore` operator selection guide (managed Cloud NAS `nfs4` CSI `existingClaim` quickstart + host `systemd` JuiceFS mount-contract checklist).

## Upgrade & Migration Strategy

### Legacy template compatibility matrix

| Template Provenance | `POST /v1/sandboxes` without `volumes` | `POST /v1/sandboxes` with `Volume.pvc` | Why |
| --- | --- | --- | --- |
| **Legacy Golden / `RootfsOnly` Template** (built with `pci=off` and pre-`mount_volumes` `fsb-guest-control`) | **100% compatible (no rebuild needed)**, even on volume-enabled pools and nodes | **Rejected fail-fast (`400 FSB::API_NOT_SUPPORTED`)** with actionable rebuild guidance | Multi-version VMM delivery (`FSEP-0002`) keeps `v1.16.1` alongside `v1.17.0` and `VMMEngine.Restore` omits `--enable-pci` when `manifest` lacks PCI; however, `pci=off` and the older `fsb-guest-control` binary are frozen inside `memory.snap`/`vmstate.snap` (and immutable `rootfs.ext4`), so PCI hotplug physically requires a rebuilt template |
| **Rebuilt PCI-capable Template** (OverlayBD/OCI or Native built with `sandbox.fast.io/pci-enabled: "true"` and updated `sandboxtemplate-builder` on `v1.17.0+`; no user `SBX_IMAGE` or `execd` change required) | **100% compatible** | **Supported (`RWO` & `ROX`)** | `manifest` advertises `machine.pciEnabled: true` + `mount_volumes`-capable `guestControl`; `VMMEngine` enables `--enable-pci` and invokes `PUT /drives` + `vsock:1234` `mount_volumes` only when `volumes` are requested |

### Rollout steps

1. **Zero impact on existing clusters (default off)**: Both `runtime.volumeStore.enabled` and per-template PCI (`sandbox.fast.io/pci-enabled` / `kubernetes.template_pci_enabled`) default to `false`. Existing `SandboxPool`s without `FAST_SANDBOX_VOLUME_MOUNT_PATH` and legacy MMIO OverlayBD/Native Golden Templates (`pci=off`) continue building and running unchanged, and `opensandbox-server` continues rejecting `volumes[]` on pools that do not advertise `volumeStore` capability.
2. **Step 1 — Shared-filesystem preparation**: Operators either provision static `RWX` `PVC`s (`existingClaim`) for a kernel-client CSI driver (recommended zero-daemon path for managed Cloud NAS `nfs4` [NFSv4.0+] or kernel CephFS) or mount shared POSIX storage on target KVM hosts at `/var/lib/fast-sandbox/volumes` (mandatory for FUSE/JuiceFS: CE `>= v1.2.1` or EE `>= v5.1+` via `systemd` with `Before=kubelet.service`, `writeback=false`, CE `--open-cache=0`), following `docs/architecture/fast-sandbox/storage.md`.
3. **Step 2 — Upgrade `fast-sandbox` (Fastlet + Controller) & enable `runtime.volumeStore.enabled=true`**: Upgrade Fastlet across target pools before producing any PCI templates so every node understands `machine.pciEnabled: true` on both OverlayBD/OCI and Native artifacts; `firecracker-agent` (shipping `v1.16.1` + `v1.17.0` side-by-side per `FSEP-0002`) verifies the backend mount contract, populates `.seeds/`, and labels passing nodes `fast-sandbox.io/volume-store-ready=true`.
4. **Step 3 — Upgrade `opensandbox-server` & opt in templates for PCI**: Upgrade `opensandbox-server` (keeping `kubernetes.template_pci_enabled=false` by default; `PoolCRReader` discovers volume-capable `SandboxPool`s automatically). For integration/canary rollout, either enable `kubernetes.template_pci_enabled=true` on the target server instance or annotate individual `SandboxTemplate` CRs with `sandbox.fast.io/pci-enabled: "true"`.
5. **Step 4 — Rebuild target templates and configure a volume-enabled `SandboxPool`**: Re-run `POST /v1/templates` for OverlayBD or Native templates that will attach volumes (neither Template OpenAPI, the user's base `SBX_IMAGE`, nor `components/execd` needs modification); create or update a `SandboxPool` selecting `fast-sandbox.io/volume-store-ready: "true"` and mounting `volumeStore` (`hostPath` `HostToContainer` or the matching Kernel-CSI `PVC`; unrebuilt legacy MMIO templates without `volumes` continue running on the same pool uninterrupted).
6. **Rollback**: Route traffic back to a non-volume `SandboxPool` or set `runtime.volumeStore.enabled=false` (and reset `kubernetes.template_pci_enabled=false` / remove `sandbox.fast.io/pci-enabled` for new builds); existing persistent volume directories under `<volumeMountPath>/claims/` remain intact on shared storage and untouched by rollback.
