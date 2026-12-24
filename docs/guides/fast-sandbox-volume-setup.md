---
title: Fast Sandbox Volume Store Setup
description: Operator guide for configuring experimental shared-filesystem virtio-blk volume storage on Fast Sandbox — backend mounts, Helm values, volume-enabled SandboxPools, and VirtIO-PCI templates.
---

# Fast Sandbox Volume Store Setup

::: warning Experimental Capability
Shared-filesystem `virtio-blk` volume storage on Fast Sandbox is **experimental**. Helm chart values (`runtime.volumeStore.*`), `SandboxPool` environment variables (`FAST_SANDBOX_VOLUME_*`), Lifecycle Server settings (`[kubernetes].template_pci_enabled`), and `Volume.pvc` API semantics may change in future releases. Pin chart and companion runtime versions together and review release notes before upgrading.
:::

This guide walks cluster administrators through enabling persistent `Volume.pvc` (`virtio-blk`) storage for [Fast Sandbox Volumes](/guides/fast-sandbox-volumes).

Fast Sandbox runtime containers are **pure POSIX filesystem consumers**: neither `firecracker-runtime` nor `fastlet` bundles storage vendor CLIs or cloud credentials. Instead, operators mount a shared POSIX filesystem onto worker nodes (via host mount or a Kernel-CSI `ReadWriteMany` PVC) and opt in across four layers:

1. **Shared filesystem mount** on candidate Firecracker worker nodes (`nfs4`, `juicefs`, `cephfs`, or single-node `posix`).
2. **`fast-sandbox` Helm chart (`runtime.volumeStore`)**: enables automated node mount admission (`CheckVolumeStoreMount`), pre-formatted `.seeds/` initialization, the `fast-sandbox.io/volume-store-ready=true` node label, and crash-orphan cleanup (`VolumeOrphanReconciler`) in the node janitor.
3. **Volume-enabled `SandboxPool`**: schedules Fastlet pods onto `fast-sandbox.io/volume-store-ready: "true"` nodes with matching `volumeStore` mounts and `FAST_SANDBOX_VOLUME_*` environment variables.
4. **VirtIO-PCI template builds** on `opensandbox-server` (`[kubernetes] template_pci_enabled = true` or per-template `sandbox.fast.io/pci-enabled: "true"` canary annotation).

## 1. Choose and Prepare a Shared Filesystem Backend

Select the backend profile and Kubernetes delivery mode that match your infrastructure (`driver: auto` detects the filesystem magic automatically, or you can pin an explicit driver name):

| Backend Profile | Driver Value | Supported Delivery Modes | Readiness & Cache-Coherence Invariants Enforced by `firecracker-agent` |
|---|---|---|---|
| **Managed Cloud NAS / NFSv4.0+** | `nfs4` *(or `auto`)* | Kernel-CSI `ReadWriteMany` PVC (`existingClaim`) **or** host `/etc/fstab` (`hostPath`) | `NFS_SUPER_MAGIC`; **`vers=4.0`, `4.1`, or `4.2`** (NFSv3 rejected); close-to-open coherence (**`cto`**, `nocto` rejected); remote POSIX locks (`local_lock=all` and `local_lock=posix` rejected). Recommended client options: `vers=4.1,hard,timeo=600,retrans=2`. |
| **JuiceFS (CE ≥ v1.2.1 / EE ≥ v5.1)** | `juicefs` *(or `auto`)* | **Host `systemd` + `hostPath` only** (`existingClaim` must be `""`) | `FUSE_SUPER_MAGIC`; inspects `.config` (CE) / `.jfs.config` (EE) and enforces **`Writeback=false`** (do not pass `--writeback`) and **`OpenCache=0`** (`--open-cache=0` on CE) so cross-node `Pause → Resume` sees coherent metadata and extents. Mount with `-o allow_other`. |
| **Kernel CephFS** | `cephfs` *(or `auto`)* | Kernel-CSI `ReadWriteMany` PVC (`existingClaim`) **or** host kernel mount (`hostPath`) | `CEPH_SUPER_MAGIC` (Linux kernel CephFS client only; do not use FUSE `ceph-fuse` via CSI). |
| **Single-Node Local Disk** *(dev/CI only)* | `posix` *(or `auto`)* | Dedicated local filesystem mount (`hostPath`) | Must be an **isolated mountpoint** (`st_dev != parent.st_dev`, mount root `/`, and distinct from `runtime.stateRoot`, such as a dedicated disk or loopback XFS/ext4 mount). Plain unmounted directories on the host root disk or inside `stateRoot` fail closed (`MountPointNotIsolated`). |

::: warning Why FUSE CSI (`MountPod`) Is Rejected Fail-Closed
Never deliver JuiceFS or any FUSE filesystem through a CSI `existingClaim` (`FUSEOverCSIPVCRejected`). If a CSI `MountPod` restarts or upgrades, active Firecracker microVMs lose their backing block file descriptors mid-flight (`ENOTCONN`). Always mount JuiceFS on the host via `systemd` (`Before=kubelet.service`) beneath a **dedicated parent directory** outside `runtime.stateRoot` (default `/var/lib/fast-sandbox-volumes/store`), and pass the **parent directory** (`/var/lib/fast-sandbox-volumes`) into `firecracker-runtime` and `fastlet` via `hostPath` with `mountPropagation: HostToContainer`. Mounting the parent directory rather than the leaf mountpoint itself ensures Linux `rslave` propagation delivers host FUSE remounts into running Pods instead of leaving them pinned to a dead `ENOTCONN` superblock.
:::

::: code-group

```ini [Host systemd JuiceFS (/etc/systemd/system/juicefs-fsb-volumes.service)]
[Unit]
Description=JuiceFS shared volumeStore for Fast Sandbox
After=network-online.target
Wants=network-online.target
Before=kubelet.service

[Service]
Type=simple
# Detach any stale ENOTCONN FUSE mount first; otherwise mkdir -p fails with EEXIST after a SIGKILL/OOM crash.
ExecStartPre=-/usr/bin/umount -l /var/lib/fast-sandbox-volumes/store
ExecStartPre=/usr/bin/mkdir -p /var/lib/fast-sandbox-volumes/store /var/jfsCache
ExecStart=/usr/local/bin/juicefs mount \
  --cache-dir=/var/jfsCache \
  --cache-size=20480 \
  --buffer-size=512 \
  --open-cache=0 \
  --attr-cache=1 \
  --entry-cache=1 \
  -o allow_other \
  redis://<meta-host>:6379/1 /var/lib/fast-sandbox-volumes/store
ExecStop=/usr/bin/umount -l /var/lib/fast-sandbox-volumes/store
Restart=on-failure
RestartSec=3s

[Install]
WantedBy=multi-user.target
```

```fstab [Host /etc/fstab NFSv4.1]
<nas-endpoint>:/fsb-volumes  /var/lib/fast-sandbox-volumes/store  nfs4  vers=4.1,hard,timeo=600,retrans=2,_netdev  0  0
```

```yaml [Kernel-CSI RWX PVC (Cloud NAS / Kernel CephFS)]
# If systemNamespace (e.g. opensandbox-system) and resourceNamespace
# (e.g. opensandbox-dataplane) differ, bind a static PV/PVC pair with the
# same claimName in BOTH namespaces pointing to the identical export root.
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: fsb-nas-rwx
  namespace: opensandbox-system
spec:
  accessModes: [ReadWriteMany]
  storageClassName: <kernel-nas-or-cephfs-sc>
  resources:
    requests:
      storage: 1Ti
```

:::

## 2. Enable `runtime.volumeStore` in the Helm Chart

Enable `runtime.volumeStore` on the [`fast-sandbox` chart](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/fast-sandbox) (or under the `fast-sandbox:` subchart key of the `opensandbox` umbrella chart). This requires **zero** extra ClusterRole permissions:

::: code-group

```yaml [hostPath Delivery (JuiceFS / fstab NFSv4)]
runtime:
  volumeStore:
    enabled: true
    mountPath: /var/lib/fast-sandbox-volumes/store
    existingClaim: ""
    driver: auto          # "auto" | "juicefs" | "nfs4" | "cephfs" | "posix"
    seedSizes: ["1Gi", "10Gi", "20Gi", "50Gi"]
```

```yaml [Kernel-CSI RWX PVC Delivery (Cloud NAS / CephFS)]
runtime:
  volumeStore:
    enabled: true
    mountPath: /var/lib/fast-sandbox-volumes/store
    existingClaim: fsb-nas-rwx
    driver: nfs4          # "auto" | "nfs4" | "cephfs" (never "juicefs")
    seedSizes: ["1Gi", "10Gi", "20Gi", "50Gi"]
```

```yaml [Umbrella Chart (manifests/charts/opensandbox)]
fast-sandbox:
  enabled: true
  runtime:
    volumeStore:
      enabled: true
      mountPath: /var/lib/fast-sandbox-volumes/store
      existingClaim: ""
      driver: auto
      seedSizes: ["1Gi", "10Gi", "20Gi", "50Gi"]
```

:::

::: tip JuiceFS Host Memory Headroom
When `runtime.volumeStore.driver: juicefs` is set with `existingClaim: ""`, the chart automatically raises the default `nodeReadiness.minMemory` floor in `agent.yaml` from `2GiB` to `6GiB` to reserve headroom for the host JuiceFS FUSE client buffers. If you run host JuiceFS under `driver: auto`, consider setting `nodeReadiness.minMemory: 6GiB` explicitly via `runtime.config`.
:::

Upgrade or install the chart:

```bash
helm upgrade --install fast-sandbox manifests/charts/fast-sandbox \
  -n opensandbox-system \
  -f values-volumes.yaml
```

## 3. Deploy a Volume-Enabled `SandboxPool`

`SandboxPool` resources are managed outside the `fast-sandbox` chart so operators can run dedicated or mixed pools. A volume-enabled pool must:

1. Select **`fast-sandbox.io/volume-store-ready: "true"`** alongside `fast-sandbox.io/firecracker-node: "true"` in `spec.fastletTemplate.spec.nodeSelector`.
2. Mount the **matching `volumeStore`** into the `fastlet` container: in `hostPath` mode (`existingClaim: ""`), mount the **dedicated parent directory** (`dir(mountPath)`, default `/var/lib/fast-sandbox-volumes`) with `mountPropagation: HostToContainer` so host FUSE remounts propagate to running Fastlets; in Kernel-CSI mode, mount the matching `persistentVolumeClaim` in `resourceNamespace` directly at `mountPath`.
3. Set **`FAST_SANDBOX_VOLUME_MOUNT_PATH`** (the child mountpoint, default `/var/lib/fast-sandbox-volumes/store`), **`FAST_SANDBOX_VOLUME_DRIVER`**, and **`FAST_SANDBOX_VOLUME_DELIVERY_MODE`** (`hostpath` or `csi-pvc`) on the `fastlet` container. `opensandbox-server` reads the `SandboxPool` CR (`PoolCRReader`) and checks `FAST_SANDBOX_VOLUME_MOUNT_PATH` on `fastlet` before admitting `volumes` requests.

See [`manifests/examples/sandboxpool-fast-sandbox-volumes.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/manifests/examples/sandboxpool-fast-sandbox-volumes.yaml) for the complete reference manifest:

::: code-group

```yaml [hostPath Pool (JuiceFS / fstab NFSv4)]
apiVersion: sandbox.fast.io/v1alpha2
kind: SandboxPool
metadata:
  name: shared-volumes-pool
  namespace: opensandbox-dataplane
spec:
  runtime: firecracker
  sandboxResources:
    cpu: "1"
    memory: 2Gi
    pids: 256
  capacity:
    poolMin: 5
    poolMax: 10
    bufferMin: 0
    bufferMax: 2
  maxSandboxesPerPod: 4
  fastletTemplate:
    spec:
      nodeSelector:
        fast-sandbox.io/firecracker-node: "true"
        fast-sandbox.io/volume-store-ready: "true"
      containers:
      - name: fastlet
        image: opensandbox/fsb-fastlet:release-1.3.2-rc.1
        env:
        - name: FAST_SANDBOX_RUNTIME_AGENT_SOCKET
          value: /run/fast-sandbox/firecracker/runtime.sock
        - name: FAST_SANDBOX_VOLUME_MOUNT_PATH
          value: /var/lib/fast-sandbox-volumes/store
        - name: FAST_SANDBOX_VOLUME_DRIVER
          value: auto
        - name: FAST_SANDBOX_VOLUME_DELIVERY_MODE
          value: hostpath
        volumeMounts:
        - name: agent-socket
          mountPath: /run/fast-sandbox/firecracker
        - name: volume-store
          mountPath: /var/lib/fast-sandbox-volumes
          mountPropagation: HostToContainer
      volumes:
      - name: agent-socket
        hostPath:
          path: /run/fast-sandbox/firecracker
          type: DirectoryOrCreate
      - name: volume-store
        hostPath:
          path: /var/lib/fast-sandbox-volumes
          type: DirectoryOrCreate
```

```yaml [Kernel-CSI RWX PVC Pool]
# Replace FAST_SANDBOX_VOLUME_DELIVERY_MODE, volumeMounts, and volumes on the pool above:
        env:
        - name: FAST_SANDBOX_RUNTIME_AGENT_SOCKET
          value: /run/fast-sandbox/firecracker/runtime.sock
        - name: FAST_SANDBOX_VOLUME_MOUNT_PATH
          value: /var/lib/fast-sandbox-volumes/store
        - name: FAST_SANDBOX_VOLUME_DRIVER
          value: nfs4
        - name: FAST_SANDBOX_VOLUME_DELIVERY_MODE
          value: csi-pvc
        volumeMounts:
        - name: agent-socket
          mountPath: /run/fast-sandbox/firecracker
        - name: volume-store
          mountPath: /var/lib/fast-sandbox-volumes/store
      volumes:
      - name: agent-socket
        hostPath:
          path: /run/fast-sandbox/firecracker
          type: DirectoryOrCreate
      - name: volume-store
        persistentVolumeClaim:
          claimName: fsb-nas-rwx
```

:::

## 4. Enable VirtIO-PCI Template Builds on `opensandbox-server`

Hot-attaching per-sandbox `virtio-blk` drives onto a prewarmed microVM requires VirtIO-PCI bus enumeration in the golden image (supported for both [OCI/OverlayBD](/guides/oci-templates) and Native S3 templates). Legacy templates default to VirtIO-MMIO (`template_pci_enabled = false`) for backward compatibility.

Configure `opensandbox-server`'s `config.toml` to stamp `sandbox.fast.io/pci-enabled: "true"` on newly created `SandboxTemplate` CRs, set your default volume size (64 MiB to 1024 GiB, whole MiB increments), and point `fastpath_resource_pool` at your volume-enabled pool (or let callers select it per request via `extensions.poolRef`):

```toml
[kubernetes]
fastpath_resource_pool = "shared-volumes-pool"
template_pci_enabled = true

[storage]
volume_default_size = "1Gi"
```

::: info Canary Rollout and Existing Templates
- **Single-template canary**: To test VirtIO-PCI on individual `SandboxTemplate` CRs before enabling `template_pci_enabled = true` server-wide, add `metadata.annotations["sandbox.fast.io/pci-enabled"] = "true"` to the `SandboxTemplate` CR prior to build execution.
- **Rebuilding pre-existing MMIO templates**: Existing MMIO templates continue serving non-volume sandboxes without disruption, and fail fast with `400 SANDBOX::FSB_UNSUPPORTED` if a caller passes `volumes`. Build a new template after enabling `template_pci_enabled = true` so its golden artifact records VirtIO-PCI support.
- **Golden image `WORKDIR` convention**: Instruct template authors not to place active process working directories (`WORKDIR`) on paths where callers will hot-mount `volumes` (see [Constraints and Limits](/guides/fast-sandbox-volumes#constraints-and-limits)).
:::

## 5. Verification and Troubleshooting

### Verify node readiness and seed initialization

`firecracker-agent` re-evaluates `CheckVolumeStoreMount` on every readiness pass (every 5 minutes and at startup) and manages `fast-sandbox.io/volume-store-ready` **independently** of `fast-sandbox.io/firecracker-node` — if the shared filesystem degrades, volume-enabled pools stop scheduling onto affected nodes while non-volume Firecracker workloads remain healthy and schedulable:

```bash
# 1. Confirm candidate nodes advertise both Firecracker and volumeStore readiness
kubectl get nodes -l fast-sandbox.io/firecracker-node=true,fast-sandbox.io/volume-store-ready=true

# 2. Verify pre-formatted ext4 seed images (.seeds/) and probe directory (.probe/) exist
kubectl -n opensandbox-system exec ds/firecracker-runtime -c firecracker-agent -- \
  ls -lh /var/lib/fast-sandbox-volumes/store/.seeds

# 3. Inspect agent readiness logs and janitor orphan-reconciler logs if a node lacks the label
kubectl -n opensandbox-system exec ds/firecracker-runtime -c firecracker-agent -- \
  tail -n 100 /var/log/fast-sandbox/firecracker-runtime.log
kubectl -n opensandbox-system logs ds/firecracker-runtime -c janitor --tail=100
```

### Common Readiness Failure Reasons

When `CheckVolumeStoreMount` withholds or removes `fast-sandbox.io/volume-store-ready=true`, `firecracker-agent` logs one of the following structured reasons:

| Reason | Cause | Fix |
|---|---|---|
| `MountPointNotIsolated` | `mountPath` is a plain unmounted subdirectory sharing `st_dev` with its parent, a bind-mount of a host subdirectory rather than a filesystem root, or shares `st_dev` with `runtime.stateRoot`. | Ensure the shared filesystem (or a dedicated disk/loopback filesystem for `posix`) is mounted at `mountPath` *before* pods start, and enable `Before=kubelet.service` + `HostToContainer` for host mounts. |
| `FUSEOverCSIPVCRejected` | A FUSE filesystem (`0x65735546`, such as JuiceFS or `ceph-fuse`) was mounted via `existingClaim` (`csi-pvc`). | Leave `existingClaim: ""` and mount the FUSE client on the host via `systemd` with `hostPath` + `HostToContainer` propagation. |
| `NFSVersionUnsupported` / `MountInfo...` | NFS mount negotiated NFSv3, disabled close-to-open (`nocto`), or enabled local-only locks (`local_lock=all` / `local_lock=posix`). | Mount with `nfs4` (`vers=4.0`, `4.1`, or `4.2`), keep default `cto`, and remove `local_lock` overrides. |
| `JuiceFSWritebackEnabled` | Host JuiceFS client was started with `--writeback`. | Remove `--writeback` from the host `juicefs mount` unit so `fdatasync` commits reach object storage before cross-node `Resume`. |
| `JuiceFSOpenCacheEnabled` | Host JuiceFS mount has `openCache > 0` (`--open-cache` non-zero). | Add `--open-cache=0` to the host `juicefs mount` arguments so file size and `mtime` refresh coherently on `open(2)`. |
| `JuiceFSConfigMissing` / `JuiceFSConfigInvalid` | `.config` (JuiceFS CE) or `.jfs.config` (JuiceFS EE) is missing or unreadable at the root of `mountPath`. | Mount the root (or a JuiceFS `--subdir` that exposes virtual `.config` / `.jfs.config`) using JuiceFS CE ≥ v1.2.1 or EE ≥ v5.1, with `-o allow_other`. |
| `ProbeWriteFailed` / `SeedInitFailed` | Write + `fdatasync` under `<mountPath>/.probe/` failed, or `mkfs.ext4` could not initialize `<mountPath>/.seeds/`. | Check export write permissions (`no_root_squash` on NFS exports if root writes `.seeds/`), free space/quota on the shared store, and network reachability to NAS / S3 / metadata servers. |
