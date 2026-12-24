---
title: Fast Sandbox Volume Store Setup
description: Operator guide for configuring experimental shared-filesystem virtio-blk volume storage on Fast Sandbox — backend mounts, Helm values, volume-enabled SandboxPools, and VirtIO-PCI templates.
---

# Fast Sandbox Volume Store Setup

::: warning Experimental Capability
Shared-filesystem `virtio-blk` volume storage on Fast Sandbox is **experimental**. Helm values (`runtime.volumeStore.*`), `SandboxPool` environment variables (`FAST_SANDBOX_VOLUME_*`), server settings (`template_pci_enabled`), and `Volume.pvc` semantics may change in future releases; pin chart and runtime image versions together.
:::

This guide explains how cluster administrators enable persistent `Volume.pvc` (`virtio-blk`) storage for [Fast Sandbox Volumes](/guides/fast-sandbox-volumes). It requires **OpenSandbox `1.3.2-rc.2` or later across every component** — the `opensandbox-server` image, the `opensandbox` / `fast-sandbox` charts (CRDs, controller, runtime agent, janitor, and template builder), and `fsb-fastlet` (earlier releases such as `1.3.2-rc.1` do not support Fast Sandbox volumes).

Fast Sandbox runtime containers consume the shared volume store as a **plain POSIX directory** — neither `firecracker-runtime` nor `fastlet` bundles storage vendor CLIs or cloud credentials. Enabling volumes spans four layers:

1. **Shared filesystem mount** on candidate Firecracker worker nodes (`nfs4`, `juicefs`, `cephfs`, or single-node `posix`).
2. **`fast-sandbox` Helm chart (`runtime.volumeStore`)**: enables automated node mount validation, pre-formatted `.seeds/` initialization, the `fast-sandbox.io/volume-store-ready=true` node label, and crash-orphan cleanup in the node janitor.
3. **Volume-enabled `SandboxPool`**: schedules Fastlet pods onto `fast-sandbox.io/volume-store-ready: "true"` nodes with matching volume mounts and `FAST_SANDBOX_VOLUME_*` environment variables.
4. **VirtIO-PCI template builds** on `opensandbox-server` (`[kubernetes] template_pci_enabled = true` or per-template `sandbox.fast.io/pci-enabled: "true"` canary annotation).

## 1. Choose and Prepare a Shared Filesystem Backend

Select the backend profile and Kubernetes delivery mode matching your infrastructure (`driver: auto` auto-detects the filesystem type, or you can pin an explicit driver):

| Backend Profile | Driver | Delivery Modes | Required Client Settings |
|---|---|---|---|
| **Managed Cloud NAS / NFSv4.0+** | `nfs4` *(or `auto`)* | Kernel-CSI `ReadWriteMany` PVC (`existingClaim`) **or** host `/etc/fstab` (`hostPath`) | NFSv4.0+ (`vers=4.0`, `4.1`, or `4.2`), close-to-open coherence (`cto`), and remote POSIX locks (do not set `nocto` or `local_lock=all`/`posix`). Recommended: `vers=4.1,hard,timeo=600,retrans=2`. |
| **JuiceFS (CE ≥ v1.2.1 / EE ≥ v5.1)** | `juicefs` *(or `auto`)* | **Host `systemd` + `hostPath` only** (`existingClaim` must be `""`) | Omit `--writeback`, pass `--open-cache=0` (CE) and `-o allow_other`. |
| **Kernel CephFS** | `cephfs` *(or `auto`)* | Kernel-CSI `ReadWriteMany` PVC (`existingClaim`) **or** host kernel mount (`hostPath`) | Linux kernel CephFS client only (do not use `ceph-fuse` via CSI). |
| **Single-Node Local Disk** *(dev/CI only)* | `posix` *(or `auto`)* | Dedicated local filesystem mount (`hostPath`) | Isolated mountpoint (dedicated disk or loopback XFS/ext4) outside `runtime.stateRoot`, never a plain directory on the host root filesystem. |

::: warning Host `systemd` + Parent-Directory `hostPath` Required for FUSE (JuiceFS)
Never deliver JuiceFS or any FUSE filesystem through a CSI `existingClaim` — restarting or upgrading a CSI `MountPod` severs active Firecracker microVM block handles (`ENOTCONN`), so the runtime rejects FUSE-over-CSI fail-closed. Mount JuiceFS on the host via `systemd` (`Before=kubelet.service`) under a **dedicated parent directory** outside `runtime.stateRoot` (default `/var/lib/fast-sandbox-volumes/store`), and bind-mount the **parent directory** (`/var/lib/fast-sandbox-volumes`) into `firecracker-runtime` and `fastlet` with `mountPropagation: HostToContainer`. Parent-directory `rslave` propagation delivers replacement mounts into running Pods so node readiness and subsequent volume opens recover automatically after a crash or hard restart; to upgrade the JuiceFS daemon without interrupting active microVM block I/O (`EIO`), use JuiceFS's seamless `/dev/fuse` FD-handoff reload rather than stopping and remounting underneath live writers.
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

Enable `runtime.volumeStore` on the `1.3.2-rc.2`+ [`fast-sandbox` chart](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/fast-sandbox) (or under `fast-sandbox:` in the `opensandbox` umbrella chart), ensuring every component (`opensandbox-server`, `fsb-controller`, `fsb-firecracker-runtime`, `fsb-janitor`, `fsb-sandboxtemplate-builder`, and `fsb-fastlet`) runs a matching `release-1.3.2-rc.2` or newer image. No extra ClusterRole permissions are required:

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
When `runtime.volumeStore.driver: juicefs` is set with `existingClaim: ""`, the chart automatically raises `nodeReadiness.minMemory` in `agent.yaml` from `2GiB` to `6GiB` to leave headroom for the host JuiceFS FUSE client. If running host JuiceFS under `driver: auto`, raise `nodeReadiness.minMemory` to `6GiB` via `runtime.config`.
:::

Upgrade or install the chart:

```bash
helm upgrade --install fast-sandbox manifests/charts/fast-sandbox \
  -n opensandbox-system \
  -f values-volumes.yaml
```

## 3. Deploy a Volume-Enabled `SandboxPool`

`SandboxPool` resources live outside the `fast-sandbox` chart so you can run dedicated or mixed pools. A volume-enabled pool must:

1. Select **`fast-sandbox.io/volume-store-ready: "true"`** alongside `fast-sandbox.io/firecracker-node: "true"` in `spec.fastletTemplate.spec.nodeSelector`.
2. Mount the matching `volumeStore` into `fastlet`: in `hostPath` mode (`existingClaim: ""`), mount the **parent directory** (`/var/lib/fast-sandbox-volumes`) with `mountPropagation: HostToContainer`; in Kernel-CSI mode, mount the `resourceNamespace` PVC directly at `mountPath`.
3. Set **`FAST_SANDBOX_VOLUME_MOUNT_PATH`** (default `/var/lib/fast-sandbox-volumes/store`), **`FAST_SANDBOX_VOLUME_DRIVER`**, and **`FAST_SANDBOX_VOLUME_DELIVERY_MODE`** (`hostpath` or `csi-pvc`) on `fastlet` (`opensandbox-server` inspects `FAST_SANDBOX_VOLUME_MOUNT_PATH` on the target `SandboxPool` before admitting `volumes` requests).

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
        image: opensandbox/fsb-fastlet:release-1.3.2-rc.2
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

Configure `opensandbox-server`'s `config.toml` to enable VirtIO-PCI on new templates, set your default volume size (`64Mi`–`1024Gi`, whole MiB increments), and point `fastpath_resource_pool` at your volume-enabled pool (or select it per request via `extensions.poolRef`):

```toml
[kubernetes]
fastpath_resource_pool = "shared-volumes-pool"
template_pci_enabled = true

[storage]
volume_default_size = "1Gi"
```

::: info Canary Rollout and Existing Templates
- **Single-template canary**: To test VirtIO-PCI on individual `SandboxTemplate` CRs before enabling `template_pci_enabled = true` server-wide, add `metadata.annotations["sandbox.fast.io/pci-enabled"] = "true"` before the build starts.
- **Pre-existing MMIO templates**: Existing MMIO templates keep serving non-volume sandboxes uninterrupted and return `400 FSB::API_NOT_SUPPORTED` if a caller passes `volumes`. Rebuild the template after enabling `template_pci_enabled = true`.
- **`WORKDIR` convention**: Advise template authors not to place an active process `WORKDIR` on paths where callers hot-mount `volumes` (see [Constraints and Limits](/guides/fast-sandbox-volumes#constraints-and-limits)).
:::

## 5. Verification and Troubleshooting

### Verify node readiness and seed initialization

`firecracker-agent` re-evaluates the volume store at startup, every **5 minutes** while healthy, and every **15 seconds** while degraded so recovered mounts relabel promptly. It manages `fast-sandbox.io/volume-store-ready` independently of `fast-sandbox.io/firecracker-node` — if shared storage degrades, non-volume Firecracker workloads remain schedulable:

```bash
# 1. Confirm candidate nodes advertise both Firecracker and volumeStore readiness
kubectl get nodes -l fast-sandbox.io/firecracker-node=true,fast-sandbox.io/volume-store-ready=true

# 2. Verify pre-formatted ext4 seed images (.seeds/) were initialized
kubectl -n opensandbox-system exec ds/firecracker-runtime -c firecracker-agent -- \
  ls -lh /var/lib/fast-sandbox-volumes/store/.seeds

# 3. Inspect agent readiness logs and janitor orphan-cleanup logs if a node lacks the label
kubectl -n opensandbox-system exec ds/firecracker-runtime -c firecracker-agent -- \
  tail -n 100 /var/log/fast-sandbox/firecracker-runtime.log
kubectl -n opensandbox-system logs ds/firecracker-runtime -c janitor --tail=100
```

### Common Readiness Failure Reasons

When `firecracker-agent` withholds or removes `fast-sandbox.io/volume-store-ready=true`, `/var/log/fast-sandbox/firecracker-runtime.log` records one of the following reasons:

| Reason | Cause | Fix |
|---|---|---|
| `MountIsolationCheckFailed` | `stat` on `mountPath` failed (most commonly `transport endpoint is not connected` after a FUSE daemon crash) or the path is unreachable. | Restart or recover the host mount (`umount -l` then remount). With parent-directory `hostPath` + `HostToContainer`, running Pods pick up the new mount automatically within 15 seconds. |
| `MountPointNotIsolated` | `mountPath` is a plain unmounted directory sharing a filesystem with its parent, a subdirectory bind-mount rather than a filesystem root, or on the same filesystem as `runtime.stateRoot`. | Mount the shared filesystem (or a dedicated disk/loopback filesystem for `posix`) at `mountPath` outside `runtime.stateRoot` with `Before=kubelet.service` and `HostToContainer`. |
| `FUSEOverCSIPVCRejected` | A FUSE filesystem (such as JuiceFS or `ceph-fuse`) was delivered through `existingClaim` (`csi-pvc`). | Set `existingClaim: ""` and mount the FUSE client on the host via `systemd` with parent-directory `hostPath` + `HostToContainer`. |
| `NFSVersionUnsupported` / `NFSNoctoRejected` / `NFSLocalLockRejected` | NFS mount negotiated NFSv3, disabled close-to-open (`nocto`), or enabled local-only locks (`local_lock=all` or `posix`). | Mount with `nfs4` (`vers=4.0`, `4.1`, or `4.2`), keep default `cto`, and remove `local_lock` overrides. |
| `MountInfoReadFailed` / `MountInfoNotFound` | `/proc/self/mountinfo` could not be read or had no mount entry covering `mountPath`. | Confirm the mount is visible inside the `firecracker-agent` container (`HostToContainer` propagation or bound PVC). |
| `JuiceFSWritebackEnabled` | Host JuiceFS client was started with `--writeback`. | Remove `--writeback` from the host `juicefs mount` unit so `fdatasync` commits reach object storage before cross-node `Resume`. |
| `JuiceFSOpenCacheEnabled` | Host JuiceFS mount has non-zero `--open-cache`. | Pass `--open-cache=0` so file size and `mtime` refresh coherently on `open(2)`. |
| `JuiceFSConfigMissing` / `JuiceFSConfigInvalid` | `.config` (CE) or `.jfs.config` (EE) is missing or unreadable at the root of `mountPath`. | Mount the volume root (or a JuiceFS `--subdir` exposing virtual config) using JuiceFS CE ≥ v1.2.1 or EE ≥ v5.1 with `-o allow_other`. |
| `ProbeWriteFailed` / `SeedInitFailed` | Write + `fdatasync` probe failed, or `mkfs.ext4` could not initialize `<mountPath>/.seeds/`. | Check export write permissions (`no_root_squash` on NFS exports if root initializes `.seeds/`), free space/quota, and backend network reachability. |
