---
title: Pause & Resume
description: Suspend running sandboxes to release compute and resume them with the same sandbox ID across Fast Sandbox, Kubernetes, and Docker.
---

# Pause & Resume

Pause suspends a running sandbox while keeping its `sandboxId`. Resume restores the sandbox to `Running` so your application can continue interacting with it.

::: tip Related Guides
- Want idle Fast Sandbox instances to pause and wake automatically on traffic? See [Auto-Pause & Wake-on-Access](/guides/auto-pause-wake).
- Want to clone new sandboxes from a running sandbox without stopping it? See [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots).
:::

## Runtime Support and State Preservation

Pause and resume share the same SDK, CLI, and Lifecycle API across backends, but what is preserved depends on the runtime:

| Capability | Fast Sandbox (`fsb-`) | Kubernetes (`BatchSandbox`) | Docker |
|---|---|---|---|
| **Compute released while paused** | Yes (microVM checkpointed) | Yes (Pod deleted after OCI push or verified workspace export) | No (`docker pause` freezes cgroup in place) |
| **Root filesystem** | Preserved | Preserved as an OCI image by default. [Workspace-only pause](#workspace-only-pause-on-kubernetes) saves only `/workspace`. | Preserved |
| **Running processes & memory** | Preserved | Restarted from image entrypoint (except opt-in [QEMU VMState](/guides/qemu-vmstate-snapshots)) | Preserved |
| **Environment variables** | Preserved | Preserved (from Pod template) | Preserved |
| **[Credential Vault](/guides/credential-vault) secrets** | Preserved (exported/imported across pause/resume) | Cleared (sidecar recreated) — re-inject after resume | Preserved while sidecar stays up |

## Resume lifetime

On Fast Sandbox, use `osb sandbox resume <sandbox-id> --timeout 1h --resume-timeout 60s` to set a new one-hour lifetime and wait up to one minute for readiness. The lifetime includes the time spent restoring the sandbox. Use a FastPath controller that supports resume deadlines. Omit `--timeout` to keep the runtime's default behavior. Docker and Kubernetes BatchSandbox reject an explicit lifetime.

## Pause and Resume a Sandbox

Keep two rules in mind when calling pause and resume:

1. **Pause is asynchronous (`202 Accepted`).** The sandbox transitions through `Running` → `Pausing` → `Paused` (or `Failed` on error). Wait until `status.state` reaches `Paused` before calling resume.
2. **Always use the new handle returned by `resume`.** Because a resumed sandbox may be scheduled onto a different Pod or node, its `execd` and ingress endpoints can change. SDK `resume` helpers automatically re-resolve endpoints, wait for health checks, and return a fresh `Sandbox` instance.

::: code-group

```python [Python]
import asyncio
import time
from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig

config = ConnectionConfig()
sandbox = await Sandbox.create("ubuntu:22.04", connection_config=config)

# 1. Request pause and wait until state reaches "Paused"
await sandbox.pause()
deadline = time.monotonic() + 120
while True:
    if time.monotonic() >= deadline:
        raise TimeoutError("Timed out waiting for sandbox to pause")
    info = await sandbox.get_info()
    if info.status.state == "Paused":
        break
    if info.status.state == "Failed":
        raise RuntimeError(f"Pause failed: {info.status.message}")
    await asyncio.sleep(1)

# 2. Resume returns a fresh connected handle; close the old handle
resumed = await Sandbox.resume(sandbox_id=sandbox.id, connection_config=config)
await sandbox.close()
sandbox = resumed
```

```ts [TypeScript]
import { ConnectionConfig, Sandbox } from "@alibaba-group/opensandbox";

const config = new ConnectionConfig();
let sandbox = await Sandbox.create({ connectionConfig: config, image: "ubuntu:22.04" });

// 1. Request pause and poll until state reaches "Paused"
await sandbox.pause();
const deadline = Date.now() + 120_000;
while (true) {
  if (Date.now() >= deadline) throw new Error("Timed out waiting for sandbox to pause");
  const info = await sandbox.getInfo();
  if (info.status.state === "Paused") break;
  if (info.status.state === "Failed") throw new Error(info.status.message);
  await new Promise((r) => setTimeout(r, 1000));
}

// 2. Resume returns a fresh handle with refreshed endpoints
const resumed = await sandbox.resume();
await sandbox.close();
sandbox = resumed;
```

```go [Go]
// 1. Request pause and poll until state reaches "Paused"
if err := sandbox.Pause(ctx); err != nil {
	return err
}
pauseCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
defer cancel()
for {
	info, err := sandbox.GetInfo(pauseCtx)
	if err != nil {
		return err
	}
	if info.Status.State == "Paused" {
		break
	}
	if info.Status.State == "Failed" {
		return fmt.Errorf("pause failed: %s", info.Status.Message)
	}
	select {
	case <-pauseCtx.Done():
		return pauseCtx.Err()
	case <-time.After(time.Second):
	}
}

// 2. Resume and wait for readiness
resumed, err := opensandbox.ResumeSandbox(ctx, config, sandbox.ID(), opensandbox.ReadyOptions{})
if err != nil {
	return err
}
defer resumed.Close()
```

```bash [CLI (osb)]
# 1. Request asynchronous pause
osb sandbox pause <sandbox-id>

# 2. Poll until status.state is "Paused"
osb sandbox get <sandbox-id> -o json

# 3. Resume and wait for readiness
osb sandbox resume <sandbox-id> --resume-timeout 60s
```

:::

Pause and resume can be repeated across multiple cycles. Each OCI-based cycle on Kubernetes commits a new generation tag (`snap-gen1`, `snap-gen2`, ...) and always restores from the latest successful snapshot.

## Constraints and Durability

- **Durability boundary (Kubernetes)**: With rootfs snapshots, writable rootfs changes become durable only after `status.state` reaches `Paused`. If a container crashes, is OOM-killed, or is evicted before a pause completes, uncommitted writable-layer changes are lost. Store data that must survive unexpected crashes in a persistent volume or external storage.
- **Mounted volumes**: Files inside mounted volumes follow the persistence of that volume and are excluded from the OCI rootfs snapshot.
- **Unsupported Kubernetes configurations (`409 Conflict`)**:
  - Rootfs pause on gVisor `BatchSandbox` workloads whose `RuntimeClass` handler is `runsc` or `runsc-*` (not compatible with containerd writable-snapshot commit).
  - Sandboxes created with [Scan Detection quarantine mode](/guides/scan-detection) enabled.
  - Direct `BatchSandbox` CRs with `spec.replicas != 1` (Lifecycle Server sandboxes always use `replicas: 1`).

## Workspace-only pause on Kubernetes

A single-replica, non-pooled BatchSandbox can save the ordinary `/workspace` directory to an object-storage-backed PVC on pause. Resume uses the original application image and an init container to restore the archive into a fresh volume mounted at `/workspace`. Each pause creates a new archive. Files elsewhere in the container and running processes are discarded when the Pod is released.

With `spec.workspacePause` configured, the controller archives files through Pod exec. This strategy does not require an OCI registry, the rootfs committer or its RuntimeClass check.

The application image must provide Python 3.12 or newer. Use a dedicated, writable PVC backed by a bucket or prefix accessible only to this sandbox. The CSI driver must support sequential writes, fsync and durable close.

**Shared server template.** Put the strategy and logical volume name in `batchsandbox_template_file`. The server uses `sandbox` as the application container name.

```yaml
spec:
  workspacePause:
    containerName: sandbox
    volumeName: checkpoints
```

**Per-sandbox create request.** Select the dedicated PVC for this sandbox and pass the mount in the SDK's `volumes` list. Set `claim_name` to the PVC provisioned for this sandbox.

```python
volumes = [
    Volume(
        name="checkpoints",
        pvc=PVC(claimName=claim_name, createIfNotExists=False, deleteOnSandboxTermination=False),
        mountPath="/mnt/opensandbox-checkpoints",
    )
]
```

For a directly managed BatchSandbox, add the strategy above and the following mount to the individual sandbox manifest. Replace `my-sandbox-bucket` with its dedicated claim.

```yaml
spec:
  template:
    spec:
      containers:
        - name: sandbox
          volumeMounts:
            - name: checkpoints
              mountPath: /mnt/opensandbox-checkpoints
      volumes:
        - name: checkpoints
          persistentVolumeClaim:
            claimName: my-sandbox-bucket
```

The archive supports regular files, directories and symbolic links. Absolute links into the workspace are stored as relative links. Links to external paths, such as a virtual environment’s interpreter, keep their link text. Their targets must exist in the resumed image. Restore creates symbolic links after extracting file contents. Sockets, FIFOs and devices fail capture with the entry name. Restore preserves ordinary Unix access bits and clears setuid and setgid bits. A root init container restores numeric owners and groups. With a non-root init container, new files use the ownership assigned by the filesystem.

Stop application writers before requesting pause. Use the existing pause and resume APIs. A failed export leaves the source Pod available for retry. On resume the init container verifies the archive digest before publishing the workspace. If this step fails, the init container can retry on the same volume. Once published, the workspace keeps subsequent edits if the init container runs again. A replacement Pod with a fresh volume restores from the active archive, so keep that archive for the lifetime of the sandbox. Inspect the init container logs if the volume or archive is unavailable. New objects use the prefix `<BatchSandbox UID>/` on the dedicated claim. While paused, inspect the internal `SandboxSnapshot`. Its `status.format` is `workspace-v1`, and `status.workspace` identifies the source Pod UID, container, volume, PVC, archive key and SHA-256. After resume, the Pod template annotations `sandbox.opensandbox.io/workspace-archive` and `sandbox.opensandbox.io/workspace-claim` identify the checkpoint required by replacement Pods. Preserve both references during transitions. To reclaim all completed and abandoned uploads safely, expire that UID prefix after the sandbox and its Pods have been deleted. Legacy flat archive keys remain readable. Do not apply an age-only expiration rule to a live sandbox.

Temporary API or exec connection errors and a source Pod waiting to run are retried with backoff within the snapshot’s configured commit timeout. Configuration errors and a nonzero exit from the archive helper fail the export and preserve the source Pod.

If `status.workspace.sha256` is missing or is not a 64-character hexadecimal digest, resume leaves the sandbox paused and reports `ResumeFailed` with reason `InvalidWorkspaceRestore`. Uppercase and lowercase hexadecimal digits are accepted.

New checkpoints record the uncompressed tar size in `status.workspace.sizeBytes`. The restore init container requests node-local ephemeral storage for the archive size plus the larger of 25% or 64 MiB of headroom. Its workspace `emptyDir` uses this budget unless the application has a larger storage request or an explicit storage limit. The controller respects an explicit limit and rejects a checkpoint larger than that limit before releasing the source Pod. Allow additional capacity for many small files and for writes after resume. Older checkpoints without size metadata keep their previous storage settings.

During restore, inspect the BatchSandbox’s `Progressing` condition for reason `WorkspaceRestoreRetrying` if the init container fails and Kubernetes retries it. The condition identifies the Pod and init container. The application image supplies the interpreter and the workload can write its PVC. The digest verifies stored bytes under that trust assumption.

Keep the pause strategy fixed once a workspace has been restored. To migrate back to rootfs, copy the live workspace to durable storage and start a new sandbox. If the requested strategy changes during an in-flight pause, the controller reports `WorkspaceConfigChanged` and retains the Pod and snapshot. Restore the original setting to finish the pending pause.

## Kubernetes Cluster Setup (Administrators)

Docker and Fast Sandbox require no extra snapshot flags on the OpenSandbox controller (see [Fast Sandbox Checkpoints](/architecture/fast-sandbox/checkpoints) for Fast Sandbox storage architecture). For OCI snapshots of Kubernetes `BatchSandbox` workloads, configure a registry on `opensandbox-controller` so node-local commit Jobs can push and pull rootfs snapshots.

### 1. Create registry credentials

Create `kubernetes.io/dockerconfigjson` Secrets in the sandbox namespace (a single Secret can be used for both push and pull if it has read/write permissions):

```bash
kubectl create secret docker-registry registry-snapshot-secret \
  --docker-server=registry.example.com \
  --docker-username=<username> \
  --docker-password=<password-or-token> \
  --namespace=<sandbox-namespace>
```

### 2. Configure the controller Helm values

Pass the snapshot settings to the standalone `opensandbox-controller` chart (or nest them under `opensandbox-controller.*` in the `opensandbox` umbrella chart):

```yaml
controller:
  snapshot:
    registry: "registry.example.com/sandboxes"
    snapshotPushSecret: "registry-snapshot-secret"
    resumePullSecret: "registry-snapshot-secret"
    commitJobTimeout: "10m"
```

| Helm Value (`controller.snapshot.*`) | Controller Flag | Default | Description |
|---|---|---|---|
| `registry` | `--snapshot-registry` | `""` | **Required.** OCI registry prefix for committed snapshot images. |
| `snapshotPushSecret` | `--snapshot-push-secret` | `""` | `dockerconfigjson` Secret in the sandbox namespace for pushing snapshots. |
| `resumePullSecret` | `--resume-pull-secret` | `""` | `dockerconfigjson` Secret injected into resumed Pods to pull snapshot images. |
| `imageCommitterImage` | `--image-committer-image` | chart tag / `image-committer:dev` | Image run by short-lived `<snapshot>-commit` Jobs on the source node. |
| `imageCommitterPullSecret` | `--image-committer-pull-secret` | `""` | Pull Secret for `imageCommitterImage` when hosted in a private registry. |
| `commitJobTimeout` | `--commit-job-timeout` | `"10m"` | Active deadline for commit Jobs. |
| `registryInsecure` | `--snapshot-registry-insecure` | `false` | Allow HTTP or self-signed TLS when pushing to the snapshot registry. |
| `containerdSocketPath` | `--containerd-socket-path` | `""` (`/var/run/containerd/containerd.sock`) | Host containerd socket mounted into commit Jobs. |
| `imageCommitterPodTemplate` | `--image-committer-pod-template-file` | `{}` / `""` | `PodTemplateSpec` overlay for commit Job Pods (for example, extra `env`, resources, or `serviceAccountName`). |
| `imageURITemplate` | `--snapshot-image-uri-template` | `""` | Optional Go `text/template` overriding the default image naming rule. |
| `excludeContainers` | `--snapshot-exclude-containers` | `[]` | Container names to skip during `SandboxSnapshot` commits, for example `["egress"]`. The flag takes a comma-separated list. An empty list excludes nothing. |

### Excluding sidecars

Set `--snapshot-exclude-containers` to a comma-separated list of sidecar names or use `controller.snapshot.excludeContainers` in Helm. The controller skips freezing and committing these sidecars, and resume keeps their current template images.

```yaml
controller:
  snapshot:
    excludeContainers: ["egress"]
```

For QEMU snapshots, the VM container cannot be excluded. For container snapshots, the controller protects the container named `sandbox` when present, or otherwise the first container in the snapshot source list. Because exclusions match container names globally across the cluster, avoid listing names used as workload containers in custom templates or pools. Wait for in-flight snapshots or pauses to complete before enabling or changing `excludeContainers`.

::: warning Excluding `egress`
Policy updates stored only in the `egress` writable layer are lost on resume. Persist them elsewhere or reapply them on restore.
:::

### Custom image names

By default, pause snapshots are pushed to `<registry>/<sandboxName>-<containerName>:snap-gen<N>` (Go template: <code v-pre>{{.Registry}}/{{.SandboxName}}-{{.ContainerName}}:{{.SnapshotTag}}</code>). Override `controller.snapshot.imageURITemplate` (`--snapshot-image-uri-template`) to customize repository layout or group tags by date:

```yaml
controller:
  snapshot:
    registry: registry.example.com/team
    imageURITemplate: '{{.Registry}}/snapshots-{{dateInZone "2006-01-02" .SnapshotCreationTime "UTC"}}:{{.SandboxName}}-{{.ContainerName}}-{{.SnapshotTag}}'
```

Available template fields: `.Registry`, `.Namespace`, `.SandboxName`, `.SnapshotName`, `.SnapshotUID`, `.SnapshotCreationTime` (supports `date "<GoLayout>" .SnapshotCreationTime` in controller-local `TZ` and `dateInZone "<GoLayout>" .SnapshotCreationTime "<ZoneOrOffset>"`), `.ContainerName` (`vmstate` for QEMU VM-state), `.SnapshotTag` (`snap-gen<N>`), and `.ArtifactKind` (`rootfs` or `vmstate`). Templates must render valid tagged OCI references without a digest and include an explicit registry host (otherwise Docker Hub normalization applies).

### Operational notes

- **Privileged committer image**: Each OCI-based pause spawns a node-pinned `<snapshotName>-commit` Job running as `UID 0` with host containerd socket access. Pin `imageCommitterImage` to a trusted image. If base images live in an HTTP or self-signed source registry, inject `SOURCE_IMAGE_REGISTRY_INSECURE=true` on the `commit` container via `imageCommitterPodTemplate`.
- **Registry retention**: Deleting a sandbox or `SandboxSnapshot` cleans up Kubernetes Jobs (`TTLSecondsAfterFinished: 300s`) but does not delete pushed `snap-gen<N>` tags from your OCI registry. Configure registry lifecycle retention rules externally.

## Troubleshooting (Kubernetes)

Inspect internal snapshot progress in the sandbox namespace. For OCI snapshots, also check the commit Job logs.

```bash
kubectl get sandboxsnapshot -n <namespace>
# NAME                 PHASE     SANDBOX      AGE
# my-sandbox-pause-1   Succeed   my-sandbox   2m

kubectl describe sandboxsnapshot <snapshot-name> -n <namespace>
kubectl get job -n <namespace> -l sandbox.opensandbox.io/sandbox-snapshot-name=<snapshot-name>
kubectl logs -n <namespace> job/<snapshot-name>-commit
```

| Symptom | Common Cause | Resolution |
|---|---|---|
| `SandboxSnapshot` fails immediately (`RegistryNotConfigured` or Secret error) | Missing `controller.snapshot.registry`, missing `--snapshot-push-secret` in the sandbox namespace, or Secret type is `Opaque` instead of `kubernetes.io/dockerconfigjson` | Set `registry` on the controller and recreate the Secret with `kubectl create secret docker-registry` in `<namespace>`, then retry `pause`. |
| Snapshot stuck in `Committing` or commit Job times out | Node cannot reach the OCI registry, TLS certificate is untrusted by the committer, or registry credentials are invalid (`unauthorized`) | Check `kubectl logs job/<snapshot-name>-commit`; verify node-to-registry connectivity and Secret credentials. |
| Commit Job fails to pull `image-committer` (`ImagePullBackOff`) | `imageCommitterImage` is in a private registry without pull credentials | Set `controller.snapshot.imageCommitterPullSecret` in the sandbox namespace. |
| Sandbox reaches `Resuming` but Pod fails with `ErrImagePull` | Missing or invalid `--resume-pull-secret`, or node kubelet/containerd does not trust the snapshot registry TLS certificate | Configure `controller.snapshot.resumePullSecret` in `<namespace>` and ensure node runtime TLS trust is configured for the registry. |
| A Kubernetes BatchSandbox enters `Failed` during resume | The replacement Pod could not start, for example because the snapshot image was unavailable. | After correcting the cause, call `resume` again if the BatchSandbox has `ResumeFailed=True`. The server returns HTTP 409 if the controller recorded a terminal Pod failure or the sandbox failed outside resume. |
