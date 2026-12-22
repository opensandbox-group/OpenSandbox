---
title: Classic Egress Domain and Wildcard TCP Port Rules
authors:
  - "@cwj2001"
creation-date: 2026-12-16
last-updated: 2026-12-22
status: draft
---

# OSEP-0040: Classic Egress Domain and Wildcard TCP Port Rules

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

Allow direct Classic `dns+nft` egress policies to restrict exact and leftmost-wildcard domain `allow` rules to specific TCP destination ports (for example, `db.internal` on `[5432]` or `*.example.com` on `[443]`). DNS answers populate timed IPv4/IPv6 `(IP, port)` `nftables` concat sets (`dyn_allow_tcp_v4/v6`) rather than whole-address allow sets (`dyn_allow_v4/v6`). Policies without scoped domain rules, IP/CIDR port rules ([#2212][pr-2212]), Fast Sandbox, and all non-direct egress modes keep their current enforcement behavior.

## Motivation

Today [`normalizePolicy`][policy-parse] (called by `ParsePolicy`), the [server schema][server-schema], and the [Python SDK model][python-model] reject any rule combining a domain target with non-empty `ports`. A portless domain `allow` grants address-wide access on the resolved IP, subject only to packet-level denies (DoT/DoH blocks, platform port caps, and explicit IP/CIDR denies).

- A user running Classic `dns+nft` allowed `httpbin.org` for HTTPS (`443`) and observed HTTP (`80`) reachable on the same host ([#2301][issue-2301]).
- Managed and private-cloud databases keep a fixed hostname and TCP port across IP failover, or expose distinct instances behind one proxy hostname on different ports. An IP/CIDR rule goes stale on failover; a port-only rule opens that port to unrelated hosts.
- This proposal supersedes the earlier closed tracking issue ([#3123][issue-3123]).

### Goals

- Support TCP `ports` on exact FQDN and leftmost-wildcard domain `allow` rules (including single-label internal suffixes such as `*.internal`) in direct Classic `dns+nft` sidecars (Docker bridge and non-pooled Kubernetes) under `defaultAction: "deny"`.
- Preserve declaration-order DNS precedence across portless and scoped rules, static IP/CIDR `deny` precedence (blocking DNS rebinding), and uninterrupted established TCP flows when dynamic set elements expire.
- Keep `ParsePolicy` and `MergeRules` closed to scoped domain rules for non-eligible runtimes and modes, and sequence Python SDK / CLI read compatibility ahead of server-side activation.

### Non-Goals

- Scoped domain `deny` rules and `defaultAction: "allow"` policies containing scoped domain rules.
- Fast Sandbox enforcement (rejected fail-closed before enqueueing policy batches; per-subject scoped sets belong to a separate proposal).
- Credential Vault bindings authorized solely by a scoped domain rule (Vault requires transparent MITM and portless host-selector coverage).
- Non-direct Classic profiles and unsupported runtimes: `[egress.upstream_proxy]`, transparent MITM (`credentialProxy.enabled` or `OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT`), `forward` mode, scan quarantine (`[egress.scan_detection] mode = "quarantine"`), `experimental` revision runtime, gVisor, and pooled Kubernetes.
- Combining `?dropEstablished=true` teardown with scoped domain rules or active scoped runtime state.
- Reintroducing public runtime full-policy replacement (`PUT`), which [#4004][pr-4004] intentionally removed to keep create-time `defaultAction` immutable.
- UDP/QUIC (HTTP/3) port scoping, L7 hostname authentication, and mandatory v1 CTNETLINK active TCP lease renewal.

## Requirements

- **Fail-closed admission:** Every supported policy-writing path rejects scoped domain rules unless `action == "allow"` and effective `defaultAction == "deny"`, returning HTTP `400` before persistence or resource provisioning (and failing closed on startup `env`/file load).
- **Backward compatibility:** Server `[egress].mode` keeps its `"dns"` default and `disable_ipv6` keeps its `true` default; supporting AAAA concat sets does not enable IPv6 by default. Non-quarantine `[egress.scan_detection] mode = "detect"` remains eligible. Policies without scoped domain rules keep unchanged enforcement.
- **Bounded kernel and memory state:** Dynamic scoped tuple admissions enforce hard foreground-admission and refresh-chunk (`1,024`) and global deduplicated kernel cardinality (`4,096`) caps (dirty-set atomic repair restores up to `4,096` confirmed tuples) while tracking per-source lease deadlines independently on shared IPs.
- **Deterministic startup and failure signaling:** Classic `egress` resolves its effective mode before loading initial policy, installs static `nft` rules and DNS callbacks before serving scoped DNS answers, repairs dirty scoped sets atomically, and signals unconfirmed static state or failed file rollbacks via `/healthz` `503`.

## Proposal

```json
{
  "defaultAction": "deny",
  "egress": [
    {"action": "allow", "target": "api.example.com", "ports": [8443]},
    {"action": "allow", "target": "*.example.com", "ports": [443]}
  ]
}
```

With these rules, resolving `api.example.com` installs timed `(IP, 443)` and `(IP, 8443)` elements in `dyn_allow_tcp_v4/v6`, permitting new TCP connections on ports `443` and `8443` and denying port `80`. Deleting `api.example.com` while keeping `*.example.com` retains TCP `443` for the remaining wildcard lease and revokes new TCP `8443` connections; established flows are not terminated.

```text
DNS query -> dnsproxy checks existing Policy.Evaluate(name)
               |
               +-> proposed Policy.DomainPermissions(name)
                     |-- Unrestricted -> dyn_allow_v4 / dyn_allow_v6 (whole IP)
                     +-- Scoped ports -> dyn_allow_tcp_v4 / dyn_allow_tcp_v6 (IP . tcp dport)
               |
               +-> nftables commits timed elements BEFORE returning DNS answer
```

`pkg/firewall/nftables` adds timed concat sets `dyn_allow_tcp_v4` (`ipv4_addr . inet_service`) and `dyn_allow_tcp_v6` (`ipv6_addr . inet_service`), gated behind `nftables.Options.AllowDomainPorts` (default `false`), enabled only for eligible direct Classic sidecars. Accept rules sit alongside `dyn_allow_v4/v6` after `ct state established,related accept`, `pre_inbound_v4/v6`, explicit static/port denies, DoT/DoH blocks, and the platform port floor.

### Notes/Constraints/Caveats

- **Shared-IP L4 boundary:** Enforcement matches `(IP, TCP dport)` in `nftables`, not TLS SNI or HTTP `Host`. Static `deny_v4`/`deny_v6` rules still run ahead of `dyn_allow_tcp_v4/v6`, so DNS rebinding cannot open blocked private or operator-denied CIDRs. On shared IPs (CDNs, multi-tenant proxies, or multiple hostnames on one VIP), a port stays open while any authorized source holds a live lease for `(IP, port)`, and an unrestricted allow on the same IP grants address-wide access subject to packet-level denies. Domain-port rules do not provide L7 hostname authentication.
- **DNS caching vs. lease lifetime:** DNS replies retain upstream TTLs. A client-cached address can outlive its `[60s, 360s]` `nftables` lease; new connections then fail until a fresh DNS lookup or background refresh restores the lease. Existing established TCP flows remain open via `ct state established,related accept`.
- **DNS first-match vs. static `nftables` deny-wins:** Domain evaluation follows declaration-order first-match-wins (matching existing `Evaluate`), unlike static IP/CIDR `nftables` buckets where denies always beat fresh-connection allows. A portless domain `deny` placed after a scoped `allow` terminates further port accumulation without revoking earlier scoped grants; this preserves hierarchical exceptions (`allow api.example.com [443]` ahead of `deny *.example.com`) and `PATCH` prepend workflows (patching a scoped allow onto a policy with an existing `deny`), while operator `deny.always` remains prepended at index 0.
- **Startup boundary:** Classic `egress` must be updated to install static `nft` rules and DNS callbacks before serving scoped DNS resolutions within the existing sidecar process, without introducing a new Kubernetes init-container packet fence.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Unconfirmed or dirty kernel state after failed `nft` commit | Separate dirty scoped-set repair (single atomic `nft` flush-and-restore before any incremental scoped write and at refresh tick start) from unconfirmed static state (blocks dynamic admissions and sets `/healthz` `503` until a confirmed static apply succeeds or the sandbox is replaced). |
| Shared-IP co-tenancy and DNS rebinding | Keep static `deny_v4`/`deny_v6` and `reachable.ports.cap` ahead of dynamic sets; track lease expiry independently per source domain; document L4 `(IP, port)` scope explicitly in user docs. |
| Kernel set bloat or tuple-expansion amplification | Enforce hard `256` ports/rule, `1,024` foreground tuples/update, and `4,096` deduplicated kernel tuples caps; chunk background refreshes in `<= 1,024` tuples per family after preflighting `4,096`. |
| Older Python SDK / CLI rejecting scoped policies on `GET` | Release Python SDK `GET` reader compatibility and bump CLI minimum SDK version before enabling server-side writes (Rollout Step 1). |
| Escaped DNS wire labels spoofing wildcard boundaries | When scoped rules are active, reject raw wire labels containing `\` before normalization (`NXDOMAIN`, never forwarded upstream, empty `DomainPermissions`). |

## Design Details

### Domain Syntax, `ports` Contract, and Validation Paths

- **Defaults and domain syntax:** Omitting `defaultAction` defaults to `"deny"`. Scoped domain targets layer stricter validation on top of `canonicalizeDomainTarget`: case-insensitive ASCII LDH labels (`[a-zA-Z0-9-]`, 1–63 bytes each, no underscores or leading/trailing hyphens; a single trailing root dot is stripped before length checks), rejecting malformed `xn--` Punycode labels, raw non-ASCII names, IP literals, single-label exact names, and all-numeric top-level labels. Valid scoped patterns are dotted FQDNs of at least two labels (`<= 253` bytes, e.g., `api.example.com`, `db.internal`, valid Punycode A-labels) and leftmost wildcards over one or more labels (`*.` plus a 1–251 byte base, e.g., `*.example.com`, `*.internal`; matches one or more labels to the left of the suffix and never the apex). Classic scoped validation remains independent of `pkg/policy/hostselector` (which rejects `*.internal`).
- **Conditional `\` wire-label rejection:** `miekg/dns` unpacks literal `.` or `\` bytes inside a wire label as `\`-escaped text (e.g., `x\.api.example.com.`), which naive dot-splitting could misclassify under wildcard rules. Gating the fail-closed `NXDOMAIN` check on scoped rules being active avoids regressions on portless policies (and matches older sidecars that lack scoped support) while closing label-boundary spoofing whenever scoped rules are active.
- **`ports` field contract:** Omit `ports` for a portless rule. A non-empty list must contain 1–256 distinct integers in `1..65535` (preserving existing Python/Go wire integer decoding). Reject an explicit empty list (`ports: []`) with HTTP `400` at both server and sidecar ingress before `cloneRule`, merging, or re-serialization (since `cloneRule` and `json:"ports,omitempty"` would otherwise silently turn `ports: []` into a portless rule); this tightens validation for direct Classic sidecar API callers, who should omit `ports` for an unrestricted rule. Both OpenAPI specs keep `ports` as a non-nullable array on the wire; server and sidecar decoders continue to tolerate `ports: null` with a target as portless for legacy callers. Existing persisted files or env configs containing legacy portless rules remain readable; `ports` is never silently stripped.
- **Uniform rejection across every policy-writing path:** Every supported policy-writing path rejects scoped domain rules unless `action == "allow"` and effective `defaultAction == "deny"`, returning HTTP `400` before persistence or provisioning: lifecycle `POST /sandboxes` (standard image, `snapshotId` restore, and `templateId` Fast Sandbox create; `POST /templates` carries no `networkPolicy`), lifecycle `PATCH /sandboxes/{sandboxId}/networkpolicy`, public sidecar `PATCH /policy`, and retained internal Classic sidecar `POST`/`PUT /policy` handlers (`internal/sidecar/policy_server.go`). Startup `OPENSANDBOX_EGRESS_RULES` env validation aborts fail-closed, and invalid persisted policy files degrade to default-deny. Existing unavailable/mode-specific responses remain unchanged (removed lifecycle `PUT` keeps `405`, lifecycle forward mode keeps `400`, direct forward `/policy` keeps `409`).

### Rule Evaluation and Compiled Index Semantics

DNS lookup admission (`NetworkPolicy.Evaluate`, existing) and per-destination-port grant computation (`NetworkPolicy.DomainPermissions`, proposed) evaluate domain rules in declaration order, with operator domain overlays (`deny.always`, `allow.always`) ahead of user rules. Both check raw `\` wire escapes first (when scoped rules are active) and then normalize queries with the shared `NormalizeDomainQuery` helper (UTS #46 IDNA folding + trailing-dot stripping) so mixed Unicode/Punycode policies agree.

To preserve exact declaration-order precedence matching `compiledDomainIndex`:

- **Portless rules:** The index retains only the **first** portless declaration per normalized exact pattern and per wildcard suffix; `match` selects the **lowest declaration index** across exact and all matching wildcard suffix lengths (neither exact-first nor longest-suffix).
- **Scoped `allow` rules:** The index retains **all** scoped `allow` declarations per normalized exact pattern and per wildcard suffix in ascending declaration order (so distinct port scopes on the same pattern coexist and union).
- **Accumulation boundary:** `DomainPermissions` unions ports from all matching scoped `allow` rules whose declaration index is strictly less than the lowest-index matching portless rule. If that portless rule is `allow`, the result is `Unrestricted`; if `deny`, accumulation stops and returns any ports collected so far (or `Denied` if none). If no portless rule matches, `defaultAction: "allow"` yields `Unrestricted` and `defaultAction: "deny"` returns any collected ports (or `Denied` if none). Platform port caps (`reachable.ports.cap`) compile to targetless L4 `nftables` denies and block capped ports regardless of domain grants.

| Ordered domain rules (query `api.example.com`, `defaultAction: "deny"`) | DNS lookup (`Evaluate`) | Effective grant (`DomainPermissions`) |
|---|---|---|
| `[0] allow api.example.com [443]`, `[1] allow api.example.com [8443]` | Allow | TCP `443`, `8443` |
| `[0] allow api.example.com [443]`, `[1] deny *.example.com` (portless), `[2] allow *.com [8443]` | Allow | TCP `443` only (portless `deny` stops later accumulation) |
| `[0] deny *.example.com` (portless), `[1] allow other.test`, `[2] allow api.example.com [443]` | Deny (`NXDOMAIN`) | Denied (`*.example.com` at index 0 beats exact at index 2) |
| `[0] allow *.example.com [443]`, `[1] allow other.test`, `[2] deny api.example.com` (portless) | Allow | TCP `443` only (index 0 precedes index 2) |
| `[0] allow *.example.com` (portless), `[1] deny api.example.com` (portless), `[2] allow api.example.com [443]` | Allow | Unrestricted (lowest portless match at index 0 wins) |
| `[0] deny api.example.com` (portless), `[1] allow api.example.com` (portless) | Deny (`NXDOMAIN`) | Denied (duplicate portless pattern: first wins) |
| `[0] deny *.com` (portless), `[1] allow *.example.com [443]` | Deny (`NXDOMAIN`) | Denied (broad wildcard at index 0 beats narrower wildcard at index 1) |
| `[0] allow api.example.com [443]`, `[1] allow api.example.com` (portless) | Allow | Unrestricted (whole-address) |

### HTTP Mutation Semantics (Post-#4004)

- **`GET /policy` / `GET /sandboxes/{sandboxId}/networkpolicy`:** Returns the last published user policy with each rule's `ports`; it does not assert live kernel state.
- **`PATCH` (`pkg/policy.MergeRules`):** Current native `PATCH` paths in both Classic and Fast Sandbox share [`pkg/policy.MergeRules`][policy-merge], which prepends incoming rules in request order; the first incoming rule per canonical scope `(CanonicalTargetKey, sorted ports)` wins, unmatched existing rules keep their order (including duplicates), and `defaultAction` is preserved. Adding a scoped allow does not narrow an existing portless or wider scoped allow on the same target. Step 3 updates stale "replace them in place" prose in `specs/sandbox-lifecycle.yml` to match prepend semantics across native backends.
- **`DELETE` (`pkg/policy.DeleteRuleTargetsDetailed`) and runtime narrowing:** `DELETE` removes all rules matching a canonical target (preserving `defaultAction`, and validating surviving scoped rules on Classic). Because [#4004][pr-4004] removed public runtime `PUT`, runtime narrowing through `DELETE` (target) followed by `PATCH` (narrowed rule(s)) is non-atomic: during the intermediate state, new connections are governed by surviving rules and leases (including overlapping wildcard and shared-IP grants), so connectivity may be interrupted or remain broader than intended, and concurrent mutations can change the outcome. Use sandbox recreation when a deterministic policy transition is required. Retained internal sidecar `POST`/`PUT /policy` handlers enforce the full Classic validator and ignore `dropEstablished`.
- **Hardening `CanonicalTargetKey`:** [`CanonicalTargetKey`][canonical-target-key] already trims whitespace, normalizes IPs/CIDRs, and strips trailing root dots on valid domains, but currently aliases malformed `"."` to port-only `""` and `"1.2.3.4."` to IP `"1.2.3.4"`. Target canonicalization must apply trailing-dot domain normalization only to valid non-IP domain targets (rather than falling through unconditionally) so `"."` never aliases port-only `""` and `"1.2.3.4."` never matches IP `"1.2.3.4"`.
- **`dropEstablished` conflict (`501` / `409`) and rejection precedence:**
  - `PATCH` and `DELETE` return HTTP `501` when `dropEstablished=true` conflicts with scoped rules (current or candidate) or active scoped runtime state, including a `DELETE` that matches no rules. Active scoped runtime state covers any live scoped lease, pending dirty-set repair, or unconfirmed scoped kernel state. A confirmed static apply clears dirty and unconfirmed state; retained live scoped leases keep it active until they expire or are dropped by a later apply.
  - Installing scoped rules while established-teardown rules remain effective (active or unconfirmed teardown state) returns HTTP `409 Conflict` without modifying persisted files. Carried drops lose carry eligibility after `nf_conntrack_tcp_timeout_established` (5 days by default) or when rendered irrelevant, and are cleared by an ordinary portless apply (or on sandbox replacement), after which installing scoped rules succeeds.
  - When multiple rejections apply to one supported mutation request, deterministic precedence is: oversized-body / validation / mode `400` or rule-count-limit `413` → unsupported `dropEstablished=true` `501` → active-teardown `409`.

### Lease Lifecycle, Budgets, and Failure Matrix

**Lease duration, refresh, and transitions:**

- Foreground DNS answers install or extend deduplicated `(IP, port)` elements via [`ClampTTL`][clamp-ttl] (`TTL + 60s`, clamped to `[60s, 360s]`), revalidating grants against the currently committed policy under lock before installing or extending leases.
- [`StartDomainRefresh`][domain-refresh] revalidates tracked domains over previously learned addresses via `ResolveDomain` (merging A and AAAA lookups), keeping the existing [`dynamic.go` bounds][domain-refresh-bounds] shared across portless and scoped domains: up to `128` domains, `64` addresses per domain, `[15s, 45s)` jittered ticks, a `60s` refresh lead window, and exponential backoff up to `10m` (extended to cover `applyDomainRefresh` `nft` write failures, not only DNS lookup errors).
- Lease expiration is tracked independently per source domain and `(IP, port)` tuple; the logical effective deadline is the maximum deadline among currently authorized, unexpired sources (rounded up to whole seconds when written to `nftables`). Removing or narrowing a source recomputes that deadline without extending any remaining source's lease.
- A scoped rule never creates a whole-address lease. Only an independently authorized whole-address source may receive whole-IP TCP renewal credit (`DomainPermissions(name).Unrestricted`); the existing IP-level connection tracker cannot attribute an established flow to a hostname.
- Policy and overlay transitions (`ApplyStatic` and dynamic operator overlay reloads, preserving nameserver, `pre_inbound_v4/v6`, and telemetry rules):
  - `portless -> scoped`: drops whole-IP lease retention for narrowed domains; new scoped connections wait for DNS learning (or retain existing live scoped leases if already present).
  - `scoped -> portless`: retains live leases still authorized by the replacement without promoting a scoped tuple into a whole-address lease (subsequent DNS lookups or background revalidation of renewable addresses learn whole-IP grants under the portless rule without extending the retained scoped tuple), and preserves previously learned addresses for surviving domains in bounded teardown history so a later applicable `200 OK` `dropEstablished=true` after scoped-lease expiry still revokes still-tracked destinations (subject to surviving independent grants).
  - `[443, 8443] -> [443]` / `[443] -> [443, 8443]`: narrowing retains live `(IP, 443)` leases and drops `(IP, 8443)` without terminating established flows; widening retains `(IP, 443)` and grants `8443` only on a subsequent DNS answer or background revalidation of renewable addresses.
  - Shared-IP source removal: removing one domain keeps `(IP, port)` live while another authorized source still grants it.
  - Overlay reload (`deny.always` / `allow.always` / `reachable.ports.cap`): recomputes effective grants and retained leases on success; on failure, the published policy view stays unchanged (and any `ApplyUnknown` kernel failure follows the matrix below).

**Budgets:**

| Limit | Scope | Value | Behavior when exceeded |
|---|---|---:|---|
| Ports per rule | Existing (`normalizePorts`) | 256 | Rejected at validation (HTTP `400`) |
| Tracked domains / IPs per domain | Existing (`dynamic.go`) | 128 / 64 | Existing eviction / admission caps (shared across portless and scoped) |
| Foreground DNS tuple expansion | Proposed, deduplicated `(IP, port)` | 1,024 | Whole batch rejected before `nft` commit; existing leases untouched; DNS returns `SERVFAIL` |
| Total tracked scoped tuples | Proposed, deduplicated kernel `(IP, port)` across `v4`+`v6` | 4,096 | Tuples remain counted until their rounded-up kernel expiry passes or kernel removal is confirmed, then expired tuples are pruned before enforcing the cap; on overflow, whole batch rejected before `nft` commit, existing leases untouched, DNS returns `SERVFAIL` |

Budget exhaustion returns `SERVFAIL` (matching existing `dnsproxy` `onResolved` grant-installation errors): `dnsproxy` does not retry other upstream resolvers on `policy_error`, avoids poisoning negative caches with a false `NXDOMAIN` for an authorized hostname, and treats in-sandbox stub-resolver retry pressure as the intended fail-closed signal (note that a domain whose stable answer set exceeds `1,024` tuples will continue failing until the answer set or policy changes). The `4,096` cap bounds deduplicated kernel set cardinality by accounting for potentially live kernel elements through their rounded-up whole-second expiry (per-source user-space memory is verified via benchmarks). Background A/AAAA refreshes preflight the `4,096`-tuple global budget across the entire refresh before committing any chunks (overflow rejects the whole refresh without modifying existing leases), then commit extending tuples in `<= 1,024`-tuple chunks per address family (`v4` and `v6`) so a legitimately admitted domain with `> 1,024` tracked tuples cannot starve on refresh; if a later chunk write fails, earlier committed chunks remain confirmed and the refresh retries with per-domain backoff.

**Failure, recovery, and readiness:**

| Failure condition | HTTP / DNS / background response | Persisted file & published policy | Runtime state & `/healthz` |
|---|---|---|---|
| Deterministic validation, mode, rule-count, or `dropEstablished` conflict | HTTP `400` / `409` / `413` / `501` | Untouched (checked before disk write) | Unchanged; readiness unchanged |
| File save failure or confirmed-unapplied `nft` error (`ApplyUnchanged`) | HTTP `500` | Roll back file to prior content; keep prior published policy | Unchanged; readiness unchanged |
| Static `nft` apply fails with unknown kernel effect (`ApplyUnknown`) | HTTP `500` | Prior published policy kept; file rollback attempted | Marks static state (and scoped state if scoped rules or sets were involved) unconfirmed; blocks new dynamic admissions fail-closed; non-blocking `/healthz` returns `503` until a confirmed static apply (e.g., `PATCH` or operator overlay reload) succeeds |
| File rollback fails after a failed save or `nft` apply | HTTP `500` | Disk and published memory policy may diverge (logged as error) | Keeps `/healthz` at `503` until a subsequent confirmed user-policy write reconciles both persisted and runtime state (an operator overlay reload alone does not rewrite the user policy file), or until restart/sandbox replacement |
| Scoped dynamic `nft` write fails with unknown effect | Foreground DNS returns `SERVFAIL`; background refresh retries with backoff | Unchanged | Marks scoped sets dirty without flipping `/healthz` to `503`; dirty sets are repaired via a single atomic `nft` flush-and-restore of all confirmed unexpired leases (up to `4,096`, exempt from the `1,024` increment cap) both inline before any subsequent incremental scoped write—foreground or background—(preserving the `4,096` hard bound, with earlier committed chunks remaining confirmed) and at the start of each refresh tick whenever static state is confirmed (even with zero due domains or backoff); repair failures keep sets dirty and never confirm unacknowledged leases |
| Whole-IP dynamic write (DNS or `StartConnectionRefresh`) fails with unknown effect while scoped rules or active scoped runtime state exist (or explicit `RemoveEnforcement` fails with unknown effect) | Foreground DNS returns `SERVFAIL`; background refresh skips while static state is unconfirmed (sidecar shutdown retains kernel firewall rules) | Unchanged | Scoped-only set flush cannot reconcile `dyn_allow_v4/v6`, so static state is marked unconfirmed and new dynamic admissions are blocked (blocking new DNS grants, not proving packet rollback); `/healthz` returns `503` as an unhealthy signal until a confirmed static apply (e.g., `PATCH` or operator overlay reload; a no-op `DELETE` returns early without calling `ApplyStatic`) succeeds or the sandbox is replaced |

Persistence is optional in Classic: without a configured policy file (or when the file is absent), restart reloads the bootstrap `env` policy (losing runtime-only mutations); when a policy file is configured, a restart does not establish that a failed rollback succeeded—empty or invalid files load as default-deny, unreadable files abort startup, and a valid unrolled-back candidate file loads and becomes authoritative (`/healthz` returns `200`) once applied.

## Test Plan

- **Policy evaluation and validation (`-race`):** Cover declaration-order precedence (wildcard at index 0 before exact at index 2, broad vs. narrow wildcard, duplicate scoped and portless patterns, and Row 2 portless `deny` stopping later accumulation for both exact and wildcard overlaps), `defaultAction` fallthrough, `NormalizeDomainQuery` Unicode/Punycode parity, escaped wire labels with and without scoped rules (verifying no upstream forwarding when rejected), omitted `defaultAction`, `*.internal` and structural ASCII LDH + Punycode limits, explicit `ports: []` rejection before `cloneRule`/merge, `CanonicalTargetKey` hardening against `"."` and `"1.2.3.4."`, randomized property testing asserting `(DomainPermissions(name).Unrestricted || len(AllowPorts) > 0) <=> Evaluate(name) == "allow"` for `defaultAction: "deny"` plus equivalence against an independent linear declaration-order reference evaluator, and fail-closed checks across `ParsePolicy`, `MergeRules`, Classic `nftables`, Fast Sandbox batch admission, and Credential Vault `AllowsEntireHostSelector`/`HostCoverage`. Benchmark multi-rule port unions, 4,096-rule policies, and per-source user-space memory.
- **DNS admission and lease lifecycle (`OPENSANDBOX_NFT_TEST=1`):** Verify `StartDomainRefresh` preflights `4,096`, extends live addresses in `<= 1,024`-tuple chunks without admitting unlearned IPs, and backs off on write failures; budget tests accept `1,024`/`4,096` tuples and reject `1,025`/`4,097` (including duplicates, shared sources, and fractional-second TTL expiry/readmission at `4,096`) without disturbing existing leases; verify policy/overlay transitions (narrowing, widening, overlapping-wildcard `DELETE` + `PATCH` intermediate state, Row 2 exact/wildcard accumulation stop, `scoped -> portless` bounded teardown history after lease expiry), different-TTL shared-IP source removal without extending remaining leases, and shared-IP whole-IP tracker isolation.
- **`nftables` enforcement (`OPENSANDBOX_NFT_TEST=1`):** Register new privileged tests in `.github/workflows/egress-test.yml`; verify scoped DNS answers populate only `dyn_allow_tcp_v4/v6` and never `dyn_allow_v4/v6`, static `deny_v4`/`deny_v6` beat scoped sets while `pre_inbound_v4/v6` stays intact, established TCP streams survive element expiry while new SYNs respect leases, and `400`/`413`/`501`/`409` rejection precedence plus `dropEstablished` lifecycle (including retained leases after `scoped -> portless`) hold.
- **Failure recovery and readiness:** Verify Classic sidecar resolves mode before loading initial policy and installs static `nft` rules + DNS callbacks before serving scoped answers; verify atomic `>1,024`-tuple dirty-set repair (inline before foreground/background writes and on zero-domain refresh ticks) and failure-injection paths (foreground overflow returning DNS `SERVFAIL` without upstream retry, partial chunk failure retaining earlier confirmed chunks, failed repair retaining dirty state, and unknown whole-IP writes while scoped state is active); verify env-only vs. policy-file restart behavior (empty/invalid files default-deny, unreadable files abort startup, dynamic overlay reload), non-blocking `/healthz` `503` recovery boundaries (overlay-only reload clears kernel-only uncertainty without clearing a failed file rollback; confirmed user-policy write restores `200`), and `tools/egress-trace` reporting of `dyn_allow_tcp_v4/v6` and `DomainPermissions`.
- **Server and runtime compatibility:** Verify Docker pre-volume and Kubernetes pre-PVC (template `poolRef` / gVisor handler) rejections plus Kubernetes `dns+nft` positive paths; verify server provisioning enables domain-port capability only for eligible Classic sidecars (and non-enabled sidecars reject runtime scoped `PATCH` with HTTP `400`); verify synchronous HTTP `400` on every invalid write path (Fast Sandbox create via `templateId` and fsb-backed `snapshotId`, direct service-level image validation, runtime `PATCH /sandboxes/{sandboxId}/networkpolicy`, `dns`-only sidecars, MITM, upstream proxy, `[egress.scan_detection] mode = "quarantine"`, `experimental` revision runtime, and internal sidecar `POST`/`PUT /policy`) while preserving `405` on removed lifecycle `PUT` and `409` on direct forward `/policy`.
- **SDKs, CLI, and E2E:** Verify Python `sync`/`async` four-path `GET` read-back plus strict write rejection (`create`, `create_from_template`, `PATCH`), Go empty-slice serialization guard, CLI `--rules-file` flows (preserving unbracketed IPv6 `--rule` literals), and cross-language E2E tests.

## Drawbacks

- **Additional `nftables` and recovery surface:** Adds two dynamic concat sets, per-source tuple tracking, chunked background refresh, and dirty-set repair logic to Classic `dns+nft` sidecars.
- **L4 shared-IP co-tenancy:** Matching `(IP, TCP dport)` cannot distinguish co-hosted hostnames sharing one IP and port; users requiring hostname-authenticated TLS/HTTP controls still need transparent MITM or forward proxy modes.
- **Non-atomic runtime port narrowing (post-#4004):** Because public runtime `PUT` was removed to keep `defaultAction` immutable, narrowing an existing domain allow or removing one port scope over public APIs requires a non-atomic two-step `DELETE` + `PATCH` (during which surviving overlapping wildcards, shared-IP leases, or concurrent mutations can temporarily interrupt connectivity or leave access broader than intended) or sandbox recreation.
- **DNS cache vs. lease expiry without v1 CTNETLINK renewal:** Long-lived client DNS caches can outlive `[60s, 360s]` dynamic leases on rotated IPs until the next lookup or background refresh succeeds.

## Alternatives

- **L7 TLS SNI inspection or transparent MITM:** SNI inspection classifies TLS connections by client-supplied name and transparent MITM inspects HTTP `Host`, but neither covers non-TLS or pre-TLS database protocols (PostgreSQL `SSLRequest`, MySQL, Redis, custom TCP) without adding proxy and CA lifecycle dependencies to plain TCP egress.
- **Static resolution at policy load:** Breaks on DNS failover, round-robin VIPs, and wildcard patterns.
- **One IP set per port:** Multiplies `nftables` sets and rules linearly with distinct port counts instead of using two native concat sets (`v4`/`v6`).
- **Validation-time rejection of portless `deny` after scoped `allow`:** Breaks `PATCH` prepend workflows (patching a scoped allow onto an existing `deny`) and creates inconsistent handling between identical targets and overlapping wildcards.
- **Reintroducing public `PUT` or adding port-scoped `DELETE` in v1:** Reintroducing `PUT` undermines [#4004][pr-4004]'s `defaultAction` immutability guarantee, while a new scoped `DELETE` wire contract expands API/SDK surface beyond what v1 needs.
- **Mandatory CTNETLINK active TCP renewal:** Adds netlink conntrack parsing, SYN conntrack marking, and mixed-renewal state management on top of the core `dns+nft` data path; keeping it as an independent follow-up avoids coupling v1 delivery to connection-tracking renewal.

## Infrastructure Needed

No new external services, CRDs, or persistent stores are required. Implementation uses the existing Classic `egress` sidecar container, Linux `nftables` kernel support for timed `ipv4_addr . inet_service` / `ipv6_addr . inet_service` concat sets (timed address-port concat sets are already used for `pre_inbound_v4/v6` in `pkg/firewall/nftables/manager.go`), and the existing privileged Linux `nftables` CI job (`OPENSANDBOX_NFT_TEST=1`) with new scoped test names registered in `.github/workflows/egress-test.yml` (executed via `components/egress/scripts/ci-nft-go-test.sh`).

## Upgrade & Migration Strategy

**Shared-package protection:** `ParsePolicy` and `MergeRules` are shared by Fast Sandbox and `dns`-only Classic sidecars (which do not construct an `nftables.Manager`). Keeping both closed by default until a caller explicitly selects the validated Classic `dns+nft` path ensures domain-port rules remain rejected across all non-eligible entry points. For Credential Vault, `NetworkPolicy.AllowsEntireHostSelector` and a proposed portless `policy.HostCoverage` view both ignore scoped domain rules (compiling a fresh portless view once per candidate, applying full selector proof whenever domain-port rules are present and in `FreezeForPolicy`, while preserving existing portless probe checks on non-revision Vault paths).

**Server and client compatibility:**

- The Python SDK rejects domain-port rules when decoding policy responses across its four adapter paths (`sync`/`async` × sidecar/lifecycle). The CLI uses the same SDK (`opensandbox>=1.3.1,<2.0.0`). Go, JavaScript, Kotlin (`NetworkRule.fromWire`), and C# (`NetworkPolicyCodec`) already accept domain-port rules on `GET`. Release compatible Python/CLI readers before enabling server-side writes. Until SDK write support lands, a read-back `NetworkPolicy` passed back into Python `create`, `create_from_template`, or `PATCH` must still undergo strict write validation.
- Server validation separates rule syntax from backend/mode capability checks. Reject unsupported targets and modes listed in Non-Goals—including Fast Sandbox create (`templateId` and fsb-backed `snapshotId`, plus direct service-level image validation) and runtime `PATCH /sandboxes/{sandboxId}/networkpolicy`—with HTTP `400` synchronously before provisioning resources (in Docker, before [`_validate_volumes`][docker-volumes] can auto-create volumes; in Kubernetes, before PVC provisioning, resolving template-level `poolRef` and gVisor RuntimeClass handlers). The server explicitly enables domain-port capability only when provisioning eligible direct Classic `dns+nft` sidecars (Docker bridge and non-pooled, non-gVisor Kubernetes); sidecars without this opt-in reject scoped domain rules on startup and runtime mutations (including proxied `/networkpolicy` writes).
- Classic `egress` resolves its effective mode (`dns` vs `dns+nft`, upstream proxy, transparent MITM, forward, scan quarantine, `experimental` revision runtime) *before* loading initial env or persisted policy files, enables `AllowDomainPorts` only when both opted in at provisioning and confirmed eligible by local mode resolution, and must be updated so static `nft` rules and DNS callbacks are installed before serving scoped DNS resolutions.

**Upgrade and downgrade matrix:**

| Deployment mix | Behavior |
|---|---|
| New server + old sidecar | Do not enable domain-port rules on the server until compatible sidecar images are rolled out; an old sidecar rejects scoped `env` at startup and degrades a scoped persisted file to default-deny on restart. |
| Old server + new sidecar | Safe. Old servers reject domain-port writes on lifecycle APIs with HTTP `400` and do not enable domain-port capability at provisioning, so new sidecars keep scoped domain rules closed by default (unless explicitly opted in for standalone sidecar deployments) while preserving portless and IP/CIDR enforcement, with one intentional Classic sidecar tightening (rejecting explicit `ports: []` with HTTP `400`) plus hardening `CanonicalTargetKey` against malformed `"."` / `"1.2.3.4."` aliasing. |
| Existing running sandboxes | Keep their original sidecar image and capabilities; no in-place migration required. |
| Downgrade | Replace scoped policies in both live state and any authoritative bootstrap source (persisted file or `env` config) with portless or IP/CIDR rules before downgrading sidecar images. Never strip `ports` automatically. |

**Rollout order:**

1. **Client read compatibility:** Relax `GET` response decoding in the Python SDK (keeping write validation strict on `create`, `create_from_template`, and `PATCH`) and bump the CLI's minimum SDK version before enabling writes.
2. **Classic backend (disabled by default):** Land the Classic domain-port policy model, `CanonicalTargetKey` hardening, fail-closed guards across Fast Sandbox / Credential Vault / `nftables`, and the opt-in `dns+nft` concat-set backend with privileged kernel tests. Public APIs stay closed.
3. **Public API activation:** Wire Classic startup mode detection (including `experimental` revision runtime) and static-before-DNS startup gating, persistence, `PATCH`/`DELETE` and retained internal `POST`/`PUT` validation, pre-persistence `ports: []` checks, `/healthz` `503` signaling, and `tools/egress-trace` concat-set visibility in `egress`; extend `specs/egress-api.yaml` and `specs/sandbox-lifecycle.yml` (`NetworkRule` domain-port rules, published-policy `GET` semantics, unified prepend `PATCH` and canonical `DELETE` wording, lifecycle `PATCH` `413`, existing `409 Conflict` reasons, and `dropEstablished` exclusions); wire server backend/mode validation, enable `AllowDomainPorts` for direct Classic `dns+nft`, and publish docs.
4. **SDKs, CLI, and E2E:** Add write support in Python, Kotlin, and C# SDKs, guard Go SDK serialization so an explicit empty `Ports` slice is not silently omitted by `omitempty`, sync Go/JS/Kotlin docs and contract tests, extend CLI `osb egress patch --rules-file` (and its bundled skill/help) for domain-port rules without breaking unbracketed IPv6 `--rule` literals, and update E2E tests (migrating Python's local-model domain-port rejection assertions to runtime/mode-gated server checks).

Active outbound TCP lease renewal via Linux CTNETLINK (with post-close reconnect grace) is kept as an independent follow-up unless review requires active TCP renewal parity before step 3.

[pr-2212]: https://github.com/opensandbox-group/OpenSandbox/pull/2212
[pr-4004]: https://github.com/opensandbox-group/OpenSandbox/pull/4004
[issue-2301]: https://github.com/opensandbox-group/OpenSandbox/issues/2301#issuecomment-6895750082
[issue-3123]: https://github.com/opensandbox-group/OpenSandbox/issues/3123
[policy-parse]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/policy/policy.go#L215-L217
[policy-merge]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/policy/merge.go#L106-L146
[canonical-target-key]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/policy/merge.go#L28-L44
[server-schema]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/server/opensandbox_server/api/schema.py#L228-L231
[python-model]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/sdks/sandbox/python/src/opensandbox/models/sandboxes.py#L194-L197
[clamp-ttl]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/firewall/nftables/dynamic.go#L418-L424
[domain-refresh]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/firewall/nftables/dynamic.go#L182-L213
[domain-refresh-bounds]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/components/egress/pkg/firewall/nftables/dynamic.go#L32-L52
[docker-volumes]: https://github.com/opensandbox-group/OpenSandbox/blob/f7286a7210566a2367e52485006238f4dbe30dbb/server/opensandbox_server/services/docker/docker_service.py#L780
