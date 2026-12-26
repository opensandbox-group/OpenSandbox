---
title: Fast Sandbox Volumes
description: Experimental persistent ext4 virtio-blk volumes for Fast Sandbox microVMs — usage patterns, durability and concurrency guarantees, and platform constraints.
---

# Fast Sandbox Volumes

::: warning Experimental Capability
Persistent `virtio-blk` volume support on Fast Sandbox is **experimental**. Helm/server settings and `Volume.pvc` API semantics may change in future releases.
:::

Fast Sandbox (`fsb-`) microVMs support persistent workspaces and shared read-only datasets through `CreateSandboxRequest.volumes[]` using the `Volume.pvc` backend. Each claim is backed by a sparse `ext4` disk image on a cluster-shared filesystem and hot-attached to the Firecracker microVM over VirtIO-PCI `virtio-blk` (see [Fast Sandbox Storage Architecture](/architecture/fast-sandbox/storage#persistent-shared-filesystem-volumes-virtio-blk)).

::: info Cluster Prerequisite
Attaching `volumes` to a Fast Sandbox instance requires a **volume-enabled Firecracker `SandboxPool`** and a **VirtIO-PCI-enabled template** (or a [`rootfsOnly` snapshot](/guides/rootfs-only-snapshots) captured from one). Ask your cluster administrator to complete [Fast Sandbox Volume Store Setup](/guides/fast-sandbox-volume-setup) first.
:::

## Lifecycle Modes

`Volume.pvc` supports three lifecycle patterns within your authenticated tenant namespace:

| Mode | `createIfNotExists` | `deleteOnSandboxTermination` | Behavior & Use Case |
|---|---|---|---|
| **Auto-provision & persist** *(default)* | `true` | `false` | Creates and formats the volume on first use, then retains it after the sandbox terminates so later sandboxes can re-attach the same `claimName`. |
| **Attach existing only** | `false` | `false` *(ignored)* | Requires the `claimName` to exist already (`404 VOLUME::PVC_NOT_FOUND` if missing) and never deletes it on termination. Ideal for pre-seeded datasets or strict two-step workflows. |
| **Auto-provision & clean up** | `true` | `true` | Creates a fresh volume for this sandbox and deletes it automatically when the sandbox is killed or expires (only when this request created the volume and no active `ReadOnlyMany` readers remain). |

## Quick Start

### 1. Mount a persistent read-write workspace (`ReadWriteOnce`)

Create a sandbox from a VirtIO-PCI template with a persistent `Volume.pvc` workspace, write files inside the mounted `ext4` filesystem, terminate the sandbox, and re-attach the same `claimName` from a new sandbox:

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

# First sandbox: auto-create a 5Gi persistent workspace under /mnt/workspace
writer = await Sandbox.create_from_template(
    "<pci-template-id>",
    timeout=timedelta(minutes=30),
    volumes=[
        Volume(
            name="workspace",
            pvc=PVC(
                claim_name="agent-workspace-01",
                storage="5Gi",
                storage_class="fsb-blk",
            ),
            mount_path="/mnt/workspace",
        )
    ],
    connection_config=config,
)
try:
    await writer.commands.run("git init /mnt/workspace/repo && echo 'hello' > /mnt/workspace/repo/README.md")
finally:
    await writer.destroy()

# Second sandbox: re-attach the existing volume and read persisted files
reader = await Sandbox.create_from_template(
    "<pci-template-id>",
    timeout=timedelta(minutes=30),
    volumes=[
        Volume(
            name="workspace",
            pvc=PVC(
                claim_name="agent-workspace-01",
                create_if_not_exists=False,
            ),
            mount_path="/mnt/workspace",
        )
    ],
    connection_config=config,
)
try:
    result = await reader.commands.run("cat /mnt/workspace/repo/README.md")
    print(result.logs.stdout[0].text)
finally:
    await reader.destroy()
```

```bash [CLI (osb)]
cat > volumes.json <<'EOF'
[
  {
    "name": "workspace",
    "mountPath": "/mnt/workspace",
    "pvc": {
      "claimName": "agent-workspace-01",
      "storage": "5Gi",
      "storageClass": "fsb-blk",
      "createIfNotExists": true,
      "deleteOnSandboxTermination": false
    }
  }
]
EOF

osb sandbox create \
  --template <pci-template-id> \
  --timeout 30m \
  --volumes-file volumes.json
```

:::

::: tip SDK Surface Note
`osb sandbox create --template ... --volumes-file ...` and the Python SDK (`Sandbox.create_from_template(..., volumes=...)` and `Sandbox.create(snapshot_id=..., volumes=...)`) pass `volumes` directly. In TypeScript, Go, Kotlin, and C#, pass `volumes` through snapshot `create` or the low-level `LifecycleClient` (`CreateSandboxRequest`). To target a non-default volume-enabled pool, include `extensions={"poolRef": "<volume-pool-name>"}` on template creates.
:::

### 2. Share a read-only dataset across multiple sandboxes (`ReadOnlyMany`)

Once a writer sandbox terminates, any number of sandboxes in the same namespace can mount that `claimName` concurrently with `accessModes: ["ReadOnlyMany"]` and `readOnly: true`:

```python
dataset_mount = Volume(
    name="shared-dataset",
    pvc=PVC(
        claim_name="corpus-v1",
        create_if_not_exists=False,
        access_modes=["ReadOnlyMany"],
    ),
    mount_path="/mnt/corpus",
    read_only=True,
)

sbx_a = await Sandbox.create_from_template("<pci-template-id>", timeout=timedelta(minutes=30), volumes=[dataset_mount], connection_config=config)
sbx_b = await Sandbox.create_from_template("<pci-template-id>", timeout=timedelta(minutes=30), volumes=[dataset_mount], connection_config=config)
try:
    await sbx_a.commands.run("ls /mnt/corpus")
    await sbx_b.commands.run("ls /mnt/corpus")
finally:
    await sbx_a.destroy()
    await sbx_b.destroy()
```

### 3. Share one drive across multiple `subPath` directories

Multiple `Volume` entries referencing the same `claimName` with different `subPath`s share a single `virtio-blk` drive (counting as **1** toward the 8-drive per-sandbox limit):

```python
volumes = [
    Volume(
        name="cache-pip",
        pvc=PVC(claim_name="build-cache", storage="10Gi"),
        mount_path="/mnt/cache/pip",
        sub_path="pip",
    ),
    Volume(
        name="cache-npm",
        pvc=PVC(claim_name="build-cache", storage="10Gi"),
        mount_path="/mnt/cache/npm",
        sub_path="npm",
    ),
]
```

### 4. Restore a `rootfsOnly` snapshot with volumes (including `WORKDIR`)

[`rootfsOnly` snapshots](/guides/rootfs-only-snapshots) cold-boot a fresh guest kernel and mount attached volumes *before* `cd <WORKDIR>` and `ENTRYPOINT` run, allowing a volume to be mounted directly onto the workload's `WORKDIR`:

```python
restored = await Sandbox.create(
    snapshot_id="<rootfs-only-snapshot-id>",
    inherit_snapshot_resources=True,
    timeout=timedelta(minutes=30),
    volumes=[
        Volume(
            name="app-workdir",
            pvc=PVC(claim_name="agent-workspace-01", create_if_not_exists=False),
            mount_path="/srv/app",
        )
    ],
    connection_config=config,
)
try:
    await restored.commands.run("pwd && ls -la")
finally:
    await restored.destroy()
```

## Guarantees

- **Native Linux `ext4` POSIX semantics**: Volumes mount inside the guest as real `ext4` block filesystems (`/dev/vd[b-z]`) with full POSIX fidelity — `inotify` ([Filesystem Watch](/guides/filesystem-watch)), `mmap(MAP_SHARED)`, SQLite WAL locking, hardlinks (`uv`, `pip`, `pnpm`, `git`), Unix sockets, and `chmod` / `chown`.
- **Zero guest memory tax and zero credential exposure**: Shared-filesystem mounts stay on the host. No FUSE daemon runs inside the microVM, no guest RAM is consumed, and no storage credentials enter the sandbox or require egress allowlist rules.
- **Explicit durability tiers (`PVC.storageClass`)**:
  - **`"fsb-blk"`** *(default when omitted, `null`, or `""`)*: Buffers block I/O in page cache for high small-file throughput while flushing guest and host buffers cleanly on `Pause`, `DELETE`, and TTL expiry. Data written before a clean `Pause` or termination is durable across nodes on subsequent `Resume` or re-attach.
  - **`"fsb-blk-sync"`**: Passes every guest `fsync` / `fdatasync` through to the host shared filesystem during execution (Firecracker `cache_type=Writeback`, distinct from JuiceFS's host `--writeback` flag). Use this for embedded transactional databases that need per-commit crash durability against abrupt host power loss, at higher small-file write latency.
- **Cluster-wide mutual exclusion and cross-node `Pause → Resume`**: Control-plane claim tracking and data-plane file-lock fencing enforce single-writer `RWO` and multi-reader `ROX` isolation across `Running` and `Paused` sandboxes (`409 VOLUME::IN_USE` on conflict), and preserve filesystem state seamlessly across cross-node `Pause → Resume`.
- **Tenant namespace isolation**: `claimName` resolution is strictly scoped to your authenticated tenant's Kubernetes namespace.

## Constraints and Limits

- **`Volume.pvc` only**: `Volume.host` and `Volume.ossfs` return `400 FSB::API_NOT_SUPPORTED`.
- **VirtIO-PCI templates only**: Both [OCI/OverlayBD](/guides/oci-templates) and Native S3 templates are supported once built with VirtIO-PCI (`sandbox.fast.io/pci-enabled=true`). Legacy MMIO templates return `400 FSB::API_NOT_SUPPORTED`.
- **Golden-template `WORKDIR` non-overlap**: On `templateId` creates, `mountPath` must not overlap the active `WORKDIR` or open file paths of processes already running in the prewarmed golden image. Mount at a dedicated path (such as `/mnt/workspace`), or boot from a `rootfsOnly` snapshot when `WORKDIR` itself must live on the volume.
- **Naming rules**: `Volume.name` and `PVC.claimName` must be valid single **DNS labels** (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, lowercase alphanumeric and hyphens, **no dots**, max 63 characters).
- **Fixed capacity (`64Mi`–`1024Gi`)**: `PVC.storage` must be between `64Mi` and `1024Gi` in whole MiB increments (default: server's `storage.volume_default_size`, typically `"1Gi"`). Provisioned capacity is immutable (no online resize): requesting a size larger than an existing volume returns `400 VOLUME::CAPACITY_MISMATCH`; omitting `storage` or specifying an equal/smaller size attaches at the existing capacity.
- **Up to 8 unique drives per sandbox**: At most **8** distinct `claimName`s per sandbox. Multiple entries sharing one `claimName` must use matching `createIfNotExists`, `deleteOnSandboxTermination`, `storageClass`, and explicit `storage` values.
- **No `ReadWriteMany` (`RWX`)**: `"ReadWriteMany"` is rejected (`400`), and `"ReadOnlyMany"` requires `readOnly: true` on every mount of that claim.
- **`Paused` sandboxes hold claims**: A `Paused` sandbox keeps its `RWO`/`ROX` claim until resumed and terminated, or deleted while paused.
- **Snapshot boundaries**: `mode: "full"` snapshots are rejected on volume-backed sandboxes (`409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`), and passing `volumes` when restoring a `full` snapshot returns `400 FSB::API_NOT_SUPPORTED`. `mode: "rootfsOnly"` snapshots are supported and capture **only the root filesystem** (mounted volume data stays independently in the volume claim).
- **Reserved `mountPath`s and traversal protection**: Mounting at `/` or under `/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, or `/.fast` returns `400`. `subPath` must be relative without `..`, and symlink traversal is rejected along both `mountPath` and `subPath`.

## Error Reference

| HTTP Status | Error Code | Typical Cause & Resolution |
|---|---|---|
| `400` | `FSB::API_NOT_SUPPORTED` | Target `SandboxPool` lacks volumes support, template was built without VirtIO-PCI, `host`/`ossfs` backend was used, or `volumes` was passed on a `full` snapshot restore. |
| `400` | `SANDBOX::INVALID_PARAMETER` | Invalid DNS-label `claimName`, unsupported `storageClass` (expected `"fsb-blk"` or `"fsb-blk-sync"`), `ReadWriteMany`, `ReadOnlyMany` with `readOnly: false`, > 8 unique claims, reserved/duplicate `mountPath`, or conflicting flags across shared `claimName` entries. |
| `400` | `VOLUME::DUPLICATE_NAME` | Two `volumes[]` entries in the same request reuse the same `Volume.name`. |
| `400` | `VOLUME::CAPACITY_MISMATCH` | `storage` is outside `64Mi`–`1024Gi`, not a whole MiB multiple, conflicts across entries for the same `claimName`, or exceeds an existing volume's provisioned capacity. |
| `404` | `VOLUME::PVC_NOT_FOUND` | `createIfNotExists: false` was set and no volume named `claimName` exists in the tenant's namespace. |
| `409` | `VOLUME::IN_USE` | Another `Running` or `Paused` sandbox holds an incompatible `ReadWriteOnce` or `ReadOnlyMany` claim on `claimName`. Wait for or delete the holder, or use a distinct `claimName`. |
| `409` | `SNAPSHOT::RUNTIME_PREFLIGHT_FAILED` | Attempted to create a `mode: "full"` snapshot from a sandbox with attached volumes; use `mode: "rootfsOnly"` instead. |
