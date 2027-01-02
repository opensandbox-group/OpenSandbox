---
title: Kubernetes PVC
description: Mount bring-your-own, server-provisioned persistent, or auto-cleaned ephemeral Kubernetes PersistentVolumeClaims into sandboxes.
---

# Kubernetes PVC Volume Mount

Attach Kubernetes `PersistentVolumeClaim`s (PVCs) to container sandboxes (`BatchSandbox` provider) across three lifecycle modes:

| Lifecycle Mode | `createIfNotExists` | `deleteOnSandboxTermination` | PVC Owner & Use Case |
|---|---|---|---|
| **[Mode 1: Bring your own](#mode-1-bring-your-own-pvc)** | `False` | *(ignored)* | **Operator/User** — pre-created shared NAS/OSS datasets or model weight caches |
| **[Mode 2a: Auto-provision & persist](#mode-2-server-managed-pvc)** | `True` | `False` *(default)* | **User after first boot** — created on first reference and retained across future sandboxes |
| **[Mode 2b: Auto-provision & clean up](#mode-2-server-managed-pvc)** | `True` | `True` | **Server (exclusive to 1 sandbox)** — per-sandbox scratch disk deleted automatically on termination/TTL expiry |

## Mode 1: Bring your own PVC

Pre-create a PVC in the sandbox workload namespace (e.g. `opensandbox`) backed by your cluster's CSI `StorageClass`:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
  namespace: opensandbox
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: <your-storage-class>
  resources:
    requests:
      storage: 10Gi
```

Mount it with `createIfNotExists=False` (OpenSandbox never deletes pre-existing PVCs):

```python
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

sandbox = await Sandbox.create(
    "python:3.11",
    volumes=[
        Volume(
            name="data-volume",
            pvc=PVC(claimName="my-pvc", createIfNotExists=False),
            mountPath="/mnt/data",
            readOnly=False,
        ),
    ],
)
```

Run the two-sandbox persistence verification script:

```shell
export OPEN_SANDBOX_BASE_URL=http://localhost:8080
export OPEN_SANDBOX_API_KEY=your-api-key
export SANDBOX_PVC_NAME=my-pvc
uv run python examples/kubernetes-pvc-volume-mount/main.py
```

## Mode 2: Server-managed PVC

Let `opensandbox-server` provision the PVC on demand when `createIfNotExists=True`:

```python
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

# Persistent cache (survives sandbox deletion; reusable by later sandboxes)
persistent_sbx = await Sandbox.create(
    "python:3.11",
    volumes=[
        Volume(
            name="cache",
            pvc=PVC(
                claimName="agent-cache",
                createIfNotExists=True,
                deleteOnSandboxTermination=False,
                storageClass="alibaba-cloud-disk-ssd",  # optional
                storage="20Gi",                         # optional; defaults to [storage].volume_default_size
                accessModes=["ReadWriteOnce"],
            ),
            mountPath="/mnt/cache",
        ),
    ],
)

# Ephemeral per-sandbox scratch disk (auto-deleted on kill or TTL expiry)
scratch_sbx = await Sandbox.create(
    "python:3.11",
    timeout=timedelta(minutes=10),
    volumes=[
        Volume(
            name="scratch",
            pvc=PVC(
                claimName=f"scratch-{run_id}",  # must be unique per sandbox!
                createIfNotExists=True,
                deleteOnSandboxTermination=True,
                storage="5Gi",
            ),
            mountPath="/mnt/scratch",
        ),
    ],
)
```

## Pool mode: pre-mount a shared PVC

Because warm `Pool` pods start before any create request arrives, per-request `volumes` cannot be combined with `extensions={"poolRef": "..."}`. Instead, pre-create a multi-node `ReadWriteMany` PVC and mount it directly in `Pool.spec.template.spec.volumes` and `volumeMounts`.

### Example: AKS with Azure Files

On Azure Kubernetes Service (AKS), the built-in Azure Files CSI driver (`file.csi.azure.com`) supports `ReadWriteMany` shares over NFS 4.1 so sandboxes across different nodes—including standard pods, Kata microVMs (`kata-vm-isolation`), and pre-warmed `Pool` pods—can share one persistent workspace without per-node block-disk attach/detach handoffs.

1. Create an NFS 4.1 `StorageClass` and a shared `ReadWriteMany` PVC in the `opensandbox` namespace:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: azurefiles-opensandbox-nfs
provisioner: file.csi.azure.com
allowVolumeExpansion: true
reclaimPolicy: Retain
volumeBindingMode: Immediate
parameters:
  skuName: PremiumV2_LRS
  protocol: nfs
mountOptions:
  - nconnect=4
  - noatime
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: opensandbox-shared-workspace
  namespace: opensandbox
spec:
  accessModes:
    - ReadWriteMany
  storageClassName: azurefiles-opensandbox-nfs
  resources:
    requests:
      storage: 100Gi
```

2. Pre-mount the `ReadWriteMany` PVC inside a warm `Pool` so standby pods already have `/workspace` attached before allocation. Note that `Pool` pods are created directly from `Pool.spec.template.spec` and bypass the server's `[secure_runtime]` runtime-class injection, so uncomment the Kata `runtimeClassName` and scheduling fields below if your pool targets an AKS Kata node pool:

```yaml
apiVersion: sandbox.opensandbox.io/v1alpha1
kind: Pool
metadata:
  name: pool-azurefiles-rwx
  namespace: opensandbox
spec:
  template:
    metadata:
      labels:
        app: opensandbox-pool-azurefiles
    spec:
      # Uncomment when targeting an AKS Kata node pool (Pool pods bypass
      # server [secure_runtime] runtime-class injection):
      # runtimeClassName: kata-vm-isolation
      # nodeSelector:
      #   kubernetes.azure.com/kata-vm-isolation: "true"
      # tolerations:
      #   - operator: "Exists"
      volumes:
        - name: opensandbox-bin
          emptyDir: {}
        - name: workspace
          persistentVolumeClaim:
            claimName: opensandbox-shared-workspace
      initContainers:
        - name: task-executor-installer
          image: sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/task-executor:v0.1.0
          command: ["/bin/sh", "-c"]
          args:
            - |
              cp /workspace/server /opt/opensandbox/task-executor &&
              chmod +x /opt/opensandbox/task-executor
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
        - name: execd-installer
          image: sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/execd:release-1.3.0
          command: ["/bin/sh", "-c"]
          args:
            - |
              cp ./execd /opt/opensandbox/execd &&
              cp ./bootstrap.sh /opt/opensandbox/bootstrap.sh &&
              chmod +x /opt/opensandbox/execd &&
              chmod +x /opt/opensandbox/bootstrap.sh
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
      containers:
        - name: sandbox
          image: python:3.11-slim
          command:
            - "/bin/sh"
            - "-c"
            - |
              /opt/opensandbox/task-executor \
                -listen-addr=0.0.0.0:5758 \
                -log-dir=/tmp
          env:
            - name: EXECD
              value: /opt/opensandbox/execd
            - name: EXECD_ENVS
              value: /opt/opensandbox/.env
          volumeMounts:
            - name: opensandbox-bin
              mountPath: /opt/opensandbox
            - name: workspace
              mountPath: /workspace
  capacitySpec:
    bufferMin: 2
    bufferMax: 4
    poolMin: 2
    poolMax: 8
```

Claim a pre-warmed sandbox from the pool with `extensions={"poolRef": "pool-azurefiles-rwx"}` (do not pass per-request `volumes` when using `poolRef`), and call `await sandbox.destroy()` when finished to release the pool slot and close local HTTP resources:

```python
from opensandbox import Sandbox

sandbox = await Sandbox.create(
    extensions={"poolRef": "pool-azurefiles-rwx"},
)
try:
    await sandbox.commands.run("ls -la /workspace")
finally:
    await sandbox.destroy()
```

For on-demand sandboxes (without `poolRef`):

- **Mode 1 (bring-your-own PVC, `createIfNotExists=False`) & Mode 2a (persistent, `deleteOnSandboxTermination=False`)**: Use the `reclaimPolicy: Retain` `StorageClass` above (`storageClass="azurefiles-opensandbox-nfs"`, `accessModes=["ReadWriteMany"]`). In Mode 1, you can also set `subPath="<tenant-id>"` on `Volume` to isolate per-user or per-session directories on one shared PVC.
- **Mode 2b (ephemeral, `deleteOnSandboxTermination=True`)**: Create a separate `StorageClass` with `reclaimPolicy: Delete` so deleting the PVC on sandbox termination also deletes the underlying PV and backing Azure Files share instead of leaving billable storage behind.

::: tip Azure Files minimum PVC size
Azure Files `PremiumV2_LRS` enforces a `32Gi` minimum share size (smaller requests are rounded up automatically), and `Premium_LRS` requires at least `100Gi`. When using Mode 2 server-managed PVCs (`createIfNotExists=True`), pass an explicit `storage` size (for example, `storage="100Gi"`) or set `[storage].volume_default_size` accordingly instead of leaving it at `1Gi`.
:::

## PVC lifecycle

- **Exclusive ownership on `deleteOnSandboxTermination=True`**: Ephemeral server-created PVCs are labeled (`opensandbox.io/volume-managed-by=server`, `opensandbox.io/id=<sandbox-id>`) and bound via Kubernetes `ownerReferences` to the workload CR (plus swept on `DELETE /v1/sandboxes/{id}`). Attempting to mount another sandbox onto an active ephemeral `claimName` fails with `409 CONFLICT`.
- **Consistent mount flags**: If a single create request mounts the same `claimName` at multiple `mountPath`s, all entries must specify identical `createIfNotExists` and `deleteOnSandboxTermination` values (`400 INVALID_PARAMETER` otherwise).
- **Delete-time cleanup without discovery**: At creation the server records each managed PVC's name and UID in the `opensandbox.io/managed-pvcs` annotation on the workload CR. On `DELETE /v1/sandboxes/{id}` a sandbox with no managed PVCs sends no PVC requests; otherwise each recorded claim is read by name, checked for UID and labels, and deleted with a UID precondition so a same-named replacement is kept. If the annotation is absent (sandboxes created by an earlier server) or the workload is already gone (a retried `DELETE`), the server falls back to listing PVCs by label.

## References

- [Kubernetes CSI Drivers](https://kubernetes-csi.github.io/docs/drivers.html)
- [Azure Files CSI Driver for AKS](https://learn.microsoft.com/en-us/azure/aks/azure-files-csi)
- [AKS + Kata Example](/examples/aks-kata)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/kubernetes-pvc-volume-mount)
