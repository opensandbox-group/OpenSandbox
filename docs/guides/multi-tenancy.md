---
title: Multi-Tenancy
description: Isolate sandbox workloads across Kubernetes namespaces with per-tenant API keys and automatic namespace routing.
---

# Multi-Tenancy

Multi-tenancy lets a single Kubernetes-backed OpenSandbox Server serve multiple teams or customers, scoping each tenant's sandbox operations (`create`, `list`, `get`, `delete`, `pause`, `resume`) to its assigned Kubernetes namespace automatically based on `OPEN-SANDBOX-API-KEY`.

## Impact on API and SDK Callers

- **Zero namespace parameters in client code**: Callers pass their tenant API key in `ConnectionConfig(api_key=...)` (`OPEN-SANDBOX-API-KEY` header). All sandboxes created or listed with that key are automatically isolated to that tenant.
- **Required on Server proxy routes**: When multi-tenancy is enabled, requests through the Lifecycle Server's built-in reverse proxy (`/sandboxes/{id}/proxy/{port}/...`) must also include `OPEN-SANDBOX-API-KEY`.
- **Kubernetes only**: Enabling `[tenants]` with `runtime.type = "docker"` or alongside `[server].api_key` fails server startup immediately. Pool management routes (`/pools`) remain platform-scoped rather than tenant-scoped.

## Choose a Tenant Provider

Remove `api_key` from `[server]` in `config.toml` and configure `[tenants]` using one of three backends:

| Provider | Best For | Shared-Namespace Multi-Tenant (`opensandbox.io/tenant`) | Key Reload Latency |
|---|---|---|---|
| `file` (default) | Static / GitOps `tenants.toml` ConfigMap | Yes (multiple `name` entries can target one `namespace`) | ~2 seconds (file/symlink watcher) |
| `http` | External IAM / key-management service | No (`tenant.name == namespace`, 1 tenant per namespace) | Per-key cache `ttl` (default `30s`) |
| `configmap` | Per-namespace CI/CD provisioning | No (`tenant.name == namespace`, 1 tenant per namespace) | Immediate via Kubernetes API watch |

::: code-group

```toml [1. File Provider (config.toml + tenants.toml)]
# In config.toml:
[tenants]
provider = "file"

# In $SANDBOX_TENANTS_CONFIG_PATH (or ~/.opensandbox/tenants.toml):
[[tenants]]
name = "team-alpha"
namespace = "sandbox-alpha"          # Must exist at server startup
api_keys = ["sk-alpha-1", "sk-alpha-2"]

[[tenants]]
name = "team-beta"
namespace = "sandbox-beta"
api_keys = ["sk-beta-1"]
```

```toml [2. HTTP Provider (config.toml)]
[tenants]
provider = "http"
endpoint = "https://iam.internal/opensandbox/tenant-lookup"
timeout_seconds = 5.0
max_stale_seconds = 300.0            # Serve cached entries up to 300s during IAM outage, then 503
auth_header = "X-Internal-Auth"      # Optional provider auth header
auth_token = "bearer-token"
```

```toml [3. ConfigMap Provider (config.toml)]
[tenants]
provider = "configmap"
max_stale_seconds = 300.0            # Minimum 2.0
```

:::

### Provider contracts

- **HTTP provider**: Server sends `GET {endpoint}` with `OPEN-SANDBOX-API-KEY: <key>`. Return `200 {"namespace": "sandbox-alpha", "ttl": 60}` for valid keys or `401` for invalid keys. Ensure target namespaces exist before issuing keys (startup namespace enumeration is skipped for `http`).
- **ConfigMap provider**:
  1. Cluster admin opts a namespace in by labeling it `opensandbox.io/tenant-keys=true`.
  2. Issue high-entropy keys formatted as `<namespace>.<secret>` (e.g., `API_KEY="sandbox-alpha.$(openssl rand -base64 32 | tr -d '/+=')"`) and store only their **lowercase SHA-256 hex digest** (`printf %s "$API_KEY" | sha256sum`) in a ConfigMap labeled `opensandbox.io/tenant-keys=true` inside that namespace:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: sandbox-alpha
  labels:
    opensandbox.io/tenant-keys: "true"
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: opensandbox-tenant
  namespace: sandbox-alpha
  labels:
    opensandbox.io/tenant-keys: "true"
data:
  key-2026-12: "<sha256-hex-digest-of-full-api-key>"
```

## Prepare Tenant Namespaces

The default `opensandbox-server` Helm chart already includes cross-namespace `ClusterRole` permissions. For each new tenant namespace:

1. **Create the namespace**: `kubectl create namespace sandbox-alpha` (keep tenant sandboxes in dedicated namespaces rather than sharing namespaces with business microservices; disable default ServiceAccount token automount and enforce [Sandbox Network Security](/guides/network-security)).
2. **Attach `ResourceQuota` and `LimitRange`**:
   - On `workload_provider = "agent-sandbox"`, quota exhaustion fails fast with `403 KUBERNETES::QUOTA_EXCEEDED` (`batchsandbox` currently surfaces quota exhaustion via `POD_READY_TIMEOUT`).
   - Because `LimitRange` container defaults also apply to injected egress sidecars, set explicit lightweight sidecar requests/limits under `[egress]` in `config.toml`:

```toml
[egress]
image = "opensandbox/egress:latest"
requests = { cpu = "25m", memory = "64Mi" }
limits = { cpu = "250m", memory = "256Mi" }
```

## Read-Only Admin API Keys

Platform administrators who need cross-tenant visibility across all namespaces can configure `admin_api_keys` under `[tenants]` in `config.toml`:

```toml
[tenants]
provider = "file"
admin_api_keys = ["sk-admin-key-1", "sk-admin-key-2"]
```

When a request arrives in multi-tenant mode, the auth middleware checks tenant keys first (least privilege). If no tenant matches, it compares the header value against `admin_api_keys` using constant-time comparison (`hmac.compare_digest`). Keep admin keys distinct from tenant keys.

- **Read-only cross-tenant access**: `GET`, `HEAD`, and `OPTIONS` lifecycle and diagnostic reads (such as `GET /v1/sandboxes`, `GET /v1/sandboxes/{id}`, and sandbox diagnostics) aggregate or resolve sandboxes across the configured default namespace and all tenant namespaces. With the HTTP provider (`supports_enumeration = false`), `GET /v1/sandboxes` uses cluster-wide workload listing and falls back to cached tenant namespaces if cluster-wide list RBAC is unavailable.
- **Write, proxy, and endpoint-credential routes blocked**: Any mutating HTTP method (`POST`, `PUT`, `PATCH`, `DELETE`), sandbox proxy route (`/sandboxes/{id}/proxy/{port}/...`), or sandbox endpoint resolution route (`/sandboxes/{id}/endpoints/{port}`, which returns data-plane access tokens or signed route URLs) using an admin API key is rejected with `403 Forbidden` and error code `ADMIN_READ_ONLY`. WebSocket proxy connections also require a tenant API key.
- **Audit logging**: Authenticated admin requests and denied write/proxy/endpoint attempts are logged with the request method, path, and a truncated SHA-256 key fingerprint (`sha256:...`); plaintext keys are never logged.
- **Backward compatible**: `admin_api_keys` defaults to `[]` (disabled), leaving existing single-tenant and multi-tenant behavior unchanged. Blank or whitespace-only entries are rejected during config validation.

## Zero-Downtime Key Rotation and Single-Tenant Migration

- **Rotate a tenant API key**: Add the new key (or SHA-256 digest) alongside the old one, wait for reload (~2s for `file`, watch delivery for `configmap`, or `ttl` for `http`), roll clients over to the new key, then remove the old key.
- **Migrate from single-tenant**: Put your existing `[server].api_key` into `tenants.toml` mapped to your current `[kubernetes].namespace`, enable `[tenants] provider = "file"`, and remove `api_key` from `[server]`.

## Troubleshooting

| Symptom | Common Cause | Resolution |
|---|---|---|
| Server exits complaining about Docker or `server.api_key` | `runtime.type = "docker"` or `[server].api_key` still set alongside `[tenants]` | Use `runtime.type = "kubernetes"` and remove `api_key` from `[server]`. |
| Server exits with namespace not found | Target namespace in `tenants.toml` or labeled `ConfigMap` is missing | Pre-create every tenant namespace with `kubectl create namespace`. |
| `401 Unauthorized` right after adding a key | Reload window or `ConfigMap` key missing `<namespace>.` prefix / non-hex digest | Wait 2s (`file`) or `ttl` (`http`); for `configmap`, verify namespace label `opensandbox.io/tenant-keys=true`, `<namespace>.` key prefix, and lowercase SHA-256 digest. |
| `503 TENANT_PROVIDER_UNAVAILABLE` | HTTP lookup endpoint or Kubernetes watch unreachable longer than `max_stale_seconds` | Restore provider connectivity or tune `max_stale_seconds`. |
