---
title: API Specifications
description: Reference overview of the OpenSandbox OpenAPI specifications — lifecycle control plane, diagnostics, in-sandbox execd, and egress/Credential Vault APIs.
---

# OpenAPI Specifications

All public OpenSandbox wire protocols are defined as OpenAPI specifications under [`specs/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/specs). Official [SDKs](/sdks/) pair generated protocol clients from these specs with handwritten ergonomic adapters.

If you are building an independent runtime backend or integrating an image's custom HTTP service alongside OpenSandbox, read [Implementation Compatibility](/api/implementation-compatibility).

## Authentication & Error Model

- **Lifecycle & Diagnostics APIs (`/v1/*`)**: Authenticate via the `OPEN-SANDBOX-API-KEY` header when server authentication is enabled. Schema or parameter validation failures return HTTP `400` with `{ "code": "SANDBOX::INVALID_PARAMETER", "message": "<location>: <reason>" }`.
- **Data-Plane APIs (`execd` & `egress`)**: Never hardcode localhost ports or forward your lifecycle API key directly to sandbox services. Always call `GET /v1/sandboxes/{sandboxId}/endpoints/{port}` first and forward all headers returned in the endpoint descriptor (`OpenSandbox-Ingress-To`, `X-EXECD-ACCESS-TOKEN`, `OPENSANDBOX-EGRESS-AUTH`, or [Secure Access](/guides/secure-access) tokens).

---

## 1. Sandbox Lifecycle API (`sandbox-lifecycle.yml`) {#_1-sandbox-lifecycle-yml}

- **Source**: [`specs/sandbox-lifecycle.yml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml)
- **Default base URL**: `http://localhost:8080/v1`

Manages sandboxes, snapshots, Fast Sandbox golden-image templates, port endpoint resolution, and control-plane policy/vault routing.

### Sandboxes & Endpoints

| Method & Route | Description |
| --- | --- |
| `POST /sandboxes` | Create a sandbox from `image`, `snapshotId`, or `templateId` with TTL, `resourceLimits`, `volumes`, `lifecycle` (`preStart`, `periodic`, `idlePolicy`, `renewalPolicy`), `networkPolicy`, `credentialProxy`, and `extensions` |
| `GET /sandboxes` | List sandboxes with state/metadata filters and pagination |
| `GET /sandboxes/{sandboxId}` | Inspect sandbox state (`Pending`, `Running`, `Pausing`, `Paused`, `Resuming`, `Stopping`, `Terminated`, `Failed`), reason/message, `expiresAt`, and optional `allocation` |
| `DELETE /sandboxes/{sandboxId}` | Request asynchronous sandbox termination (`204 No Content`) |
| `POST /sandboxes/{sandboxId}/pause` | Asynchronously checkpoint and pause a running sandbox (`202 Accepted`; `409` if invalid state) |
| `POST /sandboxes/{sandboxId}/resume` | Resume a `Paused` sandbox or [retry a recoverable resume failure](/guides/pause-resume) on a Kubernetes BatchSandbox (`202 Accepted`) |
| `POST /sandboxes/{sandboxId}/renew-expiration` | Set an absolute future `expiresAt` timestamp ([expiration semantics](/getting-started/configuration#sandbox-expiration)) |
| `PATCH /sandboxes/{sandboxId}/metadata` | Update or remove (`null`) custom metadata labels (RFC 7396 JSON Merge Patch) |
| `GET /sandboxes/{sandboxId}/endpoints/{port}` | Resolve routable address and required headers for a sandbox port (supports optional signed-route `expires`; sets `OPEN-SANDBOX-ORIGIN: template` for template sandboxes) |

### Network Policy & Credential Vault (Control-Plane Routes)

| Method & Route | Description |
| --- | --- |
| `GET / PUT / PATCH / DELETE /sandboxes/{sandboxId}/networkpolicy` | Inspect, replace, merge, or remove outbound egress rules (persists CR intent on Fast Sandbox; proxies sidecar `/policy` on container backends, supporting `?dropEstablished=true`) |
| `POST / GET / PATCH / DELETE /sandboxes/{sandboxId}/credential-vault` | Manage sandbox [Credential Vault](/guides/credential-vault) state (plus sanitized `/credentials` and `/bindings` reads; secret values are write-only and never returned) |

### Snapshots & Fast Sandbox Templates

| Method & Route | Description |
| --- | --- |
| `POST /sandboxes/{sandboxId}/snapshots` | Capture a snapshot (`mode: "full"` or `"rootfsOnly"`) from a running sandbox |
| `GET /snapshots` / `GET /snapshots/{snapshotId}` | List or inspect snapshot status (`Creating`, `Ready`, `Failed`) |
| `DELETE /snapshots/{snapshotId}` | Delete a snapshot catalog record |
| `POST /templates` | Start an asynchronous Fast Sandbox golden-image build (`native` S3 or `overlaybd` OCI) |
| `GET /templates` / `GET /templates/{templateId}` | List or poll template build phase (`Pending`, `Building`, `Succeeded`, `Failed`) and manifest digests |
| `DELETE /templates/{templateId}` | Delete a template record |

---

## 2. Sandbox Diagnostics API (`diagnostic-api.yml`) {#diagnostics}

- **Source**: [`specs/diagnostic-api.yml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/diagnostic-api.yml)
- **Default base URL**: `http://localhost:8080/v1`

Provides control-plane troubleshooting context, container logs, and runtime events without requiring in-sandbox `execd` connectivity.

| Method & Route | Query Parameters | Description |
| --- | --- | --- |
| `GET /sandboxes/{sandboxId}/diagnostics/context` | — | Returns backend type (`docker`, `kubernetes`, `fast-sandbox`), provider resource identifiers, and lifecycle state |
| `GET /sandboxes/{sandboxId}/diagnostics/logs` | `scope` *(required: `container`, `all`)* | Returns log descriptor (`delivery: "inline"` with `content`, or `delivery: "url"` with `contentUrl`; not supported on Fast Sandbox — use [Node Agent](/guides/node-agent)) |
| `GET /sandboxes/{sandboxId}/diagnostics/events` | `scope` *(required: `runtime`, `all`)* | Returns runtime/cluster event descriptor (`inline` or `url`, plus `truncated` and `warnings` metadata) |

---

## 3. In-Sandbox Execution API (`execd-api.yaml`)

- **Source**: [`specs/execd-api.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/execd-api.yaml)
- **Default port inside sandbox**: `44772` (authenticated via `X-EXECD-ACCESS-TOKEN` when enabled)

Served by [`execd`](/architecture/data-plane/execd) inside each sandbox. *(Note: Reference `execd` builds also expose WebSocket PTY routes under `/pty` and Linux UID/GID-prefixed file routes under `/v1/filesystem/{uid}/{gid}/*`.)*

| Category | Endpoints | Purpose |
| --- | --- | --- |
| **Health** | `GET /ping`, `GET /ready` | Unauthenticated liveness and allocation-binding readiness |
| **Commands** | `POST /command`, `DELETE /command`, `GET /command/status/{id}`, `GET /command/{id}/logs` | Foreground SSE command execution (shell or `argv`), interrupt, and background status/paged-cursor log polling |
| **Bash Sessions** | `POST /session`, `POST /session/{sessionId}/run`, `DELETE /session/{sessionId}` | Stateful shell sessions preserving working directory and environment across calls |
| **Code Execution** | `POST /code/context`, `GET / DELETE /code/contexts`, `DELETE /code/contexts/{id}`, `POST / DELETE /code` | Persistent Jupyter kernel management and SSE-streamed notebook code execution |
| **Files & Directories** | `POST /files/upload`, `GET /files/download`, `GET /files/info`, `GET /files/search`, `POST /files/mv`, `POST /files/replace`, `POST /files/permissions`, `DELETE /files`, `GET /directories/list`, `POST / DELETE /directories` | Multipart upload, single-range (`206 Partial Content`) download, glob search, atomic replacement, chmod/chown, and directory management |
| **Isolated Sessions** | `GET /v1/isolated/capabilities`, `POST / GET /v1/isolated/session(s)`, `POST /v1/isolated/session/{id}/run`, `/runs/{runId}[/logs]`, `/files/*`, `/directories/*` | Per-session `bubblewrap` namespace execution and confined file APIs ([Isolation Sessions](/guides/isolation-sessions)) |
| **System Metrics** | `GET /metrics`, `GET /metrics/watch` | Point-in-time and 1-second SSE-streamed sandbox CPU and memory snapshots |

For byte downloads, an `If-Range` validator that does not match causes the full file to be returned, while `If-Modified-Since` and `If-Unmodified-Since` can yield `304` and `412`, respectively. These conditions do not apply to line-based downloads. Multiple satisfiable byte ranges are ignored and served as a whole-file response.

- `GET /files/download` - Download files (supports range requests)

On Linux, `GET /files/info`, `GET /files/search`, and `GET /directories/list` use the entry's birth time for `created_at` when `statx` reports `STATX_BTIME`; symbolic links report the link's own timestamp. If birth time is unavailable or the lookup fails, execd preserves its legacy fallback: inode change time when available, otherwise modification time. These fallback timestamps are not true creation times and can change after metadata or content updates.

`GET /files/info` and `GET /files/download` (and their `/v1/filesystem/{uid}/{gid}` variants) expand `$VAR`, `${VAR}`, and a leading `~` in `path` by default, and reject a path that references an undefined variable. Pass `literal=true` to skip expansion and treat the path exactly as written — a file literally named `report-$VERSION.txt` stays that name.

By default `GET /files/info` reports a symlink's own metadata (`Lstat` semantics). Pass `follow=true` to resolve symlinks the same way `GET /files/download` opens them: the target's metadata is reported, and a dangling link returns `404 FILE_NOT_FOUND` instead of claiming the file exists — so existence checks agree with what a download would serve.

`GET /files/download`, its `/v1/filesystem/{uid}/{gid}/files/download` variant, and `/v1/isolated/session/{sessionId}/files/download` reject an opened directory with `400 INVALID_REQUEST_BODY` and `path is a directory: <path>` before serving whole-file, byte-range, or line-based content. This also covers a symlink to a directory wherever the route's existing path resolution follows it. Use the corresponding `directories/list` route to list entries.

The download routes serve a single satisfiable byte range as `206 Partial Content`. If a `Range` header contains multiple satisfiable byte ranges, the handler ignores the header and uses the whole-file response (`200 OK` for an unconditional request).

A `Range` header rejected by the download handler returns `416` with JSON code `UNKNOWN` and message `invalid Range header: <header>`. A well-formed range selecting no bytes returns JSON `416` with code `UNKNOWN`, message `requested range not satisfiable: <header>`, and `Content-Range: bytes */<size>`.

### SSE Streaming Events

Streaming execution endpoints (`POST /command`, `POST /session/{id}/run`, `POST /code`, `POST /v1/isolated/session/{id}/run`) emit Server-Sent Events with JSON payloads typed as `init`, `status`, `stdout`, `stderr`, `result`, `execution_count`, `execution_complete` (successful completion), or `error` (failure or timeout — connection EOF without a terminal event does not indicate success).

---

## 4. Egress Runtime API (`egress-api.yaml`)

- **Source**: [`specs/egress-api.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/egress-api.yaml)
- **Default sidecar port**: `18080`

Served directly by container [egress sidecars](/architecture/network/egress) (while Fast Sandbox microVMs expose equivalent control-plane routes on `sandbox-lifecycle.yml` above; SDKs dispatch between the two automatically).

| Method & Route | Description |
| --- | --- |
| `GET /policy` | Inspect active `defaultAction`, enforced egress mode (`dns` / `dns+nft`), and current rules |
| `PATCH /policy` | Merge outbound rules by `target` (supports `?dropEstablished=true` to cut revoked active connections) |
| `DELETE /policy` | Delete outbound rules matching specified targets |
| `POST / GET / PATCH / DELETE /credential-vault` | Create, inspect (sanitized), revision-CAS patch, or delete sandbox Credential Vault state |
| `GET /credential-vault/credentials[/{name}]` | List or inspect sanitized credential metadata (values are never returned) |
| `GET /credential-vault/bindings[/{name}]` | List or inspect host/path authentication binding rules |
