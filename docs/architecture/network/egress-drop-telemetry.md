---
title: Kernel Drop Telemetry
description: How egress instruments nftables drop rules with named counters and rate-limited NFLOG header sampling without altering policy enforcement.
---

# Kernel Drop Telemetry

Kernel drop telemetry (`components/egress/`) gives operators visibility into blocked outbound packets across both container egress sidecars and shared Fast Sandbox egress processes, while keeping default enforcement zero-overhead when disabled.

## Zero-Impact Verdict Instrumentation

When drop telemetry is `off` (the default), egress applies its `nftables` policy scripts unmodified. Enabling telemetry instruments only existing `drop` verdicts — no `accept` path or rule evaluation order ever changes:

- **Counter mode**: Attaches a reason-classified named `nftables` counter (`deny_set`, `port_deny`, `dot`, `doh`, `default_deny`, `established_revoke`, etc.) to each drop rule and exports deltas to the `egress.blocked.packets` metric. On Fast Sandbox, counters are shared by drop reason across subjects so kernel object count stays constant regardless of sandbox churn.
- **Sample mode**: Inserts rate-limited, non-terminal `NFLOG` rules (TCP `SYN` and UDP packets, capturing up to 128 bytes of L3/L4 headers only — never application payloads) immediately ahead of each unconditional `drop` rule (with a named counter when supported). Packets exceeding the sampling rate limit simply fall through to the exact same unconditional `drop` rule.

## Capability Probing and Graceful Fallback

At startup, egress probes named counters and `NFLOG` sampling independently using self-deleting probe tables before rendering production policies:

- If the host or container kernel lacks `nfnetlink_log` support, egress falls back to **counter mode** so policy enforcement and packet-drop metrics remain intact. If `nft_counter` is unavailable, **sample mode** still runs with plain `drop` verdicts; if neither is supported, egress leaves the policy unchanged.
- In Fast Sandbox multi-subject pods, sampled source IPs are mapped back to the owning sandbox UID in user space for structured audit logs without adding high-cardinality sandbox labels to exported metrics.

For configuration, audit record schemas, and operational limits, see the [Kernel Drop Telemetry guide](/guides/egress-drop-telemetry).
