# OpenSandbox SDK for C#


A C# SDK for low-level interaction with OpenSandbox. It provides the ability to create, manage, and interact with secure sandbox environments, including executing shell commands, managing files, and reading resource metrics.

## Installation

### NuGet

```bash
dotnet add package Alibaba.OpenSandbox
```

### Package Manager

```powershell
Install-Package Alibaba.OpenSandbox
```

## Quick Start

The following example shows how to create a sandbox and execute a shell command.

> **Note**: Before running this example, ensure the OpenSandbox service is running. See the root [README.md](../../../README.md) for startup instructions.

```csharp
using OpenSandbox;
using OpenSandbox.Config;
using OpenSandbox.Core;

var config = new ConnectionConfig(new ConnectionConfigOptions
{
    Domain = "api.opensandbox.io",
    ApiKey = "your-api-key",
    // Protocol = ConnectionProtocol.Https,
    // RequestTimeoutSeconds = 60,
});

try
{
    await using var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
    {
        ConnectionConfig = config,
        Image = "ubuntu",
        TimeoutSeconds = 10 * 60,
        // Total budget for endpoint publication and health checks (default 30s)
        ReadyTimeoutSeconds = 30,
    });

    var execution = await sandbox.Commands.RunAsync("echo 'Hello Sandbox!'");
    Console.WriteLine(execution.Logs.Stdout.FirstOrDefault()?.Text);

    // Optional but recommended: terminate the remote instance when you are done.
    await sandbox.KillAsync();
}
catch (SandboxException ex)
{
    Console.Error.WriteLine($"Sandbox Error: [{ex.Error.Code}] {ex.Error.Message}");
    Console.Error.WriteLine($"Request ID: {ex.RequestId}");
}
```

## Usage Examples

### 1. Lifecycle Management

Manage the sandbox lifecycle, including renewal, pausing, and resuming.

```csharp
var info = await sandbox.GetInfoAsync();
Console.WriteLine($"State: {info.Status.State}");
Console.WriteLine($"Created: {info.CreatedAt}");
Console.WriteLine($"Expires: {info.ExpiresAt}"); // null when manual cleanup mode is used

await sandbox.PauseAsync();

// Resume returns a fresh, connected Sandbox instance.
var resumed = await sandbox.ResumeAsync();

// Renew: expiresAt = now + timeoutSeconds
await resumed.RenewAsync(30 * 60);
```

Create a non-expiring sandbox by setting `ManualCleanup = true`:

```csharp
var manual = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "ubuntu",
    ManualCleanup = true,
});
```

Note: unlike the Python, JavaScript, and Kotlin SDKs, the C# SDK uses an explicit `ManualCleanup` flag instead of `TimeoutSeconds = null`. This is intentional: `int?` in the current options model cannot reliably distinguish "unset, use the default TTL" from "explicitly request manual cleanup" without making the default creation path ambiguous.

Renew on access instead of on a timer (OSEP-0009): `RenewalPolicy` moves the expiration to `max(now + ExtendSeconds, current)` on every observed access, client-validated to 300–86400 seconds. It replaces the deprecated `access.renew.extend.seconds` extensions key, which keeps working through 1.x and is removed in 2.0. Backend prerequisites: the fast-sandbox backend rejects the field outright (HTTP 400); on Docker and Kubernetes it takes effect only when the operator enables the `[renew_intent]` integration.

```csharp
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "ubuntu",
    Lifecycle = new SandboxLifecycle
    {
        RenewalPolicy = new RenewalPolicy { ExtendSeconds = 3600 },
    },
});
```

Auto-pause and wake-on-access (OSEP-0024, fast-sandbox backend only): `IdlePolicy` pauses the sandbox after `IdleTimeoutSeconds` continuously idle seconds (30–86400; `OnIdle` only takes `pause` today). Incoming traffic then wakes it:

```csharp
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "ubuntu",
    Lifecycle = new SandboxLifecycle
    {
        IdlePolicy = new IdlePolicy
        {
            IdleTimeoutSeconds = 600,
            OnIdle = OnIdleAction.Pause,
        },
    },
});
```

While a paused sandbox restores, the gateway parks the request and answers `503` with an `OpenSandbox-Wake: expired` marker — its presence proves the request was never forwarded, so the SDK resends it for any method (including stream-establishment requests whose bodies are replayable) after waiting per `Retry-After`, under a bounded budget (`WakeRetryEnabled` / `WakeMaxAttempts` / `WakeOverallDeadlineSeconds` on the connection config; defaults 5 attempts / 60 seconds; bare `503` responses are never affected). When the budget runs out, the request fails with `SandboxWakeTimeoutException`.

### Connect to an Existing Sandbox

Use `ConnectAsync` when you already have a sandbox ID and need a new SDK instance bound to it.

```csharp
var connected = await Sandbox.ConnectAsync(new SandboxConnectOptions
{
    SandboxId = "existing-sandbox-id",
    ConnectionConfig = config
});
```

### 2. Custom Health Check

Define custom logic to determine whether the sandbox is ready/healthy.

```csharp
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "nginx:latest",
    HealthCheck = async (sbx) =>
    {
        // Example: consider the sandbox healthy when port 80 endpoint becomes available
        var ep = await sbx.GetEndpointAsync(80);
        return !string.IsNullOrEmpty(ep.EndpointAddress);
    },
});
```

### 3. Command Execution & Streaming

Execute commands and handle output streams in real-time.

```csharp
using OpenSandbox.Models;

var handlers = new ExecutionHandlers
{
    OnStdout = msg => { Console.WriteLine($"STDOUT: {msg.Text}"); return Task.CompletedTask; },
    OnStderr = msg => { Console.Error.WriteLine($"STDERR: {msg.Text}"); return Task.CompletedTask; },
    OnExecutionComplete = c => { Console.WriteLine($"Finished in {c.ExecutionTimeMs}ms"); return Task.CompletedTask; },
};

await sandbox.Commands.RunAsync(
    "for i in 1 2 3; do echo \"Count $i\"; sleep 0.2; done",
    handlers: handlers
);
```

For background commands, you can poll status and incremental logs:

```csharp
var execution = await sandbox.Commands.RunAsync(
    "python /app/server.py",
    options: new RunCommandOptions
    {
        Background = true,
        TimeoutSeconds = 120,
    });

var status = await sandbox.Commands.GetCommandStatusAsync(execution.Id!);
var logs = await sandbox.Commands.GetBackgroundCommandLogsAsync(execution.Id!, cursor: 0);
Console.WriteLine($"running={status.Running}, cursor={logs.Cursor}");
```

Set `CancelOnDisconnect = true` on `RunCommandOptions` (or code-interpreter `RunCodeOptions`) to cancel a foreground execution when the HTTP/SSE client disconnects; background commands stay detached. Only foreground `/command` and `/code` executions honor the flag — `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

### 4. Comprehensive File Operations

Manage files and directories, including read, write, list/search, delete, and watch.

```csharp
await sandbox.Files.CreateDirectoriesAsync(new[]
{
    new CreateDirectoryEntry { Path = "/tmp/demo", Mode = 755 }
});

await sandbox.Files.WriteFilesAsync(new[]
{
    new WriteEntry { Path = "/tmp/demo/hello.txt", Data = "Hello World", Mode = 644 }
});

var content = await sandbox.Files.ReadFileAsync("/tmp/demo/hello.txt");
Console.WriteLine($"Content: {content}");

var files = await sandbox.Files.SearchAsync(new SearchEntry { Path = "/tmp/demo", Pattern = "*.txt" });
foreach (var file in files)
{
    Console.WriteLine(file.Path);
}

await sandbox.Files.DeleteDirectoriesAsync(new[] { "/tmp/demo" });

// Delete one or more files directly.
await sandbox.Files.DeleteFilesAsync(new[] { "/tmp/demo/hello.txt" });
```

`WatchAsync` follows changes under a directory. See [File Operations](../../../docs/sdks/csharp.md#file-operations) for how a watch ends.

```csharp
await foreach (var ev in sandbox.Files.WatchAsync(
    "/workspace", new WatchOptions { Recursive = true }, cancellationToken))
{
    Console.WriteLine($"{ev.Type} {ev.Path}");
}
```

### 5. Snapshots

Capture a sandbox's state and restore new sandboxes from it. Snapshots are administered through `SandboxManager` (the per-sandbox shortcut `sandbox.CreateSnapshotAsync(name)` also exists):

```csharp
await using var manager = SandboxManager.Create(new SandboxManagerOptions
{
    ConnectionConfig = config
});

var snapshot = await manager.CreateSnapshotAsync(sandboxId, "pre-migration");

// `mode` selects what the snapshot persists. The default "full" also captures
// memory and process state; "rootfsOnly" keeps only the writable filesystem —
// restoring boots a fresh sandbox and re-runs the entrypoint (requires the
// fast-sandbox backend; a deployment that cannot produce one fails the
// request instead of silently saving a full snapshot).
var rootfsSnapshot = await manager.CreateSnapshotWithModeAsync(
    sandboxId, "clean-baseline", "rootfsOnly");

// Poll until Ready — C# has no built-in wait helper, so poll GetSnapshotAsync
// and treat Failed as terminal
SnapshotInfo ready;
while (true)
{
    ready = await manager.GetSnapshotAsync(snapshot.Id);
    if (ready.Status.State != "Creating") break;
    await Task.Delay(TimeSpan.FromSeconds(2));
}
if (ready.Status.State != "Ready")
    throw new InvalidOperationException(
        $"snapshot not Ready: {ready.Status.State} ({ready.Status.Reason})");

var list = await manager.ListSnapshotsAsync(new ListSnapshotsParams
{
    PageSize = 10
});
```

Restore with `Sandbox.CreateAsync` — `SnapshotId` is mutually exclusive with `Image` and `extensions.poolRef` (the SDK throws `InvalidArgumentException` otherwise, and `Entrypoint` must be omitted when restoring):

```csharp
await using var restored = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    SnapshotId = ready.Id,
});

// Only delete the snapshot after the restore has succeeded
await manager.DeleteSnapshotAsync(ready.Id);
```

### 6. Isolated Sessions

Isolated sessions run multi-step code in a hardened, resource-bounded namespace with bind mounts — reachable through `sandbox.Isolation`. The `RunOnceAsync` / `WithSessionAsync` extension methods (create → run → best-effort delete in one call — both suppress delete failures, so the session can remain active if execd is unavailable) cover callers that don't need to keep the session around:

```csharp
var session = await sandbox.Isolation.CreateAsync(new CreateIsolatedSessionRequest(
    Workspace: new IsolatedWorkspaceSpec(Path: "/workspace", Mode: "rw"),
    Profile: "strict",
    Binds: new List<BindMount>
    {
        new(Source: "/data", Dest: "/data", ReadOnly: true)
    },
    IdleTimeoutSeconds: 600  // auto-destroy when idle; omitting disables idle GC
));

try
{
    // Foreground run — TimeoutSeconds applies here only; background runs
    // are deliberately not time-limited
    var run = await session.RunAsync(
        "python -c 'print(1+1)'",
        new IsolatedRunOpts { TimeoutSeconds = 30 });
    Console.WriteLine(run.Logs.Stdout[0].Text);

    // Background runs: start, poll until finished, then drain logs
    var bg = await session.RunBackgroundAsync("make build");
    var status = await session.GetRunStatusAsync(bg.RunId);
    while (status.Running)
    {
        await Task.Delay(TimeSpan.FromSeconds(2));
        status = await session.GetRunStatusAsync(bg.RunId);
    }
    var logs = await session.GetRunLogsAsync(bg.RunId);
    Console.WriteLine(logs.Text);
}
finally
{
    await session.DeleteAsync();
}
```

`GetRunLogsAsync` is cursor-based: each call returns at most 16 MiB, and per-run retention is capped at 16 MiB, so drain incrementally with the returned `Cursor` while the run is active if the output may exceed one page.

### 7. Endpoints

`GetEndpointAsync()` returns an endpoint **without a scheme** (for example `"localhost:44772"`). Use `GetEndpointUrlAsync()` if you want a ready-to-use absolute URL.

```csharp
var endpoint = await sandbox.GetEndpointAsync(44772);
Console.WriteLine(endpoint.EndpointAddress);

var url = await sandbox.GetEndpointUrlAsync(44772);
Console.WriteLine(url); // e.g., "http://localhost:44772"
```

### 8. Sandbox Management (Admin)

Use `SandboxManager` for administrative tasks and finding existing sandboxes. When listing sandboxes, snapshots, or templates, `Page` and `PageSize` must be positive if set; leave them unset to use the server defaults. Non-positive values throw `InvalidArgumentException` before any request is sent.

```csharp
await using var manager = SandboxManager.Create(new SandboxManagerOptions
{
    ConnectionConfig = config
});

var list = await manager.ListSandboxInfosAsync(new SandboxFilter
{
    States = new[] { SandboxStates.Running },
    PageSize = 10
});

foreach (var s in list.Items)
{
    Console.WriteLine(s.Id);
}
```

### 9. fsb Templates

Manage fast-sandbox (fsb) golden-image templates and create sandboxes from them. The build is asynchronous: poll `GetTemplateAsync` until the phase is `Succeeded`. Template management requires a Kubernetes-backed runtime.

```csharp
await using var manager = SandboxManager.Create(new SandboxManagerOptions
{
    ConnectionConfig = config
});

var template = await manager.CreateTemplateAsync(new CreateTemplateRequest
{
    Image = "python:3.11",
    Publish = "s3://bucket/publish",
    Format = "native"
});

while (template.Status.Phase != TemplatePhases.Succeeded)
{
    if (template.Status.Phase == TemplatePhases.Failed)
    {
        throw new Exception(template.Status.Message);
    }
    await Task.Delay(TimeSpan.FromSeconds(5));
    template = await manager.GetTemplateAsync(template.TemplateId);
}

// Template mode fixes the workload shape on the server: only metadata,
// network policy and extensions may be set, and the timeout is required.
var fromTemplate = await Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
{
    TemplateId = template.TemplateId,
    TimeoutSeconds = 600,
    Metadata = new Dictionary<string, string> { ["team"] = "platform" }
});

Console.WriteLine(fromTemplate.Origin); // "template"
```

Set `SecureAccess = true` on the options to require inbound authentication on the sandbox's endpoints (HTTP and WebSocket) and pod-to-pod `execd` access. Every caller then presents a per-sandbox static token (`OpenSandbox-Secure-Access`, returned by `GetEndpointAsync(port)` in `endpoint.Headers` and attached automatically) or a signed short-lived URL from `GetSignedEndpointAsync(port, expiresUnixSeconds)`:

```csharp
var fromTemplate = await Sandbox.CreateFromTemplateAsync(new SandboxCreateFromTemplateOptions
{
    TemplateId = template.TemplateId,
    TimeoutSeconds = 600,
    SecureAccess = true
});
```

Secure access requires the Kubernetes backend (BatchSandbox / agent-sandbox) or Fast Sandbox with `[ingress] mode = "gateway"`; Docker and pre-warmed `poolRef` creation are rejected with `400`. On Fast Sandbox `templateId` creates, guest `execd` authentication layers on only when `extensions["bootstrap.execd.runtime-init"] = "enable"` is passed on a `runtime-init`-capable pool (otherwise the sandbox is protected at the ingress only). See [Secure Access](../../../docs/guides/secure-access.md) for the full request flow and prerequisites.

Template-backed sandboxes have no sandbox-side egress sidecar: egress policy and Credential Vault operations route through the lifecycle control plane automatically.

## Configuration

### 1. Connection Configuration

The `ConnectionConfig` class manages API server connection settings.

Transfer timeouts:

- `RequestTimeoutSeconds` bounds the wait for response headers, not the whole transfer. The deadline starts with the request (bounding the connect phase), is cleared while the request body is written, and is re-armed once the body of the current hop has been sent: a healthy upload or download that keeps making progress is never cut off by it. A download that gets no response headers, or an upload that gets none within the timeout after its body has been sent, fails with a `TaskCanceledException` carrying a `TimeoutException` instead of hanging (the Go SDK's `ResponseHeaderTimeout` contract); a caller cancellation still surfaces as an `OperationCanceledException` with the caller's token. Streaming (SSE) calls are not capped as a whole either: they fail when the response headers or the next stream bytes take longer than `max(RequestTimeoutSeconds, 30s)`. All other calls keep the whole-call request timeout. The built-in health check (`IsHealthyAsync` and readiness checks without a custom `HealthCheck`) gives each ping at most 5 seconds, or `RequestTimeoutSeconds` if that is shorter, so a health connection that is accepted but never answered cannot use up the whole readiness budget.
- A request body that never finishes being sent, and a response body that stops making progress after the headers have arrived, are bounded only by the `CancellationToken` you pass to the call, so pass one when a transfer needs an end-to-end cap.
- A 307/308 redirect makes the transport resend the request body once per hop. A seekable upload source (`FileStream`, `MemoryStream`, ...) is rewound and resent in full; a non-seekable source cannot be replayed without buffering it, so the upload fails with a clear error instead of sending an empty file part to the redirected endpoint.
- The upload guarantee assumes the HTTP handler streams the request body (for example `SocketsHttpHandler` on .NET 5+). On .NET Framework the default `HttpClientHandler` buffers the request body before sending it, so a slow but progressing upload can still count against the header timeout there.

| Parameter | Description | Default | Environment Variable |
| --- | --- | --- | --- |
| `ApiKey` | API key for authentication | Optional | `OPEN_SANDBOX_API_KEY` |
| `Domain` | Sandbox service domain (`host[:port]`) | `localhost:8080` | `OPEN_SANDBOX_DOMAIN` |
| `Protocol` | HTTP protocol (`Http`/`Https`) | `Http` | - |
| `RequestTimeoutSeconds` | Request timeout applied to SDK HTTP calls; command, code and isolated-session streams (SSE) wait at most `max(RequestTimeoutSeconds, 30s)` for the response and between stream bytes | `30` | - |
| `UseServerProxy` | Request server-proxied sandbox endpoint URLs | `false` | - |
| `Headers` | Extra headers applied to every request | `{}` | - |

```csharp
using OpenSandbox.Config;

// 1. Basic configuration
var config = new ConnectionConfig(new ConnectionConfigOptions
{
    Domain = "api.opensandbox.io",
    ApiKey = "your-key",
    RequestTimeoutSeconds = 60,
    // UseServerProxy = true, // Useful when the client cannot access sandbox endpoint directly
});

// 2. Advanced: custom headers
var config2 = new ConnectionConfig(new ConnectionConfigOptions
{
    Domain = "api.opensandbox.io",
    ApiKey = "your-key",
    Headers = new Dictionary<string, string>
    {
        ["X-Custom-Header"] = "value"
    },
});
```

### 2. Diagnostics and Logging

The SDK uses `Microsoft.Extensions.Logging` abstractions.

```csharp
using Microsoft.Extensions.Logging;
using OpenSandbox.Config;

using var loggerFactory = LoggerFactory.Create(builder =>
{
    builder.SetMinimumLevel(LogLevel.Debug);
    builder.AddConsole();
});

var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    Image = "python:3.11",
    ConnectionConfig = new ConnectionConfig(),
    Diagnostics = new SdkDiagnosticsOptions
    {
        LoggerFactory = loggerFactory
    }
});
```

### 3. Sandbox Creation Configuration

`Sandbox.CreateAsync()` allows configuring the sandbox environment.

| Parameter | Description | Default |
| --- | --- | --- |
| `Image` | Docker image to use | Optional for snapshot restore or pool-only allocation |
| `TimeoutSeconds` | Automatic termination timeout (server-side TTL) | 10 minutes |
| `Entrypoint` | Container entrypoint command | `["tail","-f","/dev/null"]`, provider-defined for pool-only allocation |
| `Resource` | CPU and memory limits (string map) | `{"cpu":"1","memory":"2Gi"}`, provider-defined for pool-only allocation |
| `Env` | Environment variables | `{}` |
| `Metadata` | Custom metadata tags | `{}` |
| `NetworkPolicy` | Optional outbound network policy (egress) | - |
| `Lifecycle` | Pre-start and periodic hooks, `IdlePolicy` (OSEP-0024) and `RenewalPolicy` (OSEP-0009) | - |
| `CredentialProxy` | Optional Credential Vault proxy startup settings | - |
| `Volumes` | Optional storage mounts (`Host` / `PVC`, supports `ReadOnly` and `SubPath`) | - |
| `Extensions` | Extra server-defined fields | `{}` |
| `SkipHealthCheck` | Skip readiness checks (`Running` + health check) | `false` |
| `HealthCheck` | Custom readiness check | - |
| `ReadyTimeoutSeconds` | Max time to wait for readiness | 30 seconds |
| `HealthCheckPollingInterval` | Poll interval while waiting (milliseconds) | 200 ms |

Note: metadata keys under `opensandbox.io/` are reserved for system-managed labels and will be rejected by the server.

```csharp
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "python:3.11",
    NetworkPolicy = new NetworkPolicy
    {
        DefaultAction = NetworkRuleAction.Deny,
        Egress = new List<NetworkRule>
        {
            new() { Action = NetworkRuleAction.Allow, Target = "pypi.org" }
        }
    },
});

// A rule can scope by TCP destination ports instead of a target — Ports
// (each 1-65535, at most 256 per rule, no duplicates) may replace Target
// entirely, and combining a domain Target with Ports is rejected. Docker,
// Kubernetes, and Fast Sandbox backends all enforce Ports rules; a targetless
// Ports rule matches direct IP connections only, so under a deny-default
// policy hostname traffic still needs a domain rule alongside it.
var byPorts = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "python:3.11",
    NetworkPolicy = new NetworkPolicy
    {
        DefaultAction = NetworkRuleAction.Deny,
        Egress = new List<NetworkRule>
        {
            new() { Action = NetworkRuleAction.Allow, Ports = new List<int> { 443, 8443 } }
        }
    },
    Volumes = new[]
    {
        new Volume
        {
            Name = "workspace",
            Host = new Host { Path = "/tmp/opensandbox-e2e/host-volume-test" },
            MountPath = "/workspace",
            ReadOnly = false
        }
    }
});
```

### 4. Runtime Egress Policy Updates

Runtime egress reads and patches go directly to the sandbox egress sidecar. The SDK first resolves the sandbox endpoint on port `18080`, then calls the sidecar `/policy` API.

Patch uses merge semantics:
- Incoming rules take priority over existing rules with the same `Target`.
- Existing rules for other targets remain unchanged.
- Within a single patch payload, the first rule for a `Target` wins.
- The current `DefaultAction` is preserved.

```csharp
var policy = await sandbox.GetEgressPolicyAsync();

await sandbox.PatchEgressRulesAsync(new[]
{
    new NetworkRule { Action = NetworkRuleAction.Allow, Target = "www.github.com" },
    new NetworkRule { Action = NetworkRuleAction.Deny, Target = "pypi.org" }
});
```

### 5. Credential Vault

Credential Vault injects outbound credentials from the egress sidecar while keeping real secrets out of sandbox environment variables, commands, files, and logs. Create the sandbox with `CredentialProxy` enabled, then write credentials and bindings through `sandbox.CredentialVault` or the sandbox helper methods.

```csharp
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "python:3.11",
    NetworkPolicy = new NetworkPolicy
    {
        DefaultAction = NetworkRuleAction.Deny,
        Egress = new List<NetworkRule>
        {
            new() { Action = NetworkRuleAction.Allow, Target = "api.example.com" }
        }
    },
    CredentialProxy = new CredentialProxyConfig { Enabled = true }
});

await sandbox.CreateCredentialVaultAsync(
    new[]
    {
        new Credential
        {
            Name = "api-token",
            Source = new InlineCredentialSource { Value = "<token>" }
        }
    },
    new[]
    {
        new CredentialBinding
        {
            Name = "api-token",
            Match = new CredentialMatch
            {
                Schemes = new[] { "https" },
                Ports = new[] { 443 },
                Hosts = new[] { "api.example.com" },
                Paths = new[] { "/v1/*" }
            },
            Auth = new CredentialAuth
            {
                Type = "apiKey",
                Name = "x-api-key",
                Credential = "api-token"
            }
        }
    });
```

Exchange-sourced credentials (OSEP-0025) carry no local material: the egress resolves header sets per request from a header-resolver endpoint, and bindings reference them through the typeless exchange auth form.

```csharp
await sandbox.CreateCredentialVaultAsync(
    new[]
    {
        new Credential
        {
            Name = "spi-signer",
            Source = new ExchangeCredentialSource("unix:///run/spi/spi.sock")
        }
    },
    new[]
    {
        new CredentialBinding
        {
            Name = "internal-api",
            Match = new CredentialMatch { Hosts = new[] { "*.internal.example.com" } },
            Auth = CredentialAuth.Exchange("spi-signer")
        }
    });
```

See [Credential Vault](../../../docs/guides/credential-vault.md) for auth types, binding guidance, and Git/curl examples.

### 6. Timeout and Retry Behavior

- `ConnectionConfig.RequestTimeoutSeconds` controls timeout for SDK HTTP calls. File uploads and downloads are exempt while they keep making progress; the timeout still bounds the connect phase and how long a transfer waits for response headers before failing. Streaming (SSE) calls run for as long as the command does, but fail after `max(RequestTimeoutSeconds, 30s)` without response headers or stream bytes.
- `RunCommandOptions.TimeoutSeconds` controls command execution timeout for command runs.
- `RunInSessionOptions.TimeoutSeconds` controls command execution timeout for session runs.
- `SandboxCreateOptions.TimeoutSeconds` controls sandbox server-side TTL.
- `ReadyTimeoutSeconds` controls how long `CreateAsync`, `ConnectAsync`, and `ResumeAsync` wait for readiness. Both `ResumeAsync` overloads require a positive value when specified, even when `SkipHealthCheck` is `true`. A zero or negative value throws `InvalidArgumentException` before the SDK sends a resume request.
- The SDK does not automatically retry failed API requests; implement retries in caller code where appropriate.

### 7. Resource Cleanup

Both `Sandbox` and `SandboxManager` implement `IAsyncDisposable`. Use `await using` or call `DisposeAsync()` when done.

```csharp
await using var sandbox = await Sandbox.CreateAsync(options);
// ... use sandbox ...
// Automatically disposed when leaving scope
```

## Error Handling

The SDK throws `SandboxException` (and derived exceptions such as `SandboxApiException`, `SandboxReadyTimeoutException`, and `InvalidArgumentException`) when operations fail.

```csharp
try
{
    var execution = await sandbox.Commands.RunAsync("echo 'Hello Sandbox!'");
    Console.WriteLine(execution.Logs.Stdout.FirstOrDefault()?.Text);
}
catch (SandboxReadyTimeoutException)
{
    Console.Error.WriteLine("Sandbox did not become ready before the configured timeout.");
}
catch (SandboxApiException ex)
{
    Console.Error.WriteLine($"API Error: status={ex.StatusCode}, requestId={ex.RequestId}, message={ex.Message}");
}
catch (SandboxException ex)
{
    Console.Error.WriteLine($"Sandbox Error: [{ex.Error.Code}] {ex.Error.Message}");
}
```

## Supported Frameworks

- .NET Standard 2.0 (for maximum compatibility with .NET Framework 4.6.1+, .NET Core 2.0+, Mono, Xamarin, etc.)
- .NET Standard 2.1
- .NET 6.0 (LTS)
- .NET 7.0
- .NET 8.0 (LTS)
- .NET 9.0
- .NET 10.0

## License

Apache License 2.0
