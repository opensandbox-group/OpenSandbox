---
title: Multi-Tenancy
description: Isolate sandbox workloads across Kubernetes namespaces with per-tenant API keys and automatic namespace routing.
---

# Multi-Tenancy

Multi-tenancy enables a single OpenSandbox Server deployment to serve multiple independent consumers, each isolated in its own Kubernetes namespace. Each tenant gets dedicated API key(s), and all sandbox lifecycle operations (create, list, get, delete) are automatically scoped to the tenant's namespace.

## Requirements

- `opensandbox-server` >= 0.2.2
- Kubernetes runtime (`runtime.type = "kubernetes"` in `server.toml`)
- One Kubernetes namespace per tenant, **pre-created by a cluster admin**
- Default Helm chart RBAC (already includes ClusterRole with cross-namespace access)

::: tip Proxy routes in multi-tenant mode
Unlike single-tenant mode, proxy routes require `OPEN-SANDBOX-API-KEY` when multi-tenancy is enabled. Ensure clients include the header for proxy requests.
:::

::: warning Docker not supported
Multi-tenancy requires Kubernetes namespace isolation. If `runtime.type = "docker"` is configured and tenants are enabled, the server refuses to start with a fatal error.
:::

## How It Works

```
Request with OPEN-SANDBOX-API-KEY header
       │
       ├── Tenant provider configured?
       │       ├── YES → lookup key in tenant provider
       │       │       ├── found  → inject tenant context, route to tenant namespace
       │       │       └── not found → 401 Unauthorized
       │       └── NO  → validate against server.api_key (single-tenant legacy)
```

When multi-tenancy is active:

1. Auth middleware resolves the API key to a `TenantEntry` via the configured provider.
2. The tenant's namespace is injected into a request-scoped `ContextVar`.
3. Sandbox lifecycle operations (create/list/get/delete) use the resolved namespace.
4. List operations only return sandboxes within the authenticated tenant's namespace.
5. Create stamps `opensandbox.io/tenant=<name>` on the workload. When several tenants share one namespace, list/get/delete hide other tenants' labeled sandboxes (`404`). Unlabeled legacy sandboxes stay visible until they expire.

## Configuration

Multi-tenancy is enabled by adding a `[tenants]` section to `server.toml`. Three provider backends are available: **file** (local TOML), **http** (remote endpoint), and **configmap** (labeled ConfigMaps in tenant namespaces).

### File Provider (default)

Add to `server.toml`:

```toml
[tenants]
provider = "file"
```

Then create `tenants.toml` at one of these paths (checked in order):

1. `$SANDBOX_TENANTS_CONFIG_PATH` environment variable
2. `~/.opensandbox/tenants.toml`

Example `tenants.toml`:

```toml
[[tenants]]
name = "team-alpha"
namespace = "sandbox-alpha"
api_keys = ["sk-alpha-key-1", "sk-alpha-key-2"]

[[tenants]]
name = "team-beta"
namespace = "sandbox-beta"
api_keys = ["sk-beta-key-1"]
```

Each tenant entry requires:

| Field | Description |
|-------|-------------|
| `name` | Unique human-readable tenant identifier |
| `namespace` | Target Kubernetes namespace (must exist at server startup) |
| `api_keys` | One or more API keys for this tenant (supports key rotation) |

Constraints:
- API keys must be unique across all tenants (duplicate → startup error).
- Every tenant must have at least one key.
- `server.api_key` in `server.toml` must be removed when using `[tenants]`.

### HTTP Provider

For environments where tenants are managed by an external IAM or tenant management system:

```toml
[tenants]
provider = "http"
endpoint = "https://iam.internal/opensandbox/tenant-lookup"
max_stale_seconds = 300.0
timeout_seconds = 5.0
auth_header = "X-Internal-Auth"
auth_token = "bearer-token-here"
```

| Field | Default | Description |
|-------|---------|-------------|
| `provider` | `"file"` | `"file"`, `"http"`, or `"configmap"` |
| `endpoint` | — | Required for HTTP. URL the server GETs to resolve a key. |
| `max_stale_seconds` | `300.0` | Max seconds to serve stale cache when endpoint is unreachable. |
| `timeout_seconds` | `5.0` | HTTP request timeout. |
| `auth_header` | — | Optional header name for provider-level auth. |
| `auth_token` | — | Optional token value for that header. |

**HTTP endpoint contract:**

Request:
```
GET {endpoint}
Header: OPEN-SANDBOX-API-KEY: <api_key>
```

Response (200):
```json
{
  "namespace": "sandbox-alpha",
  "ttl": 60
}
```

Response (401):
```json
{
  "code": "UNAUTHORIZED",
  "message": "Invalid API key"
}
```

The HTTP provider caches results per key using the server-suggested `ttl` (seconds; when it is omitted, `null`, non-numeric, negative, or non-finite, 30 seconds is used). On TTL expiry it re-fetches synchronously. If the endpoint is unreachable, stale entries are served up to `max_stale_seconds`, after which requests fail with 503.

::: warning HTTP provider skips startup namespace validation
The HTTP provider resolves tenants per API key and cannot enumerate all tenants at startup, so the fail-fast namespace check is skipped for it (a warning is logged instead). The file provider, which loads the full `tenants.toml` at startup, still fails fast when any tenant namespace is missing or inaccessible. With the HTTP provider, ensure namespaces exist and are accessible before issuing tenant API keys.
:::

### ConfigMap Provider

For platforms that already provision each tenant namespace through a deploy pipeline. A cluster administrator labels the tenant namespace, and the pipeline drops a labeled ConfigMap holding API key digests into it; no shared file or resolver service is needed.

```toml
[tenants]
provider = "configmap"
max_stale_seconds = 300.0
```

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: sandbox-alpha
  labels:
    opensandbox.io/tenant-keys: "true"   # opts the namespace in; set by a cluster administrator
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: opensandbox-tenant
  namespace: sandbox-alpha
  labels:
    opensandbox.io/tenant-keys: "true"
data:
  key-2026-12: "<sha256 hex digest of the API key>"
```

API keys take the form `<namespace>.<secret>`, for example `sandbox-alpha.Q3vX9k...`. Generate the secret from at least 128 random bits and hash the whole key:

```bash
API_KEY="sandbox-alpha.$(openssl rand -base64 32 | tr -d '/+=')"
printf %s "$API_KEY" | sha256sum | cut -d' ' -f1
```

Rules:
- The ConfigMap's namespace is the tenant namespace and the tenant name.
- Only namespaces labeled `opensandbox.io/tenant-keys=true` are tenants. ConfigMaps in other namespaces are ignored. Removing the namespace label revokes its keys at the next watch stream (within `min(60, max_stale_seconds / 2)` seconds).
- One tenant per namespace. Every labeled ConfigMap in a namespace belongs to the same tenant, so the shared-namespace mode (several tenants in one namespace, separated by the `opensandbox.io/tenant` label) is not available with this provider. Use the file or HTTP provider for that layout.
- The namespace prefix selects the tenant: a key is checked only against digests in the namespace named before the first `.`. A key without a prefix is rejected.
- Values must be lowercase SHA-256 hex digests; other values are skipped with a warning. Only digests are stored, so ConfigMap read access never reveals a usable key.
- Digests are unsalted. Use high-entropy secrets as above; a short or guessable secret can be recovered from its digest by anyone who can read ConfigMaps.
- A namespace may hold several values (or several labeled ConfigMaps) for key rotation.
- The server lists labeled ConfigMaps across all namespaces once, then watches them; changes apply as soon as the API server reports them. It re-lists every 300 seconds as a safety resync and after a watch error (retrying with backoff up to 10 seconds). If the API server has not confirmed the view for longer than `max_stale_seconds`, requests fail with 503 instead of using outdated keys. `max_stale_seconds` must be at least 2 for this provider (startup error otherwise). If the first list at startup fails, the server exits.
- Startup namespace validation runs as with the file provider.
- RBAC: the default Helm ClusterRole already grants `list`/`watch` on `configmaps` and `list` on `namespaces` cluster-wide; Secrets access is not required.

::: warning Sandbox placement
Sandboxes are created in the namespace that holds the ConfigMap. If that namespace also runs application workloads, harden it before registering keys: by default, sandboxes can reach same-namespace pods by IP and can mount same-namespace PVCs by name. Disable token automount on the namespace's default ServiceAccount and grant it no RoleBindings, add NetworkPolicies between sandbox and application pods, and see [Network Security](/guides/network-security) for cluster-network isolation.
:::

::: warning Trust model
Only a principal that can label Namespaces (a cluster-scoped permission) can make a namespace a tenant, so write access inside a namespace is not enough to obtain a key. Once namespace X is labeled, anyone who can create a labeled ConfigMap in X can register keys for tenant X; restrict that with an admission policy if only your provisioning pipeline should register keys. Copying another tenant's digest into namespace X has no effect, because that key's prefix names the other namespace.
:::

## Namespace Setup

Before onboarding a tenant, the cluster admin must prepare the target namespace.

### 1. Create namespace

```bash
kubectl create namespace sandbox-alpha
```

### 2. ResourceQuota (recommended)

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: tenant-quota
  namespace: sandbox-alpha
spec:
  hard:
    requests.cpu: "8"
    requests.memory: 16Gi
    limits.cpu: "16"
    limits.memory: 32Gi
    pods: "20"
```

#### Quota exhaustion behavior

When the namespace quota is exhausted, `POST /v1/sandboxes` fails fast with `403 KUBERNETES::QUOTA_EXCEEDED` instead of waiting for the sandbox-creation timeout and returning `KUBERNETES::POD_READY_TIMEOUT`:

- **Count quotas** (`count/sandboxes.agents.x-k8s.io`): the Sandbox create is rejected by Kubernetes admission immediately.
- **Compute quotas** (`requests.cpu`, `requests.memory`, `pods`): the Sandbox is created, but its Pod cannot be admitted; the server surfaces the rejection from the workload status (`ReconcilerError`) as soon as the controller records it (typically within a second).

The response body uses the standard `ErrorResponse` shape, and `message` carries the Kubernetes admission details, e.g. `exceeded quota: tenant-quota, requested: requests.cpu=1, used: requests.cpu=8, limited: requests.cpu=8`. SDK clients surface this as a typed error with HTTP status 403. Raise the quota or free capacity, then retry — no server restart is needed.

This fail-fast contract currently applies to the `agent-sandbox` workload provider (`[kubernetes] workload_provider = "agent-sandbox"`). With the default `batchsandbox` provider, the controller does not yet propagate admission rejections onto the CR status, so quota exhaustion still waits for the sandbox creation timeout and returns `KUBERNETES::POD_READY_TIMEOUT`.

### 3. LimitRange (recommended)

```yaml
apiVersion: v1
kind: LimitRange
metadata:
  name: tenant-limits
  namespace: sandbox-alpha
spec:
  limits:
  - default:
      cpu: "1"
      memory: 2Gi
    defaultRequest:
      cpu: 250m
      memory: 512Mi
    type: Container
```

The `Container` defaults apply to every container that omits the corresponding resource setting, including the OpenSandbox egress sidecar. Configure smaller, sidecar-specific values in the lifecycle server so egress containers do not inherit defaults intended for sandbox workloads.

### 4. Egress sidecar resources (recommended)

Add Kubernetes resource settings to the server's `[egress]` configuration:

```toml
[egress]
image = "opensandbox/egress:release-1.3.0"
requests = { cpu = "25m", memory = "64Mi" }
limits = { cpu = "250m", memory = "256Mi" }
```

Requests and limits can be configured independently. These values are a starting point for basic DNS/nft enforcement; benchmark your workload and allow more headroom when using Credential Vault or transparent mitmproxy. If your `LimitRange` defines minimum values, the egress settings must satisfy them.

### 5. Server RBAC

The default Helm chart (`opensandbox-server`) already deploys a ClusterRole + ClusterRoleBinding with cross-namespace access. No additional RBAC changes are needed for multi-tenancy — the server ServiceAccount can already operate in any namespace.

## Hot Reload

### File provider

The file provider watches `tenants.toml` for changes (polls every 2 seconds). Changes take effect without server restart:

- **New key added** → immediately valid on next request.
- **Key removed** → immediately invalid (401).
- **Parse error during reload** → previous config retained, warning logged.
- **File deleted** → all tenant keys invalidated.

The watcher monitors the parent directory to handle Kubernetes ConfigMap atomic symlink swaps.

### HTTP provider

No explicit reload needed — cache entries expire per their `ttl` and are re-fetched on next lookup.

### ConfigMap provider

Labeled ConfigMaps are watched. Added and removed digests take effect as soon as the watch event arrives; while the watch is failing, the previous state is kept up to `max_stale_seconds`.

## Key Rotation

Multi-tenancy supports multiple API keys per tenant specifically for zero-downtime key rotation:

1. Add the new key to `tenants.toml`, issue it via the HTTP provider, or add its digest to the tenant's labeled ConfigMap.
2. Wait for hot-reload (file), TTL expiry (HTTP), or the watch event (ConfigMap, usually within a second).
3. Update clients to use the new key.
4. Remove the old key from config.

Both old and new keys are valid simultaneously during the transition window.

## Migration from Single-Tenant

1. Create target namespace(s) for your tenant(s).
2. Write `tenants.toml` with your existing API key as a tenant entry, pointing to the existing namespace:
   ```toml
   [[tenants]]
   name = "default"
   namespace = "your-existing-namespace"
   api_keys = ["your-existing-api-key"]
   ```
3. Add `[tenants]` section to `server.toml`:
   ```toml
   [tenants]
   provider = "file"
   ```
4. Remove `api_key` from `[server]` in `server.toml`.
5. Deploy. The existing key continues working, now as a tenant key.
6. Add more tenants as needed.

**Rollback:** Remove the `[tenants]` section from `server.toml`, restore `server.api_key`, restart.

## Isolation Model

The server itself does not enforce resource quotas or network policies. Isolation is delegated to Kubernetes:

| Dimension | Kubernetes Mechanism | Scope |
|-----------|---------------------|-------|
| Resource quota | `ResourceQuota` | Per-namespace CPU, memory, storage |
| Default limits | `LimitRange` | Per-namespace default container resources |
| Network isolation | Egress sidecar | Per-sandbox outbound policy via egress proxy |
| Sandbox count | `ResourceQuota` (pod count) | Per-namespace pod limit |
| RBAC | `RoleBinding` | Per-namespace API access |

::: info Pool namespaces
Pool management routes (`/v1/pools`) use the authenticated tenant's namespace for all operations, including listing pools. A sandbox resolves `extensions.poolRef` in that same namespace. Tenants mapped to the same namespace share its pools.

When upgrading from a version that created pools in `[kubernetes].namespace`, recreate any pool a tenant needs in a different namespace using that tenant's API key. Existing pools stay in their original namespace.
:::

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| Server exits at startup: "Multi-tenancy requires Kubernetes namespaces" | `runtime.type = "docker"` with `[tenants]` configured | Use Kubernetes runtime or remove `[tenants]` |
| Server exits: "Remove server.api_key from server.toml" | Both `server.api_key` and `[tenants]` present | Remove `api_key` from `[server]` section |
| Server exits: namespace not found | Tenant namespace doesn't exist | `kubectl create namespace <ns>` before starting server |
| 401 on valid key after config change | Hot-reload hasn't picked up change yet | Wait 2s (file) or TTL seconds (HTTP) |
| 503 TENANT_PROVIDER_UNAVAILABLE | HTTP endpoint unreachable and cache expired past `max_stale_seconds` | Fix endpoint connectivity; increase `max_stale_seconds` |
| Duplicate api_key error at startup | Same key assigned to multiple tenants | Ensure each key is unique across all tenants |
