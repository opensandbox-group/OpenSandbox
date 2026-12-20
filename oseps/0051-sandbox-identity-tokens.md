---
title: Server-Issued Sandbox Identity Tokens with a JWKS Endpoint
authors:
  - "@eugenelim"
  - "@noxlys"
creation-date: 2026-11-06
last-updated: 2026-12-20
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
| R2 | The server signs ES512 (ECDSA P-521 + SHA-512) JWTs with a configured `kid`. Signing keys are read from operator-provided files or Kubernetes Secrets; replicas share the same key material. |
| R3 | `GET /.well-known/jwks.json` (and `/v1/.well-known/jwks.json`) is public, requires no API key, returns RFC 7517 `{"keys": [...]}` containing all configured verification keys, and never includes private material. |
| R4 | Token claims are `iss` (configured issuer), `sub` (sandbox ID), `aud` (canonical destination authority), `iat`, `exp`, and `jti`; `opensandbox.io/tenant` is included when the server knows the sandbox tenant. |
| R5 | Tokens are minted on demand by a server-hosted OSEP-0025 exchange resolver. The resolver requires a valid OSEP-0025 `OpenSandbox-Egress-Credential` caller-authentication JWT bound to the request subject, so a sandbox cannot mint arbitrary identities by calling the resolver directly. |
| R6 | Egress receives the token as a resolver response header (default `Authorization: Bearer <jwt>`) and forwards it on the bound request. The sandbox never sees the token. |
| R7 | The resolver response may advertise `cache_ttl_seconds`; when present, egress caches the resolved headers per `(subject, credential, binding, destination authority)` for at most that TTL and never past token expiry minus 30 seconds. Cache entries are cleared on revision change, binding replacement, and sandbox teardown/resume. |
| R8 | A pause/resume or binding change produces a fresh token on the next resolve; no long-lived token is stored in the sandbox, workload spec, or vault. Old tokens remain valid only until their short `exp`. |
| R9 | Verification requires `alg=ES512`, a known `kid`, valid ES512 signature, exact `iss`, matching `aud`, and `exp`/`iat` within a ±30 second leeway. Gateways fetch keys only from the configured JWKS URL and cache them by `kid`. |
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
    Srv->>Srv: verify caller JWT, check subject, sign ES512 token (sub=sandboxId, aud=api.example.com:443)
    Srv-->>Egr: Authorization: Bearer <jwt> (+ cache_ttl_seconds)
    Egr->>GW: request with injected Authorization header
    GW->>Srv: GET /.well-known/jwks.json (cached by kid)
    GW->>GW: verify signature, iss, aud, exp, sub, tenant
```

The server-hosted resolver is a normal OSEP-0025 `https://` resolver endpoint at the lifecycle server. Operators configure an exchange credential whose endpoint includes the `/credential-vault` path prefix (for example `https://opensandbox-server:8080/credential-vault`, or `https://opensandbox-server:8080/v1/credential-vault` for the `/v1` alias), because OSEP-0025 appends `/resolve` to the endpoint path prefix, and a binding whose `auth` uses the typeless exchange form or the exchange credential. The response header name and scheme default to `Authorization` / `Bearer` and are configurable under `[identity]` so deployments that need a different header can avoid colliding with an existing upstream `Authorization` header.

### Notes/Constraints/Caveats

- The token is delivered only on requests that match an exchange binding. Static inline vaults are unaffected.
- Egress must be able to reach the lifecycle server's resolver endpoint and the server must be reachable by gateways at the configured JWKS URL. In Sidecar default-deny mode the resolver host stays outside the sandbox allowlist, matching OSEP-0025 guidance.
- The token is independent of the request method, path, and body; `aud` binds it to the destination authority. A gateway that needs a per-route audience should use a distinct authority or an external resolver.
- The tenant claim is attribution only, not an authorization grant. Gateways decide policy from `sub`, `aud`, and `opensandbox.io/tenant`.
- `sub` is the public sandbox ID. It is stable across pause/resume, while `jti`, `iat`, `exp`, and the signature are fresh for each minted token.
- The `typ` header is `JWT`; unknown header parameters are not required. `jku`, `x5u`, and `jwk` are not used and should be rejected by strict verifiers.

### Risks and Mitigations

- **Token replay or theft.** Tokens live only in egress memory and outbound request headers, are audience-bound, and expire within minutes. Gateways can additionally deduplicate `jti` within the TTL window if they need one-time use.
- **Sandbox mints tokens for another sandbox.** The server-hosted resolver requires a valid OSEP-0025 `OpenSandbox-Egress-Credential` and checks that its `sub` equals the resolver request's `subject` and the `kid` scope. A sandbox without the egress signing key gets `401`.
- **Signing key compromise.** Rotate `kid`, roll servers to the new active key, and remove the old key after `token_ttl_seconds + 30s`. The private key stays in server-readable files or Secrets, never in sandbox specs, env, or vault responses.
- **Key rotation breaks verification.** JWKS publishes all configured keys and gateways cache by `kid` with a short max-age; an unknown `kid` triggers a bounded JWKS refresh before rejecting.
- **Server outage blocks identity-bound traffic.** Exchange resolution already fails closed in OSEP-0025. Deployments that cannot tolerate this can keep non-identity bindings or external resolvers on unaffected hosts.
- **Cache serves a stale token after resume.** Cache entries are keyed by binding/revision and cleared on resume/teardown; the TTL is capped below token expiry, and old tokens expire quickly if a cache is missed.

## Design Details

### Configuration and key management

Add an optional `[identity]` section. The feature is disabled unless `enabled = true`; when enabled, `issuer` and at least one key are required.

```toml
[identity]
enabled = true
issuer = "https://opensandbox.example.com"
active_kid = "id.2026-12-20"
token_ttl_seconds = 300
cache_ttl_seconds = 60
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
- `token_ttl_seconds` defaults to 300 and is bounded (for example 30–900). `cache_ttl_seconds` defaults to 60 and is clamped to `token_ttl_seconds - 30`.
- On Kubernetes, the Helm chart mounts a Secret (for example `opensandbox-identity-signing`) read-only into the server Deployment; replicas share the same Secret. Key material is never mounted into sandbox Pods or written into workload specs.
- Reloading keys on `SIGHUP` or a file-watch is optional; rolling the server Deployment after updating the Secret is the documented rotation step.

### Token format and claims

Tokens are compact JWS with header `{"alg":"ES512","typ":"JWT","kid":"<active_kid>"}` and ES512 signatures encoded as JWS P1363 (132 bytes), matching OSEP-0025 caller authentication.

| Claim | Value |
|---|---|
| `iss` | Configured `identity.issuer`, exact string. |
| `sub` | Public sandbox ID (`sandboxId`), stable across pause/resume. |
| `aud` | Canonical destination authority from the resolver request's `destination.authority`: lowercase DNS name (IDNA A-label) or IP literal, with the port only when non-default for the request scheme (`https` default 443, `http` default 80). No path or query. |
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

1. Verify the `OpenSandbox-Egress-Credential` ES512 JWT (OSEP-0025 caller authentication) using the server's existing egress JWKS lookup. Reject missing, malformed, expired, or wrong-issuer callers with `401`.
2. Require `JWT.sub == body.subject` and enforce the `kid` scope rule (`sbx.*` matches its own sandbox; `pool.*` follows existing allowed-pool rules). The request body cannot override the subject.
3. Require `body.destination.scheme` to be `http` or `https` and derive the canonical `aud` from `body.destination.authority`; reject malformed authorities with `400`.
4. Look up the sandbox to confirm it exists and, when available, derive the tenant claim from its namespace mapping. A missing sandbox returns `404`. The lookup uses existing cached/informer data where possible and must not trigger a cluster-wide list.
5. Sign with `active_kid` and `identity.issuer`, set `cache_ttl_seconds` to the configured cache TTL (0 disables caching), and return the configured header/scheme. The response header value is redacted like any other OSEP-0025 header.
6. The endpoint is not API-key authenticated for egress callers; it relies on the OSEP-0025 caller JWT. `AuthMiddleware` must allow `POST /credential-vault/resolve` (and `/v1`) to reach the handler with the caller-auth header while keeping the public JWKS endpoint unauthenticated.

If identity is disabled, the route returns `501` with the existing "not configured" style. If signing fails, return `503`; never fall back to an unsigned or alternate-algorithm token.

### Egress delivery and caching

The resolver is used through the existing OSEP-0025 exchange credential (`source.type: "exchange"`, `endpoint: "https://<lifecycle-server>/credential-vault"`, so egress posts to `/credential-vault/resolve`) and typeless exchange binding auth. No new vault credential type or sandbox injection is required.

Example binding setup (via the existing credential-vault API):

```json
{
  "credentials": [
    { "name": "sandbox-identity", "source": { "type": "exchange", "endpoint": "https://opensandbox-server:8080/credential-vault" } }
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

Additive OSEP-0025 contract extension: when a resolver response includes `cache_ttl_seconds` (non-negative integer), egress may cache the response headers for that binding keyed by `(subject, credential, binding, destination authority)` for `min(cache_ttl_seconds, exp - now - 30s)`. The cache is memory-only, bounded, cleared when the vault revision or binding changes, when the sandbox is torn down, and when a resume/rebind invalidates the subject's cached resolutions. Resolvers that omit `cache_ttl_seconds` keep per-request semantics unchanged. If a cached token is within 30 seconds of expiry, egress resolves again.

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
- The endpoint is exempt from API-key authentication alongside the existing `/credential-vault/jwks/{kid}` route. Unknown paths return `404`; a disabled or unconfigured identity service returns `501`.
- Rotation procedure: add the new key and `kid` to `identity.keys` and `identity.active_kid`, roll the server so it signs with the new `kid` while still publishing the old public key, wait at least `token_ttl_seconds + 30s`, then remove the old key. Gateways refresh JWKS on an unknown `kid` and keep a bounded negative cache.
- Key material is independent of the egress caller-auth signing Secrets and the MITM CA Secrets so rotations do not interfere.

### Lifecycle and tenant attribution

- **Create:** no token is minted at create time; the first exchange resolve mints one on demand.
- **Pause/resume:** `sub` remains the sandbox ID; after resume the next resolve mints a fresh token with a new `jti` and `iat`, and cached entries for the subject are cleared. Tokens minted before pause remain valid only until `exp`.
- **Delete:** the sandbox lookup fails with `404` after deletion, so no new token is minted; existing tokens expire within the short TTL.
- **Tenant:** on Kubernetes, the tenant claim is derived from the sandbox namespace mapping (OSEP-0014) on the server, never from request headers. Docker and unknown mappings omit the claim. A future owner claim can be added without changing the token envelope.

### Gateway verification

A verifying gateway performs these checks on every request:

1. Extract the bearer token from the configured header; reject missing or malformed tokens with `401`.
2. Decode the protected header and require `alg=ES512`, `typ=JWT` (if present), and a `kid` matching the issuer's key set. Reject `none`, symmetric algorithms, and embedded key URLs.
3. Fetch or use a cached public key for `kid` from the configured JWKS URL, bounded to that URL; refresh once on an unknown `kid`, then reject.
4. Verify the ES512 signature, `iss == expected issuer`, `aud` equals one of the gateway's configured canonical authorities, and `iat`/`exp` are within a ±30 second leeway.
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
3. Add `POST /credential-vault/resolve` with OSEP-0025 caller-JWT verification, subject/sandbox checks, canonical audience formatting, tenant lookup, token signing, and error mapping.
4. Add the additive `cache_ttl_seconds` field to the resolver response contract and egress handling, including cache invalidation on revision change and resume.
5. Update `specs/sandbox-lifecycle.yml` with the JWKS and resolver paths and examples; regenerate SDK clients where the schema is exposed.
6. Document `[identity]` configuration, key rotation, gateway verification, and a reference verifier snippet or helper.

## Test Plan

- Config tests: disabled default; missing issuer/key fails startup; duplicate or invalid `kid` rejected; TTL and cache bounds clamped.
- Token tests: claims for a known sandbox, canonical `aud` formatting for default/non-default ports, IPv6 and IDN hosts, unique `jti`, tenant claim present/omitted, ES512 P1363 signature verified with the published JWK.
- Resolver tests: valid caller JWT succeeds; missing/expired/wrong-subject/wrong-kid-scope caller returns `401`; unknown sandbox returns `404`; disabled identity returns `501`; signing failure returns `503`; malformed destination returns `400`.
- JWKS tests: public keys only, multiple keys during rotation, no API key required, `/v1` alias, cache headers, disabled/unconfigured behavior, traversal/unknown paths.
- Rotation tests: old and new `kid` both verify during overlap; removing the old key makes old tokens fail after TTL; gateway unknown-`kid` refresh path.
- Egress tests: exchange binding injects the header and redacts it; `cache_ttl_seconds` caches within bounds and clears on revision change/resume/teardown; omitted field preserves per-request resolution; resolver failure denies without pass-through.
- Lifecycle tests: pause/resume mints a new token with the same `sub` and fresh `jti`; delete prevents new mints; tenant claim follows namespace mapping.
- Gateway integration: verify a request from sandbox A is accepted with `sub=A` and `aud` matching the gateway; a token for gateway B is rejected by gateway A; a token from sandbox A cannot be minted by calling the resolver without an egress caller credential.

## Drawbacks

The server becomes a runtime dependency for identity-bound requests (through the exchange resolver) and a public key distribution point. ES512 signing adds a small per-request cost unless egress caches tokens. Operators must manage signing key Secrets and gateway JWKS configuration. The token proves sandbox identity only; authorization policy remains with each gateway.

## Alternatives

- **Keep minting tokens in an external OSEP-0025 resolver.** Works for one deployment but duplicates signing, rotation, JWKS, and claim schemas and lacks server-side tenant attribution. This OSEP keeps external resolvers supported and adds a built-in option.
- **Reuse `/credential-vault/jwks/{kid}` and per-sandbox egress keys.** Those keys sign egress-to-resolver caller authentication and rotate with each sidecar incarnation; they do not represent a stable server-issued sandbox principal or a gateway-facing issuer. A separate server key set and `kid` namespace keeps rotations independent.
- **Ed25519 / EdDSA tokens.** Smaller and faster, but ES512 matches OSEP-0025's existing P-521 verifier ecosystem and ~256-bit classical strength.
- **Issue one long-lived token per sandbox at create time.** Easier to cache, but extends replay after pause/resume or deletion and requires revocation. On-demand minting with short TTL bounds exposure.
- **Put the token in sandbox env or files.** Any workload code can read and replay it; egress exchange injection keeps it outside the sandbox.

## Infrastructure Needed

No new service or dependency. The server uses existing `cryptography` P-521 support and the existing OSEP-0025 JWKS/caller-auth code paths. Egress reuses its exchange resolver client with the additive cache TTL field. Operators provide signing key files or a Kubernetes Secret and expose the server's JWKS endpoint to gateways.

## Upgrade & Migration Strategy

Existing deployments keep `[identity] enabled = false`; no endpoints or behavior change except that the resolver and JWKS routes answer `501` when called. Enabling identity requires configuring an issuer and keys, then rolling the server; gateways are configured with the issuer and JWKS URL. Exchange bindings pointing at the server resolver are additive and can be rolled back by removing the binding or disabling identity. Removing the old key after the overlap window completes rotation without invalidating valid tokens.
