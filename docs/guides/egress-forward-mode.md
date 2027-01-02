---
title: Egress Forward Mode
description: Tunnel all sandbox outbound TCP traffic via HTTP CONNECT to a centralized egress gateway without local TLS interception.
---

# Egress Forward Mode

Egress Forward Mode (`[egress] mode = "forward"`) delegates outbound policy and credential enforcement to an external centralized gateway such as [agentgateway](https://github.com/agentgateway/agentgateway) (see the runnable [Agentgateway Egress example](/examples/agentgateway-egress)). Instead of running per-sandbox FQDN policies or local MITM TLS decryption, the egress sidecar captures all outbound IPv4 TCP via `nftables` and tunnels every connection byte-for-byte over authenticated HTTP/1.1 `CONNECT` with verified sandbox identity headers.

```text
sandbox workload: connect(203.0.113.10:443)
   │  nftables TCP redirect (shared network namespace)
   ▼
egress sidecar ──► CONNECT 203.0.113.10:443
                   Proxy-Authorization: <platform secret>
                   OpenSandbox-Sandbox-Id: <sandbox-id>
                   OpenSandbox-Sandbox-Namespace: <k8s-namespace>   # Kubernetes only
                   OpenSandbox-Tenant-Name: <tenant-name>           # Kubernetes multi-tenant only
   ▼
central gateway ──► inspects SNI / Host, applies policy or credentials ──► origin
```

## Impact on Sandbox Users

When a server runs in `forward` mode, **every** sandbox automatically receives the forwarder sidecar:

- **Omit `networkPolicy` and `credentialProxy`**: Create sandboxes without `networkPolicy` or `credentialProxy` (passing either field, calling `PATCH`/`DELETE /networkpolicy`, or passing `OPENSANDBOX_EGRESS_*` env vars is rejected with `400 Bad Request`).
- **Supported backends**: Docker (`network_mode = "bridge"`, without `[secure_runtime]`) and non-pooled Kubernetes Pod sandboxes (`BatchSandbox` and `agent-sandbox`). Kubernetes `extensions.poolRef`, Fast Sandbox (`templateId`), Windows sandboxes, and `gVisor` are rejected with `400`.
- **Protocol boundaries**: Only IPv4 TCP is tunneled. Non-DNS UDP (including QUIC), ICMP, IPv6 TCP, and link-local `169.254.0.0/16` traffic are dropped fail-closed. If the central gateway terminates TLS, bake the gateway's root CA into your sandbox image.

## Server Configuration (Administrators)

Configure `mode = "forward"` and `[egress.upstream_proxy]` (`url` and `authorization` are both required) in the Lifecycle Server's `config.toml`:

::: code-group

```toml [Kubernetes (BatchSandbox / agent-sandbox)]
[runtime]
type = "kubernetes"
execd_image = "opensandbox/execd:latest"

[kubernetes]
namespace = "opensandbox"
workload_provider = "batchsandbox"   # or "agent-sandbox"

[egress]
image = "opensandbox/egress:latest"
mode = "forward"
# Optional policy-enforcing DNS resolver(s); REFUSED is final with no fallback
# dns_upstreams = ["10.96.0.53:53"]

[egress.upstream_proxy]
url = "https://gateway.example.com:3000"
authorization = "Bearer <platform-gateway-token>"
# Optional Secret (key `ca.crt`) mounted into the egress sidecar only:
# ca_secret_name = "gateway-ca"
```

```toml [Docker (Bridge Mode)]
[runtime]
type = "docker"

[docker]
network_mode = "bridge"

[egress]
image = "opensandbox/egress:latest"
mode = "forward"
# dns_upstreams = ["10.0.0.53"]

[egress.upstream_proxy]
url = "https://gateway.example.com:3000"
authorization = "Bearer <platform-gateway-token>"
# ca_cert_path = "/etc/ssl/private-ca/gateway-ca.pem"
```

:::

- **Fail-closed startup & runtime**: Workloads never start before the `nftables` fence is active (`egress-init` initContainer on Kubernetes; sidecar readiness gate on Docker), run without `NET_ADMIN`/`NET_RAW`, and cannot dial the gateway directly without the forwarder's kernel socket mark. If the central gateway is unreachable, sidecar `/healthz` reports `503` (`"gateway":"unreachable"`) and outbound connections reset with no direct-dial fallback.

## Central Gateway Requirements

Your upstream `CONNECT` gateway must:

1. Require `Proxy-Authorization` on every `CONNECT` tunnel and trust `OpenSandbox-Sandbox-Id`, `OpenSandbox-Sandbox-Namespace`, and `OpenSandbox-Tenant-Name` **only** on authenticated tunnels.
2. Connect upstream using the authorized **hostname** (from TLS SNI or HTTP `Host`), never trusting the raw `CONNECT` destination IP for hostname-based allowlists.
3. Reject tunnels lacking a verifiable hostname (no SNI, ECH, or arbitrary non-TLS TCP) unless explicitly permitted by an `IP:port` rule, and block outbound dials from the gateway itself to private/link-local CIDRs.
4. Pair with `dns_upstreams` pointing to a policy-enforcing DNS resolver if you need to prevent DNS tunneling exfiltration.
