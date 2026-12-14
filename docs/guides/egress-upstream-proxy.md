---
title: Chained Upstream Proxy
description: Route outbound traffic from policy-enforced sandboxes through a mandatory corporate HTTP CONNECT proxy.
---

# Chained Upstream Proxy

Chained Upstream Proxy (`[egress.upstream_proxy]` with `[egress] mode = "dns+nft"`) enforces per-sandbox `networkPolicy` and [Credential Vault](/guides/credential-vault) header injection locally inside the egress sidecar **first**, and then forwards allowed HTTP/HTTPS traffic through a mandatory corporate forward proxy via HTTP/1.1 `CONNECT`.

::: tip Chained Upstream Proxy vs. Egress Forward Mode
- **Chained Upstream Proxy (`mode = "dns+nft"`)**: Local FQDN policy + local Credential Vault MITM inside the sidecar, chaining allowed HTTP/HTTPS (`80`/`443`) to an external web proxy.
- **[Egress Forward Mode](/guides/egress-forward-mode) (`mode = "forward"`)**: No local MITM or per-sandbox `networkPolicy`; tunnels all IPv4 TCP connections with sandbox identity headers to a policy-enforcing central gateway (such as `agentgateway`).
:::

## Prerequisites and Compatibility

- **Sandbox creation requirements**: Caller must supply a `networkPolicy` and enable transparent MITM (`credentialProxy.enabled = true`, or `OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT=true`).
- **Supported runtimes**:
  - **Docker** (`[docker] network_mode = "bridge"`, `runc`)
  - **Kubernetes non-pooled Pods** (`BatchSandbox` and `agent-sandbox` with `runc` or `Kata`)
- **Unsupported combinations (`400 Bad Request`)**: `gVisor`, pre-warmed Kubernetes `Pool` (`extensions.poolRef`), Fast Sandbox (`networkPolicy` is rejected on Fast Sandbox while `upstream_proxy` is configured), and Pods injected with a transparent service-mesh sidecar (Istio/Envoy).

## Server Configuration

Proxy settings are Lifecycle-Server-wide and apply to newly created sandboxes (existing sidecars keep their creation-time configuration until recreated):

::: code-group

```toml [Kubernetes (config.toml)]
[egress]
image = "opensandbox/egress:latest"
mode = "dns+nft"

[egress.upstream_proxy]
url = "https://proxy.corp.example.com:8443"
# Optional complete Proxy-Authorization header value (mounted into egress sidecar only):
# authorization = "Basic <base64>"
# Optional Secret (fixed key `ca.crt`) in the sandbox namespace for private proxy CAs:
ca_secret_name = "upstream-proxy-ca"
```

```toml [Docker (config.toml)]
[docker]
network_mode = "bridge"

[egress]
image = "opensandbox/egress:latest"
mode = "dns+nft"

[egress.upstream_proxy]
url = "https://proxy.corp.example.com:8443"
# authorization = "Basic <base64>"
# Absolute host path on the Docker daemon host (mounted read-only into egress sidecar only):
ca_cert_path = "/etc/ssl/certs/proxy-ca.pem"
```

:::

- **Credential separation**: `authorization` is sent exclusively as `Proxy-Authorization` on the outer `CONNECT` hop, while [Credential Vault](/guides/credential-vault) secrets are injected only into the inner request to the target origin. Note that `authorization` is passed via egress container environment variables, so restrict `kubectl get pod -o yaml` / `docker inspect` access to operators.

## Protocol Support and Boundaries

| Traffic Type | Supported | Notes |
|---|---|---|
| HTTP/1.1 & HTTP/2 (`80`, `443`) | Yes | Application targets may negotiate HTTP/2; the outer forward-proxy hop always uses HTTP/1.1 `CONNECT`. |
| Extra intercepted TCP ports | Yes (no Vault) | Intercepted when configured, without Credential Vault injection. |
| Streaming & SSE | Yes | Streamed bodies skip body placeholder substitution; upstream HTTP/1.1 origins that close without draining request bodies can trigger TCP RST tail truncation. |
| TLS pass-through (`ignore_hosts` / no-SNI) | No | Non-empty `ignore_hosts`, `tcp_hosts`, or `udp_hosts` fails startup; no-SNI traffic is refused fail-closed. |
| UDP / QUIC | No | Dropped fail-closed (no direct-dial fallback). |

## Troubleshooting

| Symptom | Common Cause | Resolution |
|---|---|---|
| Server fails to start | Invalid `url`, non-absolute `ca_cert_path`, or setting both `ca_cert_path` and `ca_secret_name` | Fix `[egress.upstream_proxy]` fields and restart the server. |
| Sandbox creation fails (`400`) | Missing `networkPolicy` or `credentialProxy`, or running on `gVisor`, `poolRef`, or Fast Sandbox | Enable `networkPolicy` + `credentialProxy` on a supported Docker or non-pooled Kubernetes runtime. |
| Pod stuck in `ContainerCreating` | `ca_secret_name` Secret (or key `ca.crt`) missing in the sandbox namespace | Create the Secret with key `ca.crt` in every sandbox namespace. |
| Requests fail with TLS errors or `407` | Missing private CA bundle, proxy SAN mismatch, or invalid `authorization` value | Update `ca_secret_name` / `ca_cert_path` or `authorization`, restart the server if config changed, and recreate sandboxes. |
