---
title: Client-Initiated Reverse TCP Port Forwarding
authors:
  - "@noxlys"
creation-date: 2026-12-21
last-updated: 2026-12-23
status: draft
---

# OSEP-0052: Client-Initiated Reverse TCP Port Forwarding

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Endpoint and authentication](#endpoint-and-authentication)
  - [Wire protocol](#wire-protocol)
  - [Sandbox-side listeners](#sandbox-side-listeners)
  - [Relay, flow control, and close semantics](#relay-flow-control-and-close-semantics)
  - [Limits and configuration](#limits-and-configuration)
  - [SDK surface](#sdk-surface)
  - [MCP surface](#mcp-surface)
  - [Proxy and ingress routing](#proxy-and-ingress-routing)
  - [Observability](#observability)
  - [Implementation plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Add opt-in reverse TCP port forwarding from a sandbox to the SDK or MCP client host. A client opens a WebSocket control stream to `execd` and registers loopback listeners inside the sandbox; each TCP connection accepted on a registered listener is relayed over that stream to a client-local destination chosen by the client. The client always initiates the connection, so the feature works behind NAT without opening an inbound port on the client host.

## Motivation

Issue [#3850](https://github.com/opensandbox-group/OpenSandbox/issues/3850) describes a common development and testing workflow: a mock API runs on the developer's laptop bound to loopback, and an integration test inside a remote sandbox needs to call it. The developer wants to keep the mock private and avoid installing an SSH server or a separate tunnel client in the sandbox.

Today `sandbox_get_endpoint` / `getEndpoint` only exposes services running **inside** the sandbox to the client. There is no supported way for a process inside the sandbox to reach a service on the client host:

- Running an SSH server or `ssh -R` sidecar in the sandbox adds an image dependency, a credential, and a persistent process the sandbox can tamper with.
- Exposing the client service on a public interface opens it beyond loopback and often requires router or firewall changes.
- [Egress Forward Mode](/guides/egress-forward-mode) and the RFC in [#3727](https://github.com/opensandbox-group/OpenSandbox/issues/3727) route **host-originated HTTP/MCP requests through the sandbox egress boundary**. Here the direction is reversed: an application inside the sandbox initiates a raw TCP connection to a client-local service.

`execd` already terminates WebSocket connections (`/pty/:sessionId/ws`), is reachable through the resolved endpoint, the deprecated server proxy, and the ingress gateway, and shares one access-token middleware across its API. Carrying the tunnel over a client-initiated WebSocket to `execd` reuses that path and needs no lifecycle API change.

### Goals

- Let a client map one or more sandbox loopback TCP ports to client-local TCP destinations for the lifetime of a client-initiated stream.
- Keep the sandbox side bound to `127.0.0.1` in the sandbox network namespace by default, and let the client explicitly choose every destination it is willing to dial.
- Work behind NAT with no inbound listener on the client host.
- Release every sandbox-side listener and active connection when the stream closes, `execd` shuts down, or the sandbox stops; leave no leaked goroutines, sockets, or ports.
- Bound forwards, concurrent connections, and buffers per sandbox and expose per-connection audit records.
- Expose the same operation through all five sandbox SDKs and a narrow MCP tool that can only select pre-approved destinations.
- Reuse the existing `execd` endpoint, authentication, and WebSocket-capable proxy/ingress paths.

### Non-Goals

- UDP, Unix-domain sockets, HTTP-level routing, or L7 inspection. The tunnel carries opaque TCP bytes.
- Sandbox-to-sandbox or client-to-client tunnels.
- Binding sandbox listeners on non-loopback interfaces in v1 (for example `0.0.0.0` or a Pod IP).
- Persisting listeners across `execd` restarts or sandbox pause/resume, and transparent reconnect with exactly-once byte semantics. A dropped stream closes the handle; the client may open a new session.
- Multiple concurrent owners for the same sandbox port.
- Replacing SSH, VPNs, or Egress Forward Mode.

## Requirements

| ID | Requirement |
|---|---|
| R1 | Reverse forwarding is opt-in per stream: nothing is bound or relayed until a client opens a session on `execd`. No lifecycle API or `CreateSandboxRequest` change is required. |
| R2 | Each forward maps one sandbox TCP port (`1-65535`) on `127.0.0.1` inside the sandbox network namespace to one client-chosen destination (`host:port`). The sandbox port must be free when registered and must not collide with another forward in the same session. |
| R3 | The client declares every forward at registration. Sandbox code cannot request arbitrary client destinations; it can only connect to a port the client already registered. |
| R4 | The WebSocket endpoint uses the existing `execd` access-token middleware, including runtime-init gating and the `X-EXECD-ACCESS-TOKEN` header or PTY-style browser subprotocol credential. |
| R5 | A sandbox port has at most one active owner. Registering a port already owned by another session returns a conflict error; an address already in use inside the sandbox fails registration. |
| R6 | Closing the WebSocket, `execd` shutdown, or sandbox stop closes every listener owned by the session and every active relayed connection promptly. |
| R7 | Active and pending sessions, forwards, concurrent connections, per-connection buffered bytes, and handshake size are bounded per sandbox. Limits are configurable and exceed behavior is deterministic. |
| R8 | Each accepted connection produces an audit record with sandbox ID, sandbox port, destination, bytes in each direction, duration, and outcome. Payload bytes are never logged. |
| R9 | Works through a direct `execd` endpoint on Docker, Kubernetes, and Fast Sandbox, and through the ingress gateway over RFC 6455 HTTP/1.1 on Kubernetes and Fast Sandbox (Docker runtime supports only `ingress.mode = "direct"`). The deprecated server proxy WebSocket route also works when external proxy access to `execd` port `44772` is available (it returns `400` when `[execd].auth_signing_key_file` is enabled, independent of this feature). |
| R10 | Python, JavaScript/TypeScript (Node.js), Go, Kotlin, and C# SDKs expose an open/close handle. MCP exposes open/close tools that select only destinations from a pre-approved map. |
| R11 | The feature is additive: existing `execd` routes, PTY WebSocket behavior, and response schemas are unchanged. |
| R12 | Reverse forwarding requires a per-sandbox network namespace. Docker `docker.network_mode = "host"` and Kubernetes templates with `hostNetwork: true` share the host/node namespace, so listeners are host-visible and port ownership is host-wide. The server marks those sandboxes host-scoped, `execd` reports the scope before registration, and the SDK/MCP helper rejects host mode before binding unless the caller explicitly accepts it. |

## Proposal

A client opens a WebSocket to `execd` and sends a `register` message listing the forwards it authorizes:

```text
sandbox 127.0.0.1:18080  ──▶  execd reverse-forward session  ──▶  client 127.0.0.1:8080
```

```json
{
  "type": "register",
  "forwards": [
    { "sandboxPort": 18080, "destination": "127.0.0.1:8080" }
  ]
}
```

`execd` validates the request, binds a TCP listener on `127.0.0.1:<sandboxPort>` for each entry, and replies with `registered`. When a process inside the sandbox connects to `127.0.0.1:18080`, `execd` accepts the connection, sends an `open` control message over the WebSocket, and waits for the client to dial `127.0.0.1:8080` and answer `opened`. Both sides then relay bytes as length-prefixed binary frames tagged with a stream ID until either side closes. The client chooses the destination, so the sandbox can never ask the client to dial an unregistered address.

The registration is immutable for the lifetime of the session. Closing the WebSocket (or the returned SDK handle) closes all listeners and connections. A new session is needed to change ports or destinations.

### Notes/Constraints/Caveats

- The stream is a **client-initiated** connection: the sandbox never connects to the client host directly. This is what makes the feature work behind NAT and keeps the client service bound to loopback.
- **Host-network topologies are host-scoped.** Docker `docker.network_mode` defaults to `"host"` (`server/configuration.md`), which puts every sandbox container in the Docker host's network namespace; Kubernetes templates can also set `hostNetwork: true`, which puts the Pod in the node network namespace. In both cases `127.0.0.1:<sandboxPort>` is a host/node listener: two such sandboxes registering the same port collide, and any host or peer process can connect to it and trigger the client to dial the registered destination. Use a per-sandbox namespace (`bridge`, `pasta`, `slirp4netns`, a custom Docker network, or a Kubernetes Pod network) for sandbox-local listeners. The server marks host-scoped sandboxes in the execd environment, `execd` reports the scope before registration, and the SDK/MCP helper rejects host mode before binding unless explicitly allowed.
- Listener lifetime is tied to the stream and the `execd` process. A sandbox pause freezes the guest and may break the underlying TCP stream; a resumed sandbox sees the handle closed and the client reopens a session. Listeners do not survive `execd` restarts.
- An in-flight request or response that was already buffered inside the client-local service can still complete after the sandbox connection closes; the tunnel does not provide transactional delivery.
- The client must stay online for the tunnel to work. There is no server-side buffering or store-and-forward.
- The same sandbox port cannot be registered by two sessions at once. This avoids ambiguous ownership and makes teardown deterministic.
- Traffic is relayed through `execd`'s user-space relay loop. It is suitable for control traffic, mock APIs, and test fixtures, not as a high-throughput data plane.

### Risks and Mitigations

- **Sandbox reaches unintended client services.** The client explicitly registers each destination, and MCP only accepts names from a pre-approved operator map. The sandbox can only connect to the registered sandbox port; it cannot name a destination. Loopback destinations remain the default recommendation.
- **Port or resource leaks.** Listeners and connection goroutines are owned by the WebSocket handler and closed with `defer` plus a session context; a reaper closes connections that do not complete `open` within the open timeout. Tests assert zero active forwards and connections after close.
- **Slow or stalled peers.** Each connection has a bounded outbound queue; when it is full the relay stops reading from the source socket, applying TCP backpressure instead of dropping bytes. A stalled control stream closes the session after the write deadline.
- **Unbounded resource use.** Per-sandbox active and pending session count, forward count, connection count, buffer size, and handshake size are capped by configuration. Pending WebSocket upgrades count against the session cap from accept until close, so a valid token cannot hold unlimited unregistered sockets. Excess upgrades are rejected with HTTP `429`/`session_limit`; excess registrations and connections get deterministic errors and metrics.
- **Authentication bypass.** The WebSocket route sits behind the existing `execd` access-token middleware and runtime-init gate. Browser-style credentials use the same subprotocol mechanism as the PTY WebSocket.
- **Sandbox code snooping on relayed bytes.** Sandbox code controls the sandbox network namespace and can already read loopback traffic inside the sandbox. The tunnel protects the client host boundary, not the sandbox boundary; callers should not send secrets the sandbox must not see.
- **Host-network listeners escape the sandbox.** In Docker `network_mode = "host"` or a Kubernetes `hostNetwork: true` Pod the listener lives in the host/node namespace, so unrelated processes can connect and ports collide across sandboxes. The server marks the scope and the helper rejects host mode before binding unless the caller opts in; operators that need sandbox-local ownership configure a per-sandbox network mode.
- **Browser JavaScript has no raw TCP dialer.** The JavaScript/TypeScript helper needs to dial client-local TCP destinations, which browsers cannot do directly. The helper is Node.js-only in v1 and rejects other runtimes with an unsupported-runtime error; a browser build needs a local TCP bridge or a separate API.

## Design Details

### Endpoint and authentication

Add one route to `execd`:

```text
GET /v1/reverse-forwards   (WebSocket upgrade, RFC 6455)
```

It is registered alongside the existing routes in `components/execd/pkg/web/router.go`, behind `runtimeInitGate()` and `accessTokenMiddleware()` like other business APIs. The WebSocket handshake accepts `X-EXECD-ACCESS-TOKEN` (the normal SDK header) and, for browser clients, the same subprotocol credential pattern used by `/pty/:sessionId/ws`. Because the request is not a PTY upgrade, `requestAccessToken` in `router.go` is extended to treat this path as a WebSocket credential path as well.

The existing `/pty/:sessionId/ws` behavior and token selection precedence are unchanged. The route is blocked by ingress only for `:44772/internal/init`; `/v1/reverse-forwards` passes through the ingress gateway like any other execd path.

### Wire protocol

Control messages are WebSocket **text** frames containing JSON objects with a `type` field. Data frames are WebSocket **binary** frames:

```text
+----------------+------------------------------------------+
| stream ID (4B) | payload (1..65536 bytes, opaque TCP data) |
+----------------+------------------------------------------+
```

| Type | Direction | Fields | Meaning |
|---|---|---|---|
| `hello` | execd → client | `networkScope: "sandbox" \| "host"`, `limits` | Sent immediately after the upgrade, before `register`; lets the client reject host-scoped topologies before any listener is bound. |
| `register` | client → execd | `forwards: [{sandboxPort, destination}]` | First client message; declares the session. |
| `registered` | execd → client | `forwards: [{sandboxPort, destination}]`, `scope: "sandbox" \| "host"` | Listeners are bound and ready; `scope` reports whether they live in a per-sandbox or shared host namespace. |
| `open` | execd → client | `id`, `sandboxPort` | A sandbox connection was accepted; client must dial the registered destination. |
| `opened` | client → execd | `id` | Client connected to the destination; data frames may flow. |
| `open_failed` | client → execd | `id`, `code`, `message` | Client could not dial; `execd` closes the sandbox connection. |
| `data` (binary) | both | stream ID + bytes | Relay payload. |
| `close_write` | both | `id` | Half-close: no more data from this side. |
| `close` | both | `id`, optional `code` | Close the connection in both directions. |
| `error` | execd → client | `code`, `message` | Fatal session error; the session closes after sending it. |
| `ping` / `pong` | both | optional `id` | Keepalive; `execd` closes a session that misses two intervals. |

Rules:

- After the upgrade `execd` sends `hello`; the first client text frame must be `register` within `handshake_timeout` (default 10s) and at most `max_handshake_bytes` (default 64 KiB). A malformed or duplicate `register` produces `error` and closes the session.
- Stream IDs are allocated by `execd` and are unique within a session. Data frames for an unknown or not-yet-`opened` stream are a protocol error.
- `open` must be answered with `opened` or `open_failed` within `open_timeout` (default 5s); otherwise `execd` closes the sandbox connection and sends `close`.
- Control frames and binary frames may interleave. Payloads larger than the configured frame payload cap are split across frames.
- Protocol errors carry stable machine-readable codes such as `invalid_register`, `port_in_use`, `forward_limit`, `connection_limit`, `open_timeout`, and `handshake_timeout`.

### Sandbox-side listeners

A new `pkg/reverseforward` package in `components/execd` owns the session manager:

- A process-wide registry keyed by sandbox port prevents two sessions from registering the same port. The registry is guarded by a mutex; a second registration returns `port_in_use`.
- Each forward binds `tcp` on `127.0.0.1:<sandboxPort>` with a `net.ListenConfig` bound to the session context. Bind failures (address already in use, invalid port, privileged port error) fail the whole registration atomically: any listeners already opened for the request are closed before `error` is sent.
- The accept loop runs one goroutine per listener. On accept it registers the connection against the per-sandbox connection limit, allocates a stream ID, and sends `open`. It does not read from the accepted socket until `opened` arrives, so the sandbox sees normal TCP accept semantics while the client dials.
- On session end (WebSocket read/write error, `close`, `execd` shutdown), the session context is cancelled, all listeners are closed, all active connections are closed, and the registry entries are removed. `Serve` waits for all goroutines to exit before returning.
- The listener binds only IPv4 loopback `127.0.0.1` in the sandbox network namespace. A future option may add `::1` or non-loopback binds; v1 keeps the sandbox exposure minimal.
- **Network namespace scope.** On standard Kubernetes Pods and Fast Sandbox each sandbox has its own network namespace, so `127.0.0.1` is sandbox-local. On Docker, `bridge`, `pasta`, `slirp4netns`, and custom networks provide a per-sandbox namespace; `docker.network_mode = "host"` does not, so the listener is host-scoped. Kubernetes templates with `hostNetwork: true` are likewise node-scoped.
  - The lifecycle server injects `EXECD_NETWORK_SCOPE=host` into the main container when it launches a host-network Docker sandbox or a Pod template with `hostNetwork: true`; otherwise the value defaults to `sandbox` (Fast Sandbox guests are always `sandbox`). `execd` reports this scope in its `hello` frame immediately after the WebSocket upgrade, before the client sends `register`, and includes `scope` in `registered`.
  - The SDK/MCP helper checks `hello.networkScope` before sending `register` and fails with an unsupported-topology error when it is `host`, unless the caller explicitly allows host-scoped listeners. Because the check happens before `register`, no host-visible listener is bound for a rejected call.

### Relay, flow control, and close semantics

- Each stream has two bounded queues (sandbox → client and client → sandbox), each holding up to `buffer_bytes` (default 64 KiB). A single writer goroutine per direction drains its queue to the WebSocket or TCP socket.
- When a queue is full, the reader goroutine stops reading from its source socket. TCP backpressure propagates to the sandbox process or the client-local service instead of dropping data.
- WebSocket writes are serialized by one writer goroutine so control and data frames never interleave mid-frame.
- Half-close maps to TCP `CloseWrite` (`shutdown(SHUT_WR)`) on the destination side. A stream is fully closed when both directions have sent `close_write` and drained, or when either side sends `close`/resets. All per-stream buffers are released when the stream is removed from the session map.
- A connection that fails to establish within `open_timeout`, or whose client reports `open_failed`, closes the sandbox-side socket with a reset/close so the sandbox process observes a normal connection failure.
- The client-side relay uses the same framing and queue rules; the SDK helper owns the dialer, stream map, and close handling so callers only see the open handle.

### Limits and configuration

`execd` flags and environment variables (parsed in `pkg/flag`):

| Flag | Environment | Default | Description |
|---|---|---|---|
| `--reverse-forward-max-sessions` | `EXECD_REVERSE_FORWARD_MAX_SESSIONS` | `16` | Maximum active and pending WebSocket sessions per sandbox. A session counts from upgrade accept (including handshake) until closed. |
| `--reverse-forward-max-forwards` | `EXECD_REVERSE_FORWARD_MAX_FORWARDS` | `16` | Maximum forwards registered per sandbox across all sessions. |
| `--reverse-forward-max-connections` | `EXECD_REVERSE_FORWARD_MAX_CONNECTIONS` | `64` | Maximum concurrent relayed connections per sandbox. |
| `--reverse-forward-buffer-bytes` | `EXECD_REVERSE_FORWARD_BUFFER_BYTES` | `65536` | Per-direction buffered bytes per connection. |
| `--reverse-forward-open-timeout` | `EXECD_REVERSE_FORWARD_OPEN_TIMEOUT` | `5s` | Time allowed for `opened`/`open_failed` after `open`. |
| `--reverse-forward-handshake-timeout` | `EXECD_REVERSE_FORWARD_HANDSHAKE_TIMEOUT` | `10s` | Time allowed for the first `register` frame. |
| `--reverse-forward-max-handshake-bytes` | `EXECD_REVERSE_FORWARD_MAX_HANDSHAKE_BYTES` | `65536` | Maximum size of the `register` frame. |

Setting `--reverse-forward-max-forwards=0` disables the endpoint (the upgrade returns a clear error). A session that would exceed `--reverse-forward-max-sessions` is rejected before upgrade with HTTP `429` and `error=session_limit` (the pending-handshake slot is acquired at upgrade time and released on session close), and the `execd_reverse_forward_sessions_total{outcome="limit"}` metric is incremented. A connection accepted beyond the connection limit is accepted and immediately closed with a reset, and the `execd_reverse_forward_connections_total{outcome="limit"}` metric is incremented.

### SDK surface

Each sandbox SDK gains one high-level helper that opens the WebSocket, sends `register`, and returns a handle. The handle exposes the registered forwards, `close()`, and a `wait_closed()`/`closed` signal. The helper dials client-local destinations and relays bytes until the handle is closed or the stream ends.

Illustrative shapes:

```python
# Python (async and sync variants)
handle = await sandbox.open_reverse_forward(
    [ReverseForward(sandbox_port=18080, destination="127.0.0.1:8080")]
)
try:
    ...  # run tests in the sandbox that call http://127.0.0.1:18080
finally:
    await handle.close()
```

```ts
// TypeScript
const handle = await sandbox.openReverseForward([
  { sandboxPort: 18080, destination: "127.0.0.1:8080" },
]);
try {
  // ...
} finally {
  await handle.close();
}
```

Go returns a `*ReverseForwardHandle` with `Close() error` and `Wait() error`; Kotlin returns a `Closeable`; C# returns an `IAsyncDisposable` with `WaitForExitAsync`. The helper uses the same resolved endpoint and auth headers as other execd calls, so it works with direct endpoints, the server proxy, and `secureAccess` tokens.

Each SDK adds its WebSocket client dependency where one is not already present (for example Python `websockets` or `httpx-ws`, Go `gorilla/websocket`); Kotlin (OkHttp), C# (`ClientWebSocket`), and Node.js (global `WebSocket` on supported runtimes or `ws`) already have one. The JavaScript/TypeScript helper is **Node.js-only** in v1 because it must open raw TCP connections to registered destinations; browser builds reject the call with an unsupported-runtime error and would need a local TCP bridge.

### MCP surface

The sandbox MCP server keeps the destination authorization on the operator side:

- Configuration accepts a named allowlist, for example `--reverse-forward-allow mock-api=127.0.0.1:8080,fixtures=127.0.0.1:9000`. Raw addresses are not accepted from tool calls.
- `sandbox_open_reverse_forward(sandbox_id, name, sandbox_port)` opens a session for one pre-approved destination and returns a handle ID. The MCP server process keeps the WebSocket and relay alive in the background.
- `sandbox_close_reverse_forward(handle_id)` closes the handle and releases the sandbox listener. Handles are closed automatically when the sandbox is killed or the MCP server exits.
- A tool call can only select a destination name from the allowlist and a sandbox port. It cannot ask the MCP host to dial an arbitrary address.

### Proxy and ingress routing

No lifecycle server route is required. The endpoint returned by `GetEndpoint(44772)` already points at `execd` directly or through the ingress gateway, and `server/opensandbox_server/api/proxy.py` already proxies WebSocket upgrades under `/sandboxes/{sandbox_id}/proxy/{port}`. The ingress gateway forwards RFC 6455 upgrades over HTTP/1.1 on Kubernetes and Fast Sandbox; the Docker runtime supports only `ingress.mode = "direct"`, so Docker uses the direct endpoint. The same TLS-termination constraint documented for WebSocket applies. The deprecated server proxy path works because it tunnels the upgrade bytes unchanged, except that external proxy access to port `44772` is rejected with `400` when `[execd].auth_signing_key_file` is configured (the existing `_reject_proxy_if_execd_auth_enabled(44772)` rule); direct endpoint and ingress gateway paths remain available in that configuration.

### Observability

`execd` emits structured logs and metrics:

- `reverse_forward.session_opened` with `sandbox_id`, forward count, and ports.
- `reverse_forward.connection_closed` with `sandbox_id`, `sandbox_port`, `destination`, `bytes_from_sandbox`, `bytes_to_sandbox`, `duration_ms`, and `outcome` (`closed`, `open_failed`, `open_timeout`, `reset`, `limit`). `sandbox_id` is included explicitly because execd does not attach `OPENSANDBOX_ID` to log records automatically, so aggregated per-connection events must carry it to be attributable to a sandbox.
- Metrics: `execd_reverse_forward_active_sessions`, `execd_reverse_forward_sessions_total{outcome}`, `execd_reverse_forward_active_forwards`, `execd_reverse_forward_active_connections`, `execd_reverse_forward_connections_total{outcome}`, and `execd_reverse_forward_bytes_total{direction}`.

Payload bytes are never logged. Destination addresses are host-local addresses chosen by the client; if an operator considers them sensitive, the log field can be reduced to the sandbox port while keeping the audit record in the client-side handle.

### Implementation plan

1. **execd**: add `pkg/reverseforward` (session manager, framing, relay, limits), the `/v1/reverse-forwards` route, auth/runtime-init wiring, the `hello` network-scope frame and `EXECD_NETWORK_SCOPE` handling, flags, metrics, and `specs/execd-api.yaml` documentation; inject `EXECD_NETWORK_SCOPE=host` from the server for host-network Docker sandboxes and Kubernetes `hostNetwork: true` templates.
2. **SDKs**: add the handle and WebSocket transport to Python, JavaScript/TypeScript, Go, Kotlin, and C#; keep sync/async variants aligned in Python and JS.
3. **MCP**: add the allowlist configuration and open/close tools with tests.
4. **Docs and examples**: document the feature in the execd API reference and SDK guides, and add a runnable example that starts a local mock API and calls it from inside a sandbox.

## Test Plan

- **execd unit tests**: framing encode/decode and malformed frames; registration validation (duplicate port, invalid port, handshake size, timeout); atomic listener rollback on bind failure; port registry conflict across sessions; session limit including pending handshakes (upgrade `429` when full, slot released on close); connection limit and buffer backpressure; half-close and reset handling; open timeout and `open_failed`; session close releases listeners and goroutines (`goleak` or explicit counters); `go test -race ./...` for the new package and web router.
- **execd integration tests**: `httptest` WebSocket server plus real TCP listeners; a test client dials a local echo server and verifies byte-for-byte transfer, concurrent streams, large payloads split across frames, and slow-reader backpressure. Auth tests cover missing/invalid token (`401`), runtime-init gate (`503`), and browser subprotocol credentials.
- **Routing tests**: WebSocket upgrade through the server proxy and through the ingress gateway on Kubernetes/Fast Sandbox (existing proxy/ingress WebSocket tests extended to the new path); Docker direct-endpoint path is covered by the end-to-end test.
- **SDK tests**: one per language using a local WebSocket test server and local TCP echo server; handle close, remote close, dial failure, and concurrent streams; JS tests cover Node.js success and browser/unsupported-runtime rejection. Run lint, typecheck, and the existing SDK test suites.
- **Topology and proxy tests**: `hello` reports `host` for Docker host-network sandboxes and Kubernetes `hostNetwork: true` Pods and the helper rejects before binding (no listener created); `EXECD_NETWORK_SCOPE` injection is covered in server tests; server proxy path returns the existing `400` when `auth_signing_key_file` is configured.
- **MCP tests**: allowlist enforcement (unknown name and raw address rejected), open/close handle lifecycle, and cleanup on server exit.
- **End-to-end**: on Docker (bridge network) and Kubernetes, start a mock HTTP server on the test host loopback, open a reverse forward through the SDK, and run `curl`/Python inside the sandbox against `127.0.0.1:<sandboxPort>`; verify the mock server receives the request and the sandbox listener disappears after `close()`. Add a Docker host-network case and a Kubernetes `hostNetwork: true` case asserting the helper rejects the host-scoped topology before binding unless explicitly allowed.

## Drawbacks

- The tunnel is relayed through `execd` and the control WebSocket, so it adds a hop and framing overhead compared with a direct network route.
- Every SDK needs a WebSocket client and a small relay implementation; this is more code than a server-only endpoint.
- The client must stay connected; there is no persistence or automatic reconnect.
- Sandbox code can reach any client-local service the caller chooses to map, so callers must choose destinations deliberately, especially when exposing non-loopback or sensitive services.
- Only one owner per sandbox port keeps the model simple, but two independent test processes cannot share a port.

## Alternatives

- **SSH server or `ssh -R` sidecar in the sandbox**: adds an image dependency, key management, and a long-running process inside the sandbox that sandbox code can read or kill.
- **Server-mediated tunnel**: the lifecycle server holds the stream and relays bytes. This adds server state and bandwidth, and the server is not the machine that can dial client-local services in the common localhost workflow.
- **Reuse Egress Forward Mode (#3727)**: that path routes host-originated HTTP/MCP requests through the sandbox egress boundary. It is the opposite direction, is HTTP-oriented, and does not cover a sandbox process opening an arbitrary TCP connection to a client-local service.
- **Run a tunnel binary via the command API**: requires the client host to be reachable from the sandbox (not NAT-friendly) and installs or embeds a helper in the sandbox.
- **HTTP/2 CONNECT or gRPC streaming**: needs HTTP/2 end-to-end support through ingress and all SDK HTTP stacks; WebSocket is already supported by `execd`, the server proxy, and ingress.
- **Polling over command/file APIs**: high latency and awkward bidirectional flow control.

## Infrastructure Needed

No new service or infrastructure. `execd` already uses `gorilla/websocket`; SDKs that lack a WebSocket client add a small dependency as noted above. No Kubernetes CRD, lifecycle server route, or external broker is required.

## Upgrade & Migration Strategy

The change is additive and opt-in. Existing sandboxes and SDK calls are unaffected until a client calls the new helper. `execd` gains flags with safe defaults and a new route documented in `specs/execd-api.yaml`; SDKs release the helper as a minor feature. Older `execd` images answer `404` on the new route, which SDKs surface as an unsupported-capability error. No persisted state or configuration migration is required.
