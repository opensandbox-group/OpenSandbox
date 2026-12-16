---
title: Scheduled Client Pool Sizing
description: Scale a Go SandboxPool's idle buffer up during business hours and down off-peak using SandboxPool.Resize.
---

# Scheduled Client Pool Sizing

Adjust a Go [Client Pool](/guides/client-pool)'s idle sandbox buffer by time of day using `SandboxPool.Resize` — maintaining warm capacity during peak business hours (default Monday–Friday `09:00`–`21:00` in your chosen IANA time zone) and scaling idle slots to zero overnight and on weekends.

## Run the Example

Start an [OpenSandbox server](/getting-started/), then run from a repository checkout (Go 1.20+):

```bash
cd examples/client-pool-schedule
export OPEN_SANDBOX_DOMAIN=localhost:8080
export OPEN_SANDBOX_API_KEY=your-api-key

go run . -timezone Asia/Shanghai -peak-idle 5 -offpeak-idle 0
```

*(Pass `go run . -h` to inspect all flags, or run `go test ./...` to exercise the schedule logic offline.)*

::: warning Live Sandbox Provisioning
Positive idle targets create real sandboxes on your server. Pressing `Ctrl+C` stops reconciliation and drains idle sandboxes created by this single-process pool.
:::

## How It Works & Distributed Deployment Notes

- **Idempotent target updates**: Every 30 seconds, the scheduler evaluates the target for the current local time (including DST transitions) and calls `pool.Resize(target)` only when `Snapshot().MaxIdle` differs.
- **Idle-only scale-down**: Lowering `MaxIdle` reclaims surplus **idle** sandboxes only — sandboxes already acquired by application requests are unaffected, and `MaxIdle = 0` pauses background replenishment without blocking on-demand `Acquire`.
- **Shared Redis pools**: When sharing a Redis-backed pool across multiple worker processes ([Client Pool guide](/guides/client-pool)), run **one** schedule controller per `pool_name` (since `Resize` updates the shared Redis target) and do **not** drain the shared idle buffer when a single worker restarts.

## References

- [Client Pool Guide](/guides/client-pool)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/client-pool-schedule)
