---
title: Go SDK
description: Go client library for OpenSandbox covering sandbox lifecycle, streaming commands, file transfers, egress policies, Credential Vault, and Client Pool.
---

# Go SDK

The `opensandbox` Go package (`go 1.20+`) provides high-level `Sandbox` and `SandboxManager` wrappers alongside low-level `LifecycleClient`, `ExecdClient`, and `EgressClient` protocol clients.

## Installation

```bash
go get github.com/alibaba/OpenSandbox/sdks/sandbox/go
```

## Quick Start

```go
package main

import (
    "context"
    "errors"
    "fmt"
    "log"

    opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
)

func run() error {
    ctx := context.Background()
    ttl := 600
    config := opensandbox.ConnectionConfig{
        Domain:   "localhost:8080",
        Protocol: "http",
        APIKey:   "your-api-key", // or set OPEN_SANDBOX_API_KEY
    }

    sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
        Image:          "python:3.12",
        TimeoutSeconds: &ttl,
    })
    if err != nil {
        return err
    }
    defer sandbox.Close()
    defer sandbox.Kill(context.Background())

    result, err := sandbox.RunCommand(ctx, "echo 'Hello Sandbox!'", nil)
    if err != nil {
        return err
    }
    fmt.Println(result.Text())
    return nil
}

func main() {
    if err := run(); err != nil {
        var apiErr *opensandbox.APIError
        if errors.As(err, &apiErr) {
            log.Fatalf("HTTP %d [%s]: %s", apiErr.StatusCode, apiErr.Response.Code, apiErr.Response.Message)
        }
        log.Fatal(err)
    }
}
```

::: info Cleanup
`sandbox.Close()` releases local client state without terminating the remote sandbox; always pair it with `sandbox.Kill(ctx)` when discarding a sandbox.
:::

## Core Operations

### Lifecycle, Pause/Resume & Endpoints

Pass `opensandbox.ReadyOptions{}` to `ConnectSandbox` and `ResumeSandbox` whenever you want built-in readiness verification (omitting it resolves the endpoint without probing health). To create a non-expiring sandbox, set `ManualCleanup: true` in `SandboxCreateOptions`.

```go
// 1. Renew TTL (expiresAt = now + duration) and inspect status
_, err := sandbox.Renew(ctx, 30*time.Minute)
info, err := sandbox.GetInfo(ctx)

// 2. Resolve an application port endpoint (always forward endpoint.Headers)
endpoint, err := sandbox.GetEndpoint(ctx, 8080)

// 3. Pause and resume (see /guides/pause-resume for supported runtimes)
if err := sandbox.Pause(ctx); err != nil {
    return err
}
for {
    cur, err := sandbox.GetInfo(ctx)
    if err != nil || cur.Status.State == "Paused" {
        break
    }
    time.Sleep(time.Second)
}
resumed, err := opensandbox.ResumeSandbox(ctx, config, sandbox.ID(), opensandbox.ReadyOptions{})
if err != nil {
    return err
}
defer resumed.Close()

// 4. Attach to an existing running sandbox by ID
attached, err := opensandbox.ConnectSandbox(ctx, config, sandbox.ID(), opensandbox.ReadyOptions{})
```

### Command Execution, Sessions & Streaming

::: warning Command Timeout Unit
`RunCommandRequest.Timeout` and `RunInSessionRequest.Timeout` are specified in **milliseconds** (whereas `SandboxCreateOptions.TimeoutSeconds` is in seconds).
:::

```go
// 1. Real-time streaming callbacks
result, err := sandbox.RunCommand(ctx, "for i in 1 2 3; do echo step-$i; sleep 0.2; done", &opensandbox.ExecutionHandlers{
    OnStdout: func(msg opensandbox.OutputMessage) error {
        fmt.Print(msg.Text)
        return nil
    },
})

// 2. Direct argv execution (bypasses shell parsing for untrusted arguments)
_, err = sandbox.RunCommandWithOpts(ctx, opensandbox.RunCommandRequest{
    Argv:    []string{"printf", "%s\n", "$HOME", "hello world"},
    Timeout: 30_000,
}, nil)

// 3. Persistent environment variables & stateful Bash sessions
_ = sandbox.SetEnv(ctx, "APP_ENV", "staging")
session, err := sandbox.CreateSession(ctx)
if err != nil {
    return err
}
defer sandbox.DeleteSession(context.Background(), session.ID)

_, _ = sandbox.RunInSession(ctx, session.ID, opensandbox.RunInSessionRequest{
    Command: "cd /tmp && export STEP=1",
    Timeout: 30_000,
}, nil)
res, err := sandbox.RunInSession(ctx, session.ID, opensandbox.RunInSessionRequest{
    Command: `echo "$APP_ENV:$STEP $(pwd)"`,
    Timeout: 30_000,
}, nil)

// 4. Start a background command once and capture its command ID.
bg, err := sandbox.RunCommandWithOpts(ctx, opensandbox.RunCommandRequest{
    Command:    "go test ./...",
    Background: true,
    Timeout:    300_000,
}, nil)
if err != nil {
    return err
}
commandID := bg.ID
```

#### Resume a background command log

Before disconnecting, save both `sandbox.ID()` and `commandID`. Keep the sandbox alive and pass the saved sandbox ID to `ConnectSandbox` when reconnecting. Reuse the saved command ID and supply `logPath`, the path to the same private log file for that sandbox and command.

This example requires an execd server that returns the `EXECD-COMMANDS-TAIL-CURSOR` header. Without it, the Go SDK leaves `page.Cursor` at zero and the cursor check rejects nonempty log pages. For a direct endpoint with the default routing, create an `ExecdClient` as shown below.

```go
ep, err := sandbox.GetEndpoint(ctx, opensandbox.DefaultExecdPort)
if err != nil {
    return err
}
client := opensandbox.NewExecdClient(config.GetProtocol()+"://"+ep.Endpoint, "", opensandbox.WithHeaders(ep.Headers))
waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
defer cancel()
status, err := resumeLog(waitCtx, client, commandID, logPath)
if err != nil {
    return err
}
if status.Error != "" || status.ExitCode == nil {
    return fmt.Errorf("command %s failed or has no exit code: %s", commandID, status.Error)
}
fmt.Println("exit code", *status.ExitCode)
```

Use a private, append-only file per sandbox and command pair, with one writer. Its length is the next byte cursor. Write the raw bytes unchanged so the local byte offset stays aligned with the remote log. If another consumer processes the log, persist its acknowledged offset separately so it can replay unacknowledged bytes.

```go
func resumeLog(ctx context.Context, client *opensandbox.ExecdClient, id, path string) (*opensandbox.CommandStatusResponse, error) {
    f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
    if err != nil {
        return nil, err
    }
    defer f.Close()
    info, err := f.Stat()
    if err != nil {
        return nil, err
    }
    cursor := info.Size()
    for {
        status, err := client.GetCommandStatus(ctx, id)
        if err != nil {
            return nil, fmt.Errorf("command %s status unavailable: %w", id, err)
        }
        for {
            page, err := client.GetCommandLogs(ctx, id, &cursor)
            if err != nil {
                return nil, fmt.Errorf("command %s log unavailable at byte %d: %w", id, cursor, err)
            }
            if page.Cursor < cursor || page.Cursor-cursor != int64(len(page.Output)) {
                return nil, fmt.Errorf("inconsistent log cursor %d at byte %d", page.Cursor, cursor)
            }
            if page.Output == "" {
                break
            }
            if _, err := f.WriteString(page.Output); err != nil {
                return nil, err
            }
            if err := f.Sync(); err != nil {
                return nil, err
            }
            cursor = page.Cursor
        }
        if !status.Running {
            return status, nil
        }
        select {
        case <-ctx.Done():
            return nil, ctx.Err()
        case <-time.After(500 * time.Millisecond):
        }
    }
}
```

The loop drains pages until it reads an empty page at the saved cursor after observing a terminal status. This assumes no writer continues after the command exits. A 404 from either request means the command or its history is unavailable. Use `errors.As` with `*opensandbox.APIError` to inspect `StatusCode`. After a storage error, verify the saved prefix before resuming.

A local deadline stops polling. The remote command retains its own timeout. Only call `client.InterruptCommand(ctx, commandID)` to request cancellation explicitly. If its response is lost, query status with a fresh context. The final status alone cannot tell you whether the interrupt took effect.

Set `CancelOnDisconnect: true` on `RunCommandRequest` to cancel a foreground command when the HTTP/SSE client disconnects (background commands stay detached). Only foreground `/command` and `/code` executions honor the flag; `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open). Canceling `ctx` alone only closes the local SSE stream; the remote execution keeps running unless `CancelOnDisconnect` is set.

`CodeInterpreter.Execute` and `ExecuteInContext` do not take request options. To cancel a foreground code run on disconnect, call `ExecuteCode` on the embedded sandbox with `RunCodeRequest{..., CancelOnDisconnect: true}`.

For mount- and user-namespace isolation inside a sandbox, see [Isolation Sessions](/guides/isolation-sessions).

### File Operations

```go
// Upload from io.Reader, download stream, list, and delete
err := sandbox.UploadFile(ctx, strings.NewReader("Hello World"), opensandbox.UploadFileOptions{
    Metadata: opensandbox.FileMetadata{Path: "/tmp/demo.txt", Mode: 644},
})

body, err := sandbox.DownloadFile(ctx, "/tmp/demo.txt", "") // optional Range header e.g. "bytes=0-1023"
if err != nil {
    return err
}
defer body.Close()
_, _ = io.Copy(os.Stdout, body)

entries, err := sandbox.ListDirectory(ctx, "/tmp")
_ = sandbox.DeleteFiles(ctx, []string{"/tmp/demo.txt"})

// Run file operations as a specific Linux UID/GID
userFiles, err := sandbox.FilesWithIdentity(1001, 1001)

// Watch a directory. Events start with init; after an overflow, rescan.
// The watch is not resumed once it ends: nil means the directory was removed
// or moved, ErrWatchInterrupted means the stream was cut off.
err = sandbox.WatchFiles(ctx, "/workspace", opensandbox.WatchOptions{Recursive: true},
    func(event opensandbox.FilesystemEvent) error {
        fmt.Println(event.Type, event.Path, event.NewPath)
        return nil
    })
if errors.Is(err, opensandbox.ErrWatchInterrupted) {
    // rescan and watch again
}

// Watch as a specific Linux UID/GID through the optional WatchFilesystem capability
if watcher, ok := userFiles.(opensandbox.WatchFilesystem); ok {
    err = watcher.WatchFiles(ctx, "/home/app", opensandbox.WatchOptions{},
        func(event opensandbox.FilesystemEvent) error { return nil })
}
```

*(Use `sandbox.DownloadFileResponse(ctx, path, rangeHeader)` when you need HTTP status, `IsPartial()`, and `ContentRange` metadata alongside `Body`.)*

### Administration & Metrics (`SandboxManager`)

```go
// Live CPU & memory usage (use execClient.WatchMetrics for SSE streaming)
metrics, err := sandbox.GetMetrics(ctx)

// Control-plane listing & diagnostics without connecting to execd
manager := opensandbox.NewSandboxManager(config)
listed, err := manager.ListSandboxInfos(ctx, opensandbox.ListOptions{
    States:   []opensandbox.SandboxState{opensandbox.StateRunning},
    Page:     1,
    PageSize: 20,
})
```

## Advanced Workflows

### Snapshots, Templates & Metadata

| Task | Method | Guide |
| --- | --- | --- |
| Create snapshot (`SnapshotModeFull` or `SnapshotModeRootfsOnly`) | `sandbox.CreateSnapshot(ctx, CreateSnapshotRequest{...})` | [Pause & Resume](/guides/pause-resume), [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) |
| Inspect / list / delete snapshots | `manager.GetSnapshot`, `ListSnapshots`, `DeleteSnapshot` | — |
| Restore from snapshot | `CreateSandbox(ctx, config, SandboxCreateOptions{SnapshotID: id})` | — |
| Build & manage Fast Sandbox templates | `manager.CreateTemplate`, `GetTemplate`, `ListTemplates`, `DeleteTemplate` | [OCI Templates](/guides/oci-templates) |
| Create from `Succeeded` template | `CreateSandboxFromTemplate(ctx, config, tplID, SandboxFromTemplateOptions{...})` | — |
| Update or delete metadata (`nil` deletes) | `sandbox.PatchMetadata(ctx, MetadataPatch{"team": &val, "old": nil})` | [Configuration](/getting-started/configuration#updating-kubernetes-pod-labels-from-metadata) |

```go
// 1. Create a snapshot, wait for Ready, and restore
snap, err := sandbox.CreateSnapshot(ctx, opensandbox.CreateSnapshotRequest{
    Name: "workspace-v1",
    Mode: opensandbox.SnapshotModeRootfsOnly,
})
for snap.Status.State != opensandbox.SnapshotStateReady && snap.Status.State != opensandbox.SnapshotStateFailed {
    time.Sleep(2 * time.Second)
    snap, _ = manager.GetSnapshot(ctx, snap.ID)
}
restored, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{SnapshotID: snap.ID})

// 2. Or boot from a published Fast Sandbox template (TimeoutSeconds is required)
templated, err := opensandbox.CreateSandboxFromTemplate(ctx, config, "tpl-go-agent",
    opensandbox.SandboxFromTemplateOptions{TimeoutSeconds: 1800})
```

### Lifecycle Hooks, Idle & Renewal Policies

Configure startup/periodic commands ([Lifecycle Hooks](/guides/lifecycle-hooks), Kubernetes containers) and traffic-driven TTL extension ([Renew-on-Access](/guides/renew-on-access), Docker and Kubernetes containers) via `SandboxLifecycle` on `CreateSandbox`, or configure idle auto-pause ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake), Fast Sandbox only) via `IdlePolicy` on `CreateSandboxFromTemplate`:

```go
hookTimeout := 120
idleTimeout := 300
wakeOnAccess := true

// Kubernetes container sandbox: pre-start/periodic hooks + renew-on-access
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
    Image: "ubuntu:24.04",
    Lifecycle: &opensandbox.SandboxLifecycle{
        PreStart: &opensandbox.LifecycleHook{
            Command:        []string{"sh", "-c", "echo init > /tmp/ready"},
            TimeoutSeconds: &hookTimeout,
        },
        Periodic: []opensandbox.PeriodicLifecycleHook{
            {Name: "heartbeat", Schedule: "@every 5m", Command: []string{"date"}},
        },
        RenewalPolicy: &opensandbox.RenewalPolicy{ExtendSeconds: 3600},
    },
})

// Fast Sandbox template: auto-pause & wake-on-access
fsb, err := opensandbox.CreateSandboxFromTemplate(ctx, config, "tpl-go-agent", opensandbox.SandboxFromTemplateOptions{
    TimeoutSeconds: 14400,
    IdlePolicy: &opensandbox.IdlePolicy{
        IdleTimeoutSeconds: &idleTimeout,
        OnIdle:             opensandbox.OnIdlePause,
        WakeOnAccess:       &wakeOnAccess,
    },
})
```

For a sandbox with lifecycle hooks, call `status, err := sandbox.GetLifecycleStatus(ctx)` to [check hook status](/guides/lifecycle-hooks#check-hook-status). After checking `err`, compare `status.Startup.State` with `opensandbox.LifecycleStartupSucceeded` to see whether startup completed successfully. The default readiness check can pass while `preStart` is still running.

When `ConnectionConfig.Retry` (or `WithRetry`) is enabled, requests to auto-paused sandboxes automatically retry `503` responses carrying `OpenSandbox-Wake: expired` + `Retry-After` (default 5 attempts / 60s across HTTP and SSE stream startups), returning `*SandboxWakeTimeoutError` if the wake budget expires.

### Network Policy & Credential Vault

Enforce outbound FQDN/CIDR rules ([Sandbox Network Security](/guides/network-security)) and inject secrets at the egress proxy without exposing tokens inside the sandbox ([Credential Vault](/guides/credential-vault)). Use the sandbox-level methods (`CreateCredentialVault`, `PatchEgressRules`, etc.) so both container sidecars and template-backed sandboxes route transparently:

```go
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
    Image: "golang:1.22",
    NetworkPolicy: &opensandbox.NetworkPolicy{
        DefaultAction: "deny",
        Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "api.example.com"}},
    },
    CredentialProxy: &opensandbox.CredentialProxyConfig{Enabled: true},
})

_, err = sandbox.CreateCredentialVault(ctx, opensandbox.CredentialVaultCreateRequest{
    Credentials: []opensandbox.Credential{
        {Name: "api-token", Source: opensandbox.InlineCredentialSource{Type: opensandbox.CredentialSourceInline, Value: "<secret-token>"}},
    },
    Bindings: []opensandbox.CredentialBinding{
        {
            Name: "api-token",
            Match: opensandbox.CredentialMatch{
                Schemes: []opensandbox.CredentialScheme{opensandbox.CredentialSchemeHTTPS},
                Hosts:   []string{"api.example.com"},
                Paths:   []string{"/v1/*"},
            },
            Auth: opensandbox.CredentialAuth{Type: opensandbox.CredentialAuthAPIKey, Name: "x-api-key", Credential: "api-token"},
        },
    },
})

// Merge updated egress rules at runtime
_, err = sandbox.PatchEgressRules(ctx, []opensandbox.NetworkRule{{Action: "allow", Target: "proxy.golang.org"}})
```

### Client Pool & Observability

Use `NewSandboxPoolBuilder` with an in-memory store or `github.com/alibaba/OpenSandbox/sdks/sandbox/go/poolredis` — see [Client Pool](/guides/client-pool) and [SDK Observability](/sdks/observability).

## Configuration, Retries & Low-Level Clients

### `ConnectionConfig` & Retries

```go
config := opensandbox.ConnectionConfig{
    Domain:         "localhost:8080",   // fallback: OPEN_SANDBOX_DOMAIN
    Protocol:       "http",             // "http" or "https"
    APIKey:         "your-api-key",     // fallback: OPEN_SANDBOX_API_KEY
    DisableMetrics: false,              // fallback: OPENSANDBOX_DISABLE_METRICS=1
    Retry: &opensandbox.RetryConfig{
        MaxRetries:     3,
        InitialBackoff: 500 * time.Millisecond,
    },
}
```

- **Retry semantics**: When `Retry` is configured, idempotent methods (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`) retry `429`, `502`, `503`, and `504` automatically; `POST`/`PATCH` retry only pre-send dial/TLS failures unless `RetryableStatusCodesNonIdempotent` is explicitly set.

### Redirects and TLS Hardening

SDK-created HTTP clients enforce NIST 2030 minimum certificate key lengths by default (override via `TransportConfig.AllowWeakServerCertKeyLengths`) and strip OpenSandbox authentication headers automatically on cross-origin redirects (including file transfers and SSE streams).

Redirects that would change a non-`GET`/`HEAD` method to `GET` are rejected. Because Go's `net/http` rewrites every non-`GET`/`HEAD` method to `GET` after `301`/`302`/`303`, those redirects are refused for writes in both same-origin and cross-origin cases; `307`/`308` preserve the method and body when the body is replayable.

### Low-Level Protocol Clients

When you need direct protocol access without the high-level `Sandbox` wrapper:

- **`NewLifecycleClient(baseURL, apiKey, opts...)`** — Raw `/v1/sandboxes`, `/v1/templates`, `/v1/snapshots`, signed endpoints (`GetSignedEndpoint`), and control-plane network policy RPCs.
- **`NewExecdClient(baseURL, accessToken, opts...)`** — Raw SSE `StreamEvent` callbacks (`RunCommand`, `ExecuteCode`, `WatchMetrics`), background command status/log polling, and file/directory RPCs.
- **`NewEgressClient(baseURL, authToken, opts...)`** — Direct sidecar `/policy` and `/credential-vault` RPCs for container-backed sandboxes.
