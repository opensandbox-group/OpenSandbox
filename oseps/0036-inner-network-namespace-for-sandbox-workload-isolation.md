---
title: Inner Network Namespace for Sandbox Workload Isolation
authors:
  - "ssup2"
creation-date: 2026-12-04
last-updated: 2026-12-04
status: draft
---

# OSEP-0036: Inner Network Namespace for Sandbox Workload Isolation

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

This proposal adds an opt-in **Proxied Network mode** that runs sandbox user processes inside a dedicated **inner network namespace** connected to the pod network namespace through a single veth pair. All egress enforcement — DNS filtering, nftables default-deny, and mitmproxy interception — stays on the pod side of the veth boundary, so no enforcement element lives in a namespace the untrusted workload can touch. As a secondary effect, sandbox-originated traffic reaches the egress sidecar on the FORWARD path rather than OUTPUT, which allows sandbox pods to coexist with transparent service meshes (Istio/Envoy) under a CIDR-scoped outbound capture configuration.

## Motivation

Today the sandbox workload and the egress sidecar share one network namespace (`docs/architecture/network/egress.md`). Enforcement relies on iptables REDIRECT and nftables rules installed in that shared namespace, and on the server dropping `NET_ADMIN` from the application container. This has two structural consequences:

1. **The enforcement boundary is a capability, not a namespace.** If user code ever obtains `NET_ADMIN` in the shared namespace — through a container runtime vulnerability, an operator misconfiguration, or an image that must legitimately run privileged tooling — it can flush the egress rules and bypass the policy entirely. OSEP-0018's privilege layering reduces this risk but still defends the same shared namespace rather than removing the workload from it.
2. **Transparent service meshes are incompatible by construction.** Mesh sidecars rewrite outbound traffic in the same namespace the egress sidecar already rewrites, so the documented guidance is to exclude sandbox pods from mesh injection (`docs/architecture/network/egress.md`, "Service mesh" section). Platform operators running Istio for mTLS to internal services must choose between mesh identity and sandbox egress control.

Moving the workload into an inner namespace resolves both: the guiding principle is that **no enforcement element is placed on the user side of the boundary** — inspection, header injection, and blocking all happen on the pod namespace side, out of the workload's reach, and the pod namespace OUTPUT path carries only trusted, egress-proxy-originated sockets that a mesh sidecar can safely capture.

### Goals

- Run all sandbox user processes (entrypoint, `/command`, `/code`, PTY, isolated sessions) inside an inner network namespace whose only interface is one end of a veth pair; the default route is the only path out.
- Keep every enforcement element (DNS proxy, nftables engine, mitmproxy, Credential Vault injection) in the pod network namespace. `NET_ADMIN` inside the inner namespace affects only the inner namespace.
- Preserve the existing egress policy semantics of OSEP-0001 (FQDN allow/deny, `dns` and `dns+nft` modes) and OSEP-0023 (credential-bound TLS interception) unchanged from the user's point of view, including the fail-closed property for redirected and re-originated flows.
- Preserve the inbound path: Kubernetes ingress endpoints and the Docker execd proxy keep reaching user listeners that now live in the inner namespace.
- Allow sandbox pods to join a service mesh for **HTTP(S) traffic to configured mesh CIDRs**: connections re-originated by the egress proxy toward those CIDRs are captured by the mesh sidecar and carry mesh identity (mTLS), while allowlisted external destinations are dialed outside the mesh capture range and egress directly.
- Opt-in rollout with no behavior change for existing deployments.

### Non-Goals

- Replacing OSEP-0018 privilege layering. Capability dropping, seccomp, and `no_new_privs` remain the first line of defense; this proposal adds a namespace boundary behind it.
- Changing the Fast Sandbox (OSEP-0022) data plane in the first iteration. Fastlet slots already use per-subject veth attachments; aligning the two models is follow-up work.
- Mesh identity for non-HTTP(S) protocols (bare gRPC on non-standard ports, databases, raw TCP). The initial mesh-coexistence claim is limited to ports the egress proxy intercepts (80/443); a CIDR-scoped L4 relay for additional mesh ports is sketched as an extension, not committed here.
- Inter-sandbox east-west networking changes or IPv6-specific design (tracked separately if needed).
- Supporting gVisor runtimes (nftables `nat` is unsupported there today).

## Requirements

- Must work on stock Kubernetes and Docker runtimes without node-level agents: namespace and veth setup happens entirely inside the pod's network namespace (`CAP_NET_ADMIN` confined to bootstrap and the egress sidecar).
- Fail-closed: if inner namespace setup fails, the sandbox must not start with an unconfined network, and flows that are redirected into local proxies must remain subject to policy verdicts equivalent to today's.
- Inbound compatibility: sandbox endpoint and proxy semantics (`components/ingress`, execd web proxy) must be preserved without API changes.
- No user-visible API change for existing `networkPolicy` semantics; the mode is selected by server/pool configuration.
- Mesh coexistence must be achievable with standard mesh configuration (annotations such as `traffic.sidecar.istio.io/includeOutboundIPRanges` and `excludeInterfaces`), without forking the mesh.

## Proposal

Introduce a per-sandbox **Proxied Network mode**:

```
┌─────────────────────────────────────────────────────────────────────┐
│ Sandbox Pod = pod network namespace                                 │
│                                                                     │
│  ┌───────────────────────────┐                                      │
│  │ Inner network namespace   │     ┌──────────────┐   mTLS          │
│  │                           │     │ Istio Envoy  ├────────► internal│
│  │  user process             │     │ (optional)   │         mesh svc│
│  │  (untrusted code,         │     └──────▲───────┘                 │
│  │   NET_ADMIN affects       │            │ re-originated to        │
│  │   inner netns only)       │            │ mesh.cidrs only         │
│  │        │ all egress       │     ┌──────┴────────┐                │
│  │        ▼ (default route)  │     │ Egress / CV   │   direct       │
│  │     veth0 ◄── veth pair ──┼──►  │ proxy sidecar ├──────► external│
│  └──────────▲────────────────┘veth1│ (inspection,  │      (allowlist)│
│             │ inbound DNAT         │  MITM headers)│                │
│             │ (ingress/execd)      └───────────────┘                │
│                                                                     │
│  execd (init, PID 1) creates the inner netns + veth at bootstrap;   │
│  an inner-netns launcher stays resident for later process launches  │
└─────────────────────────────────────────────────────────────────────┘
```

- At bootstrap, before any user code runs, the sandbox init (execd as PID 1, OSEP-0018) creates the inner namespace and veth pair, moves `veth0` inside, and installs the default route. execd then forks a **namespace-resident launcher** inside the inner namespace; all subsequent user process launches (entrypoint, `/command`, `/code`, PTY, isolated sessions) are delegated to this launcher over a local IPC channel, so children inherit the inner namespace by fork without requiring `setns(2)` privileges later.
- The pod-side peer `veth1` is where interception attaches: PREROUTING REDIRECT rules steer DNS and HTTP(S) arriving from the inner namespace into the DNS proxy and mitmproxy, which in this mode listen on the `veth1` address rather than loopback. Redirected flows are locally delivered, so the nftables **input hook is authoritative** for them (mirroring the Fast Sandbox gateway design in `components/egress/pkg/fastsandboxnft/`), the **forward hook** holds the default-deny for passthrough flows, and the existing **output hook** lease enforcement continues to govern the egress proxy's re-originated sockets.
- Inbound connectivity is preserved by a pod-side DNAT layer: connections arriving at the pod IP (Kubernetes ingress endpoints) or at loopback from execd's Docker web proxy on user-facing ports are DNAT'd across the veth to the inner namespace address, so user listeners keep working unchanged.
- For mesh coexistence, the mesh sidecar's outbound capture is scoped to the configured internal CIDRs (`includeOutboundIPRanges` = `mesh.cidrs`) and the veth path is excluded (`excludeInterfaces: veth1`). The egress proxy re-originates workload connections from the pod namespace: dials toward `mesh.cidrs` fall inside the capture range and receive mesh identity/mTLS, while allowlisted external dials fall outside it and egress directly without traversing Envoy.

### Notes/Constraints/Caveats

- The inner namespace uses a link-local /30 (e.g. from `169.254.0.0/16`) so it never collides with cluster CIDRs; pod-side SNAT to the pod IP keeps return routing and mesh source attribution working for forwarded flows.
- `ip_forward` must be enabled inside the pod namespace only; node sysctls are untouched.
- DNS, UDP, and ICMP from the workload follow the same veth path; the existing DNS-proxy lease flow (OSEP-0001) is unchanged apart from the hook and bind points.
- Mesh identity applies to traffic the egress proxy re-originates, i.e. intercepted HTTP(S); in-mesh services on other ports are reachable through the passthrough path but without mesh identity (see Non-Goals).
- Sandbox-to-sandbox and sandbox-to-pod hairpin traffic now has an extra hop through the veth pair; benchmarks must quantify this.

### Risks and Mitigations

- **Latency/throughput overhead of the extra hop and re-origination.** Mitigate: veth pairs are intra-kernel; measure with the `benchmark/` harness before promoting beyond opt-in.
- **Setup complexity at bootstrap (race with user code).** Mitigate: execd creates the namespace and the resident launcher before exec'ing the entrypoint; failure aborts sandbox start (fail-closed), consistent with the egress readiness gate.
- **Policy bypass through the redirected-local path.** PREROUTING REDIRECT moves flows from the forward hook to local delivery; without input-hook enforcement a direct-IP request would reach the proxies unchecked. Mitigate: input-hook rules scoped to `veth1` admit only the proxy ports, proxies enforce verdicts against the original destination, and re-originated sockets remain subject to the output-hook lease rules exactly as today.
- **Divergence between pod-sandbox and fast-sandbox data planes.** Mitigate: reuse the slot/veth and non-loopback listener conventions from OSEP-0022 where possible; convergence is listed as follow-up.
- **Mesh misconfiguration could re-capture forwarded traffic or miss the CIDR scope.** Mitigate: document the required annotations (`includeOutboundIPRanges`, `excludeInterfaces`) as a matched pair with `mesh.cidrs`, and add an e2e that runs with Istio injected asserting both the mTLS path and the direct external path.

## Design Details

Namespace and interface layout (performed by execd `--init` during bootstrap, requires `CAP_NET_ADMIN` + `CAP_SYS_ADMIN` only during this phase):

1. Create the inner namespace via `unshare`/netlink and the veth pair `veth0`/`veth1`; move `veth0` into the inner namespace.
2. Inner namespace: assign `169.254.x.1/30` to `veth0`, bring up `lo`, install `default via 169.254.x.2`.
3. Pod namespace: assign `169.254.x.2/30` to `veth1`, enable `net.ipv4.ip_forward`, SNAT inner-sourced forwarded traffic to the pod IP.
4. Fork the namespace-resident launcher into the inner namespace. The launcher holds the namespace open and services process-launch requests from execd over a unix socket; launched children inherit the inner namespace, so no later `setns(2)` (and therefore no retained `CAP_SYS_ADMIN`) is needed.
5. Install the inbound DNAT rules (below), then drop the setup capabilities from execd's effective and bounding sets; the OSEP-0018 privilege prelude applies unchanged to every launched user process.

Interception and enforcement rules (pod namespace, managed by the egress sidecar as today, with mode-specific hook and bind points):

| Concern                     | Today (shared netns)                    | Proxied Network mode                                             |
|-----------------------------|-----------------------------------------|------------------------------------------------------------------|
| DNS interception            | `nat OUTPUT` REDIRECT :53 → `127.0.0.1` | `nat PREROUTING -i veth1` REDIRECT :53 → listener on `veth1` addr |
| HTTP(S) interception        | `nat OUTPUT` REDIRECT :80/443 → mitm on loopback | `nat PREROUTING -i veth1` REDIRECT → mitm bound on `veth1` addr |
| Redirected-flow enforcement | `output` hook (same flow)               | `input` hook authoritative (proxy ports only, original-dst verdicts) |
| Passthrough default-deny    | `output` hook                           | `forward` hook (deny-first, DNS-learned leases)                  |
| Re-originated sockets       | `output` hook leases                    | `output` hook leases (unchanged)                                 |
| Workload `NET_ADMIN`        | must be dropped                         | bounded by inner netns (defense-in-depth)                        |

Non-loopback binds follow the existing Fast Sandbox gateway precedent (`components/egress/fastsandbox.go`, `components/egress/pkg/mitmproxy/launch.go`), which already runs DNS and mitmproxy listeners on non-loopback addresses with input-hook scoping.

Inbound path:

- Kubernetes: ingress resolves the pod endpoint and dials `podIP:port` as today (`components/ingress/pkg/proxy/url.go`); a `nat PREROUTING` DNAT rule on the pod namespace translates user-facing ports to `169.254.x.1`, and the conntrack reverse path restores the pod IP on replies. Infra ports (execd control, egress proxy, mesh sidecar) are excluded from the DNAT range.
- Docker: execd's web proxy currently dials `127.0.0.1:<port>` (`components/execd/pkg/web/proxy.go`); in proxied mode it dials `169.254.x.1:<port>` directly (execd knows the mode and the inner address), avoiding loopback DNAT special cases.
- User listeners bind inside the inner namespace without any code change in workloads.

Configuration:

- Server TOML `[egress] network_mode = "proxied"` (default: current behavior).
- Kubernetes: pool/template flag surfaced the same way as the egress `mode` today; execd receives `EXECD_INNER_NETNS=1` and the inner /30 via the bootstrap environment.
- New `[egress] mesh.cidrs` list consumed by both the egress proxy (re-originate without TLS interception for matches, so mesh mTLS applies end-to-end) and the documented mesh annotations (`includeOutboundIPRanges` must equal `mesh.cidrs`).
- Mesh coexistence documented in `docs/architecture/network/egress.md`, replacing the current "exclude sandbox pods from mesh injection" guidance for this mode and stating the HTTP(S)-only identity scope.

Extension (not committed in this OSEP): a CIDR-scoped L4 relay that intercepts additional configured TCP ports toward `mesh.cidrs` and re-originates them for mesh capture, extending mesh identity beyond 80/443.

## Test Plan

- **Unit**: netlink setup/teardown in execd (namespace, veth, routes, SNAT, DNAT, resident launcher lifecycle); rule generation for the PREROUTING/input/forward hook variants and non-loopback binds in `components/egress`.
- **E2E (regression)**: run the existing egress e2e suites (`dns`, `dns+nft`, credential injection) under `network_mode = "proxied"` — identical verdicts expected, including direct-IP HTTP(S) requests that must be denied via the input-hook/original-destination path.
- **E2E (inbound)**: Kubernetes ingress endpoint and Docker execd proxy round-trips against a listener bound by user code in the inner namespace.
- **E2E (isolation)**: grant `NET_ADMIN` to a workload inside the inner namespace, flush all tables it can see, and assert pod-side enforcement still blocks non-allowlisted egress (this is the property the current architecture cannot provide).
- **E2E (mesh)**: Kind cluster with Istio; sandbox pod with injected Envoy, `includeOutboundIPRanges` scoped to `mesh.cidrs`; assert an in-mesh HTTP(S) destination receives mTLS identity, an allowlisted external destination is reached directly without Envoy capture, and no double interception occurs on the veth path.
- **Benchmark**: `opensandbox-bench` comparison of shared-netns vs proxied mode for connection setup latency and bulk throughput, including the inbound DNAT path.

## Drawbacks

- More moving parts at bootstrap: namespace creation, the resident launcher, and the DNAT layer join the sandbox critical path, and debugging spans two namespaces.
- Slight per-flow overhead (veth hop + proxy re-origination) even for passthrough traffic, and an extra DNAT translation on inbound connections.
- Tools inside the sandbox that inspect pod networking (e.g. reading the pod IP from interfaces) observe the link-local address instead; workloads needing the pod identity must use the metadata already exposed by the server.
- Mesh identity is scoped to intercepted HTTP(S); operators wanting mesh mTLS for arbitrary TCP ports must wait for the L4 relay extension or keep those services outside the sandbox path.

## Alternatives

- **Status quo (capability dropping + OSEP-0018 layering).** Defends the shared namespace but cannot express "enforcement out of the workload's reach"; a single capability regression voids the egress guarantee, and mesh incompatibility remains.
- **MicroVM runtimes (Kata).** Provides a hardware boundary and mesh compatibility, but is not available on all platforms OpenSandbox targets and does not help the default runc path.
- **Moving the egress sidecar to the host/a dedicated pod.** Stronger separation but requires node agents or cross-pod traffic steering, breaking the self-contained pod model and the Docker runtime story.
- **eBPF-based enforcement in the shared namespace.** Harder for a workload to unload than iptables, but still shares the namespace and does not address mesh coexistence.
- **Retaining `CAP_SYS_ADMIN` in execd for later `setns` calls instead of a resident launcher.** Keeps a powerful capability alive for the sandbox lifetime solely for namespace entry; the resident launcher confines privileges to bootstrap, at the cost of one extra long-lived process.

## Infrastructure Needed

None beyond existing CI: an Istio-enabled Kind e2e job is the only new test environment.

## Upgrade & Migration Strategy

Purely opt-in: `network_mode = "proxied"` per server/pool. Existing sandboxes and the default mode are unaffected. Promotion to default would be a separate decision after benchmark and soak results, with the shared-netns path retained for gVisor and other constrained runtimes.
