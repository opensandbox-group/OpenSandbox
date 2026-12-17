---
title: Kubernetes Controller
description: High-level design of the OpenSandbox Kubernetes operator — BatchSandbox, Pool pre-warming, task orchestration, and SandboxSnapshot checkpoints.
---

# Kubernetes Controller

The Kubernetes controller is the operator behind container-backed sandboxes on Kubernetes. It reconciles three custom resources (`BatchSandbox`, `Pool`, and `SandboxSnapshot`) to deliver pod-level sandbox scheduling, constant-time allocation from pre-warmed pools, optional batch task orchestration, and OCI-backed pause/resume and snapshots.

![Controller resource model](../../public/images/operator-model.svg)

## Reconciler Architecture

The controller manager runs three independent, level-triggered reconcilers that coordinate purely through Kubernetes labels and annotations:

![Controller reconcilers](../../public/images/operator-reconcilers.svg)

- **`BatchSandboxReconciler`** — Manages sandbox lifecycle: provisions dedicated Pods (or claims warm Pods from a `Pool`), dispatches optional in-pod tasks, enforces absolute `expireTime`, and orchestrates `pause`/`resume` transitions.
- **`PoolReconciler`** — Maintains pre-warmed Pod capacity, assigns warm Pods to waiting `BatchSandbox` resources via allocation annotations (`sandbox.opensandbox.io/alloc-status`), paces scale-up/down, rolls out template revisions, and recycles released Pods.
- **`SandboxSnapshotReconciler`** — Executes node-local commit `Job`s to snapshot a sandbox's container rootfs (and optional QEMU VM state) into an OCI registry.

## Custom Resources

### `BatchSandbox`

`BatchSandbox` declaratively defines one or more sandboxes (`replicas`, default `1`):

- **Provisioning source**: Either a dedicated Pod `template` (with optional per-replica `shardPatches`) or a `poolRef` naming a pre-warmed `Pool` (or automatic pool selection when configured).
- **Lifecycle controls**: `expireTime` sets an absolute deletion timestamp; `pause: true|false` drives snapshot-based pause and resume for single-replica sandboxes.
- **Task orchestration**: Optional `taskTemplate` (and `shardTaskPatches`) instructs an in-pod task executor to run structured workloads with `preStart`/`postStop` hooks and configurable post-completion retention (`Retain` or `Release`).
- **Status reporting**: Separates infrastructure health (`Pending`, `Succeed` when Pods are running and ready, `Pausing`, `Paused`, `Resuming`, `Completed`, `Failed` with structured `PodFailed` conditions) from task execution counters.

#### Dedicated Pod replacement

`spec.podReplacementPolicy` defaults to `Recreate`, cannot be combined with `poolRef`, and is intended to be set at creation time (changing it after creation is unsupported). Set it to `Never` (or pass `extensions["kubernetes.podReplacementPolicy"] = "Never"` at creation) to prevent a fresh Pod from silently replacing a started sandbox. Once the controller records a replica's Pod UID in `status.startedPods`, deletion, termination, or a different UID transitions the sandbox to terminal `Failed` with `PodFailed=True`, reason `PodLost`. This policy is separate from the Pod's container `restartPolicy`.

Provisioning retries remain possible before a start is recorded, and a successful pause clears `status.startedPods` so resume can restore from the snapshot. Upgrade CRDs first, then the controller, then the server and opt-in callers.

### `Pool` (Two-Level Pre-Warmed Capacity)

Creating a Pod from scratch incurs Kubernetes scheduling, kubelet admission, and image-pull latency. `Pool` eliminates this cold-start path by holding pre-warmed Pods ready for constant-time assignment:

![Pool capacity model](../../public/images/operator-pool-capacity.svg)

- **Ready buffer (`bufferMin` .. `bufferMax`)**: Unallocated Pods that are already `Running` and `Ready`. Claiming a sandbox assigns a buffer Pod immediately and triggers background replenishment.
- **Total capacity (`poolMin` .. `poolMax`)**: Bounds all active, starting, and allocated Pods owned by the pool. Scaling and rolling template updates are paced by `maxUnavailable` caps to prevent cluster thundering herds.
- **Recycle strategies**: When a sandbox releases a pooled Pod, `recycleStrategy` determines whether the Pod is replaced (`Delete`, default clean state), restarted in place (`Restart`), or reused directly (`Noop`).

::: info Pool Trade-Offs
Because pooled Pods start before a create request arrives, per-request `entrypoint` and `env` are injected post-allocation via the in-pod task contract rather than mutating the Pod spec, and pod-level shapes like custom `volumes` or per-request `networkPolicy` sidecars must be defined on the `Pool` template upfront.
:::

### `SandboxSnapshot`

`SandboxSnapshot` powers both [Pause & Resume](/guides/pause-resume) and public container snapshots on Kubernetes. Targeting a running `BatchSandbox`, the controller schedules a commit `Job` on the source node to persist the writable container rootfs (`rootfs-v1`) — or guest memory and device state under the [QEMU VMState contract](/guides/qemu-vmstate-snapshots) (`qemu-v1`) — to an OCI registry.

![Pause/resume phases](../../public/images/operator-pause-phases.svg)

During a pause, once the snapshot reaches `Succeed`, the controller releases the sandbox's Pod (freeing compute and pool slots); on resume, it recreates the Pod from the committed snapshot image while preserving the original sandbox ID.

## Related

- [Kubernetes Deployment](/deployment/) — Installing the `base` CRDs and `opensandbox-controller` chart, cache scoping, and metrics
- [Pause & Resume](/guides/pause-resume) — Configuring registry credentials and snapshot pause/resume
- [Telemetry](/guides/telemetry#kubernetes-controller) — Prometheus reconciler metrics and OTLP pool capacity metrics
