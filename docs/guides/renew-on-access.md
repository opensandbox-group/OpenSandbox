---
title: Renew-on-Access
description: Extend active Docker and Kubernetes sandbox expiration automatically on proxied traffic via lifecycle.renewalPolicy.
---

# Renew-on-Access

Renew-on-access keeps active sandboxes alive without client-side heartbeat timers: whenever traffic reaches a sandbox through the **Ingress Gateway** or the **Server reverse proxy**, OpenSandbox extends `expiresAt` to `max(now + extendSeconds, current expiresAt)`. Idle sandboxes receive no renewals and expire on schedule.

Sandboxes that omit `lifecycle.renewalPolicy` never auto-renew, even when cluster switches are enabled.

## Backend Support

| Backend | Supported | Notes |
|---|---|---|
| **Docker** | Yes | Works out of the box with the Server reverse proxy (`use_server_proxy=True`), no Redis required. |
| **Kubernetes (`BatchSandbox` / Pod)** | Yes | Works with both standalone Pods and `extensions.poolRef` pooled allocations (via Ingress Gateway + Redis, or Server reverse proxy). |
| **Fast Sandbox (`fsb-`)** | No (`400 Bad Request`) | Not supported on Fast Sandbox; use [Auto-Pause & Wake-on-Access](/guides/auto-pause-wake) to reclaim idle compute and pass a longer `timeout` or call `renew` explicitly. |

Custom Kubernetes providers must set `expiration_field` for a versioned CRD update or implement `extend_expiration` atomically. Otherwise, the server rejects automatic renewals and leaves manual renewals available.

## Opt In a Sandbox (`renewalPolicy`)

Set `lifecycle.renewalPolicy.extendSeconds` (`300`–`86400` seconds, i.e., 5 minutes to 24 hours) when creating the sandbox:

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.models import RenewalPolicy, SandboxLifecycle

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    connection_config=config,
    timeout=timedelta(hours=1),
    lifecycle=SandboxLifecycle(
        renewal_policy=RenewalPolicy(extend_seconds=3600),
    ),
)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu:24.04",
  timeoutSeconds: 3600,
  lifecycle: {
    renewalPolicy: { extendSeconds: 3600 },
  },
});
```

```go [Go]
ttl := 3600
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image:          "ubuntu:24.04",
	TimeoutSeconds: &ttl,
	Lifecycle: &opensandbox.SandboxLifecycle{
		RenewalPolicy: &opensandbox.RenewalPolicy{ExtendSeconds: 3600},
	},
})
if err != nil {
	return err
}
defer sandbox.Kill(ctx)
```

```kotlin [Kotlin]
val sandbox = Sandbox.builder()
    .connectionConfig(config)
    .image("ubuntu:24.04")
    .timeout(Duration.ofSeconds(3600))
    .lifecycle(
        SandboxLifecycle.builder()
            .renewalPolicy(RenewalPolicy.builder().extendSeconds(3600).build())
            .build()
    )
    .build()
```

```csharp [C#]
var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "ubuntu:24.04",
    TimeoutSeconds = 3600,
    Lifecycle = new SandboxLifecycle
    {
        RenewalPolicy = new RenewalPolicy { ExtendSeconds = 3600 },
    },
});
```

:::

### Behavior notes

- **Never shortens lifetime**: If a sandbox currently expires in 2 hours and `extendSeconds` is `1800` (30 minutes), `expiresAt` stays at 2 hours. Manual `renew` calls compose normally with `renewalPolicy`.
- **Skip renewal for background probes**: Add the `OpenSandbox-Access-Renew: skip` header to health checks or monitoring requests traversing the Ingress Gateway or Server proxy so they do not keep an idle sandbox alive.

::: info Migrating from `extensions["access.renew.extend.seconds"]`
The legacy `extensions["access.renew.extend.seconds"]` creation key is deprecated in favor of `lifecycle.renewalPolicy.extendSeconds`. It remains accepted throughout `1.x` (sending conflicting values in both fields returns `400`) and will be removed in `2.0`.
:::

## Server and Gateway Setup (Administrators)

Renew-on-access is disabled by default. Choose the setup matching how traffic reaches your sandboxes:

### Mode A: Server reverse proxy only (local Docker development)

When clients access local Docker sandboxes through the Lifecycle Server proxy (`use_server_proxy=True`, deprecated for production Kubernetes in favor of Mode B), enable `[renew_intent]` in the server's `config.toml` — no Redis or Ingress Gateway configuration is needed:

```toml
[renew_intent]
enabled = true
min_interval_seconds = 60       # Per-sandbox renewal cooldown
```

### Mode B: Ingress Gateway (Kubernetes production)

When traffic routes through `opensandbox-ingress-gateway`, the gateway publishes throttled renew intents asynchronously to a Redis list consumed by the server:

1. **Enable `[renew_intent]` and `[renew_intent.redis]` in the server's `config.toml`**:

```toml
[renew_intent]
enabled = true
min_interval_seconds = 60

[renew_intent.redis]
enabled = true
dsn = "redis://redis.opensandbox.svc:6379/0"
queue_key = "opensandbox:renew:intent"
consumer_concurrency = 8
```

2. **Enable `gateway.renewIntent` in the `ingress-gateway` Helm chart** (or under `ingress-gateway.*` in the `opensandbox` umbrella chart):

```yaml
gateway:
  renewIntent:
    enabled: true
    redisDsn: "redis://redis.opensandbox.svc:6379/0"
    queueKey: "opensandbox:renew:intent"   # Must match server redis.queue_key
    queueMaxLen: 0                         # 0 = uncapped
    minIntervalSeconds: 60                 # Integer seconds (client-side throttle per sandbox)
```

Corresponding gateway CLI flags: `--renew-intent-enabled`, `--renew-intent-redis-dsn`, `--renew-intent-queue-key`, `--renew-intent-queue-max-len`, and `--renew-intent-min-interval` (integer seconds, not a Go duration string). Intent publishing is best-effort and never adds latency to proxied traffic.
