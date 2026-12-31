---
title: rclone Volume Mount
description: Attach rclone-backed Docker volumes or Kubernetes CSI PVCs to OpenSandbox containers via the pvc volume API.
---

# rclone Volume Mount Example

Expose any rclone-supported remote storage (S3, GCS, SFTP, WebDAV, etc.) to sandboxes by provisioning a host-managed rclone Docker volume or Kubernetes CSI PVC and attaching it through OpenSandbox's existing `pvc` volume model — keeping remote storage credentials completely outside sandbox workloads.

## 1. Docker Host Setup (`rclone` Volume Plugin)

On the Linux Docker host running `opensandbox-server` (requires FUSE):

```shell
sudo install -d -m 700 /var/lib/docker-plugins/rclone/config /var/lib/docker-plugins/rclone/cache
sudo rclone config --config /var/lib/docker-plugins/rclone/config/rclone.conf
sudo chmod 600 /var/lib/docker-plugins/rclone/config/rclone.conf

# Match tag to host architecture (e.g. amd64 or arm64)
docker plugin install rclone/docker-volume-rclone:amd64 --alias rclone

docker volume create --driver rclone \
  --opt remote=storage:opensandbox-demo \
  --opt allow-other=true \
  --opt vfs-cache-mode=writes \
  opensandbox-rclone-demo
```

::: warning Required `PVC` Settings on Docker
- Always set **`createIfNotExists=False`** (and `deleteOnSandboxTermination=False`) so a typo never silently creates an unconfigured local Docker volume.
- **Omit `subPath`** (Docker `subPath` resolution requires the `local` volume driver; scope paths in `--opt remote=...` instead).
:::

## 2. Mount from the SDK & Run Verification

```python
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

sandbox = await Sandbox.create(
    "python:3.11",
    volumes=[
        Volume(
            name="remote-storage",
            pvc=PVC(
                claimName="opensandbox-rclone-demo",
                createIfNotExists=False,
                deleteOnSandboxTermination=False,
            ),
            mountPath="/mnt/remote",
            readOnly=True,
        ),
    ],
)
try:
    res = await sandbox.commands.run("ls -la /mnt/remote")
    print(res.text)
finally:
    await sandbox.destroy()
```

Run the end-to-end write + read-only verification script:

```shell
uv pip install opensandbox
export OPEN_SANDBOX_DOMAIN=localhost:8080
export OPEN_SANDBOX_API_KEY=your-api-key
export SANDBOX_VOLUME_NAME=opensandbox-rclone-demo

uv run python examples/rclone-volume-mount/main.py
```

*(Note: With `vfs-cache-mode=writes`, allow background rclone uploads to flush to the remote origin before removing the Docker volume.)*

## 3. Kubernetes CSI Setup

On Kubernetes, provision an rclone-backed `PersistentVolumeClaim` in the sandbox workload namespace using your cluster's rclone CSI driver, then follow the [Bring-your-own PVC workflow](/examples/kubernetes-pvc-volume-mount#mode-1-bring-your-own-pvc) (or pre-mount it in `Pool.spec.template` for [Pool mode](/examples/kubernetes-pvc-volume-mount#pool-mode-pre-mount-a-shared-pvc)).

## References

- [rclone Docker Volume Plugin](https://rclone.org/docker/)
- [Kubernetes PVC Volume Mount Example](/examples/kubernetes-pvc-volume-mount)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/rclone-volume-mount)
