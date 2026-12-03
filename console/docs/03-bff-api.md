# BFF HTTP API (SPA)

Base path: `/api`. Cookie session required except login and health.

## Authentication

### `POST /api/auth/tenant`

```json
{ "apiKey": "..." }
```

- 200: `{ "role": "tenant", "tenant": "...", "namespace": "..." }` + Set-Cookie
- 401: invalid key

### `POST /api/auth/admin`

```json
{ "adminToken": "..." }
```

- 200: `{ "role": "admin" }` + Set-Cookie

### `POST /api/auth/logout`

Clears session.

### `GET /api/auth/me`

`{ "role": "tenant"|"admin", "tenant"?, "namespace"? }`

## Tenant sandboxes

Proxies Lifecycle; responses include BFF **`runtimeSummary`**.

| Method | Path | Lifecycle |
|--------|------|-----------|
| GET | `/api/sandboxes` | `GET /sandboxes` |
| GET | `/api/sandboxes/{id}` | `GET /sandboxes/{id}` |
| POST | `/api/sandboxes` | `POST /sandboxes` |
| DELETE | `/api/sandboxes/{id}` | DELETE |
| POST | `/api/sandboxes/{id}/renew-expiration` | same |
| POST | `/api/sandboxes/{id}/pause` | same (202) |
| POST | `/api/sandboxes/{id}/resume` | same (202) |
| POST | `/api/sandboxes/{id}/snapshots` | same (202) |
| GET | `/api/sandboxes/{id}/diagnostics/logs` | query `scope` required |
| GET | `/api/sandboxes/{id}/diagnostics/events` | same |
| GET | `/api/sandboxes/{id}/logs/archive` | optional OSS archive |
| GET | `/api/sandboxes/{id}/endpoints/{port}` | same |
| WS | `/api/sandboxes/{id}/shell/ws` | resolves endpoint `44772`, then bridges execd `POST /pty` and `GET /pty/{sessionId}/ws` |

### Snapshots (tenant)

| Method | Path |
|--------|------|
| GET | `/api/snapshots` |
| GET | `/api/snapshots/{id}` |
| DELETE | `/api/snapshots/{id}` |

### `runtimeSummary`

```json
{
  "wallClockSeconds": 3842,
  "remainingSeconds": 900,
  "asOf": "2026-09-28T08:00:00Z",
  "basis": "createdAt"
}
```

## Admin

### `GET /api/admin/sandboxes`

Aggregates per-tenant lists; optional `tenant=` filter. Pagination includes `tenantErrors` for partial failures.

### Admin sandbox ops

Query **`tenant`** required for `{id}` read/write, diagnostics, and shell.

`WS /api/admin/sandboxes/{id}/shell/ws?tenant=` opens the same execd PTY bridge with that tenant's API key. The browser session cookie is the only credential on the WebSocket. `BFF_SHELL_ENDPOINT_MODE=server` (default) dials the in-cluster lifecycle proxy and sends `OPEN-SANDBOX-API-KEY`. `gateway` dials the public ingress endpoint and forwards endpoint headers without the tenant API key. Closing the socket deletes the PTY session.

### Admin snapshots

`GET/DELETE /api/admin/snapshots[/{id}]?tenant=`

### Admin Kubernetes (read-only)

`GET /api/admin/k8s/workloads`, `GET /api/admin/k8s/events` — requires `BFF_K8S_PROBE_ENABLED` and RBAC.

For a running dedicated BatchSandbox created directly in Kubernetes, use its BatchSandbox name as the `sandboxId` filter. Both endpoints find its Pods through the controller's `batch-sandbox.sandbox.opensandbox.io/name` label, including Pods with a custom name prefix.

For a paused dedicated BatchSandbox, the events filter reads its internal pause snapshot to identify the deleted Pod. Grant the BFF `get` on `sandboxsnapshots.sandbox.opensandbox.io` to include these events when using custom Pod names.

### `GET /api/admin/stats/runtime`

Aggregated KPIs from admin sandbox list.

### Pools (admin)

Proxies `/v1/pools` (**not tenant-isolated**; BFF uses first tenant key in `tenants.toml`).

### `GET /api/admin/platform/summary`

Server health/version plus component placeholders.

## Health

- `GET /health` → `{ "status": "ok" }`
- `GET /api/version` → proxies server `/version`

## Errors

```json
{ "code": "UNAUTHORIZED", "message": "..." }
```

Lifecycle errors forward `code` / `message` when present.
