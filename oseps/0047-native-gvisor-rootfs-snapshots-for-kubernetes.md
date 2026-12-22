---
title: Native gVisor Rootfs Snapshots for Kubernetes
authors:
  - "@Amaindex"
creation-date: 2026-12-17
last-updated: 2026-12-21
status: draft
---

# OSEP-0047: Native gVisor Rootfs Snapshots for Kubernetes

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Selecting the layer source](#selecting-the-layer-source)
  - [Capturing a consistent upper layer](#capturing-a-consistent-upper-layer)
  - [Recovering an interrupted freeze](#recovering-an-interrupted-freeze)
  - [Converting the stream](#converting-the-stream)
  - [Publication and restore](#publication-and-restore)
- [Test Plan](#test-plan)
  - [Prototype results](#prototype-results)
  - [Acceptance criteria](#acceptance-criteria)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

The containerd snapshotter can miss files written inside gVisor's root filesystem overlay. For eligible Kubernetes workloads, let the existing `rootfs-v1` image committer build its last image layer from [`runsc tar rootfs-upper`](https://gvisor.dev/docs/user_guide/rootfs_snapshot/). Keep the feature off by default and apply the same eligibility checks to snapshot creation and `BatchSandbox` pause.

## Motivation

In [#3075](https://github.com/opensandbox-group/OpenSandbox/issues/3075), pause and resume both succeeded, yet the resumed sandbox lost the user's files. The [image builder](../kubernetes/pkg/imagecommitter/image_containerd.go) asks containerd for the difference between the writable snapshot and its parent. Under gVisor's default `root:self` overlay, that difference can contain a private backing file while the guest sees a directory of newly created, modified and deleted files.

This matters especially for [pause and resume](0008-pause-resume-rootfs-snapshot.md). After a successful commit, the controller can delete the original Pod. A successful registry push proves the image was transferred. It says nothing about whether that image contains the user's changes.

OpenSandbox protects [snapshot creation](https://github.com/opensandbox-group/OpenSandbox/pull/1720) and [pause](https://github.com/opensandbox-group/OpenSandbox/pull/3076) by rejecting recognized gVisor handlers. The [review of #3311](https://github.com/opensandbox-group/OpenSandbox/pull/3311#issuecomment-7606351661) explains why a warning is insufficient. The server cannot infer the node's overlay configuration from the RuntimeClass.

A local experiment exercised three operations under `/workspace` on the container rootfs. It created `new`, overwrote `edit` and deleted a lower-layer file named `deleted`. The test checked all three results against the source in a fresh container. The last column uses gVisor's native import to isolate the capture step. The [image round trip](#prototype-results) below tests the proposed conversion.

| Source configuration | Relevant content in the host diff | Checks after host-diff restore | Checks after native tar replay |
| --- | --- | --- | --- |
| runc | Files and a whiteout | 3/3 | N/A |
| runsc `--overlay2=none` | Files and a whiteout | 3/3 | No overlay upper |
| runsc `root:self` | Only a filestore | 0/3 | 3/3 |
| runsc `root:memory` | Empty | 0/3 | 3/3 |
| runsc `root:dir=…` | Empty | 0/3 | 3/3 |

Each row represents one fixture. A filestore check alone misses the last two cases. Rejecting every empty diff would also reject a genuinely unchanged workload.

### Goals

- Preserve supported rootfs changes across a public snapshot and a pause/resume cycle, including deletions and replacement of lower directories.
- Keep the existing image format and restore flow. A compatible destination node needs only the published image and the normal workload configuration.
- Preserve the source on failure. An unsupported capture must never become a successful snapshot or authorize Pod deletion.

### Non-Goals

This proposal excludes process and memory checkpoints, application transactions, mounted volumes, separate tmpfs mounts such as `/tmp`, and migration between runtime classes. It leaves Docker, Fast Sandbox, QEMU, pools and multi-workload Pods unchanged.

## Requirements

1. Start with classic Kubernetes `BatchSandbox`, one replica, one non-pooled workload container on Linux amd64, containerd and a verified runsc overlay. The only allowed live peer is the infrastructure container that the Container Runtime Interface (CRI) implementation creates for the Pod sandbox. Reject all other live tasks, including injected sidecars, before freezing.
2. Require explicit operator opt-in and a compatible exporter on the source node. An unverified node keeps the existing rejection. A later mismatch fails the operation without retrying through the host diff.
3. Preserve the existing public API, `SandboxSnapshot` result format and registry credentials flow. Classic Kubernetes snapshots use `full` even when the layer comes from runsc. A request for `rootfsOnly` on an otherwise eligible Pod still fails [preflight](../server/opensandbox_server/services/k8s/snapshot_runtime.py) with HTTP 409 (`SNAPSHOT::UNSUPPORTED_RUNTIME`) before any snapshot record or Job is created.
4. Give the source node an independent deadline to abort capture and start recovery. Neither the commit Job timeout nor a retry can extend the freeze budget.

## Proposal

Add a second way to supply the final filesystem layer to `ContainerdImageBuilder`. Keep the normal `rootfs.CreateDiff` path for existing supported runtimes. Select the gVisor source before any pause or image write. Use a dedicated node-local exporter to perform the runtime operation, with the commit Job responsible for converting the stream and assembling the image. The diagram shows the two entry points for a Pod already identified as using gVisor.

```mermaid
flowchart TD
    S[Create snapshot] --> G{Eligible Pod and exporter?}
    P[Pause BatchSandbox] --> G
    G -->|No| X[Return HTTP 409]
    G -->|Yes| C[SandboxSnapshot controller]
    C --> J[Commit Job on the source node]
    J -->|Bound request| E[Node exporter]
    E -->|Upper tar and completion status| J
    J -->|Base image plus converted layer| R[Registry]
    R -->|Manifest digest| D[rootfs-v1 result]
```

The design decision for review is whether OpenSandbox should keep `rootfs-v1` as the common image contract and give a node-local component exclusive responsibility for freezing and exporting a gVisor sandbox. The first implementation PR can establish the conversion and restore tests independently of the deployment choice.

### Notes/Constraints/Caveats

The snapshot reflects the filesystem while execution is frozen. As with the existing image commit flow, work after that point falls outside the snapshot, including writes between thaw and Pod removal during pause. Applications that require a transaction boundary must quiesce their writers. A public snapshot leaves the source Pod running.

[Pausing the shared runsc kernel](https://github.com/gvisor/gvisor/blob/2321cd5c2068e360b9b6b38588d436c613251e28/runsc/boot/controller.go#L739-L749) stops execution in the infrastructure container too. The exporter pauses and resumes once through the workload task. It exports only the workload's upper layer. It never issues a second pause or resume for the infrastructure task.

### Risks and Mitigations

| Risk | Required behavior |
| --- | --- |
| A request selects the wrong workload | Authenticate the controller-created Job and bind one attempt to the snapshot UID, Job UID, node, Pod UID, container ID and sandbox generation. Resolve these independently on the node. Reject replays and replacements. |
| A workload influences host operations | The operator fixes the binary, state root and supported runtime profiles. Accept no executable, host path or arbitrary runsc arguments from a workload. Keep runsc state out of Job mounts and registry credentials out of the exporter. |
| Malformed or oversized input | Parse the stream without unpacking it on the host. Limit bytes, entry count, metadata, elapsed time and concurrency. Discard partial output. Do not log file contents. |
| A crash leaves a task frozen | The node supervisor journals pause ownership on persistent host storage and starts recovery on worker loss or timeout (30 seconds by default). [Recover unfinished operations](#recovering-an-interrupted-freeze) before accepting new work. Block publication and Pod deletion if thaw is uncertain. |

## Design Details

### Selecting the layer source

Use one operator policy for [snapshot preflight](../server/opensandbox_server/services/k8s/snapshot_runtime.py) and [pause admission](../server/opensandbox_server/services/k8s/batchsandbox_provider.py). It lists approved runtime handlers and exporter profiles. A profile identifies a tested combination of runsc release, overlay behavior, containerd runtime and layer conversion rules. For discovery, the exporter can renew a per-node Kubernetes Lease in the controller namespace with the node UID, profile and protocol version. Both the server and controller check its freshness against the actual source node. Only trusted infrastructure may publish this information. The exporter must still verify the live task at capture time.

| Decision point | Action |
| --- | --- |
| Known `runsc` or `runsc-*` handler, policy disabled, unsupported Pod or missing fresh capability | Return HTTP 409 before creating snapshot metadata or patching `spec.pause`. |
| Eligible workload and matching capability | Bind the request to the selected source and profile. The controller rechecks the live Pod before scheduling the source-node Job. |
| Identity, readiness or version changes after admission | Fail the accepted operation. Keep the source Pod and report the reason through the existing failure path. |
| Existing supported non-gVisor workload | Keep its existing backend. If node inspection unexpectedly finds runsc, stop before taking a host diff. |

The controller must enforce the same selection for objects created outside the server. Bind the selected profile and source Pod UID to the operation when admitted and carry them into the Job. Reject a changed Pod. Require a dedicated committer subcommand so an older binary fails on an unknown command. A Pod annotation alone cannot authorize an export.

### Capturing a consistent upper layer

The [snapshot controller](../kubernetes/internal/controller/sandboxsnapshot_lifecycle.go) already pins the Job to the source node and passes `SOURCE_POD_UID`. The node exporter runs a supervisor that owns the sandbox lock, timer and runtime lifecycle calls. A separate worker streams the archive so a blocked pipe cannot block the supervisor.

To identify the infrastructure container, look up the workload in CRI by its full container ID. Follow its `pod_sandbox_id` to a ready `PodSandboxStatus` and match the Pod UID. For the [containerd sandbox implementation](https://github.com/containerd/containerd/blob/v2.2.3/internal/cri/server/podsandbox/sandbox_run.go#L182-L200), require both a task ID equal to the full Pod sandbox ID and the runtime label `io.cri-containerd.kind=sandbox`. A container name, image or Pod annotation alone cannot qualify a peer.

1. **Resolve.** Bind the live Pod UID and workload name to one container ID and task start time. Under the sandbox lock, check live membership against containerd and runsc before pause and again before export. Reject missing or inconsistent identities and any extra live task. Verify the immutable platform manifest used to create that container and match its DiffID chain to the writable snapshot's parent. Reject tag drift or missing provenance. Recover required base content before freezing.
2. **Freeze.** Only enable profiles that restrict pause and resume to the supervisor for this sandbox generation. Reject an outstanding attempt, a pre-existing pause or a transition without changing it. [Record the attempt and arm the timer](#recovering-an-interrupted-freeze) before calling containerd to pause the running workload. Require raw containerd `PAUSED` and matching runsc `paused` state. The current [runtime adapter](../kubernetes/pkg/imagecommitter/runtime_containerd.go) groups `Pausing` with `Paused`, and the [orchestrator](../kubernetes/pkg/imagecommitter/orchestrator.go) can continue after a pause error. The gVisor path must bypass that best-effort loop.
3. **Export.** The exporter invokes `runsc --root=<state-root> tar rootfs-upper --file=/proc/self/fd/3 <container-id>` with an inherited pipe. Only the archive travels on that descriptor. This works independently of [gVisor's stdout fix](https://github.com/gvisor/gvisor/pull/18753). Require a complete tar stream, successful process exit and a final check of identity and paused state while holding the operation lock.
4. **Thaw.** The supervisor resumes only the task generation paused by this attempt. Verify that containerd and runsc both report it running before clearing the record and reporting success. Finish thaw before registry I/O. Use the same supervisor for recovery in place of the generic unpause Job.

The exporter communicates with the Job over a node-local channel. It must authenticate the caller and verify the live Job's ownership chain to the approved snapshot. Give each attempt a short-lived, single-use authorization. A stream ending without an explicit success result, including confirmation of thaw, fails the commit.

### Recovering an interrupted freeze

The supervisor keeps one journal file per sandbox on the source node's persistent filesystem. Only the supervisor may write this directory. The discovery Lease carries no pause ownership. Before requesting pause, persist a `pending` record with the operation ID, snapshot and Job UIDs, node and Pod UIDs, sandbox and container IDs, task start time, initial running state and deadline. Replace records atomically and sync the file and parent directory. If the initial write fails, do not pause. Once the freeze is confirmed, persist `paused` before starting the worker. If that write fails, abort and thaw immediately.

Allow **30 seconds by default** from recording intent through verified thaw. The supervisor arms a monotonic timer before issuing pause. On expiry, cancellation, worker failure or loss of the Job connection, fail the attempt, close the stream and begin recovery immediately, even if the worker is blocked. Discard partial output. This deadline bounds the time allowed for capture. A stalled runtime can still delay thaw.

If the supervisor crashes, the node service manager restarts it. Before advertising readiness, the restarted supervisor stops orphan workers and reconciles all unfinished records immediately. Recovery never grants a fresh budget.

- Recheck the recorded identities and settle any in-flight pause. If the same task is running, clear the record and fail the interrupted attempt.
- After restart, resume only if the journal says `paused`, both runtimes confirm the same paused generation and that exclusive policy remained in force. Verify thaw before clearing the record. A `pending` record alone cannot prove ownership after a lost reply.
- On uncertain ownership, identity mismatch or failed thaw, retain the record, block retries and Pod deletion, and alert the operator. Never resume a replacement or an externally paused task.

### Converting the stream

The Job converts entries under the existing containerd lease. A runsc upper tar encodes overlay operations differently from an [OCI changeset](https://github.com/opencontainers/image-spec/blob/v1.1.1/layer.md#whiteouts). For example, deleting a lower directory and recreating it with one new file must hide all of its old children.

| Native entry | Image layer entry |
| --- | --- |
| Zero-length character device `0:0` representing deletion of `workspace/old` | Empty regular file `workspace/.wh.old` |
| Directory `workspace/tree` with `trusted.overlay.opaque=y` | Directory with the internal attribute removed, plus empty `workspace/tree/.wh..wh..opq` before its new children |
| Supported file, directory, symlink or hard link | Preserve path, contents or link target, ownership, mode and supported metadata. Validate hard-link targets within the layer. |

Reject absolute or escaping entry paths, duplicate normalized paths, reserved `.wh.` names, unexpected device nodes, unknown overlay markers, unsupported xattrs and truncated archives. Preserve symlink text without following it. Require the root directory entry. A root-only archive is valid for a pristine upper. An empty byte stream is invalid. Some runsc versions can omit metadata or entries such as sockets. Qualify supported versions with restore tests, since a consumer cannot detect an entry the producer silently skipped.

Compute the DiffID over the converted, uncompressed layer and the blob digest over the compressed bytes. Verify the content size and `containerd.io/uncompressed` label, including on deduplication. Select the layer media type from the base image as the builder does today. On error, abort open ingests and release the lease. Only finalize an image after both the local conversion and the exporter have succeeded.

### Publication and restore

Reuse the image builder's config, history, manifest and push logic. Require a registry manifest digest for the selected container. Preserve the `rootfs-v1` result and existing digest-based [pause restore](../kubernetes/internal/controller/batchsandbox_pause_resume.go). The [public snapshot path](../server/opensandbox_server/services/k8s/snapshot_runtime.py) currently selects `imageUri`. For this backend, persist an immutable image reference derived from the returned manifest digest so that moving the tag cannot change a later restore. Test both consumers separately.

Only a complete result can transition the snapshot to `Succeed`. A failed upload, missing digest or uncertain thaw must not produce `READY` or permit pause to delete the Pod. On retry, reconcile any already uploaded manifest by digest before declaring success. A restored Pod needs no native tar, source filestore or runsc import flag.

## Test Plan

### Prototype results

A test-only prototype based on [OpenSandbox 514a201](https://github.com/opensandbox-group/OpenSandbox/commit/514a201a80f2eec67a13081728957159a61835b2) used runsc `release-20261214.0`, containerd 2.2.3, runc 1.3.5 and overlayfs on Linux amd64. It substituted the layer source in the Go image builder and used local OCI image archives for transport. After the source daemon stopped, a second containerd instance imported the images into an empty store on the same host.

Six captures covered the default overlay, an OCI base, memory and directory backing, a workload sharing a sandbox with an infrastructure task, and a task paused externally. All six images passed the file checks under both runsc and runc, for 12 restores. Checks included lower file deletion, directory recreation, links, mode and ownership, the SHA-256 digest of a file containing 4 MiB of zeros and a trailing marker and exclusion of a separate `/tmp` marker. The externally paused task remained paused. The proposed first release conservatively rejects that case.

Four negative cases produced no target image and left the source running. They covered injected pause failure, a reserved filename, a missing overlay and a mismatched runtime. The fixture used `ctr` with CRI annotations. It did not exercise kubelet, the snapshot controller, authenticated node export, registry push or cross-node restore.

### Acceptance criteria

- **Layer tests.** Apply the converted layer over a known base. Verify that `tree/live` survives and `tree/old` cannot reappear after directory replacement. Cover a pristine upper, malformed streams, unsupported metadata, hard links, large sparse inputs, limits and nonzero exporter exit after valid tar bytes. Test OCI and Docker schema 2 bases.
- **Admission.** Test both APIs with the feature off, stale readiness, mixed versions, a directly created snapshot, a replaced Pod, a restarted container, concurrent requests and an external pause. Check that `rootfsOnly` returns 409 with no snapshot record or Job. Keep existing runc tests green.
- **Sandbox membership.** Allow the matching infrastructure task and verify a single pause/resume pair. Reject a mismatched sandbox ID, an injected sidecar using the infrastructure image and a live ephemeral container before pause. Reject membership changes before export.
- **Recovery.** Inject a failed journal write, a lost pause reply, a killed Job or worker, supervisor restart, failed thaw and a missing commit result. Stall the pipe past the default deadline. Verify that recovery starts without waiting for the Job, that only an owned freeze is released and that no failed attempt publishes an image or deletes the Pod. Retry only after recovery.
- **Two-worker Kubernetes test.** Run a dedicated `BatchSandbox` on worker A. Repeat the file operations above. Create a public snapshot and restore a new sandbox on worker B. Separately pause on A, verify Pod removal only after digest publication, and resume on B. Use a real registry and an empty destination cache. Compare the files and manifest digest, including after retagging. Verify that the destination never reads worker A's runtime state.
- **Cost.** Record frozen time separately from upload time, along with bytes processed, peak memory and restore latency for many small files and large dirty layers. Exercise slow consumers and confirm the freeze budget triggers recovery.

## Drawbacks

Each source node needs a supervised exporter with access to runsc state and a persistent journal. Loss of the node or its journal requires operator intervention if the freeze cannot be accounted for. Backpressure during conversion can extend the freeze. A narrow version allowlist will initially exclude some otherwise functional installations. Image-based resume restarts processes from the image entrypoint.

## Alternatives

- **Verified `--overlay2=none`.** The host diff worked for this configuration in the fixture. It requires a different runtime setup and does not help users of the default overlay.
- **Detect filestore artifacts.** This can catch a known failure mode but cannot distinguish an unchanged filesystem from writes held entirely outside the host diff.
- **Restore the native tar directly.** This requires artifact distribution to the destination and an enabled runsc restore annotation. Converting once at capture keeps the image portable.
- **Use a persistent volume.** This is a good fit for workspace data. It leaves changes elsewhere in the rootfs, such as installed packages, outside the snapshot.

## Infrastructure Needed

Provide a pinned runsc test profile, two Kubernetes workers and a test registry. On eligible source nodes, provision the supervisor's journal outside the exporter container and configure automatic restart. The exporter can run as a separate service. Reusing the [node agent](0019-node-agent-sandbox-collection.md) would require a separate review of its permissions and failure isolation. Existing log collection deployments should gain no runtime privileges by default.

## Upgrade & Migration Strategy

1. Land conformance tests and the layer converter first. Keep the admission guards in place.
2. Deploy compatible controllers, committers and exporters before enabling server admission. Require version agreement and passing cross-node and recovery tests before opting in a profile. Exclude legacy reconcilers while the feature is enabled.
3. To roll back, disable admission for both entry points, drain active operations and verify that no owned freezes remain before removing exporters or downgrading controllers. Existing published images remain usable without the exporter. No snapshot migration is required.
