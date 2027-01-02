---
title: Kernel Drop Telemetry
description: Enable opt-in nftables packet drop counters and sampled blocked-IP audit logs in the egress layer.
---

# Kernel Drop Telemetry

Kernel drop telemetry lets the egress layer count packets dropped by `nftables` (`counter` mode) and optionally sample blocked outbound TCP `SYN` and UDP packets via `NFLOG` (`sample` mode) for security auditing.

Disabled by default (`off`). Unlike [Scan Detection and Quarantine](/guides/scan-detection), kernel drop telemetry only records metrics and structured logs — it never blocks extra traffic, quarantines sandboxes, or fires webhooks. Requires `[egress] mode = "dns+nft"` or `"forward"` on Linux with `nftables >= 1.0.6` (DNS-only mode installs no kernel drop rules). For rule-chain internals, see [Kernel Drop Telemetry Architecture](/architecture/network/egress-drop-telemetry).

## Enable Drop Telemetry

| Variable | Default | Description |
|---|---|---|
| `OPENSANDBOX_EGRESS_DROP_TELEMETRY` | `off` | `off`, `counter` (drop counters only), or `sample` (drop counters and packet sampling via `NFLOG` group `3085`). |
| `OPENSANDBOX_EGRESS_DROP_LOG_RATE` | `20/second` | Per-rule sample cap (`<int>/second`, `/minute`, `/hour`, or `/day`, up to `1000/second`, burst `2x` capped at `1000` packets). |
| `OPENSANDBOX_EGRESS_DROP_COUNTER_POLL` | `15s` | Poll interval (`1s`–`1h`) for reading kernel `nft` counters. |

Egress probes counters and sampling independently at startup. Without `nft_counter`, egress skips counter polling and `egress.blocked.packets`, but `sample` mode can still emit `egress.blocked_ip` logs and `egress.blocked.samples` with `sampler_up=1`. If `NFLOG` is unavailable, `sampler_up=0` and supported counters remain active. If no requested feature is available, egress applies the original policy unchanged.

- **Pod sandboxes (Docker & Kubernetes)**: Pass the variables in the sandbox creation request's `env` map. The Lifecycle Server routes allowlisted `OPENSANDBOX_EGRESS_DROP_*` variables exclusively to the egress sidecar container (never exposing them inside the user container):

```python
sandbox = await Sandbox.create(
    "python:3.11",
    connection_config=config,
    network_policy=policy,
    env={
        "OPENSANDBOX_EGRESS_DROP_TELEMETRY": "sample",
        "OPENSANDBOX_EGRESS_DROP_LOG_RATE": "20/second",
        "OPENSANDBOX_EGRESS_DROP_COUNTER_POLL": "15s",
    },
)
```

- **Fast Sandbox (`fsb-`)**: Set the variables on the `egress` container inside the `SandboxPool`'s `fastletTemplate` (applies across all sandboxes on that pool; per-sandbox creation `env` does not configure the shared Fastlet egress).

::: info Sampling Scope
Only connection-opening TCP `SYN` packets and UDP packets are sampled by `NFLOG`. Blocked ICMP, mid-stream TCP packets, and established-flow revocations contribute to `egress.blocked.packets` when counters are available, but never emit sample logs.
:::

## Metrics and Audit Logs

With [OpenTelemetry export](/guides/telemetry#egress-sidecar) configured on egress:

- **Metrics**:
  - `egress.blocked.packets{reason}` — cumulative kernel drop counter deltas.
  - `egress.blocked.samples{reason}` — sampled TCP/UDP packets logged.
  - `egress.drop_telemetry.sampler_up{cause}` — `1` when `NFLOG` sampling is healthy, `0` when disabled or degraded (`bind`, `ruleset`, `receive`).
- **Structured audit logs** (egress `stdout`): Emitted with `opensandbox.event="egress.blocked_ip"`, `sandbox_id` (plus `subject_id` on Fast Sandbox), `src_ip`, `dst_ip`, `dst_port`, `proto`, and `reason` (`deny_set`, `port_deny`, `dot`, `doh`, `default_deny`, and Fast Sandbox `subject_input_deny`, `unmarked_failclosed`, `gateway_mitm_direct`, `upstream_proxy_deny`).
