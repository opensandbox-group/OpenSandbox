---
title: Rootfs-Only Snapshots
description: Capture near-zero-downtime, CPU-portable disk snapshots on Fast Sandbox and boot resized sandboxes from them.
---

# Rootfs-Only Snapshots

Rootfs-only snapshots (`mode: "rootfsOnly"`) capture only a running **Fast Sandbox (`fsb-`)** instance's writable root filesystem without dumping guest RAM or microVM device state. Compared with `pause` or `mode: "full"` snapshots, `rootfsOnly` keeps the source sandbox running with only a millisecond-scale freeze window, produces smaller CPU-portable artifacts, and lets new sandboxes override CPU and memory at boot.

::: warning Filesystem-Only Consistency Boundary
`rootfsOnly` discards guest RAM and running processes. Data still sitting in application user-space buffers, `/tmp` or `/run` mounts, or uncoordinated multi-file writes is **not** preserved. Flush application buffers and run `fsync` / `sync` before capture if you need deterministic file state.
:::

## Choosing Between Pause, Full, and RootfsOnly

| Aspect | `pause` / `resume` | `mode: "full"` snapshot | `mode: "rootfsOnly"` snapshot |
|---|---|---|---|
| **Saved state** | Rootfs + guest RAM + device state | Rootfs + guest RAM + device state | Writable root filesystem only |
| **Source sandbox** | Transitions to `Paused` (releases compute) | Stays `Running` after memory dump pause | Stays `Running` (millisecond freeze window) |
| **Restore behavior** | Resumes the same `sandboxId` from RAM | Clones a new sandbox in place from RAM | Cold-boots a new sandbox and re-runs `ENTRYPOINT` |
| **Running processes & `/tmp`, `/run`** | Preserved | Preserved | Discarded (`/tmp` and `/run` mount fresh `tmpfs`) |
| **Cross-CPU portability** | Requires compatible CPU model & VMM | Requires compatible CPU model & VMM | Portable across CPU generations of the same architecture |
| **CPU / memory override on restore** | No | No | Yes on `ResourceAware` pools |

Use `rootfsOnly` to checkpoint installed dependencies, build outputs, or prepared workspaces for cloning across nodes. Use `mode: "full"` or `pause`/`resume` when you need live processes, in-memory sessions, or open connections.

## Prerequisites and Rules

- **Fast Sandbox only**: Supported on both OCI/OverlayBD and Native S3 Fast Sandbox paths (source sandbox must be `Running`, using a current template built with `fsb-guest-control`). Docker and Kubernetes `BatchSandbox` reject `mode: "rootfsOnly"`.
- **Prepare before capture**:
  - Flush application buffers, checkpoint embedded databases (SQLite, DuckDB), and run `sync` inside the sandbox so guest page-cache writes are already drained (heavy unflushed guest dirty pages lengthen the filesystem `FIFREEZE` window).
  - Store persistent files outside `/tmp` and `/run` (external mounted volumes follow their own lifecycle and are excluded from rootfs snapshots).
  - Ensure your template's `ENTRYPOINT` is idempotent, because every sandbox restored from `rootfsOnly` cold-boots and re-executes `ENTRYPOINT`.

## 1. Create a `rootfsOnly` Snapshot

Pass `mode="rootfsOnly"` when creating a snapshot. The API returns `202 Accepted` with `status.state == "Creating"` while the artifact packs and publishes asynchronously; wait until `status.state` reaches `"Ready"` before booting sandboxes from it.

::: code-group

```python [Python]
import asyncio
from opensandbox.manager import SandboxManager

async with await SandboxManager.create(connection_config=config) as manager:
    # Or directly on a Sandbox instance: await sandbox.create_snapshot(...)
    snapshot = await manager.create_snapshot(
        sandbox_id,
        name="workspace-baseline",
        mode="rootfsOnly",
    )

    info = await manager.get_snapshot(snapshot.id)
    while info.status.state == "Creating":
        await asyncio.sleep(2)
        info = await manager.get_snapshot(snapshot.id)
    if info.status.state != "Ready":
        raise RuntimeError(f"Snapshot failed: {info.status.state} ({info.status.reason})")
```

```ts [TypeScript]
import { SandboxManager } from "@alibaba-group/opensandbox";

const manager = SandboxManager.create({ connectionConfig: config });
const snapshot = await manager.createSnapshot(sandboxId, {
  name: "workspace-baseline",
  mode: "rootfsOnly",
});

let info = await manager.getSnapshot(snapshot.id);
while (info.status.state === "Creating") {
  await new Promise((r) => setTimeout(r, 2000));
  info = await manager.getSnapshot(snapshot.id);
}
if (info.status.state !== "Ready") {
  throw new Error(`Snapshot failed: ${info.status.state} (${info.status.reason})`);
}
```

```go [Go]
mgr := opensandbox.NewSandboxManager(config)
snap, err := mgr.CreateSnapshot(ctx, sandboxID, opensandbox.CreateSnapshotRequest{
	Name: "workspace-baseline",
	Mode: opensandbox.SnapshotModeRootfsOnly,
})
if err != nil {
	return err
}

info, err := mgr.GetSnapshot(ctx, snap.ID)
for err == nil && info.Status.State == opensandbox.SnapshotStateCreating {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		info, err = mgr.GetSnapshot(ctx, snap.ID)
	}
}
if err != nil {
	return err
}
if info.Status.State != opensandbox.SnapshotStateReady {
	return fmt.Errorf("snapshot failed: %s (%s)", info.Status.State, info.Status.Reason)
}
```

```kotlin [Kotlin]
val snapshot = manager.createSnapshot(sandboxId, "workspace-baseline", "rootfsOnly")
val ready = manager.waitForSnapshotReady(snapshot.id)
```

```csharp [C#]
await using var manager = SandboxManager.Create(new SandboxManagerOptions { ConnectionConfig = config });
var snapshot = await manager.CreateSnapshotWithModeAsync(sandboxId, "workspace-baseline", "rootfsOnly");

SnapshotInfo ready;
do
{
    await Task.Delay(TimeSpan.FromSeconds(2));
    ready = await manager.GetSnapshotAsync(snapshot.Id);
} while (ready.Status.State == "Creating");

if (ready.Status.State != "Ready")
    throw new InvalidOperationException($"Snapshot failed: {ready.Status.State} ({ready.Status.Reason})");
```

:::

::: info CLI Support
`osb snapshot create` currently uses the default `full` mode, so create `rootfsOnly` snapshots via an SDK. You can inspect and restore `rootfsOnly` snapshots with `osb snapshot get` and `osb sandbox create --snapshot-id`.
:::

## 2. Boot a New Sandbox from the Snapshot

Pass `snapshotId` when creating a sandbox (mutually exclusive with `image` and `templateId`).

On [Resource-Aware Scheduling](/guides/resource-aware-scheduling) pools, you can either **inherit** the CPU/memory recorded in the snapshot or **override** one or both dimensions (`LegacySlot` pools always enforce the pool's fixed slot resources):

- Because SDKs send client-side default CPU/memory (`cpu: "1"`, `memory: "2Gi"`) when resource limits are omitted, explicitly enable snapshot resource inheritance (`inherit_snapshot_resources=True` in Python, `inheritSnapshotResources: true` in TypeScript, `InheritSnapshotResources` in Go and C#, `rootfsSnapshot(id)` in Kotlin, or `--inherit-snapshot-resources` in `osb`) when you want the snapshot's recorded sizing.
- If you pass a partial resource map (for example, overriding only `memory`), omitted CPU/memory dimensions automatically inherit from the snapshot.

::: code-group

```python [Python]
from opensandbox import Sandbox

# Inherit CPU and memory recorded on the snapshot
restored = await Sandbox.create(
    snapshot_id=snapshot.id,
    inherit_snapshot_resources=True,
    connection_config=config,
)

# Or override CPU / memory on cold boot
resized = await Sandbox.create(
    snapshot_id=snapshot.id,
    resource={"cpu": "4", "memory": "8Gi"},
    connection_config=config,
)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

// Inherit CPU and memory recorded on the snapshot
const restored = await Sandbox.create({
  connectionConfig: config,
  snapshotId: snapshot.id,
  inheritSnapshotResources: true,
});

// Or override CPU / memory on cold boot
const resized = await Sandbox.create({
  connectionConfig: config,
  snapshotId: snapshot.id,
  resource: { cpu: "4", memory: "8Gi" },
});
```

```go [Go]
// Inherit CPU and memory recorded on the snapshot
restored, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	SnapshotID:               snap.ID,
	InheritSnapshotResources: true,
})
if err != nil {
	return err
}
defer restored.Kill(ctx)

// Or override CPU / memory on cold boot
resized, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	SnapshotID: snap.ID,
	ResourceLimits: opensandbox.ResourceLimits{
		"cpu":    "4",
		"memory": "8Gi",
	},
})
if err != nil {
	return err
}
defer resized.Kill(ctx)
```

```kotlin [Kotlin]
// Inherit CPU and memory recorded on the snapshot
val restored = Sandbox.builder()
    .connectionConfig(config)
    .rootfsSnapshot(snapshot.id)
    .build()

// Or override CPU / memory on cold boot
val resized = Sandbox.builder()
    .connectionConfig(config)
    .rootfsSnapshot(snapshot.id, mapOf("cpu" to "4", "memory" to "8Gi"))
    .build()
```

```csharp [C#]
// Inherit CPU and memory recorded on the snapshot
var restored = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    SnapshotId = snapshot.Id,
    InheritSnapshotResources = true,
});

// Or override CPU / memory on cold boot
var resized = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    SnapshotId = snapshot.Id,
    Resource = new Dictionary<string, string> { ["cpu"] = "4", ["memory"] = "8Gi" },
});
```

```bash [CLI (osb)]
# Inherit CPU and memory recorded on the snapshot
osb sandbox create --snapshot-id <snapshot-id> --inherit-snapshot-resources

# Or override CPU / memory on cold boot
osb sandbox create --snapshot-id <snapshot-id> --resource cpu=4 --resource memory=8Gi
```

:::

## 3. Delete Unused Snapshots

Delete snapshots after any sandboxes booting from them have reached `Running` (`await manager.delete_snapshot(snapshot_id)` or `osb snapshot delete <snapshot-id>`). Deleting a snapshot does not stop already-running sandboxes booted from it, and deleting a restored sandbox leaves the snapshot intact.

## Troubleshooting

| Symptom | Common Cause | Resolution |
|---|---|---|
| Snapshot rejected with unsupported mode | Sandbox runs on Docker or Kubernetes `BatchSandbox`, or node Fastlet lacks `rootfsOnly` capability | Use a Fast Sandbox pool on qualified nodes (see [Fast Sandbox Checkpoints](/architecture/fast-sandbox/checkpoints)). |
| Preflight fails on an older template | Template was built before `fsb-guest-control` freeze helper injection | Rebuild the template with `osb template create` and recreate the source sandbox. |
| Capture fails on `reflink` copy | State-root XFS filesystem lacks `reflink=1` or ran out of disk space | Ensure Fastlet state root uses XFS with `reflink=1` and sufficient free space. |
| Freeze window takes seconds instead of milliseconds | Gigabytes of unflushed guest kernel page cache during heavy concurrent writes | Run `sync` or quiesce heavy writers inside the sandbox right before calling `create_snapshot`. |
| Resource override rejected with `400` / `409` on restore | Target Fast Sandbox pool uses `LegacySlot` mode, or `pids` differs from the pool profile | Restore onto a `ResourceAware` pool, and omit `pids` (or match the pool's `pids` value). |
