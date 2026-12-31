---
title: C# SDK
description: Create and manage OpenSandbox environments, run streaming commands, transfer files, and configure policies in C# and .NET.
---

# C# / .NET SDK

The `Alibaba.OpenSandbox` NuGet package targets `.NET Standard 2.0/2.1` and `.NET 6.0` through `.NET 10.0`, providing asynchronous (`async`/`await` + `IAsyncDisposable`) APIs for sandbox lifecycle, command execution, files, egress policies, and Credential Vault.

## Installation

::: code-group

```bash [.NET CLI]
dotnet add package Alibaba.OpenSandbox
```

```powershell [Package Manager]
Install-Package Alibaba.OpenSandbox
```

:::

## Quick Start

```csharp
using OpenSandbox;
using OpenSandbox.Config;
using OpenSandbox.Core;

var config = new ConnectionConfig(new ConnectionConfigOptions
{
    Domain = "localhost:8080",
    ApiKey = "your-api-key", // or set OPEN_SANDBOX_API_KEY
});

try
{
    await using var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
    {
        ConnectionConfig = config,
        Image = "ubuntu:24.04",
        TimeoutSeconds = 600,
    });

    try
    {
        var execution = await sandbox.Commands.RunAsync("echo 'Hello Sandbox!'");
        Console.WriteLine(execution.Logs.Stdout.FirstOrDefault()?.Text);
    }
    finally
    {
        await sandbox.KillAsync();
    }
}
catch (SandboxException ex)
{
    Console.Error.WriteLine($"Sandbox Error [{ex.Error.Code}]: {ex.Error.Message} (requestId={ex.RequestId})");
}
```

::: info `await using` vs. `KillAsync()`
Disposing `Sandbox` (`await using` / `DisposeAsync()`) releases local `HttpClient` resources only; call `await sandbox.KillAsync()` to terminate the remote sandbox.
:::

## Core Operations

### Lifecycle, Pause/Resume & Endpoints

Set `ManualCleanup = true` in `SandboxCreateOptions` to create a non-expiring sandbox (`TimeoutSeconds = null` uses the default 10-minute TTL).

```csharp
using OpenSandbox.Models;

// 1. Renew TTL (expiresAt = now + seconds) and inspect status
await sandbox.RenewAsync(30 * 60);
var info = await sandbox.GetInfoAsync();
Console.WriteLine($"{info.Status.State}, expires: {info.ExpiresAt}");

// 2. Resolve an application port endpoint (always forward endpoint.Headers)
var endpoint = await sandbox.GetEndpointAsync(8080); // host:port(/path) without scheme
var url = await sandbox.GetEndpointUrlAsync(8080);   // ready-to-use http(s):// URL

// 3. Pause and resume (see /guides/pause-resume for supported runtimes)
await sandbox.PauseAsync();
while ((await sandbox.GetInfoAsync()).Status.State != SandboxStates.Paused)
{
    await Task.Delay(1000);
}
await using var resumed = await sandbox.ResumeAsync();

// 4. Attach to an existing running sandbox by ID
await using var attached = await Sandbox.ConnectAsync(new SandboxConnectOptions
{
    SandboxId = sandbox.Id,
    ConnectionConfig = config,
});
```

To wait for an application port during creation, pass a `HealthCheck` delegate on `SandboxCreateOptions`.

### Command Execution, Sessions & Streaming

```csharp
using OpenSandbox.Models;

// 1. Real-time streaming callbacks
var handlers = new ExecutionHandlers
{
    OnStdout = msg => { Console.Write(msg.Text); return Task.CompletedTask; },
    OnStderr = msg => { Console.Error.Write(msg.Text); return Task.CompletedTask; },
    OnExecutionComplete = c => { Console.WriteLine($"Done in {c.ExecutionTimeMs}ms"); return Task.CompletedTask; },
};
await sandbox.Commands.RunAsync("for i in 1 2 3; do echo step-$i; sleep 0.2; done", handlers: handlers);

// 2. Direct argv execution (bypasses shell parsing for untrusted arguments)
await sandbox.Commands.RunAsync(new[] { "printf", "%s\n", "$HOME", "hello world" });

// 3. Persistent environment variables & stateful Bash sessions
await sandbox.Commands.SetEnvAsync("APP_ENV", "staging");
var sessionId = await sandbox.Commands.CreateSessionAsync(new CreateSessionOptions { WorkingDirectory = "/tmp" });
try
{
    await sandbox.Commands.RunInSessionAsync(sessionId, "export STEP=1");
    var res = await sandbox.Commands.RunInSessionAsync(sessionId, "echo \"$APP_ENV:$STEP $(pwd)\"");
    foreach (var m in res.Logs.Stdout) Console.Write(m.Text);
}
finally
{
    await sandbox.Commands.DeleteSessionAsync(sessionId);
}

// 4. Background commands with paged cursor log polling
var bg = await sandbox.Commands.RunAsync(
    "dotnet test",
    options: new RunCommandOptions { Background = true, TimeoutSeconds = 300 });

long cursor = 0;
while (true)
{
    var status = await sandbox.Commands.GetCommandStatusAsync(bg.Id!);
    while (true)
    {
        var page = await sandbox.Commands.GetBackgroundCommandLogsAsync(bg.Id!, cursor);
        var next = page.Cursor ?? cursor;
        if (page.Content.Length == 0 || next == cursor) break;
        Console.Write(page.Content);
        cursor = next;
    }
    if (status.Running == false) break;
    await Task.Delay(500);
}
```

Set `CancelOnDisconnect = true` on `RunCommandOptions` (or code-interpreter `RunCodeOptions`) to cancel a foreground execution when the HTTP/SSE client disconnects (background commands stay detached). Only foreground `/command` and `/code` executions honor the flag; `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

For mount- and user-namespace isolation inside a sandbox, see [Isolation Sessions](/guides/isolation-sessions).

### File Operations

```csharp
using OpenSandbox.Models;

await sandbox.Files.CreateDirectoriesAsync(new[] { new CreateDirectoryEntry { Path = "/tmp/demo", Mode = 755 } });
await sandbox.Files.WriteFilesAsync(new[]
{
    new WriteEntry { Path = "/tmp/demo/hello.txt", Data = "Hello World", Mode = 644 }
});

Console.WriteLine(await sandbox.Files.ReadFileAsync("/tmp/demo/hello.txt"));
var entries = await sandbox.Files.ListDirectoryAsync("/tmp/demo", depth: 1);
var matches = await sandbox.Files.SearchAsync(new SearchEntry { Path = "/tmp/demo", Pattern = "*.txt" });
await sandbox.Files.DeleteDirectoriesAsync(new[] { "/tmp/demo" });

// Run file operations as a specific Linux UID/GID
var userFiles = sandbox.FilesWithIdentity(1001, 1001);
```

*(For binary transfers, pass `byte[]` or `Stream` to `WriteEntry.Data` and download with `ReadBytesAsync`, `ReadBytesStreamAsync`, or `ReadBytesDetailedAsync`.)*

To follow changes under a directory, `WatchAsync` yields each event, starting with `init` once the watch is live. The loop ends when the directory itself is removed or moved away, and throws a `SandboxException` when execd reports an error or the stream breaks. Cancelling the token or leaving the loop closes the stream. A watch is never resumed, so after it ends, rescan and watch again.

```csharp
await foreach (var ev in sandbox.Files.WatchAsync(
    "/workspace", new WatchOptions { Recursive = true }, cancellationToken))
{
    Console.WriteLine($"{ev.Type} {ev.Path}");
}
```

### Administration & Metrics (`SandboxManager`)

```csharp
// Live CPU & memory usage from execd
var metrics = await sandbox.Metrics.GetMetricsAsync();

// Control-plane listing & diagnostics without connecting to execd
await using var manager = SandboxManager.Create(new SandboxManagerOptions { ConnectionConfig = config });
var list = await manager.ListSandboxInfosAsync(new SandboxFilter
{
    States = new[] { SandboxStates.Running },
    Page = 1,
    PageSize = 20,
});
```

## Advanced Workflows

### Snapshots, Templates & Metadata

| Task | Method | Guide |
| --- | --- | --- |
| Create snapshot (`Full` or `RootfsOnly`) | `sandbox.CreateSnapshotAsync(name)` / `CreateSnapshotWithModeAsync(name, mode)` | [Pause & Resume](/guides/pause-resume), [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) |
| Inspect / list / delete snapshots | `manager.GetSnapshotAsync`, `ListSnapshotsAsync`, `DeleteSnapshotAsync` | — |
| Restore from snapshot | `Sandbox.CreateAsync(new SandboxCreateOptions { SnapshotId = id, ... })` | — |
| Build & manage Fast Sandbox templates | `manager.CreateTemplateAsync`, `GetTemplateAsync`, `ListTemplatesAsync`, `DeleteTemplateAsync` | [OCI Templates](/guides/oci-templates) |
| Create from `Succeeded` template | `Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions { ... })` | — |
| Update or delete metadata (`null` deletes) | `sandbox.PatchMetadataAsync(dict)` | [Configuration](/getting-started/configuration#updating-kubernetes-pod-labels-from-metadata) |

```csharp
// 1. Create a snapshot, wait for Ready, and restore
var snap = await sandbox.CreateSnapshotWithModeAsync("workspace-v1", SnapshotModes.RootfsOnly);
while (snap.Status.State != "Ready" && snap.Status.State != "Failed")
{
    await Task.Delay(2000);
    snap = await manager.GetSnapshotAsync(snap.Id);
}
await using var restored = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    SnapshotId = snap.Id,
    ConnectionConfig = config,
});

// 2. Or boot from a published Fast Sandbox template (TimeoutSeconds is required)
await using var templated = await Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
{
    TemplateId = "tpl-dotnet-agent",
    TimeoutSeconds = 1800,
    ConnectionConfig = config,
});

// 3. Patch metadata
await sandbox.PatchMetadataAsync(new Dictionary<string, string?> { ["team"] = "ai", ["old"] = null });
```

### Lifecycle Hooks, Idle & Renewal Policies

Configure startup/periodic commands ([Lifecycle Hooks](/guides/lifecycle-hooks), Kubernetes containers) and traffic-driven TTL extension ([Renew-on-Access](/guides/renew-on-access), Docker and Kubernetes containers) via `SandboxLifecycle` on `Sandbox.CreateAsync`, or configure idle auto-pause ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake), Fast Sandbox only) via `IdlePolicy` on `Sandbox.CreateFromTemplateAsync`:

```csharp
// Kubernetes container sandbox: pre-start/periodic hooks + renew-on-access
await using var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "ubuntu:24.04",
    TimeoutSeconds = 14400,
    Lifecycle = new SandboxLifecycle
    {
        PreStart = new LifecycleHook { Command = new[] { "sh", "-c", "echo init > /tmp/ready" }, TimeoutSeconds = 120 },
        Periodic = new[] { new PeriodicLifecycleHook { Name = "heartbeat", Schedule = "@every 5m", Command = new[] { "date" } } },
        RenewalPolicy = new RenewalPolicy { ExtendSeconds = 3600 },
    },
});

// Fast Sandbox template: auto-pause & wake-on-access
await using var fsb = await Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
{
    ConnectionConfig = config,
    TemplateId = "tpl-dotnet-agent",
    TimeoutSeconds = 14400,
    IdlePolicy = new IdlePolicy { IdleTimeoutSeconds = 300, OnIdle = OnIdleAction.Pause, WakeOnAccess = true },
});
```

Non-streaming HTTP calls to auto-paused sandboxes automatically honor `503` responses marked `OpenSandbox-Wake: expired` + `Retry-After` (default 5 attempts / 60s; tunable via `WakeRetryEnabled`, `WakeMaxAttempts`, and `WakeOverallDeadlineSeconds` on `ConnectionConfigOptions`), throwing `SandboxWakeTimeoutException` if restoration exceeds the budget.

### Network Policy & Credential Vault

Enforce outbound FQDN/CIDR rules ([Sandbox Network Security](/guides/network-security)) and inject secrets at the egress proxy without exposing tokens inside the sandbox ([Credential Vault](/guides/credential-vault)):

```csharp
await using var secured = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "mcr.microsoft.com/dotnet/sdk:8.0",
    NetworkPolicy = new NetworkPolicy
    {
        DefaultAction = NetworkRuleAction.Deny,
        Egress = new List<NetworkRule> { new() { Action = NetworkRuleAction.Allow, Target = "api.example.com" } },
    },
    CredentialProxy = new CredentialProxyConfig { Enabled = true },
});

await secured.CreateCredentialVaultAsync(
    new[] { new Credential { Name = "api-token", Source = new InlineCredentialSource { Value = "<secret-token>" } } },
    new[]
    {
        new CredentialBinding
        {
            Name = "api-token",
            Match = new CredentialMatch { Schemes = new[] { "https" }, Hosts = new[] { "api.example.com" }, Paths = new[] { "/v1/*" } },
            Auth = new CredentialAuth { Type = "apiKey", Name = "x-api-key", Credential = "api-token" },
        }
    });

// Merge updated egress rules at runtime
await secured.PatchEgressRulesAsync(new[] { new NetworkRule { Action = NetworkRuleAction.Allow, Target = "api.nuget.org" } });
```

## Configuration, Logging & Error Handling

### `ConnectionConfigOptions`

| Property | Default | Env Fallback | Description |
| --- | --- | --- | --- |
| `Domain` | `"localhost:8080"` | `OPEN_SANDBOX_DOMAIN` | Server `host[:port]` |
| `ApiKey` | `null` | `OPEN_SANDBOX_API_KEY` | Lifecycle API key (`OPEN-SANDBOX-API-KEY`) |
| `Protocol` | `ConnectionProtocol.Http` | — | `Http` or `Https` |
| `RequestTimeoutSeconds` | `30` | — | Response-header timeout (does not cut off active streaming/transfer progress; pass a `CancellationToken` for end-to-end deadlines) |
| `Headers` | `{}` | — | Extra headers (OpenSandbox auth headers are stripped on cross-origin redirects) |
| `DisableMetrics` | `false` | `OPENSANDBOX_DISABLE_METRICS` | Opt out of [create-latency reporting](/sdks/observability#creation-metrics) |

Redirects that would turn a non-`GET`/`HEAD` request into `GET` (`300`/`301`/`302` for `POST`, and `303` for any method other than `GET` or `HEAD`) are rejected in both same-origin and cross-origin cases and surface as `SandboxApiException` with the 3xx status code. `GET`/`HEAD` redirects and redirects that preserve the method and body (such as `307`/`308` with a replayable body) are followed as usual, stripping OpenSandbox authentication headers on cross-origin hops. OpenSandbox write APIs do not rely on Post/Redirect/Get; if a server or proxy responds with a rejected 3xx (such as `303 See Other`, which per RFC 9110 indicates the origin may already have processed the request), verify the resource state (or inspect `Location` when applicable) rather than blindly retrying non-idempotent writes.

*(Note: Apart from wake-on-access retry, the C# SDK does not automatically retry failed API calls; wrap transient operations with your preferred `.NET` resilience policy such as Polly. Client Pool is not currently implemented in C#.)*

### `SandboxCreateOptions`

| Property | Default | Description |
| --- | --- | --- |
| `Image` / `SnapshotId` | — | Container image or snapshot ID (omit both only for `Extensions["poolRef"]` claims) |
| `TimeoutSeconds` / `ManualCleanup` | `600` / `false` | Sandbox TTL in seconds, or `ManualCleanup = true` to disable expiration |
| `Entrypoint` | `["tail", "-f", "/dev/null"]` | Workload entrypoint command list |
| `Resource` / `ResourceRequests` | `{"cpu": "1", "memory": "2Gi"}` / — | Resource limits and optional Kubernetes requests |
| `Env` / `Metadata` | `{}` / `{}` | Environment variables and custom labels (`opensandbox.io/*` is reserved) |
| `Volumes` | — | `Host`, `PVC`, or `OSSFS` volume mounts |
| `NetworkPolicy` / `CredentialProxy` | — | Outbound egress policy and Credential Vault proxy toggle |
| `Lifecycle` | — | `SandboxLifecycle` hooks, `IdlePolicy`, and `RenewalPolicy` |
| `SecureAccess` | `false` | Request [Secure Access](/guides/secure-access) endpoint credentials on Kubernetes |
| `ReadyTimeoutSeconds` / `SkipHealthCheck` | `30` / `false` | Readiness wait budget and health-probe toggle |
| `Diagnostics` | — | `SdkDiagnosticsOptions { LoggerFactory = ... }` (`Microsoft.Extensions.Logging`) |
| `Extensions` | `{}` | Provider extensions (e.g. `["poolRef"] = "dotnet-pool"`) |

### Typed Exceptions

Catch `SandboxReadyTimeoutException`, `SandboxWakeTimeoutException`, `SandboxApiException` (exposing `StatusCode` and `RequestId`), or the base `SandboxException` (`Error.Code` and `Error.Message`).
