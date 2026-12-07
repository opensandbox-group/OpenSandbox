---
title: Kubernetes Controller
description: The operator that runs sandboxes on Kubernetes — its three custom resources, the reconciler design behind constant-time delivery, and task orchestration.
---

# Kubernetes Controller

The controller is the Kubernetes operator behind container-backed sandboxes. It watches three custom resources and turns them into running sandboxes with pod-level scheduling, pre-warmed pools for constant-time delivery, optional task orchestration, and snapshot-based pause/resume. The lifecycle server creates and manages these resources on behalf of API clients, but the resources are ordinary Kubernetes objects — visible, auditable, and directly usable.

![Controller resource model](../../public/images/operator-model.svg)

## High-level design

The controller manager runs three reconcilers, one per custom resource. Each follows the standard Kubernetes pattern: watch the desired state, diff it against observed pods, and converge with idempotent operations.

![Controller reconcilers](../../public/images/operator-reconcilers.svg)

- **BatchSandboxReconciler** — owns sandbox pods: scales them in direct (non-pooled) mode, parses pool allocations, schedules tasks, enforces `expireTime`, and drives the pause/resume handoff (`internal/controller/batchsandbox_controller.go`).
- **PoolReconciler** — owns pool pods and watches `BatchSandbox` objects: schedules warm pods to waiting sandboxes, scales the buffer, rolls out template updates, and processes evictions (`internal/controller/pool_controller.go`).
- **SandboxSnapshot reconciler** — turns a `SandboxSnapshot` into a commit `Job` on the source node and records the pushed image results (`internal/controller/sandboxsnapshot_controller.go`).

Two contracts connect the reconcilers without coupling them:

- **Allocation annotations.** The pool reconciler writes `sandbox.opensandbox.io/alloc-status` (allocated pods, `poolRef`, generation) and `alloc-release` on the `BatchSandbox`; the `endpoints` annotation carries resolved endpoints consumed server-side. Pods carry the `sandbox.opensandbox.io/pool-name` and `pool-revision` labels.
- **Task dispatch.** The batch reconciler runs an in-process `TaskScheduler` that assigns tasks to pods and calls the task-executor HTTP server running inside each sandbox pod.

## BatchSandbox

`BatchSandbox` is the workhorse: one or many identical sandboxes described declaratively.

| Spec field | Meaning |
|---|---|
| `replicas` | Number of sandboxes (default 1) |
| `template` | The pod template every replica starts from |
| `podNamePrefix` | Optional prefix applied when creating a dedicated Pod. The controller appends a suffix derived from the BatchSandbox UID and the replica index. Existing Pods retain their names when the prefix changes. |
| `poolRef` | Allocate from a named `Pool` instead of scheduling fresh pods; mutually exclusive with `template` |
| `shardPatches` | Per-replica patches applied on top of `template` — one replica can differ in image, env, or resources |
| `taskTemplate` | Optional process each replica runs after allocation, executed by an in-pod task executor |
| `shardTaskPatches` | Per-replica variants of `taskTemplate` — heterogeneous tasks across one batch |
| `taskResourcePolicyWhenCompleted` | What happens to sandbox resources when its task reaches Succeeded/Failed: `Retain` (default) keeps them until deletion, `Release` frees them immediately |
| `expireTime` | Absolute expiration time at which the controller begins deletion |
| `pause` | Pause/resume intent: `true` pauses, `false` resumes. The controller never clears the field; it acks progress via `status.pauseObservedGeneration`, which also gates re-entry |

If `poolRef` is empty, the controller can still auto-select a pool using configurable profiles: predicate plugins (capacity, image, resource, node selector) filter candidates, then a scoring plugin (least-allocated by default) picks one (`internal/controller/poolassign/`).

Status separates sandbox health from task progress: `replicas` / `allocated` / `ready` and `phase` / `conditions` describe the runtime; `taskRunning` / `taskSucceed` / `taskFailed` / `taskPending` / `taskUnknown` counters plus `taskLastErrorMessage` describe tasks.

When a `BatchSandbox` fails, the lifecycle API reports the active `PodFailed` condition's reason, such as `ContainerFailed`, `InitContainerFailed`, `PodFailed`, or `PodDisrupted`. `PodDisrupted` means Kubernetes reported `DisruptionTarget=True` on the failed Pod. `Evicted` alone does not imply disruption: a Pod that exceeds its own storage limit can also report `Evicted`. The message includes available container exit details, the sample Pod's reason, and the active disruption condition's reason. Clients should use `status.state == "Failed"` to detect failures in general; `FAILED` remains the fallback when there is no active `PodFailed` reason.

## Pool

`Pool` holds pre-warmed pods so that allocation becomes a claim on existing capacity instead of a scheduling round-trip.

| Spec field | Meaning |
|---|---|
| `template` | The pod template warm pods start from |
| `capacitySpec` | `bufferMin`/`bufferMax` govern the ready band; `poolMin`/`poolMax` bound the whole pool |
| `scaleStrategy` | `maxUnavailable` caps how fast the pool scales (absolute or percentage, default 25%) |
| `updateStrategy` | Same cap for rolling out template changes across existing pods |
| `recycleStrategy` | What happens when an allocated pod is released back: `Delete` (default), `Restart`, or `Noop` |
| `allocatedPodReplacementPolicy` | What happens when an allocated pod is deleted: `Never` (default) hands it back and fails its task; `Recreate` recreates it under the same name |

Status reports `total` / `allocated` / `available` / `updated` plus a `revision` identifying the current template version — a SHA-256 hash (first 8 bytes) of the template. `total` counts the pods the pool accounts for: non-terminated pods plus pods that are still allocated to a sandbox (they stay owed until handback), including terminal-phase pods and pods that are already terminating, so `allocated / total` stays a utilization fraction. Terminal idle pods are excluded from `total` and `updated`; a terminating allocated pod stays in `total` until its reservation is handed back but no longer counts toward `updated`; no terminal pod is ever counted as `available`, because it can never serve again — otherwise a pool with a dead buffer would look healthy. Unreaped terminal pods still hold their slot in the `poolMax` budget until the controller reclaims them.

### Pool design

The pool maintains a **two-level capacity model**:

![Pool capacity model](../../public/images/operator-pool-capacity.svg)

- **Buffer** — warm, unallocated pods that are Running and Ready. This is what allocations draw from, kept between `bufferMin` and `bufferMax`. The controller continuously reconciles toward this band: an allocation that drains the buffer triggers a scale-up; released capacity above `bufferMax` triggers a scale-down.
- **Total pool** — everything the pool owns that can still serve or still owes to a sandbox, allocated or not, bounded by `poolMin` and `poolMax`. Pods that are still starting count toward the total but are never advertised as available buffer, so the pool never promises capacity it cannot hand out. Terminal pods (Failed or Succeeded) count only while they are still allocated to a sandbox; terminal idle pods are excluded from the reported total. Unreaped terminal pods keep consuming the `poolMax` budget, so a pool with unreaped terminal pods can report `total` below `poolMax` while it is not creating replacements.

Scaling is deliberately paced: each reconcile creates or deletes at most `maxUnavailable` pods (minus the ones already not-ready), so a burst of allocations produces a measured ramp of new pods, not a thundering herd.

**Allocation and return.** Allocating is a constant-time claim on a warm pod: the pool reconciler schedules pods to waiting sandboxes, then persists the assignment via the allocation annotations. When the sandbox using a pod goes away, the pod returns to the pool and the `recycleStrategy` decides its fate:

- `Delete` (default) — the returned pod is replaced with a fresh one, so every allocation starts from the template's clean state.
- `Restart` — containers restart in place: cheaper than a full pod churn, still scrubbing process state.
- `Noop` — returned as-is: fastest, but filesystem and process state leak into the next allocation.

**Template updates.** Editing the pool template changes the revision; the controller deletes idle pods still on the old revision (never pods allocated to a sandbox) and replenishes at the new revision under `updateStrategy` caps, with `status.updated` tracking progress.

**Eviction.** Labeling an idle pool pod with `pool.opensandbox.io/evict` requests its removal. The controller protects pods already allocated to a `BatchSandbox`, deletes idle ones, and lets replenishment restore the buffer.

**Allocated pod replacement.** By default, deleting a pod that is allocated to a sandbox (node drain, the Eviction API, or `kubectl delete`) fails its task and hands the pod back to the pool. With `allocatedPodReplacementPolicy: Recreate`, the pool recreates the pod under the same name from the latest pool template, ahead of buffer replenishment and within `poolMax`, and the sandbox reruns the task on it. Each task stays pinned to the pod at its position in the allocation, so a pod volume whose path depends on the pod name, such as a `ReadWriteMany` claim mounted with `subPathExpr: $(POD_NAME)`, returns to the same task. The policy takes effect only with the `Delete` recycle strategy (the default), because `Restart` cannot recycle a replacement that never ran and `Restart` or `Noop` would hand the pod-name data to the next sandbox; with another strategy the pool behaves as `Never` and emits a `PodReplacementDisabled` warning. Only sandboxes with a task template that were allocated while the policy was `Recreate` qualify, and only when `alloc-status` records this pool by name and UID, so a same-name pool recreated later and allocations written by an older controller are never resurrected; deleting, pausing, paused, completed, and terminally failed sandboxes do not. The pod gets a new IP, so clients reconnect through the refreshed endpoints. A task gives its pod back after `pool-pod-replacement-max-attempts` replacements (default 3) or when it is not running on a replacement within `pool-pod-replacement-timeout` (default `10m`); both live in the `feature-flags` ConfigMap. The controller never cleans up per-pod directories on shared volumes.

**Exhaustion.** When no eligible pool has a free slot, the controller sets the `PoolAllocationPending` condition (reason `PoolCapacityExhausted`) on the waiting `BatchSandbox` and rechecks every 5 seconds; the server waits up to a bounded window and surfaces a retryable `429` if capacity never frees up. A slot released during that window can still satisfy the request.

### Lifecycle-API constraints on pools

Because pool pods exist before any request, the lifecycle API cannot inject per-request state into them:

- `entrypoint` / `env` are delivered as a post-allocation task, not by rewriting the pod — seeing the original template in the pod spec is expected.
- `volumes` and `networkPolicy` cannot be combined with a pool reference; configure them in the pool template up front.
- Pool pods must satisfy the task contract (in-pod task executor, bootstrap entrypoint, execd installed) for lifecycle-API use.

## Task orchestration

Tasks are optional: a `BatchSandbox` without a `taskTemplate` is pure allocation. With one, each replica runs a defined process — uniform across the batch, or customized per sandbox through shard patches.

A process task can run **Local** (inside the task-executor container, the default) or **Remote** (inside the main container via `nsenter`), selected per task with `execMode`. Process tasks also support `preStart` and `postStop` lifecycle hooks: a failed or timed-out `preStart` prevents the main process from starting, and `postStop` runs on every terminal outcome, including deletion — suitable for staging inputs and persisting outputs to mounted volumes.

API deletion and TTL expiration finish task cleanup, including `postStop`, before deleting or recycling pods. Direct foreground deletion of the BatchSandbox, or deletion of its Pool or pods, can bypass this ordering.

The task scheduler binds each task to a Pod instance by name, UID, and IP. Once the controller observes that the bound Pod is terminating, missing, or has a different identity or IP, the scheduler stops querying and sending tasks to that endpoint, including stop requests. It also skips terminating Pods during task assignment and recovery. A task whose binding is gone is marked failed and released locally, and a completed task keeps its recorded outcome. Requests already in flight can still reach the endpoint.

## SandboxSnapshot

`SandboxSnapshot` is the checkpoint record behind pause/resume. Its spec is a single field — the target `BatchSandbox` name (same namespace); the controller resolves the pod and node. Registry, push credentials, and snapshot type come from controller startup flags, not the spec. Status carries the outcome: a `Pending → Committing → Succeed / Failed` phase, a `format` of `rootfs-v1` (default) or `qemu-v1`, per-container committed image URIs with immutable config digests, the source pod and node, and — for the QEMU contract — a separate VM-state image with payload digests and a restore-compatibility summary. See [QEMU VMState Snapshots](/guides/qemu-vmstate-snapshots).

Pausing persists the rootfs, pushes it to the configured registry, and releases pods and pool slots; resuming recreates the workload from the snapshot image with the same sandbox ID. Pause/resume is limited to single-replica sandboxes (`spec.replicas=1`). During pause the controller manages an internal snapshot named after the sandbox; the commit runs as a job on the source node. Registry credentials, retention, and capacity planning are operator concerns — deleting a snapshot record does not delete the pushed images.

![Pause/resume phases](../../public/images/operator-pause-phases.svg)

Set `--snapshot-image-uri-template` (Helm: `controller.snapshot.imageURITemplate`) to customize snapshot image names before the initial push. An empty template preserves the default naming rule; see [custom image names](/guides/pause-resume#custom-image-names) for the named fields and date/timezone formatting helpers.

## Reading status

The phase reports sandbox runtime health; the conditions explain it. Both are Kubernetes-native and inspectable with plain `kubectl`.

| Phase | Meaning |
|---|---|
| `Pending` | No running, ready sandbox pod observed yet |
| `Succeed` | At least one sandbox pod is running and ready — the steady state, **not** task completion |
| `Pausing` / `Paused` / `Resuming` | Pause/resume transitions |
| `Failed` | Terminal runtime failure — inspect conditions and pod events |
| `Completed` | Terminal: the main container exited 0 under a restart policy that will not bring it back (`Never`, or `OnFailure` which restarts only non-zero exits). The `Ready` condition carries the pod, exit code, and finish time; the pod and CRD are retained until `expireTime`, pause/resume are refused, and task scheduling stops |

Conditions (`Ready`, `Progressing`, `Paused`, `PauseFailed`, `ResumeFailed`, `PodFailed`, `PoolAllocationPending`) carry reasons and messages; count a condition only when it exists with status `True`, and check `status.observedGeneration` against `metadata.generation` before trusting post-update status.

## Performance

With pooling enabled, measured delivery of 100 sandboxes:

| Scenario | Total time |
|---|---|
| SIG Agent-Sandbox (concurrency 1 / 10 / 50) | 76.4 s / 23.2 s / 33.9 s |
| BatchSandbox | 0.92 s |

## Installing

Install the CRDs and controller through the base and controller Helm charts (or Kustomize for development); the [Kubernetes Deployment](/deployment/) page walks through the full stack, and the [controller source](https://github.com/opensandbox-group/OpenSandbox/tree/main/kubernetes) documents chart values and local builds.
