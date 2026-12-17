---
title: Credential-Bound TLS Interception
authors:
  - "@hpliStartAgain"
creation-date: 2026-09-04
last-updated: 2026-11-29
status: implementing
---

# OSEP-0023: Credential-Bound TLS Interception

Tracking issue: [#1713](https://github.com/opensandbox-group/OpenSandbox/issues/1713)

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
  - [Current Behavior](#current-behavior)
  - [Relationship to Existing Work](#relationship-to-existing-work)
  - [Public Configuration](#public-configuration)
  - [Effective Mode Verification](#effective-mode-verification)
  - [Static Pass-Through Overlap](#static-pass-through-overlap)
  - [TLS Decision Contract](#tls-decision-contract)
  - [Authoritative Decision Snapshot](#authoritative-decision-snapshot)
  - [Revision Transaction Protocol](#revision-transaction-protocol)
  - [Lifecycle and Revision Semantics](#lifecycle-and-revision-semantics)
  - [Connection Transition Semantics](#connection-transition-semantics)
    - [Fast Sandbox HTTP/2 design for review](#fast-sandbox-http2-design-for-review)
  - [Concurrency](#concurrency)
  - [Failure Semantics](#failure-semantics)
  - [Sidecar and Fast Sandbox Profiles](#sidecar-and-fast-sandbox-profiles)
    - [Fast Sandbox integration contract](#fast-sandbox-integration-contract)
  - [SNI, ECH, and Destination Identity](#sni-ech-and-destination-identity)
  - [Security and Privacy Model](#security-and-privacy-model)
  - [Observability](#observability)
  - [Phased Implementation](#phased-implementation)
- [Test Plan](#test-plan)
  - [Implemented Evidence and Limits](#implemented-evidence-and-limits)
- [Remaining Scope](#remaining-scope)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
- [Appendix: Implementation Log](#appendix-implementation-log)
<!-- /toc -->

## Summary

This proposal stages a Credential Proxy interception mode that decrypts TLS only when the connection's SNI hostname matches at least one binding in the active, acknowledged Credential Vault revision. TLS for other hosts remains inside the transparent proxy path for network routing, but is forwarded as opaque bytes without presenting an OpenSandbox-generated certificate.

The sidecar profile keeps intercept-all as its default. The fast-sandbox profile now defaults to credential-bound with a per-Pool opt-out, following the experimental opt-in stage. Phase 4c below records the implementation and acceptance for the 1.3.0 release-candidate train; the earlier 1.2.2/1.2.3 targets are superseded, not released-version claims. The new mode reduces the privacy, compatibility, and certificate-trust impact of Credential Vault for unrelated HTTPS destinations while preserving full binding validation and credential injection for credential-bound requests.

## Motivation

Credential Proxy currently redirects every outbound connection on its configured HTTP(S) ports into mitmproxy. For TLS on port 443, mitmproxy terminates TLS before the system addon knows whether any credential binding matches the eventual HTTP request. If no binding matches, the request is forwarded unchanged, but its TLS session has already been decrypted.

This is broader than Credential Vault needs. A sandbox that injects a credential for one model API may also call package registries, documentation sites, source hosts, or other public services. Those unrelated services currently require the sandbox to trust the dynamic mitmproxy CA and lose end-to-end TLS visibility to the local proxy even though Credential Proxy never injects a credential into their requests.

The repository already supports static pass-through with mitmproxy `ignore_hosts`, including an SNI-aware addon check. Static configuration is an operator-owned image or ConfigMap setting, however. It cannot follow sandbox-local bindings, runtime binding mutations, or per-subject binding sets in the fast-sandbox profile.

### Goals

1. Add an explicit, backward-compatible mode that decrypts TLS only for hosts covered by an active Credential Vault binding.
2. Preserve OSEP-0012's complete scheme, host, method, path, and authentication checks after a connection is selected for decryption.
3. Define exact lifecycle, concurrency, revision acknowledgement, revocation, and connection-drain semantics for runtime binding mutations.
4. Fail closed when the authoritative binding decision is unavailable or a revision transition cannot be completed safely.
5. Keep decisions sandbox-local in the sidecar profile and subject-local in the fast-sandbox profile.
6. Provide bounded-cardinality telemetry for decrypt, pass-through, deny, and revision-transition decisions without recording credential values.
7. Stage Fast Sandbox behind an experimental opt-in before changing its profile default with a per-Pool opt-out; preserve existing sidecar behavior.

### Non-Goals

1. Removing transparent proxying or the mitmproxy process from Credential Proxy.
2. Eliminating CA installation. Credential-bound TLS hosts still require the sandbox to trust the OpenSandbox MITM CA.
3. Replacing DNS or nftables egress enforcement. Pass-through traffic remains subject to the same L3/L4 egress policy.
4. Injecting credentials into no-SNI, ECH-hidden, IP-literal, non-HTTP, or QUIC traffic.
5. Making static `ignore_hosts` sandbox-user configurable.
6. Changing credential binding selection, request-header selectors, HTTP credential sources, vault persistence, DNS behavior, or NSS/JDK CA import.
7. Treating SNI as authorization to inject a credential. SNI selects whether decryption is needed; the full HTTP binding match still authorizes injection.
8. Guaranteeing that a request whose HTTP authority names a bound host will use a TLS connection opened with that same SNI. HTTP/2 origin coalescing is a client transport behavior and is addressed as a documented limitation.

## Requirements

| ID | Requirement | Priority |
|---|---|---|
| R1 | In the sidecar profile, omitting the option preserves intercept-all; in the fast-sandbox profile, mode is an operator-owned profile-level setting, initially experimental opt-in and later credential-bound by default with an opt-out | Must Have |
| R2 | In credential-bound mode, TLS is decrypted only for SNI hosts covered by the active acknowledged binding host set | Must Have |
| R3 | A binding host match at TLS time never bypasses the existing full HTTP request binding match | Must Have |
| R4 | In credential-bound mode, an unknown fast-sandbox identity always denies; for a known identity, ECH/no-SNI/static-ignore traffic passes early, while other SNI-bearing traffic requires an installed acknowledged snapshot and denies only while authoritative state is unknown; first creation installs an empty snapshot before readiness | Must Have |
| R5 | Vault and effective-policy mutations are serialized per sandbox/subject and acknowledged only after the proxy installs the new decision revision | Must Have |
| R6 | Host-add acknowledgement makes the new revision effective for subsequent TLS decisions; existing opaque connections remain uncredentialed until clients reconnect | Must Have |
| R7 | Removing the final binding for a host fences new requests from the retired revision before acknowledgement; previously admitted requests may drain for a bounded interval while new connections use pass-through | Must Have |
| R8 | The request-admission linearization point and prior-revision completion semantics are explicit for HTTP/1.1 and HTTP/2; the first Fast Sandbox stage supports HTTP/1.1 only and does not negotiate h2 on decrypted connections, with HTTP/2 following later | Must Have |
| R9 | Sidecar and fast-sandbox profiles converge on the same user-visible behavior in stages; the first Fast Sandbox stage supports HTTP/1.1 only and does not negotiate h2 on decrypted connections, with HTTP/2 parity following later | Must Have |
| R10 | Static pass-through keeps precedence, and overlap with binding selectors is rejected using a sound shared host-selector algebra | Must Have |
| R11 | Metrics and logs contain no credentials and avoid unbounded hostname labels | Must Have |
| R12 | Phase 1 covers canonical HTTPS port 443; other TLS ports require explicit follow-up support | Must Have |
| R13 | HTTP port 80 behavior remains unchanged in the first implementation | Must Have |
| R14 | Operators can observe what the new mode would decide before enabling it | Should Have |
| R15 | Interception mode is immutable within a sandbox/subject runtime generation; Fast Sandbox cross-Pod resume may select the destination Pod's profile mode for the new generation | Must Have |
| R16 | TLS host selectors include only bindings eligible for HTTPS on canonical port 443 | Must Have |
| R17 | Every Credential Vault PATCH in credential-bound mode requires `expectedRevision` | Must Have |
| R18 | Only when a public mode field exists, clients verify the runtime-confirmed effective mode after create and fail explicitly on missing or mismatched values | Must Have |
| R19 | Credential-bound mode rejects legacy arbitrary-regex `ignore_hosts`; operators must use analyzable exact/wildcard pass-through selectors | Must Have |

## Proposal

The future public configuration design sketches an interception mode on `credentialProxy`; this field is deferred and is not part of the staged Fast Sandbox rollout:

```json
{
  "credentialProxy": {
    "enabled": true,
    "interceptionMode": "credential-bound"
  }
}
```

The mode semantics are:

| Mode | Behavior |
|---|---|
| `all` | Current behavior. Decrypt TLS on configured transparent interception ports unless static `ignore_hosts` or existing no-SNI handling selects pass-through. |
| `credential-bound` | On canonical HTTPS port 443, decrypt only when normalized SNI matches an active binding host in the acknowledged decision snapshot. Pass other TLS through without decryption. |

In the future public configuration design, `interceptionMode` defaults to `all` for the sidecar profile and requires `credentialProxy.enabled: true`; otherwise the lifecycle API would reject the request. Fast Sandbox uses an operator-owned profile-level mode instead of this field, with the staged defaults described in R1. Fast Sandbox credential-bound startup must reject extra interception ports, non-empty `ignore_hosts` or `allow_hosts`, and `ssl_insecure=true`, rather than silently applying mixed semantics.

The effective mode is fixed for a runtime generation. For Fast Sandbox, the Pool/profile configuration selects it when that generation is initialized; resume on another Pod may select a different mode for the new generation, as described in the migration strategy.

At the TLS ClientHello boundary, the proxy evaluates only information available before decryption: sandbox or subject identity, active decision revision, normalized SNI, static ignore rules, and the configured mode. If any binding's HTTPS/443-eligible host selector matches SNI, the connection is decrypted. An HTTP-only or non-canonical-port binding never expands the TLS decryption set. The existing HTTP request matcher then evaluates scheme, canonical port, host, method, path, and any future binding selectors before injecting a credential.

### Notes/Constraints/Caveats

- An unbound host can still traverse the mitmproxy process in pass-through mode. The guarantee is no TLS termination or HTTP visibility, not a kernel- level bypass around the proxy process.
- Host-level selection is intentionally broader than request-level binding scope. If a host has one bound path, TLS to other paths on that host is still decrypted because path and method are unavailable before the handshake.
- Certificate-pinned clients work without the OpenSandbox CA only for hosts that remain unbound. Bound hosts continue to require CA trust and may remain incompatible with pinning.
- Static operator pass-through remains higher precedence than dynamic selection, but credential-bound mode accepts only the analyzable exact and leftmost-wildcard selector list defined below. Existing arbitrary-regex `ignore_hosts` remains supported in `all` mode and must be migrated before enabling `credential-bound`.
- Network allow/deny behavior does not change. A pass-through decision does not imply that egress policy allows the destination.
- Selection is defined on the TLS connection's visible SNI, not on every HTTP authority that a client might later coalesce onto that connection. A bound authority carried over an opaque connection with different unbound SNI is not visible to Credential Proxy and receives no credential. A decrypted connection rejects cross-authority requests rather than injecting into them.

### Risks and Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| Binding added while an opaque TLS connection is already open | Reused connections receive no injected credential | Apply the binding to new TLS decisions and document client reconnect requirements; do not promise immediate injection on existing opaque sessions |
| Binding removed while a decrypted HTTP/2 connection remains open | Unrelated future streams remain visible to the proxy | Atomically retire the binding revision, prevent new streams, send GOAWAY/close, and bound drain time |
| Missing snapshot is mistaken for authoritative empty | Traffic passes through when the proxy cannot determine whether credentials are required | Represent active-empty separately from bootstrapping; deny without an installed snapshot, retain an installed snapshot on pre-commit update failure, and reconcile post-commit readback loss |
| Concurrent policy and vault mutations validate against different states | A binding becomes active against stale policy or vice versa | Use one per-sandbox/subject mutation barrier and validate the complete post-mutation policy/vault pair |
| SNI and HTTP authority disagree | Wrong host is decrypted or a credential is injected to the wrong destination | Require the existing destination-identity hardening before enabling the new mode; SNI selection never substitutes for HTTP binding validation |
| Fast Sandbox subject cache leaks decisions between sandboxes | One subject's host set changes another subject's decryption | Key snapshots and connections by fenced subject identity, not hostname alone |
| Operators lose L7 addon visibility | Monitoring or custom addons no longer see unbound HTTPS | Document the Fast Sandbox default change and retain per-Pool opt-out to `all`; sidecar keeps its current default |
| Per-ClientHello decision adds latency | Higher TLS connection setup cost | Match against the installed immutable snapshot in-process; do not perform a control-socket fetch per connection |
| Hostname metric labels expose destinations or create high cardinality | Privacy and telemetry cost | Use bounded `mode`, `decision`, `reason`, and `transition` attributes; keep hostname out of metrics |
| HTTP/2 origin coalescing carries a bound authority over an unbound SNI connection | The request remains opaque and receives no credential | Define the feature as SNI-connection scoped, reject cross-authority requests on decrypted connections, and document that credentialed clients must connect with the bound host as SNI |
| Decrypted-connection registry exhausts its budget | New bound TLS cannot be safely tracked | Deny only new decrypt decisions, preserve opaque pass-through, and alert operators with budget/occupancy telemetry |
| An older server ignores the requested mode | Unrelated TLS may be decrypted before the SDK detects the mismatch | Verify the runtime-confirmed response field, report failure, and require coordinated version upgrades; detection cannot undo startup traffic |
| A wildcard binding overlaps only one exact hostname matched by static pass-through | Probe-based validation misses the overlap, so credential traffic passes through without injection | Reject legacy regex configuration in the new mode and compare exact/wildcard selector languages directly |

## Design Details

### Current Behavior

The following describes the legacy `all` path that motivated this proposal. Current Fast Sandbox credential-bound implementation and acceptance are recorded in [Phased Implementation](#phased-implementation) and [Implemented Evidence and Limits](#implemented-evidence-and-limits); the historical Implementation Log records increment-specific boundaries, not current feature status.

The current sidecar profile installs an `OUTPUT` redirect for every non-mitm UID TCP connection to configured destination ports, normally `80,443`. The fast-sandbox profile installs per-subject prerouting DNAT rules for the same ports. Both routes send all matching destinations to mitmdump.

The system addon selects a credential binding in `requestheaders`, which runs after the TLS ClientHello and TLS termination. A request outside binding scope returns from the addon unchanged, but HTTPS was already decrypted. The active vault is pulled from a private Unix socket with a per-request conditional ETag check; the full snapshot is reused only when its tag is confirmed. Runtime vault writes update the Go store, while the addon observes the update on a subsequent request. This is not the push-install acknowledgement protocol proposed below.

Static `ignore_hosts` works earlier at ClientHello time and is therefore able to preserve opaque TLS, but it is process-wide static configuration rather than an acknowledged sandbox-local or subject-local binding revision.

### Relationship to Existing Work

- [PR #615](https://github.com/opensandbox-group/OpenSandbox/pull/615) introduced transparent mitmproxy and configured-port interception.
- [PR #975](https://github.com/opensandbox-group/OpenSandbox/pull/975) made `ignore_hosts` a static YAML extension point.
- [OSEP-0012 / PR #955](https://github.com/opensandbox-group/OpenSandbox/pull/955) defined Credential Vault, runtime mutation, revision acknowledgement, and pass-through incompatibility for bound hosts; [PR #1009](https://github.com/opensandbox-group/OpenSandbox/pull/1009) implemented the first runtime path.
- [PR #1188](https://github.com/opensandbox-group/OpenSandbox/pull/1188) proposes dynamic HTTP credential sources. Source resolution is separate from the TLS decryption decision and is not changed here.
- [PR #1469](https://github.com/opensandbox-group/OpenSandbox/pull/1469) added no-SNI TLS pass-through, which this proposal preserves.
- [PR #1633](https://github.com/opensandbox-group/OpenSandbox/pull/1633) added per-subject fast-sandbox MITM dispatch and is the basis for subject-local decision snapshots.
- [PR #1636](https://github.com/opensandbox-group/OpenSandbox/pull/1636) proposes fail-closed behavior for active-vault lookup failures. That distinction between authoritative absence and operational failure is a prerequisite here.
- [PR #1193](https://github.com/opensandbox-group/OpenSandbox/pull/1193) proposes destination-identity hardening against HTTP authority confusion. Credential-bound interception must not ship before an equivalent invariant is in place.

At the time of the original proposal, none of these changes derived a TLS decrypt/pass-through decision from the active sandbox-local or subject-local binding host set.

### Public Configuration

**Current status:** the public `interceptionMode` field is deferred. This operator-owned mode rollout does not add a public field to specs, server, SDKs, or CLI; the unchanged-server 1.2.2 target was historical. Mode will not be exposed through SDKs; any future public configuration is limited at most to server-level configuration and requires a separate design. Fast Sandbox mode is an operator-owned Pool/profile setting. Sidecar behavior remains unchanged and its internal revision experiment continues to use only `OPENSANDBOX_EGRESS_EXPERIMENTAL_REVISION_RUNTIME`.

**Future design (not implemented or accepted for this rollout):** the original lifecycle schema sketch is retained below for reference:

```yaml
CredentialProxyConfig:
  type: object
  properties:
    enabled:
      type: boolean
      default: false
    interceptionMode:
      type: string
      enum: [all, credential-bound]
      default: all
  additionalProperties: false
```

The schema sketch does not authorize generated-client or handwritten SDK changes. Existing clients continue sending only `enabled`; no new mode field is exposed through SDKs in this rollout. Existing servers may ignore unknown nested fields, so the sketch must not be treated as an available API.

Fast Sandbox takes the effective mode from operator-owned Pool/profile configuration, not a sandbox request or a new subject binding field. Sandbox request `env` cannot override it. The first Fast Sandbox release explicitly supports only HTTP/1.1 in the Actions v1 domain; it does not wait for HTTP/2 or sidecar public enablement. Unsupported configuration must fail startup instead of silently degrading.

### Effective Mode Verification

**Current status:** R18 and the response-verification design below apply only if a public mode field is introduced by a later design. They are not prerequisites for the operator-owned Fast Sandbox rollout and do not add SDK behavior or server changes to 1.2.2. The following paragraphs retain the future public-field design for reference.

Keep the existing create route. Add `credentialProxy.interceptionMode` to create and sandbox-get responses as a runtime-confirmed effective value, not a copy of the request. The server obtains it from the egress runtime after mode initialization and readiness; unsupported or unconfirmed runtime configuration must fail creation rather than echo the requested value.

If a later public-field design is adopted, callers requesting `credential-bound` would need to verify the create response contains exactly that effective value before returning a usable sandbox handle; the SDK mechanism described here is deferred and is not an approved SDK surface. Missing, unknown, or mismatched values raise `INTERCEPTION_MODE_MISMATCH`. Never default a missing response field to the requested mode or silently retry with `all`. Apply the same verification when connecting to an existing sandbox with an explicit expected mode. Raw API callers have the same responsibility.

The mismatch error includes the sandbox ID when available so callers can clean up the already-created resource. Cleanup is an explicit caller/SDK option; failure to delete must retain the ID and report the cleanup failure.

This is post-creation detection. An older server may start the entrypoint and decrypt HTTPS before the SDK receives the response. Reporting an error or deleting the sandbox cannot undo that traffic. Document minimum compatible server, egress, and SDK versions and require coordinated upgrades of every backend serving this mode. Deployments requiring a guarantee before any workload traffic must use a verified compatible deployment and keep application work gated externally; response verification alone does not provide that guarantee.

Implement strict unknown-field rejection on capable servers using `extra = "forbid"` for `CredentialProxyConfig`. Although the OpenAPI schema already declares `additionalProperties: false`, existing runtime validation ignores extras. Enforcing rejection is an observable compatibility tightening: previously tolerated unknown fields now fail validation. Document it explicitly.

Generic capability negotiation and dedicated per-feature create routes are deferred. They require broader motivation and a separate API design.

### Static Pass-Through Overlap

The current mitmproxy `ignore_hosts` option is an arbitrary Python regular- expression list. The existing Go validation cannot soundly prove that such a regex is disjoint from a Credential Vault wildcard by testing the literal selector and one synthetic `probe.` hostname. For example, `^api\.example\.com$` overlaps `*.example.com` even though neither probe is a complete proof of the two languages' intersection.

Credential-bound mode therefore introduces an operator-owned selector list:

```bash
OPENSANDBOX_EGRESS_MITMPROXY_PASSTHROUGH_HOSTS='["status.example.com","*.logs.example.com"]'
```

The list uses exactly the same normalized host grammar as Credential Vault bindings:

- exact IDNA-normalized FQDN, such as `status.example.com`; or
- leftmost-label wildcard, such as `*.logs.example.com`, matching one or more subdomain labels but not the apex.

The experimental live sidecar uses this list directly in its typed TLS ClientHello decision hook, never by compiling it into `ignore_hosts` regexes. Both effective `ignore_hosts` and `allow_hosts` must be empty at startup and remain empty on standard option updates. These native options can bypass the TLS hook, including through HTTP Host matching, so even an anchored `:443` regex is not an equivalent implementation. Startup failures identify the migration variable without echoing its contents. Legacy `all` mode retains its existing regex behavior; explicitly setting the new variable outside the live runtime is a configuration error. This experimental wiring does not add the proposed public `interceptionMode` API or Fast Sandbox support.

Go parses the operator JSON once, normalizes with the shared host-selector parser, sorts and deduplicates it, and freezes the result for the process lifetime. Unset means an empty list; explicit empty text, `null`, non-arrays, non-string entries, malformed Unicode and trailing JSON values are rejected. Input and canonical output are limited to 64 KiB each, with at most 256 entries before deduplication. The child receives exactly one controlled canonical JSON array, including `[]` for an empty configuration; missing handoff is fatal. Python validates canonical ASCII, sorted uniqueness and limits without doing its own Unicode normalization. Static configuration does not enter the decision snapshot schema or digest and cannot be hot-reloaded. Non-empty static selectors with a configured chained upstream proxy are rejected, preserving the existing opaque-tunnel incompatibility.

This change does not close all addon or native-option escape paths. In particular, existing `tcp_hosts` can route traffic outside HTTP credential processing; its broader L7 implications are a separate hardening task.

Vault create and PATCH compare every HTTPS/443 binding host selector against every static pass-through selector using semantic intersection:

| Binding selector | Static selector | Overlap rule |
|---|---|---|
| exact | exact | normalized hosts are equal |
| exact | wildcard | the exact host is a non-apex member of the wildcard |
| wildcard | exact | the exact host is a non-apex member of the wildcard |
| wildcard | wildcard | their suffix languages are nested or equal; one normalized base is equal to or a subdomain of the other |

Any overlap rejects the complete candidate revision before Go sends IPC prepare, and before Policy persistence or nft application. The common Store candidate validator covers Vault create/PATCH, Policy freeze and bootstrap. HTTP-only bindings and wildcard languages with no valid DNS members do not participate. Method/path differences cannot exempt a TLS overlap. Python also rejects overlapping compiled selectors before staging an IPC prepare, without changing active/pending state or connection retirement deadlines. This defensive check does not substitute for Go's pre-IPC rejection. The same shared host-selector contract is used by Go validation and the addon decision snapshot; probe-based overlap checks are not part of credential-bound correctness. The static selector list is immutable for the egress process lifetime. A future hot-reload design must join the same per-subject mutation barrier and revalidate every active binding before activation.

### TLS Decision Contract

`all` mode keeps the current decision path and does not require a Credential Vault decision snapshot before TLS interception: no SNI passes through when secure upstream verification is enabled, static `ignore_hosts` passes through, and other configured-port TLS is decrypted.

For each TLS ClientHello on port 443 in `credential-bound` mode, apply this order:

1. Resolve the fenced sandbox or fast-sandbox subject identity. If identity is unavailable, deny the connection.
2. If the ClientHello advertises ECH such that the actual server name is not available to the proxy, pass through without credentials and record `reason=ech`.
3. If SNI is absent, pass through without credentials and record `reason=no_sni`. Credential-bound runtimes already reject `ssl_insecure=true`, so there is no insecure no-SNI MITM exception.
4. Validate wire SNI. If a static selector matches and the actual destination port in the TLS context's server address is 443, pass through with `reason=static_ignore`, even before a snapshot is installed. Static bypass consumes no registry slot. For a matching selector, missing or malformed destination address fails closed; a known different port continues the existing snapshot/binding path. HTTP Host or a string `:443` suffix cannot establish the destination port. This check preserves identity, ECH and no-SNI precedence.
5. Load the installed active acknowledged decision snapshot for that identity. If it is unavailable or bootstrapping, deny the connection.
6. Match normalized SNI against `tlsBindingHostSelectors`, the union of host selectors from bindings whose scheme includes HTTPS and whose effective canonical port is 443.
7. If the selector does not match, including active-empty, pass through with `reason=no_binding_host`. Do not add the opaque connection to an OSEP decision registry; mitmproxy still owns its normal transport lifecycle.
8. For a matching selector, atomically register the connection and its selected decision epoch before decryption. Revalidate the epoch if a mutation raced with admission. Deny with `reason=registry_exhausted` if the decrypted- connection budget is full; never downgrade a bound connection to opaque TLS.

Exact and leftmost-label wildcard semantics, lowercase normalization, trailing dot handling, and IDNA normalization must be shared with Credential Vault binding validation. The TLS decision path must not introduce a second subtly different hostname matcher.

### Authoritative Decision Snapshot

Each sandbox or subject has one immutable internal snapshot:

```text
DecisionSnapshot {
  controlPlaneGeneration
  subjectGeneration
  decisionEpoch
  vaultRevision
  effectivePolicyEpoch
  interceptionMode
  state: bootstrapping | active | active-empty
  tlsBindingHostSelectors[]
  fullRenderedBindings[]
  redactions[]
}
```

`tlsBindingHostSelectors` is derived from the HTTPS/443-eligible portion of the same complete binding set as `fullRenderedBindings`; callers cannot update it independently. The proxy installs the whole candidate snapshot atomically. An API response may report a new vault revision only after the proxy acknowledges that exact snapshot and any required connection fence has been installed.

The local transaction wire splits this conceptual object at the only non-circular boundary. Its established revision envelope has six fields: `controlGeneration` (the wire name for conceptual `controlPlaneGeneration`), `subjectGeneration`, the coordinator-allocated `decisionEpoch`, `vaultRevision`, `policyEpoch`, and `digest` of the exact payload bytes. The versioned canonical payload carries `vaultRevision`, `effectivePolicyEpoch`, `interceptionMode`, `state`, `tlsBindingHostSelectors`, `fullRenderedBindings`, and `redactions`. Payload `vaultRevision` must equal envelope `vaultRevision`; payload `effectivePolicyEpoch` is the semantic alias of and must equal envelope `policyEpoch`. Together the envelope and payload form the complete snapshot.

An installed snapshot has no data TTL. It remains authoritative until it is explicitly replaced, the subject generation changes, the proxy process loses it, or the owning Go control-plane incarnation disappears. Vault create, patch, delete, policy change, subject unload, and generation change actively install or retire snapshots.

Every egress start creates a random `controlPlaneGeneration`; it is never derived from a counter that can reset and collide. The addon binds snapshots to that generation and monitors parent/control-channel liveness. Normal process supervision terminates the child when Go exits; as a fallback, missing generation keepalive for 15 seconds makes the addon discard the snapshot, enter bootstrapping deny, and exit for supervisor restart. A new Go incarnation must reinstall the current active or explicit empty revision before readiness returns. The keepalive is an incarnation fence, not snapshot-data expiry.

If mitmdump restarts and loses the snapshot, health remains not-ready and credential-bound TLS returns to bootstrapping deny until the Go control plane reinstalls and reads back the current snapshot.

The existing 0.5-second pull cache is therefore not used as a correctness or acknowledgement mechanism in this mode. A transient control-socket failure does not expire an already installed snapshot; it prevents a new revision from being acknowledged.

### Revision Transaction Protocol

Every candidate uses `(controlPlaneGeneration, subjectGeneration, decisionEpoch, vaultRevision, contentDigest)` as its idempotent internal identity.

1. **Prepare** validates the complete policy/vault pair, constructs an inert snapshot, reserves required connection-registry capacity, and installs any reversible deny fence. It does not expose the candidate as active.
2. **Commit** atomically swaps the active request/TLS decision snapshot. Subsequent TLS decision admissions use the new epoch. For a removed host, the new-request fence on tracked decrypted connections becomes active in the same commit. Host additions do not enumerate or close opaque sockets.
3. **Acknowledge/readback**: a successful commit response containing the exact tuple and digest is the proxy's acknowledgement. The egress API may then report the new vault revision. Readback returns the same active tuple and digest and is required only when the commit response is lost or ambiguous.
4. **Abort** removes a prepared fence and candidate. Connection closes already completed during prepare are not reversible, but they affect availability only; the previous snapshot remains active and reconnects use it.

Prepare, commit, abort, and readback are idempotent for the same tuple and digest. A conflicting digest for an existing tuple is rejected. If the API response is lost after a successful commit, the committed candidate is the proxy's internally authoritative revision, but the Go control plane cannot yet report it publicly. Go enters an internal `reconciling` state and rejects all snapshot-affecting mutations and vault reads/writes with `503 CREDENTIAL_REVISION_INDETERMINATE` until readback establishes which tuple is active. It then finalizes that tuple in Go. Subject unload, sandbox deletion, and process shutdown remain unconditional escape paths: they force-close connections and discard both active and prepared state without waiting for reconciliation. The proxy may continue using the fully validated internally authoritative candidate that it already committed; readback loss does not claim that the prior snapshot was restored. Once reconciled, callers read `GET /credential-vault` to resolve the outcome. A retry with stale `expectedRevision` conflicts rather than applying the candidate twice.

### Lifecycle and Revision Semantics

Credential-bound mode uses these states:

| State | TLS behavior |
|---|---|
| `bootstrapping` | For a known identity, preserve early ECH/no-SNI/static-ignore pass-through; deny other SNI-bearing TLS until the control plane installs an active or explicit empty revision |
| `active` | Decide decrypt/pass-through from the acknowledged non-empty binding set |
| `active-empty` | Authoritative empty binding set; select pass-through without decision-registry admission |

On first creation of a new sandbox or subject, the trusted control plane knows that no vault has yet been configured. It automatically installs and acknowledges an explicit empty decision snapshot before reporting readiness or releasing the workload. HTTPS then passes through without requiring the caller to create a vault. Failed initialization keeps readiness false.

This empty decision snapshot is internal metadata with no credentials. It does not set the public vault store's `exists` flag or consume public revision 1. `GET /credential-vault` still returns not found until the caller's first POST; that POST creates revision 1 and transitions the decision snapshot to active (or active-empty for an intentionally empty vault). Startup installation and POST use the same mutation barrier: a delayed startup operation must never overwrite a caller-installed revision.

Deleting a vault commits an acknowledged empty tombstone before returning `204`. Public GET then returns not found, and a later POST can create a new vault. The internal decision epoch and runtime generation prevent confusion between separate public vault lifetimes.

`bootstrapping` denotes unknown state during initialization or recovery, not absence of caller action. On mitmdump restart, the surviving Go control plane reinstalls its authoritative snapshot. After Go/sidecar replacement, pause/resume, or fast-sandbox replay, missing local vault data alone is not proof of emptiness. The trusted recovery owner must restore the intended revision or explicitly confirm empty state for the new generation before readiness returns. A replay timeout or missing record must not silently install an empty snapshot. Deployments must retain that recovery intent outside the process; this OSEP adds no credential persistence. First creation and recovery are distinct lifecycle events, even when recovery uses a newly allocated Pod.

### Connection Transition Semantics

Let `covers_old(sni)` and `covers_new(sni)` be semantic HTTPS/443 coverage predicates, rather than raw selector-set subtraction. Replacing `*.example.com` with `api.example.com` keeps that exact host covered while uncovering `docs.example.com`.

**Newly covered hosts**

- Atomically install the new decision epoch before acknowledging the mutation.
- TLS decision admissions after cutover use the new coverage. A handshake admitted before cutover may finish opaque, even if it completes after ACK.
- Existing opaque connections remain opaque and uncredentialed. Clients must reconnect or recycle their connection pools to receive injection. There is no bounded wait until such a connection becomes credentialed.
- This has the same injection-availability limitation as HTTP/2 coalescing over an unbound-SNI connection. Neither case exposes a vault credential.
- Request-level binding selection on already decrypted connections still uses the current acknowledged revision.

**Newly uncovered connections (`covers_old(sni) && !covers_new(sni)`)**

- Atomically activate the new snapshot so no new request can receive a credential from the retired revision.
- Stop accepting new HTTP/1.1 requests or HTTP/2 streams on decrypted connections for removed hosts. In the approved experimental H2 integration, valid post-fence requests receive REFUSED_STREAM without origin processing; ordinary GOAWAY is delayed until admitted streams and local downstream and upstream output obligations finish. Then send one NO_ERROR GOAWAY and close. Deadline or invariant failure instead takes the abnormal-close path.
- A request is admitted when the system addon's `requestheaders` hook binds it to an immutable revision. For HTTP/2 this is per stream; for pipelined HTTP/1.1 it is per parsed request. Requests admitted before the cutover may finish under the old snapshot. New HTTP/2 streams and parsed HTTP/1.1 requests are rejected after the fence.
- Drain uses the operator-owned `OPENSANDBOX_EGRESS_REVISION_DRAIN_TIMEOUT_SECONDS` setting (default `30`, valid range `1..300`). At expiry the proxy force-closes the connection. HTTP/2 GOAWAY uses the greatest stream ID admitted before the cutover as `last_stream_id`.
- Acknowledge once the new-request fence is active. Subsequent connections use pass-through.

**Unchanged host set**

- Credential or path/method-only changes atomically replace the request-level snapshot without reconnecting TLS.
- Requests admitted before the cutover may finish under the old revision; new requests after acknowledgement use the new revision. Admission is the `requestheaders` hook's atomic binding of the request to an immutable revision, so an already admitted request may transmit a credential after the API acknowledges the new revision if upstream writes were queued or backpressured. Such requests use the same operator-owned 30-second drain bound and are force-closed at expiry. No request admitted after the cutover can use the retired revision. This is consistent with OSEP-0012's rule that mutation does not revoke a credential already attached to an in-flight request.

If the proxy definitively rejects the snapshot or required fence, the mutation fails and the API must not expose the candidate as current. This receiver result alone does not prove that local Policy-file or nft effects were reversed. The internal sidecar's Policy integration applies those effects before receiver installation; after successful nft application, even a definitive rejection requires sticky recovery and quarantine rather than a healthy rollback. An unconfirmed receiver outcome likewise cannot be described as retaining the previous active receiver revision.

#### Fast Sandbox HTTP/2 design for review

[#3204](https://github.com/opensandbox-group/OpenSandbox/issues/3204) extends the subject runtime from HTTP/1.1 to HTTP/2. The subject path currently rejects decrypted H2 traffic and its `h2_for` method has no adapter. Reuse the sidecar's transport mechanics with a subject-owned adapter. Keep HTTP/1.1 as the negotiated bound protocol until the subject implementation passes its release gates.

1. Bind H2 transport ownership to the exact client connection, registered subject and control/subject generations captured at TLS admission. Resolve the subject and registry from that transport on every stream. The connection can never adopt a new subject after address reuse. Missing or mismatched ownership closes the connection. Opaque connections retain the existing tracking for teardown and need no H2 credential state.
2. Admit each stream against the active immutable snapshot under the subject's existing admission fence. Validate the raw H2 authority, scheme and retained TLS destination identity before matching bindings. A stream's token pins its snapshot through header resolution and terminal I/O. Exchange lookup uses that token's subject and revision. A cross-authority stream is rejected, and unknown transport authority closes the connection. Never use a current IP-based credential lookup to repair an invalid admission.
3. On binding rotation, new streams use the newly acknowledged snapshot. Pin already-admitted streams to their previous revision for the existing drain bound. On removal of the connection's final matching host, fence new admissions and freeze the highest admitted stream ID before acknowledging the mutation. Refuse valid post-fence streams before they reach the origin. Send the final NO_ERROR GOAWAY once admitted streams and their local downstream and upstream output obligations finish. GOAWAY bounds must stay at or below the frozen stream ID. A deadline or transport invariant failure takes the abnormal-close path. Suspend, unload, known generation replacement and subprocess loss require unconditional teardown and transport cleanup before address reuse.
4. Charge per-subject and process limits for both tracked connections and admitted streams. Bound idle transfers, drain tasks, and output retained by the transport adapter within those limits. Reserve admission or reject before making upstream writes. Release capacity exactly once on stream completion, cancellation, disconnect or child exit. Rejecting one subject may not consume or release another subject's capacity.
5. Keep HTTP/1.1 and explicit `all` behavior as regression cases. Introduce operator-controlled H2 eligibility independently of the Vault setting and advertise H2 for a bound connection only when the transport implementation and budgets are active. An unknown operator mode or incompatible image combination fails at startup or provisioning.

Release evidence must identify the egress image, runtime deployment and negotiated protocol. Test concurrent same-SNI streams for independent subjects, authority rejection, cancellation and GOAWAY ordering, rotation/removal with slow in-flight streams, suspend/unload during drain, source address reuse and restart. Require a real HTTP/2 client to migrate new work while an older response remains in flight. Reuse the sidecar's advisory GOAWAY handling only after verifying that it preserves admitted work and permits client migration on the subject transport. A local proxy harness verifies transport behavior. Multi-subject integration also requires the real Fast Sandbox data plane to prove generation fencing and address reuse. Record any case that could not be exercised separately.

### Concurrency

Vault create/patch/delete, runtime policy mutation, always-rule changes that affect effective policy, fast-sandbox binding replay, and subject unload share one per-sandbox or per-subject mutation barrier. Candidate validation observes one consistent pair of effective policy and vault state.

The internal monotonic `decisionEpoch` serializes this composite state. Vault callers still use public `expectedRevision` only for vault content; policy callers use their existing policy API. Any accepted policy or always-rule change that affects the complete snapshot advances `decisionEpoch` inside the same barrier. Conflict responses return the current public vault revision when the request was a vault mutation; `decisionEpoch` remains internal.

`expectedRevision` retains its OSEP-0012 optimistic concurrency semantics. In credential-bound mode every `PATCH /credential-vault` request requires it, including credential-only changes; omission or mismatch returns a conflict before preparing the candidate. This makes retry after a lost response safe: either the original revision is still current and the patch can commit once, or the revision advanced and the retry conflicts. Create and delete retain their naturally checkable exists/not-found results. All writes remain serialized.

**Fast Sandbox Actions v1 enforcement boundary (first stage).** R17 is enforced at the proxy boundary. On the Actions v1 Fast Sandbox path the lifecycle server composes a public `PATCH` as `GET` → merge → `PUT` and fills an omitted caller `expectedRevision` from its own read before relaying (`server/opensandbox_server/services/fast_sandbox/vault.py`, `merge_mutation` and `relay_patch`), so egress cannot distinguish a caller-fenced `PATCH` from an unguarded one on that path. A retry after a lost response re-merges onto the current revision instead of conflicting. The per-sandbox relay lock and the read revision carried by the composed `PUT` still make concurrent writers conflict, but they do not provide caller-supplied fencing. End-to-end R17 enforcement on that path requires relay work outside the 1.2.2 unchanged-server boundary; until that work lands, the limitation must be documented rather than assumed away.

The fast-sandbox profile additionally fences every snapshot with the subject runtime generation. A delayed push, acknowledgement, or connection-close event from an old generation cannot affect the replacement subject.

### Failure Semantics

| Condition | Result in credential-bound mode |
|---|---|
| Authoritative active-empty snapshot | Pass through without decision-registry admission |
| SNI does not match a bound host | Pass through without decision-registry admission |
| Validated static pass-through selector match | Pass through; semantic overlap with a binding is rejected before activation |
| ECH hides the actual SNI | Pass through as opaque TLS; no credential injection |
| No SNI | Preserve current secure no-SNI pass-through behavior; no credential injection |
| Decrypted-connection registry budget reached | Immediately close the newly accepted bound TCP connection before TLS termination; no hang or opaque fallback. Unbound pass-through remains available |
| Prepare/install failure before commit | Reject the candidate; keep the prior installed snapshot. If no snapshot is installed, deny |
| Commit readback timeout or lost acknowledgement | Enter `CREDENTIAL_REVISION_INDETERMINATE`; reject vault reads/writes until active-tuple readback reconciles the outcome |
| Unknown fast-sandbox source identity | Deny and emit a bounded dispatch-miss signal |
| Snapshot revision/generation mismatch | Deny until reconciled |
| Candidate install or connection fence failure | Reject mutation; retain prior acknowledged revision |
| Sidecar restart or subject rebind before replay | For a known identity, early ECH/no-SNI/static-ignore pass-through remains; all other SNI-bearing TLS is denied until replay |
| Go control-plane incarnation disappears | Discard generation-bound snapshot after the liveness bound, enter bootstrapping deny, and restart |

This proposal depends on the fail-closed active-vault lookup and destination- identity invariants tracked by the related work above. It must not be implemented by returning pass-through on every lookup exception or by trusting HTTP authority independently of SNI/original destination.

#### Plaintext HTTP destination evidence

An explicit HTTP binding on Fast Sandbox also needs the transparent connection's original destination on port 80. The DNS proxy can retain the positive address records it delivered for the exact queried hostname under a subject's registration and effective decision revision. It follows up to 16 CNAME links, uses the shortest TTL across the chain and terminal RRset, and caps each observation at five minutes. A replacement RRset withdraws omitted addresses. A negative answer for the name withdraws both address families. Local synthetic answers and infrastructure-only lookups do not establish an HTTP origin.

At connection acceptance, pin the original address to an already observed, unexpired and unambiguous name. Each credentialed request must still match that pin, the strictly parsed HTTP authority and the current subject revision and binding. Revoke the evidence scope when its owner or decision changes. Overlapping names at one address suspend authorization until the ambiguous evidence expires. Each scope holds at most 128 addresses. Exhausting this budget invalidates existing pins and suspends authorization until discarded evidence expires.

Fast Sandbox selects a DNS evidence scope only for an acknowledged credential-bound snapshot with an explicit HTTP binding. It checks the live source attachment, registration, decision and effective network policy before giving that scope to the DNS query. Replacing the child, retiring the subject, publishing a new decision or applying an always-rule overlay revokes earlier scopes. When a control-plane writer prevents these checks, DNS still answers normally. A delivered answer can withdraw an earlier address or mark a shared address ambiguous. A new grant requires a subsequent answer under a confirmed scope.

In Fast Sandbox credential-bound mode, the launched mitmdump process can check this association on the private Linux Unix socket. The check requires the kernel-reported peer PID, the current session token, and the exact acknowledged revision for the source attachment. The supplied connection accept timestamp uses the same Linux time namespace and must fall after the first delivered grant in an uninterrupted DNS association. The DNS writer timestamps the grant as soon as the reply write returns successfully. To use a new grant, a connection accepted before or at that timestamp must reconnect, even if the DNS reply already reached the client. A fresh answer after expiry or withdrawal cannot qualify an older connection. If a policy, metadata or DNS reply writer prevents verification, the socket returns `503`. The caller can retry using the same original accept timestamp. A settled denial returns `403`. Enabling HTTP credential injection also requires connection ownership, original-destination capture and per-request admission in the transparent proxy. Plain HTTP provides no server authentication.

### Sidecar and Fast Sandbox Profiles

The sidecar profile owns one decision snapshot and one connection registry.

The fast-sandbox profile owns one snapshot per subject. Client source IP is only the dispatch key into a fenced subject identity; it is not the durable identity. The same SNI may decrypt for subject A and pass through for subject B when only subject A has a matching binding. Subject registration starts deny-first, subject unload removes its snapshot and closes its tracked connections, and a new runtime generation never inherits the old subject's cache. Teardown must also terminate opaque transports using mitmproxy's existing connection ownership or network attachment teardown before source identity is reused. Removing the extra host-add registry does not authorize cross-generation transport reuse.

The decision registry contains only live decrypted connections, including those draining after binding removal. Opaque traffic retains normal mitmproxy transport state but no extra SNI index, revision membership, or host-add scan. Remove entries on close; never evict a live decrypted entry to admit another.

Replace the fixed 65,536/1,024 ceilings with operator-configured finite process and per-subject budgets. Both may be raised or lowered within the provisioned memory budget. Before selecting release defaults, benchmarks must measure incremental bytes per entry, peak handshake/drain overhead, expected bound connections per subject, and process memory headroom. The global budget must cover the intended concurrency: 4,096 subjects at 32 bound connections require at least 131,072 entries plus measured headroom. Any oversubscription must be explicit; a per-subject limit is not a reserved allocation.

On exhaustion, immediately close a new bound connection before TLS termination; the client observes connection termination, not an indefinite timeout. Existing tracked connections and new opaque connections continue. Emit `registry_exhausted`, occupancy, and configured-budget metrics using bounded labels. Sustained exhaustion is a paging-worthy bound-HTTPS availability signal; operators increase provisioned budget or reduce workload concurrency. Limits and defaults are deployment controls, not a new sandbox-user API.

#### Fast Sandbox integration contract

Subject identity, lifecycle, and Vault persistence are owned by OSEP-0022, with separate [legacy Actions v1 lifecycle](0022-multi-sandbox-egress-control-plane.md#lifecycle-and-fail-closed-guarantee) and [strict ownership domain (Actions v2)](0022-multi-sandbox-egress-control-plane.md#strict-ownership-domain-actions-v2) contracts. The first credential-bound Fast Sandbox stage guarantees only the Actions v1 domain. It adds no Actions v2 guarantees and must preserve existing v2 tests. This OSEP consumes the applicable subject fence for decision installation and TLS admission; neither source IP nor the revision receiver becomes an owner authority.

**Foundation history:** B0–B2 and B3a merged through [#2586](https://github.com/opensandbox-group/OpenSandbox/pull/2586), [#2589](https://github.com/opensandbox-group/OpenSandbox/pull/2589), [#2609](https://github.com/opensandbox-group/OpenSandbox/pull/2609), [#2634](https://github.com/opensandbox-group/OpenSandbox/pull/2634), [#2649](https://github.com/opensandbox-group/OpenSandbox/pull/2649), [#2666](https://github.com/opensandbox-group/OpenSandbox/pull/2666), and [#2708](https://github.com/opensandbox-group/OpenSandbox/pull/2708): subject sessions, lifecycle wiring, decision snapshot production, exact acknowledgement/readiness, and TLS identity dispatch are present. B3b-1, handshake admission and dual budgets, subsequently merged in [#2737](https://github.com/opensandbox-group/OpenSandbox/pull/2737). Live HTTP/1.1 admission, transitions, teardown and restart tests subsequently merged in [#2794](https://github.com/opensandbox-group/OpenSandbox/pull/2794), [#2836](https://github.com/opensandbox-group/OpenSandbox/pull/2836), [#2841](https://github.com/opensandbox-group/OpenSandbox/pull/2841), [#2886](https://github.com/opensandbox-group/OpenSandbox/pull/2886), [#2888](https://github.com/opensandbox-group/OpenSandbox/pull/2888), and [#2906](https://github.com/opensandbox-group/OpenSandbox/pull/2906). These establish the staged HTTP/1.1 implementation, not complete R4/R9 parity or v1 recovery authority. The B1 descriptions below retain their increment-specific boundaries; B2 supersedes installation-only readiness limitations, while Register alone still does not install a snapshot.

**Subject identity.** B1 must derive the target in Go from the existing registered fence, using this exact encoding:

```text
SubjectKey = string(subject.FromSandboxUID(uid)) = "s-" + uid
fenceJSON = encoding/json.Marshal([2]string{runtimeInstanceId, attachmentId})
SubjectGeneration = lowercase_hex(SHA-256(UTF8("fsb-subject-generation/v1:") || fenceJSON))
```

`fenceJSON` is the byte output of Go `encoding/json` for the two-element string array in that order, with no extra whitespace or trailing newline; Go `encoding/json.Marshal`'s default escaping applies, including escaping `<`, `>`, `&`, U+2028, and U+2029. Concatenate the prefix bytes and JSON bytes before hashing. The result is exactly 64 lowercase hexadecimal characters. `SubjectKey` must be nonempty valid UTF-8 and at most 256 Unicode code points (including `s-`); the generation fits the IPC limit of 128 code points. Go computes the generation; Python validates the transported identity format without independently deriving it from a fence. Neither the source IP nor `specGeneration` participates. A change in either fence field changes the encoded identity; strict-domain same-UID rebind remains forbidden by 0022. Legacy rebind uses a new generation and never transfers the old installation. This mapping relies on the platform's fence uniqueness; it does not authorize fence reuse or replace exact-owner validation.

**Child session and replay.** Each mitmdump child launch must receive a fresh random `controlGeneration` and a fresh authenticated process session. A child restart invalidates all old process-generation installations even when subject fences are unchanged. After the existing restart publication seam, the single lifecycle worker switches to a new client/control generation, enumerates the currently registered subjects and records Register replay under `s.mu`. Later SET intents follow replay in the same FIFO. Before sending, the worker rechecks the target against the current fence and drops stale intents; old-generation Unload targets must remain distinguishable from successor Register targets. This is process-local reconstruction for B1, not durable replay of decision snapshots. Subject-mode session/launch variants must preserve the existing sidecar `ProcessSession` and `revisionLaunchOwner` semantics.

**Lifecycle intent and lock boundaries.** B1b must record intents under `s.mu` at existing state transitions, rather than call the lifecycle client from apply functions:

| Transition | Intent registration point |
|------------|---------------------------|
| `applySetBinding` | Register only after `RegisterAndEnforce` succeeds with deny-first enforcement and the fence is published |
| `applyRemoveBinding` | Unload only on the branch that actually completed `unloadEnforcement` and `reg.Unregister`; the three early-success branches (pending-rebind fence mismatch, registered-fence mismatch, already unregistered) record no intent |
| `subjectRebind` | Record Unload for the old fence encoded as the old target before Register for the successor; do not derive the Unload target from the new fence |
| `takeoverStaleSubject` | Capture evicted victims through the existing `victims` collection and defer intent registration until outside the registry callback; unload the victim generation before registering the successor |
| Child restart | After publication, record Register replay of the current registered set as described above |

One drain worker is the sole goroutine that owns `SubjectLifecycleClient`. It consumes the FIFO with an independent deadline for each command. It sends without holding `s.mu`, `policyCommitMu`, an owner stripe, or `actionGate`; handlers and the action gate never wait for `client.mu`, including through `Pending()`. Result recording takes `s.mu` and revalidates the fence, with only the `client.mu` → `s.mu` lock direction permitted. Slow IPC must not block any subject's SET/REMOVE/hooks or Vault/Policy relay. Registry callbacks must not acquire `s.mu` or send IPC.

**B1 failure and readiness contract.** An indeterminate result retains the exact frozen command; the worker must Reconcile that command before allocating another lifecycle sequence, leaving later intents queued. Confirmed failures such as `subject_conflict`, `subject_failed`, and `subject_capacity_exhausted` consume their sequence, record a bounded degraded status/log outcome, and are not automatically retried in B1. Receiver/egress divergence is tolerated only for this installation-only observation stage: subject admission stays disabled, traffic remains in `all` mode, and IPC degradation alone must not block the runtime-ready or data-plane-ready hooks, and must not set the actions status `Ready` field to false. Existing readiness failures retain their effects. A new child rebuilds receiver registration from the current set. B2 must introduce repair and the acknowledged-empty readiness gate before credential-bound admission can satisfy R4; B1 readiness is not that guarantee.

**Internal handoff (historical B1 foundation).** B1 used the `fast-sandbox` profile with `OPENSANDBOX_EGRESS_EXPERIMENTAL_REVISION_RUNTIME=true`; false or unset preserved legacy traffic behavior only in that foundation. The current Fast Sandbox default and per-Pool opt-out use the confirmed `OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE` contract under Resolved integration questions below. That contract supersedes the B1 gate behavior; the sidecar gate is unchanged. Go passes a subject-mode discriminator and the following internal resource envelope to the child:

| Internal field | Value source |
|----------------|--------------|
| `max_subjects` | Reuse an existing Fast Sandbox subject-capacity constant if present; otherwise define an internal constant of 4096 |
| `max_snapshot_bytes` | Reuse the sidecar's internal `defaultRevisionMaxSnapshotSize` (currently `8 << 20` bytes) |
| `retained_payload_budget` | `2 × max_subjects × max_snapshot_bytes`, with overflow checks and the Python constructor's envelope constraints satisfied |

These are process handoff fields derived from Go constants, not environment knobs or sandbox-user settings. B1a loads the authenticated subject IPC server and `SubjectRevisionOwner` through a subject-mode addon/session variant, without live TLS admission. The single-subject sidecar handoff remains separate. Installation resource bounds do not establish live connection-budget defaults or override the transport-budget requirements above.

**Integration increments and acceptance.** These Fast Sandbox increments refine the existing phased plan; they do not replace it or expose the public lifecycle option early. The table preserves the original increment breakdown and 1.2.2 planning targets; current default-on acceptance and release-train status are recorded in Phase 4c below:

| Increment | Deliverable and acceptance boundary | R4 / R9 relationship | Target release |
|-----------|-------------------------------------|-----------------------|----------------|
| B0 | Ownership and integration contract; merged | Defines boundaries; no runtime acceptance | Foundation merged; 1.2.2 rollout |
| B1a | Subject-mode child session, internal handoff, installation receiver, `controlGeneration`, and restart generation change; merged | Installation foundation only; no admission or R4/R9 parity | Foundation merged; 1.2.2 rollout |
| B1b | Single drain worker and transition/replay wiring with exact targets, rebind/takeover isolation, Reconcile ordering, degraded status and slow-IPC lock boundaries; merged | Known/uninstalled lifecycle only; Register is not an empty-snapshot acknowledgement | Foundation merged; 1.2.2 rollout |
| B2 | First-create and per-subject Vault/Policy decision snapshots, repair, and exact acknowledgement-based readiness; merged | Establishes the empty-before-ready prerequisite in R4, not live TLS acceptance | Foundation merged; 1.2.2 rollout |
| B3a | Fenced TLS identity dispatch and suspension of non-authoritative subjects; merged | Dispatch foundation for R4; no handshake admission or complete R9 parity | Foundation merged; 1.2.2 rollout |
| B3b-1 | Handshake admission and process/per-subject dual budgets; merged in #2737 | Bounds known-identity decrypt admission and unknown-identity deny; not request injection or full transport ownership | 1.2.2 target |
| B3b follow-up | Live HTTP/1.1 request admission, injection, and revision transitions; decrypted connections do not negotiate h2 | Completes the first-stage protocol scope; HTTP/2 parity remains deferred | 1.2.2 target |
| B4 | Transport ownership and teardown, including tracked and opaque transports before identity reuse | Required cross-generation connection isolation for the Actions v1 HTTP/1.1 stage | 1.2.2 target |
| B5 | Recovery and replay of authoritative decision state across restart | Required replay safety for R4/R9 within the Actions v1 first-stage scope | 1.2.2 target |
| B6 | Real shared-launcher, multi-subject HTTP/1.1 TLS/rebind/recovery E2E and rollout acceptance | Required runtime evidence; installation tests alone cannot close first-stage R4/R9 acceptance | Original 1.2.2 target; default-on acceptance recorded in Phase 4c |
| Follow-up parity | Fast Sandbox HTTP/2, public Pod sandbox (sidecar) enablement, and Actions v2 integration | Separate later acceptance; no new v2 guarantee in the first stage | After Phase 4c; exact releases to be confirmed |

**Resolved integration questions.** Effective mode is an operator-owned Pool/profile-level setting, not a per-sandbox API field. The confirmed switch is `OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE`: absent selects `credential-bound` for the Fast Sandbox profile; explicit `credential-bound` selects the same mode; explicit `all` is the per-Pool opt-out. Empty, whitespace and unknown values fail startup. Explicit `all` conflicts with either `OPENSANDBOX_EGRESS_EXPERIMENTAL_REVISION_RUNTIME` or `OPENSANDBOX_EGRESS_EXPERIMENTAL_FSB_TLS_ADMISSION` enabled; default or explicit credential-bound conflicts with either legacy gate explicitly disabled. Remove the legacy gates when migrating. The sidecar default is unchanged. The first stage supports only Actions v1; Actions v2 integration is later work and its existing tests must continue to pass. New and old Pods may coexist during rolling upgrades, and cross-Pod resume may select the destination Pod's mode for a new runtime generation. This is expected rollout behavior, not a promise of mode persistence in snapshots.

**Open integration questions.** Remaining trusted loss/unknown recovery inputs require confirmation; a missing Vault file or successful Register is insufficient proof of authoritative empty state. Shared-live HTTP/1.1 E2E evidence is recorded under Phase 4c; it does not close the Actions v1 missing/stale-vault recovery limitation or establish full R9 parity. Exchange support landed in [#2930](https://github.com/opensandbox-group/OpenSandbox/pull/2930), configured-mode checks in [#3069](https://github.com/opensandbox-group/OpenSandbox/pull/3069), and sidecar live-exchange admission and real-image tests in [#3079](https://github.com/opensandbox-group/OpenSandbox/pull/3079) and [#3102](https://github.com/opensandbox-group/OpenSandbox/pull/3102). These changes do not establish Actions v2 integration or full R9 parity. Caller-supplied `expectedRevision` fencing on the Actions v1 public `PATCH` relay remains subject to the documented enforcement boundary above; the historical 1.2.2 target does not establish end-to-end R17 enforcement.

### SNI, ECH, and Destination Identity

Credential-bound selection requires visible SNI. No-SNI connections keep the existing pass-through behavior and cannot receive Credential Vault injection. If the ClientHello advertises ECH and the actual service name is unavailable, the outer SNI is not used as a binding host. The connection is treated as opaque and cannot receive credentials in the initial design. Operators that require Credential Vault for a destination must ensure its client exposes usable SNI.

SNI is only a decryption hint. Before injection, the proxy must bind the HTTP authority to the verified upstream destination and reject destination confusion. The credential-bound implementation therefore depends on completing the existing destination-identity hardening; it must not expand trust in the client-controlled `Host` header.

HTTP/2 origin coalescing cannot be detected on an opaque connection. If a client opens TLS with an unbound SNI and later sends a request for a bound authority over that connection, the request stays opaque and receives no credential. On a decrypted connection, the addon rejects an authority that is not consistent with the verified connection destination/SNI, even when the certificate covers both names. Clients that require injection must open the connection with the credential-bound host as SNI.

User-facing guides and SDK examples must make the connection-pool behavior explicit: install bindings before starting credential-dependent requests, and reconnect or recycle the relevant connection pool after adding a binding for a previously unbound host. A new HTTP/2 stream on an existing opaque TLS connection is not a new TLS connection and cannot receive injection. Binding acknowledgement does not imply that existing pooled connections are credentialed.

IP-literal credential binding remains invalid. DNS and nftables policy remain the network-reachability authority, including for pass-through traffic.

### Security and Privacy Model

This mode reduces the plaintext visible to the trusted egress proxy and its operator-controlled addons. It does not make the egress sidecar untrusted, hide destinations from network policy, or provide end-to-end TLS for bound hosts.

For unbound HTTPS, HTTP inspection addons cannot read headers, URL paths, or bodies, perform content-based data loss prevention (DLP), or generate request/response-level application audit records. DNS and network-policy enforcement remain in place, but network metadata and TLS-decision telemetry do not replace application-level inspection or auditing. Documentation must distinguish this intentional loss of visibility from an addon malfunction.

After Fast Sandbox becomes default-on, unbound HTTPS is no longer visible to operator addons or application auditing; Pools requiring full inspection within the existing interception scope must use the per-Pool opt-out to retain `all`. Deployments that require such inspection must enforce the operator-owned Pool/profile setting; any future public-field design would also need a trusted platform admission restriction. The caller-selected enum alone is not an enforcement mechanism for an operator's mandatory inspection policy. The implementation documentation must identify how each supported deployment enforces that restriction before recommending it for this purpose.

`all` remains subject to its interception scope and protocol support; it does not guarantee universal coverage of no-SNI, ECH, QUIC, or explicitly bypassed traffic. Operators must evaluate these exceptions against their inspection requirements. This OSEP does not add a DLP engine or fill those coverage gaps.

Security invariants:

- A pass-through decision never exposes HTTP headers or bodies to addons and never injects credentials.
- A decrypt decision does not authorize injection; the full request binding selection still applies. Exact-host precedence remains unchanged, and an unresolved multiple-binding match fails closed.
- Without an installed authoritative snapshot, operational uncertainty denies instead of selecting dynamic pass-through or reverting to intercept-all. A failed update keeps the last installed snapshot; a post-commit indeterminate result blocks all snapshot-affecting mutations and vault reads/writes until readback reconciles it. Teardown remains unconditional.
- Static operator pass-through and dynamic credential binding cannot overlap.
- Candidate revisions, retired revisions, and connection registries contain no plaintext credentials beyond the existing active vault requirements.
- Sandbox users cannot set the mode through egress environment variables or load untrusted addons into credential-enabled runtimes.

### Observability

The `opensandbox/egress` meter exports the following instruments. Names and semantics follow [`metrics.go`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/pkg/telemetry/metrics.go), [`tls_admission.go`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/pkg/telemetry/tls_admission.go), and [`credential_transitions.go`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/pkg/telemetry/credential_transitions.go).

| Metric | Instrument / unit | Attributes beyond shared attributes | Actual observation |
|---|---|---|---|
| `egress.mitm.tls.connections_total` | Counter | `mode=credential-bound`, `decision`, `reason` | Final ClientHello admission decisions: `decrypt`, `passthrough`, or `deny`; not successful handshakes, HTTP requests, or unique transport lifetimes |
| `egress.mitm.tls.active_connections` | Gauge / `{connection}` | `profile=fast-sandbox`, `state=active\|draining` | Occupied TLS admission slots sampled about every five seconds. The states sum to shared process occupancy. Their split is approximate during churn. Child exit resets both states to zero. |
| `egress.mitm.tls.registry.occupancy` | Histogram / `{slot}` | `profile=fast-sandbox`, `scope=process\|subject` | Occupied decrypted-connection slots at admission/release observations; subject observations are pooled samples, not an aggregate gauge |
| `egress.mitm.tls.registry.configured_budget` | Histogram / `{slot}` | `profile=fast-sandbox`, `scope=process\|subject` | Configured limit at each corresponding observation; per-subject capacity is not reserved |
| `egress.credential_vault.transitions_total` | Counter | `transition`, `result` | Completed Fast Sandbox credential-bound worker calls: lifecycle command, snapshot Apply, or Reconcile; retries and reconciles count separately |
| `egress.credential_vault.transition.duration` | Histogram / `s` | `transition`, `result` | Elapsed seconds for the same worker call, excluding FIFO queueing and retry delay; not end-to-end mutation ACK or drain latency |

The previously proposed `egress.mitm.registry.entries` / `egress.mitm.registry.capacity` names are not exported; the slot histograms above are the implemented registry observations, not time-weighted occupancy or RSS.

TLS decision/reason pairs are closed: decrypt accepts `binding_host`; passthrough accepts `ech`, `no_sni`, `static_ignore`, `no_binding_host`; deny accepts `unknown_identity`, `invalid_sni`, `snapshot_missing`, `generation_mismatch`, `invalid_input`, `non_canonical_port`, `registry_exhausted`, `admission_disabled`, `ssl_insecure`, `malformed_extensions`. Registry `profile` is fixed to `fast-sandbox` and `scope` to `process` or `subject`. Transitions are `register`, `install`, `suspend`, `unload`, `replay`; results are `ok`, `rejected`, `indeterminate`, `failed`. Out-of-set transition/result inputs become `unknown`, never caller-provided label text. These are worker operations, not host-add/remove or credential-only business-operation labels.

TLS admission and budget samples arrive through best-effort addon log events parsed by [`launch.go`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/pkg/mitmproxy/launch.go); closed labels do not authenticate that source. A new handshake admission on an existing transport is another decision; later HTTP requests/streams do not increment the TLS counter. A decrypt admission can still fail later. Slot observations retain no subject identity. The [`subject worker`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/fastsandbox_subject_worker.go) records transitions only for the current credential-bound child epoch; stale/cancelled results may be omitted. All these metrics are best-effort observations, not evidence of isolation, transport drain, credential injection, or revision ACK correctness, and are not standalone security or paging evidence.

These instruments append the existing `egressSharedAttrs()`: `sandbox_id` from the sandbox environment when present, plus configured shared extra attributes. Thus the closed feature labels do not mean every exported attribute is free of sandbox attribution. Do not add hostnames, paths, credential names/values, raw errors or subject UIDs to feature labels; operators must also keep shared extra attributes bounded and free of secrets.

Structured logs may include revision, bounded decision/reason, and the existing sandbox attribution. Host logging follows the existing egress privacy policy and must never include credentials or rendered headers. A dry-run mode may compare `all` with the would-be credential-bound decision using counters only; it does not change traffic.

### Phased Implementation

1. **Decision telemetry and red tests**: add fail-closed tests distinguishing authoritative empty from lookup failure, dry-run counters while traffic uses `all`, shared host matching, and destination-identity prerequisites.
2. **Immutable revision acknowledgement**: replace time-only cache correctness with explicit snapshot installation/invalidation, serialize policy/Vault changes, and fence runtime generations.
3. **Opt-in sidecar mode for HTTPS/443**: keep the internal experimental gate, implement ClientHello selection and HTTP/1.1 transitions, and do not accept a public lifecycle field.
4. **Staged profile rollout**:
   1. **Phase 4a — sidecar HTTP/2 (completed within the internal experiment)**: preserve the existing experimental admission and bounded-drain boundary; this is not public enablement or a claim of unrestricted client/Linux acceptance.
   2. **Phase 4b — Fast Sandbox HTTP/1.1 experimental opt-in (implementation complete; historical 1.2.2 target)**: admission [#2794](https://github.com/opensandbox-group/OpenSandbox/pull/2794), transitions [#2836](https://github.com/opensandbox-group/OpenSandbox/pull/2836), teardown [#2841](https://github.com/opensandbox-group/OpenSandbox/pull/2841), startup validation [#2797](https://github.com/opensandbox-group/OpenSandbox/pull/2797), readiness [#2922](https://github.com/opensandbox-group/OpenSandbox/pull/2922), and the R6/R7 evidence below are merged. R8 was split from closed [#2924](https://github.com/opensandbox-group/OpenSandbox/pull/2924) into merged budget change [#3053](https://github.com/opensandbox-group/OpenSandbox/pull/3053), benchmark framework [#3054](https://github.com/opensandbox-group/OpenSandbox/pull/3054), memory/CPU measurements [#3062](https://github.com/opensandbox-group/OpenSandbox/pull/3062), and report [#3066](https://github.com/opensandbox-group/OpenSandbox/pull/3066). Transition telemetry [#2838](https://github.com/opensandbox-group/OpenSandbox/pull/2838) and operator guidance [#2910](https://github.com/opensandbox-group/OpenSandbox/pull/2910) are merged. The stage covers Actions v1 and HTTP/1.1, with the recorded v1 recovery limitations; it does not negotiate h2 on decrypted connections or expose a public mode field. The 1.2.2 target and anticipated upgrade-trial date were planning history, not release or deployment evidence.
   3. **Phase 4c — Fast Sandbox default-on (implementation complete, 1.3.0 release-candidate train)**: [#3109](https://github.com/opensandbox-group/OpenSandbox/pull/3109) implements requirement R1 with credential-bound as the Fast Sandbox default and explicit `all` as the per-Pool opt-out, following the exchange and configured-mode fixes listed above. This supersedes the 1.2.3 target; the current [Fast Sandbox chart metadata](https://github.com/opensandbox-group/OpenSandbox/blob/main/manifests/charts/fast-sandbox/Chart.yaml) uses `1.3.0-rc.4`, but the first published egress image containing this change is not yet recorded. Final-head evidence is [KVM run 45931304340 / job 140284351063](https://github.com/opensandbox-group/OpenSandbox/actions/runs/45931304340/job/140284351063), head `2eaba2a76e4f9fdca7b91369733e599f8317f218`: unset-default native and overlaybd HTTP/1.1 verification, SDK default 8 passed, idle-pause 1 passed, then explicit `all` fallback with SDK 3 passed / 5 deselected. Both native and overlaybd reported AC6 source-IP reuse `NOT_RUN` because qualifying reuse on the same Fastlet Pod was not observed within four create/kill attempts. Benchmark steps were skipped. The switch recreated the SandboxPool and its Pods in the same KVM environment; this is mode-switch acceptance, not rolling-upgrade validation. The earlier [run 45606287765](https://github.com/opensandbox-group/OpenSandbox/actions/runs/45606287765/job/139178185805) at head `7b013b293` recorded native AC6 PASS and overlaybd AC6 NOT_RUN, but that PASS is not valid source-reuse evidence: the verifier compared the guest address before SNAT, which was `172.30.0.3` for every sandbox in the recorded logs, so it established only placement on the same Fastlet Pod. No recorded KVM run establishes AC6 reuse. Existing [performance measurements](../benchmark/egress-credential-bound-interception-report.md) compare interception modes; no R11 benchmark rerun or ACK-specific measurement is claimed. The [operator migration guide](../docs/guides/credential-vault.md#enabling-and-rolling-back-credential-bound-operators) and [mixed-Pool and audit-visibility boundaries](../docs/architecture/fast-sandbox/networking.md#interception-mode) provide rollout communication. This completes the staged default-on implementation, not public sidecar enablement, HTTP/2 or Actions v2 parity, a production deployment, or the entire OSEP.
   4. **Phase 4d — Fast Sandbox HTTP/2 (later release, [#3204](https://github.com/opensandbox-group/OpenSandbox/issues/3204))**: add and accept the per-stream admission, GOAWAY/drain, and multi-subject protocol-parity contract; exact release remains to be confirmed.
   5. **Phase 4e — public Pod sandbox (sidecar) enablement (separate design, [#3205](https://github.com/opensandbox-group/OpenSandbox/issues/3205))**: retain the current sidecar gate and behavior until that design is accepted. Actions v2 strict-domain integration is tracked separately in [#3206](https://github.com/opensandbox-group/OpenSandbox/issues/3206), with no new v2 guarantees in the first Fast Sandbox stage.
5. **Broader port support and graduation**: evaluate extra TLS ports only after binding matching supports them; graduation beyond the staged Fast Sandbox defaults requires its own compatibility and acceptance evidence.
6. **Post-feature configuration consolidation**: after core behavior and profile parity, consolidate complex static operator configuration into egress-owned files or custom images. Do not automatically expose it through the lifecycle server or SDKs. Define compatibility, conflicts, deprecation, and fail-closed migration before replacing environment variables; file formats, locations, and handoff mechanisms remain follow-up decisions.

## Test Plan

The public-field/server/SDK cases below remain future-design tests and do not gate the operator-owned Fast Sandbox first stage. HTTP/2 cases apply to the existing sidecar experiment and later Fast Sandbox HTTP/2 acceptance; first-stage Fast Sandbox acceptance covers Actions v1 and HTTP/1.1 only. This rollout adds no Actions v2 guarantees and must preserve existing v2 tests.

### Implemented Evidence and Limits

The following maps merged evidence to the implemented stage. The normative tests after this table retain future scope; they are not a checklist of completed public server/SDK or Fast Sandbox HTTP/2 acceptance. Source inspection for this status update does not rerun any runtime tests.

| Layer | Merged work and current test source | Evidence boundary |
|---|---|---|
| Component / real Unix IPC | R6 [#2888](https://github.com/opensandbox-group/OpenSandbox/pull/2888), [#2906](https://github.com/opensandbox-group/OpenSandbox/pull/2906); [`fastsandbox_subject_recovery_test.go`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/fastsandbox_subject_recovery_test.go) | Two-subject generation windows, stale replay/rebind, reopened persisted stores and control-plane reconstruction. `TestFastSandboxSubjectRecoveryVaultHistoryDifferential` records missing/stale v1 Vault recovery as active-empty, a compatibility limitation, not fail-closed success. Unreadable/known-unknown rejection is distinct. No kernel/KVM proof. |
| Real mitmdump / loopback TLS | R6 deny close [#2886](https://github.com/opensandbox-group/OpenSandbox/pull/2886) and restart coverage [#2888](https://github.com/opensandbox-group/OpenSandbox/pull/2888); [`test_subject_recovery_runtime.py`](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/tests/test_subject_recovery_runtime.py) | Actual child generation change, explicit CONNECT probes with both trust roots, EOF/reset instead of timeout, no origin request on denial, A/B isolation after reinstall, ECH/no-SNI opaque exceptions. This is not transparent Linux interception or a full egress restart. |
| Real KVM / transparent interception | R7 [#2850](https://github.com/opensandbox-group/OpenSandbox/pull/2850), [#2876](https://github.com/opensandbox-group/OpenSandbox/pull/2876), [#2881](https://github.com/opensandbox-group/OpenSandbox/pull/2881), then R11 [#3109](https://github.com/opensandbox-group/OpenSandbox/pull/3109); [`credential-bound.sh`](https://github.com/opensandbox-group/OpenSandbox/blob/main/scripts/fast-sandbox-env/verify/credential-bound.sh) | Final R11 run linked in Phase 4c covers passthrough, same-Pod A-bound/B-unbound, host add with held opaque connection, rotation/removal fences, mitmdump and egress restarts, network deny and log scan. Native and overlaybd AC6 are both NOT_RUN; bench skipped. SDK checks do not establish a new public mode field. |

Actions v2 strict ownership/recovery tests belong to their separate contract and cannot substitute for the Actions v1 missing/stale-file recovery authority gap. Neither restart recovery of retained files nor successful Register proves authoritative absence after loss.

### Unit Tests

- Exact, wildcard, trailing-dot, case, and IDNA SNI matching share Credential Vault normalization.
- `all` mode preserves current decisions.
- A legacy create response with no effective mode causes an explicit SDK error containing the created sandbox ID; mismatched/unknown modes also fail.
- The server echoes only the mode confirmed by the runtime, never the request.
- Cleanup success and failure preserve the mismatch result and resource identity.
- Unknown request fields are rejected by capable servers; omitted mode retains `all`. Test the previously tolerated-extra-field compatibility change.
- Credential-bound active-empty and unbound SNI select pass-through.
- First-create auto-empty leaves the public vault absent and first POST creates revision 1. Serialize startup/POST races so startup cannot overwrite a vault.
- ECH is detected before outer-SNI matching and selects opaque pass-through.
- Bound SNI selects decryption, then still requires a full HTTP binding match.
- HTTP-only bindings do not add hosts to `tlsBindingHostSelectors`.
- Exact/exact, exact/wildcard, wildcard/exact, and wildcard/wildcard overlap checks reject every intersecting binding revision.
- Static exact `api.example.com` rejects binding wildcard `*.example.com`; the inverse combination and nested wildcard suffixes are covered as regressions.
- Credential-bound startup and option updates reject non-empty `ignore_hosts` and `allow_hosts`; startup accepts the canonical typed pass-through list. Static bypass requires actual destination port 443, preserves HTTP/80, and never grants an exception to network policy.
- Missing/bootstrapping state is distinct from an acknowledged empty revision, timeout, 5xx, malformed JSON, dispatch miss, and generation mismatch. Dynamic pass-through requires an installed snapshot with no matching TLS selector.
- Cache invalidation makes an acknowledged revision visible immediately.
- Prepare, commit, abort, and readback are idempotent; lost acknowledgement is resolved by active-revision readback.
- Indeterminate reconciliation blocks vault, policy, always-rule, and replay mutations while still permitting forced subject/sandbox teardown.
- Concurrent policy and vault mutations cannot commit an inconsistent pair.
- `expectedRevision` is required for every credential-bound PATCH and rejects stale mutations.
- Old fast-sandbox generations cannot install snapshots or close new-generation connections.
- Registry exhaustion immediately terminates new bound connections without evicting live entries or denying new unbound TLS.
- Telemetry uses only the documented bounded attributes.

### Integration Tests

- A newly ready sandbox that never creates a vault can immediately use HTTPS pass-through. A failed auto-empty install prevents readiness.
- First Vault POST succeeds after startup; recovery without confirmed intent remains not-ready and cannot replace a lost bound revision with empty state.

- An unbound HTTPS server with a certificate trusted by the sandbox succeeds without trusting the OpenSandbox CA and observes end-to-end TLS.
- A bound HTTPS server requires the OpenSandbox CA and receives the expected injected credential only on matching requests.
- Adding the first binding leaves an existing opaque connection uncredentialed; after ACK a fresh TLS decision decrypts and injects on matching requests. Test handshake-admission races across the cutover.
- Reuse an opaque HTTP/2 connection after host-add ACK: new streams remain uncredentialed, while reconnecting with bound SNI enables injection. Exercise the connection-pool recycling procedure documented in the SDK examples.
- With an inspection test addon, verify unbound HTTPS exposes no HTTP headers, paths, bodies, or request/response audit events in credential-bound mode. Compare with `all` for supported, non-bypassed TLS and verify network-policy denial still applies in both modes. Test the documented platform restriction against incompatible caller-selected modes where inspection is mandatory.
- Removing the final binding prevents new injection, drains HTTP/1.1 and HTTP/2 connections, and makes the next connection pass through.
- Credential-only replacement keeps the TLS connection but switches new requests to the acknowledged revision.
- Long-running requests admitted before cutover either finish within the drain window or are force-closed at the documented deadline.
- A pre-commit transition failure returns an error and leaves the prior revision active; a lost post-commit readback blocks vault APIs until reconciliation resolves the active tuple.
- Restart preserves early ECH/no-SNI/static-ignore pass-through but denies other SNI-bearing TLS until an active or explicit empty revision is replayed.
- No-SNI and ECH-hidden connections receive no credential injection.
- A bound HTTP/2 authority coalesced over an opaque connection receives no credential; a cross-authority request on a decrypted connection is rejected.

### E2E Tests

- Docker and Kubernetes sandboxes call one credential-bound model API and one unrelated pinned-CA public HTTPS endpoint in the same sandbox.
- Exercise new and legacy server responses through the existing create route. Verify mismatch detection and cleanup, and demonstrate that entrypoint traffic may precede detection so no pre-creation safety guarantee is claimed.
- The model API is decrypted and credentialed; the unrelated endpoint is pass-through and does not require the OpenSandbox CA.
- In fast-sandbox mode, the same destination decrypts for a subject with a binding and passes through for another subject without one.
- Runtime add, replace, delete, restart, subject unload/rebind, and replay preserve the revision and failure contracts.
- Egress network deny rules still block pass-through destinations.
- Logs, metrics, diagnostics, and API responses contain no credential value.

### Performance Tests

Implemented R8 measurements are in the [benchmark report](../benchmark/egress-credential-bound-interception-report.md), including M1–M4 and supplemental M3x/M5–M10 with their frozen versions and methods. They compare `all` interception with credential-bound decrypt/pass-through, not production acceptance. The report distinguishes measured data from derived mixed-traffic estimates: about 158–166 KB per held decrypted connection versus about 35 KB for opaque pass-through; the process/subject defaults are now 32768/32. Create-latency runs cannot isolate a small mode effect from variation; the interleaved result also has a wide confidence interval. M9 fully probed 2,048 synthetic subjects and stopped before the 4,096 tier; neither that tier nor 4,097 capacity rejection passed. Churn/burst/soak observations cover their recorded loads, not every workload. Microbenchmarks and fake-cluster verifier tests do not establish production behavior. Performance was not remeasured on the R11 final head. ACK-specific measurement is excluded by owner/maintainer agreement, was not run, and is not a new completion gate; deployment location adds no gate to this mode comparison.

The broader test targets below remain future coverage where not established by that report, including full subject scale, protocol parity and workload-specific churn:

- Compare TLS handshake latency and throughput for `all`, credential-bound decrypt, and credential-bound pass-through paths.
- Exercise at least 4,096 fast-sandbox subjects without unbounded per-host or per-source cache growth.
- Measure binding-revision transition latency with active HTTP/1.1 and HTTP/2 connections.
- Run sustained connect/close churn and burst storms for mostly unbound, mostly bound, and mixed traffic, including concurrent host-add/remove. Measure CPU, RSS, allocations, p95/p99 admission latency, registry cleanup, and rejection rates against `all`; verify unbound traffic creates no extra decision-registry entries and returns to baseline after churn.
- Publish per-entry memory measurements and validate global/per-subject budget arithmetic at the advertised fast-sandbox scale; test raised budgets and exhaustion.

## Remaining Scope

OSEP status remains `implementing`. Phase 4b/4c implementation completion does not authorize or complete these follow-ups:

- Fast Sandbox HTTP/2 admission, per-stream isolation and GOAWAY/drain: [#3204](https://github.com/opensandbox-group/OpenSandbox/issues/3204).
- Public Pod sidecar enablement and an operator-owned forced-decrypt host list: separate design in [#3205](https://github.com/opensandbox-group/OpenSandbox/issues/3205); no sidecar default or public SDK change is approved here.
- Actions v2 strict-domain credential-bound integration: [#3206](https://github.com/opensandbox-group/OpenSandbox/issues/3206). Existing v2 tests do not close v1 recovery limitations.
- Provenance-aware Actions v1 recovery authority for missing/stale Vault files and the public PATCH caller-fencing limitation described above.
- Exchange resolve/mutation contention [#2964](https://github.com/opensandbox-group/OpenSandbox/issues/2964): LuisQin01's [#2975](https://github.com/opensandbox-group/OpenSandbox/pull/2975) is open and non-draft as of 2026-11-29, not merged; this status update does not take it over.
- Additional TLS ports and broader graduation (Phase 5), configuration consolidation (Phase 6), unimplemented active-connection telemetry, and the remaining performance/protocol tests above. Any public mode configuration is server-level at most and requires separate design.

The linked issues track later work; their creation is not approval of a new behavior design.

## Drawbacks

- The proxy must maintain connection state and revision fences, which is more complex than time-based snapshot polling.
- A runtime binding addition does not upgrade existing opaque connections; pooled clients must reconnect to receive credentials.
- Host-level decryption remains broader than path- or method-level credential scope.
- Visible SNI is required; ECH and no-SNI traffic cannot use Credential Vault.
- Operators using custom addons lose L7 visibility for unbound hosts when they opt in.
- Bound hosts still require dynamic CA trust, so this reduces rather than eliminates CA integration work.

## Alternatives

### Keep Intercept-All

This is the simplest implementation and remains the sidecar default and Fast Sandbox opt-out, but it preserves the broad TLS decryption and CA compatibility cost that motivates this proposal.

### Generate Static `ignore_hosts`

Operators can already rebuild or mount a static mitmproxy configuration. It does not follow sandbox-local runtime mutations, cannot vary per fast-sandbox subject, and risks drift between the static list and the active vault. Arbitrary regex also has no sound intersection check against the binding wildcard language, so credential-bound mode requires migration to the analyzable selector list.

### Bypass mitmproxy in iptables or nftables

Routing only bound host IPs into mitmproxy would avoid even the pass-through proxy hop, but binding policy is FQDN-based and destination IPs are dynamic, shared, and learned through DNS. Kernel rules cannot reliably distinguish two TLS hostnames sharing an IP. ClientHello selection keeps the decision at the first layer that can observe SNI.

### Decide From HTTP Host After Decryption

That is the current behavior. It can choose whether to inject a credential but cannot undo TLS decryption that already occurred.

### Make Credential-Bound the New Default Immediately

Changing every profile immediately would remove L7 visibility from operator addons and change certificate behavior without a staged migration. The Fast Sandbox rollout instead introduced an experimental opt-in before the communicated profile default change with per-Pool opt-out recorded in Phase 4c for the 1.3.0 release-candidate train; sidecar keeps its existing behavior.

The staged Fast Sandbox default change requires implementation and performance results, addon compatibility evidence, explicit operator communication, and a migration plan that prevents silent loss of required inspection coverage. Preserve an explicit per-Pool opt-out to `all`. Default changes outside this Fast Sandbox rollout require a separate design.

### Track Every Opaque Connection and Close on Host Add

This provides stronger host-add injection availability but requires registry churn for all visible-SNI TLS and turns a global cap into a broad HTTPS outage. The selected bound-only design accepts existing opaque sessions just as it accepts coalescing: no credential is injected until the client reconnects. Revision acknowledgement remains immediate for new decisions and for request evaluation on decrypted connections.

### Bound Opaque Connection Age

A 60–120 second maximum age could bound stale opaque sessions, but still needs timers and per-connection lifecycle work, interrupts legitimate long-lived traffic, and cannot make an opaque connection credentialed in place. Defer this option until a concrete workload needs bounded reconnection latency.

### Time-Based Vault Polling Alone

Retaining the 0.5-second snapshot cache would also delay new TLS decisions and request-level revocation on decrypted connections. That is distinct from accepting existing opaque sessions. Keep explicit revision acknowledgement and the decrypted-request fence.

## Infrastructure Needed

No new external service is required. The implementation needs an internal revision-install/acknowledgement path between the Go egress control plane and the mitmproxy system addon, plus a bounded connection registry. The exact local IPC mechanism is an implementation detail as long as it is private to the sidecar, fenced by subject generation, and meets the acknowledgement contract.

CI needs Linux integration coverage with mitmproxy 11.0.2, local TLS servers, HTTP/2, network namespaces, and the existing Docker/Kubernetes/fast-sandbox egress test paths.

## Upgrade & Migration Strategy

1. Implement and validate the internal decision/transition protocol without a public lifecycle field.
2. Ship dry-run telemetry and acknowledgement prerequisites without changing traffic.
3. Roll out the fast-sandbox profile before public sidecar or HTTP/2 parity: the experimental HTTP/1.1 opt-in originally targeted 1.2.2 in the Actions v1 domain. Keep specs, SDKs, and CLI unchanged; 1.2.2 also leaves the server unchanged. Defer the public `interceptionMode` field; any later public configuration is at most server-level and requires separate design and verification.
4. The experimental opt-in stage is followed by default-on in the 1.3.0 release-candidate train (Phase 4c), with an operator-owned per-Pool opt-out to `all`. The first stage supports HTTP/1.1 only, does not negotiate h2 on decrypted connections, and rejects extra interception ports, non-empty `ignore_hosts` or `allow_hosts`, and `ssl_insecure=true` at startup. Sidecar behavior and its existing experimental gate remain unchanged; unsupported combinations must fail explicitly.
5. The runtime automatically installs an internal empty decision snapshot before first-create readiness. The caller's first public Vault POST remains valid. Recovery requires replay or explicit trusted confirmation of empty intent.
6. Document that every `PATCH /credential-vault` request in this mode must include the existing `expectedRevision`; callers can obtain it from `GET /credential-vault`. SDK documentation must explicitly distinguish this requirement from optional preconditions in `all` mode.
7. Keep current regex `ignore_hosts`, CA setup, and `all` behavior unchanged for existing deployments. Before enabling `credential-bound`, migrate intended static bypass entries to the exact/wildcard `OPENSANDBOX_EGRESS_MITMPROXY_PASSTHROUGH_HOSTS` list; the new mode rejects a non-empty `ignore_hosts` or `allow_hosts` list. The static selector list is immutable; changing it requires a new sidecar process and revalidation. The later configuration-consolidation work must explicitly define migration from this environment-variable interface before replacing it.
8. If a later public-field design introduces strict unknown-field rejection, its release notes must call out that runtime compatibility tightening, even though the OpenAPI schema was already closed; it is not a server change in 1.2.2.
9. Use the [operator migration guide](../docs/guides/credential-vault.md#enabling-and-rolling-back-credential-bound-operators) to communicate the Fast Sandbox default change and audit-visibility impact before upgrading to an image containing Phase 4c, retaining per-Pool opt-out for required inspection. New and old Pods coexist during rolling upgrades; effective mode may differ by Pod, and a sandbox resumed on another Pod may adopt that Pod's mode for its new runtime generation. These are expected behaviors, so this rollout does not promise a mode pinned across resume. Publish implementation/performance and addon-compatibility evidence for the default-on decision; other profile default changes remain separate work.

## Appendix: Implementation Log

This section records the sequence of implementation increments. Statements about unwired handlers, disabled admissions or epoch-zero-only bootstrap in the earlier foundation descriptions are historical, not the current sidecar boundary. The live-Vault and Policy revision integrations below supersede those limitations; HTTP/2, Fast Sandbox and the public mode remain outside the current experiment.

The Go transaction coordinator is also an isolated in-memory foundation. It allocates decision epochs, checks exact acknowledgements, and blocks mutations while an operation is unresolved. A failed prepare remains inert, so the prior revision is still readable while abort acknowledgement is retried; reads are blocked only after commit may have reached the receiver. Reconciliation uses metadata-only readback or exact commit/abort retries. Its transport is injected; an unused Go adapter now implements its strict JSON contract over a caller-provisioned private Unix socket, presents a high-entropy per-session bearer token for receiver-side authentication, and rejects malformed, oversized, or credential-bearing error responses. A matching unused Python endpoint now authenticates the bearer token before reading bounded request bodies, strictly decodes the envelope, and exposes only fixed errors and metadata acknowledgements. The always-loaded system addon now owns that endpoint only when the Go launcher supplies a complete internal per-process session bundle; missing configuration keeps it disabled, partial configuration fails startup, and addon shutdown fences the receiver and removes its owned socket. The Go launcher strips inherited bundle values and can hand off a validated bundle. Behind an internal development-only gate, the sidecar assembly now gives every initial or restarted mitmdump process a fresh session bundle and keeps health not-ready until the current in-memory Vault snapshot, or the authoritative initial empty state, is exactly acknowledged. Fast Sandbox still passes no bundle, and the gate defaults off. Public Vault writes are rejected while the internal gate is enabled until mutation acknowledgement is wired. The Go process-session owner creates a private per-process receiver directory, high-entropy control generation and token, matching launcher bundle, Unix transport, and coordinator. It accepts readiness only from an authenticated fresh receiver with no active revision. Directory operations stay anchored to a caller-owned stable non-writable parent, verify the child UID/GID and mode, and require the target identity to have directory search permission. Cleanup refuses a replaced directory identity. The session owner can now bootstrap one authoritative empty or restored `ActiveSnapshot`: it first marshals the canonical decision payload, requires an authenticated fresh receiver, applies the prepare/commit transaction, and returns only after the coordinator confirms the exact identity. It can also reconcile an indeterminate bootstrap through metadata-only readback and exact commit/abort retries: a confirmed identity completes bootstrap, while a confirmed non-activation returns to an idle state that permits a new candidate. When a candidate allocated by `Apply` has an indeterminate prepare/abort or commit outcome, the call returns that exact attempt identity with `ErrIndeterminate`; that identity is not proof of activation, and the caller must compare it exactly with a later reconciliation result before publishing. Attempt identity is now also retained by the private ProcessSession API, but public mutation and atomic public-store finalization, along with connection fencing, remain unwired. Durable recovery intent after a complete sidecar replacement remains integration work.

ProcessSession now also exposes an internal post-bootstrap `Update` primitive and exact-attempt `ReconcileUpdate`. A future caller must keep its Vault candidate unpublished while holding the shared mutation barrier. A successful `Update` confirms its exact identity and permits finalization. After an indeterminate update, the session retains the exact attempt and the exact previous confirmed identity. `ReconcileUpdate` accepts only that outstanding attempt: it permits finalization only when it confirms that attempt active, and permits discarding only when it confirms the frozen previous identity remains active. Other attempts are rejected without transport activity; reconciliation errors retain the attempt, and a concurrent update remains blocked without transport activity.

The sidecar now has an internal generation-pinned callback that holds the live process/session lifecycle read lock for the callback's full duration. This is only an ownership primitive: public mutation handlers, Vault Store candidate finalization, and connection fences are still not connected to it, so no public mutation acknowledgement is live. The callback accepts only the narrow update/reconcile session interface and requires a bounded context with a deadline canceled when sidecar shutdown begins. Callbacks must pass that same context to session operations and return promptly on cancellation; shutdown waits for a running callback to release the lifecycle read lock, and the helper cannot terminate a callback that ignores cancellation.

`ErrClosed` and `ErrTransportUnavailable`, including a local parent-path fence failure after the receiver committed, are terminal session failures rather than reconcilable mutation outcomes. They return no attempt identity and never authorize candidate finalization. The future owner must stop the exact child, close the session, discard the unpublished candidate, and latch sticky unknown-outcome recovery — the external effects cannot be confirmed, so the same sidecar must never bootstrap a fresh session from the possibly-stale prior public state; recovery requires replacing the sidecar. This primitive does not connect public mutation handlers, finalize the Vault store, or install connection fences; selective TLS decisions remain disabled. (This is the current implementation-owner behavior; the proposal itself is unchanged.)

The Go Vault store can now prepare unpublished create, patch, and delete candidates. A candidate freezes its rendered `ActiveSnapshot` before commit, publishes at most once, and uses a private mutation tag to reject concurrent changes and delete/recreate ABA even when the public Vault revision repeats. This is only the store-side prerequisite: the public handlers still return `503` under the internal gate, and ProcessSession update acknowledgement and connection fencing remain unwired. The sidecar's existing policy mutex now serializes effective-policy reads plus Vault create/patch/delete with `/policy` updates. Periodic `deny.always` / `allow.always` reload now uses this same barrier: it parses a candidate pair and, when an nft applier is configured, applies the corresponding static policy before publishing the loader and proxy rules. An `ApplyStatic` error preserves the active in-memory rules and leaves the candidate eligible for a later retry; parse errors do the same. This is a scoped nft-first staging boundary, not a revision transaction, and it makes no claim that an external nft apply error has no side effects. Vault binding revalidation, ProcessSession update acknowledgement, and connection fencing remain unconnected; no selective TLS decision is enabled by this change.

The proxy-side transaction receiver validates generation/epoch/digest identities, stages immutable bytes, and implements commit, abort, and metadata-only readback. Its authenticated IPC endpoint is conditionally attached to the live addon as described above; only the gated sidecar startup/restart path supplies a session. The Go builder emits the versioned canonical decision payload from a rendered Vault snapshot and policy epoch. It derives and sorts HTTPS selectors from the same canonical bindings, preserves redaction order, and rejects non-canonical revisions, selectors, or rendered credential/redaction coverage. A matching unused Python validator now strictly decodes those exact bytes, checks envelope vault/policy agreement, recomputes active state and HTTPS selectors from the full bindings, and rejects incomplete redaction coverage with a fixed sanitized error. The next integration must place public policy/Vault mutations and revision installation under the shared mutation barrier, then add connection fences before acknowledging those mutations. Existing request processing continues to use the conditional ETag lookup, and no selective TLS decision is enabled yet.

Implementation has started with the internal host-selector algebra and shared Go/Python conformance vectors. The control plane owns non-transitional UTS #46 normalization; the addon consumes canonical ASCII selectors and matches ASCII wire SNI. An opt-in request-level shadow observer now reuses the existing Vault lookup to project host coverage and exports a separate request-sample counter. It performs no ClientHello lookup and does not enable selective interception; opaque connections and failed handshakes are outside its observation set. The public interception mode remains unavailable until the later phases pass.

The Python side now also has a pure ClientHello decision foundation. It builds an immutable TLS selector view only after strict validation of a real canonical revision snapshot, retaining revision metadata and parsed host selectors while discarding payload and credential-bearing bindings. Classification follows the early identity, ECH, no-SNI, invalid-SNI, static-ignore, snapshot-generation, and binding-host order, and reports only closed action/reason values. A bound host returns `needs_registry`; this is not a decrypt instruction. This step fails malformed ECH/static-selector arguments closed with `reason=invalid_input` while preserving early identity, ECH, and no-SNI ordering. It does not connect the classifier to the system addon or receiver commit path, and does not change Go, public configuration, or live traffic. Selective TLS remains disabled.

An unused sidecar-only connection-registry foundation now consumes the pure classification result under one lock with bounded admission. It records only bound, admitted connections with their generation and decision epoch; capacity exhaustion denies new bound admission rather than making it opaque, while unbound pass-through consumes no entry. One Registry instance accepts only one sidecar generation; a replacement process creates a fresh instance. Deactivation denies later non-exempt SNI-bearing decisions and returns existing memberships for the future owner to close, but does not close transports itself. The joint-publication owner described below remains separate from mitmproxy hooks, fast-sandbox budgets, and live traffic.

The unused sidecar registry now also reports which still-tracked decrypted connections become newly uncovered when a validated decision snapshot is activated. It compares the old and new selector coverage of each admitted SNI under the same lock as new TLS admissions, so overlapping wildcard and exact selectors are evaluated semantically rather than by raw set subtraction. Already-uncovered entries are not reported again on consecutive uncovered views, but remain tracked until released. Remove/readd/remove can report the same token again; a future transport owner must not reset its first retirement deadline on repeated notifications.

The unused registry now permanently fences those tokens from its internal request-admission primitive. A Registry may bind one Receiver at construction; request admission without one denies. Under the Registry lock, `acquire_request` checks exact live token ownership, generation, and the monotonic connection fence, then acquires the Receiver snapshot and compares the complete revision. Only a coherent immutable Snapshot is returned. The sole nested lock order is Registry -> Receiver; successful admission linearizes when Receiver.acquire pins that snapshot. Neither later publication nor teardown revokes an already admitted request's bytes. Credential or request-selector updates retain the connection token, but new requests use the new snapshot once both views agree. Removed/readded hosts require a new connection; releasing a connection removes its fence without reusing its serial or accumulating tombstones.

Standalone Receiver/Registry publication remains independent: either order fails closed while revisions disagree, with no old credential fallback. The internal joint-publication owner below removes that mismatch window for its owned pair. Live hooks and public mutation ACKs still require integration with the public mutation barrier and transport owner. Request admission is not full binding or destination authorization. No live HTTP request/stream uses this primitive yet; transport closure, HTTP/2 GOAWAY and request drain, including credential-only rotation drain, remain unimplemented. Holders must retain one snapshot through response redaction; this primitive provides neither live deadline enforcement nor zeroization.

Successful internal request admission now also registers an exact, immutable request handle before returning, with the same pinned Snapshot as the result. Request records have a separate global capacity; the compatibility default is the connection capacity, not a production HTTP/2 sizing recommendation. An adapter must choose its budget explicitly. Exhaustion denies without waiting, eviction or pass-through, and one connection can consume the entire request budget; this is not per-connection fairness or tenant isolation.

The future adapter must call `finish_request` on completion, cancellation and error paths. Exact terminal connection `release` also removes that connection's request records; copied tokens cannot release a real connection or its requests. Release is only for confirmed transport termination, not the start of drain. Host removal and Registry deactivation retain admitted requests for completion or terminal cleanup, and Receiver close does not revoke their immutable bytes. Empty connection indexes are removed and serials are never reused. Registration failures roll back partial indexes and expose only a fixed error.

`pending_requests` exposes bounded, serial-ordered metadata pages containing only request serial, connection serial and complete revision, with optional exact-connection and revision filters. It exposes no Snapshot or finish handle. Each page is lock-consistent, but completion and new admission can change later pages; there is no frozen query view or high-watermark drain protocol. An empty page and `request_count` describe only Registry bookkeeping, not network drain, mutation ACK readiness, external Snapshot references or credential zeroization. The unused registry now records monotonic retirement deadlines at activation under its admission lock. Newly uncovered connections receive a deadline even when idle; unfinished requests pinned to older revisions receive independent deadlines, including on credential-only, request-scope or policy updates. The internal constructor accepts an integer timeout of `1..300` seconds, default `30`; the operator environment setting remains unwired. Repeated publication, further rotations and remove/readd/remove never extend the first deadline. Exact request completion removes its deadline; exact terminal connection release removes all corresponding deadlines. Deactivation preserves existing deadlines and returns all transports for shutdown without starting a new grace period.

`expired_connections` returns bounded, serial-ordered pages of exact live connection tokens whose connection deadline or at least one unfinished retired request deadline has expired. Multiple expired requests yield one target. A completed old request no longer causes expiry on a still-covered connection; newer requests alone do not retire that connection. Pages are observations, not closure commands: completion or release may invalidate a returned target, and each new scan must restart at zero because lower serials can expire later. Expiry neither releases bookkeeping nor cancels work, revokes external Snapshots, fences new requests on still-covered connections, or proves ACK readiness. A future transport owner must inspect promptly and close expired targets, potentially interrupting newer requests sharing the same transport. There is still no live timer, transport closure or HTTP/2 GOAWAY owner, or public mutation ACK integration.

An internal `RevisionPublisher` now exclusively owns a fresh Receiver and TLS Registry for one generation. Prepare validates the bounded immutable bytes and compiles their credential-free selector view outside both state locks, then stages both under the existing Registry -> Receiver lock order. Concurrent abort, close or another receiver transition invalidates delayed preparation; exact active/pending retries preserve newer prepared work. The Receiver's lifetime abort budget and historical exact-abort retries remain unchanged.

Commit rechecks the exact prepared revision while holding both locks. It plans coverage changes, permanent request fences and retirement deadlines against the connections and requests present at commit, including those admitted after prepare. All fallible planning completes before either active view changes; failed planning preserves active state and the candidate for retry. Both views and all retirement bookkeeping are then published before either lock is released. Connection/request admissions therefore observe the old or new coherent state, without the standalone publication mismatch window. Credential-only rotation keeps old request bytes and deadlines while later requests pin the new snapshot. Exact active commit retries return no newly uncovered transports, do not extend deadlines, and do not discard a newer prepared candidate.

The owner's close fences both components together, clears prepared state, and retains memberships, pinned handles and existing deadlines for terminal cleanup. Independent Receiver mutations and Registry activation/deactivation are rejected for this owned pair; standalone instances keep their existing APIs. Readback remains metadata-only, and commit returns newly uncovered connection tokens for a future drain owner, not a public mutation ACK. `RevisionPublisher` is not a Receiver and is not accepted directly by the exact-type IPC server.

An internal `InstallationReceiver` now adapts a fresh Publisher to the existing authenticated IPC and experimental sidecar addon lifecycle. It exposes only the Receiver-shaped install/readback API and permanently disables connection admission before the owner escapes construction. No connection memberships or request handles can be created through this owner, so commit and close have no transport obligations to discard. Standalone Receiver and Publisher APIs remain available with their existing behavior. Commit returns the exact requested revision metadata, even if another commit installs a successor before the reply; active readback resolves a lost acknowledgement. Both active views are fenced on startup failure or addon shutdown.

This backend confirms coherent installation only, never transport drain or a public mutation ACK. It adds no TLS/request hooks, live timer, transport closure, HTTP/2 GOAWAY, public configuration or selective TLS activation. The experimental gate still blocks public Vault writes; a future transport-aware owner must consume Publisher obligations before enabling live admissions.

An internal v2 subject-scoped installation channel now routes authenticated
revision transactions to a bounded set of independent `InstallationReceiver`
owners. Subject-bound Go transports reuse the existing Coordinator. A single
process lifecycle client serializes register/unload commands, retaining exact
request bytes and reconciling lost replies against a bounded last-command
receipt. Registration is known-but-uninstalled; even authoritative empty state
requires an explicit snapshot commit. Exact generation fencing and lifecycle
high-water checks prevent delayed commands from reviving unloaded subjects.

This channel has no production caller: its consumer is a mandatory real
Go/Python Unix-socket test harness, with pure snapshot classification only.
Resource bounds cover subject count, retained payload envelope, request bytes
and worker concurrency. Unload reports zero transport obligations because this
owner permanently disables admission, not because any real sockets were drained.
It adds no shared Fast Sandbox launch, public API, live TLS isolation, parent
liveness guarantee or complete R4/R9 parity. Those require the later lifecycle
and transport-owner integration and its own runtime acceptance. v1 remains
unchanged.

An internal Go Vault mutation owner now composes candidate preparation/rendering, exact process-session Update/Reconcile, and local Store finalization under the shared policy/Vault barrier and an exclusive live-generation lease. It requires a deadline context that its future caller must cancel on sidecar shutdown. The owner sends each candidate once, reconciles only the exact attempt, and checks the complete returned identity against the pinned generation, rendered digest, Vault revision and the authoritative committed Policy epoch before finalization. The initial Policy epoch may be zero; later Vault writes do not reset it. Confirmed success finalizes even if cancellation arrives with the confirmation; an exact confirmed abort discards without replacing the live generation.

An unresolved deadline, terminal session failure, inconsistent acknowledgement or failed local finalization after acknowledgement fences readiness and detaches the exact child/session. Both locks remain held while that child is stopped and reaped, the session is closed, and the unpublished candidate is discarded. This prevents shutdown from claiming the same child twice and prevents the existing restart path from reading recovery state before cleanup. Session-close failure never reports success or restores readiness. IPC reconciliation is bounded by the context; existing process stop/reap does not promise a hard cleanup deadline.

The owner integration tests run the real Go Store, ProcessSession, coordinator and Unix client against a Python subprocess using the production authenticated IPC endpoint and installation-only publisher. Response-boundary faults cover lost prepare/commit replies, withheld then failed readback, deadline cleanup, and stale local finalization, followed by fresh-session bootstrap from public Store state. The test child is actually signaled and reaped through the owner's stop seam; this does not exercise the production mitmdump launcher, `GracefulShutdown`, restart watcher, TLS hooks, or transport draining. These tests require Python 3 and permission to create Unix sockets; Egress CI supplies Python before running Go tests. Socket setup failures fail rather than skip.

The standalone installation-only backend confirms revision installation, not transport drain or public mutation completion; selective TLS, live admissions and request hooks remain disabled for that backend. The later live-Vault and Policy integrations below connect public handlers to the live receiver under the same owner and barrier.

The internal effective-policy candidate freezes explicit user, ordered always-deny/allow, and resolved telemetry rules without loader callbacks. The independent immutable policy-base handle and authoritative Store must both be supplied when validating a candidate under the shared mutation barrier. Replacing the base handle invalidates older candidates even if policy content and epoch repeat; the Store's private mutation identity rejects Vault changes, including absent/create/delete and delete/recreate public-revision ABA. The experimental sidecar now tracks the live current base through a shared recovery/readiness owner, described below. The Policy integration uses this candidate in the actual HTTP and reload paths; successful installation advances the active Policy epoch only after local effects and exact receiver confirmation.

The recovery/readiness owner holds the authoritative immutable effective-policy base, Store identity, a private non-reusable bootstrap invalidation identity and a sticky recovery reason under the shared policy/Vault barrier. Capturing a bootstrap ticket freezes the already-rendered Vault snapshot without resolving credential sources again. The ticket is private, is not sent over IPC, and does not use the decision digest as proof of complete policy identity. Replacing the base invalidates prior candidates and bootstraps even if rules and epoch repeat; Vault mutation identity also rejects public-revision ABA.

Initial startup and the revision layer's child-restart path share one protected publication step, taking the policy barrier before the process-lifecycle lock. Slow launch, bootstrap IPC and listener checks run outside these locks. The final step checks the exact ticket, current base/Store/Vault identity, recovery state, caller cancellation, shutdown and exact pending child/session generation before transferring ownership and setting health ready. Successful installation and listener availability alone do not permit publication. Rejected attempts retain their own resources for exact child stop/reap followed by session close; an old exit notification cannot detach a newer generation. A rejected launch permits a fresh capture only while recovery has not been required.

Experimental Policy and always-rule paths invalidate in-flight bootstrap tickets before attempting external effects. They use explicitly frozen loader/telemetry inputs, apply optional user-policy file persistence and nft rules, confirm the exact receiver revision, and only then publish the Go proxy/base and API success. Reload holds the live-generation lease through loader metadata and proxy/base publication and does not rewrite operator-owned files. An uncertain file/nft effect, unconfirmed session cleanup, or receiver failure after successful nft application latches `recovery-required`. Pure parse/validation failures before effects do not. Once latched, health remains not-ready, internal policy candidate preparation and Vault mutation ownership reject work, and ordinary child restart or successful IPC readback cannot clear it. Shutdown and teardown remain available subject to the fault-containment boundary below. There is no reset API; the first recovery reason is sticky only within the same Go process incarnation.

For the ordinary sidecar's experimental revision runtime, recovery also synchronously quiesces the same nft Manager. A terminal static-apply error with an `Unknown` kernel effect sets a one-way frozen state under the Manager lock before returning, including the first startup apply; an `Unchanged` error or successful missing-table fallback does not add a freeze. The option is set by the existing experimental switch at Manager construction, before startup enforcement. The recovery owner requires `Quiesce()` on its internal nft interface and calls it for policy persistence, nft apply and session-cleanup failures after publishing ticket invalidation and the sticky health restriction. Health probes do not acquire the policy or Manager lock, so they can return 503 while an admitted writer finishes. Lock order remains policy/Vault barrier, any already-held process-lifecycle lock, then Manager lock; the Manager does not call back into the owner.

`ApplyStatic` retains its error interface: nil means `Committed`, and a typed error/helper carries `Unchanged` or `Unknown`. Ruleset construction failure, pre-start cancellation and process Start failure are known not to execute any kernel operation. The production runner separates Start from Wait and preserves command output. Every post-Start error, including timeout, signal, nonzero exit, wait or output-copy failure, is `Unknown`; unclassified runner errors also default to `Unknown`. Neither stderr nor nonzero exit proves an unchanged kernel. The existing missing-table fallback makes at most one retry. A failed pair keeps both errors and cannot downgrade an `Unknown` first attempt.

The owner still stages file Save, then nft, then in-memory publication. With no policy file, `Unchanged` preserves the old base and permits retry without adding recovery. After Save, it permits this only if exact durable Restore of the previous bytes/metadata or previous absence succeeds. Any Restore failure latches recovery, even `FileUnchanged`, which may mean the newly saved file is still present. `Unknown` latches health/bootstrap/writer restrictions before best-effort Restore; successful Restore does not clear recovery. Failed always reload keeps old loader/proxy/base, and prior bootstrap invalidation, recovery and quiescence remain irreversible. Initial setup fails startup for every apply error.

The atomic write-admission gate covers static replacement, `AddResolvedIPs`, `AddResolvedDomain`, late `applyDomainRefresh` results, active TCP lease renewal, and `AddUpstreamProxyIPs`. Quiescence closes this gate before waiting for the Manager lock; queued and new writers check it after acquiring the lock. A writer that passed the gate before it closed may complete its nft update and associated state publication. Quiescence returns only after that admitted operation drains. An in-flight DNS query may return later, but cannot write nft or republish old authorization tracking. Upstream proxy lease renewal also stops: DNS-learned addresses may expire and later proxy connections may fail. Existing traffic and established connections can still be permitted. Stale bootstrap tickets and successful policy publication do not themselves freeze the Manager. Legacy sidecar, Fast Sandbox and dns-only behavior keep their existing boundaries.

The Manager API still permits explicit `RemoveEnforcement` without unfreezing it. The experimental runtime owner retains enforcement at shutdown as described below; legacy shutdown continues to call that teardown API. There is no reset or unfreeze API, durable frozen state, rollback of unknown effects, or new hard shutdown deadline. The Manager alone supplies no packet fence; runtime fault containment is a separate owner described below. Deterministic owner tests use real Manager write admission and injected effect failures to cover recovery sources and health while an admitted writer drains; these tests do not establish kernel behavior.

`TestNftQuiescenceAfterCommittedStaticError` uses a separate Linux network namespace and the real nft runner. After seeding old dynamic and upstream addresses, it commits a new static ruleset and injects a result error only after nft succeeds. All six subsequent runtime paths must leave the committed policy and empty dynamic/upstream sets unchanged. The privileged egress CI explicitly selects this test, `TestDynamicElementRenewal`, `TestNftStartFailurePreservesKernelAndRetry`, `TestNftRealMissingTableFallback`, and `TestRevisionNftEffectsRealFileAndKernel` with `OPENSANDBOX_NFT_TEST=1`. The new tests verify actual unchanged kernel readback and retry after production Start failure, real missing-table fallback, and real owner Save/Restore of prior bytes or absence coupled with both unchanged and committed-but-unknown nft outcomes. The dedicated nft CI runner requires exact discovery plus RUN/PASS for each selected test, and rejects SKIP. Linux, nftables, `unshare`, and namespace/nft permissions are required; missing prerequisites fail enabled runs. Ordinary Go suite runs skip this kernel validation when it is not enabled. Neither a skip nor a setup failure establishes kernel behavior, and the test does not prove a packet fence.

Deterministic lifecycle tests cover both readiness entry points, staged recovery transitions, exact cleanup and publication races. A real Go→Unix→Python test uses the production authenticated IPC endpoint and installation-only receiver to pause after installation and reject publication after a policy-base change, Vault ABA or recovery latch, with clean recapture and sticky-state controls. That test requires permission to create Unix sockets: a setup failure is a test failure, not evidence that stale-publication assertions ran. The child stop seam signals and reaps a real subprocess; it does not exercise the production mitmdump launcher, listener, `GracefulShutdown`, TLS or transport drain.

The latch is neither a network fence nor durable recovery intent. This increment does not provide atomic policy-file/nft rollback, restore dynamic DNS state, or survive a whole Go/sidecar crash. Restarting the entire sidecar loses the latch and is not a proven safe recovery procedure. External effects transactions, durable intent and Fast Sandbox integration remain future work. The later live Vault and Policy integrations provide process-local revision acknowledgements and admission, without extending these crash-recovery guarantees.

The runtime-only fault-containment addition supplements that latch and Manager freeze with an independent packet fence for the Linux `dns+nft` sidecar. It uses the existing experimental gate without adding lifecycle-server wiring, a deployment topology or new configuration. Ordinary policy, always-rule and internal Vault updates do not install a whole-IP fence. Containment follows the `requireRecovery` path, including unknown external effects. A known `prepareRejected` or definitive `committed=false` result does not by itself introduce permanent isolation when no local effect requires recovery. After a successful Policy nft apply, either receiver result still requires recovery and quarantine. Successful updates retain their existing behavior unless recovery was already required.

Unexpected child death enters recovery only if the observation still belongs to the exact currently owned, running child generation. Stale, already detached or normally stopping generations do not trigger a new fence. Normal shutdown adds no fence. Experimental shutdown stops services but always retains ordinary policy/redirect rules, preventing late drain or session-cleanup failures from being followed by enforcement removal. Legacy teardown is unchanged.

The original network namespace is pinned only for the current Go process's lifetime. `QuarantineConfirmed` requires both confirmation of that target and exact readback of the independent `inet opensandbox_quarantine` table. A target validation, installation or readback failure leaves isolation `QuarantineUnknown`. Readiness, writer quiescence and packet isolation are independent: neither a 503 response nor process exit proves containment. Confirmed containment blocks IPv4/IPv6 input, output and forwarding, including loopback, established traffic, UDP, marks, the MITM UID and DNS/upstream-proxy exceptions; health/control HTTP and execd IP traffic are interrupted too. This assumes no workload NET_ADMIN/NET_RAW, hostile privileged namespace writer or L2/offloaded bypass. There is no zero-leakage guarantee before fault detection and fence confirmation, and failed installation does not guarantee workload termination.

Ordinary policy-table or redirect cleanup cannot remove this independent fence, and the runtime-fault path does not automatically remove it or restore service. A residual kernel table does not constitute a restart protocol. The process-lifetime namespace pin supplies no Go-process/container-restart guarantee, durable intent, replay or pause/resume recovery. Those lifecycle and recovery boundaries remain future work; this addition must not be presented as durable quarantine or safe automatic restart. Legacy prestart can remove ordinary redirects while a residual fence still blocks startup; the supported operational response is sandbox destruction and recreation, not verified restart recovery. See the [runtime fault-containment boundary](../docs/architecture/network/egress.md#experimental-runtime-fault-containment).

Preparation revalidates every Vault binding, including HTTP-only bindings, and adds a conservative ordered whole-selector coverage proof for wildcard hosts. An exact or nested wildcard deny is rejected unless an earlier allow covers its overlap; nameserver nft allowances cannot authorize credential bindings. The helper preserves first-match policy semantics and does not alter legacy public Vault validation. Coverage is fail-closed: it does not prove that a union of narrower selectors exhausts a maximum-length wildcard's finite DNS names.

The Store captures its existing pinned rendered snapshot under the same lock as binding validation and mutation identity. Bound Vaults created by legacy Create/Patch without a committed rendered candidate are rejected rather than re-resolving credentials. An empty Vault preserves its positive revision and exists state; an absent Vault remains absent. Policy-only preparation changes neither public Vault revision nor rendered credential bytes. Canonical decision bytes and digest use prospective policy epoch `base + 1`, including identical inputs; repeated preparation does not consume epochs. The Policy owner preserves no-match DELETE and unchanged-reload no-ops, after checking recovery. Other committed writes, including equal content or a loader-detected rewrite, advance the internal epoch. The digest authenticates the decision payload (Vault and epoch), not the frozen Policy inputs; different candidates from the same base can share it. The effect owner binds external effects to the exact candidate, current base and Store identity rather than inferring Policy identity from digest.

The candidate integration test reuses the real Go-to-Python IPC fixture to check prospective epoch/digest installation with admissions disabled and unchanged control-plane base/Vault state. It requires Unix socket permission and fails on setup errors. This foundation test alone proves no disk/nft effects, live Policy publication, rollback/crash durability, public acknowledgement or TLS/request/Fast Sandbox activation. The integrated Policy paths require their own owner, IPC, runtime and image evidence.

The live sidecar credential-bound loop is now wired for the Docker sidecar experiment (canonical HTTPS/443, exact hostnames, inline credentials, HTTP/1.1 keepalive). The launcher hands the mitmdump child the live admission bundle (decrypted-connection capacity, admitted-request capacity, drain timeout) alongside the revision session; the addon then builds a `LiveReceiver` whose registry admits real connections instead of the installation-only receiver. `tls_clienthello` classifies visible SNI against the installed immutable snapshot: an unbound or no-SNI ClientHello passes through opaquely, as does an ECH-hidden connection detected from the actual `encrypted_client_hello` extension (0xfe0d) in the parsed extension list; a bound host is decrypted only with a registry admission, and every deny outcome (bootstrapping, generation mismatch, invalid SNI, malformed ClientHello data, exhausted registry) closes the connection instead of decrypting or tunneling unknown state. A decrypted connection without an admission is rejected at `requestheaders`, where each request acquires a revision-pinned snapshot, the strict HTTP/1 request authority (exactly one well-formed `Host`, port omitted or 443, matching absolute-form target when present) must equal both the connection SNI and the admission token SNI, `ssl_insecure` is rejected under the live bundle, terminal outcomes with unknown external effects latch sticky recovery rather than restarting from prior state, and the rendered bindings drive the existing binding/path/method match, injection and redaction path. Public `POST`/`PATCH`/`DELETE /credential-vault` now run the Go mutation transaction under the shared policy/Vault barrier: the candidate is installed and acknowledged on the receiver before the Store is finalized, a stale `expectedRevision` conflicts, an indeterminate or failed outcome detaches readiness instead of publishing, and prepare failures cross the boundary only as fixed public error classes. Removed hosts fence new requests on tracked connections immediately and the drain timeout force-closes the transport at expiry, so remove/re-add cannot revive a retired connection. HTTP/2, fast-sandbox subjects and cross-process recovery remain out of scope.

The Policy revision integration connects existing `/policy` `POST`/`PUT`/`PATCH`/`DELETE` handlers and automatic `deny.always` / `allow.always` reloads to that same barrier and exclusive live-session lease. Preflight validates the complete binding selector coverage before any file, nft or IPC effect. The update keeps Vault existence, public revision, pinned credential bytes, rendered bindings and redactions unchanged; it does not reread credential sources. The initial Policy epoch is zero, successful Policy updates advance it, and later Vault updates and bootstrap retain the committed epoch. The coordinator continues to allocate `decisionEpoch`; neither epoch becomes a public API field.

The exact commit order is optional user-policy file persistence, nft application, receiver `Update` with exact-attempt reconciliation when needed, then Go proxy/base publication and API success. Reload omits user-policy persistence; its accepted loader view publishes after receiver confirmation. A definitive receiver acknowledgement wins over subsequent HTTP cancellation, so local publication still finishes. Missing readiness, unconfirmed outcomes and recovery-blocked writes return sanitized 503 errors; existing initial file/nft failures may remain 500. No-match DELETE and unchanged reload preserve existing no-op behavior but cannot bypass recovery checks. There is no new Policy idempotency key or digest-based content deduplication; retrying a committed write can advance the internal epoch and start another drain.

This sequence does not make disk, kernel and receiver instantly atomic. New nft rules can affect traffic before receiver acknowledgement. Once nft succeeded, receiver rejection or an unresolved result requires sticky recovery, quarantine and exact-child cleanup. Restoring the file or replaying old nft rules cannot prove that established connections, dynamic sets or already-sent requests were undone. Quarantine is confirmed only by its existing target/readback checks; 503, quiescence or child exit alone is not packet-isolation evidence. There is no new journal, rollback protocol or safe whole-sidecar restart mechanism.

Policy-only publication registers retirement deadlines for old request handles, including HTTP 101 upgrades, without changing binding hosts or credentials. The default drain is 30 seconds and does not delay API success until expiry. Repeated updates do not extend the earliest old-request deadline. Still-covered connections can admit new-revision requests; expiry of an old request closes the whole connection and can interrupt those newer requests. Once old requests finish, a still-covered idle connection is not retired solely by a Policy epoch change. Actual close follows the periodic sweep and event loop, with failed closes retried; this does not establish a deadline for opaque/direct-IP traffic outside the registry. These paths remain default-off and add no supported public configuration, SDK method, HTTP/2 or Fast Sandbox capability. Their acceptance status is separate from the historical live-Vault results.

### R12: Fast Sandbox implementation status

Phase 4b HTTP/1.1 and Phase 4c default-on implementation are merged, culminating in [#3109](https://github.com/opensandbox-group/OpenSandbox/pull/3109). This documentation increment corrects the exported telemetry semantics and maps component, real-mitmdump and final-head KVM evidence in the Test Plan. The earlier Implementation Log paragraphs retain their historical increment boundaries, including references to then-unwired or out-of-scope features. They do not override the current stage status. Final R11 head `2eaba2a76e4f9fdca7b91369733e599f8317f218` has two AC6 NOT_RUN lanes and skipped benchmarks, as recorded in Phase 4c; the older native AC6 PASS is invalid source-reuse evidence for the reason recorded there. The OSEP remains `implementing`, with the [remaining scope](#remaining-scope) tracked separately. This record makes no published-image, rolling-upgrade, ACK-measurement or complete-OSEP claim.
