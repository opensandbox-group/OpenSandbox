---
title: Sidecar Scan Detection Primitives
description: Operator prerequisites and direct sidecar configuration for scan detection and containment.
---

# Sidecar scan detection

The component accepts administrator-owned scan settings for ordinary `dns+nft` and `forward` sidecars. This layer wires the component only; lifecycle-server configuration is introduced by the dependent server layer. Do not forward these settings from sandbox request environment variables.

## Direct operator configuration

Before enabling quarantine, independently enforce the workload boundary: no privileged workload, NET_ADMIN, NET_RAW, SYS_ADMIN, or shared PID namespace. Egress itself retains the network administration privileges it needs. Keep the settings, resolver snapshots, and webhook destination inaccessible to workloads. A custom deployment must provide egress-only, read-only `/run/opensandbox-egress/hosts` and `/run/opensandbox-egress/resolv.conf` snapshots on Kubernetes; Docker's separate sidecar files are the fallback.

```text
OPENSANDBOX_EGRESS_SCAN_DETECTION=detect
OPENSANDBOX_EGRESS_DROP_TELEMETRY=sample
OPENSANDBOX_EGRESS_DROP_LOG_RATE=20/second
```

Modes are `off` (default), `detect`, and `quarantine`. Detection requires sample telemetry and an nft-enabled ordinary sidecar; unsupported combinations fail startup. The detector uses ten one-second buckets, the current second and previous nine, retaining individual samples for 9–10 seconds. Default thresholds are five metadata-canary hits, three distinct hosts on canary ports, sixteen destination ports, or thirty-two destination IPs. It consumes only blocked TCP/UDP samples, not allowed traffic or gateway CONNECT denials.

Trusted tuning variables use the `OPENSANDBOX_EGRESS_SCAN_` prefix: `CANARY_CIDRS`, `CANARY_PORTS`, `CANARY_CIDR_HITS`, `CANARY_PORT_HOSTS`, `PORT_FANOUT`, and `IP_FANOUT`. Thresholds are 1–4096, CIDRs are capped at 64, ports at 256. Empty explicitly configured canary lists disable their respective checks. The default CIDRs are metadata endpoints; administrative ports can also produce legitimate blocked discovery noise. Assess this in detect mode before quarantine.

`OPENSANDBOX_EGRESS_QUARANTINE_WEBHOOK` sets an independent HTTP(S) destination. Destination and DNS connections use trusted sockets; redirects and environment proxies are disabled. Payload fields are `{event, source, sandboxId, profile, trigger, evidence, timestamp}`. Events are `egress.scan_detected` or `egress.quarantined`, with at most sixteen unique endpoint evidence entries. Delivery is best effort, with the existing timeout/retry policy; shutdown cancels outstanding delivery.

Quarantine retains loopback, IPv6 neighbor discovery with hop limit 255, the egress API port, and optional TCP ingress ports from `OPENSANDBOX_EGRESS_QUARANTINE_ALLOW_INGRESS_PORTS`. It cuts other established and new workload sessions. DNS queries to the local proxy return REFUSED. Sidecar telemetry and notifications remain reachable through marked exceptions; these rely on workload capability restrictions.

The independent containment table survives egress restarts and normal policy replacements. Restart verifies it, restores DNS refusal and the active gauge, and does not replay the quarantine event. Installation is retried if readback cannot confirm it; the event is emitted only after confirmation. There is no release API: delete the sandbox namespace. Do not disable the switch in place to release a quarantined sandbox.

Feature-specific readiness paths are `/scan/ready/detect` and `/scan/ready/quarantine`; unsupported or older components return 404. Use the path matching the requested mode, preserving the health endpoint's ordinary checks.

Metrics are `egress.quarantine.total{profile,trigger}`, `egress.quarantine.active`, and the existing sampler health metric. If NFLOG is unavailable, counters continue but detection stops; monitor `egress.drop_telemetry.sampler_up`. Fast Sandbox Subject isolation is outside this layer. Real false-positive rates, production kernel matrices, and high-rate sample loss remain deployment validation work.

OTLP and notification clients own endpoint-scoped DNS/data dialers using the egress-only resolver/hosts snapshot. Other clients retain ordinary DNS resolution. Quarantine and forward detection use trusted marks; their workload must lack NET_ADMIN and NET_RAW. Ordinary `dns+nft` detection preserves its existing capabilities, installs no new mark exemptions, and follows the normal network policy for both DNS and data connections. Permit the control hostname through the local DNS policy resolver, or allow the configured resolver IP for direct UDP DNS (port-scoped rules cover TCP only), and allow the notification/OTLP destination. Local detection audit events are retained even when notification delivery fails. HTTP redirects and proxies are disabled; TLS and export deadlines are preserved.

See [the egress architecture](/architecture/network/egress) for table and mark boundaries.
