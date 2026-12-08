---
title: Pool Allocated Pod Replacement
authors:
  - "@hnnynh"
creation-date: 2026-12-04
last-updated: 2026-12-04
status: draft
---

# OSEP-0036: Pool Allocated Pod Replacement

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Why pooled sandboxes cannot survive Pod deletion](#why-pooled-sandboxes-cannot-survive-pod-deletion)
  - [Why request-level volumes cannot close the gap](#why-request-level-volumes-cannot-close-the-gap)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Flow diagram](#flow-diagram)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [1. Pool API](#1-pool-api)
  - [2. Stable task-to-Pod binding](#2-stable-task-to-pod-binding)
  - [3. Pool controller replacement](#3-pool-controller-replacement)
  - [4. Replacement budget and give-up path](#4-replacement-budget-and-give-up-path)
  - [5. Pause and resume sub-path preservation](#5-pause-and-resume-sub-path-preservation)
  - [6. Configuration and documentation](#6-configuration-and-documentation)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Introduce an opt-in Pool policy, `spec.allocatedPodReplacementPolicy: Recreate`, for Kubernetes `BatchSandbox` resources in pooled mode (`spec.poolRef` is set). When an allocated pool Pod is deleted, for example by `kubectl drain`, the Pool controller recreates it under its reserved name, and the task scheduler re-dispatches the sandbox task to the replacement. Pool template volumes keyed by Pod name then reconnect to the same data. The reference setup is a ReadWriteMany PVC mounted with `subPathExpr: $(POD_NAME)`.

The design reuses what already exists: the name-keyed allocation in `sandbox.opensandbox.io/alloc-status`, the existing `alloc-release` handback as the give-up signal, and the in-memory budget pattern of [Pod Provision Failure Recovery](../docs/guides/pod-recovery.md). The policy defaults to `Never`. The public contract change is one additive optional field on the `Pool` CRD, plus an optional `poolUID` key in the `alloc-status` annotation. Lifecycle API, `specs/` and SDKs are unchanged. A separate, policy-independent fix keeps Pod-name-derived sub-paths stable across [pause and resume](0008-pause-resume-rootfs-snapshot.md).

## Motivation

### Why pooled sandboxes cannot survive Pod deletion

Deleting an active non-pooled Pod triggers same-name recreation from `spec.template` (`scaleBatchSandbox`). A PVC in that template is therefore reattached. Pooled mode skips scaling (`batchsandbox_controller.go`), and Pod deletion ends the sandbox instead:

- **Reservation is kept, nothing is supplied**: The Pool controller preserves the reservation of a missing allocated Pod ("Preserve the existing handback semantics for missing Pods" in `pool_controller.go`). The allocator computes `supplement = replicas - len(allocated)`, which stays 0.
- **The task fails and is released**: For an unfinished task, a terminating, missing, UID-changed or IP-changed Pod binding makes the scheduler mark the task `Failed` and `Released` (`hasValidPodBinding`, `releaseMissingPod` in `default_scheduler.go`). The BatchSandbox controller then writes `alloc-release`.
- **The API reports failure**: The Lifecycle Server maps `taskFailed > 0` to `Failed` / `TASK_FAILED` (`batchsandbox_provider.py`).

For pooled sandboxes created by the Lifecycle Server, bootstrap launches execd and the entrypoint through `spec.taskTemplate`, not through the container command. Such a sandbox cannot outlive its Pod even when its data lives outside the Pod. Routine node maintenance therefore terminates pooled sandboxes on the drained nodes.

### Why request-level volumes cannot close the gap

The Lifecycle Server rejects [OSEP-0003](0003-volume-and-volumebinding-support.md) `volumes` together with `extensions.poolRef`. This is structural: pool Pods are created before any sandbox is known, Pod volumes are immutable, and `subPath` / `subPathExpr` are fixed at Pod creation.

Operators can already mount a static PVC through `Pool.spec.template`. `pool_static_volume_test.go` verifies that `createPoolPod` preserves static PVC references and volume mounts. With a ReadWriteMany PVC and `subPathExpr: $(POD_NAME)`, each pool Pod gets its own directory. That directory is only useful across a deletion if the sandbox comes back under the same Pod name.

### Goals

- **Stable allocation identity**: Recreate a deleted allocated Pod under its reserved name for the same `BatchSandbox` and re-dispatch its task.
- **Data continuity through the Pool template**: Reconnect Pool template volumes keyed by `metadata.name`, with RWX plus `subPathExpr: $(POD_NAME)` as the reference setup.
- **Restart safety**: Keep task-to-Pod bindings recoverable from persisted state after a controller restart.
- **Bounded recovery**: Give up after a configurable number of attempts or time, falling back to today's failure behavior.
- **Stable sub-path across pause and resume**: Keep the Pod-name-derived sub-path when a pooled sandbox is paused and resumed.

### Non-Goals

- **Request-level volumes in pooled mode**: The Lifecycle Server keeps rejecting `volumes` together with `extensions.poolRef`.
- **Caller-chosen PVC or sub-path prefix**: Pooled mode cannot select storage per request.
- **Pool-provisioned per-Pod PVCs**: StatefulSet-style `volumeClaimTemplates` on `Pool` may be a follow-up.
- **Terminal Pod or container failures**: Recovering Pods that end in `Failed` is out of scope. Existing non-pooled provisioning recovery, including eligible admission failures, is unchanged.
- **Taskless pooled sandboxes**: A `BatchSandbox` without `spec.taskTemplate` has no task scheduler and therefore no replacement budget, so its Pods are not recreated. A BatchSandbox-level budget may be a follow-up.
- **Directory cleanup**: Removing per-Pod directories after a sandbox ends stays with the operator.
- **Connection continuity**: Existing connections are interrupted, and clients that cached a direct Pod IP endpoint must fetch it again.
- **Fast Sandbox runtime**: This proposal covers the Kubernetes `BatchSandbox` / `Pool` runtime only.

## Requirements

- **Opt-in**: With the default `Never`, Pod-loss handling is unchanged, including the scheduler identity tests and the reservation-preservation test.
- **Contracts**: Annotation keys do not change. `alloc-status` gains an optional `poolUID` key that existing readers ignore; `alloc-release` and `endpoints` are unchanged. The only API change is one additive optional `Pool` field.
- **Identity**: A replacement keeps the reserved name, stays allocated to the same `BatchSandbox` and is never handed to another sandbox. Each task is bound back to its own Pod, also after a controller restart.
- **Status**: While a replacement is pending, `taskFailed` stays 0 and the task is counted as pending.
- **Safety**: A Pod is recreated only after it is `NotFound`. Released names and deleting or terminal sandboxes are never recreated. Completed tasks are never reset while the controller still holds their outcome; after a controller restart the limit in [§2](#2-stable-task-to-pod-binding) applies.
- **Capacity**: Replacement creation shares `PoolMax` with buffer replenishment and comes before it.
- **Bounded**: Attempts and waiting time per Pod are limited. Exhaustion falls back to the existing `releaseMissingPod` path.

## Proposal

The Pool owner opts in. The following excerpt adds storage and replacement settings to an existing task-executor-enabled Pool template; it is not a complete manifest:

```yaml
apiVersion: sandbox.opensandbox.io/v1alpha1
kind: Pool
metadata:
  name: agent-pool
spec:
  allocatedPodReplacementPolicy: Recreate   # new, default Never
  recycleStrategy:
    type: Delete                            # default; Recreate needs Delete
  template:
    spec:
      volumes:
        - name: workspace
          persistentVolumeClaim:
            claimName: agent-workspace      # ReadWriteMany
      containers:
        - name: sandbox
          env:
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
          volumeMounts:
            - name: workspace
              mountPath: /workspace
              subPathExpr: $(POD_NAME)
```

### Flow diagram

```mermaid
sequenceDiagram
    participant K as kubectl drain
    participant P as Pool controller
    participant B as BatchSandbox controller
    participant S as Task scheduler
    participant R as Replacement Pod
    K->>P: allocated Pod agent-pool-abc deleted
    B->>S: binding of task sbx-0 invalid
    S->>S: rebind mode: clear IP/UID, keep pinned Pod name, task pending
    P->>P: reservation exists, Pod NotFound, sandbox active
    P->>R: create agent-pool-abc from current template
    R-->>S: Pod has task endpoint
    S->>R: re-dispatch task sbx-0 (bootstrap, execd, entrypoint)
```

The sandbox ID, the reservation and the Pod name stay the same. The Pod UID and IP change, and data under `/workspace` reconnects because the replacement mounts the same `$(POD_NAME)` directory.

### Notes/Constraints/Caveats

- **Deletion, not fencing**: Graceful deletion (drain, Eviction API, `kubectl delete`) ends in `NotFound`. On a lost node the Pod stays terminating until the node is removed, marked out-of-service or the Pod is force-deleted. API-level `NotFound` does not fence processes on an unreachable node, so force deletion requires node fencing or workloads that tolerate a concurrent writer.
- **Current template**: The replacement uses the current `Pool.spec.template` and carries the current `pool-revision` label. Rolling update still touches only idle Pods, but a replacement after a template change starts with the new spec. Data reconnects only if the current template keeps a compatible PVC reference and sub-path mapping.
- **At-least-once start**: The sandbox task runs again. The root filesystem, `emptyDir` volumes and in-memory state are reset; only volumes outside the Pod persist.
- **Endpoint change**: The Pod IP changes and the `endpoints` annotation is refreshed. New ingress requests resolve the endpoint from the informer cache and reach the replacement after convergence and task startup. Requests may fail during recovery.
- **Readiness**: `BatchSandbox.status.ready` counts Ready Pods, and a warm Pod is Ready before dispatch. As on first allocation, Pod readiness does not prove that execd is serving.
- **Recycle strategy**: `Recreate` takes effect only with `recycleStrategy.type: Delete` (the default). With another strategy the Pool behaves as `Never` and emits a `PodReplacementDisabled` Warning event when an allocated Pod goes missing. With `Restart` or `Noop`, the same Pod, and therefore the same `$(POD_NAME)` directory, would be reused by the next sandbox. A replacement stuck in `Unschedulable` or `ImagePullBackOff` would also block the give-up path: `Restart` rejects non-Running Pods, so `alloc-released` is never written, and `Noop` returns the unusable Pod as idle.
- **Directory cleanup**: A sample CronJob may delete directories with no matching Pod, but it must keep paths still referenced by active or paused sandboxes, including resumed sandboxes whose Pod names differ from the directory name.
- **Volume access mode**: ReadWriteMany is recommended. ReadWriteOnce volumes can delay the replacement while the volume detaches from the old node.
- **Auto-assign**: A sandbox created with `poolRef: "*"` follows the policy of the Pool it is assigned to. Callers that need replacement should name the Pool.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| A stale informer cache reports `NotFound` while the Pod still exists | Treat `AlreadyExists` on create as success after re-reading the Pod with the uncached reader and checking that the Pool owns it. Track creates with the existing name-keyed scale expectations. |
| A task binds to another sandbox Pod with a different directory | In rebind mode a task binds only to its pinned Pod name, derived from persisted `alloc-status` order. |
| Recycle and replacement race on the same reservation | Skip names in `alloc-release` or the released set. In rebind mode the scheduler does not emit `alloc-release` for a missing Pod until it gives up. |
| Replacement exceeds `PoolMax` while buffer Pods are created | Create replacement candidates first within `PoolMax`, and count them as not-ready Pods against the buffer's scale concurrency budget. |
| A user creates a Pod under a deleted reserved name | In rebind mode a task binds only to a Pod controlled by the Pool UID, so the task spec never reaches a Pod the Pool does not own. |
| Endless delete-and-recreate loops, or a replacement that never becomes usable | Attempt and timeout limits per (sandbox, Pod name). Exhaustion uses the existing give-up path. |
| A request reaches an old IP reused by another Pod | Binding checks keep preventing sends to endpoints already observed as stale. Races after the snapshot check remain possible, as today, until the task-executor gains owner fencing. |

## Design Details

### 1. Pool API

Add an optional field to `PoolSpec` in `kubernetes/apis/sandbox/v1alpha1/pool_types.go`:

```go
// AllocatedPodReplacementPolicy defines what happens when an allocated pool Pod is deleted.
type AllocatedPodReplacementPolicy string

const (
	// AllocatedPodReplacementNever keeps the current behavior: the sandbox task fails.
	AllocatedPodReplacementNever AllocatedPodReplacementPolicy = "Never"
	// AllocatedPodReplacementRecreate recreates the Pod under the same name for the same sandbox.
	AllocatedPodReplacementRecreate AllocatedPodReplacementPolicy = "Recreate"
)

type PoolSpec struct {
	// ...
	// +kubebuilder:validation:Enum=Never;Recreate
	// +kubebuilder:default=Never
	// +optional
	AllocatedPodReplacementPolicy AllocatedPodReplacementPolicy `json:"allocatedPodReplacementPolicy,omitempty"`
}
```

`Recreate` takes effect only with the `Delete` recycle strategy, which is also what an omitted `recycleStrategy` means (see [Notes/Constraints/Caveats](#notesconstraintscaveats)). Both controllers check this at runtime instead of through a CRD validation rule, because CEL validation needs Kubernetes 1.25 and the charts support 1.22. `make manifests generate` regenerates the CRD, DeepCopy and `manifests/charts/base/files/crds.yaml`. RBAC does not change, because the controller can already create Pods.

### 2. Stable task-to-Pod binding

Task names are `<sandbox>-<index>`, and the pooled Pod index comes from the persisted `alloc-status` order (`calPodIndex`). That order is stable: the Pool controller appends new allocations after the existing list (`getLatestAllocated`) and `SyncSandboxAllocation` stores it unchanged. Rebind mode pins task `<sandbox>-<i>` to `alloc.Pods[i]`, so the binding can be rebuilt from the annotation after a controller restart without new state.

- **Pinned initial assignment**: Today `assignTaskNodes` gives each unassigned task the first free, ready Pod, so with `alloc=[A,B]` and A not yet ready, task 0 takes B. In `Recreate` Pools the initial assignment is pinned as well: task 0 waits for A. `Never` Pools keep first-free assignment.
- **Policy resolution**: The BatchSandbox controller resolves the policy from the referenced Pool on every reconcile, independently of the fixed-capacity check, and passes it to the scheduler before recovery.
- **Policy changes**: Rebind mode applies to a sandbox only if every pinned task that is bound already sits on its pinned Pod. Tasks without a pin, such as ones left over from a scale-in, do not count. A sandbox allocated under `Never` whose bindings do not match the index order keeps `Never` semantics, and the controller emits a `PodReplacementDisabled` Warning event. The Pool controller does not see the bindings, so it may still recreate a deleted Pod of such a sandbox; the sandbox then hands the Pod back as under `Never`. Switching a Pool back to `Never` stops further replacements and keeps existing bindings. Tasks still waiting for a replacement give up through `releaseMissingPod` on the next reconcile, so they reach the normal release path instead of staying pending.

In rebind mode, when the binding of an unfinished task that is not being deleted and not `releasing` or `released` becomes invalid:

- **Unbind without failing**: Clear `IP` and `PodUID` and keep the pinned Pod name. The task is neither `Failed` nor `Released`, so no `alloc-release` is written and `taskFailed` stays 0.
- **Status accounting**: `scheduleTasks` checks released and terminal state first, then counts an unbound task (empty `IP`) as pending even though its Pod name is kept. A task that gives up therefore reaches the release path and `taskFailed`. In `Never` mode tasks are never unbound with a kept name, so the counts do not change.
- **Rebind to the pinned Pod only**: `assignPinnedTaskNodes` binds the task only when the Pod with the pinned name has a task endpoint and is controlled by the Pool. The normal `setTask` path then dispatches it again.
- **Keep completed outcomes**: A completed task keeps its result and is never reset, matching `releaseMissingPod`. Lifecycle Server bootstrap tasks do not complete while the sandbox is active. If a completed task's Pod is deleted and the controller then restarts, the outcome is no longer available from any executor, and the task is re-dispatched (at-least-once). This is the same limit noted in the existing recovery code.

Recovery after a restart is unchanged: it skips Pods without task endpoints, and an executor that does not answer fails scheduler creation so that the next reconcile retries. In rebind mode, an unbound task whose pinned Pod is missing after recovery, for example because it was deleted while the controller was down, starts the replacement budget as if its binding had just become invalid. A Pod under the pinned name that the Pool does not control counts as missing, so it cannot hold the task unbound without a deadline. In rebind mode, recovery also skips a Pod that the Pool does not control, even when its executor reports the task, so the task spec never returns to it.

### 3. Pool controller replacement

The Pool controller already confirms reservations whose Pods are not listed and skips the ones that return `NotFound`. With `Recreate`, a missing Pod becomes a replacement candidate when all of the following hold:

1. The reservation belongs to an existing `BatchSandbox` without a deletion timestamp.
2. The sandbox is not `Pausing`, `Paused`, `Completed`, `Succeed` or `Failed`, and has no terminal Pod failure condition.
3. The name is not in the sandbox's `alloc-release` or released set.
4. The sandbox has a `spec.taskTemplate`. Without one there is no task scheduler, and therefore no replacement budget or give-up path.
5. The sandbox's `alloc-status` records this Pool by name and UID. Allocator recovery keys recorded Pods under the sandbox's current `spec.poolRef`, so after a `poolRef` change, or after a same-name Pool is deleted and recreated, another Pool could otherwise recreate the old allocation from its own template. The Pool controller writes `poolUID` into `alloc-status` when it first allocates Pods to a sandbox and keeps the recorded value when it appends Pods. A record without `poolUID`, written by an older controller or backfilled from a legacy record, cannot be verified and is skipped. The BatchSandbox controller applies the same check before it enables rebind mode.

The controller builds the Pod as `createPoolPod` does, with the same labels, owner reference and current revision, but sets `Name` to the reserved name instead of using `GenerateName`. Today `scalePool` counts allocated Pods from the listed Pods only, so a missing reservation is invisible to it. Replacement candidates are created first, bounded by `PoolMax` only, and then count as not-ready Pods against the buffer's scale concurrency budget. They are not counted as allocated: otherwise surplus idle Pods above `bufferMax` would offset the replacement in the desired count, and neither the replacement nor the scale-in would happen. When `PoolMax` defers some replacements, for example after `poolMax` was lowered, the scale-in bound reserves their slots, so idle Pods are deleted to make room instead of the sandbox waiting until it gives up. Reservation accounting (`Status.Allocated`) is unchanged. A successful replacement emits a `PodReplaced` event on the Pool.

### 4. Replacement budget and give-up path

The budget lives in the BatchSandbox controller, which owns the task outcome. Like provisioning recovery, it is in memory and resets when the controller restarts. A task whose pinned Pod is missing after a restart starts a fresh budget, so it cannot stay pending forever:

- **Attempts**: Each transition of a pinned binding from valid to invalid counts one attempt per (sandbox, Pod name), limited by `pool-pod-replacement-max-attempts` (positive int, default 3).
- **Timeout**: The deadline `pool-pod-replacement-timeout` (duration, default 10m) starts when the binding becomes invalid and stays active until `setTask` succeeds on the replacement. Expiry exhausts the budget. This bounds replacements stuck in `Unschedulable` or `ImagePullBackOff` and replacements whose executor never answers.
- **Give-up**: On exhaustion the scheduler calls the existing `releaseMissingPod`. The task fails, `alloc-release` is written, and the Pool controller stops recreating because the name is now released. No new signal between the controllers is needed.

Give-up is visible through the existing task failure status and the controller log. A dedicated give-up event and a replacement metric are left to a follow-up.

### 5. Pause and resume sub-path preservation

Pausing a pooled sandbox copies the allocated Pod spec into `spec.template` and clears `spec.poolRef` (`completePause`); the resumed sandbox uses non-pooled lifecycle management and a Pod named `<sandbox>-0` (or the `podNamePrefix` name). Pause/resume supports a single replica only. Because `$(POD_NAME)` would then resolve to a different directory, `sourcePodTemplateForPause` resolves each supported `subPathExpr` against the source Pod. It sets `subPath` to the resolved value and clears `subPathExpr` in the same step, because Kubernetes rejects a mount that sets both. This applies to containers and init containers.

- **Supported expressions**: Literal text without `$`, plus `$(VAR)` references where `VAR` is an env var of the same container defined by a `metadata.name` field reference.
- **Unsupported expressions stay unchanged**: Escaped `$$`, other env sources, env values that reference other variables, and undefined or empty variables. Reproducing kubelet expansion for these cases is out of scope.
- **Workload view unchanged**: Env vars, commands and the Pod identity seen by the resumed workload are not changed.

This fix applies to every pooled pause, independent of the replacement policy, and can ship first as a bug fix.

### 6. Configuration and documentation

- **feature-flags**: Add `pool-pod-replacement-max-attempts` and `pool-pod-replacement-timeout` to `controller_config.go` with the same hot reload and invalid-value fallback as the pod recovery keys. Expose them as `controller.poolPodReplacement.*` Helm values. The `feature-flags` ConfigMap renders when either `podRecovery` or `poolPodReplacement` is set, and each block is wrapped in its own `with` so that an unset block is never dereferenced.
- **Docs**: Describe the policy and the RWX plus `subPathExpr` pattern in `docs/architecture/control-plane/operator.md`, add the keys to the `kubernetes/AGENTS.md` ConfigMap contracts, and document the recycle requirement, cleanup constraints and endpoint re-resolution next to the pod recovery guide.

## Test Plan

| Area | Cases |
|---|---|
| Scheduler unit | In rebind mode an invalid binding returns the task to pending with its pinned name, without `Failed` or `Released`. A task binds only to its pinned Pod, including on initial assignment when an earlier Pod is not ready, and never to a Pod the Pool does not control. With two replicas whose Pods are both deleted, each task gets its own Pod back. Completed tasks keep their outcome. `Never` keeps first-free assignment and the `pod_identity_test.go` and `stale_binding_test.go` behavior. |
| Status accounting | A pending replacement counts as pending with `taskFailed` 0. A task that gives up after being unbound reaches the release path and `taskFailed`. `Never` counts are unchanged. |
| Pool controller (envtest) | `Recreate` recreates a deleted allocated Pod under the same name with the current revision. Nothing happens while the Pod is terminating, for released names, for taskless sandboxes, for allocations recorded under another Pool, under an earlier same-name Pool UID, or without `poolUID`, or for deleting, paused, completed or terminally failed sandboxes. With `Restart` or `Noop` recycling, `Recreate` behaves as `Never` and the Pool emits `PodReplacementDisabled`. `AlreadyExists` is handled. Replacement plus buffer creation respects `PoolMax`, and a surplus idle Pod above `bufferMax` neither blocks the replacement nor survives the scale-in. A Pool at `PoolMax` deletes an idle Pod to make room for a deferred replacement. `alloc-status` order stays stable when allocations are appended. `Never` keeps the reservation-preservation test in `pool_controller_test.go`. |
| Budget | Attempt exhaustion, timeout before Pod readiness and timeout with an unresponsive executor all reach `releaseMissingPod`, write `alloc-release` and stop further recreation. |
| Policy changes | `Never` to `Recreate` applies rebind mode only when bindings match the index order. `Recreate` to `Never` stops replacement and keeps bindings, including a task already bound to its replacement, and a task still waiting for its replacement reaches `releaseMissingPod`. A task left over from a scale-in does not disable rebind mode. |
| Recovery | A controller restart after both Pods of a two-replica sandbox are deleted rebuilds the pinned bindings from `alloc-status` and re-dispatches each task to its own Pod. A pinned Pod that is missing after the restart, or replaced by a Pod the Pool does not control, starts the replacement budget and gives up at the timeout. A completed task whose Pod was deleted before the restart is re-dispatched to the replacement (at-least-once). |
| Pause | `sourcePodTemplateForPause` sets a literal `subPath` and clears `subPathExpr` for `$(POD_NAME)` in containers and init containers. Env vars stay unchanged. `$$`, other env sources and undefined variables are left as they are. |
| Helm | `helm template` renders the `feature-flags` ConfigMap correctly with only `podRecovery`, only `poolPodReplacement`, both, and neither set. |
| E2E (Kind) | Drain the node of an allocated Pod. The same-name Pod returns, execd answers, `taskFailed` stays 0, and a file written under the RWX `$(POD_NAME)` directory is still there. Repeat after pause and resume, and with a concurrent sandbox delete. |

## Drawbacks

- **Wider controller behavior**: The Pool controller recreates allocated Pods that it did not delete.
- **Template drift**: A replacement can start with a newer template than the original Pod.
- **Re-execution**: The task runs again, so workloads that are not idempotent at startup must handle it.
- **Pinned assignment**: In `Recreate` Pools a task waits for its own Pod instead of taking any free Pod, which can delay the first dispatch when an earlier Pod is slow to become ready.

## Alternatives

| Alternative | Why not chosen |
|---|---|
| Create pooled sandboxes with volumes in template mode | Gives up warm start, which is the reason to use a Pool. |
| Convert to template mode on Pod loss | Keeps the initial warm start, as pause already does, but changes lifecycle ownership on every loss and still needs a source template and a stable volume path. Without the lost Pod, the source spec must come from the current Pool template anyway. |
| Pool-provisioned per-Pod PVCs (`volumeClaimTemplates`) | Needs a PV per idle Pod, a PVC lifecycle, controller PVC RBAC and handling for pause. It can build on this proposal later. |
| Mount a caller-chosen volume into a running warm Pod | Kubernetes cannot add volumes to a running Pod. Dynamic remounting is outside the task-executor contract and may require additional privileges and mount-namespace integration. |
| Supply a fresh warm Pod instead of recreating | The data does not follow, because the new Pod has a different name and directory. |

## Infrastructure Needed

None.

## Upgrade & Migration Strategy

The `Pool` field is additive and defaults to `Never`, so Pod-loss handling is unchanged for existing Pools. The pause sub-path fix changes the template stored by every pooled pause, but resolves to the same path the source Pod used. Rollback means unsetting the field or rolling back the controller; a replaced Pod is an ordinary allocated Pod for an older controller. Operators adopting the pattern add the PVC, the `POD_NAME` env and `subPathExpr` to the Pool template, which rolls idle Pods through the existing update strategy.
