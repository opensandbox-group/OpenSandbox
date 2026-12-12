---
title: Review BatchSandbox pool assignment
description: Compare two default pool assignment profiles against the same BatchSandbox and Pool snapshots in a GitOps review.
---

# Review BatchSandbox pool assignment

Run `pool-assign-review` from the `kubernetes/` source directory for your target controller version. The command evaluates both `default` profiles against the same local snapshots and reports OpenSandbox application-level pool selection for those inputs. Kubernetes scheduling, pod readiness, and live changes to pool capacity are outside the report's scope.

## Prepare the snapshots

Use one YAML document per file. Set `spec.poolRef` to `"*"` and declare the namespace explicitly in the BatchSandbox and every Pool. The Pool snapshot is a `v1/List` of `sandbox.opensandbox.io/v1alpha1` Pools. Preserve the metadata, spec, and status that your profile uses. Each Pool must include `spec.capacitySpec.poolMax`, `status.allocated`, and `status.total`, even when their values are zero.

A BatchSandbox snapshot can include `spec.template` when you want to evaluate pool selection rules, such as predicates that inspect the requested image or resources. Omit `spec.template` from a live BatchSandbox that should receive pods from a pool. The pool reconciler skips allocation for BatchSandboxes with a template, even if automatic selection has written a pool name to `spec.poolRef`.

::: code-group

```yaml [batchsandbox.yaml]
apiVersion: sandbox.opensandbox.io/v1alpha1
kind: BatchSandbox
metadata:
  name: review-sandbox
  namespace: sandboxes
spec:
  poolRef: "*"
  replicas: 2
```

```yaml [pools.yaml]
apiVersion: v1
kind: List
items:
  - apiVersion: sandbox.opensandbox.io/v1alpha1
    kind: Pool
    metadata:
      name: pool-b
      namespace: sandboxes
    spec:
      capacitySpec:
        poolMax: 8
    status:
      allocated: 2
      total: 8
```

```yaml [profile-before.yaml]
apiVersion: v1
kind: ConfigMap
metadata:
  name: pool-assign-profiles
  namespace: opensandbox-system
data:
  profiles: |
    [{"name":"default","plugins":{"predicate":["capacity"],"score":[{"name":"resbalance","weight":100}]},"pluginConf":[{"name":"resbalance","args":{"strategy":"LeastAllocated"}}]}]
```

:::

Save the proposed ConfigMap revision as `profile-after.yaml`. Each ConfigMap must be named `pool-assign-profiles` and contain exactly one entry named `default` in the `data.profiles` JSON array. Use the namespace of the controller's ConfigMap, which may differ from the BatchSandbox namespace.

## Run the review locally

The [bundled snapshots](https://github.com/opensandbox-group/OpenSandbox/tree/main/kubernetes/cmd/pool-assign-review/testdata) demonstrate a weight-only change. Run from `kubernetes/`.

```bash
go run ./cmd/pool-assign-review \
  --batchsandbox cmd/pool-assign-review/testdata/batchsandbox.yaml \
  --pools cmd/pool-assign-review/testdata/pools.yaml \
  --before cmd/pool-assign-review/testdata/profile-before.yaml \
  --after cmd/pool-assign-review/testdata/profile-after.yaml
```

The report lists pools by name with their weighted score or the reasons they failed the profile's predicates. The capacity predicate requires `poolMax - allocated >= replicas`. Omitted replicas are treated as `1`. The highest score among eligible pools wins, with the lexicographically first Pool name breaking an exact tie.

In the bundled example, `pool-full` has one slot of capacity for a request of two replicas, so both profiles reject it. The original `LeastAllocated` weight gives `pool-b` a score of `75` and `pool-a` a score of `25`. With weight `0`, both eligible pools score `0`, and the name tie-break changes the winner from `pool-b` to `pool-a`.

An empty candidate list or a profile that rejects every pool is a valid result. The command reports `No eligible Pool` and exits with code `0`. As in the controller, the evaluator skips unknown plugins. Input and configuration errors, including a registered plugin that fails to initialize, go to stderr, leave stdout empty, and exit with code `1`.

## Add the report to a GitHub Actions job

In the GitOps workflow, prepare Go and place the four inputs in `snapshots/` under `GITHUB_WORKSPACE`. Run this step from the target OpenSandbox revision's `kubernetes/` directory. [GitHub Actions Job Summary](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary)

```bash
go run ./cmd/pool-assign-review \
  --batchsandbox "$GITHUB_WORKSPACE/snapshots/batchsandbox.yaml" \
  --pools "$GITHUB_WORKSPACE/snapshots/pools.yaml" \
  --before "$GITHUB_WORKSPACE/snapshots/profile-before.yaml" \
  --after "$GITHUB_WORKSPACE/snapshots/profile-after.yaml" \
  >> "$GITHUB_STEP_SUMMARY"
```
