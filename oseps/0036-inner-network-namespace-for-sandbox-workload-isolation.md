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

This proposal adds an opt-in **Proxied Network mode** that runs sandbox user
processes inside a dedicated **inner network namespace** connected to the pod
network namespace through a single veth pair. All egress enforcement — DNS
filtering, nftables default-deny, and mitmproxy interception — stays on the pod
side of the veth boundary, so no enforcement element lives in a namespace the
untrusted workload can touch. As a secondary effect, sandbox traffic reaches the
egress sidecar on the FORWARD path rather than OUTPUT, which makes sandbox pods
compatible with transparent service meshes (Istio/Envoy) that capture only
locally-generated traffic.

## Motivation

Today the sandbox workload and the egress sidecar share one network namespace
(`docs/architecture/network/egress.md`). Enforcement relies on iptables REDIRECT
and nftables rules installed in that shared namespace, and on the server
dropping `NET_ADMIN` from the application container. This has two structural
consequences:

1. **The enforcement boundary is a capability, not a namespace.** If user code
   ever obtains `NET_ADMIN` in the shared namespace — through a container
   runtime vulnerability, an operator misconfiguration, or an image that must
   legitimately run privileged tooling — it can flush the egress rules and
   bypass the policy entirely. OSEP-0018's privilege layering reduces this risk
   but still defends the same shared namespace rather than removing the
   workload from it.

2. **Transparent service meshes are incompatible by construction.** Mesh
   sidecars rewrite outbound traffic in the same namespace the egress sidecar
   already rewrites, so the documented guidance is to exclude sandbox pods from
   mesh injection (`docs/architecture/network/egress.md`, "Service mesh"
   section). Platform operators running Istio for mTLS to internal services
   must choose between mesh identity and sandbox egress control.

Moving the workload into an inner namespace resolves both: the guiding
principle is that **no enforcement element is placed on the user side of the
boundary** — inspection, header injection, and blocking all happen on the pod
namespace side, out of the workload's reach, and the pod namespace OUTPUT path
is left free for a mesh sidecar.

### Goals

- Run all sandbox user processes (entrypoint, `/command`, `/code`, PTY,
  isolated sessions) inside an inner network namespace whose only interface is
  one end of a veth pair; the default route is the only path out.
- Keep every enforcement element (DNS proxy, nftables engine, mitmproxy,
  Credential Vault injection) in the pod network namespace. `NET_ADMIN` inside
  the inner namespace affects only the inner namespace.
- Preserve the existing egress policy semantics of OSEP-0001 (FQDN allow/deny,
  `dns` and `dns+nft` modes) and OSEP-0023 (credential-bound TLS interception)
  unchanged from the user's point of view.
- Allow sandbox pods to join a service mesh: traffic re-originated by the
  egress proxy toward in-mesh destinations is captured by the mesh sidecar's
  OUTPUT redirect and carries mesh identity (mTLS); allowlisted external
  destinations egress directly without traversing the mesh.
- Opt-in rollout with no behavior change for existing deployments.

### Non-Goals

- Replacing OSEP-0018 privilege layering. Capability dropping, seccomp, and
  `no_new_privs` remain the first line of defense; this proposal adds a
  namespace boundary behind it.
- Changing the Fast Sandbox (OSEP-0022) data plane in the first iteration.
  Fastlet slots already use per-subject veth attachments; aligning the two
  models is follow-up work.
- Inter-sandbox east-west networking, ingress path changes, or IPv6-specific
  design (tracked separately if needed).
- Supporting gVisor runtimes (nftables `nat` is unsupported there today).

## Requirements

- Must work on stock Kubernetes and Docker runtimes without node-level agents:
  namespace and veth setup happens entirely inside the pod's network namespace
  (`CAP_NET_ADMIN` confined to bootstrap and the egress sidecar).
- Fail-closed: if inner namespace setup fails, the sandbox must not start with
  an unconfined network.
- No user-visible API change for existing `networkPolicy` semantics; the mode
  is selected by server/pool configuration.
- Mesh coexistence must not require forking mesh configuration beyond standard
  annotations (e.g. `traffic.sidecar.istio.io/excludeInterfaces`).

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
│  │   NET_ADMIN affects       │            │ re-originated           │
│  │   inner netns only)       │            │ (locally-generated)     │
│  │        │ all egress       │     ┌──────┴────────┐                │
│  │        ▼ (default route)  │     │ Egress / CV   │   direct       │
│  │     veth0 ◄── veth pair ──┼──►  │ proxy sidecar ├──────► external│
│  └───────────────────────────┘veth1│ (inspection,  │      (allowlist)│
│                                    │  MITM headers)│                │
│          FORWARD path — not        └───────────────┘                │
│          captured by mesh OUTPUT redirect                           │
│                                                                     │
│  execd (init, PID 1) creates the inner netns + veth at bootstrap    │
└─────────────────────────────────────────────────────────────────────┘
```

- At bootstrap, before any user code runs, the sandbox init (execd as PID 1,
  OSEP-0018) creates the inner namespace and veth pair, moves `veth0` inside,
  and installs the default route. Every user process launcher then enters the
  inner namespace via `setns(2)` as part of the existing pre-exec prelude.
- The pod-side peer `veth1` is where interception attaches: PREROUTING REDIRECT
  rules steer DNS and HTTP(S) arriving from the inner namespace into the DNS
  proxy and mitmproxy exactly as OUTPUT REDIRECT does today; the nftables
  default-deny moves from the `output` hook to the `forward` hook.
- The egress proxy terminates the workload's connections and **re-originates**
  them from the pod namespace. Re-originated connections are locally-generated,
  so a mesh sidecar's OUTPUT capture sees them and applies mesh policy/mTLS to
  in-mesh destinations. Destinations inside internal CIDRs that must not be
  MITM'd are passed through without interception but still re-originated for
  mesh capture; allowlisted external destinations are dialed directly (scope
  split between mesh and direct egress).
- The mesh sidecar is configured to ignore the veth path
  (`excludeInterfaces: veth1` or equivalent) so forwarded packets are never
  double-captured; only the egress proxy's re-originated sockets traverse it.

### Notes/Constraints/Caveats

- The inner namespace uses a link-local /30 (e.g. from `169.254.0.0/16`) so it
  never collides with cluster CIDRs; pod-side SNAT to the pod IP keeps return
  routing and mesh source attribution working.
- `ip_forward` must be enabled inside the pod namespace only; node sysctls are
  untouched.
- DNS, UDP, and ICMP from the workload follow the same forward path; the
  existing DNS-proxy lease flow (OSEP-0001) is unchanged apart from the hook
  point.
- Sandbox-to-sandbox and sandbox-to-pod hairpin traffic now has an extra hop
  through the veth pair; benchmarks must quantify this.

### Risks and Mitigations

- **Latency/throughput overhead of the extra hop and re-origination.**
  Mitigate: veth pairs are intra-kernel; measure with the `benchmark/` harness
  before promoting beyond opt-in.
- **Setup complexity at bootstrap (race with user code).** Mitigate: execd
  creates the namespace before exec'ing the entrypoint; failure aborts sandbox
  start (fail-closed), consistent with the egress readiness gate.
- **Divergence between pod-sandbox and fast-sandbox data planes.** Mitigate:
  reuse the slot/veth conventions from OSEP-0022 where possible; convergence is
  listed as follow-up.
- **Mesh misconfiguration could re-capture forwarded traffic.** Mitigate:
  document the required annotations and add an e2e that runs with Istio
  injected.

## Design Details

Namespace and interface layout (performed by execd `--init` during bootstrap,
requires `CAP_NET_ADMIN` + `CAP_SYS_ADMIN` only during this phase):

1. `ip netns add` equivalent via `unshare`/`netlink` — create inner namespace.
2. Create veth pair `veth0`/`veth1`; move `veth0` into the inner namespace.
3. Inner namespace: assign `169.254.x.1/30` to `veth0`, bring up `lo`, install
   `default via 169.254.x.2`.
4. Pod namespace: assign `169.254.x.2/30` to `veth1`, enable
   `net.ipv4.ip_forward`, SNAT inner-sourced traffic to the pod IP.
5. Drop the setup capabilities from execd's effective set; user-process
   launchers `setns()` into the inner namespace before the OSEP-0018 privilege
   prelude.

Interception rules (pod namespace, managed by the egress sidecar as today, with
the hook point changed):

| Today (shared netns)                   | Proxied Network mode                       |
|----------------------------------------|--------------------------------------------|
| `nat OUTPUT` REDIRECT :53 → DNS proxy  | `nat PREROUTING -i veth1` REDIRECT :53     |
| `nat OUTPUT` REDIRECT :80/443 → mitm   | `nat PREROUTING -i veth1` REDIRECT :80/443 |
| nftables default-deny on `output` hook | nftables default-deny on `forward` hook    |
| app container must drop `NET_ADMIN`    | inner netns bounds `NET_ADMIN` blast radius|

Configuration:

- Server TOML `[egress] network_mode = "proxied"` (default: current behavior).
- Kubernetes: pool/template flag surfaced the same way as the egress `mode`
  today; execd receives `EXECD_INNER_NETNS=1` via the bootstrap environment.
- Mesh coexistence documented in `docs/architecture/network/egress.md`
  (replacing the current "exclude sandbox pods from mesh injection" guidance
  for this mode).

Internal CIDR handling: the egress proxy consults the platform rule overlays
(`deny.always` / `allow.always`) plus a new `mesh.cidrs` list; matches are
re-originated without TLS interception (passthrough) so mesh mTLS applies
end-to-end, non-matches follow the existing interception/allowlist flow.

## Test Plan

- **Unit**: netlink setup/teardown in execd (namespace, veth, routes, SNAT);
  rule generation for the PREROUTING/forward hook variants in
  `components/egress`.
- **E2E (regression)**: run the existing egress e2e suites (`dns`, `dns+nft`,
  credential injection) under `network_mode = "proxied"` — identical verdicts
  expected.
- **E2E (isolation)**: grant `NET_ADMIN` to a workload inside the inner
  namespace, flush all tables it can see, and assert pod-side enforcement still
  blocks non-allowlisted egress (this is the property the current architecture
  cannot provide).
- **E2E (mesh)**: Kind cluster with Istio; sandbox pod with injected Envoy;
  assert in-mesh destination receives mTLS identity while external allowlist
  egress bypasses the mesh, and no double interception occurs.
- **Benchmark**: `opensandbox-bench` comparison of shared-netns vs proxied mode
  for connection setup latency and bulk throughput.

## Drawbacks

- More moving parts at bootstrap: namespace creation becomes part of the
  sandbox critical path, and debugging spans two namespaces.
- Slight per-flow overhead (veth hop + proxy re-origination) even for
  passthrough traffic.
- Tools inside the sandbox that inspect pod networking (e.g. reading the pod
  IP from interfaces) observe the link-local address instead; workloads needing
  the pod identity must use the metadata already exposed by the server.

## Alternatives

- **Status quo (capability dropping + OSEP-0018 layering).** Defends the shared
  namespace but cannot express "enforcement out of the workload's reach"; a
  single capability regression voids the egress guarantee, and mesh
  incompatibility remains.
- **MicroVM runtimes (Kata).** Provides a hardware boundary and mesh
  compatibility, but is not available on all platforms OpenSandbox targets and
  does not help the default runc path.
- **Moving the egress sidecar to the host/a dedicated pod.** Stronger
  separation but requires node agents or cross-pod traffic steering, breaking
  the self-contained pod model and the Docker runtime story.
- **eBPF-based enforcement in the shared namespace.** Harder for a workload to
  unload than iptables, but still shares the namespace and does not address
  mesh coexistence.

## Infrastructure Needed

None beyond existing CI: an Istio-enabled Kind e2e job is the only new test
environment.

## Upgrade & Migration Strategy

Purely opt-in: `network_mode = "proxied"` per server/pool. Existing sandboxes
and the default mode are unaffected. Promotion to default would be a separate
decision after benchmark and soak results, with the shared-netns path retained
for gVisor and other constrained runtimes.
