---
title: Kubernetes Deployment
description: Deploy OpenSandbox on Kubernetes — CRDs, controller, lifecycle server, and optional components, with Helm deployment order and configuration.
---

# Kubernetes Deployment

This guide covers deploying OpenSandbox on Kubernetes: the cluster foundation (CRDs), the controller, the lifecycle server, and the optional components (ingress gateway, node agent, fast-sandbox runtime).

Charts are versioned sources in the [OpenSandbox repository](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts). They are installed from a checkout of a `release-X.Y.Z` tag — standalone chart packages are not published.

## Prerequisites

- Kubernetes 1.22+
- Helm 3.x
- `kubectl` configured for your cluster

## Deployment Order

Install the charts in this order:

```text
base → opensandbox-controller → fast-sandbox* → ingress-gateway → opensandbox-server → optional components
```

\* `fast-sandbox` is optional, but when used it must be installed **before** the ingress gateway and the server. `ingress-gateway` is required for Kubernetes deployments — sandbox Pods are ClusterIP-only, so client traffic routes through the gateway. It is installed **before the server** so the server announces it from the first install.

| Step | Chart | Why it comes here |
|------|-------|-------------------|
| 1 | `base` | Owns the `sandbox.opensandbox.io` CRDs, the fast-sandbox CRDs (`sandbox.fast.io`), shared namespaces, and user-facing OpenSandbox CRD RBAC. Everything else depends on these objects existing. Install once per cluster. |
| 2 | `opensandbox-controller` | Reconciles `BatchSandbox`, `Pool`, and `SandboxSnapshot` objects created by you and by the server. Requires the CRDs from `base`. |
| 3 | `fast-sandbox` (optional) | Firecracker runtime (`sandbox.fast.io`), including its control-plane ServiceAccounts and RBAC. Must be installed **before the server**: the server's `[runtime]`/fsb configuration points at the FastPath gRPC endpoint (`fast-sandbox-fastpath...svc:9090`) and watches `sandbox.fast.io` objects at startup. Keep `systemNamespace`/`resourceNamespace` in sync with `base`. Skip if you only use the default Kubernetes runtime. |
| 4 | `ingress-gateway` | Required for Kubernetes deployments: sandbox Pods are ClusterIP-only and client traffic routes through the gateway. Installed before the server so the announcement is configured from the first install. When serving sandboxes through the fsb runtime, point `gateway.fastpathEndpoint` at the FastPath service from the previous step. |
| 5 | `opensandbox-server` | The lifecycle REST API that creates and deletes sandboxes. Requires the CRDs from `base`, a running controller, and — when serving sandboxes through the fsb runtime — the FastPath endpoint from the fast-sandbox release. Announces the ingress gateway through `server.gateway.*`. |
| 6 | `opensandbox-node-agent` (optional) | Node-level sandbox data collection. Order-independent. |

If you use the umbrella chart, this order is handled for you in a single release.

## Fast Sandbox system authentication

FastPath business RPCs support optional Kubernetes-issued caller tokens (`audience: fast-sandbox-fastpath`) over verified TLS. System authentication and TLS are disabled by default (`callerAuth.enabled: false` / `fastpath_auth_enabled = false`) for zero-prerequisite compatibility; when enabled, `opensandbox-server` and `opensandbox-ingress-gateway` automatically mint and refresh short-lived ServiceAccount tokens and FastPath authorizes each call by component profile (`server` vs. `gateway`) and workload namespace.

For step-by-step setup (in-cluster, external Server with `kubeconfig`, and rolling upgrades), see the [Fast Sandbox System Authentication guide](/guides/fast-sandbox-system-auth).

## Install

Check out the version you want to deploy:

```bash
git clone https://github.com/opensandbox-group/OpenSandbox.git
cd OpenSandbox
git checkout release-1.1.0   # or main for development
```

### Option 1: Umbrella chart (recommended)

One release installs every component with the correct ordering:

```bash
cd manifests/charts

# Package the sub-charts (charts/ is git-ignored, rebuilt every time)
helm dependency build opensandbox

helm install opensandbox opensandbox \
  --namespace opensandbox-system \
  --create-namespace
```

Optional components default to off. For Kubernetes deployments, enable the ingress gateway — sandbox Pods are ClusterIP-only and client traffic routes through it:

```bash
helm install opensandbox opensandbox \
  --namespace opensandbox-system \
  --create-namespace \
  --set ingress-gateway.enabled=true
```

### Option 2: Per-component releases

```bash
# 1. Cluster foundation: CRDs + RBAC
helm install base manifests/charts/base

# 2. Controller
helm install opensandbox-controller manifests/charts/controller \
  --namespace opensandbox-system \
  --create-namespace

# 3. Ingress gateway (required on Kubernetes; see Deployment Order)
helm install ingress-gateway manifests/charts/ingress-gateway \
  --namespace opensandbox-system

# 4. Lifecycle server
helm install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --create-namespace
```

### Configure API authentication

By default, the server refuses to start without an API key in a non-interactive container. Create both the control-plane namespace and the default sandbox workload namespace, then store the key in a Kubernetes `Secret`:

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

Reference the Secret from a values file:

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
```

Use an external secret manager instead of creating the Secret manually in production environments.

The chart installs the server into `opensandbox-system`, while the default `configToml` creates sandbox and pool resources in `opensandbox`. If you change `[kubernetes].namespace` in `configToml`, create that namespace instead of `opensandbox` before submitting workloads.

::: warning Single-active Server default
The chart defaults to `server.replicaCount: 1`. Keep one active Lifecycle Server unless you deliberately use the PostgreSQL-backed Kubernetes public snapshot topology documented below. That exception coordinates public snapshots only; it does not provide general multi-replica Server HA. The Server Deployment uses the `Recreate` strategy so an upgrade stops the active Server before starting its replacement; expect a brief API interruption during upgrades.
:::

### Use PostgreSQL for server persistence

Create a Secret containing the PostgreSQL connection string:

```bash
read -s OPENSANDBOX_POSTGRESQL_DSN
kubectl create secret generic opensandbox-postgresql \
  --namespace opensandbox-system \
  --from-literal=dsn="${OPENSANDBOX_POSTGRESQL_DSN}" \
  --dry-run=client -o yaml | kubectl apply -f -
unset OPENSANDBOX_POSTGRESQL_DSN
```

In `values-server.yaml`, keep the default `server.replicaCount` at `1`, add the Secret-backed environment variable below, and add the shown `[store]` tables to the complete `configToml` value:

```yaml
server:
  replicaCount: 1
  env:
    - name: OPENSANDBOX_STORE_POSTGRESQL_DSN
      valueFrom:
        secretKeyRef:
          name: opensandbox-postgresql
          key: dsn

configToml: |
  # Keep the rest of the chart's complete server configuration here.
  [store]
  type = "postgresql"

  [store.postgresql]
  min_pool_size = 1
  max_pool_size = 10
  snapshot_recovery_interval_seconds = 15
```

::: info
The chart default remains one Server replica. You may explicitly set `server.replicaCount: 2` for multi-active public snapshot handling only when both replicas use the same PostgreSQL database and the Kubernetes runtime. SQLite and Docker snapshot execution do not support this multi-active topology.
:::

### Install the server with the API key and verify

Install the server referencing your values file:

```bash
helm install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --create-namespace \
  --values values-server.yaml
```

Wait for the Deployment and verify the API health endpoint:

```bash
kubectl rollout status deployment/opensandbox-server \
  --namespace opensandbox-system \
  --timeout=180s

kubectl port-forward \
  --namespace opensandbox-system \
  service/opensandbox-server 8080:80
```

In another terminal:

```bash
curl --fail http://127.0.0.1:8080/health
```

### Important values

| Value | Purpose | Notes |
|-------|---------|-------|
| `server.image.repository` | Server image registry and repository | Override for a private mirror or custom build. |
| `server.image.tag` | Server image version | Defaults to the `release-<appVersion>` image published with the chart version; override only for custom builds. |
| `server.replicaCount` | Number of server Pods | Defaults to `1`; general multi-replica Server HA is not supported yet. |
| `server.env` | Additional container environment variables | Use it with `secretKeyRef` for `OPENSANDBOX_SERVER_API_KEY`. |
| `configToml` | Complete server configuration | Mounted at `/etc/opensandbox/config.toml`; overriding it replaces the complete default TOML, including the workload namespace. |
| `server.gateway.enabled` | Announce an ingress gateway to clients | Defaults to `false`. The gateway itself is deployed by the [ingress-gateway chart](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/ingress-gateway). |
| `server.service.type` | Service type for the server | Defaults to `ClusterIP`. Use `NodePort` or `LoadBalancer` for access from outside the cluster; pin the port with `server.service.nodePort`. |
| `namespaceOverride` | Namespace used by chart resources | Defaults to `opensandbox-system`. |

The server container and its Service use port `80`. Keep `[server].port = 80` when replacing `configToml` unless the chart templates are also updated to use a different port. The Service is `ClusterIP` by default; set `server.service.type` to reach the server from outside the cluster.

### Configure shutdown and startup timing

The server and ingress-gateway charts expose `strategy`, `terminationGracePeriodSeconds`, and container `lifecycle` under `server` and `gateway`, respectively. Defaults preserve the existing deployments: the server uses `Recreate`, the gateway leaves its strategy to Kubernetes, and neither chart overrides the Pod grace period or adds hooks. The server also falls back to `Recreate` when `server.strategy` is missing or empty, including upgrades with `--reuse-values` from an older release. An explicit grace period of `0` is supported, but gives the process no time to finish requests.

For an external load balancer, choose a pre-stop delay long enough for deregistration and a Pod grace period that also leaves time for shutdown. For example, add this to the standalone server values:

```yaml
server:
  terminationGracePeriodSeconds: 90
  lifecycle:
    preStop:
      exec:
        command: ["/bin/sh", "-c", "sleep 20"]
```

The command must exist in the selected image. These hooks do not implement application-level graceful shutdown or guarantee that long-lived connections finish. Keep the server's default `strategy: {type: Recreate}` unless your deployment explicitly supports overlapping active servers; setting `RollingUpdate` does not add general multi-replica HA.

The gateway also accepts `gateway.startupProbe`. A startup probe prevents liveness and readiness probes from running until startup succeeds, which can accommodate a long initial informer-cache sync. For example, in the standalone gateway values:

```yaml
gateway:
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1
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

With the umbrella chart, nest the server values under `opensandbox-server` and the gateway values under `ingress-gateway` (and set `ingress-gateway.enabled: true`).

### Mount additional server configuration files

The standalone server chart's `extraFiles` maps file names to literal text. Each entry is stored in the server ConfigMap and mounted read-only at `/etc/opensandbox/<name>`. For example, to supply the template referenced by the default `configToml`, use:

```bash
helm upgrade --install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --values values-server.yaml \
  --set-file 'extraFiles.example\.batchsandbox-template\.yaml=./my-template.yaml'
```

Use the appropriate complete BatchSandbox template for your deployment. If you choose another file name, also update `[kubernetes].batchsandbox_template_file` in the complete `configToml` value. For the umbrella chart, use the `opensandbox-server.extraFiles` prefix.

File names must be single ConfigMap-compatible names (letters, digits, `.`, `_`, and `-`, at most 253 characters), cannot be `.` or start with `..`, and cannot be `config.toml`. The chart reserves `fastpath-ca` when `server.fastpath.caConfigMap` is set. Contents must be strings and are not evaluated as Helm templates. Keep secrets in Kubernetes Secrets rather than `extraFiles`.

Adding, removing, renaming, or changing an extra file changes `checksum/config` on the server Pod template and triggers a rollout. With no extra files, the existing config checksum is preserved. Avoid overriding `checksum/config` through `server.podAnnotations` if you want automatic configuration rollouts.

### Configure egress sidecar resources

When a create request includes `networkPolicy`, the lifecycle server adds an egress sidecar to each non-pooled sandbox Pod. Namespace `LimitRange` defaults apply to this container when it does not declare resources, which can reserve substantially more capacity than basic DNS/nft enforcement needs.

Add optional resource settings to the `[egress]` section of `configToml`:

```toml
[egress]
image = "opensandbox/egress:release-1.1.0"
requests = { cpu = "25m", memory = "64Mi" }
limits = { cpu = "250m", memory = "256Mi" }
```

You can omit either `requests` or `limits`. Treat these values as a starting point and tune them from observed usage; Credential Vault and transparent mitmproxy generally need more headroom than basic DNS/nft enforcement.

### Ingress gateway (required on Kubernetes)

Sandbox Pods on Kubernetes are ClusterIP-only — client traffic reaches sandboxes through the ingress gateway (`[ingress] mode = "gateway"`, the Kubernetes-oriented mode; the Docker runtime uses `direct` and does not need the gateway). Install the gateway **before the server**, then include the announcement in the server install:

```bash
helm install ingress-gateway manifests/charts/ingress-gateway \
  --namespace opensandbox-system \
  --set gateway.fastpathEndpoint=fast-sandbox-fastpath.opensandbox-system.svc:9090
```

Install the server with the announcement enabled (or `helm upgrade` an existing server release with the same flags):

```bash
helm install opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --set server.gateway.enabled=true \
  --set server.gateway.host=gateway.example.com \
  --values values-server.yaml
```

Keep `server.gateway.gatewayRouteMode` in sync with `gateway.gatewayRouteMode` of the gateway chart. For signed, expiring sandbox routes, configure the shared secure-access key ring on both charts — see [secure-access keys](https://github.com/opensandbox-group/OpenSandbox/blob/main/manifests/HELM-DEPLOYMENT.md#secure-access-keys-osep-0011).

### Optional: fast-sandbox runtime

The `fast-sandbox` chart adds the Firecracker (`sandbox.fast.io`) runtime. Install it **before the ingress gateway and the lifecycle server** (see [Deployment Order](#deployment-order)): the server's `[runtime]`/fsb configuration points at the FastPath gRPC endpoint this chart creates. It also requires `base` first, KVM-capable nodes, and companion images built from a pinned upstream commit — see the [fast-sandbox runtime deployment guide](https://github.com/opensandbox-group/OpenSandbox/blob/main/manifests/HELM-DEPLOYMENT.md#fast-sandbox-runtime-firecracker).

## Upgrade

Upgrade the umbrella release from a newer checkout:

```bash
git fetch --tags
git checkout release-1.2.0

cd manifests/charts
helm dependency build opensandbox
helm upgrade opensandbox opensandbox --namespace opensandbox-system
```

For a per-component server release:

```bash
git checkout release-1.2.0
helm upgrade opensandbox-server manifests/charts/server \
  --namespace opensandbox-system \
  --values values-server.yaml
```

For the complete values reference and local development installation, see the [`opensandbox-server` chart README](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts/server).

## Controller Cache Scoping (Large Clusters)

The controller-manager watches Pods and Jobs through its informer cache. By default the cache is cluster-wide: on large shared clusters (hundreds of namespaces) the deserialized objects kept resident can exceed the controller's memory limit during startup cache sync, and the controller Pod gets OOM-killed before it reaches Ready.

Scope the cache to the namespaces that hold your workloads with the `opensandbox-controller` chart value `controller.namespaces` (umbrella key: `opensandbox-controller.controller.namespaces`):

```yaml
controller:
  namespaces:
    - opensandbox
```

The equivalent controller flag is `--namespaces=ns-a,ns-b`; an empty value keeps the cluster-wide default.

::: warning List every workload namespace
The scope applies to all informers: Pools, BatchSandboxes, their Pods, and snapshot commit Jobs are only watched and reconciled inside the listed namespaces. Multi-tenant deployments whose BatchSandboxes spread across many namespaces should leave the value empty.
:::

### Filter Pods and Jobs by label

For multi-tenant deployments with dynamic namespaces, leave `controller.namespaces` empty and configure label selectors for the Pod and Job informers. BatchSandbox, Pool, and SandboxSnapshot resources continue to be watched across the cluster.

```yaml
controller:
  podLabelSelector: "batch-sandbox.sandbox.opensandbox.io/name"
  jobLabelSelector: "sandbox.opensandbox.io/sandbox-snapshot-name"
```

These values set `--pod-label-selector` and `--job-label-selector`, respectively. Both default to empty, which applies no label filter. Invalid Kubernetes label selectors stop the controller at startup. When you also set `controller.namespaces`, Pods and Jobs must match both the namespace scope and the corresponding selector. In the umbrella chart, set these values under `opensandbox-controller.controller`.

::: warning Include every managed workload
The Pod selector above matches Pods created directly by BatchSandboxes. If you use Pools, choose a label common to the BatchSandbox and Pool Pod templates and make sure existing Pods also carry it before enabling the selector. The Job selector above matches both snapshot commit and unpause Jobs. When a commit Job's Pod is outside the Pod selector, the controller reads the commit result directly from the Kubernetes API.
:::

## Operator Metrics

The operator (controller-manager) exposes standard [controller-runtime](https://book.kubebuilder.io/reference/metrics) Prometheus metrics — reconcile rate and latency (`controller_runtime_reconcile_*`), work-queue depth, client-go request counts, and Go runtime stats. The endpoint is **disabled by default** (`--metrics-bind-address=0`).

Enable it through the `opensandbox-controller` chart values:

| Value | Default | Purpose |
|-------|---------|---------|
| `controller.metrics.enabled` | `false` | Expose the `/metrics` endpoint (sets `--metrics-bind-address`) |
| `controller.metrics.port` | `8080` | Port for the metrics endpoint |
| `controller.metrics.secure` | `false` | Serve over HTTPS with authn/authz (`--metrics-secure`); set `false` for plain HTTP scraping |

```yaml
controller:
  metrics:
    enabled: true
    port: 8080
    secure: false   # plain HTTP, e.g. for a PodMonitoring/ServiceMonitor scrape
```

- With `secure: false` the endpoint is plain HTTP and can be scraped directly (no TLS or bearer token).
- With `secure: true` the controller-runtime filter authenticates and authorizes each scrape via `TokenReview`/`SubjectAccessReview`. The chart then provisions two `ClusterRole`s automatically:
  - `opensandbox-metrics-auth-role` (bound to the manager) — lets the controller run the auth checks.
  - `opensandbox-metrics-reader` (**not** bound by the chart) — grants `get` on the `/metrics` non-resource URL. Bind it to your scraper's `ServiceAccount` (e.g. Prometheus) and have the scraper present that account's bearer token.

Point your Prometheus stack at the `metrics` container port (for example via a `ServiceMonitor` or `PodMonitoring`).

### Business capacity metrics

The elected controller also exports low-cardinality business capacity metrics over OTLP/HTTP when `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` is set. This is independent of the controller-runtime Prometheus endpoint and remains disabled when neither variable is configured.

```yaml
extraEnv:
  - name: OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
    value: http://otel-collector.observability:4318/v1/metrics
```

| Metric | Unit | Attributes | Description |
|--------|------|------------|-------------|
| `controller.pool.pods` | `{pod}` | `namespace`, `pool_name`, `state` | Current Pool Pods, where `state` is `total`, `allocated`, `available`, or `updated` |
| `controller.pool.cpu.requested` | `{cpu}` | `namespace`, `pool_name`, `state` | Scheduler-equivalent CPU requests represented by total, allocated, or available Pool Pods |
| `controller.pool.memory.requested` | `By` | `namespace`, `pool_name`, `state` | Scheduler-equivalent memory requests represented by total, allocated, or available Pool Pods |
| `controller.batchsandbox.count` | `{batchsandbox}` | `namespace`, `phase`, `allocation_mode` | Current BatchSandbox objects by lifecycle phase and pool/direct mode |
| `controller.batchsandbox.pods` | `{pod}` | `namespace`, `state`, `allocation_mode` | Desired, current, allocated, and ready BatchSandbox Pod counts |
| `controller.capacity.collect.duration` | `s` | None | Time spent reading cached objects and collecting one capacity snapshot |

The metrics deliberately omit sandbox, BatchSandbox, and Pod identifiers. Only the leader exports them, so multiple controller replicas do not duplicate cluster totals. An unset initial BatchSandbox phase is exported as `Unknown`. Derive Pool utilization from `allocated / total` and calculate peak, valley, or percentile capacity in the telemetry backend. To keep the ratio at or below 1, `total` counts non-terminal, non-terminating pods and outstanding allocations for terminal, terminating, or deleted pods. The `controller.pool.cpu.requested` and `controller.pool.memory.requested` series count resource requests only for non-terminal, non-terminating pods. Actual CPU and memory usage remains available from kubelet/cAdvisor rather than being duplicated here.

Each collection reads all Pools and BatchSandboxes from the controller manager's informer cache, then performs one cached, owner-UID-indexed Pod list for every non-deleting Pool. Collection CPU and memory therefore grow linearly with the number of cached Pools, BatchSandboxes, and Pool-owned Pods, without issuing one API-server list request per Pool. The OpenTelemetry periodic reader exports every 60 seconds by default; `OTEL_METRIC_EXPORT_INTERVAL` can change the interval in milliseconds. Monitor `controller.capacity.collect.duration` and validate the target cluster scale before shortening that interval. If OTLP setup fails after an endpoint is configured, the controller continues reconciling and logs the failed setup stage together with the endpoint environment variable and a credential-stripped endpoint.

## Configure the Server for Kubernetes

Generate a Kubernetes-oriented server config:

```bash
opensandbox-server init-config ~/.sandbox.toml --example k8s
```

Key Kubernetes-specific configuration sections:

| Section | Purpose |
|---------|---------|
| `[kubernetes]` | Workload provider, BatchSandbox template file |
| `[agent_sandbox]` | Agent sandbox settings |
| `[ingress]` | Ingress gateway for sandbox traffic routing |
| `[secure_runtime]` | Secure container runtime (gVisor, Kata) |

See [Configuration](/getting-started/configuration) for the full reference.

### Run with an arbitrary UID (OpenShift)

The server image sets `HOME=/root` and makes `/root` group-writable, so the default SQLite database at `$HOME/.opensandbox/opensandbox.db` can be created when the pod runs with an arbitrary UID. The process must be in group 0: OpenShift's restricted SCC adds the arbitrary UID to group 0 automatically; on other clusters set `runAsGroup: 0` through `server.podSecurityContext` or `server.containerSecurityContext`. With a non-zero GID and no group-0 membership, the database write is still denied.

If you persist the SQLite database on a volume, make sure the volume stays writable by group 0 across pod restarts, or use PostgreSQL.

## Components on Kubernetes

| Component | Deployment | Purpose |
|-----------|-----------|---------|
| CRDs + RBAC (`base`) | Cluster-scoped | `BatchSandbox`, `Pool`, `SandboxSnapshot` and `sandbox.fast.io` API types |
| Server | Deployment | Lifecycle control plane |
| Controller (operator) | Deployment | Manages BatchSandbox/Pool CRDs |
| Ingress gateway | Deployment | Routes traffic to sandboxes; required on Kubernetes deployments |
| Egress | Sidecar | Per-sandbox egress policy enforcement |
| Execd | Built into sandbox images | In-sandbox execution |
| Node agent | DaemonSet | Optional node-level sandbox data collection |
| fast-sandbox | Deployment + DaemonSet | Optional Firecracker control plane and node runtime |

## Uninstall

```bash
helm uninstall opensandbox -n opensandbox-system
```

CRDs carry the `helm.sh/resource-policy: keep` annotation and are retained across uninstalls; the `opensandbox-dataplane` namespace (created by `base` for fast-sandbox) is kept as well. Delete them manually once their data is no longer needed:

```bash
kubectl delete crd batchsandboxes.sandbox.opensandbox.io \
  pools.sandbox.opensandbox.io \
  sandboxsnapshots.sandbox.opensandbox.io
kubectl delete namespace opensandbox-dataplane
```

## Related

- [Kubernetes Overview](/architecture/control-plane/operator) — Operator features and CRDs
- [Pause & Resume](/guides/pause-resume) — Snapshot-based pause/resume on Kubernetes
- [Secure Container](/guides/secure-container) — gVisor and Kata on Kubernetes
- [Sandbox Network Security](/guides/network-security) — Cluster-wide egress isolation baseline (CIDRs, domains, ports)
- [Helm charts source](https://github.com/opensandbox-group/OpenSandbox/tree/main/manifests/charts) — Chart sources and values reference
