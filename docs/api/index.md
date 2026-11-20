---
title: API Specifications
description: OpenAPI specification documents defining the complete API interfaces and data models for OpenSandbox.
---

# OpenSandbox API Specifications

This section contains the OpenAPI specification documents for the OpenSandbox project, defining the complete API interfaces and data models. Use the server base URLs defined in each spec (for example, `http://localhost:8080/v1` for the lifecycle API, `http://localhost:44772` for execd, and `http://localhost:18080` for egress) when constructing requests.

## Specification Files

Implementing an alternative backend or integrating a workload's own API? Read [Implementation compatibility](/api/implementation-compatibility) for the boundary between these contracts, the reference daemons, and current SDK expectations.

### 1. sandbox-lifecycle.yml

[OpenAPI source](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml)

**Sandbox Lifecycle Management API**

Defines the complete lifecycle interfaces for creating, managing, and destroying sandbox environments from container images or snapshots.

**Core Features:**
- **Sandbox Management**: Create, list, query, and delete sandbox instances with metadata filters and pagination
- **State Control**: Pause and resume sandbox execution
- **Lifecycle States**: Supports transitions across Pending -> Running -> Pausing -> Paused -> Stopping -> Terminated, and error handling with `Failed`
- **Resource & Runtime Configuration**: Specify resource limits and optional Kubernetes `resourceRequests`, image startup `entrypoint`, `platform`, lifecycle hooks, optional `secureAccess`, volumes, environment variables, and opaque `extensions`
- **Image Support**: Create sandboxes from public or private registries, including registry auth
- **Timeout Management**: Optional `timeout` on creation (omit or set to `null` to disable automatic expiration) with explicit renewal via API
- **Endpoint Access**: Retrieve public access endpoints for services running inside sandboxes, including required headers when secured access is enabled; endpoint lookups report the sandbox origin via the `OPEN-SANDBOX-ORIGIN` response header (`template` for fsb golden-image sandboxes)
- **Template Management**: Create, list, inspect, and delete fsb golden-image templates; template builds are asynchronous (poll until `Succeeded`)
- **Snapshot Management**: Create snapshots from sandboxes, list snapshots with source/name filters, and delete snapshots

**Main Endpoints (base path `/v1`):**
- `POST /sandboxes` - Create a sandbox from an image, snapshot, or template with timeout and resource limits
- `GET /sandboxes` - List sandboxes with state/metadata filters and pagination
- `GET /sandboxes/{sandboxId}` - Get full sandbox details (including startup source and entrypoint)
- `DELETE /sandboxes/{sandboxId}` - Delete a sandbox
- `POST /sandboxes/{sandboxId}/snapshots` - Create a snapshot from a sandbox
- `GET /snapshots` - List snapshots with optional source sandbox, exact name, and state filtering plus pagination
- `GET /snapshots/{snapshotId}` - Get snapshot state and metadata
- `DELETE /snapshots/{snapshotId}` - Delete a snapshot
- `POST /sandboxes/{sandboxId}/pause` - Pause a sandbox (asynchronous); returns `409 Conflict` if it is already paused
- `POST /sandboxes/{sandboxId}/resume` - Resume a paused sandbox
- `POST /sandboxes/{sandboxId}/renew-expiration` - Set the absolute sandbox expiration time
- `PATCH /sandboxes/{sandboxId}/metadata` - Patch sandbox metadata (JSON Merge Patch, RFC 7396)
- `GET /sandboxes/{sandboxId}/endpoints/{port}` - Get an access endpoint and required headers; supports the signed-endpoint `expires` parameter
- `GET/PUT/PATCH/DELETE /sandboxes/{sandboxId}/networkpolicy` - Inspect and manage the sandbox egress network policy (Fsb persists intent on the Sandbox CR; other backends proxy the sandbox-side egress service, including the `dropEstablished` query parameter on `PATCH`/`DELETE`)
- `POST/GET/PATCH/DELETE /sandboxes/{sandboxId}/credential-vault` (+ sanitized `credentials` / `bindings` reads) - Manage the sandbox Credential Vault (fsb relays to the egress-held vault over FastPath; other backends proxy the sandbox-side egress service; values are write-only and never returned)
- `POST /templates` - Create a fsb template (asynchronous golden-image build)
- `GET /templates` - List templates with metadata filters and pagination
- `GET /templates/{templateId}` - Get template status and artifact references
- `DELETE /templates/{templateId}` - Delete a template

On server startup, the Docker runtime checks the image for each snapshot still in `Creating`. If Docker confirms the image exists, the snapshot becomes `Ready`. If Docker confirms the image is missing, it becomes `Failed`. If the image lookup is unavailable, the snapshot stays in `Creating` and the server checks it again on the next startup.

**Expiration updates:** `renew-expiration` sets `expiresAt` to the supplied future timestamp, which may be earlier than, equal to, or later than the current expiration. The configured `server.max_sandbox_timeout_seconds` applies only to `timeout` on creation; it does not cap expiration updates. See [Sandbox expiration](/getting-started/configuration#sandbox-expiration).

**Validation errors:** A request that fails schema validation (a missing or out-of-range field, a malformed query or path parameter, or a body that is not valid JSON) returns `400` with the standard error body. `code` is `SANDBOX::INVALID_PARAMETER`, and `message` lists each failure as `<location>: <reason>`, joined by `; ` (for example `body.timeout: Input should be greater than or equal to 60`). Only the location and message of each failure are returned, not the submitted body. Earlier server releases returned `422` with a FastAPI `{"detail": [...]}` body instead.

**Unknown fields:** In sandbox creation requests, `image`, `image.auth`, `platform`, each `volumes[]` object and its `host`, `pvc` or `ossfs` backend, and `credentialProxy` reject unrecognized fields with HTTP 400 (`Extra inputs are not permitted`), matching their `additionalProperties: false` schemas. The `renew-expiration` and snapshot-creation bodies do the same. Correct misspellings such as `readonly` to `readOnly`.

Supported aliases and snake_case field names remain accepted individually; sending both for one field in these objects now returns 400. Unknown top-level fields in `CreateSandboxRequest` are still ignored. The `metadata`, `env`, `extensions` and `resourceLimits` maps remain open, subject to existing key/value validation.

For `image.auth`, send only `username` and `password`; `password` may contain a registry authentication token. Remove extra fields such as `token` or Docker-config metadata. The JavaScript/TypeScript SDK forwards this object as supplied, so its legacy `token` property also causes 400.

**Kubernetes Pod names.** To identify an image revision in `kubectl get pods`, include `"extensions": {"kubernetes.podNamePrefix": "worker-v2.1"}` in `POST /v1/sandboxes`. A dedicated BatchSandbox then creates Pods named `<prefix>-<stable suffix>-<replica index>`. Use a lowercase Kubernetes DNS subdomain of up to 126 characters. Omitting the key gives the usual `<sandbox ID>-<replica index>` name. Continue using the returned sandbox ID for API calls. Pool Pods are already named when allocated, so combining the prefix with `extensions.poolRef` returns HTTP 400.

On an existing installation, update the BatchSandbox CRD, controller, and lifecycle server before using the prefix. To look up the actual Pods for a sandbox, run `kubectl get pods -n <namespace> -l batch-sandbox.sandbox.opensandbox.io/name=<sandbox-id>`.

**Concurrent Docker lifecycle requests:** Recognized conflicts on the main container return `409 Conflict` when removal is already in progress or the container is no longer in the state required by pause or resume. A missing main container returns `404 Not Found` when reported by the operation or confirmed by the follow-up lookup. For resume, these mappings apply only after any required sidecar rollback succeeds. Pause/resume sidecar failures, failed rollbacks, and unrelated main-container or lookup failures retain their existing `500` responses.

**Optional `Sandbox.allocation` response field:**
- Returned only when the runtime confirms the sandbox's current concrete Pool allocation.
- Omitted for unconfirmed allocations, non-Pool sandboxes, and allocations being released.
- This field is not a request echo, allocation history, or readiness signal, and does not expose Pod names or other Kubernetes-internal fields.

**Authentication:**
- HTTP Header: `OPEN-SANDBOX-API-KEY: your-api-key`
- Environment Variable: `OPEN_SANDBOX_API_KEY` (for SDK clients)

### 2. diagnostic-api.yml {#diagnostics}

[OpenAPI source](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/diagnostic-api.yml)

**Sandbox Diagnostics API**

Defines structured routing context and best-effort troubleshooting descriptors for sandbox diagnostic logs and events. Context identifies the runtime backend and its diagnostic identifiers. Log and event descriptors either embed plain-text content inline or return a download URL. This spec does not define a structured audit or observability model.

**Main Endpoints (base path `/v1`):**
- `GET /sandboxes/{sandboxId}/diagnostics/context` - Retrieve the runtime backend and backend-defined diagnostic identifiers
- `GET /sandboxes/{sandboxId}/diagnostics/logs` - Retrieve a diagnostic log content descriptor; `scope` is required
- `GET /sandboxes/{sandboxId}/diagnostics/events` - Retrieve a diagnostic event content descriptor; `scope` is required

**Authentication:**
- HTTP Header: `OPEN-SANDBOX-API-KEY: your-api-key`
- Environment Variable: `OPEN_SANDBOX_API_KEY` (for SDK clients)

`scope` is required. Docker and Kubernetes support `container`/`all` for logs and `runtime`/`all` for events. Fast Sandbox supports `runtime`/`all` events; log collection is not implemented there. Unsupported scopes return `DIAGNOSTICS_SCOPE_UNSUPPORTED`.

Context does not take a scope and is available independently of execd readiness.
The built-in server returns `docker` with container identifiers,
`kubernetes` with namespace/workload identifiers and an allocated Pod name when
available, or `fast-sandbox` with an empty identifier map. Kubernetes context
can be queried before a Pod is allocated. Unknown sandboxes return 404;
backends without context support return 501 `DIAGNOSTICS_NOT_IMPLEMENTED`.

Responses use `delivery: inline` with `content`, or `delivery: url` with
`contentUrl` and an optional expiry. The SDK does not download URL content;
inspect `truncated` and `warnings` before treating results as complete.
Python models and CLI JSON/YAML use snake_case fields such as `content_url`.
CLI raw output prints the content or URL without following it.

See [SDK diagnostics](/sdks/#diagnostics) for language support and [CLI diagnostics](/cli/#collect-diagnostics) for command examples.

### 3. execd-api.yaml

[OpenAPI source](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/execd-api.yaml)

**Code Execution API Inside Sandbox**

Defines interfaces for executing code, commands, and file operations within sandbox environments, providing complete code interpreter and filesystem management capabilities. Forward the headers returned by lifecycle endpoint resolution, including `X-EXECD-ACCESS-TOKEN` when required. Do not hard-code an execd address or assume the lifecycle API key alone authorizes direct sandbox access.

**Core Features:**
- **Code Execution**: Stateful code execution supporting Python, JavaScript, and other languages with context lifecycle management
- **Command Execution**: Shell command execution with foreground/background modes and polling endpoints for status/output
- **File Operations**: Complete CRUD operations for files and directories
- **Real-time Streaming**: Real-time output streaming via SSE (Server-Sent Events)
- **System Monitoring**: Real-time monitoring of CPU and memory metrics
- **Access Control**: Token-based API authentication via `X-EXECD-ACCESS-TOKEN`

**Main Endpoint Categories:**

**Health Check:**
- `GET /ping` - Service health check

**Code Interpreter:**
- `GET /code/contexts` - List active code execution contexts (filterable by language)
- `DELETE /code/contexts` - Delete all contexts for a language
- `DELETE /code/contexts/{context_id}` - Delete a specific context
- `POST /code/context` - Create a code execution context
- `POST /code` - Execute code in a context (streaming output)
- `DELETE /code` - Interrupt code execution

**Command Execution:**
- `POST /command` - Execute shell command (streaming output)
- `DELETE /command` - Interrupt command execution
- `GET /command/status/{id}` - Get foreground/background command status
- `GET /command/{id}/logs` - Fetch accumulated stdout/stderr for a background command

**Bash Session:**
- `POST /session` - Create a bash session
- `POST /session/{sessionId}/run` - Run command in a bash session (streaming output)
- `DELETE /session/{sessionId}` - Delete a bash session

**Filesystem:**
- `GET /files/info` - Get metadata for files
- `DELETE /files` - Delete files (not directories)
- `POST /files/permissions` - Change file permissions
- `POST /files/mv` - Move/rename files
- `GET /files/search` - Search files (supports glob patterns)
- `POST /files/replace` - Batch replace file content
- `POST /files/upload` - Upload files (multipart)
- `GET /files/download` - Download files (supports range requests)

On Linux, `GET /files/info`, `GET /files/search`, and `GET /directories/list` use the entry's birth time for `created_at` when `statx` reports `STATX_BTIME`; symbolic links report the link's own timestamp. If birth time is unavailable or the lookup fails, execd preserves its legacy fallback: inode change time when available, otherwise modification time. These fallback timestamps are not true creation times and can change after metadata or content updates.

`GET /files/info` and `GET /files/download` (and their `/v1/filesystem/{uid}/{gid}` variants) expand `$VAR`, `${VAR}`, and a leading `~` in `path` by default, and reject a path that references an undefined variable. Pass `literal=true` to skip expansion and treat the path exactly as written — a file literally named `report-$VERSION.txt` stays that name.

By default `GET /files/info` reports a symlink's own metadata (`Lstat` semantics). Pass `follow=true` to resolve symlinks the same way `GET /files/download` opens them: the target's metadata is reported, and a dangling link returns `404 FILE_NOT_FOUND` instead of claiming the file exists — so existence checks agree with what a download would serve.

`GET /files/download`, its `/v1/filesystem/{uid}/{gid}/files/download` variant, and `/v1/isolated/session/{sessionId}/files/download` reject an opened directory with `400 INVALID_REQUEST_BODY` and `path is a directory: <path>` before serving whole-file, byte-range, or line-based content. This also covers a symlink to a directory wherever the route's existing path resolution follows it. Use the corresponding `directories/list` route to list entries.

The download routes serve a single satisfiable byte range as `206 Partial Content`. If a `Range` header contains multiple satisfiable byte ranges, the handler ignores the header and uses the whole-file response (`200 OK` for an unconditional request).

A `Range` header rejected by the download handler returns `416` with JSON code `UNKNOWN` and message `invalid Range header: <header>`. A well-formed range selecting no bytes returns JSON `416` with code `UNKNOWN`, message `requested range not satisfiable: <header>`, and `Content-Range: bytes */<size>`.

Conditional requests are honoured before the JSON `416`: a matching `If-Modified-Since` still returns `304 Not Modified`, while a stale or invalid `If-Range` makes the server ignore the `Range` header and return the full `200 OK` response. `If-None-Match: *` also returns `304 Not Modified`, and a failed `If-Unmodified-Since` or an unmatched `If-Match` returns `412 Precondition Failed`. A `Range` header with more than 200 specs is ignored and the server returns the full `200 OK` response. On an empty file, any otherwise valid `Range` header is ignored and the server returns `200 OK` with an empty body, except `bytes=-0`, which still returns `416`.

**Directory Operations:**
- `GET /directories/list` - List directory contents with optional depth control
- `POST /directories` - Create directories with permissions (mkdir -p semantics)
- `DELETE /directories` - Recursively delete directories

**System Metrics:**
- `GET /metrics` - Get system resource metrics
- `GET /metrics/watch` - Watch system metrics in real-time (SSE stream)

**Isolated Execution (base path `/v1/isolated`):**
- `POST /session` - Create an isolated bash session
- `GET /sessions` - List isolated sessions
- `GET /capabilities` - Get isolator capabilities
- `GET /session/{sessionId}` - Get isolated session state
- `DELETE /session/{sessionId}` - Delete an isolated session
- `POST /session/{sessionId}/run` - Run a command in an isolated session (foreground SSE or background execution)
- `GET/DELETE /session/{sessionId}/runs/{runId}` - Get status or interrupt an isolated run
- `GET /session/{sessionId}/runs/{runId}/logs` - Retrieve isolated run logs
- `GET /session/{sessionId}/files/info` - Get file information
- `GET /session/{sessionId}/files/download` - Download a file
- `POST /session/{sessionId}/files/upload` - Upload a file
- `DELETE /session/{sessionId}/files` - Remove files
- `POST /session/{sessionId}/files/mv` - Rename or move files
- `POST /session/{sessionId}/files/permissions` - Change file permissions
- `POST /session/{sessionId}/files/replace` - Replace file content
- `GET /session/{sessionId}/files/search` - Search files
- `GET /session/{sessionId}/directories/list` - List directory contents
- `POST /session/{sessionId}/directories` - Create directories
- `DELETE /session/{sessionId}/directories` - Delete directories

Check `/v1/isolated/capabilities` before using runtime-dependent isolation features.

### 4. egress-api.yaml

[OpenAPI source](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/egress-api.yaml)

**Sandbox Egress Runtime API**

Defines the runtime egress policy interface exposed directly by the [egress sidecar](/architecture/network/egress) inside a sandbox. Unlike lifecycle operations, this API is reached by first resolving the sandbox endpoint for the egress port and then calling the sidecar endpoint directly.

**Core Features:**
- **Policy Inspection**: Retrieve the currently enforced egress policy and derived runtime mode
- **Policy Mutation**: Patch egress rules at runtime using sidecar merge semantics
- **Direct Sidecar Access**: Access via sandbox endpoint resolution instead of server-side lifecycle forwarding
- **Optional Sidecar Auth**: Supports endpoint-specific headers when the egress sidecar requires auth

**Main Endpoints:**
- `GET /policy` - Get the current egress policy
- `PATCH /policy` - Merge new egress rules into the current policy
- `DELETE /policy` - Remove specific egress rules from the current policy by target
- `POST/GET/PATCH/DELETE /credential-vault` - Create, inspect, mutate, or delete vault state
- `GET /credential-vault/credentials` and `GET /credential-vault/credentials/{credential_name}` - Read sanitized credential metadata
- `GET /credential-vault/bindings` and `GET /credential-vault/bindings/{binding_name}` - Read binding metadata

Credential values are write-only. Enable Credential Proxy and an egress policy before creating a vault. Template-backed (fsb) sandboxes use the server-routed `/sandboxes/{sandboxId}/credential-vault` endpoints above: the server relays revisions to the egress-held vault over the FastPath handler relay, the ack is synchronous, and values never appear on any read (see [Credential Vault](/guides/credential-vault)).

## Technical Features

### Streaming Output (Server-Sent Events)

Code execution and command execution interfaces use SSE for real-time streaming output, supporting the following event types:
- `init` - Initialization event
- `status` - Status update
- `stdout` / `stderr` - Standard output/error streams
- `result` - Execution result
- `execution_complete` - Execution completed
- `execution_count` - Execution count
- `error` - Error information

For Jupyter-backed `POST /code` executions, `execution_complete` is a success-only terminal event sent after the execution's output and result events. Failed executions report `error` without `execution_complete`. Read the stream through its terminal event; an earlier status update or the end of a connection alone does not establish success.

If Jupyter sends no acknowledgment for the request within the acknowledgment deadline, execd ends the stream with `KernelAcknowledgmentTimeout`. The deadline is five seconds by default and can be raised with `--jupyter-execute-acknowledgment-timeout` or `EXECD_JUPYTER_EXECUTE_ACKNOWLEDGMENT_TIMEOUT` on slower runtimes. The deadline covers the initial acknowledgment, so an acknowledged execution can run longer. The timeout leaves the cell's execution outcome unknown: the request can still reach the kernel at a later socket recycle, so a timed-out cell may still execute and callers should not retry side-effecting code blindly.

### Resource Limits

Supports flexible resource configuration (similar to Kubernetes):
```json
{
  "cpu": "500m",
  "memory": "512Mi",
  "gpu": "1"
}
```

### File Permissions

Supports Unix-style file permission management:
- Owner
- Group
- Permission mode values such as 644 or 755
