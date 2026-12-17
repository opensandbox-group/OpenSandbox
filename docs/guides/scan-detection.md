---
title: Scan Detection and Sidecar Quarantine
description: Detect blocked outbound network scans and automatically quarantine offending sandbox sidecars.
---

# Scan Detection and Sidecar Quarantine

Scan detection monitors sampled **blocked TCP/UDP packets** (via kernel `NFLOG`) in the egress sidecar to catch internal reconnaissance, metadata probing, or lateral port/IP sweeps. Disabled by default (`mode = "off"`), it supports two active modes:

- `detect`: Emits audit logs (`egress.scan_detected`), metrics, and optional incident webhooks without interrupting traffic. Start here to tune thresholds against false positives.
- `quarantine`: Installs an irreversible `inet opensandbox_containment` nftables fence and refuses local DNS (`REFUSED`), severing all new and established IPv4/IPv6 workload connections until the sandbox is deleted.

## Compatibility and Constraints

- **Supported runtimes**: Docker and non-pooled Kubernetes Pod sandboxes (`BatchSandbox` and `agent-sandbox`, without `hostNetwork`) running `[egress] mode = "dns+nft"` or `"forward"`.
- **Mandatory egress sidecar**: When scan detection is active (`detect` or `quarantine`), creating a sandbox **without** a `networkPolicy` (in `dns+nft` mode), or creating on **Fast Sandbox**, **Windows**, or **Kubernetes `Pool` (`extensions.poolRef`)**, is rejected with `400` rather than silently skipping detection.
- **Quarantine mode workload restrictions**:
  - Workloads cannot request `privileged`, `NET_ADMIN`, `NET_RAW`, `SYS_ADMIN` (incompatible with [Isolation Sessions](/guides/isolation-sessions)), or shared host/PID/network namespaces.
  - Kubernetes [Pause & Resume](/guides/pause-resume) returns `409 Conflict` for sandboxes created in `quarantine` mode (because Pod recreation would discard the containment namespace); use `detect` mode if Kubernetes pause/resume is required.
- **Forward mode note**: Only locally dropped packets (`NFLOG`) feed the detector; upstream `CONNECT` denials enforced remotely by a central gateway do not count toward local scan thresholds.

## Server Configuration

Configure `[egress.scan_detection]` in the Lifecycle Server's `config.toml` (requires a compatible egress image exposing `/scan/ready/<mode>`):

```toml
[egress]
image = "opensandbox/egress:latest"
mode = "dns+nft"   # or "forward"

[egress.scan_detection]
mode = "detect"    # "off" (default), "detect", or "quarantine"
allow_ingress_ports = []
# webhook = "https://soc.internal.example/opensandbox-egress"
# Optional canary overrides (omit to keep built-in defaults):
# canary_cidrs = ["169.254.169.254/32", "fd00:ec2::254/128"]
# canary_ports = [22, 2375, 2376, 2379, 6443, 10250]
```

| Key | Bounds / Default | Description |
|---|---|---|
| `mode` | `"off"` \| `"detect"` \| `"quarantine"` | Detection and containment policy (cannot be overridden by callers). |
| `allow_ingress_ports` | Up to `63` TCP ports | Extra inbound TCP ports (beyond the egress API and `execd` forensics) kept reachable during `quarantine`. |
| `webhook` | HTTPS/HTTP URL | Optional JSON webhook (`{event, source, sandboxId, profile, trigger, evidence, timestamp}`, 5s timeout, up to 3 retries; in `dns+nft` `detect` mode, ensure the sandbox egress policy permits the webhook/OTLP host and DNS). |
| `canary_cidrs` | Up to `64` CIDRs | Optional high-signal target prefixes (default: `["169.254.169.254/32", "fd00:ec2::254/128"]`); `[]` disables CIDR canary checks. |
| `canary_ports` | Up to `256` ports (`1`–`65535`) | Optional high-signal target ports (default: `[22, 2375, 2376, 2379, 6443, 10250]`); `[]` disables port canaries. |

### Deprecated Internal Threshold Keys

The following low-level detector thresholds are **deprecated in `1.3.2`** and scheduled for **removal in `1.4.0`**. Specifying any of them in `config.toml` continues to work in `1.3.x` but emits a startup `WARNING`; omit them to use the built-in defaults:

| Key | Bounds / Default | Description |
|---|---|---|
| `sample_rate` *(deprecated)* | `1`–`1000` (default `20`) | Blocked packets sampled per second per rule (burst `2x`, capped at `1000`). |
| `canary_cidr_hits` *(deprecated)* | `1`–`4096` (default `5`) | Blocked hits to `canary_cidrs` within the ~10s rolling window before triggering. |
| `canary_port_hosts` *(deprecated)* | `1`–`4096` (default `3`) | Distinct hosts probed on `canary_ports` within the ~10s window before triggering. |
| `port_fanout` *(deprecated)* | `1`–`4096` (default `16`) | Distinct blocked destination ports within the ~10s window before triggering. |
| `ip_fanout` *(deprecated)* | `1`–`4096` (default `32`) | Distinct blocked destination IPs within the ~10s window before triggering. |

## Observability and Incident Response

- **Metrics**: Monitor `egress.quarantine.total{profile,trigger}`, `egress.quarantine.active`, and `egress.drop_telemetry.sampler_up` (`0` indicates `NFLOG` sampling failed at runtime and scan detection stopped — alert on `sampler_up == 0`). See [Telemetry](/guides/telemetry#egress-sidecar).
- **Releasing a quarantined sandbox**: Containment persists across sidecar process restarts and has no unquarantine API. After collecting forensic diagnostics via `allow_ingress_ports` or logs, terminate (`delete`) the sandbox.
