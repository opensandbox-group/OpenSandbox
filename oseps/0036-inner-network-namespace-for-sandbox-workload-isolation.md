---
title: Inner Network Namespace for Sandbox Workload Isolation
authors:
  - "ssup2"
creation-date: 2026-12-04
last-updated: 2026-12-05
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
- [Service Mesh Integration](#service-mesh-integration)
- [Open Questions](#open-questions)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

This proposal adds an opt-in **Proxied Network mode** that runs sandbox user processes inside a dedicated **inner network namespace** connected to the pod network namespace through a single veth pair, with a **fully proxied data plane**: every flow leaving the inner namespace terminates at a local proxy on the pod side and is re-originated there. Nothing is forwarded, so the mode needs no `ip_forward`, no SNAT, and no forward-chain policy; enforcement is the existing egress policy engine applied at the veth boundary, out of the workload's reach, with no capability added to the application container. Because all sandbox egress becomes locally-generated proxy traffic, a service-mesh sidecar (Istio/Envoy), when present, naturally captures **all** of it — mesh coexistence falls out of the architecture instead of fighting it.

## Motivation

Today the sandbox workload and the egress sidecar share one network namespace (`docs/architecture/network/egress.md`). Enforcement relies on iptables REDIRECT and nftables rules installed in that shared namespace, and on the server dropping `NET_ADMIN` from the application container. The enforcement boundary is therefore a capability, not a namespace: if user code ever reaches `NET_ADMIN` in the shared namespace — a container runtime vulnerability, an operator misconfiguration, or an image that must legitimately run privileged tooling — it can flush the egress rules and bypass the policy entirely. OSEP-0018's privilege layering reduces this risk but still defends the same shared namespace rather than removing the workload from it.

A second consequence of the shared namespace is mesh incompatibility: a transparent mesh sidecar rewrites the same OUTPUT path the egress rules police, so sandbox pods must be excluded from mesh injection today. Platform operators who run Istio expect every flow leaving a pod to traverse the mesh sidecar; the shared-namespace design cannot offer that. Moving the workload behind a veth boundary and re-originating everything from the pod namespace gives the mesh exactly one kind of egress to capture — locally-generated proxy sockets — which is the traffic shape mesh sidecars are built for.

The guiding principle is that **no enforcement element is placed on the user side of the boundary**: inspection, injection, and blocking all happen on the pod namespace side, out of the workload's reach.

### Goals

- Run all sandbox user processes (entrypoint, `/command`, `/code`, PTY, isolated sessions) inside an inner network namespace whose only interface is one end of a veth pair.
- Add **no capability** to the application container and keep `NET_ADMIN`/`NET_RAW` dropped from it exactly as the server enforces today; all pod-side privileged network operations are performed by the egress sidecar (the pod's only `NET_ADMIN`) or by the existing privileged egress init step.
- Fully proxied data plane: TCP and DNS from the inner namespace are redirected to pod-side proxies and re-originated; no packet is forwarded between the veth and the pod uplink, so no forwarding sysctls, SNAT, or forward-chain accepts exist in this mode.
- Preserve the launch contract of OSEP-0018 unchanged: execd remains the direct parent of every user process (stdio pipes, PTY controlling-terminal acquisition, reaping, exit-status propagation all as today), with namespace entry folded into the launch step itself — no resident intermediary.
- Preserve identity semantics: real `setuid`/`setgid`/`setgroups` to arbitrary image and OSEP-0013 session UIDs keep working, because user processes stay in the initial user namespace and only join the inner **network** namespace.
- Preserve the inbound wire contract — clients (ingress, SDKs) keep dialing the endpoint address and user port they dial today — via a transparent pod-side relay, with no new "declared ports" API.
- Fail-closed across the whole lifecycle (bootstrap, egress sidecar restart, app-container restart) using the existing privileged-init fence pattern, with an explicit execd↔sidecar readiness handshake gating the entrypoint.
- When a service-mesh sidecar is injected, **all sandbox egress traverses it**; sandbox policy is enforced before the mesh, at the veth boundary and in the proxies.
- Opt-in rollout with no behavior change for existing deployments.

### Non-Goals

- Replacing OSEP-0018 privilege layering; it remains the first line of defense, and this proposal does not make it acceptable to grant `NET_ADMIN`/`NET_RAW` to workloads.
- Changing the Fast Sandbox data plane. Pooled and Fast Sandbox sandboxes are out of scope (Kubernetes pool mode rejects `networkPolicy` today; Fastlet slots already provide per-subject attachment); this OSEP covers the per-sandbox sidecar profile only.
- Non-DNS UDP and other non-TCP protocols in the first iteration: flows from the inner namespace that are neither TCP nor DNS are dropped (see Open Questions for the follow-up path). Inbound UDP endpoints are likewise unsupported in proxied mode v1.
- Inter-sandbox east-west networking changes or IPv6-specific design.
- Supporting gVisor runtimes and runtimes where unprivileged user namespaces are disabled (proxied mode refuses to start there).

## Requirements

- No capability additions to the application container (`server/opensandbox_server/services/k8s/egress_helper.py` keeps dropping `NET_ADMIN`/`NET_RAW` as today).
- The runtime must permit one unprivileged `unshare(CLONE_NEWUSER | CLONE_NEWNET)` call inside the application container at bootstrap; where seccomp/apparmor or `kernel.unprivileged_userns_clone` forbids it, proxied mode must fail the sandbox start with a clear error.
- Single rule owner at runtime: only the egress sidecar writes pod-netns netfilter state after init; the baseline fence installed by the existing privileged egress init step is never removed while the pod lives, so no sidecar crash or cleanup can leave the veth boundary open.
- The inbound surface must keep today's wire contract: ingress dials the resolved endpoint and the user's port directly (`components/ingress/pkg/proxy/url.go` joins `host.endpoint` with the requested port, and the BatchSandbox provider resolves raw pod IPs), so proxied mode must transparently accept those dials for any port without pre-declaration.
- Policy semantics: OSEP-0001 verdicts (FQDN allow/deny, leases, platform overlays `deny.always` / `allow.always` / `reachable.ports.cap`) and OSEP-0023 interception decisions apply to inner-originated traffic with identical outcomes; contracts that today operate on conntrack state (`?dropEstablished=true`, reconnect grace) must be re-expressed against proxy-owned connections (see Design Details).
- Identity contract: OSEP-0013's "real setuid, not user-namespace mapping" requirement continues to hold for every launched process.

## Proposal

Introduce a per-sandbox **Proxied Network mode**:

```
┌──────────────────────────────────────────────────────────────────────┐
│ Sandbox Pod = pod network namespace                                  │
│                                                                      │
│  Application container                  Egress sidecar               │
│  ┌───────────────────────────┐         (pod's only NET_ADMIN,        │
│  │ Inner netns               │          sole runtime rule owner)     │
│  │ (owned by a one-shot      │         ┌───────────────────────┐    │
│  │  unprivileged userns;     │         │ DNS proxy · mitmproxy │    │
│  │  user processes stay in   │         │ · L4 relay (orig-dst  │    │
│  │  the initial userns and   │         │   verdicts, leases)   │    │
│  │  join only this netns)    │         └──────────▲────────────┘    │
│  │                           │                    │ REDIRECT         │
│  │  user processes           │                    │ (input path;     │
│  │        │ all egress       │                    │  nothing is      │
│  │        ▼ (default route)  │                    │  forwarded)      │
│  │     veth0 ◄── veth pair ──┼──► veth1 ──────────┘                 │
│  └──────────▲────────────────┘                                      │
│             │ inbound: transparent relay (orig-dst) in pod netns     │
│             │ accepts endpoint dials on any user port, dials inner   │
│                                                                      │
│  All egress leaves as proxy-re-originated OUTPUT sockets →           │
│  an injected mesh sidecar (Istio Envoy) captures all of it.          │
│  Fail-closed: privileged egress-init fence + execd↔sidecar ACK       │
│  gate before the entrypoint is released.                             │
└──────────────────────────────────────────────────────────────────────┘
```

- **Namespace creation without privileges.** At bootstrap, execd runs a one-shot, single-threaded netns-init helper (re-exec'd; namespace syscalls happen in a pre-main constructor, the pattern runc's nsexec uses) that calls `unshare(CLONE_NEWUSER | CLONE_NEWNET)`, maps its own UID, brings up `lo`, and hands the new netns fd to execd and to the egress sidecar, then exits. The user namespace exists only to own the network namespace; **no user process ever joins it**, so real identity drops (`setgroups`/`setgid`/`setuid` to arbitrary image or OSEP-0013 session UIDs) are untouched.
- **The egress sidecar wires everything.** Holding the netns fd (and being capable over the child userns's objects from the initial namespace), the sidecar creates the veth pair with `RTM_NEWLINK`/`IFLA_NET_NS_FD`, configures both ends (inner `169.254.255.1/30`, pod-side `169.254.255.2/30`, inner default route), and installs the redirect and input rules. No resident process holds the inner namespace; execd's retained fd keeps it alive.
- **Launch path unchanged from OSEP-0018.** The existing exec'd launch primitive gains one step: enter the inner network namespace via `setns(2)` on the retained fd before its hardening prelude. The primitive is single-threaded at that point (pre-main constructor), execd stays the direct parent — stdio pipes, PTY `Setsid`/`Setctty`, the reap loop, and exit-status propagation are byte-for-byte today's machinery. There is no resident launcher, no second IPC protocol, and nothing to respawn.
- **Fully proxied egress.** iptables nat rules on the pod side (installed with the same `pkg/iptables` redirect helpers the Fast Sandbox gateway server uses) REDIRECT traffic arriving from `veth1`: DNS (53/udp+tcp) to the DNS proxy, TCP 80/443 to transparent mitmproxy, and **all other TCP to an L4 relay** that recovers the original destination (`SO_ORIGINAL_DST`), consults the same policy/lease engine, and re-originates on verdict. Redirected flows are locally delivered (INPUT), so nothing requires `ip_forward`, SNAT, or forward-chain accepts; the forward hook stays at the fence's unconditional drop. Non-TCP/non-DNS inner traffic is dropped (v1 scope). Listeners bind `0.0.0.0` with input-hook scoping, exactly as the Fast Sandbox gateway listeners do today (`fastsandbox_mitm.go`, DNS on `:15353` all-interfaces).
- **Transparent inbound relay.** A nat REDIRECT on the pod's uplink steers TCP to user ports (all ports minus a reserved infra set: execd's API port, the egress API, proxy listener ports) into a single execd-owned relay that recovers the original destination and dials `169.254.255.1:<original port>`. Ingress and SDK clients keep dialing exactly what they dial today (service FQDN or pod IP + user port); no port declaration exists or is needed. `/proxy/{port}` simply switches its dial target from `127.0.0.1` to the inner address.
- **Fail-closed via the existing fence + an explicit handshake.** The existing privileged egress init step (the same mechanism that installs today's bootstrap fence and writes `/proc/sys` paths, `egress_helper.py`) additionally installs the proxied-mode baseline: drop-all on the forward hook and drop-all-from-`veth1` on the input hook. These fence rules are installed before any workload starts and are **never removed** while the pod lives; the sidecar's runtime chains open only the proxy ports. Separately, execd does not release the entrypoint until the sidecar acknowledges, over the handover channel, that wiring and rules are in place; no acknowledgment within the timeout fails the sandbox start. This gate lives in execd (which owns entrypoint release under OSEP-0018) precisely because neither runtime's server-side gate can express it: Docker's `_wait_for_egress_sidecar_ready` completes before the app container exists, and the Kubernetes sidecar readinessProbe cannot hold the app container's entrypoint.

### Notes/Constraints/Caveats

- The veth /30 is a fixed, documented constant (default `169.254.255.0/30`, configurable). The invariant is "outside link-local addresses used inside pod network namespaces" — CNI next-hop conventions (`169.254.1.1` under AWS VPC CNI and Calico) and the metadata service (`169.254.169.254`) must never fall inside it; the default sits in the RFC 3927 reserved top /24, which autoconfiguration never assigns.
- The input chain accepts, from `veth1`, only packets whose source is the inner /30 host address and whose (post-REDIRECT) destination is a proxy listener port, plus `ct state established,related` packets of those same accepted flows — stated explicitly: conntrack-state accepts scoped to proxy flows are part of this design. Everything else from `veth1`, including forged-source raw frames (`NET_RAW` is locally harmless inside the inner namespace but frames still cross the veth), is dropped by the fence.
- The inner namespace's workload cannot reach pod-infra listeners (execd API, egress admin API, mesh sidecar admin ports): the input chain admits proxy ports only, and this holds during sidecar outages because the fence baseline, not the sidecar's runtime chains, carries the drop.
- `EXECD_BOOTSTRAP_PRE_SCRIPT` keeps its current semantics: it is sourced into the bootstrap shell, in the pod namespace, before execd starts — unchanged by this proposal. It runs with no added capabilities and behind the already-installed fence; it is an image/operator surface, not a sandbox-API surface.
- Workload tooling that inspects interfaces observes the link-local address, not the pod IP; workloads needing pod identity use the metadata the server already exposes.
- A capability-regressed process inside the inner namespace that somehow gained `NET_ADMIN` can reconfigure only the inner namespace; reaching the pod namespace would additionally require `CAP_SYS_ADMIN` plus a reachable netns handle, and OSEP-0018's seccomp denylist already blocks `setns` for user code — the boundary adds a layer, it does not replace the others.

### Risks and Mitigations

- **Unprivileged user namespaces unavailable** (hardened seccomp/apparmor, `unprivileged_userns_clone=0`). Mitigate: the netns-init helper probes first; failure aborts sandbox creation with a clear error (fail-closed), never a silent fallback to shared-netns.
- **Protocol narrowing**: v1 drops non-TCP/non-DNS egress, which today's `dns+nft` mode can pass to leased IPs. Mitigate: documented limitation, listed in Open Questions with the candidate design (TPROXY-based UDP relay); operators needing such protocols keep the default mode.
- **Relay/proxy data-path overhead**: every byte crosses user space (inbound relay, L4 relay). Mitigate: `splice(2)` on the relay fast path; benchmark gate (`opensandbox-bench`) before any promotion beyond opt-in; costs are per-connection copies execd's `/proxy/{port}` already performs today.
- **Handover/lifecycle complexity**: the netns fd handover and ACK handshake add a protocol between execd and the sidecar. Mitigate: the protocol is specified below with reconnect/retry semantics covering sidecar restart and app-container restart; veth teardown is automatic (destroying the inner namespace destroys both veth ends), so stale wiring cannot survive a namespace loss.
- **Mesh present vs. nftables output backstop**: with Envoy injected, destination-keyed output-hook rules observe post-REDIRECT destinations. Mitigate: in proxied mode the output hook is a backstop only (authoritative verdicts happen at the veth boundary and in the proxies, on original destinations, before any mesh rewriting); the mesh integration section specifies the uid-scoped backstop adjustment and names the trade explicitly.

## Design Details

Bootstrap sequence:

1. The privileged egress init step (existing mechanism) installs the proxied-mode fence — forward-hook drop-all, input-hook drop-from-`veth1`-by-default — alongside today's bootstrap fence, before any workload container starts.
2. execd starts (PID 1, OSEP-0018, no added caps) and re-execs the one-shot netns-init helper: `unshare(CLONE_NEWUSER | CLONE_NEWNET)` in a pre-main constructor, self-UID mapping, `lo` up; it passes the netns fd back to execd over its inherited socketpair and exits.
3. execd connects to the egress sidecar's handover socket (unix socket on a volume the server mounts into both containers — `emptyDir` on Kubernetes, a per-sandbox shared volume on Docker) and sends the netns fd plus a sandbox generation nonce, retrying with backoff; the sidecar listens on this socket for the pod's lifetime and re-listens on restart.
4. The sidecar wires the veth pair and both addresses via netlink with `IFLA_NET_NS_FD`, installs its runtime chains (REDIRECT rules via the `pkg/iptables` helpers; input-chain accepts for proxy ports scoped to the inner /30 source), confirms its listeners (DNS proxy, mitmproxy, L4 relay, inbound relay port) are bound, and ACKs the generation.
5. execd releases the entrypoint only after the ACK; timeout → sandbox start fails. Every later launch (`/command`, `/code`, PTY, isolated sessions) goes through the OSEP-0018 launch primitive, which `setns(2)`-enters the inner netns (pre-main, single-threaded, using the fd execd retains) and then runs the unchanged hardening prelude; capability note: the primitive runs with execd's euid, which owns the child userns, so it is capable over the inner netns without any initial-userns capability grant.

Lifecycle matrix (who recovers what):

| Event | Detection | Recovery |
|-------|-----------|----------|
| Egress sidecar crash/restart | execd's handover connection drops | Fence keeps the boundary closed (drop-from-veth1 baseline; runtime nftables/iptables rules persist in the netns regardless, but authority is the fence). Restarted sidecar re-listens; execd re-sends fd + same nonce; sidecar reconciles chains idempotently and re-ACKs. New launches and in-flight proxied flows resume; flows mid-handshake during the gap fail closed. |
| App container restart (execd dies) | Inner netns fd closes; the namespace and **both veth ends** are destroyed with it (deleting one veth end deletes its peer) | Sidecar detects peer loss (netlink link-down of `veth1`) and tears down runtime chains for the old generation. New execd runs steps 2-5 with a new nonce; sidecar wires a fresh veth. The fence never moved, so no window opens. |
| netns-init helper fails (userns forbidden) | Non-zero exit before fd handover | Sandbox creation fails with an explicit error; nothing started. |
| Pause/resume | Resume re-runs execd bootstrap | Same as app-container restart: re-handshake with a new generation. |

Enforcement mapping:

| Concern | Today (shared netns) | Proxied Network mode |
|---------|----------------------|----------------------|
| DNS interception | nat OUTPUT REDIRECT :53 → DNS proxy | nat PREROUTING (from `veth1`) REDIRECT :53 → DNS proxy |
| HTTP(S) interception | nat OUTPUT REDIRECT :80/443 → mitmproxy | nat PREROUTING (from `veth1`) REDIRECT :80/443 → mitmproxy |
| Other TCP | nftables leases on `output` hook | REDIRECT → L4 relay; verdict on `SO_ORIGINAL_DST` against the same lease/policy engine, then re-originate |
| Non-TCP/non-DNS | nftables leases (`dns+nft`) | dropped (v1; see Open Questions) |
| Platform overlays | `output` chain, ahead of user policy | evaluated in the proxies' verdict path on original destinations, ahead of user policy (same precedence); `reachable.ports.cap` additionally enforced as the relay's REDIRECT port range |
| Re-originated proxy sockets | n/a (proxies share workload netns) | `output` chain backstop (unchanged rules when no mesh; uid-scoped when mesh injected, see mesh section) |
| Inbound | direct to workload listener | uplink REDIRECT (user ports minus infra set) → transparent relay → inner address |
| Fail-closed baseline | egress-init fence | egress-init fence extended: forward drop-all + input drop-from-`veth1` |

OSEP-0001 / OSEP-0023 contract mapping: leases and reconnect-grace bookkeeping live in the same engine the DNS proxy populates today and are consulted by the L4 relay in-process; `?dropEstablished=true` maps to actively closing relay/mitmproxy connections whose original destination's lease is revoked (proxy-owned sockets make revocation strictly simpler than conntrack surgery); OSEP-0023 interception-mode decisions (credential-bound vs all) are unchanged — they key on host/SNI exactly as today, and Credential Vault delivery is untouched.

Configuration:

- Server TOML `[egress] network_mode = "proxied"` (default: current shared-namespace behavior). Scope: per-sandbox sidecar profile with a `networkPolicy`; rejected for Kubernetes pool mode and Fast Sandbox.
- execd receives `EXECD_INNER_NETNS=1`, the /30, and the handover socket path via bootstrap environment; the egress sidecar receives the matching profile flag and socket path.
- The server mounts the shared handover volume into both containers on both runtimes.

## Service Mesh Integration

Principle, following the operator expectation this mode is designed around: **when a mesh sidecar is injected, all sandbox egress traverses it.** Proxied mode makes this structural rather than configurational — the workload cannot emit pod-netns OUTPUT traffic at all; every egress byte leaves as a locally-generated socket of the DNS proxy, mitmproxy, or L4 relay. Envoy's standard outbound capture (all destinations) therefore sees **all** sandbox egress with no capture-scoping annotations, no `includeOutboundIPRanges` splitting, and no per-destination carve-outs:

- Sandbox policy is enforced **before** the mesh: verdicts are computed at the veth boundary and in the proxies against original destinations, so Envoy's later rewriting cannot confuse them. The mesh then applies its own posture on top — `ALLOW_ANY` passes allowlisted external dials through; `REGISTRY_ONLY` additionally requires ServiceEntries for external destinations the operator wants reachable (an operator decision, and a defense-in-depth composition: both the sandbox allowlist and the mesh egress policy must permit a flow).
- In-mesh destinations get mesh identity and mTLS on every protocol the proxies carry — including non-80/443 TCP via the L4 relay, since the relay re-originates plain TCP that Envoy upgrades per its own configuration.
- Inbound composes symmetrically: the transparent relay is an ordinary local listener, so Envoy's inbound capture (15006) terminates mesh mTLS and hands the plaintext to the relay exactly as it would to any application listener; sandbox endpoints gain mesh identity with no special casing.
- Required mesh configuration is minimal: exclude the veth interface from Istio's interception (`traffic.sidecar.istio.io/excludeInterfaces: veth1`) so the veth1-ingress REDIRECT path stays owned by the egress rules, and enable `holdApplicationUntilProxyStarts` so Envoy is up before the entrypoint (which execd's ACK gate already orders after egress readiness).
- Named trade: destination-keyed nftables output-hook backstop rules observe post-Envoy-REDIRECT destinations and cannot stay destination-keyed. With mesh integration enabled, the output backstop is scoped by uid (proxy uids permitted; everything else without a verdict dropped), and policy authority rests on the veth-boundary + in-proxy verdicts, which are mesh-independent. This narrowing applies only when a mesh sidecar is present and is called out so reviewers can weigh it explicitly.

Mesh integration is exercised by a dedicated e2e (below) but is not required for proxied mode: with no mesh sidecar, proxy egress goes out directly and the output backstop keeps today's destination-keyed form.

## Open Questions

- **Non-DNS UDP egress**: candidate design is a TPROXY-based UDP relay (original-destination recovery via `IP_RECVORIGDSTADDR`) feeding the same verdict engine; deferred from v1 to keep the surface reviewable. Is parity with `dns+nft`'s leased-UDP behavior a blocker for any current adopter?
- **Inbound UDP endpoints**: same mechanism would serve; same deferral.
- **`reachable.ports.cap` shape**: expressing the port floor as the relay's REDIRECT range enforces it pre-verdict; should the cap also remain as an nftables rule for belt-and-braces parity with the operator guide's wording?
- **Handover socket hardening**: the shared volume is mode-700 to the two container users; is a further authn token in the handover protocol (nonce signed by the server) warranted against a compromised non-root process in either container?

## Test Plan

- **Unit**: netns-init helper (userns probe, fd handover, failure propagation); launch-primitive `setns` step (pre-main ordering, fd validity after execd restart); L4 relay original-destination verdicts against the lease engine; inbound relay original-destination recovery; handover protocol state machine (ACK, nonce mismatch, reconnect).
- **E2E (regression)**: existing egress suites (`dns`, `dns+nft` TCP subset, credential injection, platform overlays — `deny.always` beating `defaultAction: allow`, `reachable.ports.cap` floor — and `?dropEstablished=true` closing live relay connections) under `network_mode = "proxied"`, identical verdicts expected.
- **E2E (identity)**: images with `USER` ≠ execd's uid and OSEP-0013 isolated sessions with arbitrary uid/gid launch successfully and land in the inner netns with real setuid identities.
- **E2E (inbound)**: ingress endpoint round-trips on arbitrary, never-declared user ports via both the AgentSandbox (service FQDN) and BatchSandbox (raw pod IP) resolution paths, plus `/proxy/{port}`, on both runtimes.
- **E2E (isolation)**: workload granted `NET_ADMIN`+`NET_RAW` inside the inner namespace flushes what it can see and emits forged-source frames; pod-side enforcement blocks non-allowlisted egress, drops forged sources, and the workload cannot reach execd's API or the egress admin API.
- **E2E (lifecycle)**: egress sidecar kill → boundary stays closed (veth1 traffic dead, fence intact), restart → re-handshake restores service; app-container restart → old veth pair gone, fresh wiring under a new generation, no open window at any point; PTY and `/command` exit statuses propagate across all of the above.
- **E2E (bootstrap race)**: entrypoint provably not released before sidecar ACK; sidecar held down → sandbox start fails closed; userns-disabled runtime → clear refusal.
- **E2E (mesh)**: Kind + Istio, sandbox pod injected: all egress (80/443 and a non-standard TCP port) observed leaving via Envoy with mesh identity to an in-mesh service; external allowlisted dial succeeds under `ALLOW_ANY` and is blocked under `REGISTRY_ONLY` absent a ServiceEntry; inbound endpoint receives mTLS; no double interception on the veth path.
- **Benchmark**: `opensandbox-bench` shared-netns vs proxied for connection setup latency, bulk throughput (egress and inbound relay paths), with and without `splice(2)`.

## Drawbacks

- Every flow crosses user space twice at the boundary proxies; throughput-sensitive workloads pay for isolation.
- v1 narrows protocol support (no non-DNS UDP, no raw L3/L4) relative to `dns+nft`.
- More lifecycle machinery than the shared namespace: fd handover protocol, generation tracking, fence extension — though each piece reuses an existing mechanism (egress init, OSEP-0018 launch primitive, `pkg/iptables` helpers).
- Requires unprivileged user namespaces; hardened nodes that disable them cannot run proxied mode.
- The workload no longer observes the pod IP on its interfaces.

## Alternatives

- **Status quo (capability dropping + OSEP-0018 layering).** Defends the shared namespace but cannot express "enforcement out of the workload's reach", and mesh injection remains impossible.
- **Resident in-namespace launcher process** (previous revision). Rejected: it breaks execd's direct-parentage contract (reaping, exit statuses, stdio/PTY fd plumbing would all cross an IPC boundary), is killable by same-UID user code, and its respawn path is unimplementable from multithreaded execd (`setns(CLONE_NEWUSER)` fails for multithreaded callers) — while the launch-primitive `setns` step achieves namespace entry with none of those problems.
- **Forwarding data plane (veth routing + SNAT + forward-chain policy)** (previous revision). Rejected: it needs `ip_forward`/`rp_filter` writes the sidecar cannot perform (`/proc/sys` is read-only for unprivileged containers; the repo's only `/proc/sys` writer is the privileged egress init), SNAT, and conntrack-state accepts in the forward chain — a strictly larger rule surface than full-proxying, and its passthrough flows would bypass an injected mesh sidecar, violating the all-through-mesh principle.
- **execd performs namespace setup with container-granted `NET_ADMIN`+`SYS_ADMIN`.** Rejected: inverts the documented capability model and cannot be confined to bootstrap (`exec`/container restart re-enter with full container caps).
- **Per-port inbound relays bound from a port-declaration API.** Rejected: no such declaration exists — endpoints resolve any port 1-65535 at request time — and ingress dials user ports directly on the endpoint address, so only a transparent original-destination relay preserves the wire contract.
- **MicroVM runtimes (Kata).** Hardware boundary and mesh-compatible, but unavailable on part of the fleet and does not help the runc path.
- **eBPF enforcement in the shared namespace.** Harder to unload than iptables but still shares the namespace and still conflicts with mesh capture.

## Infrastructure Needed

An Istio-enabled Kind e2e job for the mesh integration suite; all other tests run in existing CI environments.

## Upgrade & Migration Strategy

Purely opt-in: `network_mode = "proxied"` per server deployment. Existing sandboxes and the default mode are unaffected. Promotion to default would be a separate decision after benchmark and soak results, with the shared-netns path retained for gVisor, userns-restricted, and protocol-dependent workloads.
