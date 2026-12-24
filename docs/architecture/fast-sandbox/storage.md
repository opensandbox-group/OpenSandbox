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

While `runtime.stateRoot` is strictly node-private, AI coding agents and build workflows often require persistent workspaces or shared read-only datasets that survive sandbox deletion and cross-node migration. Running a FUSE daemon inside every microVM over `virtio-net` imposes a 150–300 MiB per-VM memory tax, routes small-file metadata across the sandbox network stack, and exposes storage credentials inside the guest.

Fast Sandbox avoids those trade-offs with an **experimental** shared-filesystem `virtio-blk` plane that keeps [`execd`](/architecture/data-plane/execd) unchanged:

- **Host-side shared store + guest `ext4` metadata collapse**: Operators mount a shared POSIX filesystem (`nfs4`, `juicefs`, `cephfs`, or single-node `posix`) on worker nodes while runtime containers remain pure POSIX consumers carrying zero vendor CLIs or backend credentials. Each `Volume.pvc` claim is stored as a single sparse `ext4` image file, collapsing thousands of guest small-file operations onto one host inode backed by the guest Linux kernel VFS (`inotify`, `mmap`, hardlinks, Unix sockets) with near-zero per-VM memory overhead.
- **Control-plane admission + VirtIO-PCI hotplug**: FastPath enforces cluster-wide `ReadWriteOnce` / `ReadOnlyMany` mutual exclusion across `Running` and `Paused` sandboxes (paired with data-plane file-lock fencing). On creation, `Fastlet` clones a pre-formatted `ext4` seed image, hot-attaches the drive over VirtIO-PCI, and mounts each target over private `virtio-vsock` before user traffic or [`runtime-init`](/architecture/fast-sandbox/templates) runs. On cold-boot [`rootfsOnly`](/architecture/fast-sandbox/checkpoints) restores, an early guest boot barrier mounts volumes before `ENTRYPOINT` so `WORKDIR` can reside on a volume.
- **Durability and snapshot boundaries**: Two durability tiers (`fsb-blk` buffered with explicit `Pause`/termination flush barriers, and `fsb-blk-sync` per-`fsync` pass-through) trade off small-file metadata throughput against per-transaction crash durability. `Paused` sandboxes retain claim reservations across cross-node `Pause → Resume`, node janitors reclaim crash orphans, and `rootfsOnly` snapshots exclude mounted volumes (while `full` cloneable snapshots are disallowed on volume-backed sandboxes to prevent divergent writes to one block image).
- **Backend delivery boundary**: Kernel-client filesystems (`nfs4`, `cephfs`) can be delivered via host mount or Kernel-CSI `ReadWriteMany` PVC, whereas userspace FUSE backends (`juicefs`) must be mounted on the host via `systemd` with parent-directory `hostPath` (`HostToContainer`) propagation. Host-level FUSE enables seamless `/dev/fuse` FD-handoff upgrades that preserve active microVM block handles (which CSI `MountPod` restarts sever), while parent-directory `HostToContainer` propagation lets running Pods observe replacement mounts for future opens and readiness recovery after a crash or non-handoff restart (already-open microVM descriptors still require FD handoff for uninterrupted I/O).

For usage, guarantees, and constraints, see [Fast Sandbox Volumes](/guides/fast-sandbox-volumes). For cluster setup, Helm values, and `SandboxPool` wiring, see [Fast Sandbox Volume Store Setup](/guides/fast-sandbox-volume-setup).
