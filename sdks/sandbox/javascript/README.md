# Alibaba Sandbox SDK for JavaScript/TypeScript


A TypeScript/JavaScript SDK for low-level interaction with OpenSandbox. It provides the ability to create, manage, and interact with secure sandbox environments, including executing shell commands, managing files, and reading resource metrics.

## Installation

### npm

```bash
npm install @alibaba-group/opensandbox
```

### pnpm

```bash
pnpm add @alibaba-group/opensandbox
```

### yarn

```bash
yarn add @alibaba-group/opensandbox
```

## Quick Start

The following example shows how to create a sandbox and execute a shell command.

> **Note**: Before running this example, ensure the OpenSandbox service is running. See the root [README](https://github.com/opensandbox-group/OpenSandbox#readme) for startup instructions.

```ts
import { ConnectionConfig, Sandbox, SandboxException } from "@alibaba-group/opensandbox";

const config = new ConnectionConfig({
  domain: "api.opensandbox.io",
  apiKey: "your-api-key",
  // protocol: "https",
  // requestTimeoutSeconds: 60,
});

try {
  const sandbox = await Sandbox.create({
    connectionConfig: config,
    image: "ubuntu",
    timeoutSeconds: 10 * 60,
    // Total budget for endpoint publication and health checks (default 30s)
    readyTimeoutSeconds: 30,
  });

  const execution = await sandbox.commands.run("echo 'Hello Sandbox!'");
  console.log(execution.logs.stdout[0]?.text);

  // Optional but recommended: terminate the remote instance when you are done.
  await sandbox.kill();
  await sandbox.close();
} catch (err) {
  if (err instanceof SandboxException) {
    console.error(
      `Sandbox Error: [${err.error.code}] ${err.error.message ?? ""}`,
    );
    console.error(`Request ID: ${err.requestId ?? "N/A"}`);
  } else {
    console.error(err);
  }
}
```

## Client-side sandbox pool

`SandboxPool` maintains a best-effort buffer of clean, ready sandboxes. An acquired sandbox becomes caller-owned and is never returned to the pool; kill it when the work is complete. The pool replenishes the idle buffer in the background.

```ts
import {
  AcquirePolicy,
  InMemoryPoolStateStore,
  SandboxPool,
} from "@alibaba-group/opensandbox";

const pool = SandboxPool.create({
  poolName: "workers",
  maxIdle: 2,
  stateStore: new InMemoryPoolStateStore(),
  connectionConfig: { apiKey: process.env.OPEN_SANDBOX_API_KEY },
  creationSpec: { image: "ubuntu:24.04" },
});

await pool.start();
const sandbox = await pool.acquire({
  sandboxTimeoutSeconds: 3600,
  policy: AcquirePolicy.DIRECT_CREATE,
});

try {
  await sandbox.commands.run("echo ready");
} finally {
  await sandbox.kill();
  await sandbox.close();
  await pool.shutdown();
}
```

`InMemoryPoolStateStore` is process-local. For a distributed pool, install a Redis client only in the application that needs it and import the optional pool subpath:

```bash
npm install redis
```

```ts
import { createClient } from "redis";
import { RedisPoolStateStore } from "@alibaba-group/opensandbox/pool-redis";

const redis = createClient({ url: process.env.REDIS_URL });
await redis.connect();

const stateStore = new RedisPoolStateStore({ client: redis });
```

The SDK does not import `redis` from its main entry point and does not create, connect, or close the injected client. Any compatible client that implements `sendCommand(string[])` can be used.

Pool warmup is admitted at `warmupCreateQps` per one-second reconcile tick. Creation is asynchronous; `warmupConcurrency` limits the post-create readiness, preparation, renewal, and commit stages. Use `warmupSandboxPreparer`, `warmupPostPrepareHealthCheck`, and the corresponding timeout/polling options for staged warmup. Set `connectionConfig.enableTracing` to emit OpenTelemetry `pool.warmup` traces with one child span per stage.

`SandboxPoolManager.destroy(poolName)` writes a shared `DESTROYING` fence, drains and best-effort kills visible idle sandboxes, clears persistent pool state, and writes a `DESTROYED` tombstone. `drainTimeoutSeconds` is checked before each drain attempt and bounds in-flight sandbox deletion; set it to `0` to disable that bound. State-store calls remain subject to the store client's own request timeout. If drain or persistent-state cleanup cannot finish, the namespace remains fenced as `DESTROYING`. Retry `destroy()` with the same pool name to finish cleanup.

## Usage Examples

### 1. Lifecycle Management

Manage the sandbox lifecycle, including renewal, pausing, and resuming.

```ts
const info = await sandbox.getInfo();
console.log("State:", info.status.state);
console.log("Created:", info.createdAt);
console.log("Expires:", info.expiresAt); // null when manual cleanup mode is used

await sandbox.pause();

// Resume returns a fresh, connected Sandbox instance.
const resumed = await sandbox.resume();

// Renew: expiresAt = now + timeoutSeconds
await resumed.renew(30 * 60);
```

Create a non-expiring sandbox by passing `timeoutSeconds: null`:

```ts
const manual = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu",
  timeoutSeconds: null,
});
```

Renew on access instead of on a timer (OSEP-0009): `lifecycle.renewalPolicy` moves the expiration to `max(now + extendSeconds, current)` on every observed access, client-validated to 300–86400 seconds. It replaces the deprecated `extensions["access.renew.extend.seconds"]` key, which keeps working through 1.x and is removed in 2.0. Backend prerequisites: the fast-sandbox backend rejects the field outright (HTTP 400); on Docker and Kubernetes it takes effect only when the operator enables the `[renew_intent]` integration.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu",
  lifecycle: { renewalPolicy: { extendSeconds: 3600 } },
});
```

Auto-pause and wake-on-access (OSEP-0024, fast-sandbox backend only): `lifecycle.idlePolicy` pauses the sandbox after `idleTimeoutSeconds` continuously idle seconds (30–86400, `onIdle: "pause"` is the only action today). Incoming traffic then wakes it:

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu",
  lifecycle: {
    idlePolicy: { idleTimeoutSeconds: 600, onIdle: "pause" },
  },
});
```

While a paused sandbox restores, the gateway parks the request and answers `503` with an `OpenSandbox-Wake: expired` marker — its presence proves the request was never forwarded, so the SDK resends it for any method after waiting per `Retry-After`, under a bounded budget (`wakeRetryEnabled` / `wakeMaxAttempts` / `wakeOverallDeadlineSeconds` on the connection config; defaults 5 attempts / 60 seconds; bare `503` responses are never affected). When the budget runs out, the request fails with `SandboxWakeTimeoutException`. The request that starts a stream wake-retries too; an established stream is never replayed.

### 2. Custom Health Check

Define custom logic to determine whether the sandbox is ready/healthy. This overrides the default ping check used during readiness checks.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "nginx:latest",
  healthCheck: async (sbx) => {
    // Example: consider the sandbox healthy when port 80 endpoint becomes available
    const ep = await sbx.getEndpoint(80);
    return !!ep.endpoint;
  },
});
```

### 3. Command Execution & Streaming

Execute commands and handle output streams in real-time.

```ts
import type { ExecutionHandlers } from "@alibaba-group/opensandbox";

const handlers: ExecutionHandlers = {
  onStdout: (m) => console.log("STDOUT:", m.text),
  onStderr: (m) => console.error("STDERR:", m.text),
  onExecutionComplete: (c) =>
    console.log("Finished in", c.executionTimeMs, "ms"),
};

const execution = await sandbox.commands.run(
  'for i in 1 2 3; do echo "Count $i"; sleep 0.2; done',
  undefined,
  handlers,
);

// Foreground runs carry exitCode: 0 on success, the command's exit status
// on failure, -1 when terminated by a signal. A stream that ends before the
// command's terminal event raises instead of returning a partial execution
console.log("exitCode:", execution.exitCode);
```

Pass `cancelOnDisconnect: true` in `RunCommandOpts` (the second argument) to cancel a foreground command when the HTTP/SSE client disconnects; background commands stay detached. Only foreground `/command` and `/code` executions honor the flag — `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

### 4. Comprehensive File Operations

Manage files and directories, including read, write, list/search, and delete.

```ts
await sandbox.files.createDirectories([{ path: "/tmp/demo", mode: 755 }]);

await sandbox.files.writeFiles([
  { path: "/tmp/demo/hello.txt", data: "Hello World", mode: 644 },
]);

const content = await sandbox.files.readFile("/tmp/demo/hello.txt");
console.log("Content:", content);

const files = await sandbox.files.search({
  path: "/tmp/demo",
  pattern: "*.txt",
});
console.log(files.map((f) => f.path));

await sandbox.files.deleteDirectories(["/tmp/demo"]);
```

`files.watch` follows changes under a directory. See [File Operations & Volumes](../../../docs/sdks/javascript.md#file-operations--volumes) for how a watch ends.

```ts
for await (const event of sandbox.files.watch!("/workspace", { recursive: true })) {
  console.log(event.type, event.path, event.newPath);
}
```

### 5. Endpoints

`getEndpoint()` returns an endpoint **without a scheme** (for example `"localhost:44772"`). Use `getEndpointUrl()` if you want a ready-to-use absolute URL (for example `"http://localhost:44772"`).

```ts
const { endpoint } = await sandbox.getEndpoint(44772);
const url = await sandbox.getEndpointUrl(44772);
```

### 6. Snapshots (Manager)

`SandboxManager` administers sandbox snapshots — capture a sandbox's state and restore new sandboxes from it via `snapshotId`:

```ts
import { SandboxManager } from "@alibaba-group/opensandbox";

const manager = SandboxManager.create({ connectionConfig: config });

// Create a snapshot from a running sandbox, then wait until it is Ready
const snapshot = await manager.createSnapshot(sandboxId, {
  name: "pre-migration",
});
let info = await manager.getSnapshot(snapshot.id);
while (info.status.state === "Creating") {
  await new Promise((r) => setTimeout(r, 2000));
  info = await manager.getSnapshot(snapshot.id);
}

// `mode` selects what the snapshot persists. The default "full" also
// captures memory and process state; "rootfsOnly" keeps only the writable
// filesystem — restoring boots a fresh sandbox and re-runs the entrypoint
// (requires the fast-sandbox backend; a deployment that cannot produce one
// fails the request instead of silently saving a full snapshot).
const rootfsSnapshot = await manager.createSnapshot(sandboxId, {
  name: "clean-baseline",
  mode: "rootfsOnly",
});

// List all snapshots
const page = await manager.listSnapshots();

// Restore: create a new sandbox FROM a snapshot (mutually exclusive with
// image and extensions.poolRef)
const restored = await Sandbox.create({
  connectionConfig: config,
  snapshotId: snapshot.id,
});

// Only delete the snapshot after the restore has succeeded
await manager.deleteSnapshot(snapshot.id);
```

### 7. Isolated Sessions

Isolated sessions run multi-step code in a hardened, resource-bounded environment with bind mounts — reachable through `sandbox.isolation`:

```ts
const session = await sandbox.isolation.create({
  workspace: { path: "/workspace", mode: "rw" },
  profile: "strict",
  // Optional bind mounts (source on host, dest inside the session)
  binds: [{ source: "/data", dest: "/data", readonly: true }],
});

const run = await session.run("python -c 'print(1+1)'", {
  // timeout_seconds: 30, // seconds; applies to run() only —
  // runBackground() deliberately ignores it (background runs are not time-limited)
});
console.log(run.logs.stdout[0]?.text);

// Background runs: start, poll until finished, then fetch logs.
// NOTE: field names are snake_case (run_id) — they mirror the raw API
// response and are NOT converted to camelCase.
const bg = await session.runBackground("make build");
let status = await session.getRunStatus(bg.run_id);
while (status.running) {
  await new Promise((r) => setTimeout(r, 2000));
  status = await session.getRunStatus(bg.run_id);
}
const logs = await session.getRunLogs(bg.run_id);

await session.delete();
```

### 8. Volume Mounts

`volumes` supports `host`, `pvc`, and `ossfs` backends. Each volume must specify exactly one backend.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu",
  volumes: [
    {
      name: "oss-data",
      ossfs: {
        bucket: "bucket-a",
        endpoint: "oss-cn-hangzhou.aliyuncs.com",
        accessKeyId: process.env.OSS_ACCESS_KEY_ID!,
        accessKeySecret: process.env.OSS_ACCESS_KEY_SECRET!,
        version: "2.0",
      },
      mountPath: "/mnt/oss",
      subPath: "prefix",
    },
  ],
});
```

### 9. Sandbox Management (Admin)

Use `SandboxManager` for administrative tasks and finding existing sandboxes.

```ts
import { SandboxManager } from "@alibaba-group/opensandbox";

const manager = SandboxManager.create({ connectionConfig: config });
const list = await manager.listSandboxInfos({
  states: ["Running"],
  pageSize: 10,
});
console.log(list.items.map((s) => s.id));
await manager.close();
```

### 10. Build reusable base images with templates

`SandboxManager` builds golden images ("templates") from an OCI image and publishes them; sandboxes then boot from a `templateId` instead of a plain image:

```ts
const manager = SandboxManager.create({ connectionConfig: config });

let template = await manager.createTemplate({
  image: "python:3.11",
  publish: "s3://bucket/templates/py311",
  format: "native",
});

// Poll getTemplate until the build finishes (or fails).
while (template.status.phase !== "Succeeded" && template.status.phase !== "Failed") {
  await new Promise((r) => setTimeout(r, 5000));
  template = await manager.getTemplate(template.templateId);
}
if (template.status.phase === "Failed") {
  throw new Error(`template build failed: ${template.status.message}`);
}

const sandbox = await Sandbox.createFromTemplate({
  connectionConfig: config,
  templateId: template.templateId,
  timeoutSeconds: 3600,
});
```

Pass `secureAccess: true` to require inbound authentication on the sandbox's endpoints (HTTP and WebSocket) and pod-to-pod `execd` access. Every caller then presents a per-sandbox static token (`OpenSandbox-Secure-Access`, returned by `getEndpoint(port)` in `endpoint.headers` and attached automatically) or a signed short-lived URL from `getSignedEndpoint(port, expiresUnixSeconds)`:

```ts
const sandbox = await Sandbox.createFromTemplate({
  connectionConfig: config,
  templateId: template.templateId,
  timeoutSeconds: 3600,
  secureAccess: true,
});
```

Secure access requires the Kubernetes backend (BatchSandbox / agent-sandbox) or Fast Sandbox with `[ingress] mode = "gateway"`; Docker and pre-warmed `poolRef` creation are rejected with `400`. On Fast Sandbox `templateId` creates, guest `execd` authentication layers on only when `extensions["bootstrap.execd.runtime-init"] = "enable"` is passed on a `runtime-init`-capable pool (otherwise the sandbox is protected at the ingress only). See [Secure Access](../../../docs/guides/secure-access.md) for the full request flow and prerequisites.

`format` selects the snapshot storage encoding: `"native"` publishes to an S3-compatible target (`s3://bucket/publish`), `"overlaybd"` to an OCI repository (`oci://registry/repository`). It defaults to `"overlaybd"`.

## Configuration

### 1. Connection Configuration

The `ConnectionConfig` class manages API server connection settings.

Runtime notes:

- In browsers, the SDK uses the global `fetch` implementation.
- `requestTimeoutSeconds` bounds the wait for a response: it stops applying once the response headers arrive (streaming responses are not cut off). It never caps a healthy file upload body, which can legitimately take longer than the timeout; on Node.js a stalled upload, or an upload that gets no response headers within the timeout once the body has been sent, is aborted instead of hanging (the Go SDK's `ResponseHeaderTimeout` contract).
- In Node.js, every `Sandbox` and `SandboxManager` gets its own transport via `withTransportIfMissing()` unless you pass an already-initialized `ConnectionConfig`; shared configs are reused, and the SDK only closes transports it allocated itself. Call `sandbox.close()` or `manager.close()` when you are done so the SDK can release the agent it owns.

| Parameter               | Description                                                                                                  | Default          | Environment Variable   |
| ----------------------- | ------------------------------------------------------------------------------------------------------------ | ---------------- | ---------------------- |
| `apiKey`                | API key for authentication                                                                                   | Optional         | `OPEN_SANDBOX_API_KEY` |
| `domain`                | Sandbox service domain (`host[:port]`), or a full base URL including a path prefix (e.g. `https://gw.example.com/opensandbox`) | `localhost:8080` | `OPEN_SANDBOX_DOMAIN`  |
| `protocol`              | HTTP protocol (`http`/`https`)                                                                               | `http`           | -                      |
| `requestTimeoutSeconds` | Request timeout applied to SDK HTTP calls                                                                    | `30`             | -                      |
| `debug`                 | Enable basic HTTP debug logging                                                                              | `false`          | -                      |
| `headers`               | Extra headers applied to every request                                                                       | `{}`             | -                      |
| `useServerProxy`        | Use sandbox server as proxy for execd/endpoint requests (e.g. when client cannot reach the sandbox directly) | `false`          | -                      |
| `endpointCacheTtlMs`    | How long a cached sandbox endpoint stays valid                                                               | `600000`         | -                      |
| `endpointCacheSize`     | Maximum number of cached endpoints                                                                           | `1024`           | -                      |
| `endpointCacheDisabled` | Disable endpoint caching entirely                                                                            | `false`          | -                      |
| `disableMetrics`        | Opt out of create-latency telemetry                                                                          | `false`          | `OPENSANDBOX_DISABLE_METRICS=1` |
| `enableTracing`         | Emit pool trace context headers                                                                              | `false`          | -                      |

```ts
import { ConnectionConfig } from "@alibaba-group/opensandbox";

// 1. Basic configuration
const config = new ConnectionConfig({
  domain: "api.opensandbox.io",
  apiKey: "your-key",
  requestTimeoutSeconds: 60,
});

// 2. Advanced: custom headers
const config2 = new ConnectionConfig({
  domain: "api.opensandbox.io",
  apiKey: "your-key",
  headers: { "X-Custom-Header": "value" },
});
```

### 2. Sandbox Creation Configuration

`Sandbox.create()` allows configuring the sandbox environment.

| Parameter                    | Description                                      | Default                      |
| ---------------------------- | ------------------------------------------------ | ---------------------------- |
| `image`                      | Docker image to use                              | Optional for snapshot restore or pool-only allocation |
| `timeoutSeconds`             | Automatic termination timeout (server-side TTL)  | 10 minutes                   |
| `entrypoint`                 | Container entrypoint command                     | `["tail","-f","/dev/null"]`, provider-defined for pool-only allocation |
| `resource`                   | CPU and memory limits (string map)               | `{"cpu":"1","memory":"2Gi"}`, provider-defined for pool-only allocation |
| `env`                        | Environment variables                            | `{}`                         |
| `metadata`                   | Custom metadata tags                             | `{}`                         |
| `networkPolicy`              | Optional outbound network policy (egress)        | -                            |
| `lifecycle`                  | Pre-start and periodic hooks, `idlePolicy` (OSEP-0024) and `renewalPolicy` (OSEP-0009) | - |
| `credentialProxy`            | Optional Credential Vault proxy startup settings | -                            |
| `extensions`                 | Extra server-defined fields                      | `{}`                         |
| `skipHealthCheck`            | Skip readiness checks (`Running` + health check) | `false`                      |
| `healthCheck`                | Custom readiness check                           | -                            |
| `readyTimeoutSeconds`        | Max time to wait for readiness                   | 30 seconds                   |
| `healthCheckPollingInterval` | Poll interval while waiting (milliseconds)       | 200 ms                       |
| `signal`                     | Abort creation and readiness requests             | -                            |

Note: metadata keys under `opensandbox.io/` are reserved for system-managed labels and will be rejected by the server.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "python:3.11",
  networkPolicy: {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "pypi.org" }],
  },
});
```

A rule can scope by TCP destination ports instead of a target — `ports` (each 1–65535, at most 256 per rule, no duplicates) may replace `target` entirely, and combining a domain `target` with `ports` is rejected. Docker, Kubernetes, and Fast Sandbox backends all enforce `ports` rules; a targetless `ports` rule matches direct IP connections only, so under a deny-default policy hostname traffic still needs a domain rule alongside it.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "python:3.11",
  networkPolicy: {
    defaultAction: "deny",
    egress: [{ action: "allow", ports: [443, 8443] }],
  },
});
```

### 3. Runtime Egress Policy Updates

Runtime egress reads and patches go directly to the sandbox egress sidecar. The SDK first resolves the sandbox endpoint on port `18080`, then calls the sidecar `/policy` API.

Patch uses merge semantics:
- Incoming rules take priority over existing rules with the same `target`.
- Existing rules for other targets remain unchanged.
- Within a single patch payload, the first rule for a `target` wins.
- The current `defaultAction` is preserved.

```ts
const policy = await sandbox.getEgressPolicy();

await sandbox.patchEgressRules([
  { action: "allow", target: "www.github.com" },
  { action: "deny", target: "pypi.org" },
]);
```

### 4. Credential Vault

Credential Vault injects outbound credentials from the egress sidecar while keeping real secrets out of sandbox environment variables, commands, files, and logs. Create the sandbox with `credentialProxy` enabled, then write credentials and bindings through `sandbox.credentialVault`.

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "python:3.11",
  networkPolicy: {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "api.example.com" }],
  },
  credentialProxy: { enabled: true },
});

await sandbox.credentialVault.create({
  credentials: [{ name: "api-token", source: { value: "<token>" } }],
  bindings: [
    {
      name: "api-token",
      match: {
        schemes: ["https"],
        hosts: ["api.example.com"],
        paths: ["/v1/*"],
      },
      auth: { type: "apiKey", name: "x-api-key", credential: "api-token" },
    },
  ],
});
```

#### Exchange-sourced credentials (OSEP-0025)

Exchange-sourced credentials carry no local material: the egress resolves header sets per request from a header-resolver endpoint, and bindings reference them through the typeless exchange auth form — `{ credential }` with no `type` (the static-only fields are compile errors in that form).

```ts
await sandbox.credentialVault.create({
  credentials: [
    {
      name: "spi-signer",
      source: { type: "exchange", endpoint: "unix:///run/spi/spi.sock" },
    },
  ],
  bindings: [
    {
      name: "internal-api",
      match: { hosts: ["*.internal.example.com"] },
      auth: { credential: "spi-signer" },
    },
  ],
});
```

See [Credential Vault](https://github.com/opensandbox-group/OpenSandbox/blob/main/docs/guides/credential-vault.md) for auth types, binding guidance, and Git/curl examples.

### 5. Resource cleanup

Both `Sandbox` and `SandboxManager` own a scoped HTTP agent when running on Node.js so you can safely reuse the same `ConnectionConfig`. Once you are finished interacting with the sandbox or administration APIs, call `sandbox.close()` / `manager.close()` to release the underlying agent.

## Browser Notes

- The SDK can run in browsers, but **streaming file uploads are Node-only**.
- If you pass `ReadableStream` or `AsyncIterable` for `writeFiles`, the browser will fall back to **buffering in memory** before upload.
- Reason: browsers do not support streaming `multipart/form-data` bodies with custom boundaries (required by the execd upload API).
- Redirects: same-origin redirects keep request headers, while cross-origin redirects drop `OPEN-SANDBOX-*` / `OPENSANDBOX-*` headers and the endpoint-issued `X-EXECD-ACCESS-TOKEN` (plus `Authorization`, `Cookie`, and `Proxy-Authorization`) so credentials are never replayed. File uploads never follow redirects. Browsers cannot inspect a manual redirect target, so a request carrying protected headers fails closed when a redirect is received; Node.js is unaffected. See [Browser Compatibility](../../../docs/sdks/javascript.md#browser-compatibility).
