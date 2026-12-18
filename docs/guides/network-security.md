---
title: Sandbox Network Security
description: Enforce cluster-wide private CIDR isolation, dangerous-domain blocks, and TCP port caps across Pod sandboxes and Fast Sandbox.
---

# Sandbox Network Security

On a default Kubernetes cluster, untrusted sandbox Pods receive cluster-routable IPs with unrestricted outbound access — exposing peer sandboxes, internal ClusterIP services, node networks, cloud metadata endpoints (`169.254.169.254`), and abusive internet ports (`25`, mining pools). Native Kubernetes `NetworkPolicy` lacks FQDN filtering and struggles with high-churn per-sandbox isolation.

OpenSandbox enforces egress guardrails **inside the sandbox network namespace** (`[egress] mode = "dns+nft"`) using three operator-owned rule files under `/var/egress/rules/` that cannot be overridden by user `networkPolicy` requests. For internals, see [Egress Architecture](/architecture/network/egress).

## Rule Files and Evaluation Order

Require `[egress] mode = "dns+nft"` (default `dns` mode gates domain names only and cannot block direct-IP connections). All three files ignore `#` comments and blank lines:

| Order | File / Layer | Format | Semantics |
|---|---|---|---|
| **0 (TCP floor)** | `reachable.ports.cap` | One TCP port (`443`) or range (`8000-9000`) per line | **TCP port allowlist**: every unlisted TCP port (`1`–`65535`) is dropped unconditionally (port `53` DNS redirect still works). Missing/empty file disables the port cap. |
| **1** | `deny.always` | One IP, CIDR, or domain (`bad.org`, `*.bad.org`) per line | **Operator hard deny**: wins over `allow.always` and every user `networkPolicy`. |
| **2** | `allow.always` | One IP, CIDR, or domain per line | **Operator allow exception**: wins over user `deny` rules, loses to `deny.always` and `reachable.ports.cap`. |
| **3** | User `networkPolicy` | SDK / API `defaultAction` + `egress` rules | User-declared per-sandbox rules (first-match-wins within user rules). |

::: warning Domain Wildcards and Direct-IP Traffic
- `*.example.com` matches subdomains **only**, never the apex `example.com` — list both lines when blocking or allowing an entire domain.
- Domain entries in `deny.always` return `NXDOMAIN` at the DNS layer; they do not populate kernel IP deny sets. Under a user `defaultAction: "allow"` policy, workloads dialing raw IPs bypass domain denies — block internal/malicious IP ranges via CIDR rules in `deny.always` and prefer `defaultAction: "deny"` for user workloads.
:::

## Recommended Operator Baselines

::: code-group

```text [deny.always]
# 1. Internal cluster & cloud metadata CIDRs
10.244.0.0/16        # Kubernetes Pod CIDR
10.96.0.0/12         # Kubernetes Service CIDR
192.168.10.0/24      # Node network CIDR
169.254.169.254/32   # Cloud instance metadata service
172.30.0.0/24        # Fast Sandbox Fastlet slot bridge (match FAST_SANDBOX_NETWORK_CIDR)

# 2. Threat-intel / internal-only domains (list apex + wildcard)
malware-c2.example.net
*.malware-c2.example.net
*.corp-internal.example.com
```

```text [reachable.ports.cap]
# Allow only DNS, HTTP, and HTTPS outbound TCP (blocks SMTP 25, SSH 22, SMB 445, RDP 3389, etc.)
# Include any extra ports intercepted by transparent MITM if configured.
53
80
443
```

```text [allow.always]
# Optional: platform-approved shared endpoints or carved-out Service ClusterIP sub-ranges
```

:::

### Allowing specific in-cluster Kubernetes Services

Because `deny.always` wins over `allow.always`, putting the entire Service CIDR (`10.96.0.0/12`) in `deny.always` blocks all ClusterIPs even if you list a Service's FQDN in `allow.always`. To expose selected in-cluster Services safely:

1. Reserve a sub-range of your Service CIDR (for example, `10.96.128.0/17`) for sandbox-facing Services (`spec.clusterIP`), deny only the remaining half (`10.96.0.0/17`) in `deny.always`, and put `10.96.128.0/17` (plus optional FQDNs) in `allow.always`.
2. Users can then allow the Service FQDN in their sandbox `networkPolicy` without learning cluster CIDRs.

## Rollout by Runtime Backend

### 1. Pod sandboxes (Docker and Kubernetes `BatchSandbox` / `agent-sandbox`)

Pod sidecars read `/var/egress/rules/` from the egress container image:

1. Bake your rule files into a custom egress image:

```dockerfile
FROM opensandbox/egress:latest
COPY rules/ /var/egress/rules/
```

2. Configure `[egress]` in the server's `config.toml`:

```toml
[egress]
image = "registry.example.com/opensandbox/egress:hardened"
mode = "dns+nft"
```

::: warning Sidecar Injection Requires a `networkPolicy`
For Docker and Kubernetes on-demand Pod sandboxes, the Lifecycle Server attaches the egress sidecar **only when the creation request includes a `networkPolicy`** (or when running [Egress Forward Mode](/guides/egress-forward-mode)). Require callers to pass a `networkPolicy` (even `defaultAction: "allow"` with empty rules suffices to attach the sidecar and enforce operator rules). Pre-warmed Kubernetes `Pool` (`extensions.poolRef`) workloads reject per-request `networkPolicy` and must bake sidecar controls into the `Pool` template.
:::

### 2. Fast Sandbox (`fsb-`)

Fast Sandbox mounts an optional `egress-network-security-rules` `ConfigMap` into each Fastlet Pod at `/var/egress/rules` and **hot-reloads changes within ~2 minutes** (1-minute kubelet sync + 1-minute egress mtime poll, rebuilding the `inet opensandbox-fast-sandbox` table atomically and clearing stale DNS leases):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: egress-network-security-rules
  namespace: opensandbox-dataplane
data:
  deny.always: |
    10.0.0.0/8
    172.30.0.0/24
    169.254.169.254/32
  reachable.ports.cap: |
    53
    80
    443
```

- **Never mount with `subPath`**: Mount the whole ConfigMap volume at `/var/egress/rules` (`readOnly: true`, `optional: true`) so kubelet propagates updates.
- **Clearing rules**: Deleting a mounted ConfigMap leaves stale files in running Pods; patch `data` keys to empty strings instead and wait ~2 minutes for reload.

## Runtime Policy Persistence in Kubernetes

How runtime updates through `PATCH /policy` (or the SDK `patch_egress_rules` helpers) survive restarts depends on the runtime backend.

### Fast Sandbox (`fsb-`)

The egress sidecar owns a persisted per-subject policy record. Policy changes relayed from the lifecycle server update that record, and pause/resume snapshots carry it through `POLICY_EXPORT`/`POLICY_IMPORT`. Runtime updates therefore survive egress restarts and pause/resume for the same sandbox; a newly created sandbox still starts from its creation-time `networkPolicy`.

### Classic Pod sidecars (`BatchSandbox` / `agent-sandbox`)

For classic Pod sidecars, the creation-time `networkPolicy` is the bootstrap policy and is superseded when `OPENSANDBOX_EGRESS_POLICY_FILE` exists. `OPENSANDBOX_EGRESS_POLICY_FILE` is an allowed sandbox environment variable and is forwarded to the egress sidecar whenever a sidecar is attached (a create request with `networkPolicy`, or any sandbox in `egress.mode = "forward"`). Forward mode does not use the local policy file or policy API.

For `dns` and `dns+nft` sidecars, startup loads the policy file first, then `OPENSANDBOX_EGRESS_RULES`, then default deny. An existing empty or invalid policy file is authoritative and fails closed to default deny (it does not fall back to `OPENSANDBOX_EGRESS_RULES`); other read errors fail startup. Runtime `PATCH /policy` changes are written back to that file with fsync when the variable is set.

The Kubernetes server does not mount a per-sandbox PVC into the egress sidecar, and template container `volumeMounts` apply only to the main container. A policy file in the egress container rootfs can survive Kubernetes pause/resume because snapshots commit and restore the rootfs of every Pod container, including the `egress` sidecar; mounted-volume contents (for example an `emptyDir`) and in-memory state do not survive Pod replacement or pause/resume. Without a policy file, runtime updates exist only in sidecar memory and are lost on Pod replacement.

When a runtime mutation is not persisted by one of the mechanisms above, keep the desired policy in your control plane and reapply it after the sandbox becomes `Running` (or recreate the sandbox with the same `networkPolicy`). Avoid relying on runtime `PATCH` mutations as durable state.

## Verification and Runtime Caveats

- **Verify live nftables state**: Run `nft list table inet opensandbox` (sidecar) or `nft list table inet opensandbox-fast-sandbox` (Fastlet) to confirm the port-cap complement and deny sets, and monitor denied counters via [Telemetry](/guides/telemetry#egress-sidecar) and [Kernel Drop Telemetry](/guides/egress-drop-telemetry).
- **Incompatible layers**: Egress `dns+nft` works with `runc` and Kata Containers, **not** gVisor (see [Compatibility Matrix](/guides/secure-container#compatibility-matrix)) and **not** transparent service-mesh sidecars (exclude sandbox Pods from Istio/Envoy injection).
- **Revoking established connections**: On classic Pod sidecars, pass `?dropEstablished=true` when calling `PATCH` or `DELETE /sandboxes/{sandboxId}/networkpolicy` to sever existing keep-alive connections to newly denied destinations immediately.
