---
title: Egress
description: High-level architecture of OpenSandbox outbound network control — two-layer DNS and nftables filtering, platform security overlays, and L7 TLS credential injection.
---

# Egress

`egress` (`components/egress/`) enforces outbound network policy and zero-secret credential injection for sandboxes. Because it runs inside the sandbox's network boundary while the user workload drops `NET_ADMIN`, every outbound packet passes through it transparently without requiring proxy environment variables or application cooperation.

![Egress control flow](../../public/images/egress-control-flow.svg)

## Deployment Topologies

| Runtime Backend | Deployment Model |
|---|---|
| **Docker (`bridge`)** | Dedicated sidecar container; the sandbox container joins the sidecar's network namespace |
| **Kubernetes Containers** | Pod sidecar container holding the Pod's sole `NET_ADMIN` capability (for `Pool` workloads, define the sidecar in the Pool template) |
| **Fast Sandbox MicroVMs** | One shared egress process per Fastlet Pod enforcing isolated per-subject policies across N microVMs by source IP ([Fast Sandbox Networking](/architecture/fast-sandbox/networking)) |

## How interception works

Outbound control operates across up to three layers, depending on the configured `[egress].mode`:

1. **Layer 1 — DNS Filtering (`dns` and `dns+nft`)**: Port-53 traffic is redirected to an in-process DNS proxy. Denied domains return `NXDOMAIN`; allowed domains resolve via upstream DNS, and in `dns+nft` mode their resolved IPs are atomically installed into kernel allow sets before the DNS answer is returned.
2. **Layer 2 — Packet Enforcement (`dns+nft`)**: `nftables` enforces strict default-deny at Layer 3/4. Static IP, CIDR, and TCP destination-port rules combine with bounded-lease DNS-learned IP grants (refreshed while authorized TCP connections remain active). Encrypted DNS escape hatches — DNS-over-TLS (`853`) and optionally known DoH endpoints — are blocked so workloads cannot bypass Layer 1.
3. **Layer 3 — Transparent L7 TLS Proxy or Forward Tunnel**:
   - **Transparent MITM (`dns+nft` + Credential Vault / L7 addons)**: Intercepted HTTP/HTTPS ports (`80`/`443` by default) redirect into an embedded `mitmproxy` instance for header-level secret injection, custom L7 addons, or [Chained Upstream Proxy](/guides/egress-upstream-proxy) `CONNECT` routing.
   - **Forward Mode (`forward`)**: Disables local policy/TLS inspection and tunnels all allowed TCP connections byte-for-byte via HTTP `CONNECT` (with sandbox and tenant identity headers) to an external corporate egress gateway (see [Egress Forward Mode](/guides/egress-forward-mode)).

### Rule Precedence and Platform Overlays

<span id="precedence"></span>Rules evaluate in strict fail-closed order so tenant or request-level `networkPolicy` can never override cluster guardrails:

```text
1. Reachable TCP port cap (reachable.ports.cap complement → always deny)
2. Platform deny floor (deny.always — e.g., internal VPC/metadata CIDRs)
3. Platform allow floor (allow.always)
4. Per-sandbox networkPolicy (deny rules beat allow rules; live-mutable via API)
5. Sandbox defaultAction (deny or allow)
```

Platform overlay files hot-reload automatically without restarting sandboxes, publishing only after kernel `nftables` transactions succeed. See [Sandbox Network Security](/guides/network-security) for cluster configuration.

## Design Principles

- **Fail-closed startup and updates**: If redirect rules, CA trust stores, or upstream proxy containment cannot be established, the process refuses readiness or exits rather than degrading into open pass-through. On Kubernetes `forward` mode, an `egress-init` container installs a bootstrap default-deny fence before any workload container starts.
- **Port-scoped L4 control**: IP, CIDR, or targetless rules can restrict TCP destination ports (for example blocking port `25` globally), while domain rules remain DNS-scoped without port lists. Policy updates can optionally tear down established keep-alive connections (`?dropEstablished=true`) to newly revoked destinations.
- **Trust delivered, not disabled**: When transparent TLS interception is active, bootstrap scripts install the MITM public CA into system, OpenSSL, NSS, and JVM trust stores (and watch for CA rotation) while keeping the CA private key strictly isolated inside egress storage. Workloads keep standard TLS certificate verification enabled.

## Transparent TLS Interception (L7)

<span id="experimental-runtime-fault-containment"></span>Transparent TLS interception underpins [Credential Vault](/guides/credential-vault): secrets live exclusively in egress memory (or fenced pod-local egress storage on Fast Sandbox), and authentication headers (Bearer, Basic, API keys, or external token-exchange headers) are injected as outbound HTTPS requests stream through the proxy.

To balance L7 visibility against resource overhead and blast radius, OpenSandbox supports two TLS interception strategies:

- **Intercept-all (`all`)**: Decrypts all permitted HTTPS traffic on intercepted ports, providing full L7 visibility for custom `mitmproxy` addons and request auditing alongside Credential Vault injection.
- **Credential-bound (`credential-bound`)**: Default on Fast Sandbox (and available experimentally on container sidecars via OSEP-0023). Only TLS handshakes whose SNI matches an active Credential Vault binding are decrypted (bounded by per-sandbox and per-process connection budgets); unbound permitted HTTPS flows pass through opaquely without TLS termination, and uncertain runtime state triggers fail-closed transport fencing. See [Credential Vault](/guides/credential-vault) for operational trade-offs and HTTP/1.1 boundaries.

## Fast Sandbox Subject Containment

The Fast Sandbox profile shares one egress process across multiple sandboxes. The registry maps a sampled source address to the active Subject and its current binding. The detector accepts only samples with a known kernel hook and an observation time after the most recent activation. Returning to deny-first invalidates the cutoff until reactivation. Policy updates on an active binding preserve the cutoff. A new binding starts with an empty detection window. A pending decision follows the Subject across a rebind.

In quarantine mode, three filter chains in `inet opensandbox-fast-sandbox` run at priority `-150`. The `quarantine_in`, `quarantine_fwd`, and `quarantine_out` chains check IPv4 and IPv6 address sets before ordinary policy, including established connections and gateway DNS after DNAT. An atomic nftables update isolates the slot and flushes its dynamic leases. The shared DNS proxy refuses queries from that Subject before checking infrastructure domains.

The policy directory stores an atomic `<sandboxUID>.quarantine` marker for each isolated Subject. Startup restores isolation decisions and installs drops for markers with a slot address before replaying bindings. Takeover of a registered owner retires its marker. If the owner has yet to replay, egress persists the isolation decision without an address before releasing the old slot. When the owner registers again, the deny-first transaction isolates its new address and egress records that address in the marker.

With credential-bound interception, the existing Subject worker queues `Suspend` after `Register`, invalidates snapshot acknowledgements and revokes DNS evidence for HTTP connections. Rebinding or replacing the proxy process repeats the sequence. The quarantine event waits for the nftables update and confirmation from the current proxy process and registration. A separate worker handles webhook delivery so other Subjects can proceed. See [Scan Detection and Quarantine](/guides/scan-detection) for configuration and sampling limits.

## Service Mesh Compatibility

::: warning Incompatible with Transparent Mesh Sidecars and gVisor
Egress assumes sole ownership of transparent `iptables`/`nftables` traffic redirection inside the sandbox network namespace. Injecting a transparent service-mesh sidecar (such as Istio/Envoy) into sandbox Pods conflicts with egress packet redirection — exclude sandbox namespaces/pods from mesh sidecar injection. Similarly, gVisor's user-space network stack lacks required `nftables` hooks; use **Kata Containers** or **Firecracker** when pairing egress enforcement with strong VM isolation ([Secure Container compatibility](/guides/secure-container#compatibility-matrix)).
:::

## Observability (OpenTelemetry)

- **OTLP Metrics**: Exports bounded-cardinality counters for denied packets, DNS policy denials vs. upstream resolver errors, `nftables` apply errors, and TLS admission outcomes — never attaching queried domain names or destination IPs as metric labels ([Telemetry — Egress](/guides/telemetry#egress-sidecar)).
- **Kernel Drop Telemetry & Scan Containment**: Opt-in [Kernel Drop Telemetry](/architecture/network/egress-drop-telemetry) instruments drop verdicts with named counters and rate-limited NFLOG packet-header sampling, feeding optional [Scan Detection and Quarantine](/guides/scan-detection) to automatically fence sandboxes exhibiting horizontal or vertical port-scanning behavior.
