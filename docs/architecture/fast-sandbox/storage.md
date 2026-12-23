---
title: Fast Sandbox Storage
description: Storage architecture of Fast Sandbox — immutable S3/OCI artifacts, node-private XFS reflink caches, DART peer-to-peer delivery, and shared-filesystem virtio-blk persistent volumes.
---

# Storage

Fast Sandbox separates runtime storage into two complementary planes: **immutable, content-addressed artifacts** stored in S3-compatible object storage (native format) or an OCI registry ([OverlayBD format](/guides/oci-templates)) and cached on each node's private XFS state root, and **mutable persistent volumes** stored as sparse `ext4` disk images on an opt-in shared POSIX filesystem and hot-attached to Firecracker microVMs over `virtio-blk` (VirtIO-PCI).

![Artifact storage and delivery](../../public/images/fast-sandbox-artifacts.svg)

## Three-Tier Artifact Hierarchy

1. **Origin Store (S3 / OCI Registry)**: Holds durable golden images, `full` memory+VMstate checkpoints, and `rootfsOnly` snapshots referenced strictly by manifest digest (`SHA256SUMS` / OCI digest). Deleting a Kubernetes snapshot or template record never implicitly deletes underlying store objects — retention and garbage collection remain explicit operator policy.
2. **Peer-to-Peer Block Fan-Out ([DART](https://github.com/data-accelerator/dart))**: Each node runs a DART daemon discovered through a headless Kubernetes Service. Fixed-size (4 MiB) block reads resolve in `local cache → cluster peer → origin` order so a popular template or resumed checkpoint is fetched from S3/OCI roughly once across the entire cluster.
3. **Node-Private XFS State Root**: Each worker node maintains an isolated local cache (`runtime.stateRoot`, never a shared network filesystem like NFS) so storage hiccups on one node cannot cascade across failure domains. Per-sandbox writable root filesystems are provisioned instantaneously as **XFS copy-on-write reflinks** (`FICLONE`) of cached base artifacts.

## What Does Not Touch the Artifact Store

- **Outbound secrets**: [Credential Vault](/architecture/fast-sandbox/networking#credential-delivery) material stays in egress memory (or fenced memory-backed pod volumes) and never lands in object/OCI storage unsealed.
- **Ephemeral scratch writes**: Unmounted rootfs writes inside a running microVM live only on that node's CoW reflink slice unless captured by an explicit `pause` or `snapshot` operation.
- **Persistent `Volume.pvc` workspaces**: User data mounted via `volumes` lives on the shared-filesystem `volumeStore` and persists independently across sandbox termination and cross-node `Pause → Resume`.
- **Control-plane metadata**: Routing, policy bindings, and ownership stay in Kubernetes CRDs and the server's relational catalog.

## Node State Root Requirements

To guarantee instant CoW provisioning and node stability, worker nodes hosting Fast Sandbox should mount a **dedicated XFS volume formatted with `reflink=1`** (and `noatime`) at `runtime.stateRoot` *before* starting the Firecracker runtime DaemonSet (a helper script for loopback XFS setup in test environments is available at [`scripts/fast-sandbox-state-root-setup.sh`](https://github.com/opensandbox-group/OpenSandbox/blob/main/scripts/fast-sandbox-state-root-setup.sh)).

The node readiness probe continuously verifies XFS reflink capability and enforces a free-disk headroom floor (> 10 GiB free by default, budgeted across cached templates, guest RAM dumps, and active writable layers) before advertising the node as schedulable.

## Persistent Shared-Filesystem Volumes (`virtio-blk`)

::: warning Experimental Capability
Shared-filesystem `virtio-blk` volume support on Fast Sandbox is **experimental**. Operator configuration (`runtime.volumeStore`, pool wiring, VirtIO-PCI build settings) and `Volume.pvc` API semantics may change in future releases.
:::

While `runtime.stateRoot` is strictly node-private, AI coding agents and build workflows often require persistent workspaces or shared read-only datasets that survive sandbox deletion and cross-node migration. Upstream Firecracker intentionally omits `virtio-fs` and `virtio-9p`, and running a FUSE daemon inside every microVM over `virtio-net` imposes a 150–300 MiB per-VM memory tax, routes small-file metadata across the sandbox network stack, and exposes storage credentials inside the guest.

Fast Sandbox resolves this by combining a **node-shared POSIX `volumeStore` mount** with **sparse `ext4` block images attached over VirtIO-PCI `virtio-blk`** and **private `virtio-vsock` guest mounting** — keeping [`execd`](/architecture/data-plane/execd) completely unchanged:

- **Guest-kernel VFS metadata collapse**: Formatting each `Volume.pvc` claim as a single sparse `ext4` image file collapses thousands of guest small-file operations onto one host inode backed by the guest Linux kernel page cache, preserving native POSIX semantics (`inotify`, `mmap(MAP_SHARED)`, hardlinks, Unix sockets) with near-zero per-VM host memory overhead and zero guest storage credentials.
- **Control-plane claim admission + PCI hotplug**: `opensandbox-server` validates `Volume.pvc` mounts (up to eight unique claims per sandbox; multiple `subPath` mounts of the same claim share one drive) and delegates `ReadWriteOnce` / `ReadOnlyMany` mutual exclusion across `Running` and `Paused` sandboxes to FastPath (`409 VOLUME::IN_USE`, paired with per-driver file-lock fencing on the data plane). `Fastlet` clones a pre-formatted `ext4` seed image (`copy_file_range` / `FICLONE` with sparse-extent fallback), stamps a deterministic superblock UUID, hot-attaches the drive over VirtIO-PCI (requiring a VirtIO-PCI-enabled template), and instructs the guest control agent over `virtio-vsock` to mount each target before user traffic or [`runtime-init`](/architecture/fast-sandbox/templates) runs. On cold-boot [`rootfsOnly`](/architecture/fast-sandbox/checkpoints) restores, an early guest PID 1 barrier mounts attached volumes before launching `ENTRYPOINT`, supporting volume-backed working directories (whereas prewarmed golden-template creates require `mountPath` not to overlap an active process working directory).
- **Lifecycle, pause/resume, and snapshot boundaries**: At `Pause` and termination boundaries, the guest freezes and flushes mounted filesystems (`FIFREEZE` / `syncfs`) and the host flushes and invalidates page cache (`fdatasync` + `POSIX_FADV_DONTNEED`) before releasing or migrating the drive across nodes. `Paused` sandboxes retain their `RWO`/`ROX` claim reservations until resumed or deleted, and node janitors reconcile orphaned volume claims after crashes. Sandboxes with attached volumes support cross-node `Pause → Resume` and `rootfsOnly` snapshots (which capture only the root filesystem and exclude mounted volumes), while `full` cloneable snapshots are rejected (`409`) to prevent divergent multi-VM writes against the same block image.

### Shared Storage Backends and Durability Tiers

The runtime consumes `runtime.volumeStore` purely as a mounted POSIX directory — runtime containers carry zero vendor CLIs or backend storage credentials — while node readiness validates mount isolation and backend cache-coherence invariants before labeling a node `fast-sandbox.io/volume-store-ready=true`:

| Layer | Architectural Options & Trade-Offs |
|---|---|
| **Shared `volumeStore` backends** | **Managed Cloud NAS / NFSv4.0+ (`nfs4`)** uses the Linux kernel NFS client (deliverable via host `/etc/fstab` or a Kernel-CSI `ReadWriteMany` PVC) with close-to-open coherence and zero host daemons. **JuiceFS (`juicefs`)** pairs object storage with a metadata engine via a host-level `systemd` mount (`HostToContainer` propagation; FUSE CSI `MountPod` delivery is rejected so daemon restarts cannot sever active microVM block handles). **Kernel CephFS (`cephfs`)** and single-node **POSIX (`posix`)** mounts are also supported under automatic filesystem detection. |
| **Durability tiers (`PVC.storageClass`)** | **`fsb-blk`** *(default)* runs Firecracker's block device in page-cache mode for high small-file throughput while enforcing explicit `FIFREEZE`/`syncfs` + host `fdatasync` durability barriers on clean `Pause` and termination. **`fsb-blk-sync`** honors every guest `fsync` through to the host backing store (`Writeback`) for workloads requiring crash-consistent per-transaction commits at lower metadata throughput. |

For application usage, durability commitments, and platform constraints, see [Fast Sandbox Volumes](/guides/fast-sandbox-volumes). For cluster setup, Helm parameters (`runtime.volumeStore`), and volume-enabled `SandboxPool` manifests, see [Fast Sandbox Volume Store Setup](/guides/fast-sandbox-volume-setup), [`manifests/charts/fast-sandbox`](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/fast-sandbox), and [`manifests/examples/sandboxpool-fast-sandbox-volumes.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/manifests/examples/sandboxpool-fast-sandbox-volumes.yaml).
