---
title: JavaScript/TypeScript SDK
description: Create and manage OpenSandbox environments, stream command output, transfer files, and configure policies in Node.js and TypeScript.
---

# JavaScript / TypeScript SDK

The `@alibaba-group/opensandbox` package provides a modern TypeScript-first client for Node.js 20+ (and browser environments via `fetch`) covering sandbox lifecycle, streaming commands, file transfers, egress policies, Credential Vault, and Client Pool.

## Installation

::: code-group

```bash [npm]
npm install @alibaba-group/opensandbox
```

```bash [pnpm]
pnpm add @alibaba-group/opensandbox
```

```bash [yarn]
yarn add @alibaba-group/opensandbox
```

:::

## Quick Start

```ts
import { ConnectionConfig, Sandbox, SandboxException } from "@alibaba-group/opensandbox";

const config = new ConnectionConfig({
  domain: "localhost:8080",
  apiKey: "your-api-key", // or set OPEN_SANDBOX_API_KEY
});

try {
  const sandbox = await Sandbox.create({
    connectionConfig: config,
    image: "ubuntu:24.04",
    timeoutSeconds: 600,
  });

  try {
    const execution = await sandbox.commands.run("echo 'Hello Sandbox!'");
    console.log(execution.logs.stdout[0]?.text);
  } finally {
    try {
      await sandbox.kill();
    } finally {
      await sandbox.close();
    }
  }
} catch (err) {
  if (err instanceof SandboxException) {
    console.error(`Sandbox Error [${err.error.code}]: ${err.error.message ?? ""} (requestId=${err.requestId ?? "N/A"})`);
  } else {
    throw err;
  }
}
```

::: info Resource Cleanup
On Node.js, each `Sandbox` and `SandboxManager` allocates an isolated `undici` keep-alive pool. Always call `sandbox.kill()` to terminate the remote workload and `sandbox.close()` (or `manager.close()`) to release local sockets.
:::

## Core Operations

### Lifecycle, Pause/Resume & Endpoints

```ts
// 1. Inspect and renew TTL (expiresAt = now + seconds; pass timeoutSeconds: null at create to disable TTL)
await sandbox.renew(30 * 60);
const info = await sandbox.getInfo();
console.log(info.status.state, info.expiresAt);

// 2. Resolve an application port endpoint (always forward endpoint.headers)
const endpoint = await sandbox.getEndpoint(8080); // host:port(/path) without scheme
const url = await sandbox.getEndpointUrl(8080);   // ready-to-use http(s):// URL

// 3. Pause and resume (see /guides/pause-resume for supported runtimes)
await sandbox.pause();
while ((await sandbox.getInfo()).status.state !== "Paused") {
  await new Promise((r) => setTimeout(r, 1000));
}
const resumed = await sandbox.resume(); // returns a fresh handle; close both handles when finished

// 4. Attach to an existing running sandbox by ID
const attached = await Sandbox.connect({ sandboxId: sandbox.id, connectionConfig: config });
await attached.close();
```

To wait for a custom HTTP service inside the sandbox during `Sandbox.create()`, pass `healthCheck`:

```ts
const web = await Sandbox.create({
  connectionConfig: config,
  image: "nginx:latest",
  entrypoint: ["nginx", "-g", "daemon off;"],
  healthCheck: async (sbx) => {
    const ep = await sbx.getEndpoint(80);
    const targetUrl = await sbx.getEndpointUrl(80);
    try {
      const res = await fetch(targetUrl, { headers: ep.headers, signal: AbortSignal.timeout(2000) });
      await res.body?.cancel();
      return res.status === 200;
    } catch {
      return false;
    }
  },
});
```

### Command Execution, Sessions & Streaming

```ts
import type { ExecutionHandlers } from "@alibaba-group/opensandbox";

// 1. Real-time streaming callbacks
const handlers: ExecutionHandlers = {
  onStdout: (m) => process.stdout.write(m.text),
  onStderr: (m) => process.stderr.write(m.text),
  onExecutionComplete: (c) => console.log(`Finished in ${c.executionTimeMs}ms`),
};
await sandbox.commands.run('for i in 1 2 3; do echo "step-$i"; sleep 0.2; done', undefined, handlers);

// 2. Direct argv execution (bypasses shell parsing for untrusted arguments)
await sandbox.commands.run(["printf", "%s\n", "$HOME", "hello world"]);

// 3. Persistent environment variables & stateful Bash sessions
await sandbox.commands.setEnv("APP_ENV", "staging");
const sessionId = await sandbox.commands.createSession({ workingDirectory: "/tmp" });
try {
  await sandbox.commands.runInSession(sessionId, "export STEP=1");
  const res = await sandbox.commands.runInSession(sessionId, 'echo "$APP_ENV:$STEP $(pwd)"');
  console.log(res.logs.stdout.map((m) => m.text).join(""));
} finally {
  await sandbox.commands.deleteSession(sessionId);
}

// 4. Background commands with paged cursor log polling
const bg = await sandbox.commands.run("node long_job.js", { background: true, timeoutSeconds: 300 });
let cursor = 0;
while (true) {
  const status = await sandbox.commands.getCommandStatus(bg.id!);
  while (true) {
    const page = await sandbox.commands.getBackgroundCommandLogs(bg.id!, cursor);
    if (!page.content || page.cursor == null || page.cursor === cursor) break;
    process.stdout.write(page.content);
    cursor = page.cursor;
  }
  if (status.running === false) break;
  await new Promise((r) => setTimeout(r, 500));
}
```

Pass `cancelOnDisconnect: true` in `RunCommandOpts` to cancel a foreground command when the HTTP/SSE client disconnects (background commands stay detached). Only foreground `/command` and `/code` executions honor the flag; `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

For mount- and user-namespace isolation inside a sandbox, see [Isolation Sessions](/guides/isolation-sessions).

### File Operations & Volumes

```ts
// Create directories, write, read, list, search, and delete
await sandbox.files.createDirectories([{ path: "/tmp/demo", mode: 755 }]);
await sandbox.files.writeFiles([{ path: "/tmp/demo/hello.txt", data: "Hello World", mode: 644 }]);

console.log(await sandbox.files.readFile("/tmp/demo/hello.txt"));
const entries = await sandbox.files.listDirectory({ path: "/tmp/demo", depth: 1 });
const matches = await sandbox.files.search({ path: "/tmp/demo", pattern: "*.txt" });
await sandbox.files.deleteDirectories(["/tmp/demo"]);

// Run file operations as a specific Linux UID/GID
const userFiles = sandbox.filesWithIdentity(1001, 1001);

// Watch a directory. Events start with init; after an overflow, rescan.
// Iteration ends when the directory is removed or moved. A stream that is
// cut off throws FILESYSTEM_WATCH_INTERRUPTED: rescan and watch again.
for await (const event of sandbox.files.watch!("/workspace", { recursive: true })) {
  console.log(event.type, event.path, event.newPath);
}
```

For binary data, pass `Uint8Array` to `writeFiles` and download with `readBytes`, `readBytesStream`, or `readBytesDetailed` (with `{ range: "bytes=0-1023" }`). For large files, pass a stream such as `fs.createReadStream(path)`. Don't set an encoding on it: text chunks are always written as UTF-8, so `"latin1"` or `"base64"` would change the file. To mount `host`, `pvc`, or `ossfs` storage at creation time, pass `volumes` to `Sandbox.create()`.

### Administration & Metrics (`SandboxManager`)

```ts
import { SandboxManager } from "@alibaba-group/opensandbox";

// Live CPU & memory usage from execd
const metrics = await sandbox.getMetrics();

// Control-plane listing & diagnostics without connecting to execd
const manager = SandboxManager.create({ connectionConfig: config });
try {
  const list = await manager.listSandboxInfos({ states: ["Running"], pageSize: 20, page: 1 });
  console.log(list.items.map((s) => s.id));
} finally {
  await manager.close();
}
```

## Advanced Workflows

### Snapshots, Templates & Metadata

| Task | Method | Guide |
| --- | --- | --- |
| Create snapshot (`"full"` or `"rootfsOnly"`) | `manager.createSnapshot(sandboxId, { name, mode })` | [Pause & Resume](/guides/pause-resume), [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) |
| Inspect / list / delete snapshots | `manager.getSnapshot`, `listSnapshots`, `deleteSnapshot` | — |
| Restore from snapshot | `Sandbox.create({ snapshotId, connectionConfig })` | — |
| Build & manage Fast Sandbox templates | `manager.createTemplate`, `getTemplate`, `listTemplates`, `deleteTemplate` | [OCI Templates](/guides/oci-templates) |
| Create from `Succeeded` template | `Sandbox.createFromTemplate({ templateId, timeoutSeconds, connectionConfig })` | — |
| Update or delete metadata (`null` deletes) | `sandbox.patchMetadata({ team: "ai", old: null })` | [Configuration](/getting-started/configuration#updating-kubernetes-pod-labels-from-metadata) |

```ts
// Create a snapshot, wait for Ready, and restore
let snap = await manager.createSnapshot(sandbox.id, { name: "workspace-v1", mode: "rootfsOnly" });
while (!["Ready", "Failed"].includes((snap = await manager.getSnapshot(snap.id)).status.state)) {
  await new Promise((r) => setTimeout(r, 2000));
}
const restored = await Sandbox.create({ snapshotId: snap.id, connectionConfig: config });

// Or boot from a pre-built Fast Sandbox template (timeoutSeconds is required)
const templated = await Sandbox.createFromTemplate({
  templateId: "tpl-node-agent",
  timeoutSeconds: 1800,
  connectionConfig: config,
});
```

### Lifecycle Hooks, Idle & Renewal Policies

Configure startup/periodic commands ([Lifecycle Hooks](/guides/lifecycle-hooks), Kubernetes containers) and traffic-driven TTL extension ([Renew-on-Access](/guides/renew-on-access), Docker and Kubernetes containers) via `lifecycle` on `Sandbox.create()`, or configure idle auto-pause ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake), Fast Sandbox only) via `idlePolicy` on `Sandbox.createFromTemplate()`:

```ts
// Kubernetes container sandbox: pre-start/periodic hooks + renew-on-access
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu:24.04",
  timeoutSeconds: 14400,
  lifecycle: {
    preStart: { command: ["sh", "-c", "echo init > /tmp/ready"], timeoutSeconds: 120 },
    periodic: [{ name: "heartbeat", schedule: "@every 5m", command: ["date"] }],
    renewalPolicy: { extendSeconds: 3600 },
  },
});

// Fast Sandbox template: auto-pause & wake-on-access
const fsb = await Sandbox.createFromTemplate({
  connectionConfig: config,
  templateId: "tpl-node-agent",
  timeoutSeconds: 14400,
  idlePolicy: { idleTimeoutSeconds: 300, onIdle: "pause", wakeOnAccess: true },
});
```

When calling a paused sandbox enabled for wake-on-access, the SDK automatically retries `503` responses marked `OpenSandbox-Wake: expired` (up to 5 attempts / 60s across HTTP and SSE stream connections; tunable via `wakeRetryEnabled`, `wakeMaxAttempts`, and `wakeOverallDeadlineSeconds` on `ConnectionConfig`), throwing `SandboxWakeTimeoutException` if the budget expires.

### Network Policy & Credential Vault

Enforce outbound FQDN/CIDR rules ([Sandbox Network Security](/guides/network-security)) and inject secrets at the egress proxy without exposing tokens inside the sandbox ([Credential Vault](/guides/credential-vault)):

```ts
const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "node:20",
  networkPolicy: {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "api.example.com" }],
  },
  credentialProxy: { enabled: true },
});

await sandbox.credentialVault.create({
  credentials: [{ name: "api-token", source: { value: "<secret-token>" } }],
  bindings: [
    {
      name: "api-token",
      match: { schemes: ["https"], hosts: ["api.example.com"], paths: ["/v1/*"] },
      auth: { type: "apiKey", name: "x-api-key", credential: "api-token" },
    },
  ],
});

// Merge updated egress rules at runtime
await sandbox.patchEgressRules([{ action: "allow", target: "registry.npmjs.org" }]);
```

### Client Pool & Observability

Use `SandboxPool` (with in-memory storage or `@alibaba-group/opensandbox/pool-redis`) to maintain a ready buffer of sandboxes — see [Client Pool](/guides/client-pool) and [SDK Observability](/sdks/observability).

## Configuration & Browser Notes

### `ConnectionConfig`

| Parameter | Default | Env Fallback | Description |
| --- | --- | --- | --- |
| `domain` | `"localhost:8080"` | `OPEN_SANDBOX_DOMAIN` | Server `host[:port]` |
| `apiKey` | `undefined` | `OPEN_SANDBOX_API_KEY` | Lifecycle API key (`OPEN-SANDBOX-API-KEY`) |
| `protocol` | `"http"` | — | `"http"` or `"https"` |
| `requestTimeoutSeconds` | `30` | — | Response-header timeout (does not cut off active streaming/upload progress) |
| `headers` | `{}` | — | Extra headers (OpenSandbox auth headers are stripped on cross-origin redirects) |
| `debug` | `false` | — | Log outgoing HTTP calls (redacting auth tokens) |
| `enableTracing` | `false` | — | Emit OpenTelemetry spans during [pool warmup](/sdks/observability#pool-warmup-tracing) |
| `disableMetrics` | `false` | `OPENSANDBOX_DISABLE_METRICS` | Opt out of [create-latency reporting](/sdks/observability#creation-metrics) |
| `retryPolicy` | `new RetryPolicy()` | — | Automatic retry policy for non-streaming requests (separate from the wake-on-access retry, which `wakeRetryEnabled` controls) |

By default, `new RetryPolicy()` retries idempotent requests (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`) up to 3 times with decorrelated-jitter backoff on `429`, `502`, `503`, and transport errors. `POST` and `PATCH` retry only pre-send connection failures, before any bytes are written. Each attempt gets its own `requestTimeoutSeconds`; set `overallDeadlineSeconds` to bound the attempts together. Opt out for fast-fail behavior with `RetryPolicy.disabled()`:

```ts
import { ConnectionConfig, RetryPolicy } from "@alibaba-group/opensandbox";

const fastFailConfig = new ConnectionConfig({
  domain: "localhost:8080",
  retryPolicy: RetryPolicy.disabled(),
});
```

### `Sandbox.create()` Options

| Parameter | Default | Description |
| --- | --- | --- |
| `image` / `snapshotId` | — | Container image or snapshot ID (omit both only for `extensions: { poolRef: "..." }`) |
| `timeoutSeconds` | `600` | Sandbox TTL in seconds (`null` disables automatic expiration) |
| `entrypoint` | `["tail", "-f", "/dev/null"]` | Workload entrypoint command array |
| `resource` / `resourceRequests` | `{ cpu: "1", memory: "2Gi" }` / — | Resource limits and optional Kubernetes requests |
| `env` / `metadata` | `{}` / `{}` | Environment variables and custom labels (`opensandbox.io/*` is reserved) |
| `volumes` | — | `host`, `pvc`, or `ossfs` volume mounts |
| `networkPolicy` / `credentialProxy` | — | Outbound egress policy and Credential Vault proxy toggle |
| `lifecycle` | — | `preStart`, `periodic`, `idlePolicy`, and `renewalPolicy` |
| `secureAccess` | `false` | Request [Secure Access](/guides/secure-access) endpoint credentials on Kubernetes |
| `readyTimeoutSeconds` / `skipHealthCheck` | `30` / `false` | Readiness wait budget and health-probe toggle |
| `extensions` | `{}` | Provider extensions (e.g. `{ poolRef: "node-pool" }`) |

### Browser Compatibility

- **Uploads buffer in memory**: Browsers cannot stream `multipart/form-data` bodies with custom boundaries, so passing a `ReadableStream` or `AsyncIterable` to `writeFiles` in a browser buffers the payload in memory before sending.
- **Redirects fail closed**: Because browser `fetch` hides `redirect: "manual"` targets, redirected requests carrying protected OpenSandbox credentials throw `SandboxApiException` rather than risking cross-origin credential leakage.
