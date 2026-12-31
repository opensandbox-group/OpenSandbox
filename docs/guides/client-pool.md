---
title: Client Pool
description: Maintain a client-side buffer of pre-warmed sandboxes for low-latency acquisition in Python, TypeScript, Go, and Kotlin.
---

# Client Pool

The SDK **Client Pool** maintains a warm buffer of ready sandboxes on the server so `acquire()` returns an already-running sandbox immediately instead of paying creation latency on the request hot path.

Available in **Python** (async and sync), **TypeScript / JavaScript**, **Go**, and **Kotlin / Java** (not currently available in C#).

::: warning Experimental
The client pool API is experimental and may evolve across minor SDK releases. Pin your SDK version in production.
:::

## Core Model

- **Pools remote sandbox IDs, not local connections**: Idle entries store only pre-warmed `sandboxId` values and their expiration timestamps. Any worker sharing the pool's state store can call `acquire()`, while one leader lease holder replenishes the idle buffer up to `max_idle` in the background.
- **No `release()` — acquired sandboxes are yours to destroy**: Sandboxes are ephemeral. Once `acquire()` hands you a `Sandbox`, ownership transfers to your code and you must call `destroy()` (or `kill()` + `close()`) when finished. `max_idle` caps only the warm idle buffer, not total active sandboxes.

![Client pool architecture](../public/images/client-pool-architecture.svg)

## Quick Start

::: code-group

```python [Python (Async)]
from datetime import timedelta
from opensandbox import (
    AcquirePolicy,
    InMemoryAsyncPoolStateStore,
    PoolCreationSpec,
    SandboxPoolAsync,
)
from opensandbox.config import ConnectionConfig

async with SandboxPoolAsync(
    pool_name="demo-pool",
    owner_id="worker-1",
    max_idle=2,
    state_store=InMemoryAsyncPoolStateStore(),
    connection_config=ConnectionConfig(domain="localhost:8080"),
    creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
) as pool:
    sandbox = await pool.acquire(
        sandbox_timeout=timedelta(minutes=30),
        policy=AcquirePolicy.DIRECT_CREATE,
    )
    try:
        result = await sandbox.commands.run("echo pool-ok")
        print(result.logs.stdout[0].text)
    finally:
        await sandbox.destroy()
```

```python [Python (Sync)]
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
    state_store=InMemoryPoolStateStore(),
    connection_config=ConnectionConfigSync(domain="localhost:8080"),
    creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
)
pool.start()
try:
    sandbox = pool.acquire(
        sandbox_timeout=timedelta(minutes=30),
        policy=AcquirePolicy.DIRECT_CREATE,
    )
    try:
        result = sandbox.commands.run("echo pool-ok")
        print(result.logs.stdout[0].text)
    finally:
        sandbox.destroy()
finally:
    pool.shutdown(graceful=True)
```

```ts [TypeScript]
import { AcquirePolicy, SandboxPool } from "@alibaba-group/opensandbox";

const pool = SandboxPool.create({
  poolName: "demo-pool",
  maxIdle: 2,
  connectionConfig: { domain: "localhost:8080" },
  creationSpec: { image: "python:3.12" },
});

await pool.start();
try {
  const sandbox = await pool.acquire({
    sandboxTimeoutSeconds: 600,
    policy: AcquirePolicy.DIRECT_CREATE,
  });
  try {
    const result = await sandbox.commands.run("echo pool-ok");
    console.log(result.logs.stdout);
  } finally {
    try {
      await sandbox.kill();
    } finally {
      await sandbox.close();
    }
  }
} finally {
  await pool.shutdown(true);
}
```

```go [Go]
pool, err := opensandbox.NewSandboxPoolBuilder().
	PoolName("demo-pool").
	OwnerID("worker-1").
	MaxIdle(3).
	ConnectionConfig(opensandbox.ConnectionConfig{Domain: "localhost:8080"}).
	CreationSpec(opensandbox.PoolCreationSpec{Image: "ubuntu:22.04"}).
	StateStore(opensandbox.NewInMemoryPoolStateStore()).
	Build()
if err != nil {
	return err
}
if err := pool.Start(ctx); err != nil {
	return err
}
defer pool.Shutdown(context.Background(), true)

policy := opensandbox.AcquirePolicyDirectCreate
sb, err := pool.Acquire(ctx, opensandbox.AcquireOptions{
	SandboxTimeout: 10 * time.Minute,
	Policy:         &policy,
})
if err != nil {
	return err
}
defer sb.Close()
defer sb.Kill(context.Background())

result, err := sb.RunCommand(ctx, "echo pool-ok", nil)
```

```java [Kotlin / Java]
SandboxPool pool = SandboxPool.builder()
    .poolName("demo-pool")
    .ownerId("worker-1")
    .maxIdle(3)
    .stateStore(new InMemoryPoolStateStore())
    .connectionConfig(config)
    .creationSpec(PoolCreationSpec.builder()
        .image("ubuntu:22.04")
        .entrypoint(List.of("tail", "-f", "/dev/null"))
        .build())
    .build();

pool.start();
try {
    Sandbox sb = pool.acquire(Duration.ofMinutes(10), AcquirePolicy.DIRECT_CREATE);
    try {
        sb.commands().run("echo pool-ok");
    } finally {
        try {
            sb.kill();
        } finally {
            sb.close();
        }
    }
} finally {
    pool.shutdown(true);
}
```

:::

## Empty-Buffer Behavior (`AcquirePolicy`)

`start()` starts background replenishment without blocking until the buffer fills. `AcquirePolicy` controls what `acquire()` does when the idle buffer is empty or an idle candidate fails readiness checks:

| Policy | Idle Candidates Tried | Fallback When Exhausted |
|---|---|---|
| `DIRECT_CREATE` (default) | At most `1` | Create a fresh sandbox on demand |
| `FAIL_FAST` | At most `1` | Raise a pool-empty / acquire error immediately |
| `RETRY_NEXT_IDLE` | Up to `max_acquire_retries` (default `3` total attempts) | Raise a pool-empty / acquire error |
| `RETRY_NEXT_IDLE_THEN_CREATE` | Up to `max_acquire_retries` (default `3` total attempts) | Create a fresh sandbox on demand |

## Choosing a State Store

- **Single process (`InMemoryPoolStateStore` / `InMemoryAsyncPoolStateStore`)**: Suitable for local development and single-process services. Not shared across multi-worker processes (such as Gunicorn/Uvicorn workers) or Kubernetes Pod replicas.
- **Multi-process / distributed (Redis)**: Share one idle buffer and leader lock across workers using `RedisPoolStateStore` / `AsyncRedisPoolStateStore` (Python), `@alibaba-group/opensandbox/pool-redis` (TypeScript), `poolredis` (Go), or `sandbox-pool-redis` (Kotlin/Java). All peers in one logical pool must share the same `pool_name` and Redis `key_prefix`, and each process must have a unique `owner_id` (auto-generated by default).

```ts
import { createClient } from "redis";
import { RedisPoolStateStore } from "@alibaba-group/opensandbox/pool-redis";

const redis = createClient({ url: process.env.REDIS_URL });
await redis.connect();
const stateStore = new RedisPoolStateStore({
  client: redis,
  keyPrefix: "opensandbox:pool:prod",
});
```

### Use a Kubernetes Pool as the backend

On Kubernetes `BatchSandbox`, you can back an SDK client pool with a cluster-side pre-warmed Kubernetes `Pool` by setting `extensions.poolRef` in `PoolCreationSpec` (the Kubernetes `Pool` template defines the actual Pod image and any [pre-mounted shared PVCs](/examples/kubernetes-pvc-volume-mount#pool-mode-pre-mount-a-shared-pvc); leave per-sandbox `volumes` unset):

```python
from opensandbox import PoolCreationSpec

creation_spec = PoolCreationSpec(
    image="sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0",
    extensions={"poolRef": "shared-workspace-pool"},
)
```

## Configuration

Parameter names follow each language's casing (`snake_case` in Python, `camelCase` in TypeScript/Kotlin, builder methods in Go):

| Parameter | Python / TS / Kotlin Default | Go Default | Purpose |
|---|---|---|---|
| `pool_name` | Required | Required | Logical pool namespace shared across workers. |
| `max_idle` | Required (`>= 0`) | Required (`>= 0`) | Target size of the pre-warmed idle buffer. |
| `state_store` | Required in Py/Kotlin; in-memory in TS | In-memory | Backing store (`InMemory*` or `Redis*`). |
| `connection_config` | Required | Required | Connection settings for Lifecycle and `execd` APIs. |
| `creation_spec` | Required (optional in TS with `sandboxCreator`) | Optional with `SandboxCreator` | Default sandbox template (`image`, `resource`, `env`, `network_policy`, `credential_proxy`, `extensions`). |
| `sandbox_creator` | `null` | `null` | Custom factory overriding default creation (for example, to use snapshot restore or lifecycle hooks where `PoolCreationSpec` omits them). |
| `owner_id` | Auto (`pool-owner-<uuid>`) | Auto (`pool-owner-<host/pid>`) | Unique per-process leader-lock identity. |
| `idle_timeout` | `24h` | `24h` | Server-side TTL assigned to idle warm sandboxes. |
| `warmup_create_qps` | `10` | N/A | Max warmup creates admitted per ~1s leader tick. |
| `warmup_concurrency` | `128` | `max(1, ceil(max_idle * 0.2))` | Concurrent post-create readiness/preparer workers (in Go, also caps creates per tick). |
| `reconcile_interval` | Fixed ~`1s` | `30s` (configurable) | Background leader replenishment interval. |
| `warmup_ready_timeout` | `30s` | `30s` | Readiness timeout per warming sandbox (`warmup_health_check_polling_interval`: `500ms` in Py/TS/Kotlin, `200ms` in Go). |
| `warmup_health_check_initial_delay` | `0s` | N/A | Delay before the first warmup readiness poll. |
| `warmup_sandbox_preparer` | `null` | `null` | One-time setup callback run on each warmed sandbox before publishing it to the idle buffer (Py/TS/Kotlin also support `warmup_post_prepare_health_check`). |
| `acquire_ready_timeout` | `30s` | `30s` | Max readiness wait during `acquire()` (`200ms` poll interval; skip via `acquire_skip_health_check`). |
| `acquire_min_remaining_ttl` | `min(60s, idle_timeout / 2)` | `min(60s, idle_timeout / 2)` | Discard idle candidates too close to expiration. |
| `primary_lock_ttl` | `60s` | `60s` | Distributed leader lease TTL (keep higher than `warmup_ready_timeout` + preparer runtime). |
| `degraded_threshold` | `3` | `3` | Consecutive failures before `snapshot()` reports `DEGRADED` (Go additionally backs off replenishment). |
| `drain_timeout` | `30s` | `30s` | Max wait for in-flight work during graceful `shutdown`. |

Default `PoolCreationSpec` coverage differs slightly across SDKs: all four support resources, `networkPolicy`, and `credentialProxy`; TypeScript and Go additionally expose `snapshotId` directly on `PoolCreationSpec`, and TypeScript exposes `lifecycle` hooks. For any creation option not on `PoolCreationSpec`, supply a custom `sandbox_creator` (honoring the warmup context's `connection_config` and `skip_health_check`).

## Runtime Operations and Rolling Updates

- **Inspect & resize dynamically**: Use `snapshot()` and `snapshot_idle_entries()` for metrics/health (for OpenTelemetry warmup spans, see [SDK Observability](/sdks/observability#pool-warmup-tracing)), and `resize(max_idle)` to adjust buffer capacity on the fly (see [Scheduled Client Pool](/examples/client-pool-schedule)).
- **Flush idle entries**: `release_all_idle()` (or bounded parallel variants such as `release_all_idle_parallel(max_workers=50)` in Python, `releaseAllIdle(concurrency)` in TS/Kotlin, and `ReleaseAllIdleParallel(ctx, maxWorkers)` in Go) drains and kills current idle sandboxes after a transient upstream issue.
- **Rolling out a new sandbox template (`SandboxPoolManager.destroy`)**: Never mutate `creation_spec` in place under an existing distributed `pool_name`, because old replicas holding the leader lock during a rolling deploy can refill old-template sandboxes. Deploy the new version under a **new `pool_name`** (for example, `orders-v3`) and retire the old namespace with `SandboxPoolManager.destroy("orders-v2")`, which fences new replenishments, drains and kills remaining idle sandboxes, and writes a 7-day `DESTROYED` tombstone.
