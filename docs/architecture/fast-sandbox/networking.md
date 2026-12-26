---
title: Fast Sandbox Networking
description: High-level architecture of Fast Sandbox inbound route scopes, lazy FastPath resolution, and multi-subject outbound egress and Credential Vault enforcement.
---

# Fast Sandbox Networking

Because a single Fastlet pod hosts multiple Firecracker microVMs, Fast Sandbox replaces per-pod routing and per-sandbox sidecars with two high-density network planes:

- **Inbound (`Client → Ingress Gateway → Fastlet`)**: Stateless route verification and lazy FastPath endpoint resolution.
- **Outbound (`MicroVMs → Shared Fastlet Egress → External`)**: One shared egress control plane per Fastlet pod enforcing isolated DNS, `nftables`, and Credential Vault rules across N microVM subjects.

## Inbound Routing

### Signed route scopes vs. single-namespace wildcards

- **Signed `f1.` route scopes (Header and URI modes)**: `opensandbox-server` signs `(tenant namespace, sandbox ID, port)` locally using a key ring shared with `ingress-gateway`. Because signing requires no FastPath RPC or readiness wait, `getEndpoint` is instant and decoupled from VM boot; the gateway verifies the signature and resolves the live Fastlet upstream when traffic arrives.
- **Single-namespace wildcard hosts**: Operators serving a single trusted namespace can optionally expose unsigned `<fsb-sandbox-id>-<port>.<domain>` hostnames (protected by external network isolation or an authenticating front proxy).

### Lazy endpoint resolution

When a request arrives, `ingress-gateway` resolves the active Fastlet target via FastPath `ResolveEndpoint` (forwarding either directly to the Fastlet pod IP in `direct-fastlet-proxy` mode for minimum latency, or through a `central-proxy` hop). Because resolution happens on demand, routes automatically survive pause/resume migrations across different Fastlet pods without client-side cache invalidation. Unready sandboxes return `503` + `Retry-After` (or trigger [Auto-Pause & Wake-on-Access](/architecture/network/auto-pause-wake-on-access)).

Connections between `opensandbox-server`, `ingress-gateway`, and FastPath optionally enforce verified TLS and Kubernetes `TokenRequest` caller identities — see [Fast Sandbox System Authentication](/guides/fast-sandbox-system-auth).

## Outbound: one egress control plane, N subjects

Instead of spawning an egress container per microVM, each Fastlet pod runs a single egress process in the **`fast-sandbox` profile**, isolating each microVM as an independent **subject** keyed by its pre-provisioned network slot IP:

![Fast Sandbox network slots](../../public/images/fast-sandbox-network-slot.svg)

1. **Pre-provisioned slots**: Before any microVM exists, the Fastlet sets up dedicated per-slot veth pairs, gateways, and sibling-isolation CIDRs.
2. **Fail-closed subject state machine**: Via the pod-loopback Sandbox Actions protocol, each microVM registers in a `denying` state (`absent → denying → active`) and opens traffic **only** after its policy and vault state reach `data-plane-ready`.
3. **Source-IP kernel dispatch**: A shared loopback DNS proxy and per-subject `nftables` chains classify traffic by slot source IP (`ip saddr`), enforcing cluster-wide security overlays (`deny.always`, `allow.always`, `reachable.ports.cap`), per-sandbox FQDN/CIDR/port policies, encrypted-DNS blocking, and optional [Chained Upstream Proxy](/guides/egress-upstream-proxy) containment.

### Credential delivery

For [Credential Vault](/guides/credential-vault), raw secrets never enter Kubernetes CRDs, `etcd`, or the microVM guest:

- The lifecycle server pushes complete vault revisions synchronously over FastPath's tenant-authorized handler relay directly to the Fastlet's egress process.
- Egress holds credentials in memory — backed by an optional fenced, pod-local `emptyDir` (`medium: Memory`) file so vault bindings survive egress container restarts without re-pushing, while automatically purging stale files if runtime incarnation fences mismatch.
- Across **pause and resume**, egress exports and re-imports the subject's vault bundle alongside the checkpoint before `data-plane-ready`, preserving zero-secret authentication even when the microVM resumes on a different Fastlet node.
- If the control plane abandons a pause before releasing the source VM, a compatible Fastlet cancels the matching Vault and Policy exports before thawing that VM. Cancellation preserves the local values and revisions, including the absence of a file. A completed checkpoint still follows the normal import path. Drain pending pauses before upgrading or downgrading either component. Upgrade egress first, then Fastlet. Legacy seals have no checkpoint identity and cannot be canceled this way.

### Interception mode

Each `SandboxPool`'s shared egress process operates in one of two L7 TLS interception modes:

- **`credential-bound` (default)**: Decrypts outbound TLS/443 connections **only** when the handshake SNI matches an active Credential Vault binding for that microVM subject (subject to per-sandbox and per-process decrypted connection budgets), passing unbound permitted HTTPS flows through opaquely. Removing a host binding immediately fences existing decrypted connections to that host.
- **`all` (intercept-all)**: Terminates TLS for all permitted HTTPS traffic across subjects, retaining full L7 request visibility for custom `mitmproxy` addons or audit pipelines at higher memory cost per active connection.

Because interception mode is a property of the hosting Fastlet pool, microVMs resuming onto a pool adopt that pool's configured mode. For operator tuning, HTTP/1.1 bound-host semantics, and rolling migration steps, see [Credential Vault](/guides/credential-vault).
