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

This proposal adds an opt-in **Proxied Network mode** that runs sandbox user processes inside a dedicated **inner network namespace** connected to the pod network namespace through a single veth pair, with a **fully proxied data plane**: every flow leaving the inner namespace terminates at a local proxy on the pod side, receives an admission verdict on its original destination, and is re-originated there. Nothing is forwarded, so the mode needs no `ip_forward`, no SNAT, and no forward-chain policy; enforcement happens at the veth boundary, out of the workload's reach, with no capability added to the application container. Because all sandbox egress becomes locally-generated proxy traffic, a service-mesh sidecar (Istio/Envoy), when present, captures all of its TCP egress — mesh coexistence falls out of the architecture instead of fighting it. The first iteration targets the Kubernetes runtime.

## Motivation

Today the sandbox workload and the egress sidecar share one network namespace (`docs/architecture/network/egress.md`). Enforcement relies on iptables REDIRECT and nftables rules installed in that shared namespace, and on the server dropping `NET_ADMIN` from the application container. The enforcement boundary is therefore a capability, not a namespace: if user code ever reaches `NET_ADMIN` in the shared namespace — a container runtime vulnerability, an operator misconfiguration, or an image that must legitimately run privileged tooling — it can flush the egress rules and bypass the policy entirely. OSEP-0018's privilege layering reduces this risk but still defends the same shared namespace rather than removing the workload from it.

A second consequence of the shared namespace is mesh incompatibility: a transparent mesh sidecar rewrites the same OUTPUT path the egress rules police, so sandbox pods must be excluded from mesh injection today. Platform operators who run Istio expect every flow leaving a pod to traverse the mesh sidecar; the shared-namespace design cannot offer that. Moving the workload behind a veth boundary and re-originating everything from the pod namespace gives the mesh exactly one kind of egress to capture — locally-generated proxy sockets — which is the traffic shape mesh sidecars are built for.

The guiding principle is that **no enforcement element is placed on the user side of the boundary**: inspection, injection, and blocking all happen on the pod namespace side, out of the workload's reach.

### Goals

- Run all sandbox user processes (entrypoint, `/command`, `/code`, PTY, isolated sessions) inside an inner network namespace whose only interface is one end of a veth pair.
- Add **no capability** to the application container and keep `NET_ADMIN`/`NET_RAW` dropped from it exactly as the server enforces today; all pod-side privileged network operations are performed by the egress sidecar (the pod's only `NET_ADMIN`) or by the egress bootstrap init container.
- Fully proxied data plane: TCP and DNS from the inner namespace are redirected to pod-side proxies, **every proxy applies an admission verdict on the original destination at connection-accept time, before any payload (including a TLS ClientHello) is read and before re-originating** — for the mitmproxy path this is new, explicitly required behavior (today it delegates L3/L4 enforcement to kernel rules per OSEP-0023's non-goals), and it means OSEP-0023's interception decision tree and its decision registry only ever observe admitted flows.
- Preserve the launch contract of OSEP-0018 unchanged: execd remains the direct parent of every user process (stdio pipes, PTY controlling-terminal acquisition, reaping, exit-status propagation all as today), with namespace entry folded into the launch step itself — no resident intermediary.
- Preserve identity semantics: real `setuid`/`setgid`/`setgroups` to arbitrary image and OSEP-0013 session UIDs keep working, because user processes stay in the initial user namespace and only join the inner **network** namespace.
- Preserve the inbound wire contract — clients (ingress, SDKs) keep dialing the endpoint address and user port they dial today — via one transparent pod-side relay path, with no new "declared ports" API.
- Fail-closed across the whole lifecycle (bootstrap, egress sidecar restart, app-container restart) using a dedicated, never-removed fence table, with an explicit execd↔sidecar readiness handshake gating the entrypoint.
- When a service-mesh sidecar is injected, all sandbox **TCP** egress traverses it; sandbox policy is enforced before the mesh, at the veth boundary and in the proxies.
- Opt-in rollout with no behavior change for existing deployments.

### Non-Goals

- Replacing OSEP-0018 privilege layering; it remains the first line of defense, and this proposal does not make it acceptable to grant `NET_ADMIN`/`NET_RAW` to workloads.
- Changing the Fast Sandbox data plane. Pooled and Fast Sandbox sandboxes are out of scope (Kubernetes pool mode rejects `networkPolicy` today; Fastlet slots already provide per-subject attachment); this OSEP covers the per-sandbox sidecar profile only.
- Composing with upstream-proxy forward mode (OSEP-0030) in the first iteration. The two modes are **mutually exclusive in v1**: forward mode rejects `networkPolicy` creates while proxied mode requires one, and forward mode mandates CONNECT tunneling with no direct-dial fallback while the proxied relays dial directly after their verdict. A verdict-then-CONNECT composition is plausible future work (see Open Questions), but it is not specified here, and `network_mode = "proxied"` is rejected when `egress.mode = "forward"`.
- The Docker runtime in the first iteration. On Docker the application container joins the egress sidecar's network namespace (`network_mode: container:<sidecar>`), so a sidecar restart destroys the shared namespace and every rule in it — the fence-survivability model below has no Docker install point, and Docker needs its own lifecycle design (see Open Questions).
- Non-DNS UDP and other non-TCP protocols in the first iteration: flows from the inner namespace that are neither TCP nor DNS are dropped (see Open Questions). Inbound UDP endpoints are likewise unsupported in proxied mode v1.
- Inter-sandbox east-west networking changes or IPv6-specific design.
- Supporting gVisor runtimes and runtimes where unprivileged user namespaces are disabled (proxied mode refuses to start there).

## Requirements

- No capability additions to the application container (`server/opensandbox_server/services/k8s/egress_helper.py` keeps dropping `NET_ADMIN`/`NET_RAW` as today).
- Proxied mode **requires execd init mode** (`runtime.execd_run_as_init=true` / `EXECD_INIT`) and a **fail-closed launch wrap**: in non-init bootstrap the entrypoint is started as a shell sibling and never passes the launch primitive, and today's hardening wrap degrades to direct exec when disabled or when the launcher binary is missing (`components/execd/pkg/runtime/hardening_linux.go`) — either path would silently run user code in the pod namespace. Under `network_mode = "proxied"`, the server must reject non-init configurations, and execd must refuse to launch (not degrade) when the launch primitive is unavailable.
- Proxied mode **requires pod-template validation** equivalent to forward mode's `validate_forward_mode_pod_spec`: operator templates that set `hostNetwork`, `hostPID`, `shareProcessNamespace`, privileged containers, or grant `NET_ADMIN`/`NET_RAW` are rejected — `hostNetwork` alone would otherwise make the "pod network namespace" the node's namespace and install the fence and veth on the node itself.
- The runtime must permit one unprivileged `unshare(CLONE_NEWUSER | CLONE_NEWNET)` call inside the application container at bootstrap; where seccomp/apparmor or `kernel.unprivileged_userns_clone` forbids it, proxied mode must fail the sandbox start with a clear error.
- Single rule owner at runtime, with one carve-out: the egress sidecar writes pod-netns netfilter state after init, but the baseline fence lives in a **dedicated table** (working name `inet opensandbox-fence`) that is installed by the egress bootstrap init container and is excluded from every sidecar code path that deletes or replaces rules — the sidecar's static-apply and shutdown paths today delete `table inet opensandbox` wholesale (`components/egress/pkg/nftables/manager.go`), so reusing that table would destroy the fence in exactly the windows it exists to cover. No sidecar apply, shutdown, cleanup, or generation flush may touch the fence table.
- The inbound surface must keep today's wire contract: ingress dials the resolved endpoint and the user's port directly (`components/ingress/pkg/proxy/url.go` joins `host.endpoint` with the requested port, and the BatchSandbox provider resolves raw pod IPs), so proxied mode must transparently accept those dials for any port without pre-declaration — including the loopback re-dials a mesh sidecar performs for inbound.
- Policy semantics: OSEP-0001 verdicts (FQDN allow/deny, leases, platform overlays `deny.always` / `allow.always` / `reachable.ports.cap`) apply to inner-originated traffic with identical outcomes, enforced as proxy-side admission verdicts on original destinations backed by a **new read-side verdict API** (see Design Details — today's lease engine exposes only enforcement writes); contracts that operate on established connections (`?dropEstablished=true`, reconnect grace) are re-expressed against proxy-owned connections, closing **both legs** of a revoked connection (upstream and the workload-facing socket across the veth) so the workload observes prompt closure as it does today.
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
│  │  user processes stay in   │         │ · L4 relay · inbound  │    │
│  │  the initial userns and   │         │   relay — all with    │    │
│  │  join only this netns)    │         │   orig-dst verdicts   │    │
│  │                           │         └──────────▲────────────┘    │
│  │  user processes           │                    │ REDIRECT         │
│  │        │ all egress       │                    │ (input path;     │
│  │        ▼ (default route)  │                    │  nothing is      │
│  │     veth0 ◄── veth pair ──┼──► veth1 ──────────┘  forwarded)     │
│  └──────────▲────────────────┘                                      │
│             │ inbound: transparent relay accepts endpoint dials on   │
│             │ any user port (uplink and loopback paths), dials inner │
│                                                                      │
│  All egress leaves as proxy-re-originated OUTPUT sockets →           │
│  an injected mesh sidecar (Istio Envoy) captures all TCP egress.     │
│  Fail-closed: dedicated fence table + execd↔sidecar ACK gate         │
│  before the entrypoint is released.                                  │
└──────────────────────────────────────────────────────────────────────┘
```

- **Namespace creation without privileges.** At bootstrap, execd runs a one-shot, single-threaded netns-init helper (re-exec'd; namespace syscalls happen in a pre-main constructor, the pattern runc's nsexec uses) that calls `unshare(CLONE_NEWUSER | CLONE_NEWNET)`, maps its own UID, brings up `lo`, and hands the new netns fd to execd and to the egress sidecar, then exits. The user namespace is load-bearing: execd has no `CAP_SYS_ADMIN`, so a bare `unshare(CLONE_NEWNET)` would fail with `EPERM` — creating the network namespace inside a fresh user namespace is the only unprivileged route. The user namespace exists only to own the network namespace; **no user process ever joins it**, so real identity drops (`setgroups`/`setgid`/`setuid` to arbitrary image or OSEP-0013 session UIDs) are untouched.
- **The egress sidecar wires everything, then drops its handle.** Holding the netns fd (and being capable over the child userns's objects from the initial namespace), the sidecar creates the veth pair with `RTM_NEWLINK`/`IFLA_NET_NS_FD`, configures both ends (inner `169.254.255.1/30`, pod-side `169.254.255.2/30`, inner default route), installs the redirect and input rules, ACKs — and then **closes its copy of the netns fd**. execd's retained fd is thereafter the only long-lived **fd** reference; member processes running inside the namespace also pin it, so on an app-container death the namespace disappears when the container's cgroup kill completes, not at the instant execd exits — the undetected window is bounded by kubelet's kill semantics, and the generation handshake below, not interface events, is the authoritative teardown signal.
- **Launch path unchanged from OSEP-0018, made mandatory.** The exec'd launch primitive gains one step: enter the inner network namespace via `setns(2)` on the retained fd before its hardening prelude. The primitive is single-threaded at that point (pre-main constructor), execd stays the direct parent — stdio pipes, PTY `Setsid`/`Setctty`, the reap loop, and exit-status propagation are byte-for-byte today's machinery. In proxied mode this wrap is **fail-closed**: init mode is a hard precondition, and a missing or failing launch primitive aborts the launch instead of degrading to direct exec. There is no resident launcher, no second IPC protocol, and nothing to respawn.
- **Fully proxied egress with verdicts in every proxy.** nat rules on the pod side REDIRECT traffic arriving from `veth1`: DNS (53/udp+tcp) to the DNS proxy, TCP 80/443 to transparent mitmproxy, and all other TCP to an L4 relay. Both relays (L4 egress and inbound) are **adaptations of the OSEP-0030 forward-mode relay** (`components/egress/pkg/forwarder`) — adaptation, not drop-in reuse, flagged as new work: the current package hardwires its HTTP CONNECT upstream leg and requires gateway configuration at construction, and its accept loop refuses loopback/link-local original destinations outright, so proxied mode needs the accept/orig-dst/byte-pump core extracted with a pluggable upstream leg and a carve-out for the loopback and inner-/30 destinations the inbound path legitimately carries. Every proxy — the L4 relay **and mitmproxy** — applies its admission verdict (leases, platform overlays, `defaultAction`) on the original destination **at accept time, before reading any client bytes**: denied flows are refused before a TLS handshake exists, so no forged certificate is ever presented for a denied destination and OSEP-0023's decision registry never admits them. The interface-scoped PREROUTING redirect set (from-`veth1`, all-TCP, infra-port exclusions) is **new helper surface** in `pkg/iptables`, modeled on the existing gateway helpers but not provided by them (the existing all-TCP capture helper is OUTPUT-hook and exempts `169.254.0.0/16` outright). Redirected flows are locally delivered, so nothing requires `ip_forward` or SNAT; the forward hook stays at the fence's unconditional drop. Non-TCP/non-DNS inner traffic is dropped (v1 scope). Listeners bind `0.0.0.0` with input-hook scoping, as the Fast Sandbox gateway listeners do today (`fastsandbox_mitm.go`, DNS on `:15353` all-interfaces).
- **One transparent inbound path (sidecar-owned).** The egress sidecar runs the transparent inbound relay. Two redirect rules feed it: a nat PREROUTING rule on the pod's uplink for TCP to user ports, and a nat OUTPUT rule for locally-originated dials to the pod IP or loopback on user ports — the latter is what a mesh sidecar's inbound hand-off actually does (Envoy terminates on 15006 and re-dials the original port locally), and it is also how **execd's `/proxy/{port}` keeps working with no code change**: execd keeps dialing `127.0.0.1:<port>` and the OUTPUT rule carries it through the relay, so there is exactly one inbound mechanism to build, test, and reason about. Both rules exclude the reserved infra set: execd's API port, the egress API and proxy/relay listener ports, and — when mesh injection is detected — the **entire Istio sidecar port range 15000-15099** (not just the inbound capture ports: pilot-agent's continuous `127.0.0.1:15000` admin dials and the `15053` DNS-capture resolver must never be swallowed by the relay). Dials toward the inner /30 itself are excluded so the relay's own forward leg is not re-captured. Workload **self-dials** (inner-originated connections whose original destination is the pod IP or the pod's own endpoints) are admitted by the L4 relay without a lease lookup and short-circuited directly to the inner address — pod-self traffic is implicitly allowed, as it is today in the shared namespace, and skips the double-relay hairpin. Inbound is unavailable while the egress sidecar restarts, consistent with egress unavailability in the same window.
- **Fail-closed via a dedicated fence table + an explicit handshake.** The egress bootstrap init container — today built only for forward mode; proxied mode extends the server to build it (with a proxied-specific fence script) for every proxied sandbox — installs the baseline into the dedicated fence table: drop-all on the forward hook and drop-from-`veth1`-by-default on the input hook. The fence table is installed before any workload container starts, is never touched by the sidecar's apply/replace/shutdown/generation-flush paths, and is therefore **never removed** while the pod lives; the sidecar's runtime chains (in its own table, as today) open only the proxy ports. Separately, execd does not release the entrypoint until the sidecar acknowledges, over the handover channel, that wiring and rules are in place; no acknowledgment within the timeout fails the sandbox start. This gate lives in execd (which owns entrypoint release in init mode) because the Kubernetes sidecar readinessProbe cannot hold the app container's entrypoint.

### Notes/Constraints/Caveats

- The veth /30 is a fixed, documented constant (default `169.254.255.0/30`, configurable). The invariant is "outside link-local addresses used inside pod network namespaces" — CNI next-hop conventions (`169.254.1.1` under AWS VPC CNI and Calico) and the metadata service (`169.254.169.254`) must never fall inside it; the default sits in the RFC 3927 reserved top /24, which autoconfiguration never assigns.
- The input chain accepts, from `veth1`, two flow classes — stated explicitly, conntrack-state accepts are part of this design: (a) packets whose source is the inner /30 host address and whose (post-REDIRECT) destination is a proxy listener port, plus `ct state established,related` packets of those flows; and (b) `ct state established,related` reply packets of the **relay's** connections toward the inner /30 (the inbound relay and the L4 relay's self-dial short-circuit), without which every inbound round-trip would die at the fence. Everything else from `veth1`, including forged-source raw frames (`NET_RAW` is locally harmless inside the inner namespace but frames still cross the veth), is dropped.
- The inner namespace's workload cannot reach pod-infra listeners (execd API, egress admin API, mesh sidecar admin ports): infra ports are excluded from the from-`veth1` REDIRECT, so such dials fall through to the input chain's drop; they never reach a proxy or a verdict.
- `EXECD_BOOTSTRAP_PRE_SCRIPT` keeps its current semantics: it is sourced into the bootstrap shell, in the pod namespace, before execd starts — unchanged by this proposal. It runs with no added capabilities and behind the already-installed fence; it is an image/operator surface, not a sandbox-API surface.
- Workload tooling that inspects interfaces observes the link-local address, not the pod IP; workloads needing pod identity use the metadata the server already exposes, and dials to that pod IP from inside are served by the self-dial short-circuit above.
- A capability-regressed process inside the inner namespace that somehow gained `NET_ADMIN` can reconfigure only the inner namespace; reaching the pod namespace would additionally require `CAP_SYS_ADMIN` plus a reachable netns handle. OSEP-0018's seccomp denylist blocks `setns` **when the hardening floor is enabled** — and proxied mode makes the launch wrap mandatory (Requirements), so operators get that layer by construction rather than by optional configuration.

### Risks and Mitigations

- **Enforcement point moves from kernel to userspace for proxied flows.** Today leases and platform overlays are kernel nftables rules that hold even if a proxy misbehaves; in proxied mode the authoritative verdict for inner-originated flows lives in proxy code parsing workload-controlled bytes. Mitigate: the destination-keyed output-hook backstop is retained whenever no mesh sidecar is injected (re-originated flows are still checked in-kernel against leases, as mitmproxy's upstreams are today); the fence bounds what a compromised proxy can receive but not what it can emit — this residual is stated so reviewers can weigh it.
- **Verdict snapshots replace one kernel transaction with a multi-consumer swap.** The verdict state has three consumers in separate processes (L4/inbound relay, mitmproxy addon, DNS proxy). Mitigate: versioned snapshots with two-phase activation — the sidecar distributes version N, activates it only after **all** consumers acknowledge, and any consumer failure leaves every consumer serving N-1; the overlay hot-reload "publish only after enforcement accepts" contract maps onto the activation step. `reachable.ports.cap` is enforced **solely in the verdict path** — the REDIRECT rule set is static and captures all TCP uniformly, so overlay reloads never rewrite iptables and no capture/verdict skew window exists.
- **Unprivileged user namespaces unavailable** (hardened seccomp/apparmor, `unprivileged_userns_clone=0`). Mitigate: the netns-init helper probes first; failure aborts sandbox creation with a clear error (fail-closed), never a silent fallback to shared-netns.
- **Protocol narrowing**: v1 drops non-TCP/non-DNS egress, which today's `dns+nft` mode can pass to leased IPs. Mitigate: documented limitation, listed in Open Questions with the candidate design (TPROXY-based UDP relay); operators needing such protocols keep the default mode.
- **Data-path and startup overhead**: today an allowed non-80/443 TCP connection rides the kernel path with zero userspace hops; proxied mode terminates and re-originates every egress connection and relays every inbound connection, and bootstrap adds a serial chain (fence init, userns probe, fd handover, wiring, ACK) before the entrypoint. Mitigate: `splice(2)` on the relay fast paths; the benchmark acceptance budget covers connection-setup latency, bulk throughput, **and sandbox cold-start delta** vs shared-netns, agreed before any promotion beyond opt-in; opt-in remains the guard.

## Design Details

Bootstrap sequence:

1. The egress bootstrap init container (`NET_ADMIN`; built by the server for every proxied-mode sandbox — today this init container exists only under forward mode, so proxied mode adds the build path and a proxied-specific fence script) installs the fence into the dedicated `inet opensandbox-fence` table — forward-hook drop-all, input-hook drop-from-`veth1`-by-default — before any workload container starts.
2. execd starts (PID 1, init mode required, no added caps) and re-execs the one-shot netns-init helper: `unshare(CLONE_NEWUSER | CLONE_NEWNET)` in a pre-main constructor, self-UID mapping, `lo` up; it passes the netns fd back to execd over its inherited socketpair and exits.
3. execd connects to the egress sidecar's handover socket — a unix socket in a subdirectory of the **existing** shared `opensandbox-bin` emptyDir (`/opt/opensandbox`, already mounted writable into both containers). Cross-container permissions are explicit: the sidecar (root) creates the subdirectory with mode `0711` so a non-root execd (the image's `USER`) retains path traversal, and the handshake authenticates with a **server-issued shared token** injected into both containers' environments at creation — possession of the token, not directory secrecy, is the authn boundary. execd sends the netns fd, the token, and a monotonically increasing sandbox generation, retrying with backoff; the sidecar listens for the pod's lifetime and re-listens on restart.
4. The sidecar validates the token, wires the veth pair and both addresses via netlink with `IFLA_NET_NS_FD`, installs its runtime chains (the new from-`veth1` redirect helper set; input-chain accepts per the Notes) in its own table — never touching the fence table — confirms its listeners (DNS proxy, mitmproxy, L4 relay, inbound relay) are bound, ACKs the generation, and **closes its netns fd copy**.
5. execd releases the entrypoint only after the ACK; timeout → sandbox start fails. Every later launch goes through the launch primitive, which `setns(2)`-enters the inner netns (pre-main, single-threaded, using the fd execd retains) and then runs the unchanged hardening prelude; in proxied mode a missing primitive aborts the launch. Capability note: the primitive runs with execd's euid, which owns the child userns, so it is capable over the inner netns without any initial-userns capability grant.

Generation and teardown semantics: the **authoritative** teardown trigger is the arrival of a handshake with a higher generation — the sidecar then deletes any stale `veth1` by name, flushes old-generation runtime chains (fence table untouched), and wires the new namespace before ACKing. `veth1` link-down is an opportunistic early-cleanup signal only: member processes pin the namespace independently of fds, so after an app-container crash the old namespace (and `veth1`) can outlive execd until the cgroup kill completes, and correctness never depends on the link event.

Lifecycle matrix:

| Event | Detection | Recovery |
|-------|-----------|----------|
| Egress sidecar crash/restart | execd's handover connection drops | Fence table (untouched by sidecar lifecycle) keeps the boundary closed. Egress **and inbound** are unavailable for the window (the sidecar owns all proxies and relays, including the `/proxy` path). Restarted sidecar re-listens; execd re-sends fd + token + current generation; sidecar reconciles idempotently and re-ACKs. |
| App container restart (execd dies) | Namespace dies when the container's cgroup kill completes (member processes pin it past execd's exit); authoritative signal is the new execd's higher-generation handshake, with `veth1` link-down as opportunistic early cleanup | Sidecar tears down stale chains/veth on either signal, wires the fresh namespace, ACKs the new generation. The fence never moved, so no window opens. |
| netns-init helper fails (userns forbidden) | Non-zero exit before fd handover | Sandbox creation fails with an explicit error; nothing started. |
| Launch primitive missing/failing | Launch-time check in execd | Launch refused (fail-closed); no degrade-to-direct-exec in proxied mode. |
| Pause/resume | Resume re-runs execd bootstrap | Same as app-container restart: re-handshake with a higher generation. |

Enforcement mapping:

| Concern | Today (shared netns) | Proxied Network mode |
|---------|----------------------|----------------------|
| DNS interception | nat OUTPUT REDIRECT :53 → DNS proxy | nat PREROUTING (from `veth1`) REDIRECT :53 → DNS proxy |
| HTTP(S) interception | nat OUTPUT REDIRECT :80/443 → mitmproxy; L3/L4 verdicts in kernel output rules | REDIRECT from `veth1` → mitmproxy; **accept-time verdict on `SO_ORIGINAL_DST` before any ClientHello is read** (denied flows never see a forged certificate and never enter the OSEP-0023 decision registry) |
| Other TCP | nftables leases on `output` hook | REDIRECT → L4 relay (adapted `pkg/forwarder` core); accept-time verdict via the new verdict API, then re-originate; pod-self destinations short-circuited to the inner address without a lease lookup |
| Non-TCP/non-DNS | nftables leases (`dns+nft`) | dropped (v1; see Open Questions) |
| Platform overlays | `output` chain, ahead of user policy | proxy verdict path on original destinations, ahead of user policy (same precedence); REDIRECT rules are static — overlay reloads never rewrite capture rules |
| Re-originated proxy sockets | n/a (proxies share workload netns) | `output` chain backstop, destination-keyed when no mesh; uid-scoped when mesh injected (see mesh section) |
| Inbound | direct to workload listener | uplink PREROUTING + loopback/OUTPUT REDIRECT (user ports minus infra set) → transparent relay → inner address; `/proxy/{port}` rides the same path unchanged |
| Fail-closed baseline | egress-init bootstrap fence (forward mode) | dedicated `inet opensandbox-fence` table: forward drop-all + input drop-from-`veth1`, excluded from all sidecar rule lifecycle |

Verdict API (new work, named as such): today's lease engine (`components/egress/pkg/nftables`) exposes only enforcement writes coupled to nft set programming (`AddResolvedDomain`, `AddResolvedIPs`, `ApplyStatic`), with lease liveness and reconnect grace in unexported state. Proxied mode requires extracting a read-side admission API — "is `dst addr:port` currently permitted for this sandbox?" — consulted in-process by the relays and the mitmproxy addon, decoupled from rule emission, with the versioned two-phase snapshot distribution described in Risks. OSEP-0001 contract mapping: leases and reconnect-grace bookkeeping stay in that engine; `?dropEstablished=true` maps to actively closing **both legs** of relay/mitmproxy connections whose original destination's lease is revoked — the upstream socket and the workload-facing socket across the veth — so the workload observes prompt closure exactly as it does under today's conntrack teardown; OSEP-0023 interception-mode decisions (credential-bound vs all) are unchanged, but they now run strictly after the accept-time admission verdict, so denied flows never reach them.

Configuration:

- Server TOML `[egress] network_mode = "proxied"` (default: current shared-namespace behavior). Scope: Kubernetes, per-sandbox sidecar profile with a `networkPolicy`; rejected for pool mode, Fast Sandbox, the Docker runtime (v1), non-init execd configurations, and `egress.mode = "forward"` (mutually exclusive in v1). Pod templates are validated with the proxied-mode equivalent of `validate_forward_mode_pod_spec` (no `hostNetwork`/`hostPID`/`shareProcessNamespace`/privileged/`NET_ADMIN`/`NET_RAW`).
- execd receives `EXECD_INNER_NETNS=1`, the /30, the handover socket path, and the handshake token via bootstrap environment; the egress sidecar receives the matching profile flag, socket path, and token.

## Service Mesh Integration

Principle, following the operator expectation this mode is designed around: **when a mesh sidecar is injected, all sandbox egress traverses it.** Proxied mode makes this structural for TCP — the workload cannot emit pod-netns OUTPUT traffic at all; every TCP egress byte leaves as a locally-generated socket of mitmproxy or the L4 relay. Envoy's standard outbound capture therefore sees **all sandbox TCP egress** with no capture-scoping annotations and no CIDR splitting. One carve-out is stated plainly: Istio's outbound capture is TCP-only by default, so the DNS proxy's upstream UDP:53 queries bypass the mesh unless the operator enables Istio DNS capture (`ISTIO_META_DNS_CAPTURE`) or configures TCP upstream DNS — mesh-invisible DNS (including DNS-tunneling exfiltration) remains a monitoring consideration either way.

- Sandbox policy is enforced **before** the mesh: verdicts are computed at the veth boundary and in the proxies against original destinations, so Envoy's later rewriting cannot confuse them. The mesh then applies its own posture on top — `ALLOW_ANY` passes allowlisted external dials through; `REGISTRY_ONLY` additionally requires ServiceEntries for external destinations the operator wants reachable (defense in depth: both the sandbox allowlist and the mesh egress policy must permit a flow).
- In-mesh destinations get mesh identity and mTLS on every TCP port, since the L4 relay re-originates plain TCP that Envoy upgrades per its own configuration.
- Inbound composes via the relay's **OUTPUT-path rule**: Envoy terminates inbound mTLS on 15006 and re-dials the original pod-IP:port locally — a locally-originated dial the OUTPUT redirect captures. **Rule ordering is a stated constraint**: the sidecar appends (`-A`) its PREROUTING jump so istio-init's `ISTIO_INBOUND` chain, installed at pod init, always evaluates first — uplink inbound must reach Envoy before any sandbox rule, and the mesh e2e asserts inbound traverses 15006.
- The infra-port exclusion set reserves the **entire Istio sidecar port range 15000-15099** when injection is detected — not only the capture ports: pilot-agent continuously dials `127.0.0.1:15000` (Envoy admin) for readiness aggregation, and enabling the DNS capture this section recommends adds `127.0.0.1:15053` resolver dials; swallowing either into the inbound relay would break pod readiness or DNS.
- Required mesh configuration: `traffic.sidecar.istio.io/excludeInterfaces: veth1` (the veth1-ingress REDIRECT path stays owned by the egress rules) and `holdApplicationUntilProxyStarts: true`. These are **two independent gates and both are required**: hold orders Envoy before the app container (and thus before execd and the entrypoint); execd's ACK gate orders the entrypoint after egress readiness. Neither implies the other — dropping hold can release workload dials into a still-syncing Envoy even though the egress ACK arrived.
- Named trade: destination-keyed nftables output-hook backstop rules observe post-Envoy-REDIRECT destinations and cannot stay destination-keyed. With mesh integration enabled, the output backstop is scoped by uid (proxy uids permitted), and policy authority rests entirely on the in-proxy verdicts — which is why those verdicts are mandatory in every proxy in this mode. This narrowing applies only when a mesh sidecar is present.

## Open Questions

- **Docker runtime support**: on Docker the app container joins the egress sidecar's netns (`container:<sidecar>`), so the "fence survives sidecar restarts" model has no install point and a sidecar restart destroys the namespace itself. Does Docker proxied mode warrant a different topology (dedicated netns-holder container, or accepting restart-equals-recreate semantics), or should Docker stay on the shared-netns mode indefinitely?
- **Forward-mode composition (OSEP-0030)**: v1 makes proxied and forward modes mutually exclusive, but a verdict-then-CONNECT composition (relay applies the admission verdict, then tunnels via the audited upstream gateway with identity headers instead of direct dial) looks structurally straightforward once the forwarder core is extracted. Is there operator demand, and should the `networkPolicy`-rejection asymmetry between the modes be reconciled first?
- **Non-DNS UDP egress / inbound UDP endpoints**: candidate design is a TPROXY-based UDP relay (original-destination recovery via `IP_RECVORIGDSTADDR`) feeding the same verdict engine; deferred from v1. Is parity with `dns+nft`'s leased-UDP behavior a blocker for any current adopter?
- **Verdict API shape**: should the read-side admission API live in the nftables manager package (single lease-state owner) or move lease state into a neutral engine both the nft writer and the proxies consult?

## Test Plan

- **Unit**: netns-init helper (userns probe, fd handover, failure propagation); launch-primitive `setns` step (pre-main ordering, fail-closed refusal when the primitive is missing); verdict API (lease lookup, overlay precedence, two-phase snapshot activation and rollback across all three consumers); relay original-destination recovery on both redirect paths, including loopback and inner-/30 destinations (the adapted forwarder core's carve-out); handover state machine (token validation, ACK, generation supersession, reconnect, sidecar fd-close).
- **E2E (regression)**: existing egress suites (`dns`, `dns+nft` TCP subset, credential injection, platform overlays — `deny.always` beating `defaultAction: allow`, `reachable.ports.cap` floor — and `?dropEstablished=true`) under `network_mode = "proxied"`, identical verdicts expected; new cases: SNI-less 443 dial to an unleased IP literal is denied **without any TLS handshake being observed by the workload** (accept-time verdict), and `?dropEstablished=true` closes **both legs** so the workload's socket receives prompt RST/FIN.
- **E2E (preconditions)**: `network_mode = "proxied"` with `execd_run_as_init=false`, with `egress.mode = "forward"`, or with a pod template setting `hostNetwork`/`NET_ADMIN` is rejected by the server; launch with the primitive removed is refused (no direct-exec fallback); userns-disabled runtime → clear refusal.
- **E2E (identity)**: images with `USER` ≠ execd's uid and OSEP-0013 isolated sessions with arbitrary uid/gid launch successfully and land in the inner netns with real setuid identities; a **non-root-`USER` image completes the handover** (directory traversal and token handshake) and starts.
- **E2E (inbound)**: ingress endpoint round-trips on arbitrary, never-declared user ports via both the AgentSandbox (service FQDN) and BatchSandbox (raw pod IP) resolution paths, plus `/proxy/{port}` riding the OUTPUT-redirect path — asserting reply traffic traverses the relay conntrack accept (fence intact); workload **self-dial** to its own pod IP succeeds via the short-circuit under `defaultAction: deny`.
- **E2E (isolation)**: workload granted `NET_ADMIN`+`NET_RAW` inside the inner namespace flushes what it can see and emits forged-source frames; pod-side enforcement blocks non-allowlisted egress, drops forged sources, and the workload cannot reach execd's API or the egress admin API.
- **E2E (lifecycle)**: egress sidecar kill → boundary closed (fence table present throughout, including across the sidecar's own apply/shutdown cleanup), inbound and egress both down, restart → re-handshake restores both; app-container restart → stale veth/chains torn down on the higher-generation handshake, fresh wiring, no open window; PTY and `/command` exit statuses propagate across all of the above.
- **E2E (mesh)**: Kind + Istio, sandbox pod injected: all TCP egress (443 and a non-standard port) observed leaving via Envoy with mesh identity; **inbound asserted to traverse Envoy 15006 before the relay** (ordering constraint); kubelet probes, `15000` admin dials, and `15090` scrapes reach Envoy (pod becomes and stays Ready); DNS capture enabled → `15053` dials unharmed; external allowlisted dial succeeds under `ALLOW_ANY` and is blocked under `REGISTRY_ONLY` absent a ServiceEntry; no double interception on the veth path.
- **Benchmark**: `opensandbox-bench` shared-netns vs proxied for connection-setup latency, bulk throughput (egress and inbound relay paths), **and sandbox cold-start delta** (create → entrypoint-released), with and without `splice(2)`, against the pre-agreed acceptance budget.

## Drawbacks

- Every flow crosses user space at the boundary proxies; throughput-sensitive workloads pay for isolation, where today's non-80/443 path is kernel-only, and bootstrap gains a serial handshake on the cold-start path.
- The authoritative policy check for inner-originated flows moves into userspace proxy code (kernel backstop retained only without mesh).
- v1 narrows protocol support (no non-DNS UDP, no raw L3/L4) relative to `dns+nft`, and excludes the Docker runtime and forward-mode deployments.
- More lifecycle machinery than the shared namespace: fd handover protocol, generation tracking, fence table, snapshot distribution — though each piece extends an existing mechanism (egress init, OSEP-0018 launch primitive, `pkg/forwarder` core, the shared `opensandbox-bin` volume).
- Requires unprivileged user namespaces and execd init mode; environments without either cannot run proxied mode.
- The workload no longer observes the pod IP on its interfaces.

## Alternatives

- **Status quo (capability dropping + OSEP-0018 layering).** Defends the shared namespace but cannot express "enforcement out of the workload's reach", and mesh injection remains impossible.
- **Resident in-namespace launcher process** (previous revision). Rejected: it breaks execd's direct-parentage contract (reaping, exit statuses, stdio/PTY fd plumbing would all cross an IPC boundary), is killable by same-UID user code, and its respawn path is unimplementable from multithreaded execd (`setns(CLONE_NEWUSER)` fails for multithreaded callers) — while the launch-primitive `setns` step achieves namespace entry with none of those problems.
- **Forwarding data plane (veth routing + SNAT + forward-chain policy)** (previous revision). Rejected on the two grounds that hold: it needs `ip_forward`/`rp_filter` writes the sidecar cannot perform (`/proc/sys` is read-only for unprivileged containers), and its kernel-forwarded passthrough flows would bypass an injected mesh sidecar, violating the all-through-mesh principle — plus SNAT and reverse-path state the full-proxy design simply does not have.
- **execd performs namespace setup with container-granted `NET_ADMIN`+`SYS_ADMIN`.** Rejected: inverts the documented capability model and cannot be confined to bootstrap (`exec`/container restart re-enter with full container caps).
- **Per-port inbound relays bound from a port-declaration API.** Rejected: no such declaration exists — endpoints resolve any port 1-65535 at request time — and ingress dials user ports directly on the endpoint address, so only a transparent original-destination relay preserves the wire contract.
- **Two inbound paths (`/proxy` dialing the inner address directly, relay for everything else)** (previous revision). Rejected: the OUTPUT redirect already carries loopback dials, so a direct-dial `/proxy` variant duplicates the relay path for identical traffic and doubles the test surface for no availability gain (inbound is sidecar-bound in either shape during restarts).
- **MicroVM runtimes (Kata).** Hardware boundary and mesh-compatible, but unavailable on part of the fleet and does not help the runc path.
- **eBPF enforcement in the shared namespace.** Harder to unload than iptables but still shares the namespace and still conflicts with mesh capture.

## Infrastructure Needed

An Istio-enabled Kind e2e job for the mesh integration suite; all other tests run in existing CI environments.

## Upgrade & Migration Strategy

Purely opt-in: `network_mode = "proxied"` per server deployment. Existing sandboxes and the default mode are unaffected. Promotion to default would be a separate decision after benchmark and soak results against the agreed acceptance budget (including the cold-start delta), with the shared-netns path retained for Docker, forward-mode, gVisor, userns-restricted, non-init, and protocol-dependent workloads.
