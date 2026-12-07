---
title: Mesh-Compatible Egress Mode
authors:
  - "ssup2"
creation-date: 2026-12-07
last-updated: 2026-12-07
status: draft
---

# OSEP-0046: Mesh-Compatible Egress Mode

Umbrella issue: [#3348](https://github.com/opensandbox-group/OpenSandbox/issues/3348) (closed; holds the PoC evidence). Reference implementation: branch `mesh-compat-redirects`, submitted as [PR #3353](https://github.com/opensandbox-group/OpenSandbox/pull/3353) (closed after eleven adversarial review rounds; this OSEP retro-specifies the converged design). Related follow-up: [PR #3354](https://github.com/opensandbox-group/OpenSandbox/pull/3354) (vault external-enforcement, closed, deliberately separate).

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Why composing the two layers is hard](#why-composing-the-two-layers-is-hard)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Configuration surface](#configuration-surface)
  - [Capture layer: the -101 mesh redirect chain](#capture-layer-the--101-mesh-redirect-chain)
  - [Delegation layer: filter accepts and mesh destination authority](#delegation-layer-filter-accepts-and-mesh-destination-authority)
  - [MITM-leg policy verdicts: GET /policy/verdict](#mitm-leg-policy-verdicts-get-policyverdict)
  - [Binding domain allows to real DNS answers](#binding-domain-allows-to-real-dns-answers)
  - [DoT and DoH-443 under mesh compat](#dot-and-doh-443-under-mesh-compat)
  - [Addon output relay](#addon-output-relay)
  - [Security model: UID trust](#security-model-uid-trust)
  - [Fail-closed lifecycle](#fail-closed-lifecycle)
  - [Rejected combinations and API behavior](#rejected-combinations-and-api-behavior)
  - [Pod annotations and mesh configuration](#pod-annotations-and-mesh-configuration)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Add an opt-in server config `[egress] mesh_compat` that lets the per-sandbox egress sidecar coexist with a transparent service-mesh sidecar (Istio/Envoy) injected into the same pod. Under mesh compat the egress sidecar relocates its traffic redirects into a dedicated early-priority nft chain that evaluates before istio-init's iptables-legacy nat rules and exempts the mesh proxy UID, so credential injection (Credential Vault, OSEP-0012/OSEP-0023) keeps working on the egress MITM leg while outbound destination authority for TCP the egress sidecar does not itself intercept is deliberately delegated to the mesh (a `REGISTRY_ONLY` outbound policy and its ServiceEntries) — with the sandbox pod's own mTLS identity and the mesh's telemetry intact. The policy verdict for MITM-intercepted flows, which the mesh rewrite would otherwise hide from the nft chain, is enforced in-proxy by asking the Go policy engine per upstream dial. v1 is Kubernetes-only. The design converged through the PoC on umbrella issue [#3348](https://github.com/opensandbox-group/OpenSandbox/issues/3348) and eleven adversarial review rounds of the reference implementation ([PR #3353](https://github.com/opensandbox-group/OpenSandbox/pull/3353), branch `mesh-compat-redirects`).

## Motivation

The egress documentation today requires excluding sandbox pods from mesh injection: "transparent mesh sidecars conflict by construction" (`docs/architecture/network/egress.md`), and the Credential Vault guide lists "no mesh sidecar in the same network namespace" as a prerequisite. That makes the Credential Vault and a service mesh an either/or: operators whose platform mandates mesh injection (mTLS pod identity, `REGISTRY_ONLY` egress governance, mesh telemetry) cannot use per-sandbox credential injection, and operators who need the vault must carve sandbox namespaces out of the mesh. Operators want both, in the same pod.

The PoC on [#3348](https://github.com/opensandbox-group/OpenSandbox/issues/3348) demonstrated that both are achievable with the relocated-redirect design, in two phases:

- **Phase 1 — external traffic under `REGISTRY_ONLY`.** With mesh compat enabled, an intercepted HTTPS request to an external host carried the vault-injected credential header at the destination, appeared in Envoy's telemetry as an outbound flow, and the same request to a host without a ServiceEntry was blocked by Istio's BlackHoleCluster — egress interception and mesh destination enforcement composing on one flow.
- **Phase 2 — in-mesh traffic under STRICT mTLS.** An intercepted request to an in-mesh service arrived with an `X-Forwarded-Client-Cert` header carrying the **sandbox pod's own SPIFFE identity**: per-sandbox workload identity is preserved end to end, instead of collapsing every sandbox behind a shared gateway identity as an external-gateway design would.

### Why composing the two layers is hard

The review rounds on [PR #3353](https://github.com/opensandbox-group/OpenSandbox/pull/3353) established three root causes that any design must answer, all verified in the PoC:

1. **Priority inversion at the nat hook.** istio-init installs its outbound capture with iptables-legacy, whose nat table is pinned at hook priority -100. The egress sidecar's rules are appended later via iptables-nft, but at the same stock priority the legacy table wins the destination-NAT decision; the egress DNS and MITM redirects never see workload traffic.
2. **Re-capture loops.** Envoy re-originates every upstream connection it proxies. If the egress 80/443 redirect captures those re-originated dials, they loop back into mitmproxy, which dials upstream again, which the mesh captures again — an infinite mitm↔Envoy loop that the PoC reproduced all the way to an OOM-kill of the pod.
3. **Post-rewrite blindness.** Istio's outbound REDIRECT rewrites every captured TCP connection to `127.0.0.1:15001` before the egress nft filter chain evaluates. Every destination-keyed rule in that chain — policy denies, default-deny, DoT/DoH drops, `dropEstablished` teardown drops — goes blind: the original destination no longer exists in the tuple.

### Goals

1. Let one sandbox pod run the egress sidecar and an Istio/Envoy sidecar together, opt-in and default-off, with no behavior change whatsoever for non-mesh deployments.
2. Keep credential injection (OSEP-0012 Credential Vault, OSEP-0023 credential-bound TLS interception) fully functional on mesh-injected pods.
3. Keep the egress policy verdict path — operator overlays, user rules, `defaultAction`, DNS-bound domain allows — enforced for every MITM-intercepted flow, fail closed.
4. Delegate destination authority for non-intercepted TCP to the mesh explicitly and documentedly (`REGISTRY_ONLY`/ServiceEntries), never silently.
5. Preserve per-sandbox pod identity (mesh mTLS/SPIFFE) and mesh telemetry.
6. Fail closed across the whole lifecycle: config load, sidecar startup, worker restarts, shutdown.

### Non-Goals

- Docker runtime support; v1 is Kubernetes-only (rejected at config load, see below).
- Composing mesh compat with `mode = "forward"` (OSEP-0030), `[egress.upstream_proxy]` chaining, or `[egress.scan_detection]` — all rejected at config load in v1 (see [Rejected combinations](#rejected-combinations-and-api-behavior)).
- Consuming Envoy telemetry as a scan-detection signal (explicitly future work; the rejection message says so).
- External enforcement of vault bindings at a mesh egress gateway — that is the separate, closed follow-up [PR #3354](https://github.com/opensandbox-group/OpenSandbox/pull/3354) ("change 2" of #3348); the Credential Vault still requires `mode = "dns+nft"` alongside a mesh sidecar until it lands.
- Mesh implementations other than Istio-compatible iptables-capture meshes; the knobs (`mesh_proxy_uid`, `mesh_outbound_port`) are generic but the tested target is Istio.
- Supporting sandbox images whose default `USER` is a reserved UID (see [Security model](#security-model-uid-trust)).

## Requirements

| ID | Requirement |
|---|---|
| R1 | `mesh_compat` is opt-in and default-off; with it off, every installed ruleset and injected env is byte-identical to today. |
| R2 | Under mesh compat the egress sidecar sees and enforces on original destinations **before** the mesh's rewrite (capture layer evaluates ahead of istio-init's -100 nat rules). |
| R3 | Envoy's re-originated upstream dials and mitmproxy's upstream legs are never re-captured into the egress redirects (no interception loop). |
| R4 | The egress redirects are **relocated**, not duplicated: with mesh compat on, the stock-position DNS and transparent-MITM redirect installs are skipped entirely. |
| R5 | Every MITM-intercepted flow receives a policy verdict from the single policy engine — operator overlays merged ahead of user rules, deny-before-allow, `defaultAction` fallback — and a verdict that cannot be obtained refuses the dial (fail closed). |
| R6 | A domain-rule allow at the MITM leg is bound to addresses the egress DNS proxy actually answered for that name, never to a spoofable SNI/Host or a fresh lookup. |
| R7 | Destination authority for TCP the egress sidecar does not itself intercept rests with the mesh, as an explicit documented semantic; the egress DNS layer still gates all name resolution. |
| R8 | DoT (853) stays dropped and DoH-443 blocking stays enforceable under mesh compat despite post-rewrite blindness. |
| R9 | Workload manifests cannot claim an interception-exempt UID: `runAsUser` equal to `mesh_proxy_uid` or the egress mitmproxy UID is rejected at create time, including BatchSandbox `shardPatches`. |
| R10 | Feature combinations the design cannot honor are rejected at config load (or answered 501 at the API), never silently degraded. |
| R11 | Sidecar restarts never open a fail-open window: a stale mesh redirect table fails closed and is replaced only by the worker's own install path. |
| R12 | Per-sandbox pod identity is preserved: in-mesh upstreams see the sandbox pod's own SPIFFE identity under STRICT mTLS (PoC phase 2). |

## Proposal

Mesh compat is two cooperating layers, both conditioned on the server-injected `OPENSANDBOX_EGRESS_MESH_COMPAT` env (admin config only; deliberately not in `ALLOWED_EGRESS_ENV_VARS`, so request env cannot set it).

**(A) Capture layer — get in front of the mesh.** The egress sidecar installs a dedicated nft table `inet opensandbox_mesh` with a single nat output chain at priority **-101**, which evaluates before istio-init's iptables-legacy nat table (pinned at -100). Under mesh compat this chain is the **only** redirect layer: the stock-position installs (`SetupRedirect`, `SetupTransparentHTTP`) are skipped entirely — relocation, not duplication. The chain carries, in order: the dport-53 mark exemptions (nameserver exempt list, scan control marks, and the DNS proxy's `SO_MARK` exemption **scoped to dport 53**) and the DNS :53 redirects first; then the blanket loopback returns; then the DoT 853 drops (when the nft enforcement mode is active); then the HTTP(S) redirect conditioned on `meta skuid != <mitm UID> && != <mesh proxy UID>`, so only the mitm's and Envoy's re-originated dials on those dports skip it. The resulting traffic chain is workload → egress redirect (DNS proxy / transparent MITM) → mesh sidecar → destination: egress enforces on original traffic first, and its upstream legs then flow through the mesh like any other workload traffic.

**(B) Delegation layer — hand the rewritten remainder to the mesh.** The mesh's own outbound REDIRECT rewrites **all** captured outbound TCP — workload dials and mitmproxy's upstream legs alike — to `127.0.0.1:<mesh_outbound_port>` before the egress `dns+nft` filter chain evaluates. The filter therefore accepts that rewritten tuple for **every UID**, plus every socket owned by `meta skuid <mesh_proxy_uid>` (the mesh control plane's xDS/CA dials and Envoy's re-originations, which Istio excludes from its own capture and which keep their real destinations). The authoritative semantic: **destination authority for non-intercepted TCP rests with the mesh** (`REGISTRY_ONLY` outbound policy and ServiceEntries), while the egress DNS layer still gates name resolution. For MITM-intercepted flows — where the nft policy rules have gone blind post-rewrite — the egress policy verdict is enforced in-proxy: a bundled mitmproxy addon asks the Go policy engine per upstream dial via an authenticated loopback `GET /policy/verdict`, which evaluates operator overlays (`deny.always`/`allow.always`/the reachable-ports floor), user rules, `defaultAction`, and binds domain allows to real DNS answers. DoH-443 blocking is likewise enforced at the mitm upstream dial by a second addon, and both addons' enforcement lines are relayed into the egress log through the mitmdump output forwarder via a recognized-prefix list.

### Notes/Constraints/Caveats

- Kubernetes runtime only in v1; only the Kubernetes providers inject the mesh-compat env, and any other `runtime.type` is rejected at config load rather than becoming a silent no-op.
- The DNS :53 redirects in the mesh chain are deliberately **not** UID-conditional: Envoy resolving through the egress DNS proxy is harmless (verified in the PoC), and a standalone `meta skuid <uid> return` ahead of the redirects would let a workload image running as the reserved UID bypass all interception.
- `mesh_compat` requires a redirect-based mode (`dns` or `dns+nft`); the Credential Vault additionally requires `dns+nft` alongside a mesh sidecar until [PR #3354](https://github.com/opensandbox-group/OpenSandbox/pull/3354)-class external enforcement lands.
- The reference implementation on `mesh-compat-redirects` (diff vs `main` ≈ 3.4k insertions over 44 files) is the normative source for mechanism details below.

### Risks and Mitigations

- **Misconfigured mesh = weak destination enforcement for non-intercepted TCP.** Delegation is only as strong as the mesh config; an `ALLOW_ANY` outbound policy passes non-intercepted TCP anywhere. Mitigation: the semantic is loud in docs and config descriptions (`REGISTRY_ONLY` + ServiceEntries named explicitly); DNS gating and the MITM verdict path remain egress-enforced regardless.
- **UID spoofing.** The skuid exemptions assume user code cannot become the mesh/mitm UIDs. Mitigation: server-side `runAsUser` screening (R9) plus the OSEP-0018 hardening floor (`no_new_privs` + capability drop) for the runtime `setuid(2)` residual; config load warns when no operator isolation config is pinned. Same inherited caveat class as Istio's own 1337 convention.
- **Verdict endpoint unavailability.** The MITM leg would lose its policy authority. Mitigation: the addon fails closed — unreachable endpoint (including before first success), non-200, or unparseable response all refuse the dial; failures are never cached.
- **Operator confusion over rejected combinations.** Mitigation: every rejection is a config-load error with a reason naming the mechanism (see [Rejected combinations](#rejected-combinations-and-api-behavior)); `dropEstablished` answers 501 with a reason instead of claiming a teardown that cannot happen.

## Design Details

### Configuration surface

| `[egress]` key | Type | Default | Injected env | Meaning |
|---|---|---|---|---|
| `mesh_compat` | bool | `false` | `OPENSANDBOX_EGRESS_MESH_COMPAT` | Enable coexistence with a mesh sidecar. Kubernetes-only. |
| `mesh_proxy_uid` | int (0..2^32-1) | `1337` | `OPENSANDBOX_EGRESS_MESH_PROXY_UID` | UID the mesh proxy runs as, exempted from the 80/443 redirect and accepted in the filter chain. `10042` (the egress image's fixed mitmproxy UID, `useradd -r -u 10042 mitmproxy`) is rejected at config load; `0` is valid and must not be skipped by truthiness checks. |
| `mesh_outbound_port` | int (1..65535) | `15001` | `OPENSANDBOX_EGRESS_MESH_OUTBOUND_PORT` | The mesh's outbound capture port (Istio's OUTPUT REDIRECT target); the filter accepts `127.0.0.1:<port>` for every UID. |

All three are admin config only; the env names are deliberately absent from `ALLOWED_EGRESS_ENV_VARS` so request env cannot set them. The egress binary parses them in `meshCompatFromEnv` (invalid `mesh_proxy_uid` is fatal at startup) and `parseNftOptions` maps them onto `nftables.Options.MeshOutboundPort`/`MeshProxyUID`.

### Capture layer: the -101 mesh redirect chain

`components/egress/pkg/iptables/meshcompat.go` renders one table, idempotently (delete-first with a missing-table retry):

```
add table inet opensandbox_mesh
add chain inet opensandbox_mesh output { type nat hook output priority -101; policy accept; }
# 1. nameserver exempt list: per-destination udp/tcp dport 53 return
# 2. scan control mark returns (constants.ScanControlMarks)
# 3. DNS proxy SO_MARK exemption, scoped to dport 53: meta mark <MarkHex> udp/tcp dport 53 return
# 4. udp dport 53 redirect to :15353 ; tcp dport 53 redirect to :15353     (NOT UID-conditional)
# 5. ip daddr 127.0.0.0/8 return ; ip6 daddr ::1 return                    (loopback, AFTER the DNS redirects)
# 6. tcp dport 853 drop ; udp dport 853 drop                               (only when BlockDoT, i.e. nft mode)
# 7. meta skuid != <mitm uid> meta skuid != <mesh proxy uid> tcp dport { 80, 443 } redirect to :<mitm port>
```

Order is load-bearing, and each position was forced by a review round: the mark exemptions are scoped to dport 53 because an unconditional mark return would let workload code that sets `SO_MARK` (e.g. under images granted `CAP_NET_ADMIN`) skip the 80/443 redirect; the loopback returns come **after** the dport-53 redirects so a pod-local DNS stub on `127.0.0.1:53` cannot answer hostname lookups outside the policy path, yet **before** the 80/443 redirect so egress-local loopback listeners are not re-captured; the DoT drops must live in this chain because it is the only point that still sees the original dport ahead of the mesh rewrite; and the UID exemptions sit **on the redirect rule itself** (mirroring the stock transparent rule) so nothing else about those UIDs' traffic is exempted. The chain is always rendered as native nft — the whole point is a priority the legacy nat table cannot occupy.

Relocation is enforced in the installers: with mesh compat on, `main.go` skips `SetupRedirect` and the mitm startup path installs `SetupMeshCompat` **instead of** `SetupTransparentHTTP`, inside the readiness-gated prepare step, so the health gate can never report 200 without the redirects (with transparent MITM disabled, the chain is installed before the health gate is marked ready, and a failure is fatal). Installing the stock rules as well would leave Envoy's 80/443 re-originations — exempted only in the mesh chain — to the stock -100 REDIRECT, looping them straight back into mitmproxy.

### Delegation layer: filter accepts and mesh destination authority

Under `mode = "dns+nft"` the filter ruleset (`pkg/nftables/manager.go buildRuleset`) renders, when `Options.MeshOutboundPort > 0`:

```
add rule inet opensandbox output ip daddr 127.0.0.1 tcp dport <mesh_outbound_port> accept   # every UID
add rule inet opensandbox output meta skuid <mesh_proxy_uid> accept                         # mesh control plane + re-originations
```

The all-UID accept is deliberate: the mesh rewrites **all** captured outbound TCP — workload dials included, not just mitmproxy's upstream legs — to `127.0.0.1:<mesh_outbound_port>`, so without it `dns+nft` default-deny drops every non-intercepted flow (and, with transparent MITM off, all workload TCP). The skuid accept is rendered unconditionally within the mesh-compat block — UID 0 is a valid mesh proxy owner and must not be skipped by a truthiness check — and covers the mesh proxy's own sockets, which Istio excludes from its capture: pilot-agent/Envoy xDS and CA dials and Envoy's re-originated upstream legs keep their real destinations and would otherwise hit the default drop. The authoritative semantic, stated in the `Options` field docs and the architecture docs: destination authority for TCP the egress sidecar does not itself intercept rests with the mesh (`REGISTRY_ONLY`/ServiceEntries); the egress DNS layer still gates name resolution; MITM-port flows are redirected into the egress sidecar before the mesh captures them and keep their verdict path.

### MITM-leg policy verdicts: GET /policy/verdict

Because the filter's mesh accepts pass rewritten tuples ahead of the policy deny/default-deny rules, a workload dial to a policy-denied destination on an intercepted port would otherwise complete through the MITM leg. The one point that still knows the original destination is mitmproxy's upstream dial, so the verdict is enforced there — by the engine, not by a second policy implementation:

- The bundled addon `mitmscripts/policy_verdict.py` is loaded whenever mesh compat is enabled. It keeps **no policy copy**: in its `server_connect` hook it gathers the dial identities (original IP and port; SNI; the HTTP Host recorded per client connection in `requestheaders`, capped at 4096 tracked clients) and asks `GET /policy/verdict?ip=<dst>&port=<p>&host=<name>` (host may repeat) with the `OPENSANDBOX-EGRESS-AUTH` token header. Identity semantics are strict: IP-literal rules match **only** the actual original destination IP of the dial, and client-supplied SNI/Host values are evaluated **exclusively** against domain rules (under the DNS-answer binding below) — an IP literal appearing in SNI or Host is never treated as an address identity (it is neither a bindable name nor the destination, so it is dropped from the query), because otherwise `allow 192.0.2.10` would authorize a dial whose real destination is 203.0.113.20 merely because the client sent SNI `192.0.2.10`. Deny sets `server.error`, refusing the dial. Successful verdicts are memoized per dial tuple for at most 5 s (cache capped at 1024 entries) — the bounded window a verdict may lag a policy change — but the memo may only be served while the policy engine remains live: any verdict-endpoint failure invalidates every memoized entry and the addon fails closed for **all** new dials, including same-tuple hits, until a request succeeds again; cache reuse never substitutes for engine liveness, and failures are never cached. No verdict — endpoint unreachable (including before its first success), non-200, oversized or unparseable body, unknown action — refuses the dial (fail closed), with a 3 s per-request budget against a loopback peer.
- The endpoint (`policy_verdict_endpoint.go`) is loopback-only on top of the usual token auth (verdicts would leak policy contents), GET-only, and validates port range, IP syntax, and that a `host` is a DNS name, not an IP literal (client-supplied names carry no address identity; the only value matched against IP rules is the actual original destination in `ip`). `dialVerdict` evaluates the engine's **current effective policy** — the operator always-overlay (`deny.always` wins over any allow, `allow.always`, the `reachable.ports.cap` floor rendered as a deny) merged ahead of the user policy exactly as `MergeAlwaysOverlay` does — with the nft chain's precedence: any matching deny on any identity refuses (every deny bucket renders before every allow bucket, implemented by `pkg/policy/evaluate_dial.go` `AddrPortRuleAction`/`DomainRuleAction`), an IP/port-rule allow passes, a domain-rule allow passes only under the DNS binding below, and an unmatched dial falls to `defaultAction`. Runtime `POST`/`PATCH` updates and overlay reloads therefore apply to MITM legs the moment the engine commits them. Read consistency matches `handleGet`: the server's apply mutex is deliberately not taken, so a dial verdict never queues behind a 30 s nftables apply.

### Binding domain allows to real DNS answers

A domain-rule allow for a dial with a known address is bound to the DNS proxy's actual answers — never a fresh (spoofable, or round-robin-skewed) lookup — so a dial to an arbitrary IP wearing an allowed SNI/Host stays denied:

- Under `dns+nft`, the binding source is `nftables.Manager.DomainLeaseActive`: the same DNS-learned lease bookkeeping that feeds the dynamic nft allow sets, including the TCP-activity grace the connection refresher credits.
- Under `mode = "dns"` (no nft manager), the policy server enables the DNS proxy's own `recentAnswers` bookkeeping: a bounded in-process record of the A/AAAA addresses the proxy really answered per domain (policy-evaluated queries only; infra answers never feed sandbox allows), with per-address `ClampTTL` expiry, capped at 128 domains × 64 addresses with fail-closed eviction (a dropped record can only turn an allow into a deny).
- With neither source available such verdicts fail closed; hostname dials and default-allow policies need no binding (the DNS proxy evaluates the same policy on resolution, and a default-allow chain passes unmatched destinations anyway).

### DoT and DoH-443 under mesh compat

Post-rewrite, the stock nft dport-853 drops and DoH-443 blocklist drops can never match an original destination. DoT is handled in the capture layer: the -101 chain renders the tcp/udp 853 drops itself (853 is not a MITM-intercepted dport, so no addon could cover it); they render only alongside the nft enforcement mode, which preserves parity — plain `mode = "dns"` has never blocked DoT, with or without a mesh. DoH-443 on intercepted flows is handled at the mitm upstream dial: when `OPENSANDBOX_EGRESS_BLOCK_DOH_443` and mesh compat are both enabled, the bundled `mitmscripts/doh_block.py` addon is loaded and enforces the shared `OPENSANDBOX_EGRESS_DOH_BLOCKLIST` (comma-separated IPs/CIDRs, parity with the Go-side `parseDoHBlocklist`; the switch enabled without a blocklist is strict and refuses every upstream 443 dial). Non-intercepted 443 deliberately stays with the mesh's destination authority like any other mesh-delegated TCP — which is exactly why `OPENSANDBOX_EGRESS_BLOCK_DOH_443 = true` under mesh compat with transparent MITM **disabled** is rejected at config load: with no 443 interception there is no addon to enforce the blocklist and non-intercepted 443 is mesh authority, so the switch would be a silent no-op (see [Rejected combinations](#rejected-combinations-and-api-behavior)).

### Addon output relay

The mitmdump output forwarder (`pkg/mitmproxy/launch.go forwardMitmdumpOutput`) normally discards mitmproxy's high-volume flow logs. Mesh-compat addon enforcement lines — verdict denials and endpoint-failure/fail-closed states (`mesh-compat policy verdict:`), refused DoH dials (`mesh-compat DoH-443 block:`) — are recognized by a fixed prefix list (`addonLogPrefixes`) after timestamp stripping and forwarded into the egress logger at warn, so operators see enforcement without drowning in flow noise. The verdict addon logs an endpoint failure once until recovery.

### Security model: UID trust

The exemptions (`skuid != mesh_proxy_uid`/`!= 10042` on the redirect; `skuid <mesh_proxy_uid> accept` in the filter) assume user code cannot assume the mesh or mitm UIDs. Three mechanisms back that assumption:

1. **Config-load identity separation**: `mesh_proxy_uid = 10042` is rejected — a collision would make "mitm socket" and "mesh proxy socket" indistinguishable to every interception exemption. UID 0 remains a valid mesh proxy UID.
2. **Manifest screening**: the server rejects pod templates whose pod-, container-, or initContainer-level `securityContext.runAsUser` equals `mesh_proxy_uid` or `10042` (the egress sidecar container itself is skipped), on both the AgentSandbox and BatchSandbox providers. Because `spec.shardPatches` are strategic-merge-patched per pod index **after** that validation, BatchSandbox additionally rejects any shard patch containing a `runAsUser` key anywhere — rather than re-implementing strategic-merge semantics server-side, the base template remains the single place the UID validation has to hold.
3. **Runtime residual**: manifest screening cannot stop user code calling `setuid(2)` into a reserved UID (workloads retain `SETUID` by default). This is the inherited Istio-1337-class caveat, and closing it is the job of the OSEP-0018 hardening floor (`[hardening]` in the operator isolation TOML: `no_new_privs` + capability drop removes the setuid path for user code). The server can only carry the TOML's path, so it **warns** — not rejects — at config load when `mesh_compat` is on and no `runtime.execd_isolation_config` is pinned at all. A residual within the residual: an image whose default `USER` is a reserved UID cannot be detected server-side and is unsupported.

### Fail-closed lifecycle

Startup is fenced by an egress bootstrap init container that the server **newly builds for mesh-compat sandboxes** (today such an init step exists only under `mode = "forward"`, which mesh compat rejects — this is new provider surface, carrying the same `NET_ADMIN`-only capability set): **before any workload container starts**, it pre-installs the `-101` capture chain's static skeleton — the DNS/80/443 redirects toward the worker's fixed listener ports and the DoT drops — so there is no window in which the mesh's -100 capture sees workload dials while the egress chain is absent; the worker's own install path then replaces/reconciles that skeleton rather than installing from nothing, and until the worker's listeners are up the pre-installed redirects yield connection-refused (fail closed, never mesh-first).

The egress supervisor's pre-start `cleanup.sh` sweeps stale DNS/MITM redirect tables after a worker crash — but deliberately does **not** sweep `inet opensandbox_mesh`. The filter chain's mesh-outbound accept persists across a worker restart; deleting the mesh redirect table in that state would open a fail-**open** window in which every Istio-rewritten dial bypasses egress interception entirely until the new worker is up. A stale mesh table pointing at dead listeners merely yields connection-refused — fail-closed, which is preferable — and the worker's own install path (`setupMeshCompatNft`) replaces the table atomically (delete+create, with a missing-table retry). An earlier revision of the reference branch did sweep the table pre-start; the review rounds identified the fail-open window and the sweep was reverted (the regression test now asserts the cleanup script never touches `opensandbox_mesh`). On graceful shutdown under mesh compat, the capture chain and the filter rules are **retained**, not removed: kubelet may terminate the egress sidecar before the workload containers, so tearing rules down while the pod may still run workload traffic would hand that window to the mesh fail-open; rule teardown is left to pod/netns destruction, consistent with the fail-closed stale-table stance above, and the stock-position redirect removals never run because those rules were never installed.

### Rejected combinations and API behavior

All rejections happen at server config load with reasons naming the mechanism:

| Combination | Why rejected in v1 |
|---|---|
| `mode = "forward"` (OSEP-0030) | The forward sidecar dispatches before the mesh-compat env is read and installs no redirect layer to relocate; the flag would be a silent no-op. |
| `[egress.upstream_proxy]` | The chained CONNECT path (mitmproxy → mesh capture → Envoy re-origination toward the proxy) crosses the mitmproxy-scoped proxy-endpoint rules in ways the design has not validated; rather than ship an untested interaction on a credential-bearing path, v1 rejects the combination. |
| `[egress.scan_detection]` `detect`/`quarantine` | Mesh-delegated flows never traverse the nft drop rules whose NFLOG sampling feeds the detector; it would be silently blind. Envoy-side telemetry integration is future work. |
| `runtime.type != "kubernetes"` | Only the Kubernetes providers inject the mesh-compat env; anywhere else the flag would be silently ignored. |
| `mesh_proxy_uid = 10042` | Collides with the egress image's fixed mitmproxy UID (see [Security model](#security-model-uid-trust)). |
| `OPENSANDBOX_EGRESS_BLOCK_DOH_443 = true` with transparent MITM disabled | Non-intercepted 443 is mesh destination authority and no mitm addon exists to enforce the blocklist; the switch would be a silent no-op. |

At the policy API, `?dropEstablished=true` on `PATCH`/`DELETE /policy` answers **501** under mesh compat: the teardown drops are keyed on original destinations, but the unconditional mesh accepts sit ahead of them and every mesh-rewritten flow has already lost that destination — answering 200 would claim a teardown that cannot happen.

### Pod annotations and mesh configuration

Mesh-injected sandbox pods must carry `traffic.sidecar.istio.io/excludeInboundPorts: "18080"` — and **only** that — so kubelet probes and server-side calls reach the egress policy API past inbound mesh capture. `traffic.sidecar.istio.io/excludeOutboundPorts` must **not** be set: a dport-scoped outbound exclusion bypasses the mesh for *any* destination on those ports, opening a hole to arbitrary external hosts under a `REGISTRY_ONLY` outbound policy (workload dials to egress-local services target `127.0.0.1`, which Istio's OUTPUT chain already skips, so no outbound exclusion is needed). Setting `holdApplicationUntilProxyStarts` (or the equivalent injection annotation) is recommended so the mesh proxy is routable before workload code runs. The recommended mesh posture for the delegation semantic is `outboundTrafficPolicy.mode: REGISTRY_ONLY` with explicit ServiceEntries. Inbound reachability of the sandbox's execd API (server exec/endpoint calls, ingress `/proxy`) is orthogonal to this proposal but must be settled per deployment: either keep inbound peer auth PERMISSIVE for sandbox pods, mesh-inject the OpenSandbox server/ingress and authorize their identities, or extend the inbound exclusion to the execd port — the e2e job pins one of these so the suite is reproducible.

## Test Plan

Unit and integration suites, all present on the reference branch `mesh-compat-redirects`:

- **Capture chain** — `components/egress/pkg/iptables/meshcompat_test.go`: full script rendering with/without MITM (rule order: mark exemptions and DNS redirects before loopback returns before the 80/443 redirect), dual-UID skuid conditions on the redirect rule, DoT drop placement under `BlockDoT`, `SetupMeshCompat` skipping the stock installs, and the missing-table delete retry.
- **Delegation accepts** — `components/egress/pkg/nftables/manager_test.go`: the all-UID `127.0.0.1:<mesh_outbound_port>` accept, the `skuid <mesh_proxy_uid>` accept including **UID 0**, both absent without mesh compat, ordering against the MITM exemption and port-floor rules, and `DomainLeaseActive` binding to granted leases only; `components/egress/revision_nft_options_test.go`: `parseNftOptions` follows the mesh-compat env independently of transparent MITM.
- **Verdict endpoint** — `components/egress/policy_verdict_endpoint_test.go`: auth and loopback-only gating, method/param validation (IP-literal `host` rejected), `defaultAction`, deny-wins-over-allow, port-scoped rules, overlay precedence (`deny.always` over user allow and over `allow.always`, the ports floor denying an otherwise-allowed destination), domain-allow lease binding and fail-closed behavior without a lease source, hostname/default-allow needing no binding, runtime policy-update tracking, and the `startPolicyServer` wiring that binds dns-mode verdicts to proxy answers and `dns+nft` verdicts to nft leases; `components/egress/pkg/policy/evaluate_dial_test.go` for the rule-evaluation primitives; `components/egress/pkg/dnsproxy/recent_answers_test.go` for TTL expiry and boundedness of the dns-mode answer cache.
- **Addons** — `components/egress/tests/test_policy_verdict.py`: inert without mesh compat, deny refuses the dial with reason, dial identities on the request (IP+port, SNI, recorded Host, IP-literal SNI as address only), token header, ≤5 s memoization with deny caching, failure non-caching, and full memo invalidation on any endpoint failure (same-tuple hits fail closed until a successful re-contact), fail-closed on unreachable/non-200/unparseable/unknown-action, and the relay log prefix with once-until-recovery failure logging; `components/egress/pkg/mitmproxy/launch_test.go`: addon `-s` loading exactly under its switches and the output forwarder relaying recognized prefixes at warn.
- **Lifecycle and API** — `components/egress/cleanup_script_test.go`: the pre-start sweep never touches `opensandbox_mesh`; `components/egress/policy_server_drop_established_test.go`: 501 for `dropEstablished` under mesh compat.
- **Server config and providers** — `server/tests/test_config.py`: Docker-runtime rejection and the `mesh_proxy_uid = 10042` rejection; `server/tests/test_egress_forward_mode.py`: forward-mode, scan-detection, and upstream-proxy rejections; `server/tests/k8s/test_egress_helper.py`: env injection on/off, `runAsUser` screening at pod/container/initContainer scope (egress sidecar skipped, custom UIDs honored), and `shardPatches` rejection of any `runAsUser` key.
- **E2E (new CI job)** — an Istio-on-Kind workflow job exercising the PoC phases from [#3348](https://github.com/opensandbox-group/OpenSandbox/issues/3348): phase 1 (external HTTPS under `REGISTRY_ONLY`: injected credential header observed, Envoy telemetry records the flow, no-ServiceEntry host blackholed) and phase 2 (in-mesh STRICT mTLS: XFCC carries the sandbox pod's own SPIFFE identity); default-deny policy verdicts refusing MITM legs; DoT/DoH blocking; Istio's reserved port family (15000–15099: admin, health 15021, metrics 15090) unbroken by the egress chain; lifecycle restarts of the egress worker verifying the fail-closed stale-table window and its replacement; a startup-race case asserting the init-container-installed skeleton already captures the pod's very first workload dials (no mesh-first window before the worker is up); and a SIGTERM-ordering case asserting that terminating the egress sidecar ahead of the workload leaves the capture chain and filter rules intact until pod teardown.

## Drawbacks

- Destination enforcement for non-intercepted TCP depends on correct mesh configuration (`REGISTRY_ONLY`, ServiceEntries); OpenSandbox delegates rather than enforces there, and an operator who misses that shifts a security boundary without noticing — mitigated by documentation and by DNS gating plus MITM verdicts remaining egress-owned, but real.
- More moving parts on the MITM path: a per-dial verdict HTTP round trip (memoized ≤5 s), two mitmproxy addons, and an output-relay prefix contract between Go and Python.
- Kubernetes-only, and several feature combinations (forward mode, upstream proxy chaining, scan detection, `dropEstablished`) are rejected in v1 rather than composed.
- The UID trust model inherits Istio's 1337-class caveat; it is honestly documented and floor-mitigated, but it is an assumption, not a proof.

## Alternatives

Each alternative below was actually tried or seriously worked through during the PoC ([#3348](https://github.com/opensandbox-group/OpenSandbox/issues/3348)) and the eleven review rounds of [PR #3353](https://github.com/opensandbox-group/OpenSandbox/pull/3353); the outcomes are empirical, not speculative.

- **Duplicate the redirects: keep the stock chains and add the early chain.** The mesh-proxy UID exemption only existed in the early chain, so Envoy's re-originated 80/443 dials fell through to the stock -100 REDIRECT and looped back into mitmproxy — the infinite mitm↔Envoy loop, reproduced to an OOM-kill. Outcome: **relocation** — under mesh compat the stock installs are skipped entirely and the -101 chain is the only redirect layer (R4).
- **Enforce MITM-leg policy inside the addon: local policy copy, own DNS resolution, or polling the policy API.** A second policy engine drifts from the first (overlay merge, deny precedence, port floors); resolving names addon-side is spoofable by a `NET_RAW` workload and skewed by round-robin DNS, so the addon's answer need not match what the DNS proxy actually handed the workload; polling introduces staleness windows. Outcome: the **single-source verdict endpoint** — the addon keeps no policy, the engine evaluates its own current state per dial, and domain allows bind to the proxy's real lease/answer records.
- **Sweep the stale mesh table in the pre-start cleanup script** (an earlier revision of the branch did). With the filter's mesh accepts persisting across the restart, the sweep created a fail-**open** window until the new worker installed its chain. Outcome: reverted to the **fail-closed stale table** — connection-refused until the worker's install path replaces it atomically (R11).
- **Scope the mesh-outbound accept by UID** (accept `127.0.0.1:<port>` only for selected UIDs, or only accept the mesh UID's rewritten tuples). The mesh rewrites *workload* dials too, so UID-scoping the tuple accept dropped ordinary workload traffic; and without the broad `skuid` accept the mesh control plane's xDS/CA dials and Envoy's re-originations (excluded from Istio's capture, real destinations intact) hit default-deny and broke the mesh. Outcome: the **all-UID tuple accept plus the full `skuid <mesh_proxy_uid>` accept**, with the UID identity protected by the trust model instead of the ruleset.
- **Annotate `excludeOutboundPorts` to keep egress-bound ports out of the mesh.** A dport-scoped outbound exclusion bypasses the mesh for *any* destination on those ports — an arbitrary-host hole under `REGISTRY_ONLY`. Outcome: **inbound-only** exclusion (`excludeInboundPorts: "18080"`), with loopback-destined dials already skipped by Istio's OUTPUT chain.
- **Keep the status quo** (exclude sandbox pods from mesh injection, or move credential handling outside the pod). Forfeits either the vault or per-sandbox mesh identity — exactly the either/or this proposal removes; an external-gateway variant also collapses sandbox identity into a shared gateway identity (contrast PoC phase 2).

## Infrastructure Needed

- One new CI job: Istio on Kind for the e2e matrix above (an extension of the existing egress test workflow; Istio control plane + sidecar injection in the Kind cluster). No new repositories, services, or third-party dependencies — the two addons ship inside the existing egress image's `mitmscripts/` COPY.

## Upgrade & Migration Strategy

- **No migration for existing deployments.** `mesh_compat` defaults to off; with it off the injected env, installed rulesets, mitmdump arguments, and API behavior are unchanged.
- **Enabling on an existing cluster** is a config + manifest change: set `[egress] mesh_compat = true` (and `mesh_proxy_uid`/`mesh_outbound_port` if the mesh deviates from Istio's conventions), annotate sandbox pods with `traffic.sidecar.istio.io/excludeInboundPorts: "18080"`, enable mesh injection with `REGISTRY_ONLY` + ServiceEntries, and pin an operator isolation TOML with `[hardening]` enabled (config load warns otherwise). Disabling is the reverse; no persistent state outlives the pod.
- **Graduation.** The reference branch `mesh-compat-redirects` ([PR #3353](https://github.com/opensandbox-group/OpenSandbox/pull/3353), closed pending this OSEP) is to be re-submitted after consensus as a two-PR stack: first the capture layer (the -101 chain, relocation, lifecycle), then the delegation layer (filter accepts, verdict endpoint + addons, server config/validation). The vault external-enforcement follow-up ([PR #3354](https://github.com/opensandbox-group/OpenSandbox/pull/3354), closed) remains a separate proposal and is not part of this graduation.
