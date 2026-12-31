---
title: SDKs
description: Choose an OpenSandbox SDK and compare lifecycle, execution, Client Pool, tracing, and diagnostics support across languages.
---

# Sandbox SDKs

OpenSandbox provides official SDKs across five languages for sandbox lifecycle management, streaming command execution, file operations, egress policy control, and Credential Vault integration.

## Installation

| Language | Package | Install Command |
| --- | --- | --- |
| [Python](/sdks/python) *(async & sync)* | `opensandbox` | `pip install opensandbox` |
| [JavaScript / TypeScript](/sdks/javascript) | `@alibaba-group/opensandbox` | `npm install @alibaba-group/opensandbox` |
| [Kotlin / Java](/sdks/kotlin) | `com.alibaba.opensandbox:sandbox` | Gradle / Maven ([instructions](/sdks/kotlin#installation)) |
| [Go](/sdks/go) | `github.com/alibaba/OpenSandbox/sdks/sandbox/go` | `go get github.com/alibaba/OpenSandbox/sdks/sandbox/go` |
| [C# / .NET](/sdks/csharp) | `Alibaba.OpenSandbox` | `dotnet add package Alibaba.OpenSandbox` |

*(Code Interpreter extensions are built on top of these SDKs — see the [Code Interpreter example](/examples/code-interpreter).)*

## Capability coverage

Runtime availability also depends on the configured server backend (Docker, Kubernetes containers, or Fast Sandbox microVMs) and the `execd` version inside the sandbox.

| Capability | Python | JavaScript / TS | Kotlin / Java | Go | C# / .NET |
| --- | --- | --- | --- | --- | --- |
| Lifecycle (`create`, `connect`, `renew`, `pause`/`resume`, `kill`) | Yes | Yes | Yes | Yes | Yes |
| Snapshots (`full` & `rootfsOnly`) and Fast Sandbox templates | Yes | Yes | Yes | Yes | Yes |
| Resource requests, volumes, and [Lifecycle Hooks](/guides/lifecycle-hooks) | Yes | Yes | Yes | Yes | Yes |
| [Auto-Pause (`idlePolicy`)](/guides/auto-pause-wake) & [Renew-on-Access (`renewalPolicy`)](/guides/renew-on-access) | Yes | Yes | Yes | Yes | Yes |
| Commands (foreground SSE, `argv`, background logs, Bash sessions) | Yes | Yes | Yes | Yes | Yes |
| Filesystem (upload, download, `Range`, search, [watch](/guides/filesystem-watch), UID/GID identity) | Yes | Yes | Yes | Yes | Yes |
| [Isolation Sessions](/guides/isolation-sessions) | Yes | Yes | Yes | Yes | Yes |
| Runtime egress policy & [Credential Vault](/guides/credential-vault) | Yes | Yes | Yes | Yes | Yes |
| [Client Pool](/guides/client-pool) (in-memory & Redis) | Yes | Yes | Yes | Yes | No |
| [Pool warmup tracing](/sdks/observability#pool-warmup-tracing) | Yes | Yes *(basic attributes)* | Yes | No | No |
| [Diagnostics (`context`, `logs`, `events`)](#diagnostics) | Yes | Yes | Yes | Yes | Yes |
| [Create-latency telemetry](/sdks/observability#creation-metrics) | Yes | Yes | Yes | Yes | Yes |

### Cross-Language Ergonomic Notes

- **Timeout units**: Python uses `datetime.timedelta` and JVM uses `java.time.Duration`; JavaScript and C# command/sandbox timeouts use **seconds**, whereas Go `RunCommandRequest.Timeout` uses **milliseconds** (while `SandboxCreateOptions.TimeoutSeconds` uses seconds).
- **Lifecycle vs. local client cleanup**: `close()`, `DisposeAsync()`, and `with` / `try-with-resources` blocks release **local HTTP connections only** — they do not terminate the remote sandbox. Call `kill()` (or Python's `destroy()` helper, which runs `kill()` + `close()`) when finished.
- **Default TTL**: Image and snapshot creations default to a **10-minute TTL**. Disable automatic expiration with Python `timeout=None`, JavaScript `timeoutSeconds: null`, Kotlin/Java `.timeout(null)`, or Go/C# `ManualCleanup: true`. Template-backed creations always require an explicit TTL.
- **Go low-level controls**: In Go, background command polling (`GetCommandStatus`, `GetCommandLogs`, `InterruptCommand`) and live metric streaming (`WatchMetrics`) live on `ExecdClient`, and `ConnectSandbox` / `ResumeSandbox` run health checks when passed `ReadyOptions{}`.

## Diagnostics

All five SDKs expose control-plane diagnostic methods on both `Sandbox` and `SandboxManager`. Use `SandboxManager` when a sandbox fails during startup before `execd` is reachable:

| Language | Routing Context | Runtime Logs & Events |
| --- | --- | --- |
| **Python** | `get_diagnostic_context` | `get_diagnostic_logs` / `get_diagnostic_events` |
| **JavaScript / TS** | `getDiagnosticContext` | `getDiagnosticLogs` / `getDiagnosticEvents` |
| **Kotlin / Java** | `getDiagnosticContext` | `getDiagnosticLogs` / `getDiagnosticEvents` |
| **Go** | `GetDiagnosticContext` | `GetDiagnosticLogs` / `GetDiagnosticEvents` |
| **C#** | `GetDiagnosticContextAsync` | `GetDiagnosticLogsAsync` / `GetDiagnosticEventsAsync` |

`context` returns backend type, provider identifiers, and current state; `logs` and `events` accept a backend scope (such as `container` or `runtime`). See the [Diagnostic API specification](/api/#diagnostics) and [`osb diagnostics`](/cli/#collect-diagnostics) for CLI usage.

## Companion Tools

- **[Client Pool](/guides/client-pool)** — Maintain pre-warmed client-side sandbox buffers with in-memory or Redis coordination.
- **[SDK Observability](/sdks/observability)** — OpenTelemetry warmup spans and sandbox creation latency metrics.
- **[CLI (`osb`)](/cli/)** — Terminal commands for sandboxes, interactive shells, files, egress, and diagnostic bundles.
- **[MCP Server](/sdks/mcp)** — Expose sandbox creation, command execution, and file tools to Claude Code, Cursor, and MCP agents.
