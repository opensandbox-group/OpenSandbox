---
title: Pluggable Agent Identity and Request Signing for Egress
authors:
  - "@kperry-godaddy"
creation-date: 2026-12-21
last-updated: 2026-12-22
status: draft
---

# OSEP-0056: Pluggable Agent Identity and Request Signing for Egress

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
  - [Admission and activation](#admission-and-activation)
  - [Identity providers and request signers](#identity-providers-and-request-signers)
  - [Request processing](#request-processing)
  - [Signing examples](#signing-examples)
  - [Lifetime and withdrawal](#lifetime-and-withdrawal)
  - [Prototype evidence and limits](#prototype-evidence-and-limits)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
  - [Questions for maintainers](#questions-for-maintainers)
<!-- /toc -->

## Summary

Let an operator authorize a sandbox to act for an agent on one outbound HTTPS operation. OpenSandbox would own the grant and its lifetime. A provider establishes the identity. After credential resolution, a compatible signer produces proof over the request that egress will send. Operators could change either implementation without changing the sandbox API, workload or vault policy checks.

[Issue #4034](https://github.com/opensandbox-group/OpenSandbox/issues/4034) includes a [working Docker example using Agent Name Service (ANS)](https://github.com/kperry-godaddy/OpenSandbox/blob/ef3fab90b144b6a7de1360bb163b7c203e672fa1/docs/examples/ans-agent-identity.md). It demonstrates the lifecycle and verification flow. This proposal extracts the parts that other identities and signers could reuse.

## Motivation

A quotes API allows a catalog agent to request prices. The agent runs in many short-lived sandboxes. The service wants to verify the agent and the exact request. The operator wants to withdraw one sandbox's authority while other sandboxes continue working. A second deployment may trust its own service identities and require a different signature format for the same operation.

[Credential Vault](0012-credential-vault.md) already matches requests and injects credentials. [OSEP-0025](0025-credential-vault-provider-spi.md) lets an external resolver sign requests today. Egress passes metadata from the [original request](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/components/egress/mitmscripts/system.py#L2899-L2905), including the query in `request.path`, [filtered headers](https://github.com/opensandbox-group/OpenSandbox/pull/2917) and an [optional body digest](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/specs/sandbox-lifecycle.yml#L3218). A resolver can return headers and redactions. It cannot see credentials that another binding inserts later.

Consider an SDK that puts a placeholder in the `Credential` field of its `Authorization` header. Egress must check that placeholder while it is still present. If egress then changes a covered value, a signature calculated over the original request will no longer verify. With a managed grant, egress validates the SDK's credential reference first and signs the final request later. The lifecycle server activates the grant before guest start and can withdraw it while the sandbox runs.

[Issue #2621](https://github.com/opensandbox-group/OpenSandbox/issues/2621) and [proposed OSEP-0051](https://github.com/opensandbox-group/OpenSandbox/pull/3954) identify the calling sandbox. A partner API may instead authorize a registered agent across deployments. These identities have different lifetimes. This proposal leaves the sandbox token claims unchanged.

### Goals

- Allow independent implementations of identity acquisition and request signing with one shared enforcement path.
- Validate any required SDK placeholder before replacement. Sign only after resolving credentials and establishing the exact values to forward.
- Authorize an authenticated caller for an operator-defined profile, one sandbox incarnation, an exact operation and a deadline.
- Keep signing authority outside the guest. Support ordinary HTTPS clients and receiver-side verification.
- Preserve existing sandbox, vault and external resolver behavior when no profile is requested.

### Non-Goals

- Registering agents, requiring one identity system, loading third-party code at runtime or creating a general secret store.
- Attesting to a specific process, proving human intent, verifying a destination's agent registration or changing ordinary TLS server verification.
- Supporting pooled sandboxes, snapshots, shared tenants or Kubernetes in the first implementation.
- Letting signers rewrite URLs or bodies, exposing other bindings' secrets to external resolvers, or shipping cloud signing implementations with the initial ANS example.

## Requirements

| ID | Required behavior |
| --- | --- |
| R1 | Only an authorized caller can request a profile. A name, label or client-supplied annotation grants no authority by itself. |
| R2 | The operator selects the identity provider, expected principal, signer, permitted operation and maximum lifetime. The profile defines separate header lists for placeholder validation, signing input and output. Egress policy can only narrow the grant. |
| R3 | Require authenticated confirmation of the intended binding before guest start. Reject unsupported combinations and clean up failed provisioning. |
| R4 | Reject matched requests on invalid evidence, header conflicts, unsupported bodies or signing errors. Never retry with another signer or forward a matched request unsigned on error. |
| R5 | Keep private keys and reusable grants out of the guest, public API, logs, traces and container metadata. |
| R6 | Withdrawal, expiry and teardown prevent future use. Renewal, restart, resume and sandbox ID reuse cannot restore a grant implicitly. |
| R7 | Require receiver-side proof verification, replay protection and authorization. Unsigned traffic may reach the service when no binding matches. |
| R8 | A new compatible provider or signer can reuse the public request, lifecycle logic, request matching, redaction and withdrawal tests unchanged. |
| R9 | Validate required placeholders against the active grant before discarding client credentials. A placeholder can never select a principal, role or key. |
| R10 | Sign the final covered values. If any change before the upstream write, discard the result. A signer may return only the proof headers its profile permits. |

## Proposal

The caller requests an operator-defined profile such as `catalog-quotes`. The profile connects one approved principal to a compatible signer. Egress activates this pair once for the grant, then signs each permitted request separately.

```mermaid
sequenceDiagram
    participant L as Lifecycle server
    participant V as Egress vault
    participant I as Identity provider
    participant S as Request signer
    participant A as Quotes API
    L->>L: Authorize caller and profile
    L->>V: Install scoped grant
    V->>I: Bind expected principal
    I-->>V: Bound identity and expiry
    V-->>L: Confirm active binding
    L->>L: Start guest
    Note over V,S: Guest sends POST /v1/quotes
    V->>V: Check policy and any required placeholder
    V->>V: Buffer body, resolve credentials and recheck scope
    V->>V: Freeze target, allowed headers and digest
    V->>S: Sign final values with bound identity
    S-->>V: Proof headers
    V->>V: Recheck headers, covered values, expiry and revision
    V->>A: Forward signed request
    A-->>V: 200 after verification
    L->>V: Withdraw grant
    V->>V: Invalidate binding and release identity
    V-->>L: Confirm removal
    Note over V,S: Same guest repeats the POST
    V->>A: Unsigned if network policy permits
    A-->>V: 401
```

### Notes/Constraints/Caveats

Start with a fresh Docker bridge sandbox, a dedicated egress sidecar, one trusted operator, a finite timeout, transparent credential proxying and default-deny egress with an explicit allow rule. Initially, a managed grant occupies the whole vault. The guest must trust the proxy CA. Egress terminates TLS on the selected route and authenticates the upstream TLS endpoint.

Any process able to issue the allowed operation from that sandbox can use the grant. Authorize only operations appropriate for the whole workload. In-process providers and signers are trusted components. Interface boundaries help maintainers replace them but provide no isolation from a malicious implementation.

### Risks and Mitigations

| Risk | Control |
| --- | --- |
| An untrusted caller selects credentials or routes | Resolve a profile only under the caller's authorization. Reject unknown and unauthorized profiles identically. Keep signer selection, credential references and routing out of caller input. |
| The wrong provider or signer activates | Pin the expected principal within its provider namespace. Validate the configured pair, evidence, permitted outputs and deadline during activation. Fail closed on mismatch. |
| A sidecar receives excessive authority | Prefer a protected signing handle with enforced scope or a short-lived delegated credential. A process holding a raw agent key can sign outside local policy. |
| A query or header changes the operation | Authorize the final target and operation selectors, such as `x-acs-action`, before signing. Reject ambiguous encodings and conflicting fields. Keep raw targets and credential headers out of logs and traces. |
| Proof leakage or replay | Enforce header limits, suppression and response redaction. Log decisions without credentials, proofs or payloads. Receivers verify freshness and keep replay state shared across replicas. |
| A stale result outlives a grant | Invalidate on scope loss and recheck the grant after each signing call. Discard late results. Bound authority by the shortest applicable deadline. |

## Design Details

### Admission and activation

The following fragment illustrates a possible field in `POST /v1/sandboxes`. The stable API shape is open for discussion.

```json
{
  "agentIdentity": {
    "profile": "catalog-quotes"
  }
}
```

The lifecycle server maps the caller and profile to a server-controlled grant. For example, an operator authorizes one catalog identity for `POST https://quotes.example.test/v1/quotes` for at most three minutes. Permission to create ordinary sandboxes does not imply permission to use a profile.

Bind the grant to the sandbox ID, unique incarnation, approved profile revision, operation and absolute deadline. Use the private bootstrap path to deliver it. Start the workload only after authenticated egress confirms the expected grant, scope and incarnation.

| Condition | Proposed create result |
| --- | --- |
| Profile omitted | Existing sandbox creation behavior |
| Malformed request or unsupported runtime, proxy or policy | `400` |
| Unknown profile or unauthorized caller | `403` |
| Missing implementation, incompatible pair, invalid evidence or absent activation acknowledgement | `503` and cleanup before guest start |

### Identity providers and request signers

Reuse [`ResolverClient`](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/components/egress/pkg/credentialvault/resolver_client.go#L99-L140) for the local adapter where the request it receives already contains every value the signature covers. Preserve the existing exchange protocol and the role of [`CredentialProvider`](../components/egress/pkg/credentialvault/resolver_auth.go), which authenticates egress to an external resolver.

The proposed internal interfaces separate binding an identity, checking an SDK credential reference and producing a proof.

```go
type BoundIdentity interface {
	PrincipalID() string
	ExpiresAt() time.Time
	Close() error
}

type IdentityProvider[I BoundIdentity] interface {
	Bind(context.Context, Grant) (I, error)
}

type HeaderView interface {
	Get(name string) (string, bool)
}

type PlaceholderValidator interface {
	Validate(context.Context, HeaderView) error
}

type SigningInput struct {
	Scheme, Authority string
	Method, Target    string
	Headers           HeaderView
	BodySHA256        string
}

type RequestSigner[I BoundIdentity] interface {
	Sign(context.Context, I, SigningInput) (map[string]string, error)
}
```

- **Identity provider.** At activation, `Bind` verifies the trusted identity reference and evidence in the grant. It returns the canonical principal, expiry and a private signing handle. Egress checks the principal against the profile.
- **Placeholder validator.** A profile that accepts SDK credentials supplies a validator bound to the expected sandbox, credential reference and generation. It sees only the original fields needed to check that reference. It has no signing key and returns no request changes. Profiles without SDK placeholders reject conflicting guest credentials.
- **Request signer.** `Sign` receives the bound identity and a snapshot of the permitted final request values. Each `HeaderView` exposes only the fields approved for that step, with case-insensitive lookup and a distinct result for an absent field. The signer has no access to the mutable request, raw body or discarded SDK credentials.
- **Vault adapter.** OpenSandbox owns authorization, deadlines, input selection, output validation, suppression and redaction. It builds the `ResolverDecision` after validating the candidate headers.

At startup, inject factories for supported combinations into egress. Each factory binds a compatible provider, optional validator and signer to one grant and returns a release function. An operator can include an independently maintained implementation in a custom build using the same registration path. Trusted configuration selects among installed profiles. The lifecycle server and request handler need no scheme-specific branches.

Use a small shared interface for `I` when several providers offer the same capabilities. For example, a local keystore and a remote signing service could each expose a key ID and a signing operation alongside `BoundIdentity`. A request signer that needs only those capabilities would work with either source. An ANS signer also needs registration evidence. Its identity interface can require that evidence without adding ANS fields to every identity or inspecting concrete provider types.

### Request processing

Today the proxy [resolves exchange bindings](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/components/egress/mitmscripts/system.py#L2975-L3007) before it [applies substitutions and replaces headers](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/components/egress/mitmscripts/system.py#L3142-L3173). Keep this order for ordinary bindings. The following sequence applies only to a managed grant. Initially the grant owns the vault exclusively, so no sibling binding can change a signed field.

1. **Admit the operation.** Check network policy, sandbox incarnation, grant revision, TLS server name, authority including port, method and route. Identify the allowed operation independently of any client credential. Reject duplicate credential fields and ambiguous signed inputs before constructing either header view. If a scheme covers an entire header family, reject any member the profile cannot expose to the signer or replace with an approved value.
2. **Validate before replacement.** For an SDK profile, check the original `Authorization` header before removing it. Reject missing, malformed, stale or mismatched required placeholders and invalid credential scopes. Discard the SDK proof only after validation. The guest's choice of signed headers has no authority over the profile.
3. **Resolve and finalize.** Buffer fixed-length bodies up to the existing 1 MiB limit or a smaller profile limit. Reject unsupported framing and oversized bodies. Resolve the grant's credentials, complete permitted substitutions and recheck the principal, generation and expiry after buffering. Authorize the resulting target, query parameters and operation headers again. Compute `bodyDigest: sha256` over the bytes to forward, including the empty body where applicable. Ignore guest assertions about the digest.
4. **Sign a frozen request.** Pass the outbound scheme, method, selected final headers and computed digest. Use the authority as it will appear upstream, preserving an explicit port. `Target` is the exact path plus raw query, preserving escaping, ordering, repeated parameters and an empty query delimiter. Each signer canonicalizes its own copy. For example, a signer may generate a timestamp and include it in both its signature calculation and returned headers. The proxy must preserve that exact value. Use a fresh proof for each retry.
5. **Validate and forward once.** Require all mandatory proof headers. Reject empty, duplicate, conflicting, undeclared or structurally invalid outputs. Only explicitly reserved fields may replace client headers. Enforce the vault's [header limits and reserved names](https://github.com/opensandbox-group/OpenSandbox/blob/f053ddbd53632abea1de8a389c58fd6f32a36074/components/egress/pkg/credentialvault/resolver_client.go#L560-L593), including the ban on routing and framing changes. Apply [vault redaction and suppression](../components/egress/pkg/credentialvault/resolver_redaction.go). Immediately before writing, recheck policy, revision, identity, expiry and the covered values, including any signer-generated headers. Discard stale results and send no request bytes on failure. Keep the existing concurrency limits, resolution timeouts and fail-closed handling (`407` or stream termination on resolution failure).

If a credential must be inserted into a covered path or header, the trusted proxy must finish that change before local signing. Simply registering a new resolver at the existing call site cannot provide this ordering. Reject profiles at activation when the proxy cannot supply or preserve their final inputs. Never send the resulting secret-bearing request to an external resolver.

### Signing examples

These cases test whether the same interface can serve different receivers. Only the ANS example has a runnable prototype here. The cloud rows illustrate the inputs and outputs a header-based adapter would need. They do not establish provider support or receiver replay guarantees. Each profile must declare its exact permitted inputs and outputs.

| Profile | What egress checks | What the signer covers and returns |
| --- | --- | --- |
| ANS-6 Method B | Registered agent, current evidence and `POST /v1/quotes` with no query | Bind the method, destination and content digest to the agent. Return `DPoP`, `X-SCITT-Receipt` and `X-ANS-Status-Token`. The receiver verifies the registration, proof, freshness and replay state. |
| [Alibaba Cloud OpenAPI ACS3](https://www.alibabacloud.com/help/en/sdk/product-overview/v3-request-structure-and-signature) | Validate the credential placeholder and restrict `x-acs-action` and `x-acs-version`, for example to an approved version of `GetCallerIdentity` | Canonicalize the final target, required headers and payload hash. Return `Authorization` and declared fields such as `x-acs-date`, `x-acs-signature-nonce` and `x-acs-content-sha256`. |
| [Alibaba Cloud OSS4](https://github.com/aliyun/alibabacloud-oss-go-sdk-v2/blob/451e264d7699a0b986b79ded91b34d22d4238e6a/oss/signer/v4.go#L112-L300) | Check the placeholder and credential scope against the profile. Permit a bodyless object read for a specific bucket, key and allowed version. | Cover the object resource, query and required headers. A bodyless profile may explicitly select `UNSIGNED-PAYLOAD`. Return `Authorization` and approved fields such as `x-oss-date` and `x-oss-content-sha256`. |
| [AWS SigV4](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html) | Pin the service and region, validate the SDK credential scope and restrict the operation | Canonicalize the URI, query, required headers and payload hash. Return `Authorization`, `x-amz-date` and `x-amz-security-token` when required. |

An [HTTP Message Signatures](https://www.rfc-editor.org/rfc/rfc9421.html) profile could also select covered components from the same input. [Legacy Alibaba Cloud RPC signing (SignatureVersion 1.0)](https://www.alibabacloud.com/help/en/sdk/product-overview/rpc-mechanism) writes `AccessKeyId` and `Signature` into the URL. That requires a separate design for target changes. This interface permits reading the query and returning headers only.

### Lifetime and withdrawal

Cap signing at the earliest of the sandbox deadline, operator lease, credential expiry and evidence expiry. Renewing the sandbox cannot extend the grant. Refresh evidence only within the approved scope. Extending or changing a grant requires fresh authorization.

While the grant owns the entire vault, an authorized operator can withdraw it with `DELETE /v1/sandboxes/{sandboxId}/credential-vault`. Reject attempts to patch or replace managed credentials. Invalidate the binding first, cancel outstanding resolutions, discard late results and call `Close` once after outstanding users release the identity. Acknowledge withdrawal only after confirmed invalidation. If egress cannot confirm withdrawal, report that state and isolate or stop the workload where immediate removal is required.

A request already sent can still complete. Removing the grant leaves network policy and the external agent registration unchanged. A restart or replacement must require fresh admission. A future implementation could share lifecycle events with proposed OSEP-0051 while keeping proof generation separate from token caching.

### Prototype evidence and limits

The [Docker demo](https://github.com/kperry-godaddy/OpenSandbox/blob/ef3fab90b144b6a7de1360bb163b7c203e672fa1/docs/examples/ans-agent-identity.md) implements the ANS path directly. The [egress provider](https://github.com/kperry-godaddy/OpenSandbox/blob/ef3fab90b144b6a7de1360bb163b7c203e672fa1/components/egress/pkg/credentialvault/agent_identity.go) implements `ResolverClient` and constructs the ANS signer itself. The separate provider and signer interfaces and the proposed `agentIdentity.profile` field are design work. The demo uses `extensions["agent.identity"]` and an operator-owned `[egress.agent_identity]` configuration.

The prototype trusts a single operator API key. It checks the binding before guest start. The server sends a dedicated test key through an owner-only bootstrap file. Egress removes the file and signs in memory. Protected signing handles, multi-user authorization and live refresh remain open work.

The receiver uses [ans-sdk-go v0.2.0](https://github.com/agentnameservice/ans-sdk-go/tree/v0.2.0), a local log, short-lived synthetic evidence and an in-memory replay cache. Both ends use a dedicated URI-bound test credential under [ANS-6 Method B](https://github.com/agentnameservice/ans-spec/blob/969461878c1b7c13e15edfba6ae6bbe3a7da1fb3/spec/ans-6-agent-authentication.md) revision 1. Shared or URI-independent credentials require revision 2, which is outside this prototype. Pin the allowed revision by trusted policy and never downgrade on failure.

| Observed with the same workload image | Result |
| --- | --- |
| Request another agent at creation | Lifecycle rejects the request with `403` |
| A sends an authorized quote request | The service verifies the registration and body and returns `200` |
| A requests an unbound route or B requests a quote without a grant | The service returns `401` |
| Withdraw A's grant and repeat the request while A is running | The service returns `401` |

## Test Plan

- **Substitution.** Run the same grant tests with two test identity sources and two compatible test signers. Swap each independently. Verify identical route checks, revision handling, redaction and withdrawal. Reject missing, mismatched or expired identities before guest start.
- **Admission.** Exercise omitted profiles, caller authorization, unsupported runtimes, policy checks, unavailable profiles and incompatible sidecars. Verify partial provisioning leaves no running guest.
- **SDK credentials.** Supply valid, absent, duplicated, stale and cross-sandbox placeholders. Inspect the original header only during validation. Expire the credential while buffering and confirm that neither rejection nor expiry produces a signature or sends upstream bytes.
- **Final request.** Capture the outbound request at a test receiver. Compare the covered components with the signer's input after an approved substitution. Exercise an escaped path, a repeated query parameter, a trailing `?`, a changed operation header and a change between signing and writing. Deny ambiguous operations and any post-signature change to a covered value.
- **Signing profiles.** For future ACS3, OSS4 and SigV4 adapters, use deterministic fixtures with a fixed clock, synthetic credentials and an independent verifier for each implemented scheme. Check the ANS example separately. Reject unexpected members of a signed header family, undeclared outputs and target changes. Verify that credentials, raw queries and proof values never enter diagnostics.
- **Egress.** A denied route must never reach the signer. Cover digest boundaries, header conflicts, malformed provider output, deadlines and unchanged behavior for ordinary and external exchange credentials. Confirm that external resolvers still see the original request without sibling credentials.
- **Lifecycle.** Test withdrawal during signing, late results, expiration, renewal, restart, teardown and exactly-once cleanup. Inspect guest state, Docker metadata, vault responses and logs for accidental disclosure.
- **Receiver.** Exercise proof verification, changed content, unexpected queries, duplicate proofs across replicas, expired evidence and unavailable replay storage. Verify interoperability with a real registration before general availability.
- **End to end.** Reproduce the table above and compare startup time, request latency, memory and evidence size with an external resolver using the same scope.

## Drawbacks

In-process signers add code and key custody responsibilities to a trusted component. Protocol dependencies may affect binary size and release cadence. Body verification requires buffering. An exclusive grant prevents unrelated vault bindings. Operators need compatible servers, egress components and receivers.

## Alternatives

- **External OSEP-0025 resolver.** Already viable for operators with signing infrastructure. It isolates protocol dependencies, while the operator coordinates grant activation and withdrawal with the sandbox lifecycle.
- **Server-issued sandbox identity.** Proposed OSEP-0051 may suffice when a gateway trusts the deployment and authorizes sandbox IDs. A service authorizing an agent across deployments needs a mapping or its own agent proof.
- **Workload SDK.** Fits applications trusted to hold their own credentials. Requires changes to the application and places signing authority inside the guest.

## Infrastructure Needed

The prototype needs a Linux Docker daemon, a matching server and sidecar, and a local verifier. A production deployment needs a trusted profile configuration, protected signing authority, provider-specific evidence refresh and receiver replay storage. OpenSandbox need not run a central identity registry.

## Upgrade & Migration Strategy

Disable profiles by default. Older servers can ignore experimental extension keys. Before exposing a stable field, agree on capability negotiation or a versioned create path that prevents requests from reaching unsupported servers. Require support across eligible replicas, confirm activation before guest start and align the lifecycle schema, SDKs, CLI, configuration and documentation.

Roll out capable egress images and servers before enabling profiles. For rollback, disable new grants, withdraw or drain existing ones, confirm invalidation and then downgrade. Ordinary sandbox requests require no migration.

### Questions for maintainers

1. Should the lifecycle grant extend OSEP-0025 or have a separate proposal?
2. Where should egress finalize the request for local signing while preserving the existing external resolver contract?
3. Which activation and invalidation events should agent proofs share with the sandbox tokens in proposed OSEP-0051?
4. Would the read-only target and declared headers cover the signing profiles you use? Which additional inputs would you need?
