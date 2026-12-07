---
title: Scan Detection and Sidecar Quarantine
description: Enable administrator-controlled detection of blocked network scans and persistent sidecar containment.
---

# Scan detection and sidecar quarantine

Scan detection is disabled by default. It consumes sampled **blocked TCP/UDP packets**, not all sandbox traffic. It supports ordinary `dns+nft` and `forward` sidecars; Fast Sandbox Subject containment is not supported. It is also rejected at config load together with `[egress] mesh_compat`: under mesh compat, flows the egress sidecar does not itself intercept are accepted toward the mesh outbound port and never traverse the nft drop rules whose sampling feeds this detector, so detection would be silently blind — Envoy-side telemetry integration is future work. An enabled server rejects Fast Sandbox creates and ordinary creates without a network policy instead of silently skipping detection. BatchSandbox pools and shard patches are unsupported. Every scan-enabled Kubernetes Pod must have its own network namespace; both providers reject `hostNetwork` after template merging.

## Configure the lifecycle server

Use an egress image that includes this feature before enabling it. Enabled sidecars expose `/scan/ready/detect` or `/scan/ready/quarantine`; Docker creation and Kubernetes readiness use that path so an older image cannot silently ignore the setting. Default-off deployments keep `/healthz`.

```toml
[egress]
image = "your-registry/egress:scan-enabled"
mode = "dns+nft" # or forward with its required authenticated gateway configuration

[egress.scan_detection]
mode = "detect" # off (default), detect, quarantine
sample_rate = 20
canary_cidrs = ["169.254.169.254/32", "fd00:ec2::254/128"]
canary_ports = [22, 2375, 2376, 2379, 6443, 10250]
canary_cidr_hits = 5
canary_port_hosts = 3
port_fanout = 16
ip_fanout = 32
allow_ingress_ports = []
# webhook = "https://incident-handler.example/egress"
```

The server fixes sampling to `sample`, `sample_rate/second`, and a 15-second counter poll. These values override request `DROP_*` settings. Scan thresholds, webhook destinations, and ingress exceptions are administrator settings and are never added to the request environment allowlist. Kubernetes validates these values after template merging. Start with `detect` to assess noise before enabling `quarantine`.

| Setting | Bounds and meaning |
| --- | --- |
| `sample_rate` | 1–1000 samples per second per sampling rule, burst twice the configured rate capped at 1000 |
| `canary_cidrs` | At most 64 prefixes; an empty list disables CIDR canaries |
| `canary_ports` | At most 256 ports in 1–65535; an empty list disables port canaries |
| Four thresholds | Each 1–4096; reaching any threshold emits the instance's first detection |
| `allow_ingress_ports` | At most 63 extra TCP destination ports, in addition to the egress API port |
| `webhook` | Optional independent HTTP(S) JSON destination; no URL credentials, redirects, or environment proxy |

The default canaries target metadata endpoints and common administrative ports. Legitimate blocked attempts at metadata services, multi-host SSH/API discovery, or reconnecting applications with broad destination sets can trigger detection. Only blocked samples count; allowed traffic and ICMP do not. In forward mode, CONNECT denials enforced by the gateway are not local NFLOG samples; scans visible only through those denials are outside this detector's coverage. Runtime NFLOG failure leaves counter telemetry active, sets `egress.drop_telemetry.sampler_up=0`, and stops detection. It does not switch to counter-based detection. Alert on sampling unavailability.

## Quarantine behavior and prerequisites

Quarantine cuts new and established workload sessions in IPv4 and IPv6. It retains IPv6 neighbor discovery with hop limit 255, loopback, the egress API and configured ingress ports, plus marked sidecar telemetry and notification traffic. API/forensic replies are matched by conntrack direction and original destination port, not a forgeable TCP source port. The forwarder and MITM upstream connections are not exemptions.

::: warning Workload compatibility
Quarantine requires the final workload configuration to exclude privileged mode, `NET_ADMIN`, `NET_RAW`, and `SYS_ADMIN`, and to keep PID/network namespace boundaries intact. Docker and Kubernetes drop both network capabilities and reject configurations that restore them. Workloads requiring raw sockets, packet capture, or execd isolation using `SYS_ADMIN` are incompatible. Detection mode preserves existing workload permissions, including the existing NET_RAW and PID namespace settings; the network namespace restriction applies to both scan modes. In quarantine, extra init containers and business containers must satisfy the same workload constraints. The generated `execd-installer` and `egress-init` definitions are verified after template merging, including image, command, mounts and security context; their names alone do not grant an exemption. The unchanged generated system init remains permitted, including its configured IPv6 bootstrap privileges.
:::

The Kubernetes lifecycle API returns HTTP 409 for pause and resume on BatchSandbox and agent-sandbox instances created in `quarantine` mode, even before detection triggers. Both providers replace the Pod during a pause/resume cycle, which discards the network namespace holding the containment rules. The server checks the mode saved with each sandbox at creation. Use `detect` if your Kubernetes workloads require pause and resume. Docker pauses and resumes the existing containers in the same network namespace.

Local proxy DNS returns REFUSED while quarantined, including infrastructure names. DNS to external resolver IPs is dropped by the containment table. OTLP and notification clients resolve their configured hostname through the egress-only resolver/hosts snapshot and mark only their own DNS/data sockets in quarantine or forward mode. These clients bypass workload redirects only where the workload cannot forge marks; unrelated clients retain ordinary DNS resolution. In ordinary `dns+nft` detect mode, no new mark exemptions are installed, and the normal network policy must permit OTLP and webhook destinations and their DNS resolution for delivery. For direct UDP DNS, permit the configured resolver IP; port-scoped network policy rules cover TCP only. When DNS is redirected to the local policy resolver, permit the control hostname there. A notification failure does not suppress the local `egress.scan_detected` audit event; delivery retains the existing bounded retry, timeout, and shutdown cancellation semantics. Endpoint host and port remain fixed, HTTP redirects and environment proxies are disabled, and TLS verification remains enabled. Keep the workload unable to set marks; a privileged host or container can defeat this boundary.

`inet opensandbox_containment` survives egress process restarts and normal policy-table replacements. On restart, egress verifies the table, restores DNS refusal and `egress.quarantine.active`, and suppresses a duplicate quarantine event. A mismatching or unreadable table fails startup. If installation is unconfirmed, DNS is refused and egress retries the transaction; it records a quarantine event only after positive rule readback. There is no release API: delete the sandbox to remove its network namespace. Do not disable this feature in place as a release mechanism.

## Events and observability

Audit events are `egress.scan_detected` in detect mode and `egress.quarantined` after confirmed isolation. They contain `sandbox_id`, `profile=sidecar`, `trigger`, and at most 16 unique destination `IP:port` evidence entries. IPv6 entries use brackets. A restored table produces a restoration log, not a second quarantine counter increment or webhook.

The independent webhook payload is `{event, source, sandboxId, profile, trigger, evidence, timestamp}`, with source `opensandbox-egress`. Delivery uses the existing bounded retry policy: a five-second timeout per attempt, up to three retries, exponential backoff, and no retry for client errors or redirects. One bounded worker handles the lifecycle's event; shutdown cancels outstanding delivery. Notifications are best effort, not a durable incident queue. The DNS denied-hostname webhook contract is unchanged.

Metrics are `egress.quarantine.total{profile,trigger}` and `egress.quarantine.active`, alongside the existing drop sampler metrics. The ten one-second buckets retain samples for 9–10 seconds depending on their position in a bucket. Repeated canary-CIDR samples count as hits; other criteria count distinct targets. A detector emits once per process instance and retains at most 16 evidence endpoints. See [the architecture](/architecture/network/egress) for isolation boundaries.

Real false-positive rates, production kernel compatibility, and high-rate NFLOG sample loss require deployment-specific validation.
