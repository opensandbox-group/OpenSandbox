---
title: Execd
description: High-level architecture of execd — the in-sandbox execution daemon powering commands, Jupyter code contexts, interactive PTYs, file APIs, and layered process isolation.
---

# Execd

`execd` is OpenSandbox's in-sandbox data-plane daemon (`components/execd/`, default port `44772`). While the lifecycle server manages containers and microVMs from the outside, `execd` runs inside each sandbox to serve command execution, stateful shells, Jupyter code contexts, interactive WebSocket terminals, filesystem operations, process metrics, and local port proxying.

![execd overview](../../public/images/execd-overview.svg)

The runtime injects `execd` alongside the user's workload — staged onto the container in Docker, copied via an init container in Kubernetes pods, or baked directly into [Fast Sandbox](/architecture/fast-sandbox/templates) golden images. All endpoints (except `/ping` and `/ready`) enforce `X-EXECD-ACCESS-TOKEN` authentication when configured by the platform.

## Core Capabilities

![execd request pipeline](../../public/images/execd-request-pipeline.svg)

| Area | Primary Routes | Purpose |
|---|---|---|
| **Health** | `GET /ping`, `GET /ready` | Unauthenticated liveness and allocation-readiness probes |
| **Commands & Sessions** | `/command`, `/session` | Foreground SSE-streamed execution, background commands with paged log polling, and stateful Bash/POSIX shell sessions |
| **Code Execution** | `/code`, `/code/contexts` | Persistent Jupyter kernel contexts powering the Code Interpreter SDKs |
| **Interactive Terminals** | `/pty` | Full PTY sessions over WebSocket with single-writer / multi-viewer sharing |
| **Files & Directories** | `/files`, `/directories`, `/files/watch`, `/v1/filesystem/{uid}/{gid}/*` | Upload, download, search, permissions, atomic staged replacement, change streams, and optional Linux UID/GID-scoped file execution |
| **Isolated Sessions** | `/v1/isolated/*` | Per-session `bubblewrap` mount/user namespaces with explicit write allowlists |
| **Metrics & Proxy** | `/metrics`, `/metrics/watch`, `/proxy/{port}` | Live sandbox CPU/memory sampling and single-port HTTP/WebSocket reverse proxying |

## Execution Design

### Command execution

Commands can be submitted either as shell strings (supporting pipelines and expansions) or direct `argv` arrays (avoiding shell parsing for untrusted arguments). Foreground executions stream real-time `stdout`, `stderr`, and terminal exit/timeout events over Server-Sent Events (SSE), while background executions run detached and retain paged output buffers for status and log polling. Persistent `/session` endpoints maintain working directory and environment state across sequential commands.

### Code execution and interactive terminals

For notebook-style agent loops, `execd` manages local Jupyter kernels (such as Python, Node.js, Java, and Go in the official [code-interpreter image](https://github.com/opensandbox-group/sandbox-images)) and translates kernel messages into OpenSandbox SSE streams.

For interactive CLIs, REPLs, and browser shells, `/pty` allocates real pseudo-terminals over WebSocket:

![execd PTY model](../../public/images/execd-pty.svg)

Each PTY session enforces a **one-holder, many-viewers** model: one interactive client owns keyboard input while read-only viewers replay recent terminal history and follow live output (browsers authenticate handshakes via a bearer WebSocket subprotocol when custom headers cannot be set).

### Filesystem operations

The filesystem API provides streaming uploads and downloads, glob search, batch renames, and permission management. Writes stage to a temporary sibling file and atomically rename into place whenever directory permissions allow (falling back to in-place writes otherwise) so interrupted uploads do not corrupt existing files. On Linux, trusted backends can also execute file operations under an explicit `/v1/filesystem/{uid}/{gid}` worker identity when sharing a sandbox across distinct local users.

Directory listing is not a snapshot: an entry removed while the directory is listed, a subdirectory below `path` included, is left out instead of failing the listing, and a subdirectory replaced by a file before it is read is listed without contents. Any other error reading an entry or a subdirectory still fails it.

On Linux, `GET /files/watch` streams the changes under a directory. It sits on `pkg/watch`, which uses inotify directly so that renames can be paired by cookie and new subdirectories watched before their events are reported. Inotify watches come from a kernel budget the workload shares, so every stream is bounded, and execd caps the streams and the directories watched across all of them. A stream ends when execd shuts down or when `POST /internal/init` changes the sandbox's allocation or access token, so it never outlives the authorization it was opened under. Under `/v1/filesystem/{uid}/{gid}/files/watch` the watch runs in a worker with the caller's credentials, so it only sees directories that identity can read. The worker cannot see the limits shared across streams, so execd holds the stream's slot and reserves the worker's whole directory limit for as long as it runs.

## Init Supervision and Pre-Warmed Allocation Binding

When `execd` runs as PID 1 (or subreaper in microVMs), it supervises the workload entrypoint, reaps orphaned child processes, forwards termination signals, and propagates the entrypoint's true exit code so `Terminated` vs. `Failed` sandbox states remain accurate.

To support pre-warmed pools safely, `execd` separates process startup from sandbox identity binding:

![execd allocation binding flow](../../public/images/execd-binding-flow.svg)

While a warm pod sits idle in a pool, `execd` rejects business endpoints with `503`. At allocation time, the platform delivers the sandbox ID, access token, environment variables, and [Lifecycle Hooks](/guides/lifecycle-hooks) atomically before opening `/ready` and serving client traffic — ensuring zero state or credential bleed across allocations.

## Layered In-Sandbox Security

Inside the outer container or microVM boundary, `execd` supports defense-in-depth process controls:

![execd security layers](../../public/images/execd-security-layers.svg)

- **Hardening floor & Process QoS**: An optional native launcher drops Linux capabilities, sets `no_new_privs`, installs a seccomp syscall denylist, restricts filesystem writes via Landlock, and applies best-effort CPU/OOM scheduling preferences (see [In-Sandbox Privilege Reduction](/guides/privilege-reduction)).
- **Isolated sessions**: Per-session `bubblewrap` namespaces (`bwrap`) isolate untrusted sub-tasks to an explicit read/write path allowlist (see [Isolation Sessions](/guides/isolation-sessions)).
- **Optional eBPF auditing**: An `execd-ebpf` build variant traces cgroup-scoped process executions, network connections, and privilege transitions. The server cannot select this variant yet; see the [known issue](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/execd/README.md#known-issue--todo-execd-ebpf-selection-is-not-wired-end-to-end).

Each layer reports its active, degraded, or unsupported status so callers can verify effective enforcement at runtime.

## Observability

A single background sampler collects sandbox CPU and memory utilization for `GET /metrics`, the `/metrics/watch` SSE stream, and optional OpenTelemetry export attributed to the active sandbox ID. Callers can also pass `X-Request-Id` on command execution to propagate `SANDBOX_REQUEST_ID` into child processes for end-to-end audit correlation. For exported OTLP metrics and configuration, see [Telemetry — Execd](/guides/telemetry#execd).

## Related

- [OpenAPI Specs](/api/) — Public `specs/execd-api.yaml` contract
- [Isolation Sessions](/guides/isolation-sessions) and [In-Sandbox Privilege Reduction](/guides/privilege-reduction) — Configuring in-sandbox isolation
- [Single-Host Network (Docker)](/architecture/network/single-host-network) — How Docker uses `/proxy/{port}` to multiplex sandbox ports
