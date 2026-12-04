---
title: Kernel drop telemetry
description: Enable opt-in nftables drop counters and sampled IP audit events in egress.
---

# Kernel drop telemetry

Egress can count kernel-enforced drops and sample blocked TCP connection attempts and UDP packets. This feature is disabled by default. It does not detect scans, quarantine workloads, or send webhooks. DNS deny events and their existing webhook are unchanged.

## Configuration

Set these variables on the **egress process**, then restart that process:

| Variable | Default | Meaning |
| --- | --- | --- |
| `OPENSANDBOX_EGRESS_DROP_TELEMETRY` | `off` | `off`: existing rules; `counter`: named drop counters; `sample`: counters plus NFLOG samples |
| `OPENSANDBOX_EGRESS_DROP_LOG_RATE` | `20/second` | Positive integer followed by `/second`, `/minute`, `/hour`, or `/day`; at most 1000 packets/second after unit conversion, per sampling rule |
| `OPENSANDBOX_EGRESS_DROP_COUNTER_POLL` | `15s` | Go duration in [1s, 1h] between counter reads |

The NFLOG group is fixed at **3085** within each network namespace; the receiver filters messages by `osb:` prefix and known reason. For rate `N/unit`, the per-rule burst is `clamp(2 × N, 1, 1000)`: `20/second` gives 40 and `1/day` gives 2. Both the rate limit and burst apply separately to each rule, not as a process-wide budget.

Mode is case-insensitive; surrounding whitespace is ignored. An invalid mode fails startup. Invalid or out-of-range rate/poll values retain their defaults (20/second and 15s), matching the sidecar resolver budget settings. Rate and poll are not parsed when mode is off. With `off`, the other drop telemetry variables are ignored. Both active modes require Linux, `NET_ADMIN`, and nftables **1.0.6 or newer** with JSON output (`nft -j list counters table inet <table>`). This minimum supported user-space version follows the Dockerfile's Debian Bookworm base, whose [nftables package](https://packages.debian.org/bookworm/nftables) is `1.0.6-2+deb12u2`; the Dockerfile installs that distribution package without pinning its Debian revision. Sampling additionally requires rate limits and NFLOG (`nfnetlink_log`). The process binds the NFLOG group before testing the rule features in a temporary regular chain. If binding or rule probing fails, it continues in counter mode and reports `sampler_up=0` with `cause=bind` or `cause=ruleset`. Errors after a successful start report `cause=receive`; stopping the receiver closes it without cancelling the parent process context.

::: warning Sampling is partial

Only new TCP SYN packets and UDP packets are sampled. ICMP, other protocols, established-flow revocations, and TCP packets without a connection-opening SYN are counted without samples. Rate limits apply separately to each rule; they are not a process-wide audit-log cap. Samples are best effort and must not be used as an exact packet total.

:::

### Deployment paths

The fast-sandbox profile supports these variables through the Pool configuration described below.

For Kubernetes and Docker sidecars, supply the three variables in the sandbox create request's `env` map. The lifecycle server's egress allowlist routes them to the egress container, keeping them out of the workload environment. Select `dns+nft` or `forward` enforcement to observe kernel drops; DNS-only mode has no nft drop rules to instrument. The default remains `off` when the mode variable is absent.

```json
{
  "env": {
    "OPENSANDBOX_EGRESS_DROP_TELEMETRY": "sample",
    "OPENSANDBOX_EGRESS_DROP_LOG_RATE": "20/second",
    "OPENSANDBOX_EGRESS_DROP_COUNTER_POLL": "15s"
  }
}
```

The fragment above shows only the environment portion of a create request. The server does not provide an operator `[egress.env]` map; its Kubernetes `egress_settings.env` and Docker `extra_env` maps come from these request variables.

For Fast Sandbox, add the variables to the `egress` container's `env` in the Pool's `fastletTemplate`. The shared process owns the telemetry configuration for all Subjects; per-sandbox request variables do not configure it. The repository's `scripts/fast-sandbox-env/manifests/pool/firecracker-egress-pool.yaml` shows the egress container placement. The tuple is the packet header at the drop hook; an INPUT drop after MITM DNAT can show the translated gateway/listener destination.

## Observe blocked traffic

Enable the existing [OpenTelemetry export](/guides/telemetry) to collect:

| Metric | Attributes | Meaning |
| --- | --- | --- |
| `egress.blocked.packets` | `reason` | Accumulated differences from named kernel drop counters |
| `egress.blocked.samples` | `reason` | Decoded TCP/UDP NFLOG samples (counted before log-level filtering and audit delivery) |
| `egress.drop_telemetry.dropped` | `stage` | Stage-specific drop telemetry loss or delivery-failure events (`nflog_overrun`, `decode`, `queue_full`, or `write_error`) |
| `egress.drop_telemetry.sampler_up` | `cause` | `1` when sampling starts; `0` when disabled or unavailable |

The new metrics have no Subject attribute. Fast Sandbox audit logs perform a best-effort lock-free source-IP lookup against currently registered, non-hidden Subjects at receipt time and include `subject_id` when resolution succeeds (not proof of kernel-time ownership if an IP is reused while samples are delayed). `sandbox_id` is the Subject ID without its `s-` prefix. An unresolved or audit-hidden source has an empty `sandbox_id`; it is not attributed to the process-level sandbox resource.

Decoded TCP/UDP samples are eligible for info audit logging using `opensandbox.event="egress.blocked_ip"` with `observed_at`, `sandbox_id`, `src_ip`, `src_port`, `dst_ip`, `dst_port`, `proto`, and `reason` (the five-tuple at the drop hook for successfully decoded samples); Fast Sandbox also includes `subject_id` on best-effort receipt-time resolution. `observed_at` records the UTC RFC3339Nano timestamp captured in the egress drop-audit handler together with best-effort source-IP attribution after in-memory observers and before audit queuing (not kernel capture time), keeping event timelines independent of log-sink queueing delay while `ts` records when the audit writer creates the log entry before sink I/O. Reserved audit field names and JSON log envelope keys (`level`, `ts`, `logger`, `msg`, `observed_at`, and the drop-audit fields) cannot be shadowed on `egress.blocked_ip` records by extra metric attributes; ordinary diagnostic logs still retain configured extra attributes, so filtering a shared stream by `opensandbox.event` alone does not authenticate a row when extra attributes are tenant-configurable. Audit delivery is best effort, decoupled from packet reception, and exempt from the ordinary diagnostic log message cap so configured rates above 100/second or aggregated multi-rule bursts continue emitting audit rows while bounded backpressure keeps audit writes off the packet-reception and observer path (synchronous policy-replacement and process-lifecycle logs still share the configured log sink). Setting `OPENSANDBOX_EGRESS_LOG_LEVEL` above `info` (for example `warn`) disables audit log queuing without suppressing `egress.blocked.samples` or adding a loss event of its own; receiver-level `nflog_overrun` and `decode` events can still occur at higher log levels. The `egress.drop_telemetry.dropped` stages have different units and do not sum to an exact lost-packet count: `nflog_overrun` counts netlink overrun notifications (each of which can span multiple lost samples), `decode` counts recognized samples with missing or unparseable payloads, `queue_full` counts samples dropped when the audit handoff buffer is full or discarded past the shutdown drain timeout, and `write_error` counts per-sink write failures (even when another configured output succeeds).

Reasons are `deny_set`, `port_deny`, `dot`, `doh`, `default_deny`, `established_revoke`, and, for Fast Sandbox, `subject_input_deny`, `unmarked_failclosed`, `gateway_mitm_direct`, and `upstream_proxy_deny`.

Fast Sandbox counters aggregate all Subjects by reason and survive incremental Subject removal or re-creation. Full table rebuilds reset them; counters are not allocated per Subject.

Counters are not durable. Egress reads them before planning a table replacement, then resets its difference baseline after a successful replacement. Counter collection finishes before remaining DNS lease timeouts are calculated. Packets arriving between the last read and replacement, including the delete/add transition, can be missing from the exported total. Process restarts, polling failures, and counter resets also limit accuracy. Production kernel compatibility and sample loss under high packet rates require environment-specific validation.

See [the implementation mechanism](/architecture/network/egress-drop-telemetry) for rule ordering and lifecycle details.
