---
title: Fast Sandbox Volumes
description: Experimental persistent ext4 virtio-blk volumes for Fast Sandbox microVMs — usage patterns, durability and concurrency guarantees, and platform constraints.
---

# Fast Sandbox Volumes

::: warning Experimental Capability
Persistent `virtio-blk` volume support on Fast Sandbox is **experimental**. Cluster configuration keys (`runtime.volumeStore`, `SandboxPool` environment variables, `template_pci_enabled`) and API semantics (`Volume.pvc` mapping, `storageClass` tiers, lifecycle and snapshot rules) may change in future releases without strict backward-compatibility guarantees.
:::

Fast Sandbox (`fsb-`) microVMs support persistent workspaces and shared read-only datasets through the standard `CreateSandboxRequest.volumes[]` API using the `Volume.pvc` backend. Under the hood, each claim is backed by a sparse `ext4` disk image on a cluster-shared filesystem and hot-attached to the Firecracker microVM over VirtIO-PCI `virtio-blk` (see [Fast Sandbox Storage Architecture](/architecture/fast-sandbox/storage#persistent-shared-filesystem-volumes-virtio-blk)).

::: info Cluster Prerequisite
Attaching `volumes` to a Fast Sandbox instance requires a **volume-enabled Firecracker `SandboxPool`** and a **VirtIO-PCI-enabled template** (or a [`rootfsOnly` snapshot](/guides/rootfs-only-snapshots) captured from one). Ask your cluster administrator to complete [Fast Sandbox Volume Store Setup](/guides/fast-sandbox-volume-setup) before creating volume-backed sandboxes.
:::

## Lifecycle Modes

`Volume.pvc` supports three lifecycle patterns within your authenticated tenant namespace:

| Mode | `createIfNotExists` | `deleteOnSandboxTermination` | Behavior & Use Case |
|---|---|---|---|
| **Auto-provision & persist** *(default)* | `true` | `false` | Creates and formats the volume on first use, then retains it after the sandbox terminates so later sandboxes can re-attach the same `claimName`. |
| **Attach existing only** | `false` | `false` *(ignored)* | Requires the `claimName` to exist already (`404 VOLUME::PVC_NOT_FOUND` if missing) and never deletes it on termination. Ideal for pre-seeded datasets or strict two-step workflows. |
| **Auto-provision & clean up** | `true` | `true` | Creates a fresh volume for this sandbox and deletes it automatically when the sandbox is killed or expires (provided this request created the volume and no active `ReadOnlyMany` readers remain). |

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
    await writer.kill()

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
    await reader.kill()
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

```bash [HTTP (cURL)]
curl -sS -X POST "http://localhost:8080/v1/sandboxes" \
  -H "OPEN-SANDBOX-API-KEY: $OPEN_SANDBOX_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "templateId": "<pci-template-id>",
    "timeout": 1800,
    "volumes": [
      {
        "name": "workspace",
        "mountPath": "/mnt/workspace",
        "pvc": {
          "claimName": "agent-workspace-01",
          "storage": "5Gi",
          "storageClass": "fsb-blk"
        }
      }
    ]
  }'
```

:::

::: tip SDK Surface Note
`POST /v1/sandboxes`, `osb sandbox create --template ... --volumes-file ...`, and the Python SDK (`Sandbox.create_from_template(..., volumes=...)` and `Sandbox.create(snapshot_id=..., volumes=...)`) pass `volumes` directly. In TypeScript, Go, Kotlin, and C#, pass `volumes` through snapshot `create` or the low-level `LifecycleClient` (`CreateSandboxRequest`). To target a non-default volume-enabled pool, include `extensions={"poolRef": "<volume-pool-name>"}` on template creates.
:::

### 2. Share a read-only dataset across multiple sandboxes (`ReadOnlyMany`)

Once a volume has been populated and its writer sandbox has terminated, any number of sandboxes in the same namespace can mount that `claimName` concurrently by requesting `accessModes: ["ReadOnlyMany"]` with `readOnly: true`:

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
```

### 3. Share one drive across multiple `subPath` directories

Multiple `Volume` entries in the same create request can reference the same `claimName` with different `subPath`s. Fast Sandbox attaches a single `virtio-blk` drive and bind-mounts each subdirectory inside the guest (counting as **1** drive toward the 8-drive per-sandbox limit):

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

[`rootfsOnly` snapshots](/guides/rootfs-only-snapshots) cold-boot a fresh guest kernel and mount attached volumes via an early PID 1 boot barrier *before* `cd <WORKDIR>` and `ENTRYPOINT` run. Unlike prewarmed golden-template creates, `rootfsOnly` restores allow mounting a volume directly onto the workload's `WORKDIR`:

```python
restored = await Sandbox.create(
    snapshot_id="<rootfs-only-snapshot-id>",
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
```

## Guarantees

Fast Sandbox volumes provide the following runtime commitments:

- **Native Linux `ext4` POSIX semantics**: Volumes are mounted by the guest Linux kernel as real `ext4` filesystems (`/dev/vd[b-z]`), not emulated network or userspace FUSE mounts. Workloads get native kernel VFS performance and full POSIX fidelity — including `inotify` ([Filesystem Watch](/guides/filesystem-watch)), `mmap(MAP_SHARED)`, SQLite WAL locking, hardlinks (`uv`, `pip`, `pnpm`, `git`), Unix domain sockets, and standard file permissions (`chmod` / `chown`).
- **Zero guest memory tax and zero credential exposure**: Storage mounts live outside the microVM on the host. No FUSE daemon runs inside the guest, no RAM is deducted from your sandbox's memory limit, and no object-storage or NAS credentials ever enter the sandbox or require egress allowlist rules.
- **Explicit durability tiers (`PVC.storageClass`)**:
  - **`"fsb-blk"`** *(default when omitted, `null`, or `""`)*: Runs the block drive in page-cache mode for high small-file metadata throughput while enforcing explicit guest `FIFREEZE` / `syncfs` and host `fdatasync` + page-cache invalidation barriers on clean `Pause` and sandbox termination (`DELETE` or TTL expiry). Data committed before a clean `Pause` or `DELETE` is durable across nodes on subsequent `Resume` or re-attach.
  - **`"fsb-blk-sync"`**: Runs the block drive in `Writeback` mode so guest `fsync` / `fdatasync` syscalls flush through to the host shared filesystem during execution. Choose `"fsb-blk-sync"` for embedded transactional databases that require per-transaction durability against abrupt host kernel panics, trading off higher small-file write latency.
- **Cluster-wide `ReadWriteOnce` / `ReadOnlyMany` mutual exclusion**: Control-plane claim tracking and data-plane file-lock fencing guarantee that an `RWO` volume has at most one active or paused writer across the cluster, and an `ROX` volume cannot be opened for writing while any active or paused reader holds it. Conflicting requests fail immediately with `409 VOLUME::IN_USE` without corrupting filesystem state.
- **Cross-node `Pause → Resume` continuity**: Pausing a volume-backed sandbox flushes dirty guest and host buffers cleanly; resuming on a different worker node re-attaches the same underlying volume image with filesystem state intact.
- **Tenant namespace isolation**: `claimName` resolution is strictly scoped to your authenticated tenant's Kubernetes namespace.

## Constraints and Limits

Plan your integration around these enforced boundaries:

- **`Volume.pvc` only**: `Volume.host` and `Volume.ossfs` are rejected on Fast Sandbox (`400 SANDBOX::FSB_UNSUPPORTED`).
- **VirtIO-PCI templates only**: Both [OCI/OverlayBD](/guides/oci-templates) and Native S3 templates are supported, but the template must have been built with VirtIO-PCI enabled (`sandbox.fast.io/pci-enabled=true`). Attaching `volumes` to a legacy MMIO template fails fast with `400 SANDBOX::FSB_UNSUPPORTED` — rebuild the template after your administrator enables VirtIO-PCI builds.
- **Golden-template `WORKDIR` non-overlap**: On `templateId` creates, the template's processes are already running when drives hot-attach, so `mountPath` **must not** overlap the active working directory (`WORKDIR`) or open file paths of running processes in the golden image (the guest mount agent inspects `/proc/*/cwd` and `/proc/*/fd` and fails closed on overlap). Mount volumes at a dedicated path such as `/mnt/workspace`, or boot from a `rootfsOnly` snapshot when `WORKDIR` itself must reside on the volume.
- **Naming rules**: Both `Volume.name` and `PVC.claimName` must be valid single **DNS labels** (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, lowercase alphanumeric and hyphens, **no dots**, max 63 characters).
- **Capacity bounds and immutability**: `PVC.storage` must be between **`64Mi`** and **`1024Gi`** (`1Ti`) in whole MiB increments (defaults to the server's `storage.volume_default_size`, typically `"1Gi"`). Once a volume is created, its capacity is **fixed** (no online resize): re-attaching an existing volume with a `storage` value larger than its provisioned size returns `400 VOLUME::CAPACITY_MISMATCH`, while omitting `storage` or specifying an equal/smaller size attaches the volume at its existing capacity.
- **Up to 8 unique drives per sandbox**: A sandbox may attach at most **8** distinct `claimName`s. Multiple `Volume` entries sharing the same `claimName` (via different `subPath`s) count as a single drive, and must specify matching `createIfNotExists`, `deleteOnSandboxTermination`, `storageClass`, and explicit `storage` values (`400` on conflict).
- **No `ReadWriteMany` (`RWX`)**: Concurrent multi-VM read-write access to a single `ext4` block image would corrupt filesystem metadata; `"ReadWriteMany"` is rejected with `400`, and `"ReadOnlyMany"` requires `readOnly: true` on every mount of that claim.
- **`Paused` sandboxes hold their volume claims**: A `Paused` sandbox retains its `RWO` or `ROX` reservation so its restored guest memory and mounted `ext4` superblock remain consistent on `Resume`. Another sandbox cannot acquire a conflicting claim on that `claimName` (`409 VOLUME::IN_USE`) until the paused holder resumes and terminates, or is deleted directly while paused.
- **Snapshot boundaries**:
  - `mode: "full"` snapshots are **not supported** on sandboxes with attached volumes: calling `POST /v1/sandboxes/{id}/snapshots` (`mode: "full"`) returns `409 SNAPSHOT::RUNTIME_PREFLIGHT_FAILED`, and passing `volumes` when restoring a `full` snapshot returns `400 SANDBOX::FSB_UNSUPPORTED`.
  - `mode: "rootfsOnly"` snapshots **are supported**, but capture **only the root filesystem** — data inside mounted `Volume.pvc` volumes is excluded from the snapshot artifact and continues living independently in the volume claim.
- **Reserved guest `mountPath`s and path traversal protection**: Mounting at `/` or under `/proc`, `/sys`, `/dev`, `/run`, `/opt/opensandbox`, or `/.fast` is rejected with `400`. `subPath` must be a relative path without `..`, and the guest mount agent rejects symlink traversal along both `mountPath` and `subPath` components.

## Error Reference

| HTTP Status | Error Code | Typical Cause & Resolution |
|---|---|---|
| `400` | `SANDBOX::FSB_UNSUPPORTED` | Target `SandboxPool` does not have volumes enabled, template was built without VirtIO-PCI, `host`/`ossfs` backend was used, or `volumes` was passed on a `full` snapshot restore. |
| `400` | `SANDBOX::INVALID_PARAMETER` | Invalid DNS-label `claimName`, unsupported `storageClass` (expected `"fsb-blk"` or `"fsb-blk-sync"`), `ReadWriteMany`, `ReadOnlyMany` with `readOnly: false`, > 8 unique claims, duplicate/reserved `mountPath`, or conflicting flags across shared `claimName` entries. |
| `400` | `VOLUME::CAPACITY_MISMATCH` | `storage` is outside `64Mi`–`1024Gi`, not a whole MiB multiple, conflicts across entries for the same `claimName`, or exceeds an existing volume's provisioned capacity. |
| `404` | `VOLUME::PVC_NOT_FOUND` | `createIfNotExists: false` was set and no volume named `claimName` exists in the tenant's namespace. |
| `409` | `VOLUME::IN_USE` | Another `Running` or `Paused` sandbox holds an incompatible `ReadWriteOnce` or `ReadOnlyMany` claim on `claimName`. Wait for or delete the holder, or use a distinct `claimName`. |
| `409` | `SNAPSHOT::RUNTIME_PREFLIGHT_FAILED` | Attempted to create a `mode: "full"` snapshot from a sandbox with attached volumes; use `mode: "rootfsOnly"` instead. |
