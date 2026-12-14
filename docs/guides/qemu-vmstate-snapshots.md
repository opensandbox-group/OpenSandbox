---
title: QEMU VMState Snapshots
description: Preserve QEMU guest memory, vCPU, and disk state across Kubernetes BatchSandbox pause and resume.
---

# QEMU VMState Snapshots

::: warning Experimental
`qemu-v1` VMState snapshotting is experimental. It currently supports **pause and resume of the same `BatchSandbox`** (both standalone and detached from a `Pool`). Cloning new sandboxes via the public snapshot API does not yet restore QEMU VMState.
:::

Standard Kubernetes `BatchSandbox` [Pause & Resume](/guides/pause-resume) commits only the container root filesystem, so processes restart on resume. For workloads running a QEMU guest inside a normal `runc` container (without a virtualized `RuntimeClass`), opting into `qemu-v1` exports live QEMU guest RAM, vCPU, and emulated device state alongside the container rootfs.

Once the workload image and Pod template follow the contract below, callers invoke the standard `pause` and `resume` SDK, CLI, or HTTP operations with no special request parameters.

## What Is Saved

| State | How It Is Stored |
|---|---|
| Outer container rootfs | Committed as an OCI rootfs snapshot image |
| Writable guest `qcow2` overlay | Captured inside the rootfs snapshot image (must **not** reside under a Kubernetes volume mount) |
| Guest RAM, vCPU, and emulated device state | Zstd-compressed QMP migration stream pushed as a separate VMState OCI image |
| Immutable guest base image | Read from the original image layer or a read-only volume |
| Mounted PVCs, `hostPath`, cloud disks, external network peers | Not captured by OpenSandbox |

Both OCI artifacts are recorded by immutable manifest digest on the internal `SandboxSnapshot` status; resume never relies on mutable tags. Companion processes outside QEMU in the outer `runc` container restart from the Pod template on resume.

## 1. Prepare the QEMU Workload Image

QEMU VMState support relies on a contract between your container entrypoint and the OpenSandbox snapshot worker:

### Declare Pod template annotations

Add the checkpoint annotations to `BatchSandbox.spec.template.metadata` (or `Pool.spec.template.metadata` for pooled sandboxes):

```yaml
annotations:
  sandbox.opensandbox.io/checkpoint-provider: qemu
  sandbox.opensandbox.io/qemu-container: qemu
  sandbox.opensandbox.io/qemu-qmp-socket: /run/qemu/qmp.sock
  sandbox.opensandbox.io/qemu-launch-manifest: /run/qemu/launch.json
  # Optional: pin resume to nodes labeled sandbox.opensandbox.io/qemu-node-class=shenlong-v1
  sandbox.opensandbox.io/qemu-required-node-class: shenlong-v1
```

| Annotation | Required | Purpose |
|---|---|---|
| `sandbox.opensandbox.io/checkpoint-provider` | Yes | Must be `qemu`. |
| `sandbox.opensandbox.io/qemu-container` | Yes | Name of the Pod container running QEMU. |
| `sandbox.opensandbox.io/qemu-qmp-socket` | Yes | Clean absolute container path of the QMP Unix socket. |
| `sandbox.opensandbox.io/qemu-launch-manifest` | Yes | Clean absolute container path of the OpenSandbox launch manifest. |
| `sandbox.opensandbox.io/qemu-required-node-class` | No | Restricts resume scheduling to nodes carrying the matching `sandbox.opensandbox.io/qemu-node-class` label. |

### Write the launch manifest at startup

Before the Pod reports Ready, your entrypoint must atomically write (write to `.tmp` then `mv`) a JSON manifest generated from the exact effective QEMU launch parameters:

```json
{
  "formatVersion": "qemu-v1",
  "architecture": "amd64",
  "qemuVersion": "6.2.0",
  "machineType": "pc-q35-6.2",
  "cpuModel": "host",
  "vcpus": 2,
  "memoryBytes": 536870912,
  "qemuConfigDigest": "sha256:...",
  "disks": [
    {
      "id": "osdisk",
      "overlayPath": "/vm/state.qcow2",
      "capture": "rootfs"
    }
  ]
}
```

- **Versioned machine & digest**: Use an explicit versioned `machineType` (such as `pc-q35-6.2`), set `qemuVersion` to the running binary's version (verified via QMP), and compute `qemuConfigDigest` deterministically from machine, CPU, memory, firmware, disk, network, and device flags (excluding transient PIDs or timestamps). Using `cpuModel: "host"` requires homogeneous restore nodes (use `qemu-required-node-class` on heterogeneous clusters).
- **Writable overlays in rootfs**: Every disk with `capture: "rootfs"` must live in the container's writable rootfs, never under any `volumeMount` (`emptyDir`, PVC, `hostPath`, or projected volume). User `initContainers` run again on resume and must not overwrite restored overlay files.
- **No unsolicited QMP `cont`**: During pause, workload supervisors must not resume QEMU over QMP or restart the QEMU process after migration completes while the source Pod is being terminated.

### Expose QMP and handle `-incoming` on resume

Start QEMU with the declared QMP Unix socket, and inspect `OPENSANDBOX_RESTORE_MODE` to consume the injected migration stream on resume:

```bash
qemu_args+=(
  -qmp "unix:/run/qemu/qmp.sock,server=on,wait=off"
)

if [[ "${OPENSANDBOX_RESTORE_MODE:-}" == "qemu-v1" ]]; then
  test -x "$OPENSANDBOX_VMSTATE_DIR/vmstate-loader"
  qemu_args+=(
    -incoming
    "exec:$OPENSANDBOX_VMSTATE_DIR/vmstate-loader stream --dir $OPENSANDBOX_VMSTATE_DIR"
  )
fi
```

See the [reference E2E entrypoint](https://github.com/opensandbox-group/OpenSandbox/blob/main/kubernetes/test/e2e_qemu/testdata/entrypoint.sh) for a complete script building both `launch.json` and the QEMU command line from one set of variables.

## 2. Cluster Setup (Administrators)

There is no separate QEMU feature flag in Helm — configure standard [Kubernetes snapshot settings](/guides/pause-resume#kubernetes-cluster-setup-administrators) on `opensandbox-controller`, with these additional requirements:

1. **Node & admission requirements**:
   - Worker nodes must expose `/dev/kvm` to QEMU workload containers.
   - Cluster Pod Security / admission policies must allow the controller's node-pinned `<snapshot>-commit` Job to use the host PID namespace, `SYS_PTRACE`, and the host containerd runtime directory.
2. **Compatible controller & committer images**: Ensure both `opensandbox-controller` and `controller.snapshot.imageCommitterImage` support `qemu-v1`, and ensure the `SandboxSnapshot` CRD from `manifests/charts/base` includes `status.virtualMachine`.
3. **Registry security & capacity**: VMState images contain compressed guest RAM (which may hold sensitive runtime secrets). Enforce strict registry RBAC, encryption, and retention policies, and size registry storage for compressed guest memory artifacts. Image names follow `<registry>/<sandbox>-vmstate:<tag>` (or [`--snapshot-image-uri-template`](/guides/pause-resume#custom-image-names) with `ContainerName` and `ArtifactKind` set to `vmstate`).

To run the automated KVM/Kind validation suite locally on Linux, see [`kubernetes/test/e2e_qemu`](https://github.com/opensandbox-group/OpenSandbox/tree/main/kubernetes/test/e2e_qemu) (`cd kubernetes && make test-e2e-qemu`).

## Troubleshooting

Inspect snapshot status and commit Job logs first:

```bash
kubectl -n <namespace> get sandboxsnapshot <name> -o yaml
kubectl -n <namespace> get job,pod -l sandbox.opensandbox.io/sandbox-snapshot-name=<name>
kubectl -n <namespace> logs job/<commit-job-name> --all-containers
```

| Symptom | Check and Resolution |
|---|---|
| `InvalidCheckpointContract` | Verify all four required annotations exist on the Pod template, point to an existing container, and use clean absolute paths. |
| Launch manifest read or decode failure | Exec into the QEMU container and confirm the entrypoint writes valid JSON atomically before reporting Ready. |
| QMP probe failure | Confirm QEMU started with `-qmp unix:<path>,server=on,wait=off` and no supervisor deleted or replaced the socket. |
| `qemuVersion` mismatch | Generate `qemuVersion` dynamically at container startup rather than hardcoding it into the image. |
| Writable disk rejected | Move `capture: "rootfs"` qcow2 overlays out of any `volumeMount` or `volumeDevice` path. |
| Snapshot Job blocked by admission | Allow the `image-committer` Job identity to request host PID, `SYS_PTRACE`, and host containerd mounts. |
| QEMU exits while reading `-incoming` | Ensure QEMU machine type, CPU model, vCPU count, RAM size, firmware, and device flags on resume match capture exactly. |
| Resumed Pod stays `Pending` | Check `/dev/kvm` availability and confirm nodes carry `sandbox.opensandbox.io/qemu-node-class` matching `qemu-required-node-class`. |
