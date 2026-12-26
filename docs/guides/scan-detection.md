---
title: Scan Detection and Quarantine
description: Detect blocked outbound network scans and quarantine an individual sandbox in a sidecar or a shared Fast Sandbox Pool.
---

# Scan Detection and Quarantine

Scan detection monitors sampled **blocked TCP/UDP packets** (via kernel `NFLOG`) in the egress component to catch internal reconnaissance, metadata probing, or lateral port/IP sweeps. Disabled by default (`mode = "off"`), it supports two active modes:

- `detect`: Emits audit logs (`egress.scan_detected`), metrics, and optional incident webhooks without interrupting traffic. Start here to tune thresholds against false positives.
- `quarantine` isolates the sandbox and refuses its DNS queries (`REFUSED`). A sidecar installs a dedicated `inet opensandbox_containment` fence. A [Fast Sandbox Pool](#fast-sandbox-pools) isolates only the affected Subject.

## Sidecar Compatibility and Constraints

- **Supported runtimes**: Docker and non-pooled Kubernetes Pod sandboxes (`BatchSandbox` and `agent-sandbox`, without `hostNetwork`) running `[egress] mode = "dns+nft"` or `"forward"`.
- **Mandatory egress sidecar**: When the Lifecycle Server enables sidecar scan detection (`detect` or `quarantine`), creating a sandbox **without** a `networkPolicy` (in `dns+nft` mode), or creating on **Fast Sandbox**, **Windows**, or **Kubernetes `Pool` (`extensions.poolRef`)**, is rejected with `400` rather than silently skipping detection.
- **Quarantine mode workload restrictions**:
  - Workloads cannot request `privileged`, `NET_ADMIN`, `NET_RAW`, `SYS_ADMIN` (incompatible with [Isolation Sessions](/guides/isolation-sessions)), or shared host/PID/network namespaces.
  - Kubernetes [Pause & Resume](/guides/pause-resume) returns `409 Conflict` for sandboxes created in `quarantine` mode (because Pod recreation would discard the containment namespace); use `detect` mode if Kubernetes pause/resume is required.
- **Forward mode note**: Only locally dropped packets (`NFLOG`) feed the detector; upstream `CONNECT` denials enforced remotely by a central gateway do not count toward local scan thresholds.

## Sidecar Server Configuration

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

## Fast Sandbox Pools

Keep `[egress.scan_detection]` off in the Lifecycle Server for Fast Sandbox creation. A Pool administrator enables detection separately on the egress container in the Pool's `fastletTemplate`. Sandbox requests cannot override these settings. Start in `detect` mode and monitor false positives before enabling `quarantine`.

```yaml
env:
  - name: OPENSANDBOX_EGRESS_SCAN_CONFIG
    value: '{"mode":"detect","webhook":"https://soc.internal.example/opensandbox-egress"}'
  - name: OPENSANDBOX_EGRESS_DROP_TELEMETRY
    value: "sample"
  - name: OPENSANDBOX_EGRESS_POLICY_DIR
    value: "/var/egress/policies" # Existing trusted state volume
```

The JSON object takes precedence over all legacy scan environment variables. You can omit `webhook` or set `canary_cidrs` and `canary_ports` using the bounds above. Both active modes require drop telemetry in `sample` mode. Leave `allow_ingress_ports` empty. Subject isolation has no ingress exceptions. Preserve trusted slot address assignment and the existing restrictions on workload network capabilities.

With transparent MITM enabled, `OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE=all` supports `detect`. Starting `quarantine` with that combination fails because the proxy cannot close established upstream connections by Subject. Use `credential-bound` for automatic isolation or disable transparent MITM.

### Sampling coverage

Each egress process tracks up to 4096 distinct Subjects and allocates a detector on the first eligible sample. Restored quarantine markers reserve capacity even before binding replay, including markers without an address. Rebinding the same Subject reuses its slot. At capacity, new Subjects retain their ordinary network policy without scan detection and egress logs a warning. Frequent control-plane actions can reduce coverage because the sampler skips detection while an action holds the registry update gate.

| Blocked sample | Treatment |
|---|---|
| `FORWARD` from an active binding | Count the original destination and port toward detection. |
| `INPUT` classified as `gateway_mitm_direct` | Count only the exact gateway and configured MITM port for that binding. |
| Other `INPUT` drops, including DNAT traffic without a reliable original destination | Retain audit and drop counters only. |
| Unknown or inactive source, missing kernel timestamp or hook, timestamp at or before activation or in the future | Exclude from detection. |

### Recovery and events

Quarantine blocks new and established traffic to and from the slot, including gateway DNS and matching IPv6 neighbor discovery traffic. Other Subjects keep their own policies. The egress container requires the same trusted policy volume across restarts. It restores `<sandboxUID>.quarantine` markers before binding replay and fails startup on invalid or ambiguous records. If a successor claims the old address before the quarantined Subject registers again, the successor can use that address and isolation follows the original Subject to its new address. Removal or takeover of a registered Subject retires its marker. Moving to another Pod without the state volume loses this guarantee.

During replay, a Subject awaiting a new address can have a version 2 marker without a slot address. Versions of egress that understand only version 1 markers refuse to start with this volume until the Subject rebinds or is removed. Keep the marker intact across restarts.

In `detect` mode the audit event is `egress.scan_detected`. In `quarantine` mode, `egress.quarantined` waits for the kernel update and, when using credential-bound interception, a confirmed `Suspend` for the current registration. An unknown Subject triggers re-registration and another suspension attempt. A generation mismatch retains isolation and reports degraded lifecycle status.

Audit records and webhooks use the public sandbox name for `sandbox_id` and `sandboxId`, respectively. The internal Subject appears separately in `subject_id` and `subjectId`. Webhooks use `profile: fast-sandbox`. Evidence contains up to 16 unique destinations. Delivery is best effort. If the 64-event queue fills, the worker logs a warning and drops the new notification. Restoring an existing marker does not repeat the notification.

## Observability and Incident Response

- **Metrics**: Monitor `egress.quarantine.total{profile,trigger}`, `egress.quarantine.active`, and `egress.drop_telemetry.sampler_up` (`0` indicates `NFLOG` sampling failed at runtime and scan detection stopped — alert on `sampler_up == 0`). See [Telemetry](/guides/telemetry#egress-sidecar).
- **Releasing a quarantined sandbox**: There is no unquarantine API. Collect logs or use the configured sidecar forensic ports, then delete the sandbox. For Fast Sandbox, the Pool operator controls recycling.
