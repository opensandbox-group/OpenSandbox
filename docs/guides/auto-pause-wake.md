---
title: Auto-Pause & Wake-on-Access
description: Automatically pause idle Fast Sandbox instances and wake them transparently on the next incoming request.
---

# Auto-Pause & Wake-on-Access

Auto-pause and wake-on-access let **Fast Sandbox (`fsb-`)** instances release compute while idle and restore transparently on incoming traffic:

- **Auto-pause**: When no HTTP requests pass through the ingress gateway for `idleTimeoutSeconds`, the server checkpoints and pauses the sandbox.
- **Wake-on-access**: When a request arrives at a paused sandbox, the ingress gateway triggers a resume, holds the request within a bounded park window, and forwards it once ready (with automatic SDK retry if restore takes longer than the park window).

Sandboxes that omit `idlePolicy` are never auto-paused or auto-woken, even when cluster-level switches are enabled. For internal mechanics, see [Auto-Pause and Wake-on-Access Architecture](/architecture/network/auto-pause-wake-on-access).

## Scope and Prerequisites

- **Fast Sandbox only** (`v1.2.0+` across Server, Ingress Gateway, and SDKs). For manual pause/resume on Docker or Kubernetes `BatchSandbox`, see [Pause & Resume](/guides/pause-resume).
- **Traffic must traverse the ingress gateway**, which records per-sandbox activity and intercepts requests to paused sandboxes.
- **Cluster switches enabled** by your platform administrator (see [Cluster Setup](#cluster-setup-administrators)).

## Opt In a Sandbox (`idlePolicy`)

Declare `idlePolicy` when creating a sandbox from a template:

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.models import IdlePolicy

sandbox = await Sandbox.create_from_template(
    "tpl_2f0c...",
    timeout=timedelta(hours=24),
    idle_policy=IdlePolicy(
        idle_timeout_seconds=300,
        on_idle="pause",
        wake_on_access=True,
    ),
)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.createFromTemplate({
  templateId: "tpl_2f0c...",
  timeoutSeconds: 86400,
  idlePolicy: {
    idleTimeoutSeconds: 300,
    onIdle: "pause",
    wakeOnAccess: true,
  },
});
```

```go [Go]
idleTimeout := 300
wake := true
sandbox, err := opensandbox.CreateSandboxFromTemplate(ctx, config, "tpl_2f0c...", opensandbox.SandboxFromTemplateOptions{
	TimeoutSeconds: 86400,
	IdlePolicy: &opensandbox.IdlePolicy{
		IdleTimeoutSeconds: &idleTimeout,
		OnIdle:             opensandbox.OnIdlePause,
		WakeOnAccess:       &wake,
	},
})
```

:::

### `idlePolicy` fields and modes

| Field | Type | Default | Description |
|---|---|---|---|
| `idleTimeoutSeconds` | `int` (`30`–`86400`) | — | Idle threshold in seconds. Must be paired with `onIdle` and must not exceed the server's `activity_ttl_seconds` (default `1800`; creation fails with `400` if larger). |
| `onIdle` | `"pause"` | — | Action taken when idle. Required when `idleTimeoutSeconds` is set; must be omitted otherwise. |
| `wakeOnAccess` | `bool` | `true` | Resume automatically when ingress traffic arrives. Set `false` to require explicit `resume` calls while keeping auto-pause. |
| `activeProbe` | `ActivityProbe` | — | Optional HTTP endpoint inside the sandbox that can veto auto-pause during background work (requires `idleTimeoutSeconds`). |

- **Wake-only mode**: Omit both `idleTimeoutSeconds` and `onIdle` (for example, `IdlePolicy(wake_on_access=True)`). The sandbox is never auto-paused, but wakes automatically on ingress traffic after a manual pause.

### Prevent pause during background work (`activeProbe`)

Ingress traffic tracking cannot see long-running background jobs that receive no new HTTP requests. Configure `activeProbe` so the server checks your workload before pausing:

| Field | Type | Default | Description |
|---|---|---|---|
| `port` | `int` (`1`–`65535`) | **Required** | Sandbox port serving the probe endpoint. |
| `path` | `string` (`/` prefix, `<= 512` chars) | **Required** | Absolute HTTP path (no whitespace or control characters). |
| `timeoutSeconds` | `int` (`1`–`10`) | `2` | Total timeout for the probe request and uncompressed response body (`<= 4 KiB`). |

Before pausing an idle candidate, the server sends `GET {path}` on `{port}` (carrying a skip header so the probe request itself does not count as user traffic):

- `200 {"active": true}` — Sandbox is busy; the server records activity and resets the idle clock.
- `200 {"active": false}` (optional `"message"` string) — Sandbox is idle; pause proceeds.
- **Any other status, timeout, compressed response, or payload > 4 KiB** — Treated fail-safe: pause is skipped for the current sweep without resetting the idle clock.

## Wake Behavior and SDK Retry

When a request hits a paused sandbox with `wakeOnAccess: true`, the ingress gateway starts restoring it and holds the request for up to the gateway's park budget (`--wake-park-budget`, default `5s`):

- **Restored within the park budget**: Forwarded transparently as added request latency.
- **Park budget exceeded**: Restore continues in the background, and the gateway responds with `503 Service Unavailable`, `Retry-After`, and `OpenSandbox-Wake: expired` (`code: "sandbox_wake_timeout"`). Because the gateway strips `OpenSandbox-Wake` from all upstream responses, this header guarantees the request never reached the sandbox and is safe to replay.

Official SDKs automatically retry `OpenSandbox-Wake: expired` responses (enabled by default, up to **5 attempts** within a **60-second** overall deadline; plain `503` responses without the header are never auto-retried for non-idempotent calls). Customize or disable wake retries on `ConnectionConfig`:

```python
from datetime import timedelta
from opensandbox.config import ConnectionConfig
from opensandbox.transport import RetryPolicy

config = ConnectionConfig(
    retry_policy=RetryPolicy(
        wake_retry_enabled=True,
        wake_overall_deadline=timedelta(seconds=120),
        wake_max_attempts=10,
    )
)
```

When the retry budget runs out, the SDK raises `SandboxWakeTimeoutException` (or the language-equivalent wake-timeout error).

## Operational Constraints

- **Expiration is not paused**: Pausing does not freeze or extend `expires_at`. Use a sufficiently large creation `timeout` or call `renew` explicitly for long-lived sessions (`lifecycle.renewalPolicy` is not supported on Fast Sandbox).
- **Open WebSocket / SSE streams do not count as new activity**: Activity is recorded when an HTTP request enters the ingress gateway; frames over an already-upgraded WebSocket or long-lived SSE stream do not refresh the idle timer. Either send periodic HTTP requests faster than `idleTimeoutSeconds` or expose an `activeProbe`.
- **Upstream proxy timeouts**: Load balancers and reverse proxies in front of the ingress gateway must have response-header / idle timeouts greater than `parkBudget` (default `5s`), otherwise they close parked connections prematurely.

## Cluster Setup (Administrators)

Auto-pause and wake require a shared Redis instance between the Lifecycle Server and Ingress Gateway. Both components default to disabled.

### 1. Enable the idle sweeper on the Lifecycle Server

Add `[automation.idle_pause]` to the server's `config.toml`:

```toml
[automation.idle_pause]
enabled = true
sweep_interval_seconds = 15
sweep_concurrency = 16
activity_ttl_seconds = 1800       # Must be >= max idleTimeoutSeconds you allow

[automation.idle_pause.redis]
dsn = "redis://redis.opensandbox.svc:6379/0"
lock_ttl_seconds = 30
```

### 2. Enable activity tracking and wake on the Ingress Gateway

Configure the `ingress-gateway` Helm chart values (or nest under `ingress-gateway.*` in the `opensandbox` umbrella chart). Always enable `activity` together with `wake` so completed resumes refresh activity and prevent immediate re-pausing:

```yaml
gateway:
  activity:
    enabled: true
    redisDsn: "redis://redis.opensandbox.svc:6379/0"
    minInterval: "5s"
    ttlSeconds: 1800              # Must match server activity_ttl_seconds
  wake:
    enabled: true
    parkBudget: "5s"              # Must exceed fastpath-wait-timeout-millis (2s) + one GetSandbox RPC
    parkMax: 1024                 # Max parked requests per gateway replica
    restoreMax: 256               # Max concurrent resume flights per replica (<= parkMax)
    maxFlightLifetime: "5m"       # Must exceed parkBudget
```

Corresponding gateway CLI flags: `--activity-enabled`, `--activity-redis-dsn`, `--activity-min-interval`, `--activity-ttl-seconds`, `--wake-enabled`, `--wake-park-budget`, `--wake-park-max`, `--wake-restore-max`, `--wake-max-flight-lifetime`, `--wake-retry-interval` (`50ms`), `--wake-retry-factor` (`1.3`), and `--wake-retry-jitter` (`0.1`). For metrics (`opensandbox.server.idlep.*`, `ingress.park.*`, `ingress.wake.*`), see [Telemetry](/guides/telemetry).

## Troubleshooting

| Symptom | Common Cause | Resolution |
|---|---|---|
| Sandbox never auto-pauses | Sandbox omitted `idlePolicy`, traffic bypasses ingress, or Redis is unreachable | Confirm `idlePolicy.idleTimeoutSeconds` was set at creation, route traffic via ingress, and check server sweeper logs. |
| Sandbox pauses during background execution | No inbound HTTP requests during long tasks, or open WebSocket/SSE stream only | Configure `activeProbe` and return `200 {"active": true}` while work is running. |
| Client receives plain `503` (without `OpenSandbox-Wake: expired`) on a paused sandbox | `wakeOnAccess` is `false`, sandbox has no `idlePolicy`, or gateway `wake.enabled` is `false` | Verify both sandbox `idlePolicy` and gateway `wake.enabled: true`. |
| Wake fails with `404` | Sandbox `expires_at` passed while paused | Configure a longer `timeout` at creation or call `renew` before expiration (`renewalPolicy` is not supported on Fast Sandbox). |
| Sandbox pauses again right after waking | Gateway `wake.enabled` is on without `activity.enabled` | Set `gateway.activity.enabled: true` pointing to the server's Redis DSN. |
