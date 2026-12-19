---
title: Kubernetes Deployment
description: Deploy OpenSandbox on Kubernetes with Helm — CRDs, controller, ingress gateway, lifecycle server, and optional Fast Sandbox runtime.
---

# Kubernetes Deployment

This guide covers deploying OpenSandbox on Kubernetes using the official Helm charts under [`manifests/charts/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts). Charts are versioned alongside releases in Git (`release-X.Y.Z` tags) rather than published to a separate Helm repository.

## Prerequisites

- Kubernetes 1.22+
- Helm 3.x and `kubectl` configured for your cluster
- For high-density Fast Sandbox deployments (`maxSandboxesPerPod` of `500–1,000` per Fastlet Pod), bare-metal KVM worker nodes with kubelet `podPidsLimit` set to `>= 65536` (or `-1` for unlimited); see [Fast Sandbox node prerequisites](#fast-sandbox-node-prerequisites)

## Deployment Order

When installing per-component charts, follow this strict order (the umbrella chart handles ordering automatically):

```text
base → opensandbox-controller → fast-sandbox* → ingress-gateway → opensandbox-server → opensandbox-node-agent*
```

\* `fast-sandbox` and `opensandbox-node-agent` are optional. When `fast-sandbox` is enabled, deploy it **before** `ingress-gateway` and `opensandbox-server`.

| Step | Chart | Role and Ordering Reason |
|------|-------|--------------------------|
| 1 | `base` | Installs `sandbox.opensandbox.io` and `sandbox.fast.io` CRDs, shared namespaces, and cluster RBAC. Install once per cluster. |
| 2 | `opensandbox-controller` | Reconciles `BatchSandbox`, `Pool`, and `SandboxSnapshot` CRs. Requires CRDs from `base`. |
| 3 | `fast-sandbox` *(optional)* | Firecracker microVM control plane (`FastPath`) and node DaemonSet. Must exist before gateway/server connect to FastPath (`:9090`). |
| 4 | `ingress-gateway` | Routes client HTTP, WebSocket, and gRPC traffic to ClusterIP-only sandbox Pods. Deploy before the server so endpoint announcements work immediately. |
| 5 | `opensandbox-server` | Lifecycle REST API. Requires `base` CRDs, a running controller, and (when used) the FastPath endpoint and gateway address. |
| 6 | `opensandbox-node-agent` *(optional)* | DaemonSet for node-level sandbox audit and log collection ([Node Agent](/guides/node-agent)). Order-independent. |

## Install

Clone the repository at the target release tag:

```bash
git clone https://github.com/opensandbox-group/OpenSandbox.git
cd OpenSandbox
git checkout release-1.3.0   # replace with your target release-X.Y.Z tag
```

### Configure API authentication

In non-interactive containers, `opensandbox-server` requires an API key at startup. Create the control-plane namespace (`opensandbox-system`), default workload namespace (`opensandbox`), and API key `Secret` (use an external secret manager in production):

```bash
kubectl create namespace opensandbox-system --dry-run=client -o yaml | kubectl apply -f -
kubectl create namespace opensandbox --dry-run=client -o yaml | kubectl apply -f -

read -s OPENSANDBOX_API_KEY
kubectl create secret generic opensandbox-api-key \
  --namespace opensandbox-system \
  --from-literal=api-key="${OPENSANDBOX_API_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -
unset OPENSANDBOX_API_KEY
```

Reference the Secret and ingress gateway in `values-server.yaml`:

```yaml
# values-server.yaml
server:
  replicaCount: 1
  env:
    - name: OPENSANDBOX_SERVER_API_KEY
      valueFrom:
        secretKeyRef:
          name: opensandbox-api-key
          key: api-key
  gateway:
    enabled: true
    host: gateway.example.com
```

::: warning Single-Active Server Default
Keep `server.replicaCount: 1` (using the chart's default `Recreate` deployment strategy). General multi-replica Server HA is not yet supported; `replicaCount: 2` is supported **only** for public snapshot coordination when backed by PostgreSQL on Kubernetes (see below).
:::

### Option 1: Umbrella chart (recommended)

Build sub-chart dependencies and install the umbrella release with `ingress-gateway` enabled:

```bash
cd manifests/charts
helm dependency build opensandbox

helm install opensandbox opensandbox \
  --namespace opensandbox-system \
  --set ingress-gateway.enabled=true \
  --set opensandbox-server.server.gateway.enabled=true \
  --set opensandbox-server.server.gateway.host=gateway.example.com \
  --set "opensandbox-server.server.env[0].name=OPENSANDBOX_SERVER_API_KEY" \
  --set "opensandbox-server.server.env[0].valueFrom.secretKeyRef.name=opensandbox-api-key" \
  --set "opensandbox-server.server.env[0].valueFrom.secretKeyRef.key=api-key"
```

*(Tip: pass `-f values-umbrella.yaml` with values nested under `opensandbox-server:`, `ingress-gateway:`, and `opensandbox-controller:` for cleaner Git management.)*

### Option 2: Per-component releases

```bash
# 1. CRDs and RBAC
helm install base manifests/charts/base

# 2. Kubernetes controller
helm install opensandbox-controller manifests/charts/controller \
  --namespace opensandbox-system

# 3. Ingress gateway (add --set gateway.fastpathEndpoint=... if using fast-sandbox)
helm install ingress-gateway manifests/charts/ingress-gateway \
  --namespace opensandbox-system

# 4. Lifecycle server
helm install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --values values-server.yaml
```

Verify the server rollout and health check:

```bash
kubectl rollout status deployment/opensandbox-server -n opensandbox-system --timeout=180s
kubectl port-forward -n opensandbox-system service/opensandbox-server 8080:80
# In another terminal: curl --fail http://127.0.0.1:8080/health
```

### Use PostgreSQL for server persistence

For durable snapshot and template metadata on Kubernetes, replace the default SQLite store with PostgreSQL:

```bash
read -s OPENSANDBOX_POSTGRESQL_DSN
kubectl create secret generic opensandbox-postgresql \
  --namespace opensandbox-system \
  --from-literal=dsn="${OPENSANDBOX_POSTGRESQL_DSN}" \
  --dry-run=client -o yaml | kubectl apply -f -
unset OPENSANDBOX_POSTGRESQL_DSN
```

Add `OPENSANDBOX_STORE_POSTGRESQL_DSN` to `server.env` and set `[store]` in `configToml` (remembering that `configToml` replaces the chart's full TOML file, so retain `[server]`, `[runtime]`, `[kubernetes]`, and `[ingress]` sections):

```yaml
server:
  replicaCount: 1
  env:
    - name: OPENSANDBOX_SERVER_API_KEY
      valueFrom:
        secretKeyRef:
          name: opensandbox-api-key
          key: api-key
    - name: OPENSANDBOX_STORE_POSTGRESQL_DSN
      valueFrom:
        secretKeyRef:
          name: opensandbox-postgresql
          key: dsn

configToml: |
  # Include the rest of the chart's default server configuration here (`port = 80`).
  [store]
  type = "postgresql"

  [store.postgresql]
  min_pool_size = 1
  max_pool_size = 10
  snapshot_recovery_interval_seconds = 15
```

## Common Production Settings

### Key server chart values

| Value | Default | Purpose |
|-------|---------|---------|
| `server.image.repository` / `tag` | `opensandbox/server` / chart `appVersion` | Override for private registries or custom builds |
| `server.replicaCount` | `1` | Keep `1` (`Recreate` strategy) except for PostgreSQL snapshot coordination |
| `server.env` | `[]` | Inject Secrets such as `OPENSANDBOX_SERVER_API_KEY` and `OPENSANDBOX_STORE_POSTGRESQL_DSN` |
| `configToml` | Default K8s TOML | Mounted at `/etc/opensandbox/config.toml` (keep `[server].port = 80` to match the Service) |
| `extraFiles` | `{}` | Mount additional ConfigMap files read-only at `/etc/opensandbox/<name>` (for example BatchSandbox YAML templates via `--set-file`); updates trigger automatic rollouts |
| `server.gateway.enabled` / `host` | `false` / `""` | Announce the `ingress-gateway` domain and matching `gatewayRouteMode` to SDK clients |
| `server.service.type` | `ClusterIP` | Set `LoadBalancer` or `NodePort` to expose the control plane externally |

For signed, expiring sandbox URLs, configure matching signing keys on both `ingress-gateway` and `opensandbox-server` — see [Secure Access](/guides/secure-access).

### Optional: Fast Sandbox runtime and system authentication

Deploy `manifests/charts/fast-sandbox` on bare-metal KVM nodes **before** `ingress-gateway` and `opensandbox-server`, and point `gateway.fastpathEndpoint` at `fast-sandbox-fastpath.opensandbox-system.svc:9090`. To enable verified TLS and Kubernetes ServiceAccount caller tokens on FastPath gRPC, follow [Fast Sandbox System Authentication](/guides/fast-sandbox-system-auth).

### Fast Sandbox node prerequisites

For high-density nodes hosting `500–1,000` Firecracker MicroVMs per Fastlet Pod (`maxSandboxesPerPod`), ensure kubelet `podPidsLimit` is at least `65536` or `-1` (unlimited). All nested MicroVM sub-cgroups (`<pod-slice>/fast-sandbox/fsb-*`) share the parent Fastlet Pod slice's cgroup v2 `pids.max`, which kubelet caps across `fastlet`, `egress`, `fastlet-proxy`, and every MicroVM. Be aware that although container-level `pids.max` (`3355441`) and `ulimit -u` (`unlimited`) look unbounded inside a container, the parent Pod slice still enforces the kubelet ceiling. ACK managed nodes default to `podPidsLimit: 16384` in `/var/lib/kubelet/ack-managed-config.yaml`, which causes burst create/teardown forks to fail with `cgroup: fork rejected by pids controller` and can abort `fastlet-proxy` with `fatal error: newosproc`; see [ACK Deployment](/deployment/ack) for ACK node bootstrap guidance.

Verify the configured kubelet limit and the resulting parent Pod slice `pids.max` on each worker node (`max` means `-1` / unlimited):

```bash
sudo grep -E '^[[:space:]]*podPidsLimit:' /var/lib/kubelet/ack-managed-config.yaml /var/lib/kubelet/config.yaml 2>/dev/null
for slice in /sys/fs/cgroup/kubepods.slice/kubepods-*.slice/kubepods-*-pod*.slice; do
  [ -r "$slice/pids.max" ] && echo "$(basename "$slice"): $(cat "$slice/pids.max")"
done
```

### Graceful shutdown and gateway probes

Both `server` and `ingress-gateway` charts expose `terminationGracePeriodSeconds` and container `lifecycle` hooks (for example a `preStop` `sleep 20` delay for external load-balancer deregistration), and `ingress-gateway` additionally supports `gateway.startupProbe` (useful on large clusters where initial informer sync takes longer):

```yaml
# Ingress gateway values (nest under ingress-gateway: in umbrella chart)
gateway:
  terminationGracePeriodSeconds: 90
  lifecycle:
    preStop:
      exec:
        command: ["/bin/sh", "-c", "sleep 20"]
  startupProbe:
    httpGet:
      path: /status.ok
      port: http
    periodSeconds: 2
    failureThreshold: 60
```

### Egress sidecar resources

When clients create sandboxes with `networkPolicy`, the server injects an egress sidecar container into non-pooled Pods. Set explicit `[egress]` requests and limits in `configToml` so namespace `LimitRange` defaults do not over-allocate capacity:

```toml
[egress]
image = "opensandbox/egress:release-1.3.0"
requests = { cpu = "25m", memory = "64Mi" }
limits = { cpu = "250m", memory = "256Mi" }
```

Give transparent TLS interception / [Credential Vault](/guides/credential-vault) higher memory limits than DNS/nftables-only policies.

### Controller cache scoping (large clusters)

By default, `opensandbox-controller` watches Pods and Jobs cluster-wide, which can consume excessive memory on large shared clusters:

- **Fixed workload namespaces**: Set `controller.namespaces: [opensandbox]` to restrict all informers (`BatchSandbox`, `Pool`, `SandboxSnapshot`, `Pod`, `Job`) to the listed namespaces.
- **Dynamic multi-tenant namespaces**: Leave `controller.namespaces` empty and filter Pod/Job informers by label selector instead (ensure Pool Pod templates also carry the chosen Pod label):

```yaml
controller:
  podLabelSelector: "batch-sandbox.sandbox.opensandbox.io/name"
  jobLabelSelector: "sandbox.opensandbox.io/sandbox-snapshot-name"
```

## Operator Metrics

The controller exposes standard `controller-runtime` Prometheus metrics (`controller_runtime_reconcile_*`, workqueue depth, Go runtime stats) when `controller.metrics.enabled` is set to `true` (disabled by default):

```yaml
controller:
  metrics:
    enabled: true
    port: 8080
    secure: false   # true enables HTTPS with TokenReview/SubjectAccessReview via opensandbox-metrics-reader ClusterRole
```

Separately, the elected leader exports low-cardinality OTLP business capacity metrics (`controller.pool.*`, `controller.batchsandbox.*`) when `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` is injected via `extraEnv`. For full metric names, attributes, and semantics, see [Telemetry — Kubernetes Controller](/guides/telemetry#kubernetes-controller).

## Upgrade

Check out the new release tag, rebuild umbrella dependencies if using the umbrella chart, and run `helm upgrade`:

```bash
git fetch --tags
git checkout release-1.3.0

# Umbrella chart
cd manifests/charts && helm dependency build opensandbox
helm upgrade opensandbox opensandbox --namespace opensandbox-system -f values-umbrella.yaml

# Or per-component release
helm upgrade opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --values values-server.yaml
```

## Uninstall

```bash
helm uninstall opensandbox -n opensandbox-system
```

CRDs carry `helm.sh/resource-policy: keep` and are retained on `helm uninstall` (along with `opensandbox-dataplane`). Delete them manually only when you want to remove all custom resources permanently:

```bash
kubectl delete crd \
  batchsandboxes.sandbox.opensandbox.io \
  pools.sandbox.opensandbox.io \
  sandboxsnapshots.sandbox.opensandbox.io
kubectl delete namespace opensandbox-dataplane
```

## Related

- [ACK Deployment](/deployment/ack) — Alibaba Cloud ACK cluster setup, KVM node pools, OSS, and GitOps rendering
- [Kubernetes Controller Architecture](/architecture/control-plane/operator) — `BatchSandbox`, `Pool`, and `SandboxSnapshot` design
- [Multi-Tenancy](/guides/multi-tenancy) — Namespace isolation and tenant RBAC
- [Telemetry](/guides/telemetry) — Prometheus and OTLP metrics/traces across cluster components
- [Helm Chart Restructure Migration](/reference/helm-chart-restructure-migration) — Migrating from older chart layouts
