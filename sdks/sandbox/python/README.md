# OpenSandbox SDK for Python


A Python SDK for low-level interaction with OpenSandbox. It provides capabilities to create, manage, and interact with secure sandbox environments, including executing shell commands, managing files, and monitoring resources.

## Installation

### pip

```bash
pip install opensandbox
```

### uv

```bash
uv add opensandbox
```

## Quick Start

The following example shows how to create a sandbox and execute a shell command.

> **Note**: Before running this example, ensure the OpenSandbox service is running. See the root [README.md](../../../README.md) for startup instructions.

```python
import asyncio
from opensandbox.sandbox import Sandbox
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxException

async def main():
    # 1. Configure connection
    config = ConnectionConfig(
        domain="api.opensandbox.io",
        api_key="your-api-key"
    )

    # 2. Create a Sandbox
    try:
        sandbox = await Sandbox.create(
            "ubuntu",
            connection_config=config
        )
        try:
            # 3. Execute a shell command
            execution = await sandbox.commands.run("echo 'Hello Sandbox!'")

            # 4. Print output
            print(execution.logs.stdout[0].text)
        finally:
            # 5. Terminate the remote sandbox and close local resources
            await sandbox.destroy()

    except SandboxException as e:
        # Handle Sandbox specific exceptions
        print(f"Sandbox Error: [{e.error.code}] {e.error.message}")
        # Server logs can be correlated by this request id (if available)
        print(f"Request ID: {e.request_id}")
    except Exception as e:
        print(f"Error: {e}")

if __name__ == "__main__":
    asyncio.run(main())
```

Besides the base `SandboxException`, a rate-limited API raises `SandboxRateLimitException` (HTTP 429) carrying the server-supplied `retry_after` as a `timedelta`, so fast-fail callers can back off on schedule.

### Synchronous Quick Start

If you prefer a synchronous API, use `SandboxSync` / `SandboxManagerSync` and `ConnectionConfigSync`:

```python
from datetime import timedelta

import httpx
from opensandbox import SandboxSync
from opensandbox.config import ConnectionConfigSync

config = ConnectionConfigSync(
    domain="api.opensandbox.io",
    api_key="your-api-key",
    request_timeout=timedelta(seconds=30),
    transport=httpx.HTTPTransport(limits=httpx.Limits(max_connections=20)),
)

sandbox = SandboxSync.create("ubuntu", connection_config=config)
try:
    execution = sandbox.commands.run("echo 'Hello Sandbox!'")
    print(execution.logs.stdout[0].text)
finally:
    sandbox.destroy()
```

Use `destroy()` for create-use-discard workflows. It calls `kill()` before `close()` and still closes local resources if remote termination fails. Context managers continue to call only `close()`, so the remote sandbox remains available for later `connect()` calls unless you explicitly kill or destroy it.

### Synchronous Sandbox Pool

`SandboxPoolSync` keeps a buffer of ready sandboxes to reduce acquire latency. The pool API is synchronous and aligned with the Kotlin `SandboxPool` semantics: acquire is allowed on any node, while replenish/shrink is gated by the store's primary lock.

```python
from datetime import timedelta

from opensandbox import (
    AcquirePolicy,
    InMemoryPoolStateStore,
    PoolCreationSpec,
    SandboxPoolSync,
)
from opensandbox.config import ConnectionConfigSync

pool = SandboxPoolSync(
    pool_name="demo-pool",
    owner_id="worker-1",
    max_idle=2,
    state_store=InMemoryPoolStateStore(),  # single-process only
    connection_config=ConnectionConfigSync(domain="api.opensandbox.io"),
    creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
    warmup_create_qps=10,
    warmup_concurrency=128,
)

pool.start()
try:
    sandbox = pool.acquire(
        sandbox_timeout=timedelta(minutes=30),
        policy=AcquirePolicy.FAIL_FAST,
    )
    try:
        result = sandbox.commands.run("echo pool-ok")
        print(result.logs.stdout[0].text)
    finally:
        sandbox.destroy()
finally:
    pool.shutdown(graceful=True)
```

Use `SandboxPoolAsync` in asyncio applications so pool acquire, warmup, health checks, and lifecycle calls do not block the event loop:

```python
from datetime import timedelta

from opensandbox import (
    AcquirePolicy,
    InMemoryAsyncPoolStateStore,
    PoolCreationSpec,
    SandboxPoolAsync,
)
from opensandbox.config import ConnectionConfig

pool = SandboxPoolAsync(
    pool_name="demo-pool",
    owner_id="worker-1",
    max_idle=2,
    state_store=InMemoryAsyncPoolStateStore(),  # single-event-loop only
    connection_config=ConnectionConfig(domain="api.opensandbox.io"),
    creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
)

await pool.start()
try:
    sandbox = await pool.acquire(
        sandbox_timeout=timedelta(minutes=30),
        policy=AcquirePolicy.FAIL_FAST,
    )
    try:
        result = await sandbox.commands.run("echo pool-ok")
        print(result.logs.stdout[0].text)
    finally:
        await sandbox.destroy()
finally:
    await pool.shutdown(graceful=True)
```

For Python production services with multiple processes or pods, use Redis-backed pool state. Install the optional dependency:

```bash
pip install "opensandbox[pool-redis]"
```

Create and configure the Redis client yourself, then pass it to `RedisPoolStateStore`. The store does not create or close Redis clients.

```python
import redis

from opensandbox import PoolCreationSpec, SandboxPoolSync
from opensandbox.config import ConnectionConfigSync
from opensandbox.pool_redis import RedisPoolStateStore

redis_client = redis.Redis.from_url(
    "redis://user:password@redis.example.com:6379/0",
    decode_responses=True,
)

pool = SandboxPoolSync(
    pool_name="prod-pool",
    owner_id="worker-1",
    max_idle=10,
    state_store=RedisPoolStateStore(redis_client, key_prefix="opensandbox:pool:prod"),
    connection_config=ConnectionConfigSync(domain="api.opensandbox.io"),
    creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
    primary_lock_ttl=timedelta(seconds=60),
)
```

For async pools, pass a `redis.asyncio` client to `AsyncRedisPoolStateStore`.

Notes:

- `InMemoryPoolStateStore` is for single-process development and tests. It is not a process-wide or pod-wide pool for gunicorn, uvicorn workers, Celery, or Kubernetes.
- `max_idle` is the target/cap for ready idle sandboxes. It is not a global limit on borrowed or directly-created sandboxes.
- For distributed deployment, all nodes in one logical pool must share the same `key_prefix` and `pool_name`.
- Each running process should use a unique `owner_id`; it identifies the primary lock owner and is not the pool identifier.
- All nodes sharing one pool must use the same creation and warmup definition. If that definition changes, use a new `pool_name` or `key_prefix` and drain the old pool.
- `resize(max_idle)` can be called from any node. The call returns after the new idle target is stored in the shared state store; the current primary applies replenish or shrink work during periodic reconcile.
- `SandboxPoolAsync.shutdown(graceful=True)` stops new reconciliation ticks and lets the current tick finish within the shared `drain_timeout` budget. This includes pending store replies and deletes for idle sandboxes removed during shrink or near expiry. If the deadline expires or a store reply is lost after removal, a sandbox may still consume quota until it expires or is removed manually.
- Use `resize(0)` and wait for `snapshot().idle_count == 0` to drain a distributed idle buffer. `release_all_idle()` is only a best-effort cleanup pass in distributed mode because another primary may put new idle sandboxes concurrently unless the shared target has already been reduced.
- `release_all_idle()` releases one sandbox at a time. If the async caller cancels while a claim is in flight, the pool waits for the store reply and a best-effort delete of any returned ID before propagating cancellation. It leaves subsequent IDs in the store. Cancellation adds no separate deadline, so configure finite store and manager request timeouts. A lost store reply can leave the removed ID unknown. Use `release_all_idle_parallel(max_workers=50)` for bounded parallel cleanup. The parallel method requires a positive worker count and returns only after every ID drained from the store has received a best-effort kill attempt.
- Configure `primary_lock_ttl` greater than `warmup_ready_timeout` plus expected warmup preparer time and buffer.
- Redis outages are surfaced as pool state store errors. The pool fails closed; it does not bypass shared state.

## Usage Examples

### 1. Lifecycle Management

Manage the sandbox lifecycle, including renewal, pausing, and resuming.

```python
from datetime import timedelta

# Renew the sandbox
# This resets the expiration time to (current time + duration)
await sandbox.renew(timedelta(minutes=30))

# Pause execution (suspends all processes)
await sandbox.pause()

# Resume execution
sandbox = await Sandbox.resume(
    sandbox_id=sandbox.id,
    connection_config=config,
)

# Get current status
info = await sandbox.get_info()
print(f"State: {info.status.state}")
print(f"Expires: {info.expires_at}")  # None when no automatic expiration is configured
```

Create a non-expiring sandbox by passing `timeout=None` explicitly — omitting the argument falls back to the 10-minute default, not manual cleanup:

```python
manual = await Sandbox.create(
    "ubuntu",
    connection_config=config,
    timeout=None,
)
```

Renew on access instead of on a timer (OSEP-0009): `lifecycle.renewal_policy` moves the expiration to `max(now + extend_seconds, current)` on every observed access, client-validated to 300–86400 seconds. It replaces the deprecated `access.renew.extend.seconds` extensions key, which keeps working through 1.x and is removed in 2.0. Backend prerequisites: the fast-sandbox backend rejects the field outright (HTTP 400); on Docker and Kubernetes it takes effect only when the operator enables the `[renew_intent]` integration.

```python
from opensandbox.models.sandboxes import RenewalPolicy, SandboxLifecycle

sandbox = await Sandbox.create(
    "ubuntu",
    connection_config=config,
    lifecycle=SandboxLifecycle(
        renewal_policy=RenewalPolicy(extend_seconds=3600),
    ),
)
```

Auto-pause and wake-on-access (OSEP-0024, fast-sandbox backend only): `lifecycle.idle_policy` pauses the sandbox after `idle_timeout_seconds` continuously idle seconds (30–86400, `on_idle="pause"` is the only action today). Incoming traffic then wakes it:

```python
from opensandbox.models.sandboxes import IdlePolicy, SandboxLifecycle

sandbox = await Sandbox.create(
    "ubuntu",
    connection_config=config,
    lifecycle=SandboxLifecycle(
        idle_policy=IdlePolicy(
            idle_timeout_seconds=600,
            on_idle="pause",
        ),
    ),
)
```

While a paused sandbox restores, the gateway parks the request and answers `503` with an `OpenSandbox-Wake: expired` marker — its presence proves the request was never forwarded, so the SDK resends it for any method after waiting per `Retry-After`, under a bounded budget (default 5 attempts / 60 seconds overall, `RetryPolicy.wake_retry_enabled` / `wake_max_attempts` / `wake_overall_deadline`; bare `503` responses are never affected). When the budget runs out, the request fails with `SandboxWakeTimeoutException`. The request that starts a stream wake-retries too; an established stream is never replayed.

### 2. Custom Health Check

Define custom logic to determine if the sandbox is healthy. This overrides the default ping check.

```python
async def custom_health_check(sbx: Sandbox) -> bool:
    try:
        # 1. Get the external mapped address for port 80
        endpoint = await sbx.get_endpoint(80)

        # 2. Perform your connection check (e.g. HTTP request, Socket connect)
        # return await check_connection(endpoint.endpoint)
        return True
    except Exception:
        return False

sandbox = await Sandbox.create(
    "nginx:latest",
    connection_config=config,
    health_check=custom_health_check  # Custom check: Wait for port 80 to be accessible
)
```

### 3. Command Execution & Streaming

Execute commands and handle output streams in real-time.

```python
from opensandbox.models.execd import ExecutionHandlers, RunCommandOpts

# Define async handlers for streaming output
async def handle_stdout(msg):
    print(f"STDOUT: {msg.text}")

async def handle_stderr(msg):
    print(f"STDERR: {msg.text}")

async def handle_complete(complete):
    print(f"Command finished in {complete.execution_time_in_millis}ms")

# Create handlers (all handlers must be async)
handlers = ExecutionHandlers(
    on_stdout=handle_stdout,
    on_stderr=handle_stderr,
    on_execution_complete=handle_complete
)

# Execute command with handlers
result = await sandbox.commands.run(
    "for i in {1..5}; do echo \"Count $i\"; sleep 0.5; done",
    handlers=handlers
)

# Foreground runs carry an exit code: 0 on success, the command's exit
# status on failure, and -1 when terminated by a signal. A stream that ends
# before the command's terminal event raises instead of returning a partial
# execution
print(f"exit_code: {result.exit_code}")
```

#### Cancelling a foreground command on disconnect

By default, closing the output stream leaves the remote command running. Pass
`RunCommandOpts(cancel_on_disconnect=True)` to have execd cancel a foreground
command when the HTTP/SSE client disconnects. Background commands stay
detached even when the option is set.

```python
from datetime import timedelta
from opensandbox.models.execd import RunCommandOpts

await sandbox.commands.run(
    "sleep 30",
    opts=RunCommandOpts(cancel_on_disconnect=True, timeout=timedelta(seconds=45)),
)
```

The option is sent as `cancel_on_disconnect` in the execd request. Only
foreground `/command` and `/code` executions honor it: `/session/run` and
isolated `/run` ignore it, older execd versions ignore the unknown field, and
the disconnect must reach execd (an intermediate proxy may keep the stream
open). Default behavior is unchanged when the option is omitted.

### 4. Comprehensive File Operations

Manage files and directories, including read, write, list, delete, and search.

```python
from opensandbox.models.filesystem import WriteEntry, SearchEntry

# 1. Write file
await sandbox.files.write_files([
    WriteEntry(
        path="/tmp/hello.txt",
        data="Hello World",
        mode=644
    )
])

# 2. Read file
content = await sandbox.files.read_file("/tmp/hello.txt")
print(f"Content: {content}")

# 3. List/Search files
files = await sandbox.files.search(
    SearchEntry(
        path="/tmp",
        pattern="*.txt"
    )
)
for f in files:
    print(f"Found: {f.path}")

# 4. Delete file
await sandbox.files.delete_files(["/tmp/hello.txt"])
```

### 5. Snapshots

Capture a sandbox's state and restore new sandboxes from it. Snapshots are administered through `SandboxManager`:

```python
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import SnapshotFilter

async with await SandboxManager.create(connection_config=config) as manager:
    # Create a snapshot from a running sandbox, then wait until it is Ready
    snapshot = await manager.create_snapshot(sandbox_id, name="pre-migration")

    info = await manager.get_snapshot(snapshot.id)
    while info.status.state == "Creating":
        await asyncio.sleep(2)
        info = await manager.get_snapshot(snapshot.id)
    if info.status.state != "Ready":
        raise RuntimeError(
            f"snapshot not Ready: state={info.status.state} reason={info.status.reason}"
        )

    # List all snapshots
    page = await manager.list_snapshots(SnapshotFilter())

# Restore: create a new sandbox FROM a snapshot (image and snapshot_id are
# mutually exclusive — set exactly one)
restored = await Sandbox.create(
    snapshot_id=snapshot.id,
    connection_config=config,
)

# Only delete the snapshot after the restore has succeeded
async with await SandboxManager.create(connection_config=config) as manager:
    await manager.delete_snapshot(snapshot.id)
```

A `Sandbox` can also snapshot itself directly: `await sandbox.create_snapshot(name="checkpoint-1")`.

Both forms take an optional `mode`: `"full"` (the default) also captures memory and process state, while `"rootfsOnly"` persists only the writable filesystem — restoring boots a fresh sandbox and re-runs the entrypoint, and requires the fast-sandbox backend (a deployment that cannot produce one fails the request instead of silently saving a full snapshot):

```python
snapshot = await manager.create_snapshot(
    sandbox_id, name="clean-baseline", mode="rootfsOnly"
)
```

### 6. Isolated Sessions

Isolated sessions run multi-step code in a hardened, resource-bounded namespace with bind mounts — reachable through `sandbox.isolation`:

```python
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedRunOpts,
    IsolatedWorkspaceSpec,
    BindMount,
)

session = await sandbox.isolation.create(
    CreateIsolatedSessionRequest(
        workspace=IsolatedWorkspaceSpec(path="/workspace", mode="rw"),
        profile="strict",
        # Optional bind mounts (source on host, dest inside the session)
        binds=[BindMount(source="/data", dest="/data", readonly=True)],
        # Auto-destroy after 10 idle minutes; omitting this leaves the
        # session alive with no idle GC
        idle_timeout_seconds=600,
    )
)
try:
    # Foreground run — timeout_seconds applies here only; background
    # runs are deliberately not time-limited
    run = await session.run(
        "python -c 'print(1+1)'",
        opts=IsolatedRunOpts(timeout_seconds=30),
    )
    print(run.logs.stdout[0].text)

    # Background runs: start, poll until finished, then fetch logs
    bg = await session.run_background("make build")
    status = await session.run_status(bg.run_id)
    while status.running:
        await asyncio.sleep(2)
        status = await session.run_status(bg.run_id)
    logs = await session.run_logs(bg.run_id)
finally:
    # Runs even if a foreground run, polling, or log fetch raises —
    # without this the session leaks (idle GC only fires if
    # idle_timeout_seconds was set)
    await session.delete()
```

### 7. Sandbox Management (Admin)

Use `SandboxManager` for administrative tasks and finding existing sandboxes.

```python
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import SandboxFilter

# Create manager using async context manager
async with await SandboxManager.create(connection_config=config) as manager:

    # List running sandboxes
    sandboxes = await manager.list_sandbox_infos(
        SandboxFilter(
            states=["RUNNING"],
            page_size=10
        )
    )

    for info in sandboxes.sandbox_infos:
        print(f"Found sandbox: {info.id}")
        # Perform admin actions
        await manager.kill_sandbox(info.id)
```

### 8. Build reusable base images with templates

`SandboxManager` builds golden images ("templates") from an OCI image and publishes them; sandboxes then boot from a `template_id` instead of a plain image:

```python
import asyncio
from datetime import timedelta

from opensandbox.manager import SandboxManager
from opensandbox.models.templates import CreateTemplateRequest

manager = await SandboxManager.create(connection_config=config)

template = await manager.create_template(
    CreateTemplateRequest(
        image="python:3.11",
        publish="s3://bucket/templates/py311",
        format="native",
    )
)

# Poll get_template until the build finishes (or fails).
while template.status.phase not in ("Succeeded", "Failed"):
    await asyncio.sleep(5)
    template = await manager.get_template(template.template_id)
if template.status.phase == "Failed":
    raise RuntimeError(f"template build failed: {template.status.message}")

sandbox = await Sandbox.create_from_template(
    template.template_id,
    connection_config=config,
    timeout=timedelta(hours=1),
)
```

`format` selects the snapshot storage encoding: `"native"` publishes to an S3-compatible target (`s3://bucket/publish`), `"overlaybd"` to an OCI repository (`oci://registry/repository`). It defaults to `"overlaybd"`.

## Configuration

### 1. Connection Configuration

The `ConnectionConfig` class manages API server connection settings.

| Parameter         | Description                                | Default                      | Environment Variable   |
| ----------------- | ------------------------------------------ | ---------------------------- | ---------------------- |
| `api_key`         | API Key for authentication                 | Required                     | `OPEN_SANDBOX_API_KEY` |
| `domain`          | The endpoint domain of the sandbox service | Required (or localhost:8080) | `OPEN_SANDBOX_DOMAIN`  |
| `protocol`        | HTTP protocol (http/https)                 | `http`                       | -                      |
| `request_timeout` | Timeout for API requests; command streams (SSE) wait at most `max(request_timeout, 30s)` for the response and between stream bytes | 30 seconds                   | -                      |
| `debug`           | Enable debug logging for HTTP requests     | `False`                      | -                      |
| `headers`         | Custom HTTP headers                        | Empty                        | -                      |
| `follow_redirects` | Follow HTTP redirects for SDK requests      | `False`                      | -                      |
| `event_hooks`     | Additional httpx hooks for adapter clients   | Empty                        | -                      |
| `transport`       | Shared httpx transport (pool/proxy/retry)  | SDK-created per instance     | -                      |
| `use_server_proxy` | Use sandbox server as proxy for execd/endpoint requests (e.g. when client cannot reach the sandbox directly) | `False` | -                      |

When `follow_redirects` is enabled, same-origin redirects preserve request headers. An origin is the combination of scheme, host, and port, so changing any of those values is cross-origin. Before following a cross-origin redirect, the SDK removes every header whose name starts with `OPEN-SANDBOX-` or `OPENSANDBOX-` (case-insensitive), as well as the endpoint-issued execd access token `X-EXECD-ACCESS-TOKEN`. Other custom headers are not stripped automatically.

File uploads never follow redirects, even when `follow_redirects` is enabled, because streamed or file-backed multipart request bodies cannot always be safely replayed. This applies to both direct chunked uploads and uploads through the server proxy. A redirect response from an upload is surfaced as a `SandboxApiException` with the original 3xx status.

`ConnectionConfig.event_hooks` accepts async httpx hooks, while `ConnectionConfigSync.event_hooks` accepts synchronous hooks. Configured request hooks run before the SDK safety hook, so they cannot re-add protected OpenSandbox headers to a cross-origin request. Lifecycle telemetry honors `follow_redirects` and the SDK safety hook, but does not invoke configured user hooks.

```python
from datetime import timedelta

# 1. Basic configuration
config = ConnectionConfig(
    api_key="your-key",
    domain="api.opensandbox.io",
    request_timeout=timedelta(seconds=60)
)

# 2. Advanced: Custom headers and custom transport
# If you create many Sandbox instances, configuring a shared transport is recommended to optimize resource usage.
# SDK default keep-alive is 30 seconds for its own transports.
import httpx

config = ConnectionConfig(
    api_key="your-key",
    domain="api.opensandbox.io",
    headers={
        "X-Custom-Header": "value",
        "X-Request-ID": "trace-123",
    },
    transport=httpx.AsyncHTTPTransport(
        limits=httpx.Limits(
            max_connections=100,
            max_keepalive_connections=50,
        keepalive_expiry=30.0,
        )
    ),
)

# If you provide a custom transport, you are responsible for closing it:
# await config.transport.aclose()
```

### 2. Sandbox Creation Configuration

The `Sandbox.create()` allows configuring the sandbox environment.

| Parameter       | Description                              | Default                         |
| --------------- | ---------------------------------------- | ------------------------------- |
| `image`    | Docker image specification               | Required                        |
| `timeout`       | Automatic termination timeout            | 10 minutes                      |
| `entrypoint`    | Container entrypoint command             | `["tail", "-f", "/dev/null"]`   |
| `resource`      | CPU and memory limits                    | `{"cpu": "1", "memory": "2Gi"}` |
| `env`           | Environment variables                    | Empty                           |
| `metadata`      | Custom metadata tags                     | Empty                           |
| `network_policy` | Optional outbound network policy (egress) | -                             |
| `lifecycle`      | Pre-start and periodic hooks, `idle_policy` (OSEP-0024) and `renewal_policy` (OSEP-0009) | - |
| `credential_proxy` | Optional Credential Vault proxy startup settings | -                     |
| `ready_timeout` | Max time to wait for sandbox to be ready | 30 seconds                      |

Note: metadata keys under `opensandbox.io/` are reserved for system-managed labels and will be rejected by the server.

```python
from datetime import timedelta

from opensandbox.models.sandboxes import NetworkPolicy, NetworkRule

sandbox = await Sandbox.create(
    "python:3.11",
    connection_config=config,
    timeout=timedelta(minutes=30),
    resource={"cpu": "2", "memory": "4Gi"},
    env={"PYTHONPATH": "/app"},
    metadata={"project": "demo"},
    network_policy=NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", target="pypi.org")],
    ),
)
```

A rule can scope by TCP destination ports instead of a target — `ports` (each 1–65535, at most 256 per rule, no duplicates) may replace `target` entirely, and combining a domain `target` with `ports` is rejected. Docker, Kubernetes, and Fast Sandbox backends all enforce `ports` rules; a targetless `ports` rule matches direct IP connections only, so under a deny-default policy hostname traffic still needs a domain rule alongside it.

```python
sandbox = await Sandbox.create(
    "python:3.11",
    connection_config=config,
    network_policy=NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", ports=[443, 8443])],
    ),
)
```

### 3. Runtime Egress Policy Updates

Runtime egress policy reads and patches are sent directly to the sandbox egress sidecar. The SDK first resolves the sandbox endpoint on port `18080`, then calls the sidecar `/policy` API.

Patch uses merge semantics:
- Incoming rules take priority over existing rules with the same `target`.
- Existing rules for other targets remain unchanged.
- Within a single patch payload, the first rule for a `target` wins.
- The current `defaultAction` is preserved.

```python
policy = await sandbox.get_egress_policy()

await sandbox.patch_egress_rules(
    [
        NetworkRule(action="allow", target="www.github.com"),
        NetworkRule(action="deny", target="pypi.org"),
    ]
)
```

### 4. Credential Vault

Credential Vault injects outbound credentials from the egress sidecar while keeping real secrets out of sandbox environment variables, commands, files, and logs. Create the sandbox with `credential_proxy` enabled, then write credentials and bindings through `sandbox.credential_vault`.

```python
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialProxyConfig,
    NetworkPolicy,
    NetworkRule,
)

sandbox = await Sandbox.create(
    "python:3.11",
    connection_config=config,
    network_policy=NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", target="api.example.com")],
    ),
    credential_proxy=CredentialProxyConfig(enabled=True),
)

await sandbox.credential_vault.create(
    credentials=[Credential(name="api-token", source={"value": "<token>"})],
    bindings=[
        CredentialBinding(
            name="api-token",
            match={
                "schemes": ["https"],
                "hosts": ["api.example.com"],
                "paths": ["/v1/*"],
            },
            auth={"type": "apiKey", "name": "x-api-key", "credential": "api-token"},
        )
    ],
)
```

#### Exchange-sourced credentials (OSEP-0025)

Exchange-sourced credentials carry no local material: the egress resolves header sets per request from a header-resolver endpoint, and bindings reference them through the typeless exchange auth form — an `auth` dict with only `"credential"` and no `"type"`.

```python
from opensandbox.models.sandboxes import Credential, CredentialBinding

await sandbox.credential_vault.create(
    credentials=[
        Credential(
            name="spi-signer",
            source={"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"},
        )
    ],
    bindings=[
        CredentialBinding(
            name="internal-api",
            match={"hosts": ["*.internal.example.com"]},
            auth={"credential": "spi-signer"},
        )
    ],
)
```

To verify incoming `OpenSandbox-Egress-Credential` ES512 caller tokens inside a Python HTTPS resolver with `opensandbox.resolver_auth.CredentialVaultCallerAuth`, install the optional extra:

```bash
pip install "opensandbox[resolver-auth]"
```

#### Request-body digest signing (1.3.1)

A typeless exchange binding can opt in to request-body signing: set `"bodyDigest": "sha256"` next to the credential reference.

```python
await sandbox.credential_vault.create(
    credentials=[
        Credential(
            name="spi-signer",
            source={"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"},
        )
    ],
    bindings=[
        CredentialBinding(
            name="internal-api",
            match={"hosts": ["*.internal.example.com"]},
            auth={"credential": "spi-signer", "bodyDigest": "sha256"},
        )
    ],
)
```

The resolver then receives `request.bodySha256` — the lowercase hexadecimal SHA-256 of the exact buffered body bytes (including the digest of an empty body). Only the digest reaches the resolver, never the body. Bodies over 1 MiB (or beyond the proxy buffering threshold), chunked or streamed bodies without `Content-Length` (HTTP/1 non-empty and all HTTP/2 digest requests need it), request trailers, and static bindings with body substitutions are denied before forwarding. Hashing counts against the resolver deadline after buffering, and digest bindings require an upgraded egress image.
See [Credential Vault](../../../docs/guides/credential-vault.md) for auth types, binding guidance, and Git/curl examples.
