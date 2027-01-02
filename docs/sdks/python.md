---
title: Python SDK
description: Create and manage OpenSandbox environments, run streaming commands, transfer files, and configure policies with async and sync Python APIs.
---

# Python SDK

The `opensandbox` package provides both asynchronous (`Sandbox`, `SandboxManager`, `ConnectionConfig`) and synchronous (`SandboxSync`, `SandboxManagerSync`, `ConnectionConfigSync`) clients for Python 3.10+.

## Installation

::: code-group

```bash [pip]
pip install opensandbox
```

```bash [uv]
uv add opensandbox
```

:::

## Quick Start

::: code-group

```python [Async (Recommended)]
import asyncio
from datetime import timedelta

from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxException


async def main() -> None:
    config = ConnectionConfig(
        domain="localhost:8080",
        api_key="your-api-key",  # or set OPEN_SANDBOX_API_KEY
    )
    try:
        sandbox = await Sandbox.create(
            "ubuntu:24.04",
            timeout=timedelta(minutes=10),
            connection_config=config,
        )
        try:
            execution = await sandbox.commands.run("echo 'Hello Sandbox!'")
            print(execution.logs.stdout[0].text)
        finally:
            await sandbox.destroy()
    except SandboxException as exc:
        print(f"Sandbox Error [{exc.error.code}]: {exc.error.message} (request_id={exc.request_id})")


if __name__ == "__main__":
    asyncio.run(main())
```

```python [Synchronous]
from datetime import timedelta

from opensandbox import SandboxSync
from opensandbox.config import ConnectionConfigSync

config = ConnectionConfigSync(
    domain="localhost:8080",
    api_key="your-api-key",
    request_timeout=timedelta(seconds=30),
)

sandbox = SandboxSync.create("ubuntu:24.04", connection_config=config)
try:
    execution = sandbox.commands.run("echo 'Hello Sandbox!'")
    print(execution.logs.stdout[0].text)
finally:
    sandbox.destroy()
```

:::

::: info `destroy()` vs. `close()`
`destroy()` calls `kill()` to terminate the remote sandbox and always calls `close()` to release local HTTP pools. Exiting an `async with sandbox:` / `with sandbox:` context manager calls `close()` only, leaving the remote sandbox alive for later `Sandbox.connect()` calls.
:::

## Core Operations

All async examples below have identical synchronous counterparts on `SandboxSync` and `SandboxManagerSync` (simply omit `await` / `async`).

### Lifecycle, Pause/Resume & Endpoints

```python
import asyncio
from datetime import timedelta
import httpx

# 1. Inspect and renew TTL (sets expires_at = now + duration; pass timeout=None at create to disable TTL)
await sandbox.renew(timedelta(minutes=30))
info = await sandbox.get_info()
print(info.status.state, info.expires_at)

# 2. Resolve an application port endpoint (always forward endpoint.headers)
endpoint = await sandbox.get_endpoint(8080)
url = f"{sandbox.connection_config.protocol}://{endpoint.endpoint}/health"

# 3. Pause and resume (see /guides/pause-resume for supported runtimes)
await sandbox.pause()
while (await sandbox.get_info()).status.state != "Paused":
    await asyncio.sleep(1)

resumed = await Sandbox.resume(sandbox_id=sandbox.id, connection_config=config)
await sandbox.close()
sandbox = resumed

# 4. Attach to an existing running sandbox by ID
attached = await Sandbox.connect(sandbox.id, connection_config=config)
await attached.close()
```

To wait for a custom service inside the sandbox during `Sandbox.create()`, pass an async `health_check` predicate:

```python
async def check_nginx(sbx: Sandbox) -> bool:
    ep = await sbx.get_endpoint(80)
    try:
        async with httpx.AsyncClient(timeout=2) as client:
            resp = await client.get(f"{sbx.connection_config.protocol}://{ep.endpoint}/", headers=ep.headers)
            return resp.status_code == 200
    except httpx.RequestError:
        return False

web = await Sandbox.create(
    "nginx:latest",
    entrypoint=["nginx", "-g", "daemon off;"],
    connection_config=config,
    health_check=check_nginx,
)
```

### Command Execution, Sessions & Streaming

```python
import asyncio
from datetime import timedelta
from opensandbox.models.execd import ExecutionHandlers, RunCommandOpts

# 1. Real-time streaming callbacks (use `async def` handlers with async Sandbox)
async def on_out(msg):
    print("STDOUT:", msg.text, end="")

await sandbox.commands.run(
    "for i in 1 2 3; do echo step-$i; sleep 0.2; done",
    handlers=ExecutionHandlers(on_stdout=on_out),
)

# 2. Direct argv execution (bypasses shell parsing for untrusted arguments)
await sandbox.commands.run(["printf", "%s\n", "$HOME", "hello world"])

# 3. Persistent environment variables & stateful Bash sessions
await sandbox.commands.set_env("APP_ENV", "staging")
session_id = await sandbox.commands.create_session(working_directory="/tmp")
try:
    await sandbox.commands.run_in_session(session_id, "export STEP=1")
    res = await sandbox.commands.run_in_session(session_id, 'echo "$APP_ENV:$STEP $(pwd)"')
    print("".join(m.text for m in res.logs.stdout))
finally:
    await sandbox.commands.delete_session(session_id)

# 4. Background commands with paged cursor log polling
bg = await sandbox.commands.run(
    "python -u long_job.py",
    opts=RunCommandOpts(background=True, timeout=timedelta(minutes=5)),
)
cursor = 0
while True:
    status = await sandbox.commands.get_command_status(bg.id)
    while True:
        page = await sandbox.commands.get_background_command_logs(bg.id, cursor)
        if not page.content or page.cursor is None or page.cursor == cursor:
            break
        print(page.content, end="")
        cursor = page.cursor
    if status.running is False:
        break
    await asyncio.sleep(0.5)
```

Pass `RunCommandOpts(cancel_on_disconnect=True)` to cancel a foreground command when the HTTP/SSE client disconnects (background commands stay detached). Only foreground `/command` and `/code` executions honor the flag; `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

For mount- and user-namespace isolation inside a sandbox, see [Isolation Sessions](/guides/isolation-sessions).

### File Operations

```python
from contextlib import aclosing
from opensandbox.models.filesystem import DirectoryListEntry, SearchEntry, WriteEntry

# Write, read, list, search, and delete
await sandbox.files.write_files([
    WriteEntry(path="/tmp/hello.txt", data="Hello World", mode=644)
])
print(await sandbox.files.read_file("/tmp/hello.txt"))

entries = await sandbox.files.list_directory(DirectoryListEntry(path="/tmp", depth=1))
matches = await sandbox.files.search(SearchEntry(path="/tmp", pattern="*.txt"))
await sandbox.files.delete_files(["/tmp/hello.txt"])

# Stream large binary downloads (use aclosing if breaking early)
async with aclosing(await sandbox.files.read_bytes_stream("/tmp/archive.tar.gz")) as chunks:
    async for chunk in chunks:
        process(chunk)

# Run file operations as a specific Linux UID/GID
user_files = sandbox.files_with_identity(1001, 1001)
```

*(For HTTP status and `Content-Range` metadata on partial downloads, check `isinstance(sandbox.files, DownloadFilesystem)` and call `read_bytes_detailed(..., range_header="bytes=0-1023")`.)*

To follow changes under a directory, check `isinstance(sandbox.files, WatchFilesystem)` (`WatchFilesystemSync` for `SandboxSync`) and call `watch`. The first event is `init`, once the watch is live; after an `overflow`, some events were lost, so rescan. The watch is not resumed once it ends: an `error` event raises `SandboxException` with code `FILESYSTEM_WATCH_FAILED`, and a cut-off stream (a lost connection, for example) raises one with code `FILESYSTEM_WATCH_INTERRUPTED`. Close the watch from the task that reads it; to stop it from elsewhere, cancel that task.

```python
from opensandbox.services import WatchFilesystem

files = sandbox.files
assert isinstance(files, WatchFilesystem)
async with files.watch("/workspace", recursive=True) as events:
    async for event in events:
        print(event.type, event.path, event.new_path)
```

### Administration & Metrics (`SandboxManager`)

```python
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import SandboxFilter

# Read live sandbox CPU & memory usage from execd
metrics = await sandbox.get_metrics()

# List sandboxes or fetch control-plane diagnostics without connecting to execd
async with await SandboxManager.create(connection_config=config) as manager:
    page = await manager.list_sandbox_infos(SandboxFilter(states=["Running"], page_size=20))
    for item in page.sandbox_infos:
        print(item.id, item.status.state)
```

## Advanced Workflows

### Fork a Workspace for Parallel Agents

Use `sandbox.fork(count=3)` to capture one snapshot and restore three independent sandboxes. Each agent can edit the same files without changing the source or the other branches. Save work to the sandbox filesystem before capture. Docker and Kubernetes snapshots preserve files only. Fast Sandbox full snapshots also preserve memory and processes.

```python
import asyncio

from opensandbox import Sandbox
from opensandbox.exceptions import SandboxException


async def explore(branch, candidate):
    if isinstance(branch, SandboxException):
        return branch
    return await branch.commands.run(f"python /tmp/score.py {candidate}")


source = await Sandbox.create("python:3.11", connection_config=config)
try:
    await source.files.write_file("/tmp/score.py", "import sys\nprint(int(sys.argv[1]) ** 2)")
    forks = await source.fork(count=3, max_concurrency=2)
    try:
        results = await asyncio.gather(
            *(explore(branch, i) for i, branch in enumerate(forks)),
            return_exceptions=True,
        )
        for result in results:
            print(result if isinstance(result, Exception) else result.logs.stdout)
    finally:
        await forks.destroy()
finally:
    await source.destroy()
```

- `max_concurrency` limits simultaneous restores (default 4). `ready_timeout` (default two minutes) applies separately to snapshot readiness and each branch's startup.
- A snapshot failure raises before any branch starts. If a timeout leaves a snapshot in `Creating`, use the ID from the error to call `await manager.delete_snapshot(snapshot_id)` once creation finishes.
- Iterate over `forks` or index `forks.results` to get a sandbox or a `SandboxException` for each requested branch in order. `await forks.destroy()` terminates successful branches and deletes their shared snapshot. The source has its own lifetime.
- For blocking code use `SandboxSync.fork()` and `forks.destroy()` without `await`.

Branches use snapshot restore defaults. Set `resource`, `network_policy`, `secure_access`, and `extensions` explicitly when required. The SDK does not copy these settings or reattach volumes from the source. With Fast Sandbox [rootfs-only snapshots](/guides/rootfs-only-snapshots), omitted CPU and memory limits inherit the snapshot's sizing.

### Snapshots, Templates & Metadata

| Task | Method | Guide |
| --- | --- | --- |
| Create snapshot (`"full"` or `"rootfsOnly"`) | `sandbox.create_snapshot(name=..., mode=...)` | [Pause & Resume](/guides/pause-resume), [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) |
| Inspect / list / delete snapshots | `manager.get_snapshot`, `list_snapshots`, `delete_snapshot` | — |
| Restore from snapshot | `Sandbox.create(snapshot_id=..., connection_config=config)` | — |
| Build & manage Fast Sandbox templates | `manager.create_template`, `get_template`, `list_templates`, `delete_template` | [OCI Templates](/guides/oci-templates) |
| Create from `Succeeded` template | `Sandbox.create_from_template(template_id, timeout=..., connection_config=config)` | — |
| Update or delete metadata (`None` deletes) | `sandbox.patch_metadata({"team": "ai", "old": None})` | [Configuration](/getting-started/configuration#updating-kubernetes-pod-labels-from-metadata) |

Optional `env` on `create_from_template` requires `extensions={"bootstrap.execd.runtime-init": "enable"}` and applies to new standard commands and bash/PTY sessions without restarting the prewarmed entrypoint; enabling `bootstrap.execd.runtime-init` requires a pool with `runtime-init` support. See [per-create environment variables](/guides/oci-templates#per-create-environment-variables) for prerequisites.

```python
import asyncio
from datetime import timedelta

# Create a portable rootfs-only snapshot (Fast Sandbox) or default "full" snapshot
snap = await sandbox.create_snapshot(name="workspace-v1", mode="rootfsOnly")
async with await SandboxManager.create(connection_config=config) as manager:
    while (snap := await manager.get_snapshot(snap.id)).status.state not in ("Ready", "Failed"):
        await asyncio.sleep(2)

restored = await Sandbox.create(snapshot_id=snap.id, connection_config=config)

# Or boot from a pre-built Fast Sandbox template (TTL is required)
templated = await Sandbox.create_from_template(
    "tpl-python-agent",
    timeout=timedelta(minutes=30),
    connection_config=config,
)
```

### Lifecycle Hooks, Idle & Renewal Policies

Configure startup/periodic commands ([Lifecycle Hooks](/guides/lifecycle-hooks), Kubernetes containers) and traffic-driven TTL extension ([Renew-on-Access](/guides/renew-on-access), Docker and Kubernetes containers) via `lifecycle` on `Sandbox.create()`, or configure idle auto-pause ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake), Fast Sandbox only) via `idle_policy` on `Sandbox.create_from_template()`:

```python
from datetime import timedelta
from opensandbox.models.sandboxes import (
    IdlePolicy,
    LifecycleHook,
    PeriodicLifecycleHook,
    RenewalPolicy,
    SandboxLifecycle,
)

# Kubernetes container sandbox: pre-start/periodic hooks + renew-on-access
sandbox = await Sandbox.create(
    "ubuntu:24.04",
    timeout=timedelta(hours=4),
    connection_config=config,
    lifecycle=SandboxLifecycle(
        pre_start=LifecycleHook(command=["sh", "-c", "echo init > /tmp/ready"], timeout_seconds=120),
        periodic=[PeriodicLifecycleHook(name="heartbeat", schedule="@every 5m", command=["date"])],
        renewal_policy=RenewalPolicy(extend_seconds=3600),
    ),
)

# Fast Sandbox template: auto-pause & wake-on-access
fsb = await Sandbox.create_from_template(
    "tpl-python-agent",
    timeout=timedelta(hours=4),
    connection_config=config,
    idle_policy=IdlePolicy(idle_timeout_seconds=300, on_idle="pause", wake_on_access=True),
)
```

When calling a paused sandbox enabled for wake-on-access, the SDK automatically honors `503` responses carrying `OpenSandbox-Wake: expired` + `Retry-After` (up to 5 attempts / 60s across HTTP and SSE stream startups), raising `SandboxWakeTimeoutException` only if restoration exceeds the client wake budget.

### Network Policy & Credential Vault

Enforce outbound FQDN/CIDR rules ([Sandbox Network Security](/guides/network-security)) and inject secrets at the egress proxy without exposing tokens inside the sandbox ([Credential Vault](/guides/credential-vault)). The SDK routes calls automatically for both container sidecars and template-backed sandboxes:

```python
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialProxyConfig,
    NetworkPolicy,
    NetworkRule,
)

sandbox = await Sandbox.create(
    "python:3.12",
    connection_config=config,
    network_policy=NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", target="api.example.com")],
    ),
    credential_proxy=CredentialProxyConfig(enabled=True),
)

await sandbox.credential_vault.create(
    credentials=[Credential(name="api-token", source={"value": "<secret-token>"})],
    bindings=[
        CredentialBinding(
            name="api-token",
            match={"schemes": ["https"], "hosts": ["api.example.com"], "paths": ["/v1/*"]},
            auth={"type": "apiKey", "name": "x-api-key", "credential": "api-token"},
        )
    ],
)

# Mutate egress rules at runtime (merges by target; preserves defaultAction)
await sandbox.patch_egress_rules([NetworkRule(action="allow", target="pypi.org")])
```

### Client Pool & Observability

Use `SandboxPoolAsync` or `SandboxPoolSync` to maintain a pre-warmed client-side buffer backed by in-memory or Redis state stores — see [Client Pool](/guides/client-pool) and [SDK Observability](/sdks/observability).

## Configuration & Retries

### `ConnectionConfig`

Reuse a single `ConnectionConfig` across sandboxes to share TLS certificate loading (or pass a shared `httpx.AsyncHTTPTransport` / `httpx.HTTPTransport` to share connection pools across many sandboxes; close custom transports yourself when finished).

| Parameter | Default | Env Fallback | Description |
| --- | --- | --- | --- |
| `domain` | `"localhost:8080"` | `OPEN_SANDBOX_DOMAIN` | Server `host[:port]` or base URL |
| `api_key` | `None` | `OPEN_SANDBOX_API_KEY` | Lifecycle API key (`OPEN-SANDBOX-API-KEY`) |
| `protocol` | `"http"` | — | `"http"` or `"https"` |
| `request_timeout` | `30s` | — | Per-request timeout (SSE streams allow `max(request_timeout, 30s)` between chunks) |
| `headers` | `{}` | — | Extra HTTP headers (OpenSandbox auth tokens are automatically stripped on cross-origin redirects) |
| `follow_redirects` | `False` | — | Follow redirects unless they turn a write into GET (see below). File uploads never follow redirects. |
| `transport` | Per-instance | — | Custom `httpx` transport (bypasses built-in `retry_policy` wrapper) |
| `retry_policy` | `RetryPolicy()` | — | Automatic transient-error retry policy |
| `enable_tracing` | `False` | — | Emit OpenTelemetry spans during [pool warmup](/sdks/observability#pool-warmup-tracing) |
| `disable_metrics` | `False` | `OPENSANDBOX_DISABLE_METRICS` | Opt out of [create-latency reporting](/sdks/observability#creation-metrics) |

With `follow_redirects=True`, the Python SDK raises `SandboxApiException` before following a redirect that would turn a write into a GET. An apparent success from the redirect target could otherwise hide a lost write. Use the final URL directly or configure the proxy to return 307 or 308.

The SDKs reject only the method changes their HTTP clients would make. For example, a 302 after PUT raises in Python but preserves PUT in JavaScript.

| Redirect | Writes rejected by Python (httpx) | Writes rejected by JavaScript (Fetch) |
| --- | --- | --- |
| 301 | POST | POST |
| 302 | All methods except GET and HEAD | POST |
| 303 | All methods except GET and HEAD | All methods except GET and HEAD |
| 307, 308 | None | None |

GET and HEAD keep their usual redirect behavior. The table assumes the redirect status is visible and the body can be replayed. Browsers hide manual redirect details, so the JavaScript SDK rejects opaque redirects for writes even on 307 or 308.

The tenant API key is never sent to a sandbox that the client connects to directly: requests to a sandbox's own services (commands, files, metrics, network policy) drop `OPEN-SANDBOX-API-KEY`, including a key supplied through `headers`. Only the deprecated server-proxy mode attaches the key to those requests, and there a key supplied through `headers` or by the endpoint still wins over `api_key`, whatever its casing.

### `Sandbox.create()` Options

| Parameter | Default | Description |
| --- | --- | --- |
| `image` / `snapshot_id` | — | Container image or snapshot ID (omit both only for `extensions={"poolRef": "..."}` pool-only claims) |
| `timeout` | `10m` | Sandbox TTL (`timedelta`, or `None` to disable automatic expiration) |
| `entrypoint` | `["tail", "-f", "/dev/null"]` | Workload entrypoint command list |
| `resource` / `resource_requests` | `{"cpu": "1", "memory": "2Gi"}` / `None` | Resource limits and optional Kubernetes requests |
| `env` / `metadata` | `{}` / `{}` | Environment variables and custom labels (`opensandbox.io/*` is reserved) |
| `volumes` | `None` | `host`, `pvc`, or `ossfs` volume mounts |
| `network_policy` / `credential_proxy` | `None` | Outbound egress policy and Credential Vault proxy toggle |
| `lifecycle` | `None` | `SandboxLifecycle` hooks, `idle_policy`, and `renewal_policy` |
| `secure_access` | `False` | Request [Secure Access](/guides/secure-access) endpoint credentials on Kubernetes |
| `ready_timeout` / `skip_health_check` | `30s` / `False` | Readiness wait budget and health-probe toggle |
| `extensions` | `{}` | Provider extensions (e.g. `{"poolRef": "python-pool"}`) |

### Automatic Retries

By default, `RetryPolicy()` retries idempotent requests (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`) up to 3 times with decorrelated-jitter backoff on `429`, `502`, `503`, and pre-send network errors (`POST`/`PATCH` retry only pre-send connection failures before any bytes are written). Opt out for fast-fail behavior with `RetryPolicy.disabled()`:

```python
from opensandbox.transport import RetryPolicy

fast_fail_config = ConnectionConfig(
    domain="localhost:8080",
    retry_policy=RetryPolicy.disabled(),
)
```
