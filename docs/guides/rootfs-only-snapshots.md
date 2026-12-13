---
title: Rootfs-Only Snapshots
description: Create near-zero-downtime, CPU-portable disk snapshots on Fast Sandbox and understand their consistency SLA.
---

# Rootfs-Only Snapshots

Rootfs-only snapshots (`mode: "rootfsOnly"`) capture only a running sandbox's writable root filesystem without dumping guest RAM or microVM device state. On the Fast Sandbox backend, this gives you compact, CPU-portable disk artifacts, near-zero source sandbox downtime during capture, and flexible CPU/memory sizing when booting new sandboxes from the snapshot.

::: warning Consistency SLA — Read Before Using
A `rootfsOnly` snapshot is **not** equivalent to `pause` or a `full` snapshot. It discards guest RAM, running processes, and in-memory state: **data still sitting in application user-space buffers, ephemeral mounts (`/tmp`, `/run`), or uncoordinated concurrent writes may be absent or partially written**, and heavy unflushed guest page cache dirties can stall capture or leave multi-file updates in an intermediate state. See [Consistency SLA and Guarantees](#consistency-sla-and-guarantees) before relying on `rootfsOnly` for stateful workloads.
:::

## Full vs. Pause vs. RootfsOnly

| Aspect | `pause` / `resume` (Fast Sandbox) | `mode: "full"` snapshot (Fast Sandbox) | `mode: "rootfsOnly"` snapshot (Fast Sandbox) |
| --- | --- | --- | --- |
| What is persisted | Rootfs + guest RAM + microVM device state | Rootfs + guest RAM + microVM device state | Writable root filesystem only |
| Source sandbox after operation | Stopped (`Paused`), Fastlet capacity released | Continues `Running` after capture pause | Continues `Running` with near-zero downtime (millisecond pause window) |
| Restore / wake behavior | Resumes the same sandbox in place from RAM | Restores a new sandbox in place from RAM | Cold-boots a fresh sandbox from disk and re-runs `ENTRYPOINT` |
| Restore latency | Milliseconds | Milliseconds | Seconds (kernel boot + readiness re-probe) |
| Running processes & open FDs | Preserved | Preserved | Discarded |
| `/tmp` and `/run` contents | Preserved | Preserved | Masked by fresh `tmpfs` mounts on boot |
| Cross-CPU-generation portability | Restricted to compatible CPU model/template & VMM | Restricted to compatible CPU model/template & VMM | Portable across same-architecture CPU vendors/generations |
| Per-restore CPU / memory override | No | No | Yes (omitted limits inherit recorded values on ResourceAware pools) |
| Consistency guarantee | Atomic process + memory + disk point-in-time | Atomic process + memory + disk point-in-time | Filesystem-consistent rootfs boundary only; no application-memory or user-space buffer continuity |

Use `rootfsOnly` when you want to persist a workspace, checkpoint build outputs or installed packages, or publish a reusable golden baseline across heterogeneous nodes. Use `mode: "full"` or `pause`/`resume` when you need live processes, in-memory sessions, open sockets, or strict memory-plus-disk point-in-time equivalence.

## Near-Zero-Downtime Capture

Capturing a `full` snapshot pauses the microVM while guest memory is dumped. Earlier `rootfsOnly` captures still paused the source VM for seconds whenever multi-GiB dirty upper-layer writes had to flush inside `VM.Pause`.

Starting in OpenSandbox `1.3.1`, Fast Sandbox moves bulk dirty-upper writeback **out of `VM.Pause`** using a two-stage online pre-flush while the source sandbox remains running and serving traffic, then enforces strict XFS `reflink` cloning during the brief paused cut:

- **Online pre-flush:** While the sandbox continues running, Fastlet drains host block-device and backing upper-file dirty pages in bounded chunks before freezing the guest filesystem or pausing vCPUs.
- **Millisecond pause window:** Inside `VM.Pause`, Fastlet flushes only the small post-pre-flush delta and clones the upper files via `FICLONE` reflink, then immediately resumes the VM and thaws the root filesystem before packing and publishing asynchronously.

In 2-node bare-metal Firecracker + OverlayBD verification (`20 GiB` sparse template, up to `4 GiB` of dirty upper writes, continuous `20 ms` external `execd /ping` and `250 ms` `/command` probing):

| Dirty Upper Tier | Pause-Window Flush (Before → After) | Total vCPU Pause | External `execd /ping` Impact |
| --- | --- | --- | --- |
| `256 MiB` | `361 ms` → `0.0 ms` | `< 2 ms` | Zero failed probes |
| `1024 MiB` | `4.2 s` → `0.0 ms` | `< 2 ms` | Zero failed probes |
| `4096 MiB` | `19.8 s` → `1.0 ms` | `~1.7 ms` (`0.2–0.3 ms` reflink cut) | `3,424 / 3,424` OK (`0.97 ms` P99) vs. `19.9 s` (`994` × `503`) outage before pre-flush |

::: tip Active-Write and Unsynced-Page-Cache Latency
The sub-2 ms pause window above assumes dirty data has already been written out from guest page cache or flushed before capture. If a workload holds gigabytes of unsynced guest page cache or writes continuously during capture, guest filesystem freeze (`FIFREEZE`) must still drain those guest dirty pages before vCPUs pause, which increases the guest freeze-to-thaw window even though the host `VM.Pause` flush stays fast.
:::

## Consistency SLA and Guarantees

Understanding the exact consistency boundary is essential when choosing `rootfsOnly` over `full` or `pause`:

1. **Filesystem-consistent disk boundary, not memory/process consistency.** Unlike `pause` or `full` snapshots — which atomically freeze and persist the entire guest RAM (including running processes and the full guest page cache) — `rootfsOnly` discards guest RAM. During capture, Fast Sandbox freezes the guest ext4 root filesystem (`FIFREEZE`) before pausing vCPUs so that ext4 metadata and writes already committed to the guest kernel form a bootable, filesystem-consistent disk image.
2. **Application buffers, uncoordinated writes, and unflushed page cache risks.** `FIFREEZE` does **not** flush application user-space buffers (such as `stdio` streams, language runtime buffers, database buffer pools, or un-`fsync`ed editors/caches), so any writes still in process memory are lost when RAM is discarded. For writes already in guest kernel page cache without prior application coordination (`fsync`/`sync`), two risks apply: (a) concurrent multi-file or streaming writes can be cut mid-update, producing a crash-consistent intermediate disk state rather than an atomic application transaction, and (b) large volumes of unflushed guest page cache dirties force `FIFREEZE` to drain them synchronously before vCPUs pause, extending the freeze-to-thaw stall or risking a freeze-lease timeout.
3. **Ephemeral mounts and external volumes are excluded.** `/tmp` and `/run` are re-mounted as fresh `tmpfs` instances on cold boot, masking any files stored there at capture time. External mounted volumes follow their own persistence semantics and are not embedded in the rootfs snapshot.
4. **Entrypoint re-executes on every restore.** Because processes are not restored from memory, cold-booting from a `rootfsOnly` snapshot always starts `guest-init`, restarts `execd`, and re-runs the template's baked `ENTRYPOINT`. Any startup logic in `ENTRYPOINT` must be idempotent.
5. **One-directional artifact class.** A `rootfsOnly` snapshot cannot later be upgraded to a `full` snapshot because guest memory was not saved.

### Recommended Application Practices

- Flush application buffers and call `fsync` (or run `sync` inside the sandbox) before requesting `mode: "rootfsOnly"` when you need a deterministic checkpoint of recently written files.
- Quiesce or checkpoint embedded databases (SQLite, DuckDB, local stores) before capture so no open transactions depend on unflushed user-space memory.
- Store persistent artifacts on the root filesystem outside `/tmp` and `/run` (or on a dedicated persistent volume).
- Switch to `mode: "full"` or `pause`/`resume` whenever active processes, in-memory state, or strict memory-plus-disk consistency are required.

## Prerequisites and Backend Support

- **Fast Sandbox backend only:** `mode: "rootfsOnly"` is supported on Fast Sandbox for both **OCI/OverlayBD** and **Native S3** template paths. Docker and Kubernetes `BatchSandbox` backends explicitly reject `mode: "rootfsOnly"` before capture starts rather than silently falling back to `full`.
- **Running source sandbox:** The source sandbox must be in `Running` state.
- **Qualified node and template:** Capture requires a node qualified for `rootfsOnly` (standard managed Firecracker `1.17.0` layout and node-distributed guest kernels; XFS with `reflink=1` is required on the native path and strongly recommended on the OCI path, where nodes passing the startup `FICLONE` probe enforce strict `reflink` by default) and a template built with the `fsb-guest-control` freeze helper (enabled unconditionally on current template builds; rebuild older templates to gain support). An unqualified node or incompatible template fails the snapshot explicitly instead of silently producing a `full` artifact.
- **Template snapshots only:** `PauseSandbox` always produces a `full` checkpoint; `rootfsOnly` is only available through the snapshot creation API (`POST /v1/sandboxes/{sandboxId}/snapshots`).

## Usage Guide

### 1. Create a `rootfsOnly` Snapshot

Submit `mode: "rootfsOnly"` on a running Fast Sandbox instance. The call returns `202 Accepted` with `status.state: "Creating"`, and the source sandbox stays running through capture and asynchronous publication.

::: code-group

```bash [REST (curl)]
curl -X POST http://localhost:8080/v1/sandboxes/{sandbox_id}/snapshots \
  -H "Content-Type: application/json" \
  -d '{
    "name": "workspace-baseline",
    "mode": "rootfsOnly"
  }'
```

```python [Python]
import asyncio
from opensandbox.manager import SandboxManager

async with await SandboxManager.create(connection_config=config) as manager:
    # Optional: flush application state / run `sync` inside the sandbox first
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
        raise RuntimeError(
            f"snapshot failed: state={info.status.state} reason={info.status.reason}"
        )
    assert info.mode == "rootfsOnly"
```

```typescript [JavaScript / TypeScript]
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
  throw new Error(
    `snapshot failed: state=${info.status.state} reason=${info.status.reason}`
  );
}
```

```go [Go]
mgr := opensandbox.NewSandboxManager(config)
snap, err := mgr.CreateSnapshot(ctx, sandboxID, opensandbox.CreateSnapshotRequest{
    Name: "workspace-baseline",
    Mode: opensandbox.SnapshotModeRootfsOnly,
})
if err != nil {
    log.Fatal(err)
}

info, err := mgr.GetSnapshot(ctx, snap.ID)
for err == nil && info.Status.State == opensandbox.SnapshotStateCreating {
    select {
    case <-ctx.Done():
        log.Fatal(ctx.Err())
    case <-time.After(2 * time.Second):
        info, err = mgr.GetSnapshot(ctx, snap.ID)
    }
}
if err != nil {
    log.Fatal(err)
}
if info.Status.State != opensandbox.SnapshotStateReady {
    log.Fatalf("snapshot not Ready: state=%s reason=%s", info.Status.State, info.Status.Reason)
}
```

```csharp [C#]
await using var manager = SandboxManager.Create(new SandboxManagerOptions
{
    ConnectionConfig = config
});

var snapshot = await manager.CreateSnapshotWithModeAsync(
    sandboxId, "workspace-baseline", "rootfsOnly");

SnapshotInfo ready;
while (true)
{
    ready = await manager.GetSnapshotAsync(snapshot.Id);
    if (ready.Status.State != "Creating") break;
    await Task.Delay(TimeSpan.FromSeconds(2));
}
if (ready.Status.State != "Ready")
    throw new InvalidOperationException(
        $"snapshot not Ready: {ready.Status.State} ({ready.Status.Reason})");
```

```java [Kotlin / Java]
SnapshotInfo snapshot = manager.createSnapshot(
    sandboxId, "workspace-baseline", "rootfsOnly"
);
SnapshotInfo ready = manager.waitForSnapshotReady(snapshot.getId());
```

:::

A `Sandbox` instance in Python can also snapshot itself directly with `await sandbox.create_snapshot(name="workspace-baseline", mode="rootfsOnly")`.

::: info CLI Note
`osb snapshot create` currently creates snapshots using the server default mode (`full`). Use the Lifecycle HTTP API or an SDK to create `rootfsOnly` snapshots; once a snapshot is `Ready`, `osb sandbox create --snapshot-id <snapshot-id>` can restore from it.
:::

### 2. Restore (Cold-Boot) a New Sandbox from the Snapshot

Create a new sandbox with `snapshotId` (mutually exclusive with `image` and `templateId`). Restore is data-driven: the runtime inspects the artifact manifest, sees `rootfsOnly`, and cold-boots a fresh microVM from the captured disk.

On ResourceAware Fast Sandbox pools, `rootfsOnly` restores also allow overriding CPU and/or memory in `resourceLimits` (any omitted dimension inherits the snapshot's recorded value). You do not need to pass `entrypoint`: Fast Sandbox cold boot always re-runs the template's baked `ENTRYPOINT`.

::: tip SDK Resource Inheritance Default
In the Python and JavaScript/TypeScript SDKs, `Sandbox.create` fills default limits (`cpu: "1"`, `memory: "2Gi"`) when `resource` is omitted unless you explicitly pass `inherit_snapshot_resources=True` (Python) or `inheritSnapshotResources: true` (JavaScript/TypeScript). When you pass a partial `resource` map (for example only `memory`), the SDK forwards only that key and the server inherits the omitted dimension automatically.
:::

::: code-group

```bash [REST (curl)]
# Inherit recorded CPU/memory limits (ResourceAware pool)
curl -X POST http://localhost:8080/v1/sandboxes \
  -H "Content-Type: application/json" \
  -d '{
    "snapshotId": "<snapshot-id>",
    "timeout": 1800
  }'

# Or override CPU/memory on cold boot
curl -X POST http://localhost:8080/v1/sandboxes \
  -H "Content-Type: application/json" \
  -d '{
    "snapshotId": "<snapshot-id>",
    "timeout": 1800,
    "resourceLimits": {
      "cpu": "4",
      "memory": "8Gi"
    }
  }'
```

```python [Python]
from opensandbox import Sandbox

# Restore inheriting the snapshot's recorded resource limits
restored = await Sandbox.create(
    snapshot_id=snapshot.id,
    inherit_snapshot_resources=True,
    connection_config=config,
)

# Or override CPU and memory for the cold-booted sandbox
resized = await Sandbox.create(
    snapshot_id=snapshot.id,
    resource={"cpu": "4", "memory": "8Gi"},
    connection_config=config,
)
```

```typescript [JavaScript / TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

// Restore inheriting the snapshot's recorded resource limits
const restored = await Sandbox.create({
  connectionConfig: config,
  snapshotId: snapshot.id,
  inheritSnapshotResources: true,
});

// Or override CPU and memory for the cold-booted sandbox
const resized = await Sandbox.create({
  connectionConfig: config,
  snapshotId: snapshot.id,
  resource: { cpu: "4", memory: "8Gi" },
});
```

```go [Go]
lc := opensandbox.NewLifecycleClient("http://localhost:8080/v1", "your-api-key")
timeout := 1800

// Restore inheriting the snapshot's recorded resource limits
restored, err := lc.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
    SnapshotID: snap.ID,
    Timeout:    &timeout,
})
if err != nil {
    log.Fatal(err)
}

// Or override CPU and memory on cold boot
resized, err := lc.CreateSandbox(ctx, opensandbox.CreateSandboxRequest{
    SnapshotID: snap.ID,
    Timeout:    &timeout,
    ResourceLimits: opensandbox.ResourceLimits{
        "cpu":    "4",
        "memory": "8Gi",
    },
})
if err != nil {
    log.Fatal(err)
}
```

```bash [CLI (osb)]
# Restore inheriting the snapshot's recorded resource limits
osb sandbox create --snapshot-id <snapshot-id> --inherit-snapshot-resources -o json

# Or override resource limits on cold boot
osb sandbox create --snapshot-id <snapshot-id> --resource cpu=4 --resource memory=8Gi -o json
```

:::

### 3. Delete Unused Snapshots

Delete a snapshot only after any sandboxes restoring from it have finished booting (`manager.delete_snapshot(snapshot.id)` / `DELETE /v1/snapshots/{snapshotId}`). Deleting a running sandbox that was booted from a snapshot does not remove the snapshot artifact, and deleting a snapshot does not terminate sandboxes already running from it (though for OCI registries, avoid registry blob garbage collection while sandboxes still lazily read inherited layers).

## Troubleshooting

- **Request rejected with unsupported mode error:** Confirm the sandbox is backed by Fast Sandbox (Docker and Kubernetes `BatchSandbox` reject `mode: "rootfsOnly"`), and check that the target Fastlet advertises the matching capability (`rootfsOnlySnapshots` for OCI/OverlayBD or `nativeRootfsOnlySnapshots` for native S3).
- **Snapshot fails preflight on an older template:** Templates built before guest-control injection lack the `fsb-guest-control` helper and `guestControl` manifest declaration. Rebuild the template on a current Fast Sandbox builder and recreate the sandbox.
- **Snapshot fails on reflink copy:** On nodes whose state root passed the XFS `FICLONE` startup probe, Fast Sandbox enforces strict `reflink` cloning during capture so slow sparse copies cannot silently stall the pause window. Check node XFS health and free space on the state root rather than silently disabling reflink in production.
- **Longer freeze latency under heavy writes:** Run `sync` or pause write-heavy jobs in the guest immediately before calling `create_snapshot(..., mode="rootfsOnly")` so `FIFREEZE` does not have to flush gigabytes of unsynced guest page cache synchronously.

## Related Documentation

- [Fast Sandbox Pause, Resume, and Snapshots Architecture](/architecture/fast-sandbox/checkpoints)
- [Pause & Resume Guide (Kubernetes BatchSandbox)](/guides/pause-resume)
- [OCI Templates](/guides/oci-templates)
- [Lifecycle OpenAPI Specification](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml)
