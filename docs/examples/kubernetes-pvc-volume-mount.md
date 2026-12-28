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

## PVC lifecycle

- **Exclusive ownership on `deleteOnSandboxTermination=True`**: Ephemeral server-created PVCs are labeled (`opensandbox.io/volume-managed-by=server`, `opensandbox.io/id=<sandbox-id>`) and bound via Kubernetes `ownerReferences` to the workload CR (plus swept on `DELETE /v1/sandboxes/{id}`). Attempting to mount another sandbox onto an active ephemeral `claimName` fails with `409 CONFLICT`.
- **Consistent mount flags**: If a single create request mounts the same `claimName` at multiple `mountPath`s, all entries must specify identical `createIfNotExists` and `deleteOnSandboxTermination` values (`400 INVALID_PARAMETER` otherwise).
- **Delete-time cleanup without discovery**: At creation the server records each managed PVC's name and UID in the `opensandbox.io/managed-pvcs` annotation on the workload CR. On `DELETE /v1/sandboxes/{id}` a sandbox with no managed PVCs sends no PVC requests; otherwise each recorded claim is read by name, checked for UID and labels, and deleted with a UID precondition so a same-named replacement is kept. If the annotation is absent (sandboxes created by an earlier server) or the workload is already gone (a retried `DELETE`), the server falls back to listing PVCs by label.

## References

- [Kubernetes CSI Drivers](https://kubernetes-csi.github.io/docs/drivers.html)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/kubernetes-pvc-volume-mount)
