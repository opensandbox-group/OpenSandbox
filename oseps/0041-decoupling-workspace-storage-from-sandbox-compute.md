---
title: Decoupling Workspace Storage from Sandbox Compute
authors:
  - "@Leeminjing"
creation-date: 2026-12-30
last-updated: 2026-12-30
status: draft
---

# OSEP-0041: Decoupling Workspace Storage from Sandbox Compute

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Architecture](#architecture)
  - [Workspace and sandbox lifecycle](#workspace-and-sandbox-lifecycle)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [File and compute operations](#file-and-compute-operations)
  - [One block store and two access paths](#one-block-store-and-two-access-paths)
  - [Conditional publication](#conditional-publication)
  - [Checkpoint pairing and isolated resume](#checkpoint-pairing-and-isolated-resume)
- [Test Plan](#test-plan)
  - [End-to-end scenarios](#end-to-end-scenarios)
  - [Correctness checks](#correctness-checks)
  - [Prototype evidence](#prototype-evidence)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

An agent should be able to release its sandbox, edit a file, and start another sandbox from the edited files. A `Workspace` owns durable, versioned files and a `Sandbox` supplies Linux compute on demand. A new process starts from a selected revision, while a paused process resumes with its original files on an isolated branch.

## Motivation

A rendering agent preprocesses a scene on two vCPUs. A user then adjusts the camera in `scene.json` and decides whether to render the scene on a GPU. The agent needs to read and edit files throughout that wait. It should be able to release the CPUs as soon as preprocessing ends and request the GPU only after the user confirms.

OpenSandbox already lets a [volume](0003-volume-and-volumebinding-support.md) outlive a sandbox. The [file API served by execd](../specs/execd-api.yaml) still addresses a running sandbox. Once the agent releases that sandbox, it loses the file endpoint. Even if the agent mounts the volume again, the volume name alone cannot identify the exact scene the user approved.

Pausing introduces a second question. Suppose the preprocessor has an open file descriptor and a partially parsed scene in memory. The user edits the scene after the pause. A new renderer should see the edit. The old preprocessor needs the files that matched its memory at the instant it stopped. A single mutable mount cannot provide both views.

### Goals

- Read, write, pin and fork workspace files without creating or waking a sandbox.
- Run CPU and GPU workloads against selected revisions of the same workspace using native Linux filesystems.
- Allow external edits during execution and keep both results readable if publication conflicts.
- Resume a paused process on an isolated branch rooted at its frozen revision.

### Non-Goals

- Introducing a separate compute identity, a general-purpose volume management API or a new snapshot format.
- Sharing a live writable filesystem between the file API and a running process, or automatically merging competing results.
- Scheduling the agent's workflow or handling user approval on its behalf.

## Requirements

1. A workspace has one current revision, `HEAD`. Every revision is immutable. A pinned revision remains readable after `HEAD` advances and can serve as the starting point of a fork.
2. Each attachment belongs to one workspace and binds one sandbox while it runs. Only that attachment can write its private copy-on-write (CoW) layer. Closing it ends that write authority.
3. A sandbox can release compute independently of workspace lifetime. Its sealed result must remain readable after release, including when another writer has advanced `HEAD`.
4. A sandbox has at most one checkpoint awaiting resume. That checkpoint identifies exactly one sealed file revision captured at the same consistency point as the execution state.
5. A fresh attachment starts a new process. A resume restores the original process and confines its workspace writes to a fork of the checkpoint's revision.

## Proposal

### Architecture

The agent addresses files by workspace ID. Compute operations establish a binding between a sandbox and a specific revision. The control plane records which revision a process started from and where its result may be published.

```mermaid
flowchart TB
    subgraph Client["Access layer · Agent / SDK"]
        API("File API<br/>Read, write, pin, fork")
        Run("Compute API<br/>Attach by revision, resume by checkpoint")
    end
    subgraph Core["Control plane · Domain objects"]
        W("Workspace · W<br/>Maintains HEAD")
        L("WorkspaceAttachment<br/>L1 takes a private layer from v0")
        S("Sandbox · A<br/>Runs Linux processes on demand")
        V("WorkspaceRevision<br/>Immutable v0, v1")
        K("Checkpoint · K1<br/>Execution state at pause")
        L -->|belongs to one| W
        L -->|binds one while running| S
        W -->|HEAD points to one| V
        S -->|zero or one awaiting resume| K
        K -->|pins one| V
    end
    subgraph Data["Data plane · Storage and execution"]
        D("Workspace storage<br/>Versioned blocks and private layers")
        H("Execution backend<br/>Linux runtime and checkpoint store")
    end
    API -->|by workspace ID| W
    Run -->|creates| L
    V -->|references sealed blocks| D
    L -->|gets an exclusive mount| H
    S -->|runs on| H
    K -->|stores and retrieves execution state| H
    classDef infra fill:#ffffff,stroke:#9cabb6,color:#182c38
    classDef state fill:#ffffff,stroke:#137860,stroke-width:2px,color:#124d40
    classDef linkobj fill:#fffdf9,stroke:#b46b17,stroke-width:2px,color:#71400f
    classDef compute fill:#f7faff,stroke:#3969ac,stroke-width:2px,color:#224879
    class API,Run,D,H infra
    class W,V state
    class L linkobj
    class S,K compute
```

| Object | Change | Responsibility |
| --- | --- | --- |
| `Workspace` | New | Owns durable file state and the reference to the current revision. |
| `WorkspaceRevision` | New | Names a sealed block image for historical reads, attachment and forks. |
| `WorkspaceAttachment` | New | Binds a sandbox to a workspace at a base revision, controls exclusive write access to the private layer and hands off the result. |
| `Sandbox` | Extended | Provides compute on demand and retains its identity across pause and resume. |
| `Checkpoint` | Extended | Pairs the saved execution state with the exact revision frozen alongside it. |

`Sandbox` supplies the compute identity. The `Volume` request model, `SnapshotRecord` and mount parameters carry information across existing interfaces. They add no domain objects to this model.

### Workspace and sandbox lifecycle

The agent writes the input assets to workspace `W`, producing `v0`. Sandbox `A` preprocesses them on two vCPUs. Both completion paths below publish `v1` and release compute. Only the pause path leaves a checkpoint that can resume `A`.

```mermaid
flowchart TB
    V0("Workspace W · v0<br/>File API writes assets without a sandbox")
    A("Sandbox A · 2 vCPUs<br/>L1 preprocesses from v0")
    F("finish · Stop writes and seal<br/>End A's process")
    K("Checkpoint K1<br/>Keep A's memory and frozen disk")
    V1("W · v1 published, L1 closed<br/>A destroyed or paused, compute released")
    V2("W · v2 published<br/>Wait for user confirmation")
    B("New Sandbox B · GPU<br/>L2 starts a new process from v2")
    R("Workspace W′ · v1<br/>L3 binds an independent write layer")
    RA("Resume Sandbox A<br/>Original process writes only to W′")
    V3("W · v3<br/>Result readable, release B")
    V4("W′ · v1a<br/>Result readable, release A")
    Stop("W keeps v2<br/>No GPU request")
    E("Commit L2<br/>Does W.HEAD still point to v2?")
    X("Keep result vX<br/>Preserve W, release B")
    V0 -->|attach on demand| A
    A -->|normal completion| F
    A -->|pause · freeze memory and disk together| K
    F -->|commit L1| V1
    K -->|persist the pair, then commit L1| V1
    V1 -->|edit scene.json via the file API| V2
    V2 -->|use the edit · attach v2| B
    V2 -->|cancel| Stop
    B -->|finish · seal| E
    E -->|yes| V3
    E -->|no| X
    V2 -->|with K1 · fork from v1| R
    R -->|validate K1, then resume| RA
    RA -->|finish · commit L3| V4
    classDef rev fill:#e9f8f2,stroke:#18765e,stroke-width:2px,color:#124d40
    classDef run fill:#edf4ff,stroke:#416aa8,stroke-width:2px,color:#224879
    classDef op fill:#fff4df,stroke:#ae741e,stroke-width:1.6px,color:#71400f
    class V0,V1,V2,R,V3,V4,Stop,X rev
    class A,K,B,RA run
    class F,E op
```

At `v2` the agent can stop, start a new renderer, or continue the paused preprocessor if `K1` exists. Cancelling means the agent makes no GPU request. The user can still read `scene.json` at `v2`.

### Notes/Constraints/Caveats

`W@v2` identifies a specific revision of `W`. Revision labels in the example are opaque. A fork gives `W′` its own identity and `HEAD` while sharing the initial immutable revision with `W`.

The [lifecycle API](../specs/sandbox-lifecycle.yml) accepts pause and resume asynchronously. A `202 Accepted` response confirms receipt. For a workspace pause, the caller can rely on the result only once the checkpoint and revision are durably paired and the attachment has committed. The caller can then read the sealed result through the file API.

### Risks and Mitigations

| Risk | Required behavior |
| --- | --- |
| An editor changes a file while the process has it open. | Give the editor and the process separate CoW layers. Keep the process's base revision fixed throughout execution. |
| A stale result overwrites an edit, or disappears when publication loses a race. | Seal the result before comparing revisions. Keep the result addressable even when the comparison fails. |
| A partial pause pairs saved memory with a later disk image. | Capture both at one consistency point. Withhold the commit until both are durable and the pairing is recorded. |
| A restore path bypasses the isolated attachment. | Allow execution to resume only after validating the checkpoint and binding the fork's private writer. Apply the same rule to any [wake-on-access path](0024-auto-pause-and-wake-on-access-for-fast-sandbox.md) that can reach the sandbox. |
| An unrelated caller obtains a revision ID or a mount name. | Enforce the existing [tenant boundary](0014-multi-tenancy.md) on workspace access, forks, bindings and restore. Resolve storage references within that boundary. |

## Design Details

### File and compute operations

The workspace operations belong in the [lifecycle specification](../specs/sandbox-lifecycle.yml). The table describes what the agent observes. Existing calls through `sandbox.files` continue to address the running sandbox's filesystem, including writes still private to that sandbox.

| Operation | Observable result |
| --- | --- |
| Write the initial assets | The caller obtains `W` and its first revision `v0` without allocating compute. |
| Read by workspace ID | The caller sees the file at the current head or at the requested revision. A read of a sealed revision never observes a private write. |
| Pin a revision | The caller obtains a stable reference to the selected revision. Later reads and attachments using that reference select the same bytes. |
| Edit a workspace file | The file API edits a private layer, seals a new revision and conditionally advances the workspace head. |
| Fork from `W@v1` | The caller obtains a distinct workspace `W′` whose initial head is `v1`. Moving either head leaves the other untouched. |
| `attach(W@v2)` | The caller obtains a new sandbox `B` and attachment `L2`. Its new process starts with the files from `v2`, even if the head advances during startup. |
| `finish` | The runtime stops writes, flushes the filesystem and ends the process. OpenSandbox seals and commits the result, closes the attachment and releases compute. The caller can identify the result revision and whether it became the head. |
| `pause(A)` | OpenSandbox preserves the process and its matching revision, commits `L1`, closes it and releases compute while retaining the identity of `A`. |
| `resume(A)` | OpenSandbox uses the checkpoint of `A` to establish `W′` and `L3`. The caller can identify the fork where the original process continues. |

### One block store and two access paths

Workspace storage holds versioned block images. Sealing makes a particular block mapping immutable. A writable layer initially shares the sealed blocks with its base. A write allocates private blocks for the changed ranges. The file API and the Linux runtime resolve the same revision through this store.

**File access without a sandbox.** The storage implementation reads the filesystem in a sealed image and applies edits to a separate writable image. It resolves paths inside the selected filesystem and needs no sandbox ID, guest agent or running workload. The agent can therefore edit `scene.json` after `A` releases its CPUs.

**Native Linux execution.** The execution backend obtains an exclusive mount of the attachment's writable layer before starting the workload. The Linux kernel manages file descriptors, memory mappings and filesystem writes on that layer. At handoff, the backend must establish that no writer can change the image being sealed. A request to terminate a sandbox gives no such guarantee by itself.

An ext4 image on reflink-capable XFS illustrates the layout. A reflink creates the private block image. Fast Sandbox can expose the image to `A` through `virtio-blk`. For `B`, the Kubernetes storage integration must present a native filesystem backed by the private clone of `v2`. [OSEP-0037](0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md) maps `Volume.pvc` to an image claim in Fast Sandbox. Kubernetes resolves it to a PersistentVolumeClaim. Equal claim names alone cannot establish that both backends use the same revision store.

### Conditional publication

Sealing preserves the bytes the writer produced. Publication decides whether that result becomes the current head. The writer must use the revision it originally read as the expected head, even if another writer has since published an edit.

For example, `L2` starts at `v2`. After the runtime stops writes and flushes the filesystem, the control plane seals the result and uses an atomic compare-and-swap to advance `W.HEAD`.

```text
result = seal(L2.privateLayer)
atomically:
    record result as a readable revision of W
    published = compareAndSwap(W.HEAD, expected=L2.base, desired=result)
    close L2 with result
return result, published
```

A failed comparison is a valid outcome of the transaction. The revision record and attachment closure still commit. If sealing or persistence fails, the control plane cannot report a successful handoff or advance the head.

- If the head is still `v2`, the render becomes `v3`. The agent can read the render through `W`.
- If the head advanced during rendering, the agent reads the external edit through `W` and the render through `W@vX`. Both reads work after `B` is released.

The same publication rule protects file edits and the results of `L1` and `L3`. Each comparison targets the workspace that owns the write. In particular, `L3` compares against `W′.HEAD`.

### Checkpoint pairing and isolated resume

**Capture.** The runtime freezes the writable filesystem and captures the process while the disk remains frozen. The saved execution state includes the memory and runtime state needed to continue the original process. Workspace storage seals the matching disk as `v1`. OpenSandbox persists the association between `K1` and `v1` before committing `L1`. Normal `finish` ends the process without creating a resumable checkpoint.

**Restore.** The control plane resolves `K1` from `A`, forks `W′` at the revision pinned by `K1`, and binds an independent layer to `L3`. Before allowing the process to run, it verifies the sandbox identity, expected checkpoint and frozen disk identity against the pair. A missing or mismatched pair fails the restore. The original process continues with its saved memory, file descriptors and offsets. Finishing `L3` publishes `v1a` on `W′`. The user's edit remains on `W@v2`.

**Fast Sandbox integration.** Under [OSEP-0037's pause protocol](0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md#7-pauseresume-snapshots-and-janitor-recovery), the runtime retains the paused volume lease and excludes the external `disk.ext4` from the checkpoint upload. [The restore path](https://github.com/opensandbox-group/fast-sandbox/blob/a44f95ba986f14dddc9fa0b7089334b8637c4b5d/internal/runtime/directvm/lifecycle.go#L549-L561) checks the original claim and access mode. The [FastPath client](../server/opensandbox_server/services/fast_sandbox/fastpath_client.py) can pass the expected checkpoint ID. These checks protect runtime identity. The workspace layer must also verify that the disk represents the pinned revision.

To preserve device identity, the storage backend can take an immutable CoW snapshot of the frozen disk for `v1` and retain the original disk under its paused lease. Closing `L1` revokes its right to write. The volume driver and runtime must keep the disk frozen until the fork is bound and the pair is validated. At that point only `L3` can write to the retained disk. Those writes allocate private blocks, leaving both `v1` and the current head of `W` unchanged.

## Test Plan

### End-to-end scenarios

Run each case from a fresh `W@v0`. Write assets with no sandbox, attach a two-vCPU `A` through `L1`, and complete the indicated transition. Verify `v1` is readable, `L1` is closed and the CPUs are released. Edit `scene.json` to publish `v2` without starting or waking a sandbox. Verify that the edit leaves `v1` unchanged and that the wait for confirmation requests no GPU.

| How A stops | Action at v2 | Required observation |
| --- | --- | --- |
| Finish | Cancel | `W@v2` stays readable. No GPU is requested. |
| Finish | Attach B and finish | B starts from `v2`, publishes `v3` and releases the GPU. |
| Finish | Edit W while B runs, then finish B | W keeps the external edit. The caller can read `vX` after GPU release. |
| Pause | Cancel | `W@v2` stays readable. A stays paused. No GPU is requested. |
| Pause | Attach B and finish | B starts a new process from `v2`, publishes `v3` and releases the GPU. A stays paused. |
| Pause | Edit W while B runs, then finish B | W keeps the external edit. The caller can read `vX` after GPU release. A stays paused. |
| Pause | Resume A and finish | The original process continues on `W′@v1`. Its result is readable at `W′@v1a` after release. W still points to `v2`. |

For each render, verify actual GPU allocation, execution on the device and release. For each conflict, change the same file externally while the renderer holds it open. Verify both versions by content through the file API after the renderer exits.

### Correctness checks

- **Storage.** Pin a revision, fork it, and verify shared physical extents before writing and private extents afterwards. Read the same bytes through the file API and a native Linux mount. Reject a full-copy implementation even if its file contents match.
- **Publication.** Synchronize two writers on the same base and race their commits. Exactly one head update succeeds. Both revisions must remain readable. Force a seal failure and verify that the head stays unchanged.
- **Pause.** Delay persistence of the checkpoint pair after the pause request is accepted. Verify that `L1` cannot publish early. Reject an absent checkpoint, an unrelated checkpoint and a disk from `v2` paired with `K1` before the workload executes.
- **Resume.** Record an in-memory value, a process-local counter and an open file offset before freezing. Verify continuity on resume, append through the original descriptor, and check that only `W′` receives the append. Check that access to a paused endpoint cannot bypass the fork.
- **Compatibility.** Exercise existing volume, snapshot, pause, resume and deletion tests without a workspace. Check tenant isolation and equivalent outcomes across the Python, JavaScript, Go, Kotlin and C# sandbox SDKs.

### Prototype evidence

Three local runs with Firecracker 1.16.1 on KVM exercised offline ext4 access, native guest I/O, XFS reflinks, competing writes and restoration on a private clone. The guest retained an in-memory marker, advanced a counter from 41 to 42 and continued writing at byte offset 7. The harness rejected a mismatched disk before loading the VM and verified that the main image stayed unchanged.

The prototype used one vCPU, a local file lock for conditional publication and a direct Firecracker harness. It forced a conflict on the preprocessing write. The OpenSandbox control plane, retained-lease handoff, two-vCPU-to-GPU path and conflict during rendering require the integrated tests above.

## Drawbacks

Sealing and checkpoint pairing add work before compute can be released. Retaining historical revisions, conflicting results and paused execution state consumes storage even while no sandbox runs. An agent that receives a conflicting result must choose which revision to use next.

## Alternatives

| Approach | Consequence for the rendering agent |
| --- | --- |
| Keep the preprocessor running or wake it for file access | Reading a scene during user review requires allocating compute. |
| Reuse a single writable volume for every operation | An external edit can change the files beneath a running process or invalidate the state expected by a paused one. |
| Copy the entire filesystem for each operation | Each edit or attachment copies unchanged data in proportion to the image size. |
| Always start a fresh process from the latest head | The renderer sees the edit, but the agent loses the preprocessor's in-memory progress and open descriptors. |

## Infrastructure Needed

The control plane needs durable storage for revision references, attachment results and checkpoint pairings, with an atomic conditional update of the workspace head. The data plane needs a versioned block store with CoW support, filesystem access independent of sandbox execution, and exclusive native mounts for both execution backends.

The [composite service](../server/opensandbox_server/services/composite_service.py) can route a two-vCPU template to Fast Sandbox and an image-based render to Kubernetes. The [Kubernetes adapter](../server/opensandbox_server/services/k8s/provider_common.py) maps `gpu` to `nvidia.com/gpu`. End-to-end validation needs KVM, a checkpoint-capable Firecracker environment, a Kubernetes GPU node and storage that can deliver private layers from the same revision store to both runtimes.

## Upgrade & Migration Strategy

Workspace use is opt-in. Existing sandbox requests, volume mounts, snapshots and file operations keep their current behavior. Deleting an ordinary sandbox does not implicitly publish a work result. Existing volumes and checkpoints require no conversion.

If a backend cannot supply the selected revision, exclusive mount or required checkpoint pairing, it must reject the operation before the workload runs. Clients that use only the existing sandbox APIs require no changes.
