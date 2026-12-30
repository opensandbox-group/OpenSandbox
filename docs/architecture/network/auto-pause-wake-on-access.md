---
title: Auto-Pause and Wake-on-Access
description: Architecture of the ingress-driven idle pause and transparent wake-on-access loop for Fast Sandbox microVMs (OSEP-0024).
---

# Auto-Pause and Wake-on-Access

Interactive agent sandboxes spend much of their lifetime waiting on user input or external LLM calls while holding full CPU and memory allocations. For [Fast Sandbox](/architecture/fast-sandbox/) microVMs, **Auto-Pause and Wake-on-Access** automates checkpointing around live traffic: sandboxes that declare `lifecycle.idlePolicy` pause automatically after **X** seconds of inactivity (releasing compute to zero) and transparently resume on the next incoming request while the [Ingress Gateway](/architecture/network/ingress) parks the caller up to budget **Y**.

For configuration, `idlePolicy` fields, and SDK retry behavior, see the [Auto-Pause & Wake-on-Access guide](/guides/auto-pause-wake).

## State Machine

![Auto-pause and wake-on-access lifecycle](../../public/images/auto-pause-wake-lifecycle.svg)

- **Opt-in only**: Sandboxes without `lifecycle.idlePolicy` are untouched regardless of cluster settings.
- **Cancelable pause**: If a client request arrives while a checkpoint is still `Pausing`, wake cancels the pause and returns the sandbox directly to `Running`.
- **Independent TTL**: Pausing releases compute, not lifetime — an expired paused sandbox transitions to `Terminated` and answers `404` on subsequent wake attempts.

## Control Loop Architecture

![Auto-pause and wake-on-access sequence](../../public/images/auto-pause-wake-sequence.png)

👉 <a href="/architecture/network/auto-pause-wake.html" target="_blank" rel="noopener">Interactive sequence diagram</a> — step through observe, pause, and wake phases with relationship tracing.

1. **Observe (Ingress → Redis)**: Every proxied request updates a coalesced, fire-and-forget last-activity timestamp in Redis off the forwarding hot path. Workloads running background jobs without inbound traffic can additionally declare an `activeProbe` HTTP check so the sweeper verifies application idleness before pausing.
2. **Pause (Server Idle Sweeper → FastPath)**: Server replicas periodically scan opted-in `Running` sandboxes. Using short-lived Redis locks and idempotent Compare-And-Swap `PauseSandbox` RPCs (no leader election required), an idle candidate is checkpointed to the artifact store and evicted from its Fastlet.
3. **Wake (Ingress Singleflight → FastPath)**: When a request hits a `Paused` (or `Pausing`/`Publishing`/`Resuming`) route, the gateway deduplicates concurrent arrivals into one resume flight per sandbox, triggers `ResumeSandbox` fenced on the recorded checkpoint ID, and parks requests (holding no upstream socket) until the restored microVM becomes ready or the wake budget **Y** expires.

## Fail-Safe Properties

| Condition | Architectural Guarantee |
|---|---|
| **Redis unavailable or flushed** | Sweepers skip or delay pauses via tombstones — Redis failure can **never** cause premature pausing, and the wake path does not depend on Redis at all. |
| **Concurrent server or gateway replicas** | Per-episode locks, checkpoint-ID fencing, and desired-state CR convergence ensure at most one pause and clean convergence under duplicate resumes. |
| **Slow restore or wake storm** | Bounded parking lots and restore concurrency permits shed excess load early and return `503` + `Retry-After` (with `OpenSandbox-Wake: expired` provenance so SDKs safely retry unforwarded requests) while background restoration finishes. |
| **Least-privilege gateway authority** | The Ingress Gateway holds permission only to inspect state and trigger `ResumeSandbox` after route authentication — it can never pause or mutate other sandbox specs. |

## Related

- [Auto-Pause & Wake-on-Access Guide](/guides/auto-pause-wake) — Enabling `[automation.idle_pause]`, `idlePolicy`, and tuning flap ratios
- [Fast Sandbox Checkpoints](/architecture/fast-sandbox/checkpoints) — How microVM memory and rootfs state are captured and restored
- [Telemetry](/guides/telemetry) — Wake latency, parked request, shed, and flap-ratio metrics
