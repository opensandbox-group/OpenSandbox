---
title: Kotlin/Java SDK
description: Create and manage OpenSandbox environments, run streaming commands, transfer files, and configure policies from Java 11+ and Kotlin.
---

# Kotlin / Java SDK

The `com.alibaba.opensandbox:sandbox` module provides an idiomatic synchronous JVM client usable seamlessly from both **Java 11+** and **Kotlin**.

## Installation

Replace `{latest_version}` with a published release from [GitHub Releases](https://github.com/opensandbox-group/OpenSandbox/releases). Use `sandbox-bom` when combining modules such as `sandbox` and `sandbox-pool-redis`.

::: code-group

```kotlin [Gradle (Kotlin DSL)]
dependencies {
    implementation(platform("com.alibaba.opensandbox:sandbox-bom:{latest_version}"))
    implementation("com.alibaba.opensandbox:sandbox")
}
```

```xml [Maven]
<dependency>
    <groupId>com.alibaba.opensandbox</groupId>
    <artifactId>sandbox</artifactId>
    <version>{latest_version}</version>
</dependency>
```

:::

## Quick Start

::: code-group

```java [Java]
import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig;
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution;

public class QuickStart {
    public static void main(String[] args) {
        ConnectionConfig config = ConnectionConfig.builder()
            .domain("localhost:8080")
            .apiKey("your-api-key") // or set OPEN_SANDBOX_API_KEY
            .build();

        try (Sandbox sandbox = Sandbox.builder()
                .connectionConfig(config)
                .image("ubuntu:24.04")
                .build()) {
            try {
                Execution execution = sandbox.commands().run("echo 'Hello Sandbox!'");
                System.out.println(execution.getLogs().getStdout().get(0).getText());
            } finally {
                sandbox.kill();
            }
        } catch (SandboxException e) {
            System.err.println("Sandbox Error [" + e.getError().getCode() + "]: "
                + e.getError().getMessage() + " (requestId=" + e.getRequestId() + ")");
        }
    }
}
```

```kotlin [Kotlin]
import com.alibaba.opensandbox.sandbox.Sandbox
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig

fun main() {
    val config = ConnectionConfig.builder()
        .domain("localhost:8080")
        .apiKey("your-api-key")
        .build()

    Sandbox.builder().connectionConfig(config).image("ubuntu:24.04").build().use { sandbox ->
        try {
            val result = sandbox.commands().run("echo 'Hello Sandbox!'")
            result.logs.stdout.forEach { print(it.text) }
        } finally {
            sandbox.kill()
        }
    }
}
```

:::

::: info `try-with-resources` / `use` vs. `kill()`
Closing a `Sandbox` releases its local OkHttp client resources only; call `sandbox.kill()` in a `finally` block to terminate the remote sandbox.
:::

## Core Operations

### Lifecycle, Pause/Resume & Endpoints

```java
import java.time.Duration;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.*;

// 1. Renew and inspect (expiresAt = now + duration; pass .timeout(null) on builder to disable TTL)
sandbox.renew(Duration.ofMinutes(30));
SandboxInfo info = sandbox.getInfo();

// 2. Resolve an application port endpoint (always forward endpoint.getHeaders())
SandboxEndpoint endpoint = sandbox.getEndpoint(8080);

// 3. Pause and resume (see /guides/pause-resume for supported runtimes)
sandbox.pause();
while (!SandboxState.PAUSED.equals(sandbox.getInfo().getStatus().getState())) {
    Thread.sleep(1000);
}
try (Sandbox resumed = Sandbox.resumer()
        .sandboxId(sandbox.getId())
        .connectionConfig(config)
        .resume()) {
    System.out.println(resumed.getInfo().getStatus().getState());
}

// 4. Attach to an existing running sandbox by ID
try (Sandbox attached = Sandbox.connector().sandboxId(sandbox.getId()).connectionConfig(config).connect()) {
    System.out.println(attached.getId());
}
```

To wait for a custom service inside the sandbox during `Sandbox.builder()...build()`, pass `.healthCheck(sbx -> ...)` (configure explicit connect/read timeouts inside your HTTP check).

### Command Execution, Sessions & Streaming

```java
import java.time.Duration;
import java.util.List;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.*;

// 1. Real-time streaming callbacks
ExecutionHandlers handlers = ExecutionHandlers.builder()
    .onStdout(msg -> System.out.print(msg.getText()))
    .onStderr(msg -> System.err.print(msg.getText()))
    .onExecutionComplete(done -> System.out.println("Done in " + done.getExecutionTimeInMillis() + "ms"))
    .build();

sandbox.commands().run(RunCommandRequest.builder()
    .command("for i in 1 2 3; do echo step-$i; sleep 0.2; done")
    .handlers(handlers)
    .build());

// 2. Direct argv execution (bypasses shell parsing for untrusted arguments)
sandbox.commands().run(RunCommandRequest.builder()
    .argv(List.of("printf", "%s\n", "$HOME", "hello world"))
    .build());

// 3. Persistent environment variables & stateful Bash sessions
sandbox.commands().setEnv("APP_ENV", "staging");
String sessionId = sandbox.commands().createSession("/tmp");
try {
    sandbox.commands().runInSession(sessionId, RunInSessionRequest.builder().command("export STEP=1").build());
    Execution res = sandbox.commands().runInSession(sessionId,
        RunInSessionRequest.builder().command("echo \"$APP_ENV:$STEP $(pwd)\"").build());
    res.getLogs().getStdout().forEach(m -> System.out.print(m.getText()));
} finally {
    sandbox.commands().deleteSession(sessionId);
}

// 4. Background commands with paged cursor log polling
Execution bg = sandbox.commands().run(RunCommandRequest.builder()
    .command("java -jar batch-job.jar")
    .background(true)
    .timeout(Duration.ofMinutes(5))
    .build());

Long cursor = 0L;
while (true) {
    CommandStatus status = sandbox.commands().getCommandStatus(bg.getId());
    while (true) {
        CommandLogs page = sandbox.commands().getBackgroundCommandLogs(bg.getId(), cursor);
        Long next = page.getCursor() != null ? page.getCursor() : cursor;
        if (page.getContent().isEmpty() || next.equals(cursor)) break;
        System.out.print(page.getContent());
        cursor = next;
    }
    if (Boolean.FALSE.equals(status.getRunning())) break;
    Thread.sleep(500);
}
```

Set `.cancelOnDisconnect(true)` on `RunCommandRequest` (or the code-interpreter `RunCodeRequest`) to cancel a foreground execution when the HTTP/SSE client disconnects (background commands stay detached). Only foreground `/command` and `/code` executions honor the flag; `/session/run` and isolated `/run` ignore it, older execd versions ignore the unknown field, and the disconnect must reach execd (an intermediate proxy may keep the stream open).

For mount- and user-namespace isolation inside a sandbox, see [Isolation Sessions](/guides/isolation-sessions).

### File Operations

```java
import java.util.List;
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.*;

// Write, read, list, search, and delete
sandbox.files().write(List.of(
    WriteEntry.builder().path("/tmp/hello.txt").data("Hello World").mode(644).build()
));
String content = sandbox.files().readFile("/tmp/hello.txt", "UTF-8", null);

sandbox.files().listDirectory("/tmp").forEach(e -> System.out.println(e.getPath()));
List<EntryInfo> matches = sandbox.files().search(
    SearchEntry.builder().path("/tmp").pattern("*.txt").build()
);
sandbox.files().deleteFiles(List.of("/tmp/hello.txt"));

// Run file operations as a specific Linux UID/GID
var userFiles = sandbox.filesWithIdentity(1001, 1001);
```

*(For HTTP status and `Content-Range` metadata on partial downloads, use `readByteArrayDetailed` or `readStreamDetailed` inside `try-with-resources`.)*

To follow changes under a directory, `watch` returns once the watch is live and calls the handler for each event on a background thread. `await()` returns when the directory itself is removed or moved away, and throws when execd reports an error or the stream breaks. A watch is never resumed, so after it ends, rescan and watch again.

```java
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WatchOptions;
import com.alibaba.opensandbox.sandbox.domain.services.FilesystemWatch;

try (FilesystemWatch watch = sandbox.files().watch(
        "/workspace",
        WatchOptions.builder().recursive(true).build(),
        event -> System.out.println(event.getType() + " " + event.getPath()))) {
    watch.await();
}
```

### Administration & Metrics (`SandboxManager`)

```java
import com.alibaba.opensandbox.sandbox.SandboxManager;

// Live CPU & memory usage from execd
var metrics = sandbox.getMetrics();

// Control-plane listing & diagnostics without connecting to execd
try (SandboxManager manager = SandboxManager.builder().connectionConfig(config).build()) {
    PagedSandboxInfos page = manager.listSandboxInfos(
        SandboxFilter.builder().states(SandboxState.RUNNING).pageSize(20).page(1).build()
    );
    page.getSandboxInfos().forEach(s -> System.out.println(s.getId()));
}
```

## Advanced Workflows

### Snapshots, Templates & Metadata

| Task | Method | Guide |
| --- | --- | --- |
| Create snapshot (`FULL` or `ROOTFS_ONLY`) | `sandbox.createSnapshot(name, mode)` + `manager.waitForSnapshotReady(id, timeout)` | [Pause & Resume](/guides/pause-resume), [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) |
| Inspect / list / delete snapshots | `manager.getSnapshot`, `listSnapshots`, `deleteSnapshot` | — |
| Restore from snapshot | `Sandbox.builder().snapshotId(id).connectionConfig(config).build()` | — |
| Build & manage Fast Sandbox templates | `manager.createTemplate`, `getTemplate`, `listTemplates`, `deleteTemplate` | [OCI Templates](/guides/oci-templates) |
| Create from `SUCCEEDED` template | `Sandbox.fromTemplate().templateId(id).timeout(...).connectionConfig(config).create()` | — |
| Update or delete metadata (`null` deletes) | `sandbox.patchMetadata(mapWithNullableValues)` | [Configuration](/getting-started/configuration#updating-kubernetes-pod-labels-from-metadata) |

```java
import java.time.Duration;
import java.util.HashMap;
import java.util.Map;

try (SandboxManager manager = SandboxManager.builder().connectionConfig(config).build()) {
    // 1. Create a snapshot, wait for Ready, and restore
    SnapshotInfo snap = sandbox.createSnapshot("workspace-v1", SnapshotMode.ROOTFS_ONLY);
    manager.waitForSnapshotReady(snap.getId(), Duration.ofMinutes(15));

    try (Sandbox restored = Sandbox.builder().snapshotId(snap.getId()).connectionConfig(config).build()) {
        try { System.out.println(restored.getId()); } finally { restored.kill(); }
    }

    // 2. Or boot from a published Fast Sandbox template (timeout is required)
    try (Sandbox templated = Sandbox.fromTemplate()
            .connectionConfig(config)
            .templateId("tpl-jvm-agent")
            .timeout(Duration.ofMinutes(30))
            .create()) {
        try { System.out.println(templated.getOrigin()); } finally { templated.kill(); }
    }
}

// 3. Patch metadata (use HashMap so null deletion values are allowed)
Map<String, String> patch = new HashMap<>();
patch.put("team", "ai");
patch.put("obsolete-key", null);
sandbox.patchMetadata(patch);
```

### Lifecycle Hooks, Idle & Renewal Policies

Configure startup/periodic commands ([Lifecycle Hooks](/guides/lifecycle-hooks), Kubernetes containers) and traffic-driven TTL extension ([Renew-on-Access](/guides/renew-on-access), Docker and Kubernetes containers) via `SandboxLifecycle` on `Sandbox.builder()`, or configure idle auto-pause ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake), Fast Sandbox only) via `idlePolicy` on `Sandbox.fromTemplate()`:

```kotlin
// Kubernetes container sandbox: pre-start/periodic hooks + renew-on-access
val sandbox = Sandbox.builder()
    .connectionConfig(config)
    .image("ubuntu:24.04")
    .timeout(Duration.ofHours(4))
    .lifecycle(
        SandboxLifecycle.builder()
            .preStart(LifecycleHook.builder().command("sh", "-c", "echo init > /tmp/ready").timeoutSeconds(120).build())
            .periodic(PeriodicLifecycleHook.builder().name("heartbeat").schedule("@every 5m").command("date").build())
            .renewalPolicy { extendSeconds(3600) }
            .build()
    )
    .build()

// Fast Sandbox template: auto-pause & wake-on-access
val fsb = Sandbox.fromTemplate()
    .connectionConfig(config)
    .templateId("tpl-jvm-agent")
    .timeout(Duration.ofHours(4))
    .idlePolicy(
        IdlePolicy.builder()
            .idleTimeoutSeconds(300)
            .onIdle(OnIdleAction.PAUSE)
            .wakeOnAccess(true)
            .build()
    )
    .create()
```

When calling a paused sandbox enabled for wake-on-access, the retry interceptor automatically resends requests receiving `503` with `OpenSandbox-Wake: expired` + `Retry-After` (default 5 attempts / 60s), throwing `SandboxWakeTimeoutException` if the budget expires.

### Network Policy & Credential Vault

Enforce outbound FQDN/CIDR rules ([Sandbox Network Security](/guides/network-security)) and inject secrets at the egress proxy without exposing tokens inside the sandbox ([Credential Vault](/guides/credential-vault)):

```java
Sandbox secured = Sandbox.builder()
    .connectionConfig(config)
    .image("eclipse-temurin:21")
    .networkPolicy(NetworkPolicy.builder()
        .defaultAction(NetworkPolicy.DefaultAction.DENY)
        .addEgress(NetworkRule.builder().action(NetworkRule.Action.ALLOW).target("api.example.com").build())
        .build())
    .credentialProxyEnabled(true)
    .build();

secured.credentialVault().create(CredentialVaultCreateRequest.builder()
    .credentials(List.of(Credential.builder().name("api-token").inlineSource("<secret-token>").build()))
    .bindings(List.of(CredentialBinding.builder()
        .name("api-token")
        .match(CredentialMatch.builder()
            .schemes(CredentialMatch.Scheme.HTTPS)
            .hosts("api.example.com")
            .paths("/v1/*")
            .build())
        .auth(CredentialAuth.apiKey("x-api-key", "api-token"))
        .build()))
    .build());

// Merge updated egress rules at runtime
secured.patchEgressRules(List.of(
    NetworkRule.builder().action(NetworkRule.Action.ALLOW).target("repo.maven.apache.org").build()
));
```

### Client Pool & Observability

Use `SandboxPool` with `InMemoryPoolStateStore` or the `com.alibaba.opensandbox:sandbox-pool-redis` Jedis module — see [Client Pool](/guides/client-pool) and [SDK Observability](/sdks/observability).

## Configuration & Retries

### `ConnectionConfig`

When creating many `Sandbox` instances in one JVM, inject a shared OkHttp `ConnectionPool` to reuse sockets across clients.

| Parameter | Default | Env Fallback | Description |
| --- | --- | --- | --- |
| `domain` | `"localhost:8080"` | `OPEN_SANDBOX_DOMAIN` | Server `host[:port]` |
| `apiKey` | `null` | `OPEN_SANDBOX_API_KEY` | Lifecycle API key (`OPEN-SANDBOX-API-KEY`) |
| `protocol` | `"http"` | — | `"http"` or `"https"` |
| `requestTimeout` | `30s` | — | Per-phase transport timeout (does not cut off active upload/download progress) |
| `headers` | `{}` | — | Extra headers (OpenSandbox auth headers are stripped on cross-origin redirects) |
| `connectionPool` | Per-instance | — | Shared `okhttp3.ConnectionPool` |
| `retryPolicy` | `RetryPolicy()` | — | Automatic retry policy; streaming requests only get its wake retry |
| `enableTracing` | `false` | — | Emit OpenTelemetry spans + SLF4J MDC during [pool warmup](/sdks/observability#pool-warmup-tracing) |
| `disableMetrics` | `false` | `OPENSANDBOX_DISABLE_METRICS` | Opt out of [create-latency reporting](/sdks/observability#creation-metrics) |

The tenant API key is never sent to a sandbox that the client connects to directly: requests to a sandbox's own services (commands, files, metrics, network policy) drop `OPEN-SANDBOX-API-KEY`, including a key supplied through `headers`. Only the deprecated server-proxy mode attaches the key to those requests, and there a key supplied through `headers` or by the endpoint still wins over `apiKey`, whatever its casing. A credential that belongs to the sandbox rather than to the server, such as the `X-EXECD-ACCESS-TOKEN` carried by the resolved endpoint, is not affected: only `OPEN-SANDBOX-API-KEY` is dropped.

### `Sandbox.builder()` Options

| Parameter | Default | Description |
| --- | --- | --- |
| `image` / `snapshotId` | — | Container image or snapshot ID (omit both only for `.extension("poolRef", "...")`) |
| `timeout` | `10m` | Sandbox TTL (`Duration`, or `null` to disable automatic expiration) |
| `entrypoint` | `["tail", "-f", "/dev/null"]` | Workload entrypoint command list |
| `resource` / `resourceRequests` | `{"cpu": "1", "memory": "2Gi"}` / — | Resource limits and optional Kubernetes requests |
| `env` / `metadata` | `{}` / `{}` | Environment variables and custom labels (`opensandbox.io/*` is reserved) |
| `volumes` | — | `host`, `pvc`, or `ossfs` volume mounts |
| `networkPolicy` / `credentialProxyEnabled` | — / `false` | Outbound egress policy and Credential Vault proxy toggle |
| `lifecycle` | — | `SandboxLifecycle` hooks, `idlePolicy`, and `renewalPolicy` |
| `secureAccess` | `false` | Request [Secure Access](/guides/secure-access) endpoint credentials on Kubernetes |
| `readyTimeout` | `30s` | Readiness wait budget |
| `extension` / `extensions` | `{}` | Provider extensions (e.g. `.extension("poolRef", "jvm-pool")`) |

### Automatic Retries

By default, `RetryPolicy()` retries idempotent methods (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`) up to 3 times on `429`, `502`, `503`, and pre-send network errors (`POST`/`PATCH` retry only pre-send connection failures; SSE streams disable generic replay). Disable SDK-level retries with `ConnectionConfig.builder().retryPolicy(RetryPolicy.disabled()).build()`.
