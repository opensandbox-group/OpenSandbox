---
title: Helm Chart Restructure Migration
description: Migrate from legacy kubernetes/charts deployments to the split manifests/charts layout (base CRDs, standalone ingress-gateway, and umbrella chart).
---

# Helm Chart Restructure Migration

OpenSandbox Helm charts live under [`manifests/charts/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts) and are split by component responsibility ([PR #1857](https://github.com/opensandbox-group/OpenSandbox/pull/1857)):

| Chart | Path | Migration Note |
|---|---|---|
| `base` *(new)* | `manifests/charts/base` | Cluster-scoped CRDs (`sandbox.opensandbox.io` and `sandbox.fast.io`), namespaces, and user-facing CRD RBAC |
| `controller` | `manifests/charts/controller` | Moved from `kubernetes/charts/opensandbox-controller` (no longer bundles CRDs) |
| `ingress-gateway` *(new)* | `manifests/charts/ingress-gateway` | Extracted from `opensandbox-server` into its own chart |
| `server` | `manifests/charts/server` | Moved from `kubernetes/charts/opensandbox-server` |
| `node-agent` | `manifests/charts/node-agent` | Moved from `kubernetes/charts/opensandbox-node-agent` |
| `fast-sandbox` *(optional)* | `manifests/charts/fast-sandbox` | Firecracker microVM control plane and node runtime |
| `opensandbox` *(umbrella)* | `manifests/charts/opensandbox` | Aggregates all charts above in a single Helm release |

## Upgrade Risks — Check Before Upgrading

### 1. Standalone controller releases with `crds.keep=false`

Because CRDs moved from `controller` into `base`, running `helm upgrade` on an older standalone controller release removes CRDs from that release's manifest:

- **Default installs (`crds.keep=true`) are safe**: Existing CRDs carry `helm.sh/resource-policy: keep`, so Helm retains them.
- **If you previously set `crds.keep=false`, do NOT upgrade in place** — Helm will delete the CRDs and Kubernetes will cascade-delete every `BatchSandbox`, `Pool`, and `SandboxSnapshot` in the cluster! Verify the annotation first (`kubectl get crd batchsandboxes.sandbox.opensandbox.io -o jsonpath='{.metadata.annotations}'`) and install `manifests/charts/base` before upgrading `opensandbox-controller`.

### 2. Umbrella gateway workload overrides moved to `ingress-gateway.*`

Gateway Deployment settings that used to sit under `opensandbox-server.server.gateway.*` (`image`, `replicaCount`, `port`, `providerType`, `logLevel`, `env`, `resources`, scheduling/security settings) are no longer read by the `server` subchart:

- Move gateway workload values under **`ingress-gateway.gateway.*`** (and set `ingress-gateway.enabled: true`).
- Keep only endpoint-announcement keys (`enabled`, `host`, `gatewayRouteMode`, `secureAccess`) under `opensandbox-server.server.gateway.*`.

## Updated Standalone Install Order

Standalone installs must apply `base` before `opensandbox-controller` (umbrella chart users continue using a single `helm install opensandbox` after `helm dependency build opensandbox`):

```bash
helm install base manifests/charts/base
helm install opensandbox-controller manifests/charts/controller \
  --namespace opensandbox-system --create-namespace
```

Resource names, Deployment selector labels, and server announcement keys remain unchanged. For full production installation instructions, see [Kubernetes Deployment](/deployment/).
