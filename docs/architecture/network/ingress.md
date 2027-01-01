---
title: Ingress
description: Architecture of the Kubernetes Ingress Gateway — stateless sandbox port routing, WebSocket and h2c gRPC proxying, TLS fronting, and lifecycle integration.
---

# Ingress Gateway

The Ingress Gateway (`components/ingress/`) is the data-plane entry point for Kubernetes sandboxes: a shared HTTP, WebSocket, and optional h2c gRPC reverse proxy that routes external client traffic to ClusterIP-only sandbox Pods and Fast Sandbox Fastlets with zero per-sandbox proxy configuration.

![Ingress routing](../../public/images/ingress-routing.svg)

## Request Routing Model

Every request identifies a `<sandbox-id, port>` pair through one of two addressing modes:

- **Header / Host mode (default)**: Extracted from the `OpenSandbox-Ingress-To: <sandbox-id>-<port>` header or a wildcard subdomain (`<sandbox-id>-<port>.example.com`).
- **URI mode**: Extracted from the path prefix `/<sandbox-id>/<port>/<path>` for clients that cannot customize headers or subdomains.

When [Secure Access](/guides/secure-access) is enabled, routes can carry a stateless cryptographic signature encoding the sandbox ID, port, expiration, and MAC.

Once parsed, the gateway resolves the target upstream against live informer caches (`BatchSandbox` endpoint annotations or `agent-sandbox` service FQDNs) or via FastPath gRPC for [Fast Sandbox](/architecture/fast-sandbox/networking) `fsb-` routes. Before forwarding, it strips platform control headers (`OpenSandbox-*`), appends the client address to `X-Forwarded-For`, and streams upstream responses **verbatim** without following redirects.

## Deterministic Error Semantics

Clients and SDKs can distinguish routing state directly from status codes:

| HTTP Status | gRPC Equivalent | Meaning |
|---|---|---|
| `403` | `PERMISSION_DENIED` | Forbidden internal route (such as control-plane-only `/internal/init` on `execd`) |
| `404` | `NOT_FOUND` | Sandbox does not exist or has already been deleted |
| `503` | `UNAVAILABLE` | Sandbox exists (or is waking) but has no ready upstream endpoint yet |
| `502` | `UNAVAILABLE` | Upstream transport or cluster infrastructure failure |

## Protocol Support and Connection Reuse

- **HTTP/1.1 & Upstream Pooling**: Each gateway replica shares a configurable upstream idle connection pool across sandbox targets (see [Ingress HTTP Connection Pool](/guides/ingress-connection-pool)).
- **WebSocket**: Native RFC 6455 bidirectional streaming over HTTP/1.1, preserving client subprotocols, `Set-Cookie` handshake headers, exact application close codes (`1008`, `4001+`), and frames up to 64 MiB for PTY and Jupyter workloads.
- **Native gRPC (h2c)**: Optional cleartext HTTP/2 (`gateway.h2cEnabled: true`) supporting unary and bidirectional streaming gRPC to container sandboxes on the same listener port (Fast Sandbox data-plane hops currently speak HTTP/1.1 only).

## Fronting ingress with TLS

The Ingress Gateway speaks cleartext HTTP/1.1 (plus optional h2c) and delegates TLS termination to an external L7 load balancer or reverse proxy:

![Ingress behind TLS](../../public/images/ingress-tls-l7.svg)

Because the gateway uses RFC 6455 HTTP/1.1 `Upgrade` handshakes and does **not** implement WebSocket-over-HTTP/2 (RFC 8441), your TLS terminator must deliver WebSocket upgrades to the gateway over **HTTP/1.1** (either by advertising `http/1.1` ALPN on browser-facing listeners, falling back to HTTP/1.1 for `Upgrade: websocket`, or translating RFC 8441 to RFC 6455).

The gateway trusts the `X-Forwarded-Proto` header it receives and forwards it to the sandbox. Configure your TLS terminator to set this header itself instead of passing on a value sent by the client.

## Health and Lifecycle Hooks

- **Liveness vs. shadow network readiness**: `/status.ok` reports process liveness for load balancers, while `/status.ok/network-readiness` classifies recent node-to-sandbox TCP dial outcomes (`OK` vs. `DEGRADED`) as a non-gating diagnostic signal for operators.
- **Activity observation & Wake-on-Access**: Because all client traffic transits the gateway, it serves as the observation and wake point for lifecycle automation — publishing throttled activity events for [Renew-on-Access](/guides/renew-on-access) (suppressible per probe with `OpenSandbox-Access-Renew: skip`) and parking incoming requests during [Auto-Pause & Wake-on-Access](/guides/auto-pause-wake) restores.
