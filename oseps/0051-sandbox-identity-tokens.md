---
title: Server-Issued Sandbox Identity Tokens with a JWKS Endpoint
authors:
  - "@eugenelim"
  - "@noxlys"
creation-date: 2026-11-06
last-updated: 2026-12-28
status: draft
---

# OSEP-0051: Server-Issued Sandbox Identity Tokens with a JWKS Endpoint

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintcaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Configuration and key management](#configuration-and-key-management)
  - [Token format and claims](#token-format-and-claims)
  - [Server-hosted exchange resolver](#server-hosted-exchange-resolver)
  - [Egress delivery and caching](#egress-delivery-and-caching)
  - [JWKS endpoint and rotation](#jwks-endpoint-and-rotation)
  - [Lifecycle and tenant attribution](#lifecycle-and-tenant-attribution)
  - [Gateway verification](#gateway-verification)
  - [Relationship to prior OSEPs](#relationship-to-prior-oseps)
  - [Implementation plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Add an optional, server-issued, short-lived, audience-bound JWT that identifies a sandbox to gateways and internal services without sharing an API key or placing a credential inside the sandbox. The lifecycle server signs the token and publishes its public keys at `GET /.well-known/jwks.json` (also under `/v1`). Egress delivers the token through the existing OSEP-0025 credential-vault exchange path, so the sandbox never sees it and the token is minted on demand per binding rather than once for the sandbox lifetime.

## Motivation

A gateway outside the sandbox (a model proxy, an MCP gateway, or an internal API) often needs to answer "which sandbox is calling, and for which tenant?" for authorization, rate limiting, and audit. Today the lifecycle API key identifies the deployment, not the caller. Source IP is meaningful only inside one network; in Fast Sandbox egress already maps connections to a sandbox, but a gateway on the other side cannot see that mapping. A token written into the sandbox can be read and replayed by anything running there.

OSEP-0025 exchange resolvers can already mint arbitrary headers per request, including a token with `subject` set to the sandbox ID. That works for one deployment, but every deployment then rebuilds signing, rotation, JWKS publishing, and a claim schema, and gateways cannot verify tokens consistently across deployments. The resolver request also carries only the sandbox ID, so tenant attribution requires a call back to the server.

This proposal gives the server a built-in, opt-in issuer and exchange resolver with one documented token and JWKS contract, while keeping the existing external-resolver path unchanged.

### Goals

- Issue short-lived, audience-bound ES512 JWTs for sandboxes when an operator enables the feature.
- Deliver tokens through the existing OSEP-0025 exchange path without injecting new files, env vars, or sidecars into the sandbox.
- Publish verification keys through a standard JWKS endpoint and document key rotation with an overlap window.
- Support offline verification by gateways with a fixed claim schema, including an optional server-derived tenant claim.
- Keep the feature off by default and preserve all existing API-key and exchange-resolver behavior.

### Non-Goals

- Replacing lifecycle API keys, user authentication, or OIDC for console users.
- Sandbox owner, role, or RBAC claims; those depend on server-side principal identity and per-sandbox ownership, which can add an owner claim later.
- Revoking an individual token before `exp`; short TTL and fresh minting on resume bound replay.
- Encrypting or signing request bodies.
- Automatically configuring gateways or publishing discovery metadata beyond the JWKS endpoint.
- Replacing OSEP-0025 external resolvers, or requiring the server-hosted resolver for inline vaults.

## Requirements

| ID | Requirement |
|---|---|
| R1 | The feature is optional and off by default (`[identity] enabled = false`). When disabled, the server-hosted resolver returns `501` and existing API-key clients are unaffected. |
| R2 | The server signs ES512 (ECDSA P-521 + SHA-512) JWTs with a configured `kid`. Only ES512 / P-521 keys are accepted in `identity.keys`. Signing keys are read from operator-provided files or Kubernetes Secrets; replicas share the same key material. |
| R3 | `GET /.well-known/jwks.json` (and `/v1/.well-known/jwks.json`) is public, requires no API key, returns RFC 7517 `{"keys": [...]}` containing all configured verification keys, and never includes private material. Every entry is an ES512 key (`kty=EC`, `crv=P-521`, `alg=ES512`); the endpoint never mixes in another key type or algorithm. |
| R4 | Token claims are `iss` (configured issuer), `sub` (sandbox ID), `aud` (a single JSON string: the canonical destination `scheme://host[:port]`), `iat`, `exp`, and `jti`; `opensandbox.io/tenant` is included when the server knows the sandbox tenant. |
| R5 | Tokens are minted on demand by a server-hosted OSEP-0025 exchange resolver. The resolver requires a valid OSEP-0025 `OpenSandbox-Egress-Credential` caller-authentication JWT whose `aud` equals this resolver's canonical OSEP-0025 audience and whose `sub` is bound to the request subject, so a sandbox cannot mint arbitrary identities by calling the resolver directly. `sbx.*` callers may only mint for their own sandbox and `pool.<pool>.*` callers only for sandboxes that belong to `<pool>` in that pool's tenant namespace (the scope binds the full namespaced pool, not the pool name alone). A token is minted only while the looked-up sandbox is in the `Running` state; `Pending`, `Pausing`, `Paused`, `Resuming`, `Stopping`, `Terminated`, `Failed`, or unknown states are rejected with `409`. |
| R6 | Egress receives the token as a resolver response header (default `Authorization: Bearer <jwt>`) and forwards it on the bound request. The sandbox never sees the token. |
| R7 | The resolver response may advertise `cache_ttl_seconds` when caching is enabled (omitted at the default `0`); when present, egress caches the resolved headers per `(subject, credential, binding, destination scheme and authority)` for at most `cache_ttl_seconds` measured from receipt, treating header values as opaque strings (it never parses the token or reads `exp`). The server clamps `cache_ttl_seconds <= token_ttl_seconds - 30` at mint time so cached entries always expire at least 30 seconds before token expiry. Cache entries are cleared on revision change, binding replacement, and sandbox teardown/resume. Cached requests reuse the same JWT and `jti`, so gateways that deduplicate `jti` for one-time use require the default `0` (per-request minting). Cache hits do not contact the resolver, so a TTL change takes effect only after existing entries expire or are invalidated. |
| R8 | A pause/resume or binding change produces a fresh token on the next resolve: Kubernetes resume recreates the sidecar keypair/incarnation and vault revision, and Docker resume bumps the sandbox vault revision before unpausing the in-place egress sidecar so cached entries are dropped; no long-lived token is stored in the sandbox, workload spec, or vault. Old tokens remain valid only until their short `exp`. |
| R9 | Verification requires `alg=ES512`, a known `kid`, valid ES512 signature, exact `iss`, matching `aud`, and `exp`/`iat` within a ±30 second leeway. `aud` must be a JSON string equal to the expected canonical destination; a token whose `aud` is a JSON array is rejected even if one entry matches. Gateways fetch keys only from the configured JWKS URL and cache them by `kid`. |
| R10 | Missing, malformed, or unreadable signing keys fail closed (`503`); the server never mints unsigned or default-key tokens. Key rotation supports at least two verification keys during the overlap window. |

## Proposal

```mermaid
sequenceDiagram
    participant GW as Gateway / upstream API
    participant Egr as Egress sidecar
    participant Srv as Lifecycle server
    participant Sandbox

    Sandbox->>Egr: outbound HTTPS request to api.example.com
    Egr->>Egr: policy + exchange binding match
    Egr->>Srv: POST /credential-vault/resolve (OpenSandbox-Egress-Credential)
    Srv->>Srv: verify caller JWT (aud/iss), check subject/pool scope and Running state, sign ES512 token (sub=sandboxId, aud=https://api.example.com)
    Srv-->>Egr: Authorization: Bearer <jwt> (+ cache_ttl_seconds)
    Egr->>GW: request with injected Authorization header
    GW->>Srv: GET /.well-known/jwks.json (cached by kid)
    GW->>GW: verify signature, iss, aud, exp, sub, tenant
```

The server-hosted resolver is a normal OSEP-0025 `https://` resolver endpoint at the lifecycle server. Operators configure an exchange credential whose endpoint includes the `/credential-vault` path prefix (for example `https://opensandbox.example.com/credential-vault`, or `https://opensandbox.example.com/v1/credential-vault` for the `/v1` alias), because OSEP-0025 appends `/resolve` to the endpoint path prefix, and a binding whose `auth` uses the typeless exchange form or the exchange credential. That endpoint also determines the canonical `aud` egress puts in the caller JWT (`credential-resolver@https://opensandbox.example.com/credential-vault` for the example), which must match the resolver's configured `caller_audience`. OSEP-0025 permits TCP resolvers only over `https://` (or loopback `http://`), while the default Helm deployment serves `opensandbox-server` as plain HTTP on Service port 80 and Uvicorn has no TLS listener. The resolver endpoint must therefore be a TLS-terminating address reachable from sandbox Pods — for example an Ingress, service-mesh sidecar, or TLS proxy in front of the server — whose certificate is trusted by the egress sidecar's system roots. The response header name and scheme default to `Authorization` / `Bearer` and are configurable under `[identity]` so deployments that need a different header can avoid colliding with an existing upstream `Authorization` header.

### Notes/Constraints/Caveats

- The token is delivered only on requests that match an exchange binding. Static inline vaults are unaffected.
- Egress must be able to reach the lifecycle server's resolver endpoint over TLS and the server must be reachable by gateways at the configured JWKS URL. The default Helm Service (`opensandbox-server:80`) is plain HTTP and Uvicorn has no TLS listener, so the resolver endpoint needs a TLS-terminating address in front of the server (see Egress delivery and caching). In Sidecar default-deny mode the resolver host stays outside the sandbox allowlist, matching OSEP-0025 guidance.
- The token is independent of the request method, path, and body; `aud` binds it to the destination scheme and authority (`scheme://host[:port]`). A gateway that needs a per-route audience should use a distinct authority or an external resolver.
- `cache_ttl_seconds` is omitted unless `[identity] cache_ttl_seconds > 0`; older egress sidecars strictly reject unknown response fields, so operators upgrade egress before enabling the cache field (see Egress delivery and caching).
- The tenant claim is attribution only, not an authorization grant. Gateways decide policy from `sub`, `aud`, and `opensandbox.io/tenant`.
- `sub` is the public sandbox ID. It is stable across pause/resume, while `jti`, `iat`, `exp`, and the signature are fresh for each minted token.
- The `typ` header is `JWT`; unknown header parameters are not required. `jku`, `x5u`, and `jwk` are not used and should be rejected by strict verifiers.

### Risks and Mitigations

- **Token replay or theft.** Tokens live only in egress memory and outbound request headers, are audience-bound, and expire within minutes. `aud` is minted as a single string and gateways reject array-valued `aud`, so a token carrying a list of audiences cannot be replayed at another service in the list. Gateways can additionally deduplicate `jti` within the TTL window if they need one-time use; because a positive `cache_ttl_seconds` reuses the cached JWT (and its `jti`) across matching requests, one-time-use gateways must run with `cache_ttl_seconds = 0` (the default) so every request gets a fresh token, otherwise legitimate repeated requests are rejected until the cache entry expires. When a live deployment switches from a positive TTL to `0`, cache hits keep serving existing entries without contacting the resolver until they expire (at most the previous TTL; the server clamps `cache_ttl_seconds` to `token_ttl_seconds - 30`, so cached entries expire before the token does), so before enabling one-time `jti` checks wait out that window or clear the cache by restarting/rebinding egress or changing the vault revision/binding.
- **Sandbox mints tokens for another sandbox.** The server-hosted resolver requires a valid OSEP-0025 `OpenSandbox-Egress-Credential` whose `aud` equals this resolver's canonical audience (so a JWT captured by another resolver cannot be replayed here), checks that its `sub` equals the resolver request's `subject`, and checks the `kid` scope: `sbx.*` is bound to its own sandbox, and `pool.<pool>.<version>` is bound to sandboxes assigned to `<pool>` in the same tenant namespace as the pool, so a compromised pool key cannot mint tokens for another pool or for a same-named pool in another tenant namespace. A sandbox without the egress signing key gets `401`.
- **Signing key compromise.** Rotate `kid` by first rolling the new public key out to every replica while the old `active_kid` stays active, then switching `active_kid` to the new key in a second rollout, and removing the old key after `token_ttl_seconds + 30s` (a `Recreate` deployment or another atomic switch of all replicas may combine the first two rollouts). The private key stays in server-readable files or Secrets, never in sandbox specs, env, or vault responses.
- **Key rotation breaks verification.** JWKS publishes all configured keys and gateways cache by `kid` with a short max-age; an unknown `kid` triggers a bounded JWKS refresh before rejecting. Because a rolling Deployment can serve old and new replicas concurrently, the new key must be published on every replica before `active_kid` switches to it, otherwise a gateway that refreshes against an old replica can miss the active `kid` and reject valid tokens.
- **Server outage blocks identity-bound traffic.** Exchange resolution already fails closed in OSEP-0025. Deployments that cannot tolerate this can keep non-identity bindings or external resolvers on unaffected hosts.
- **Cache serves a stale token after resume.** Cache entries are keyed by binding/revision and cleared on resume/teardown. Kubernetes resume already recreates the sidecar identity and vault revision; on Docker, where the egress sidecar is paused and unpaused in place, `resume_sandbox` bumps the sandbox vault revision (a revision-only update with unchanged bindings and credentials) before unpausing the sidecar, so the next resolve mints a fresh token even when the pause is shorter than `cache_ttl_seconds`. The server clamps the TTL below token expiry (`token_ttl_seconds - 30`), and old tokens expire quickly if a cache is missed.

## Design Details

### Configuration and key management

Add an optional `[identity]` section. The feature is disabled unless `enabled = true`; when enabled, `issuer`, `caller_audience`, and at least one key are required.

```toml
[identity]
enabled = true
issuer = "https://opensandbox.example.com"
caller_audience = "credential-resolver@https://opensandbox.example.com/credential-vault"
active_kid = "id.2026-12-20"
token_ttl_seconds = 300
# cache_ttl_seconds = 60  # optional; 0/unset omits the response field (default)
header = "Authorization"
scheme = "Bearer"

[[identity.keys]]
kid = "id.2026-12-20"
key_file = "/etc/opensandbox/identity/id.2026-12-20.key"

[[identity.keys]]
kid = "id.2026-11-20"
key_file = "/etc/opensandbox/identity/id.2026-11-20.key"
```

- `kid` must match `^id\.[a-z0-9][a-z0-9.-]{0,63}$` and contain no `..`, avoiding collisions with OSEP-0025 egress kids (`sbx.*`, `pool.*`).
- `key_file` points to an EC P-521 private key in PEM (PKCS#8 or SEC1). The server derives the public JWK at startup; invalid or missing keys fail startup when enabled.
- `issuer` is a non-empty operator-chosen identifier, normally the server's public base URL. It is compared exactly by verifiers.
- `caller_audience` is this resolver's own canonical OSEP-0025 audience in the format `credential-resolver@<scheme>://<lowercase-host>[:<non-default-port>][<path-prefix>]`, derived from the `source.endpoint` configured on the exchange credential including the `/credential-vault` (or `/v1/credential-vault`) path prefix. Caller JWTs must carry this exact `aud`; it is configured explicitly because the public TLS endpoint is fronted by an operator-managed proxy, so the server cannot infer it from the request `Host` header. A deployment whose egress bindings use both path-prefix aliases configures both canonical audiences (a single value or a list), and each caller JWT must exactly match one of them.
- `token_ttl_seconds` defaults to 300 and is bounded (for example 30–900). `cache_ttl_seconds` defaults to 0 (disabled) and is clamped to `token_ttl_seconds - 30`; when 0 the resolver omits the field from responses. Because existing egress sidecars strictly reject unknown response fields (`unknown_field`), operators upgrade egress before setting a positive value. Keep `cache_ttl_seconds = 0` when downstream gateways deduplicate `jti` for one-time use: a positive TTL reuses the same token and `jti` for cached requests. Lowering a positive TTL to `0` is not observed by cache hits until they expire, so drain the previous TTL or clear egress caches (restart/rebind or vault revision/binding change) before enabling one-time `jti` checks.
- On Kubernetes, the Helm chart mounts a Secret (for example `opensandbox-identity-signing`) read-only into the server Deployment; replicas share the same Secret. Key material is never mounted into sandbox Pods or written into workload specs.
- Reloading keys on `SIGHUP` or a file-watch is optional; rolling the server Deployment after updating the Secret is the documented rotation step. Because a `RollingUpdate` Deployment can run old and new replicas concurrently, rotation uses two rollouts: first add the new key to `identity.keys` while keeping the old `active_kid` so every replica publishes it, then set `active_kid` to the new key in a second rollout (or recreate all replicas atomically).

### Token format and claims

Tokens are compact JWS with header `{"alg":"ES512","typ":"JWT","kid":"<active_kid>"}` and ES512 signatures encoded as JWS P1363 (132 bytes), matching OSEP-0025 caller authentication.

| Claim | Value |
|---|---|
| `iss` | Configured `identity.issuer`, exact string. |
| `sub` | Public sandbox ID (`sandboxId`), stable across pause/resume. |
| `aud` | A single JSON string, never an array: canonical destination from the resolver request's `destination.scheme` and `destination.authority`: `<scheme>://<host>[:<port>]`, where `<scheme>` is `http` or `https`, `<host>` is a lowercase DNS name (IDNA A-label) or IP literal, and the port is present only when non-default for the scheme (`https` default 443, `http` default 80). Including the scheme keeps `http://host` and `https://host` distinct. No path or query. |
| `iat` | Issued-at time in Unix seconds. |
| `exp` | `iat + token_ttl_seconds` in Unix seconds. |
| `jti` | 128-bit random base64url identifier, unique per minted token. |
| `opensandbox.io/tenant` | Optional tenant name when the server can derive it from the sandbox's Kubernetes namespace or tenant configuration. Omitted on Docker or when unknown. |

No `scope`, `role`, or owner claims are defined in this OSEP. Gateways must ignore unknown claims for forward compatibility.

### Server-hosted exchange resolver

When `[identity] enabled = true`, the lifecycle server exposes an OSEP-0025-compatible resolver at `POST /credential-vault/resolve` (and `/v1/credential-vault/resolve`). It accepts the standard OSEP-0025 request body and returns the standard response plus an optional additive `cache_ttl_seconds` field.

```json
{
  "headers": { "Authorization": "Bearer <compact-jwt>" },
  "redactions": { "Authorization": ["Bearer <compact-jwt>"] },
  "cache_ttl_seconds": 60
}
```

Resolver rules:

1. Verify the `OpenSandbox-Egress-Credential` ES512 JWT (OSEP-0025 caller authentication) using the server's existing egress JWKS lookup, and require its `aud` to exactly equal a configured `identity.caller_audience` (the canonical OSEP-0025 resolver audience including the path prefix, so a caller JWT captured by another resolver cannot be replayed here). Reject missing, malformed, expired, wrong-issuer, or wrong-audience callers with `401`.
2. Require `JWT.sub == body.subject` and enforce the `kid` scope rule: `sbx.*` matches its own sandbox; `pool.<pool>.<version>` callers may only request sandboxes assigned to the same `(tenant namespace, pool)` as the pool that owns the key (the pool's tenant namespace comes from the `namespace` entry of its configured signing Secret, see rule 4, checked against the sandbox lookup in rule 4) and get `403` for a sandbox in another pool or in another tenant namespace's same-named pool. The request body cannot override the subject.
3. Require `body.destination.scheme` to be `http` or `https` and derive the canonical `aud` as `<scheme>://<canonical-host>[:<non-default-port>]` from `body.destination.scheme` and `body.destination.authority`; reject malformed schemes or authorities with `400`.
4. Look up the sandbox to confirm it exists and is in the `Running` state, verify its pool matches the caller's `pool.<pool>` scope when applicable (`403` on mismatch), and, when available, derive the tenant claim from its namespace mapping. A missing sandbox returns `404`; every other lifecycle state (`Pending`, `Pausing`, `Paused`, `Resuming`, `Stopping`, `Terminated`, `Failed`, or unknown) returns `409` so paused, terminating, or terminal sandboxes cannot mint fresh tokens (for example from a compromised `pool.<pool>.*` key or a cached `sbx.*` key during the JWKS cache window). Pool scope is matched against the full namespaced pool identity, never the pool name alone: Fast Sandbox resolves `poolRef` within each tenant's namespace, while OSEP-0025 pool kids `pool.<pool>.<version>` carry no namespace, so the `(pool kid -> tenant namespace)` binding is declared explicitly and resolved O(1) without a cluster-wide list. Each pool public-key Secret listed in `kubernetes.egress_signing_key_secrets` carries a `namespace` entry alongside `signing.pub` and `kid` naming the tenant namespace of the `SandboxPool` that owns the key; the server indexes `(pool name, version) -> namespace` from these configured entries (the same index it already reads for `GET /credential-vault/jwks/{kid}`). A `pool.<pool>.<version>` caller matches only when the looked-up sandbox's `poolRef` equals `<pool>` and its tenant namespace equals the Secret's `namespace`. All configured versions of the same pool name must declare the same namespace; a missing `namespace` entry, inconsistent versions, or a pool name bound to more than one namespace across configured entries fails closed with `403` for pool-scoped calls (and startup validation rejects inconsistent configured entries). Deployments using pool callers keep `SandboxPool` names unique across tenant namespaces because the kid grammar has no namespace component. No cross-namespace `SandboxPool` list (and no `HTTPTenantProvider.list_tenants()` enumeration) is consulted; the lookup uses existing cached/informer data where possible and must not trigger a cluster-wide list.
5. Sign with `active_kid` and `identity.issuer`, include `cache_ttl_seconds` only when the configured cache TTL is greater than 0 (0 omits the field), and return the configured header/scheme. The response header value is redacted like any other OSEP-0025 header.
6. The endpoint is not API-key authenticated for egress callers; it relies on the OSEP-0025 caller JWT. `AuthMiddleware` must allow `POST /credential-vault/resolve` (and `/v1`) to reach the handler with the caller-auth header while keeping the public JWKS endpoint unauthenticated.

If identity is disabled, the route returns `501` with the existing "not configured" style. If signing fails, return `503`; never fall back to an unsigned or alternate-algorithm token.

### Egress delivery and caching

The resolver is used through the existing OSEP-0025 exchange credential (`source.type: "exchange"`, `endpoint: "https://<lifecycle-server>/credential-vault"`, so egress posts to `/credential-vault/resolve`) and typeless exchange binding auth. No new vault credential type or sandbox injection is required.

Example binding setup (via the existing credential-vault API):

```json
{
  "credentials": [
    { "name": "sandbox-identity", "source": { "type": "exchange", "endpoint": "https://opensandbox.example.com/credential-vault" } }
  ],
  "bindings": [
    {
      "name": "model-proxy-identity",
      "match": { "schemes": ["https"], "hosts": ["model-proxy.internal"] },
      "auth": { "credential": "sandbox-identity" }
    }
  ]
}
```

Here `opensandbox.example.com` is a TLS-terminating address in front of the lifecycle server (for example an Ingress or an internal TLS proxy) that resolves from sandbox Pods. The default Helm Service (`opensandbox-server` on port 80 in `opensandbox-system`) is plain HTTP and does not expose port 8080, so `https://opensandbox-server:8080/credential-vault` cannot complete TLS; `kubectl port-forward ... 8080:80` is also plain HTTP on the client machine's loopback, not inside the sandbox Pod.

Additive OSEP-0025 contract extension: when a resolver response includes `cache_ttl_seconds` (non-negative integer), egress may cache the response headers for that binding keyed by `(subject, credential, binding, destination scheme and authority)` for at most `cache_ttl_seconds` measured from receipt of the resolver response. Egress keeps caching opaque to token format: it treats header values as opaque strings and does not parse JWTs, inspect `exp`, or assume the configured `header`/`scheme` carry a JWT (external resolvers sharing `cache_ttl_seconds` may return non-JWT values). The server owns the expiry headroom: it clamps `cache_ttl_seconds` to `token_ttl_seconds - 30` at mint time, so a cached entry always expires at least 30 seconds before the token's `exp` and egress never needs the token's expiry to bound the cache. The cache is memory-only, bounded, cleared when the vault revision or binding changes, when the sandbox is torn down, and when a resume/rebind invalidates the subject's cached resolutions. On Docker, `resume_sandbox` bumps the sandbox credential vault revision (a revision-only update with unchanged bindings and credentials) before unpausing the egress sidecar, so cached identity resolutions are dropped even though the sidecar container is unpaused in place; Kubernetes resume already recreates the sidecar keypair/incarnation and vault revision. Resolvers that omit `cache_ttl_seconds` keep per-request semantics unchanged. Every request served from the cache carries the same JWT and therefore the same `jti`; gateways that enforce one-time `jti` deduplication must be paired with `cache_ttl_seconds = 0` so egress mints a fresh token per request. Because cache hits do not re-contact the resolver, changing or omitting `cache_ttl_seconds` on the server takes effect only after existing entries expire or are invalidated; before enabling one-time `jti` deduplication at a gateway, drain the previous cache TTL (server-clamped to `token_ttl_seconds - 30`) or clear the cache by restarting/rebinding egress or changing the vault revision/binding.

Rollout compatibility: existing egress clients strictly reject unknown top-level response fields (`unknown_field`), so the server emits `cache_ttl_seconds` only when `[identity] cache_ttl_seconds > 0`; the default `0` omits it and keeps the frozen two-field (`headers`, `redactions`) response. Upgrade all egress sidecars to a version that accepts the optional field before enabling a positive cache TTL on the server; a server-first rollout with the default `0` is safe for old sidecars.

### JWKS endpoint and rotation

`GET /.well-known/jwks.json` (also `/v1/.well-known/jwks.json`) is public and returns all configured keys:

```json
{
  "keys": [
    {
      "kty": "EC",
      "crv": "P-521",
      "x": "<base64url>",
      "y": "<base64url>",
      "use": "sig",
      "alg": "ES512",
      "kid": "id.2026-12-20"
    }
  ]
}
```

- No `d` or other private material is ever returned. Responses set `Cache-Control: public, max-age=60` and include `X-Request-ID`.
- ES512 only: every entry has `kty=EC`, `crv=P-521`, and `alg=ES512`. A future key type or algorithm is not added to this JWKS; it gets its own JWKS endpoint and `kid` namespace, because some verifiers reject every token from an issuer whose JWKS contains an entry they cannot parse (for example Kubernetes API servers 1.35–1.37, [kubernetes/kubernetes#144924](https://github.com/kubernetes/kubernetes/issues/144924)). Rotation only swaps ES512 P-521 keys.
- The endpoint is exempt from API-key authentication alongside the existing `/credential-vault/jwks/{kid}` route. Unknown paths return `404`; a disabled or unconfigured identity service returns `501`.
- Rotation procedure (two rollouts when the Deployment uses `RollingUpdate`, since old and new replicas can serve concurrently and key reload is optional): first add the new key and `kid` to `identity.keys` while keeping the old `active_kid`, and roll all server replicas so every replica publishes the new public key in JWKS; then set `identity.active_kid` to the new `kid` and roll again so all replicas sign with it while still publishing the old key. Wait at least `token_ttl_seconds + 30s`, then remove the old key in a final rollout. A `Recreate` deployment or another atomic switch of all replicas may combine the first two rollouts. Gateways refresh JWKS on an unknown `kid` and keep a bounded negative cache; publishing the new key on every replica before activating it prevents a gateway that refreshes against an old replica from missing the active `kid` during the rollout.
- Key material is independent of the egress caller-auth signing Secrets and the MITM CA Secrets so rotations do not interfere.

### Lifecycle and tenant attribution

- **Create:** no token is minted at create time; the first exchange resolve mints one on demand.
- **Pause/resume:** `sub` remains the sandbox ID; after resume the next resolve mints a fresh token with a new `jti` and `iat`, and cached entries for the subject are cleared. Kubernetes resume already recreates the sidecar keypair/incarnation and vault revision; on Docker, where `pause_sandbox`/`resume_sandbox` pause and unpause the egress sidecar in place, `resume_sandbox` bumps the sandbox credential vault revision before unpausing the sidecar so egress drops cached identity resolutions even when the pause is shorter than `cache_ttl_seconds`. Tokens minted before pause remain valid only until `exp`.
- **Paused, stopping, or terminal sandboxes do not mint:** the resolver requires the sandbox to be `Running` (rule 4), so a paused sandbox, or one that is pausing, resuming, stopping, terminated, or failed, receives `409` instead of a fresh token.
- **Delete:** the sandbox lookup fails with `404` after deletion, so no new token is minted; existing tokens expire within the short TTL.
- **Tenant:** on Kubernetes, the tenant claim is derived from the sandbox namespace mapping (OSEP-0014) on the server, never from request headers. Docker and unknown mappings omit the claim. A future owner claim can be added without changing the token envelope.

### Gateway verification

A verifying gateway performs these checks on every request:

1. Extract the bearer token from the configured header; reject missing or malformed tokens with `401`.
2. Decode the protected header and require `alg=ES512`, `typ=JWT` (if present), and a `kid` matching the issuer's key set. Reject `none`, symmetric algorithms, and embedded key URLs.
3. Fetch or use a cached public key for `kid` from the configured JWKS URL, bounded to that URL; refresh once on an unknown `kid`, then reject.
4. Verify the ES512 signature, `iss == expected issuer`, `aud` is a JSON string equal to one of the gateway's configured canonical destinations (`scheme://host[:port]`), and `iat`/`exp` are within a ±30 second leeway. Reject a token whose `aud` is a JSON array even if one entry matches, since any other service in the list could replay it.
5. Treat `sub` as the authenticated sandbox ID and `opensandbox.io/tenant` as attribution for authorization, rate limiting, and audit. Reject empty `sub` or missing `aud`.

### Relationship to prior OSEPs

- **OSEP-0012 / OSEP-0025:** Adds a server-hosted exchange resolver and an additive `cache_ttl_seconds` response field; existing exchange and inline vaults are unchanged.
- **OSEP-0014:** Supplies the tenant namespace mapping used for the optional tenant claim.
- **OSEP-0011:** Secures inbound routes to a sandbox; this OSEP covers outbound sandbox identity.
- **OSEP-0032:** FastPath caller authentication uses Kubernetes ServiceAccount tokens for server/gateway callers; sandbox identity tokens are a separate principal and key set.
- **OSEP-0033:** MCP OAuth resource-server support handles user authorization for MCP; sandbox identity tokens can serve as an additional client identity for gateways.

### Implementation plan

1. Add `[identity]` configuration parsing, key loading, JWKS derivation, and unit tests for config validation and key rotation.
2. Add `GET /.well-known/jwks.json` (and `/v1`) with auth exemption, cache headers, and tests.
3. Add `POST /credential-vault/resolve` with OSEP-0025 caller-JWT verification (including the exact canonical resolver-audience check), subject/sandbox lookup with the `Running`-state check, namespace-aware pool-scope checks resolved from the `namespace` entry of configured pool signing Secrets, canonical `scheme://host[:port]` audience formatting, tenant lookup, token signing, and error mapping.
4. Add the additive `cache_ttl_seconds` field to the resolver response contract (emitted only when configured > 0, clamped to `token_ttl_seconds - 30`) and opaque egress caching, including cache invalidation on revision change and resume (and the Docker `resume_sandbox` revision bump before unpausing the sidecar).
5. Update `specs/sandbox-lifecycle.yml` with the JWKS and resolver paths and examples; regenerate SDK clients where the schema is exposed.
6. Document `[identity]` configuration, key rotation, gateway verification, and a reference verifier snippet or helper.

## Test Plan

- Config tests: disabled default; missing issuer/`caller_audience`/key fails startup; duplicate or invalid `kid` rejected; non-ES512 / non-P-521 keys rejected; TTL and cache bounds clamped.
- Token tests: claims for a known sandbox, `aud` emitted as a single JSON string, canonical `aud` formatting for default/non-default ports and scheme distinction (`http://host` vs `https://host`), IPv6 and IDN hosts, unique `jti`, tenant claim present/omitted, ES512 P1363 signature verified with the published JWK.
- Resolver tests: valid caller JWT succeeds; missing/expired/wrong-audience (for example a caller JWT minted for another resolver host, scheme, port, or path prefix)/wrong-subject/wrong-kid-scope caller returns `401`; a `pool.<pool>.*` caller requesting a sandbox from another pool or from another tenant namespace's same-named pool returns `403` (the tenant namespace comes from the pool signing Secret's `namespace` entry; a pool name mapped to more than one namespace or a missing `namespace` entry fails closed); unknown sandbox returns `404`; a `Pending`, `Pausing`, `Paused`, `Resuming`, `Stopping`, `Terminated`, or `Failed` sandbox returns `409`; disabled identity returns `501`; signing failure returns `503`; malformed destination returns `400`.
- JWKS tests: public keys only, every key is `kty=EC`/`crv=P-521`/`alg=ES512` (no mixed key types), multiple keys during rotation, no API key required, `/v1` alias, cache headers, disabled/unconfigured behavior, traversal/unknown paths.
- Rotation tests: old and new `kid` both verify during overlap; the two-phase rollout publishes the new `kid` on every replica before activation so a gateway refreshing against an old replica still sees it; removing the old key makes old tokens fail after TTL; gateway unknown-`kid` refresh path.
- Egress tests: exchange binding injects the header and redacts it; `cache_ttl_seconds` caches for `received_at + cache_ttl_seconds` (server-clamped to `token_ttl_seconds - 30`) and clears on revision change/resume/teardown; opaque non-JWT header values cache identically and egress never parses token expiry; omitted field preserves per-request resolution and the default server response stays compatible with the strict two-field decoder; cached hits reuse the same JWT and `jti` while `cache_ttl_seconds = 0` resolves and mints a fresh `jti` per request, and lowering the advertised TTL is not observed until existing entries expire or are invalidated; resolver failure denies without pass-through.
- Lifecycle tests: pause/resume mints a new token with the same `sub` and fresh `jti`; Docker `resume_sandbox` bumps the vault revision before unpausing the sidecar so a pause shorter than the cache TTL still mints a fresh token on the next resolve; a paused sandbox returns `409` at mint time; delete prevents new mints; tenant claim follows namespace mapping.
- Gateway integration: verify a request from sandbox A is accepted with `sub=A` and `aud` matching the gateway; a token for gateway B is rejected by gateway A; a token whose `aud` is a JSON array containing gateway A's audience (and another service's) is rejected; a token from sandbox A cannot be minted by calling the resolver without an egress caller credential, and a pool key from one tenant namespace cannot mint for a same-named pool in another namespace.

## Drawbacks

The server becomes a runtime dependency for identity-bound requests (through the exchange resolver) and a public key distribution point. ES512 signing adds a small per-request cost unless egress caches tokens. Operators must manage signing key Secrets and gateway JWKS configuration. The token proves sandbox identity only; authorization policy remains with each gateway.

## Alternatives

- **Keep minting tokens in an external OSEP-0025 resolver.** Works for one deployment but duplicates signing, rotation, JWKS, and claim schemas and lacks server-side tenant attribution. This OSEP keeps external resolvers supported and adds a built-in option.
- **Reuse `/credential-vault/jwks/{kid}` and per-sandbox egress keys.** Those keys sign egress-to-resolver caller authentication and rotate with each sidecar incarnation; they do not represent a stable server-issued sandbox principal or a gateway-facing issuer. A separate server key set and `kid` namespace keeps rotations independent.
- **Ed25519 / EdDSA tokens.** Smaller and faster, but ES512 matches OSEP-0025's existing P-521 verifier ecosystem and ~256-bit classical strength.
- **Issue one long-lived token per sandbox at create time.** Easier to cache, but extends replay after pause/resume or deletion and requires revocation. On-demand minting with short TTL bounds exposure.
- **Put the token in sandbox env or files.** Any workload code can read and replay it; egress exchange injection keeps it outside the sandbox.

## Infrastructure Needed

No new service or dependency. The server uses existing `cryptography` P-521 support and the existing OSEP-0025 JWKS/caller-auth code paths. Egress reuses its exchange resolver client with the optional additive cache TTL field (emitted only when enabled). Operators provide signing key files or a Kubernetes Secret, expose the server's JWKS endpoint to gateways, and expose the resolver path over TLS at an address reachable from sandbox Pods (the default Helm Service is plain HTTP on port 80).

## Upgrade & Migration Strategy

Existing deployments keep `[identity] enabled = false`; no endpoints or behavior change except that the resolver and JWKS routes answer `501` when called. Enabling identity requires configuring an issuer, the resolver's canonical `caller_audience` (matching the exchange credential's `source.endpoint`, including its path prefix), and keys, exposing the server's `/credential-vault` path through a TLS-terminating endpoint reachable from sandbox Pods, then rolling the server; gateways are configured with the issuer, JWKS URL, and canonical destination audiences (`scheme://host[:port]`). Upgrade egress sidecars to a version that accepts the optional `cache_ttl_seconds` response field before setting `[identity] cache_ttl_seconds > 0`; with the default `0` the resolver omits the field and older egress sidecars accept the two-field response unchanged. When moving a deployment from a positive `cache_ttl_seconds` to `0` ahead of enabling one-time `jti` checks at gateways, first drain the previous cache TTL (server-clamped to `token_ttl_seconds - 30`) or clear egress caches via restart/rebind or a vault revision/binding change, because cache hits do not contact the resolver and keep serving the old JWT until expiry. Deployments using `pool.<pool>.*` callers add a `namespace` entry naming the pool's tenant namespace to each pool signing Secret listed in `kubernetes.egress_signing_key_secrets`; Secrets without it remain valid for OSEP-0025 egress caller authentication but pool-scoped identity requests fail closed with `403`. Exchange bindings pointing at the server resolver are additive and can be rolled back by removing the binding or disabling identity. Removing the old key after the overlap window completes rotation without invalidating valid tokens; on a `RollingUpdate` Deployment, publish the new key to every replica while the old `active_kid` is still active, then switch `active_kid` in a second rollout (or recreate all replicas atomically) so no replica signs with a `kid` that an old replica's JWKS omits.
