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

This proposal adds an opt-in **Proxied Network mode** that runs sandbox user processes inside a dedicated **inner network namespace**, owned by an unprivileged user namespace and connected to the pod network namespace through a single veth pair. All egress enforcement — DNS filtering, nftables rules, and mitmproxy interception — stays on the pod side of the veth boundary and is owned by the egress sidecar alone, so no enforcement element lives in a namespace the untrusted workload can touch and no capability is added to the application container. Structurally, a proxied-mode sandbox is the single-subject case of the Fast Sandbox network-slot model (OSEP-0022): one data plane, two profiles.

## Motivation

Today the sandbox workload and the egress sidecar share one network namespace (`docs/architecture/network/egress.md`). Enforcement relies on iptables REDIRECT and nftables rules installed in that shared namespace, and on the server dropping `NET_ADMIN` from the application container. The enforcement boundary is therefore a capability, not a namespace: if user code ever reaches `NET_ADMIN` in the shared namespace — a container runtime vulnerability, an operator misconfiguration, or an image that must legitimately run privileged tooling — it can flush the egress rules and bypass the policy entirely. OSEP-0018's privilege layering reduces this risk but still defends the same shared namespace rather than removing the workload from it.

Moving the workload into an inner namespace makes the boundary structural: inspection, injection, and blocking all happen on the pod namespace side, out of the workload's reach. The guiding principle is that **no enforcement element is placed on the user side of the boundary**. A secondary consequence worth noting (but out of scope here, see Non-Goals) is that the pod namespace OUTPUT path no longer carries raw workload traffic, which is the precondition for any future service-mesh coexistence work.

### Goals

- Run all sandbox user processes (entrypoint, `/command`, `/code`, PTY, isolated sessions) inside an inner network namespace whose only interface is one end of a veth pair; the default route is the only path out.
- Add **no capability** to the application container: the inner namespace is created via an unprivileged user namespace, and all pod-side privileged operations (veth wiring, netfilter rules, forwarding sysctls) are performed by the egress sidecar, which already holds the pod's only `NET_ADMIN`.
- Make the egress sidecar the **single owner** of every pod-side netfilter rule in this mode, so its existing readiness, restart, and stale-rule-cleanup semantics cover the whole enforcement surface.
- Preserve the existing egress policy semantics — OSEP-0001 FQDN allow/deny and modes, the platform overlays (`deny.always`, `allow.always`, `reachable.ports.cap`), and OSEP-0023 credential-bound TLS interception — with identical verdicts for inner-originated traffic.
- Preserve the inbound surface (Kubernetes ingress endpoints, execd `/proxy/{port}`) for user listeners that now live in the inner namespace, without netfilter DNAT.
- Keep the fail-closed property across the whole lifecycle: bootstrap, egress sidecar restart, and launcher failure must never leave an unconfined forward path.
- Opt-in rollout with no behavior change for existing deployments.

### Non-Goals

- Service-mesh (Istio/Envoy) coexistence. This mode makes the pod-netns OUTPUT path clean enough that mesh capture of egress-proxy sockets becomes conceivable, but capture scoping, inbound interception, lease interaction with Envoy's REDIRECT, and the `deny.always` baseline collision are a design space of their own; a follow-up OSEP may build on this boundary. Sandbox pods remain excluded from mesh injection, as `docs/architecture/network/egress.md` recommends today.
- Replacing OSEP-0018 privilege layering. Capability dropping, seccomp, and `no_new_privs` remain the first line of defense and continue to apply unchanged to every user process; this proposal adds a namespace boundary behind them, and does not make it acceptable to grant `NET_ADMIN`/`NET_RAW` to workloads.
- Replacing the Fast Sandbox data plane. Pooled and Fast Sandbox sandboxes are out of scope (Kubernetes pool mode rejects `networkPolicy` today, and Fastlet slots already provide per-subject attachment); this OSEP covers the per-sandbox sidecar profile only.
- Inter-sandbox east-west networking changes or IPv6-specific design.
- Supporting gVisor runtimes (nftables `nat` is unsupported there today) and runtimes where unprivileged user namespaces are disabled (see Requirements).

## Requirements

- No capability additions to the application container; `NET_ADMIN`/`NET_RAW` remain dropped from it exactly as the server enforces today (`server/opensandbox_server/services/k8s/egress_helper.py`).
- The runtime must permit unprivileged user-namespace creation inside the application container (seccomp/apparmor and `kernel.unprivileged_userns_clone` permitting); where it is disabled, proxied mode must refuse to start rather than degrade.
- Single rule owner: only the egress sidecar writes pod-netns netfilter state in this mode; nothing the sidecar's restart cleanup flushes may be owned by a component that cannot re-install it.
- Fail-closed at every stage: before the egress sidecar has installed the proxied-mode rule set (and whenever it is down), the forward path must be inert — no unfiltered window during bootstrap, crash, or restart.
- Inbound compatibility: sandbox endpoint and `/proxy/{port}` semantics are preserved on both runtimes without netfilter DNAT.
- Identical policy verdicts: the OSEP-0001 lease flow, platform overlays, and OSEP-0023 interception decisions apply to inner-originated traffic exactly as they apply to workload traffic today.

## Proposal

Introduce a per-sandbox **Proxied Network mode**:

```
┌──────────────────────────────────────────────────────────────────────┐
│ Sandbox Pod = pod network namespace                                  │
│                                                                      │
│  Application container                  Egress sidecar               │
│  ┌───────────────────────────┐         (pod's only NET_ADMIN,        │
│  │ Inner netns               │          sole netfilter rule owner)   │
│  │ (owned by unprivileged    │         ┌───────────────────────┐    │
│  │  user namespace)          │         │ DNS proxy · mitmproxy │    │
│  │                           │         │ nftables: prerouting/ │    │
│  │  user processes           │         │ input/forward chains  │    │
│  │  (launcher-resident,      │         │ (fastsandboxnft, N=1) │    │
│  │   zero caps in init userns)│        └──────────▲────────────┘    │
│  │        │ all egress       │                    │ redirect /       │
│  │        ▼ (default route)  │                    │ forward          │
│  │     veth0 ◄── veth pair ──┼──► veth1 ──────────┘                 │
│  └──────────▲────────────────┘                                      │
│             │ inbound: execd relay (pod netns) dials inner address   │
│             │ (ingress endpoints & /proxy/{port} terminate at execd) │
│                                                                      │
│  execd (init, PID 1, no added caps): forks the inner-netns launcher; │
│  egress sidecar wires veth + rules via a netns fd handed over a      │
│  shared unix socket; entrypoint release waits on sidecar readiness   │
└──────────────────────────────────────────────────────────────────────┘
```

- At bootstrap, execd (PID 1, OSEP-0018, no added capabilities) forks the **inner-netns launcher**, which calls `unshare(CLONE_NEWUSER | CLONE_NEWNET)`: an unprivileged operation that creates a user namespace owning a fresh network namespace. The launcher has full capabilities inside that user namespace — and none in the initial one — so "`NET_ADMIN` inside the inner namespace affects only the inner namespace" holds by construction rather than by configuration.
- The launcher passes its netns fd to the **egress sidecar** over a unix socket on a shared `emptyDir` volume (SCM_RIGHTS). The sidecar — capable over the child user namespace's objects from the initial namespace — creates the veth pair, pushes `veth0` into the inner namespace, configures `veth1`, and installs the complete proxied-mode rule set. The launcher configures the inner side (address, default route) itself, inside its own userns.
- Enforcement reuses the Fast Sandbox gateway data plane (`components/egress/pkg/fastsandboxnft`) **parameterized for one subject**: the prerouting redirect chain steers DNS and HTTP(S) from `veth1` into the DNS proxy and mitmproxy (bound on the `veth1` address, as the Fast Sandbox listeners already are), the authoritative input chain admits only proxy ports with original-destination verdicts, and the forward chain carries the default-deny, the DNS-learned leases, and the platform overlays (`deny.always` / `allow.always` / `reachable.ports.cap`) — the same chain semantics OSEP-0022 already ships, with the subject count fixed at 1.
- Fail-closed by construction: `net.ipv4.ip_forward` is enabled by the egress sidecar only after its rule set is installed, and its shutdown/cleanup path disables forwarding before flushing rules. With forwarding off, the veth path is inert — bootstrap races and sidecar crash windows leave the workload disconnected, never unconfined. The server's existing egress readiness gate is extended so the entrypoint is not released until the proxied-mode rule set reports ready.
- Inbound uses a **relay, not DNAT**: ingress already terminates at execd's web surface (the AgentSandbox provider resolves a service FQDN, and `/proxy/{port}` is runtime-agnostic), so in proxied mode execd's relay dials `<inner-address>:<port>` instead of `127.0.0.1:<port>`, and declared sandbox endpoint ports are served by per-port relays execd binds in the pod namespace. No PREROUTING DNAT, no conntrack-accept holes in the forward chain, and no interaction with any inbound interceptor.

### Notes/Constraints/Caveats

- The veth /30 is a **fixed, documented constant** (default `169.254.255.0/30`, configurable). The invariant is not "outside cluster CIDRs" but "outside link-local addresses already used inside pod network namespaces": CNI next-hop conventions (e.g. `169.254.1.1` under AWS VPC CNI and Calico) and the metadata service (`169.254.169.254`) must never fall inside the chosen /30. The default sits in the RFC 3927 reserved top /24, which autoconfiguration never assigns.
- Packets arriving on `veth1` whose source is not the inner /30 host address are dropped by an explicit source-pinning rule (plus strict `rp_filter` on `veth1`), so raw-socket source forging from inside the inner namespace (pod IP, `veth1` address, arbitrary IPs) cannot reach the forward path or skew per-source accounting. This is required because the inner namespace makes `NET_RAW` locally harmless but does not make forged frames unsendable.
- `EXECD_BOOTSTRAP_PRE_SCRIPT` and every other user-influenceable bootstrap surface execute through the launcher inside the inner namespace in this mode; nothing user-supplied runs in the pod namespace.
- Forwarded (non-intercepted) flows are SNAT'd to the pod IP on egress, scoped to the inner /30 source; intercepted flows are re-originated by the proxies as today.
- Workload tooling that inspects interfaces observes the link-local address, not the pod IP; workloads needing the pod identity must use the metadata the server already exposes.
- In-mesh destinations enforcing STRICT mTLS are unreachable from sandboxes in this mode, exactly as they are today for mesh-excluded sandbox pods; this OSEP does not change that (see Non-Goals).

### Risks and Mitigations

- **Unprivileged user namespaces unavailable** (hardened seccomp/apparmor, `unprivileged_userns_clone=0`). Mitigate: proxied mode probes at bootstrap and refuses to start the sandbox (fail-closed, clear error) rather than silently falling back to the shared namespace.
- **Launcher death** (user code can SIGKILL a same-UID sibling). Mitigate: children orphaned by launcher death reparent to execd (PID 1), whose existing reap loop collects them, so exit-status and zombie guarantees survive; execd retains fds to the launcher's user and network namespaces and — being the userns creator's UID — can re-enter them to fork a replacement launcher without any initial-userns capability. Launch availability degrades only transiently.
- **Two components, one data plane** (execd/launcher vs egress sidecar). Mitigate: strict split — the sidecar owns every pod-netns rule and sysctl; execd/launcher own only process and inner-netns state. Sidecar restart re-runs its own install path end-to-end; nothing it flushes belongs to anyone else.
- **Latency/throughput overhead of the veth hop and the inbound relay.** Mitigate: veth pairs are intra-kernel and the relay is per-connection user-space copying execd already performs for `/proxy/{port}`; measure with the `benchmark/` harness before promoting beyond opt-in.
- **Data-plane divergence from Fast Sandbox.** Mitigate: the design is explicitly the N=1 parameterization of `fastsandboxnft` and the Fast Sandbox listener wiring, not a third rule generator; behavior fixes land once.

## Design Details

Bootstrap sequence (no capability added to the application container at any point):

1. execd (PID 1) forks the inner-netns launcher; the launcher calls `unshare(CLONE_NEWUSER | CLONE_NEWNET)` with the standard single-UID mapping, bringing up `lo` and holding a listening unix socket for launch requests.
2. The launcher sends its netns fd to the egress sidecar over the shared-volume unix socket; execd also retains fds to `/proc/<launcher>/ns/{user,net}` for recovery.
3. The egress sidecar, using the received fd: creates `veth0`/`veth1` (RTM_NEWLINK with `IFLA_NET_NS_FD`), configures `veth1` (`169.254.255.2/30`), installs the proxied-mode nftables chains (single-subject `fastsandboxnft`: prerouting redirects, authoritative input, forward default-deny + leases + platform overlays, source-pinning, SNAT), binds DNS proxy and mitmproxy on the `veth1` address, and only then enables `net.ipv4.ip_forward`.
4. The launcher configures the inner side (`169.254.255.1/30` on `veth0`, default route via `.2`); the server's readiness gate releases the entrypoint only after the sidecar reports the proxied-mode rule set ready.
5. Every user process launch is delegated to the launcher over its socket; the launcher invokes the OSEP-0018 launch primitive (`opensandbox-launcher`) for each child, so the single hardening prelude (capability drop, seccomp, `no_new_privs`, env stripping) is preserved verbatim, and relays exit statuses back to execd's managed-process bookkeeping. Orphans reparent to execd (PID 1) and are reaped by the existing loop.

Enforcement mapping (all rules owned by the egress sidecar):

| Concern                     | Today (shared netns, `output` hook)     | Proxied Network mode (single-subject `fastsandboxnft`)            |
|-----------------------------|-----------------------------------------|-------------------------------------------------------------------|
| DNS interception            | REDIRECT :53 → loopback DNS proxy       | prerouting REDIRECT :53 from `veth1` → DNS proxy on `veth1` addr  |
| HTTP(S) interception        | REDIRECT :80/443 → loopback mitmproxy   | prerouting REDIRECT from `veth1` → mitmproxy on `veth1` addr      |
| Redirected-flow enforcement | `output` chain                          | authoritative `input` chain, original-destination verdicts        |
| Passthrough + leases        | `output` chain                          | `forward` chain (deny-first, leases)                              |
| Platform overlays           | `output` chain, ahead of user policy    | `forward` + `input` chains, ahead of user policy (same precedence)|
| Re-originated proxy sockets | `output` chain leases                   | `output` chain leases (unchanged; no other OUTPUT writer exists)  |
| Source validation           | n/a (same netns)                        | `veth1` source-pinning + strict `rp_filter`                       |
| Workload `NET_ADMIN`        | must be dropped (still true)            | additionally bounded by inner netns/userns                        |

Inbound path:

- Kubernetes: the ingress AgentSandbox provider resolves the sandbox service FQDN and reaches execd's web surface as today (`components/ingress/pkg/proxy/url.go`, `agent_sandbox_provider.go`); execd's relay (`components/execd/pkg/web/proxy.go`) dials `169.254.255.1:<port>` instead of `127.0.0.1:<port>` when proxied mode is active. Declared endpoint ports are served by per-port TCP relays execd binds in the pod namespace, forwarding to the same port on the inner address.
- Docker: identical — the relay is runtime-agnostic (`ProxyMiddleware` is registered unconditionally), so one code path covers both runtimes.

Configuration:

- Server TOML `[egress] network_mode = "proxied"` (default: current shared-namespace behavior). Scope: per-sandbox sidecar profile with a `networkPolicy`; Kubernetes pool mode and Fast Sandbox are rejected for this flag (pool mode already rejects `networkPolicy`).
- execd receives `EXECD_INNER_NETNS=1` and the /30 via the bootstrap environment; the egress sidecar receives the matching profile flag and the shared-socket path.
- Docs: `docs/architecture/network/egress.md` gains a proxied-mode section; the mesh guidance ("exclude sandbox pods from injection") is unchanged.

## Test Plan

- **Unit**: launcher userns/netns setup and recovery fds in execd; fd handover protocol; single-subject parameterization of `fastsandboxnft` (chain set, overlay precedence, source-pinning, SNAT scoping); relay dial-address selection.
- **E2E (regression)**: existing egress suites (`dns`, `dns+nft`, credential injection, platform overlays — including `deny.always` beating `defaultAction: allow` and the `reachable.ports.cap` floor for direct-IP dials) under `network_mode = "proxied"`, identical verdicts expected.
- **E2E (inbound)**: Kubernetes ingress endpoint and `/proxy/{port}` round-trips on both runtimes against a listener bound by user code in the inner namespace.
- **E2E (isolation)**: workload granted `NET_ADMIN`+`NET_RAW` *inside the inner namespace* flushes everything it can see and emits forged-source raw packets (pod IP, `veth1` address, out-of-/30): pod-side enforcement still blocks non-allowlisted egress and drops forged sources.
- **E2E (lifecycle)**: egress sidecar kill/restart mid-sandbox — forwarding is disabled during the outage (no unfiltered window), the full rule set is re-installed after restart, and inbound relays keep working; launcher SIGKILL — in-flight children reparent and report exit statuses, and a replacement launcher restores launches.
- **E2E (bootstrap race)**: entrypoint is provably not released before the sidecar's proxied rule set is ready; sidecar held down → sandbox start fails closed.
- **E2E (environment)**: unprivileged userns disabled → proxied-mode sandbox refuses to start with a clear error.
- **Benchmark**: `opensandbox-bench` comparison of shared-netns vs proxied mode for connection setup latency, bulk throughput, and the inbound relay path.

## Drawbacks

- More moving parts at bootstrap: userns probe, fd handover, resident launcher, and per-port relays join the critical path, and debugging spans two namespaces and two components.
- Per-flow overhead: a veth hop for egress and a user-space relay hop for inbound.
- Requires unprivileged user namespaces, which some hardened nodes disable; those environments cannot use proxied mode.
- The workload no longer observes the pod IP on its interfaces.

## Alternatives

- **Status quo (capability dropping + OSEP-0018 layering).** Defends the shared namespace but cannot express "enforcement out of the workload's reach"; a single capability regression voids the egress guarantee.
- **execd performs netns setup with container-granted `CAP_NET_ADMIN`+`CAP_SYS_ADMIN`.** Rejected: it inverts the documented capability model (the egress sidecar holds the pod's only `NET_ADMIN`, enforced by the server), and a container-level grant cannot be confined to bootstrap — `kubectl exec`/`docker exec` and container restarts re-enter with the full container capability set, reintroducing exactly the pod-netns `NET_ADMIN` this proposal exists to remove.
- **Inbound via netfilter DNAT (pod IP user ports → inner address).** Rejected: DNAT'd flows traverse the forward chain and would need conntrack-state accept rules that widen the deny-first surface; locally-originated loopback dials never traverse PREROUTING at all; rule ownership would straddle components; and the service-FQDN ingress path (kube-proxy translation) composes poorly. The relay reuses an existing, runtime-agnostic surface instead.
- **MicroVM runtimes (Kata).** Hardware boundary, but not available on all target platforms and does not help the default runc path.
- **Moving the egress sidecar to the host or a dedicated pod.** Stronger separation but requires node agents or cross-pod steering, breaking the self-contained pod model and the Docker story.
- **eBPF-based enforcement in the shared namespace.** Harder to unload than iptables, but still shares the namespace with the workload.

## Infrastructure Needed

None: all new tests run in the existing Kind/Docker CI environments.

## Upgrade & Migration Strategy

Purely opt-in: `network_mode = "proxied"` per server deployment. Existing sandboxes and the default mode are unaffected. Promotion to default would be a separate decision after benchmark and soak results, with the shared-netns path retained for gVisor, userns-restricted, and other constrained runtimes.
