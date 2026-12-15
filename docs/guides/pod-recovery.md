---
title: Pod Provision Failure Recovery
description: Automatically reschedule Kubernetes BatchSandbox pods stuck in node-local startup failures.
---

# Pod Provision Failure Recovery

When a new `BatchSandbox` Pod lands on an unhealthy Kubernetes node (for example, a node with a full disk causing `ErrImagePull` / `ImagePullBackOff`, or a kubelet local admission rejection), kubelet either retries indefinitely on the same broken node or leaves the Pod permanently `Failed`. `opensandbox-controller` automatically deletes and replaces stuck startup Pods so `kube-scheduler` can place them onto a healthy node.

## What Is Recovered (and What Is Excluded)

Recovery applies **only to non-pooled `BatchSandbox` Pods that have never reached `Ready`**:

| Failure Category | Tracked Reasons | Controller Action |
|---|---|---|
| **Node-local image pull failure** | `ErrImagePull`, `ImagePullBackOff` lasting longer than `stuckThreshold` | Deletes Pod to trigger rescheduling (up to `maxAttempts`). Active slow pulls (`ContainerCreating`) do **not** advance the failure timer. |
| **Broken image (permanent)** | Missing tag/manifest, nonexistent repository, or registry auth denial | Emits `ImagePullPermanentFailure` and **skips** replacement (rescheduling to another node cannot fix a bad image URI or missing pull Secret). |
| **Kubelet admission rejection** | `OutOf*` (`OutOfcpu`, `OutOfmemory`, `OutOfephemeral-storage`, `OutOfpods`) plus `NodeNotSchedulable`, `KubeletNotReady`, `UnexpectedAdmissionError`, `Evicted` | Deletes the terminal Pod so a replacement Pod is scheduled onto another node (up to `maxAttempts`). |
| **Excluded states** | `ContainerCreating`, `Unschedulable`, `CreateContainerConfigError`, `CrashLoopBackOff`, pooled `Pool` Pods | Left untouched (`kube-scheduler` handles `Unschedulable`; spec/app errors require user fixes). |

Once `maxAttempts` replacements are exhausted, the controller stops replacing the Pod, emits a `PodRecoveryLimitReached` Warning event, and leaves the sandbox `Pending` for operator investigation (patching the `BatchSandbox` template resets the counter).

## Configuration

Configure `controller.podRecovery` in the `opensandbox-controller` Helm chart (or under `opensandbox-controller.*` in the `opensandbox` umbrella chart). Settings render into the `feature-flags` ConfigMap in the controller namespace and **hot-reload automatically** without restarting the controller:

```yaml
controller:
  podRecovery:
    stuckThreshold: "1m"     # Time in a tracked failure state before replacement (keep < 1/3 of any client ready_timeout)
    maxAttempts: 3           # Max replacements per BatchSandbox template
    admissionReasons: ""     # Optional CSV overriding the non-OutOf* admission reason set
```

Direct `feature-flags` ConfigMap keys (in `opensandbox-system`): `pod-recovery-stuck-threshold` (`"1m"`), `pod-recovery-max-attempts` (`"3"`), and `pod-recovery-admission-reasons`.

## Events and Metrics

Inspect recovery events in the sandbox workload namespace:

```bash
kubectl get events -n <sandbox-namespace> | grep -E 'ReplacedStuckPod|PodRecoveryLimitReached|ImagePullPermanentFailure'
```

| Event / Metric | Meaning |
|---|---|
| `ReplacedStuckPod` (Normal Event) | Stuck startup Pod was deleted for rescheduling. |
| `PodRecoveryLimitReached` (Warning Event) | `maxAttempts` exhausted; inspect node health across the cluster. |
| `ImagePullPermanentFailure` (Warning Event) | Invalid image reference or missing registry credentials; replacement skipped. |
| `opensandbox_pod_recovery_replacements_total{condition}` | Counter of replaced startup Pods (`ImagePull` or `KubeletAdmission`). |
| `opensandbox_pod_recovery_skips_total{condition,reason}` | Counter of skipped Pods (`reason="permanent_failure"` or `"budget_exhausted"`). |
