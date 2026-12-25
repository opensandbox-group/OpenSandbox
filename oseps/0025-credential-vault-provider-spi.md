---
title: Credential Vault Exchange and Delegated Header Resolution
authors:
  - "@Pangjiping"
creation-date: 2026-10-28
last-updated: 2026-12-16
status: implementing
---

# OSEP-0025: Credential Vault Exchange and Delegated Header Resolution

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
  - [Follow-ups (declared, non-blocking)](#follow-ups-declared-non-blocking)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Credential and Binding Model](#credential-and-binding-model)
  - [API](#api)
  - [Usage Demos](#usage-demos)
  - [Request Handling](#request-handling)
  - [Resolver Contract](#resolver-contract)
  - [Resolver Caller Authentication](#resolver-caller-authentication)
  - [Example Instantiations](#example-instantiations)
  - [Fast Sandbox Profile](#fast-sandbox-profile)
  - [Observability](#observability)
  - [Relationship to Prior OSEPs](#relationship-to-prior-oseps)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Credential Vault (OSEP-0012) handles static secrets: callers pass inline values, and egress injects pre-rendered headers.

This proposal adds one dynamic building block: **exchange credentials**. Instead of holding a static value, an exchange credential points to a header-resolver service (`unix://` socket or `https://` endpoint). When an outbound request matches an exchange binding, egress calls that resolver to fetch fresh headers and injects them into the request.

The resolver is a black box to the vault. Egress does not care how it runs, how it mints or signs tokens, or how it caches. All OSEP-0012 safety rules still apply: binding matching, egress policy checks, fail-closed errors, revisions, auditing, and response redaction.

## Motivation

Two gaps remain after OSEP-0012:

1. **Short-lived, request-bound credentials cannot be static.** Identities such as SPIFFE SVIDs, STS tokens, and request signatures depend on the target host, method, path, or headers. They cannot be supplied upfront or pre-rendered at vault creation.
2. **Ad-hoc signing workarounds bypass the policy plane.** Today, teams rely on custom mitm addons and per-sandbox signing daemons. These skip egress policy checks, ambiguity checks, auditing, and fail-closed handling, and often force sandbox apps to opt in with custom headers.

### Goals

1. Add an `exchange` credential source pointing to a resolver URI (`unix://`, `https://`, or loopback `http://`).
2. Add a typeless binding auth form (`auth: { credential: "..." }`) that resolves headers per request via that resolver.
3. Define one simple HTTP/JSON resolver contract across all transports.
4. Fail closed on errors or timeouts, redact returned headers on every response, and never persist or expose exchanged values.
5. Pass the sandbox identity (`sandboxId`) from egress so one resolver can serve many sandboxes in both Sidecar and Fast Sandbox profiles.
6. Keep `inline`-only vaults 100% unchanged.

### Non-Goals

1. Turning Credential Vault into a general secret manager.
2. Dictating how resolvers are deployed, how they authenticate upstream, or how they cache/rotate tokens.
3. Putting scope or audience policy into the vault API; resolvers derive scope from request context.
4. Connection-level injection (mTLS / X.509 SVID); injection stays at the HTTP header layer.
5. Adding new sandbox-facing lifecycle APIs; callers keep using the existing Credential Vault API.

### Follow-ups (declared, non-blocking)

1. **Soak and performance testing** — long-running stability and latency benchmarks across transports and profiles.
2. **Body signing** — extending resolver inputs with a request body digest (requires buffering and hashing the body before resolution).
3. **Full OSEP-0023 integration and shutdown draining** — live revision runtime support (tracked in issue #2562) and graceful draining of in-flight resolutions on shutdown.

## Requirements

| ID | Requirement | Priority |
|---|---|---|
| R1 | Add an `exchange` credential source with a resolver URI (`unix://`, `https://`, or loopback-only `http://`); keep `inline` unchanged and reject unknown types | Must Have |
| R2 | A binding with no `type` (only `credential`) resolves headers per request through that exchange credential's resolver | Must Have |
| R3 | Static auth types bind only to static sources; typeless auth binds only to `exchange` sources; reject mismatches at validation | Must Have |
| R4 | Only egress may call the resolver; sandboxes must not be able to call it directly to mint credentials | Must Have |
| R5 | Fail closed on resolver error or timeout: return `407` for buffered requests, kill the stream for streamed requests | Must Have |
| R6 | Egress derives the subject from connection state (`sandboxId`) and never accepts a client-supplied subject | Must Have |
| R7 | Identical behavior in Sidecar and Fast Sandbox profiles | Must Have |
| R8 | Vault reads, diagnostics, and logs never expose exchanged credential values | Must Have |
| R9 | Redact every resolver-returned header (by name, value, and rendered variants) from response headers; resolver redaction hints are additive only | Must Have |
| R10 | Audit logs record resolver name, outcome, target host, and subject — never secret values | Must Have |
| R11 | Egress enforces a resolution timeout; resolver caching/refresh stays hidden behind the contract | Must Have |
| R12 | Never write exchanged values to disk; restarts recover from policy alone | Must Have |
| R13 | Include exchange binding hosts in the OSEP-0023 TLS decrypt set in both profiles | Should Have |
| R14 | Bound resolver responses before decoding (total bytes, header count, value length, redaction count); deny on overflow | Must Have |
| R15 | Multiple bindings matching one request compose additively in deterministic order when their injected headers and substitution surfaces do not overlap; any collision fails closed, sibling static secrets never leak to resolvers, and redactions merge | Must Have |

## Proposal

### Notes/Constraints/Caveats

1. **Strictly opt-in.** Vaults using only `inline` credentials behave identically to before.
2. **Trust boundary depends on transport.** `unix://` sockets are isolated by OS permissions. For `https://` (and loopback `http://`), egress enforces ES512 JWT caller authentication (detailed below) because transparent interception in Sidecar mode re-originates sandbox traffic under the same MITM UID; resolvers must verify `OpenSandbox-Egress-Credential` rather than relying on network reachability alone.
3. **Subject is a routing key, not a permission grant.** Egress only tells the resolver *which* sandbox made the request. The resolver decides what identity that sandbox gets.
4. **Resolver failure means denial.** Unreachable, slow, or malformed resolver responses fail closed — traffic is never forwarded without credentials.
5. **Version skew fails closed.** An older egress that does not support exchange must reject exchange vaults rather than silently ignoring them.
6. **Slow resolvers stay isolated.** Per-request timeouts keep one slow resolver from blocking unrelated traffic.
7. **Responses are memory-bounded (R14).** Egress caps response size, header count, value length, and redaction count before decoding so one broken resolver cannot exhaust egress memory.
8. **Sidecar default-deny reachability is operator-managed.** Egress does not punch holes in its own OUTPUT rules. Under `dns+nft` default-deny, operators allow egress-only reachability (for example via the existing MITM UID exclusion mechanism) — never via the sandbox's own `NetworkPolicy`, which would expose the resolver to the sandbox (violating R4).

### Risks and Mitigations

| Risk | Impact | Mitigation |
|---|---|---|
| Sandbox calls resolver directly | Full policy bypass | Socket permissions for `unix://`; ES512 JWT caller auth for TCP (`https://` / loopback `http://`) |
| Client spoofs subject | Cross-sandbox credential theft | Egress always supplies `sandboxId`; protocol never accepts a client-declared subject |
| Exchanged secrets leak in logs or API reads | Credential exposure | Values live per request only, are never persisted, and are redacted by name and value |
| Resolver outage breaks bound traffic | Availability drop | Intentional fail-closed design; monitor resolver health; static bindings stay unaffected |
| Oversized resolver response | Egress OOM in shared pools | Hard response envelope caps enforced before JSON decoding (R14) |

## Design Details

### Credential and Binding Model

We keep the OSEP-0012 split: a **credential** says *where* to get headers, and a **binding** says *when* to inject them. One exchange credential can serve many bindings.

```mermaid
flowchart LR
    subgraph C["🗂️ Credential — where to resolve"]
        E["source.type: exchange<br/>endpoint: unix:///run/spi/spi.sock<br/>or https://resolver.internal"]
    end
    subgraph B["📋 Binding — when to trigger"]
        M["match: hosts · paths · methods<br/>auth → credential (no type = exchange)"]
    end
    M -->|"per request, called by egress"| E
    classDef cred fill:#E6E6FA,stroke:#333,stroke-width:2px,color:darkblue
    classDef binding fill:#90EE90,stroke:#333,stroke-width:2px,color:darkgreen
    class C cred
    class B binding
```

### API

Existing endpoints stay the same; only the JSON schemas expand.

| Operation | Behavior |
|---|---|
| `POST /credential-vault` | Create vault and activate revision 1 |
| `GET /credential-vault` (+ `/credentials`, `/bindings`) | Return sanitized metadata (never secret values) |
| `PATCH /credential-vault` | Atomically update vault with optional `expectedRevision` |
| `DELETE /credential-vault` | Revoke vault and clear runtime state |

Schema example:

```jsonc
{
  "credentials": [
    { "name": "gh-token", "source": { "type": "inline", "value": "..." } },        // static (unchanged)
    { "name": "spi-signer",
      "source": { "type": "exchange", "endpoint": "unix:///run/spi/spi.sock" } },  // local UDS resolver
    { "name": "corp-resolver",
      "source": { "type": "exchange", "endpoint": "https://header-resolver.internal" } }
  ],
  "bindings": [
    { "name": "github-read",
      "match": { "hosts": ["api.github.com"], "methods": ["GET"], "paths": ["/repos/*"] },
      "auth": { "type": "bearer", "credential": "gh-token" } },
    { "name": "internal-api",
      "match": { "hosts": ["*.internal.example.com"], "paths": ["/*"] },
      "auth": { "credential": "spi-signer" } }                                     // no "type" => exchange
  ]
}
```

Validation rules:

- **Cross-lock**: Static auth (`bearer`, `basic`, `apiKey`, `customHeaders`) must reference an `inline` credential. Typeless auth (`{ "credential": "..." }`) must reference an `exchange` credential, because the resolver returns the full header set and needs no render type. Mismatches return `400`.
- **Endpoint schemes**: Allow `unix://`, `https://`, and loopback-only `http://` (`localhost`, `127.0.0.1`, `[::1]`). Reject all other schemes with `400`.
- **Header safety**: Returned headers go through the same hop-by-hop and reserved-name blocklist as static headers.
- **Overlapping bindings (R15)**: Overlapping bindings (e.g., wildcard exchange + exact-host static) are allowed if their headers (case-insensitive) and substitution surfaces do not overlap. Static overlaps fail at write time (`400`); dynamic overlaps fail per request (`403` / kill).

Field summary:

| Field | Meaning |
|---|---|
| `source.type: "exchange"` | Marks this credential as a resolver endpoint instead of a static secret |
| `source.endpoint` | Resolver URI (`unix://`, `https://`, or loopback `http://`) |
| `match` | Hosts, paths, and methods that trigger resolution |
| `auth.credential` (no `type`) | Links a binding to an exchange credential |
| binding `name` | Audit log label only (never a metric label) |

### Usage Demos

**Demo 1 — Local UDS signing service**

```jsonc
POST /credential-vault
{
  "credentials": [
    { "name": "spi-signer",
      "source": { "type": "exchange", "endpoint": "unix:///run/spi/spi.sock" } }
  ],
  "bindings": [
    { "name": "internal-api",
      "match": { "hosts": ["*.internal.example.com"], "paths": ["/*"] },
      "auth": { "credential": "spi-signer" } }
  ]
}
```

Sandbox code stays completely normal:

```python
requests.get("https://api.internal.example.com/v1/foo")
```

Upstream receives fresh auth/signature headers; the sandbox never sees them. If the resolver is down, the sandbox gets `407`.

**Demo 2 — Shared HTTPS resolver across bindings**

```jsonc
POST /credential-vault
{
  "credentials": [
    { "name": "corp-resolver",
      "source": { "type": "exchange", "endpoint": "https://header-resolver.internal" } }
  ],
  "bindings": [
    { "name": "team-a",
      "match": { "hosts": ["api.team-a.internal"], "paths": ["/*"] },
      "auth": { "credential": "corp-resolver" } },
    { "name": "team-b",
      "match": { "hosts": ["*.team-b.internal"], "methods": ["GET", "POST"], "paths": ["/v1/*"] },
      "auth": { "credential": "corp-resolver" } }
  ]
}
```

One central service serves both policies and picks the right identity using the `subject` egress sends.

**Demo 3 — Adding a binding at runtime**

```jsonc
PATCH /credential-vault
{
  "expectedRevision": 7,
  "bindings": {
    "add": [
      { "name": "registry",
        "match": { "hosts": ["registry.internal"], "paths": ["/v2/*"] },
        "auth": { "credential": "corp-resolver" } }
    ]
  }
}
```

### Request Handling

Vault snapshots only store a marker for exchange bindings; actual resolution happens only when a matching request arrives.

```mermaid
flowchart TD
    A(["🚀 bound request arrives"]) --> C{"binding match"}
    C -->|"no match"| Z(["✅ ordinary egress, untouched"])
    C -->|"static (bearer, apiKey, …)"| S["inject pre-rendered headers<br/>(unchanged)"]
    C -->|"exchange"| R["call resolver endpoint"]
    R --> OK{"resolve ok?"}
    OK -->|"yes"| I["inject returned headers<br/>+ per-request redactions"]
    I --> FWD(["✅ forward"])
    S --> FWD
    OK -->|"no: error / timeout / binding invalidated"| F(["❌ fail closed:<br/>407 non-streamed · kill streamed"])
    classDef ok fill:#90EE90,stroke:#333,stroke-width:2px,color:darkgreen
    classDef proc fill:#87CEEB,stroke:#333,stroke-width:2px,color:darkblue
    classDef err fill:#FFB6C1,stroke:#DC143C,stroke-width:2px,color:black
    class Z,FWD ok
    class A,C,S,R,I proc
    class F err
```

```mermaid
sequenceDiagram
    autonumber
    participant App as 🧩 Sandbox app
    participant Egr as ⚙️ egress (vault + proxy)
    participant Res as 🔀 resolver (UDS or HTTPS)
    participant Up as 🌐 upstream

    App->>Egr: outbound HTTPS (transparent intercept)
    Egr->>Egr: match binding → exchange → derive sandboxId
    Egr->>Res: POST /resolve {subject, credential, binding, destination, request}
    Note over Res: mint / sign headers (resolver-internal)
    Res-->>Egr: 200 {headers, redactions}
    Egr->>Up: forward with injected headers
    Up-->>Egr: response
    Egr-->>App: response (exchanged values redacted)

    alt error / timeout / invalidated
        Egr--xApp: 407 (buffered) or kill (streamed)
    end
```

**Failure and invalidation rules:**
- Any non-200 response or timeout denies that request only; it never passes through and never poisons later requests.
- Each resolution is pinned to the captured binding state and subject. An unrelated patch does not cancel an in-flight resolve, but deleting/replacing the captured binding, deleting the vault, or replacing the subject discards the result before injection.

**When multiple bindings match one request (R15):**
1. Collect all matching bindings in deterministic order (exact host before wildcard, then binding name).
2. Run path-ambiguity checks and static conflict checks first; any failure returns `403` / kill before calling any resolver.
3. Call matched exchange resolvers using the **original, unmutated client headers** within one shared timeout so sibling static secrets never leak to resolvers. If any resolve fails, abort the whole request (`407` / kill) without applying static bindings.
4. Check all static and resolved headers for case-insensitive name collisions; any collision fails closed (`403` / kill).
5. Commit atomically: run static substitutions, apply delete-then-set header injection, merge all response redactions and by-name header suppressions, and log all applied bindings.

### Resolver Contract

All transports use the same HTTP/JSON API: `POST` with `Content-Type: application/json`.

- **Path**: Always `/resolve` (or `<endpoint-path-prefix>/resolve` for `https://` and `http://`).
- **`Host` header**: The endpoint authority for `https://`/`http://`, and literal `localhost` for `unix://`.

```jsonc
// Request: egress → resolver
{
  "subject": "<sandboxId>",    // set by egress; identical in Sidecar and Fast Sandbox
  "credential": "spi-signer",
  "binding": "internal-api",
  "destination": {             // verified target connection, not client Host header
    "scheme": "https",
    "authority": "api.internal.example.com:443",
    "sni": "api.internal.example.com"
  },
  "request": {
    "method": "GET",
    "host": "api.internal.example.com",
    "path": "/v1/foo?a=1",     // full request target including query string
    "headers": {}
  }
}

// Response: 200 OK ("redactions" is optional and additive only)
{
  "headers": { "authorization": "Bearer ...", "x-signature": "..." },
  "redactions": { "authorization": ["Bearer ..."] }
}
```

Key contract points:
- `destination` carries the verified connection target (`scheme`, `authority`, `sni`) so resolvers can bind proofs to the real destination.
- `request.path` is the exact admitted target including query string, never normalized or stripped.
- `subject` is always the external `sandboxId` (never a raw IP, never client-supplied).

Resolver requirements:

| Requirement | Why |
|---|---|
| Reachable only by egress | Prevents sandboxes from minting credentials directly (R4) |
| Concurrent-safe and read-only | Egress sends resolves in parallel |
| Replies within the vault timeout | Slower responses fail closed |
| Stays inside response size/count limits | Protects shared egress memory (R14) |
| Per-request semantics | Headers depend on request context |
| Down = deny | Never falls back to unauthenticated pass-through |

**Caller authentication**: For TCP resolvers (`https://` and loopback `http://`), egress attaches an ES512 JWT in `OpenSandbox-Egress-Credential` (detailed below) and rejects TCP exchange vaults when signing keys are unavailable. `unix://` resolvers rely on OS socket permissions and do not carry this header.

### Resolver Caller Authentication

To secure TCP resolvers (`https://` and loopback `http://`) without sharing static secrets with every resolver, egress signs a short-lived **ES512** (ECDSA P-521 + SHA-512, ~256-bit classical strength, FIPS 140-3 aligned) JWT and sends it in one header:

```http
OpenSandbox-Egress-Credential: <compact JWT>
```

Resolvers verify the JWT offline using public keys fetched from the lifecycle server's JWKS endpoint. `unix://` resolvers do not use this header — OS socket permissions remain their boundary.

A resolver enforces three simple checks on every request:
1. **`aud` matches itself** — a token captured by resolver A cannot be replayed to resolver B (or to another path prefix behind a shared gateway).
2. **`sub` matches the request body** — `JWT.sub` must equal `body.subject`, and the resolver must trust `JWT.sub` as the authoritative sandbox ID.
3. **`kid` matches its allowed scope** — a Sidecar key (`sbx.*`) can only sign for its own `sandboxId`, preventing a compromised sidecar from impersonating another sandbox. Fast Sandbox resolvers can also restrict `pool.*` keys with an `allowed_pools` allowlist.

#### Credential Format

```jsonc
// Header — only these fields are allowed
{ "alg": "ES512", "typ": "JWT", "kid": "pool.pool-a.v2" }

// Payload — 6 claims
{
  "iss": "opensandbox",
  "aud": "credential-resolver@https://resolver.internal",
  "sub": "550e8400-e29b-41d4-a716-446655440000",
  "iat": 1790000000,
  "exp": 1790000900,                  // max 15 minutes (900s)
  "jti": "kX9sT2vZ8qLm4NpR6wYb3A"     // 128-bit random ID per mint
}
```

**`kid` format** — dot-separated, URL-safe (`[a-z0-9.-]`, no colons):
- **Sidecar**: `sbx.<scope>.<sandboxId>.<incarnation>` (`<scope>` is the Kubernetes namespace or `docker`; `<incarnation>` is a fresh 8–16 char server-generated token per pod/container start).
- **Fast Sandbox**: `pool.<pool>.<version>` (`<pool>` is the Kubernetes `SandboxPool` RFC 1123 DNS-subdomain name, up to 253 chars, which may include dots such as `team.a`; `<version>` is `v1`, `v2`, …; stripping the fixed `pool.` prefix and `.v<N>` suffix recovers `<pool>` unambiguously).

**Canonical `aud` rule** — derived deterministically from `source.endpoint`:
```text
credential-resolver@<scheme>://<lowercase-host>[:<non-default-port>][<path-prefix>]
```
Omit default ports (`:443` for `https`, `:80` for `http`) and bare `/` paths; strip trailing slashes. Examples:
- `https://resolver.internal:443/` → `credential-resolver@https://resolver.internal`
- `https://resolver.internal:8443/egress` → `credential-resolver@https://resolver.internal:8443/egress`
- `http://127.0.0.1:9000` → `credential-resolver@http://127.0.0.1:9000`

**Verification rules:**

| Field | Rule |
|---|---|
| `alg` | Must be in the SDK's static allowlist (default `["ES512"]`) and match `JWK.alg`. Reject `none`, `HS*`, `RS*`, `ES256`, `ES384`, `EdDSA`. |
| `typ` | Optional; if present, must be `JWT`. |
| `kid` | Must match `^sbx\.[a-z0-9-]+\.[a-z0-9-]+\.[a-z0-9]{8,16}$` or `^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$` (with `<pool>` ≤ 253 chars, allowing dotted Kubernetes `SandboxPool` names while forbidding `..`). Reject invalid kids locally before any HTTP call. |
| `iss` | Must equal the configured issuer. |
| `aud` | Must equal this resolver's canonical `aud`. |
| `sub` | Must equal `body.subject`. For `sbx.*` keys, must also equal `<sandboxId>` from `kid`. |
| `iat` / `exp` | `exp - iat ≤ 900s` (15m); `±30s` clock leeway. |
| `jti` | Identifier for logging/rotation overlap; no resolver-side replay table needed. |
| Other fields | Reject any unknown header (`jku`, `x5u`, `jwk`, `crit`, etc.). Ignore unknown payload claims. |

**ES512 crypto details:**
- **Signature format**: Standard RFC 7518 IEEE P1363 — fixed **132 bytes** (`66-byte R || 66-byte S`, because `ceil(521/8) = 66`), never ASN.1 DER. Compact JWT is ~400 bytes.
- **Public JWK**: RFC 7517 EC key with `kty: "EC"`, `crv: "P-521"`, `use: "sig"`, `alg: "ES512"`, `kid`, and 66-byte `x`/`y` coordinates (never private `d`).
- **Nonce safety**: ECDSA keys break if a nonce is reused. Egress signing must use Go stdlib `crypto/ecdsa` with `crypto/rand.Reader` (FIPS-safe entropy mixing) or RFC 6979 deterministic ECDSA — never a custom PRNG.
- **Future upgrades**: Using a static closed allowlist (`allowed_algs`) + `JWT.alg == JWK.alg` blocks downgrade attacks today while allowing dual-key migration later (e.g., to FIPS 204 `ML-DSA`).

**Minimal SDK config**: `jwks_base`, `expected_issuer`, `expected_aud` (required); `allowed_pools`, `allowed_algs` (optional).

**Intentionally omitted**: No `nbf` (`iat` + `exp` + leeway suffice) and no `scope`/`role`/tenant claims (authorization stays in the resolver).

**Why not other options?**
- *Ed25519 / EdDSA*: ~128-bit classical strength; we want full ~256-bit classical strength.
- *RSA-PSS-4096*: Slow per-sandbox keygen on Sidecar creation and weaker classical strength than P-521.
- *Ed448*: Missing from Go stdlib and poorly supported across JWT libraries.
- *Static per-origin tokens / HMAC introspection*: Requires distributing secrets to resolvers or calling the control plane on the hot path.
- *Reusing `OPENSANDBOX_EGRESS_TOKEN`*: Mixes data-plane auth with policy-plane admin power.

#### Key Provisioning: Server Cooperation per Profile

| | Sidecar | Fast Sandbox |
|---|---|---|
| Key scope | One P-521 keypair per sandbox incarnation (rotates on recreate and K8s pause/resume) | One P-521 keypair per pool, shared across the pool's egress pods |
| Key creation | Generated by server at sandbox create/resume (`cryptography` EC P-521) | Created by ops as a versioned Secret `opensandbox-egress-signing-<pool>-<v>` |
| Private key delivery | **Read-only `0400` files, never `env`**: K8s uses a per-incarnation Secret (`opensandbox-egress-signing-<sandboxId>-<incarnation>`) with `ownerReferences` (auto-GC) mounted read-only into the `egress` container only at `OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR` (`signing.key` and `kid`); Docker injects `0400` `signing.key` and `kid` directly into the `egress` sidecar rootfs via `put_archive` before start (auto-removed with the container) | Read-only Secret volume mounted into the egress container (`signing.key` and `kid`, same env var path) |
| Public key storage | Public P-521 JWK written to workload annotation (`opensandbox.io/egress-signing-jwk`) / sidecar container label and cached in server memory | Server reads `signing.pub` and `kid` from dedicated public-only Secrets listed in `kubernetes.egress_signing_key_secrets` (separate from the egress private-key Secret and `template_mitm_ca_secret`) |
| JWKS lookup | `GET /credential-vault/jwks/{kid}` (also under `/v1`) returns `{"keys": [<JWK>]}` (`404` if missing, `501` if unconfigured, `503` on transient backend failure). Server routes O(1) via `<scope>` (consulting an already-running Informer or direct GET without lazily starting new Informers) — never a cluster-wide multi-namespace list | Same `GET /credential-vault/jwks/{kid}` returning `{"keys": [<JWK>]}` from the server's cached pool key index |
| Server key retention | Discarded from memory right after writing the Secret / tar archive; never placed in Pod/CR `env` | Server never accesses the private key |

Two operational boundaries:
- The signing Secret is separate from `opensandbox-mitm-ca-*` so they rotate and fail independently.
- If the signing key is missing or unreadable, egress rejects only vaults with **TCP** (`https://` or loopback `http://`) exchange credentials. `unix://` exchange vaults, inline vaults, and MITM keep working.

#### Interaction

```mermaid
sequenceDiagram
    autonumber
    participant Srv as 🖥️ lifecycle server
    participant Egr as ⚙️ egress (sidecar / fast-sandbox)
    participant Res as 🔀 resolver (https:// or loopback http://)
    participant SDK as 🧰 resolver SDK (JWKS cache)

    Note over Srv,Egr: Create/resume time only — no runtime server↔egress channel.<br/>Egress loads signing.key and kid from read-only 0400 files (never env).

    Note over Egr: Lazy-mint ES512 JWT per (subject, aud) on first TCP resolve#59;<br/>refresh in background at 12m (80% of 15m TTL)#59; evict on subject teardown.

    Egr->>Res: POST /resolve<br/>OpenSandbox-Egress-Credential: ES512 JWT
    Res->>SDK: check header (alg=ES512, valid kid, no extra params)
    alt kid in cache and fresh (< 15m)
        SDK->>SDK: verify ES512, iss/aud, exp (±30s),<br/>sub == body.subject, kid scope check
    else cache miss or stale
        SDK->>Srv: GET /credential-vault/jwks/{kid}
        Srv-->>SDK: 200 {"keys": [EC P-521 JWK]}
        SDK->>SDK: verify JWK (EC / P-521 / ES512), verify JWT, cache key
    end
    Res-->>Egr: 200 {headers, redactions}

    alt invalid / expired / scope-mismatched credential
        Res--xEgr: 401
        Note over Egr: log caller_auth_rejected#59; fail closed (407 or kill)
    end
```

#### JWKS Endpoint Security

`GET /credential-vault/jwks/{kid}` (and `/v1/credential-vault/jwks/{kid}`) serves public keys only, so resolvers do not authenticate to the server (just like standard OIDC JWKS). On the server, `AuthMiddleware` exempts only `GET` requests matching `^(?:/v1)?/credential-vault/jwks/<valid-kid>$` (blocking `..`, encoded slashes/dots, extra segments, and off-grammar kids), and resolves keys via O(1) scoped/indexed lookups with short-TTL positive/negative caching and singleflight deduplication (without lazily starting new namespace Informers). Request rate limiting is enforced at the trusted ingress / API gateway (with optional server-wide `limit_concurrency`).

What *must* be authenticated is the server to the resolver, so an attacker cannot inject a fake public key:

- Always fetch JWKS over HTTPS with full TLS certificate verification (optional CA pinning).
- Build fetch URLs strictly from operator-configured `jwks_base` + grammar-validated `kid`. Never trust URLs or keys embedded in the JWT (`jku`, `x5u`, `jwk`).
- Enforce `kid` scope binding (`sbx.*` `<sandboxId> == sub`; optional `allowed_pools` for `pool.*`).
- Negative-cache unknown kids and rate-limit fetches per peer to stop random-kid spraying.
- Refresh positive-cached keys at least every **15 minutes**; a `404` immediately stops accepting that `kid`.

| Attack | Defense |
|---|---|
| Forged JWKS via MITM | HTTPS server TLS verification |
| Algorithm swap or embedded key (`jku`/`jwk`/`none`/`HS*`) | Strict header allowlist, static `ES512` allowlist, JWK `EC`/`P-521` check |
| Compromised sidecar spoofs another sandbox's `sub` | `sbx.<scope>.<sandboxId>.<incarnation>` locks `<sandboxId> == sub` |
| Compromised pool key calls another pool's resolver | Optional `allowed_pools` check on `pool.<pool>.<version>` |
| Scraping sidecar private key from Pod spec / `docker inspect` | Read-only `0400` Secret mount (K8s) or `put_archive` injection (Docker) to egress container only; never in `env` |
| Cross-resolver or cross-prefix replay | Canonical `aud` includes scheme, host, non-default port, and path prefix |
| Random-kid flood / APIServer DoS | Local `kid` regex check, server/SDK negative cache, gateway rate limiting, O(1) server lookup (no lazy Informer start) |

#### Performance

- **Hot path**: One offline ES512 verification (~0.7–1.2 ms, zero network hops — negligible next to an HTTPS resolve).
- **Minting & cache**: Egress mints lazily on the first TCP resolve per `(subject, aud)`, refreshes asynchronously at 12 minutes, evicts entries on subject teardown, and caps total cache size with LRU eviction so arbitrary endpoints cannot leak memory.
- **JWKS load**: 15-minute key cache refresh means 10k active subjects generate ~11 cached reads/s fleet-wide. Known keys keep verifying offline even if the server is temporarily unreachable.

#### Rotation

- **JWTs**: 15-minute TTL, refreshed at 12 minutes (3-minute overlap). Restarting egress mints a fresh `jti` immediately.
- **Sidecar keys**: Recreating or K8s pausing/resuming a sandbox generates a new P-521 keypair and `<incarnation>` (with an immutable per-incarnation Secret on K8s), retiring the old `kid` at once and invalidating server JWKS cache. Deleting the sandbox auto-deletes its Secret via `ownerReferences`.
- **Fast Sandbox keys**: Create the new versioned egress private-key Secret and dedicated server public-only Secret `-(v+1)`, add the public Secret current-version-first to `kubernetes.egress_signing_key_secrets`, roll the pool, then remove `-v` after rollout + `15m30s` (`TTL + leeway`).
- **Compromise response**: Rotate the key; acceptance ends within the 15-minute key-cache window. Egress logs/counts resolver `401` responses separately (`caller_auth_rejected`) so key or clock problems page operators cleanly.

#### Security Properties

- Closes R4 for TCP resolvers (`https://` and loopback `http://`) at the application layer in both profiles.
- Strengthens R6: `sub` is attested by ES512 (~256-bit classical strength) and scope-locked to `kid` in Sidecar mode.
- Keeps private keys out of resolvers, Pod/CR specs, container `Env`, and vault APIs.

#### Test Additions

- **Happy path**: Both profiles sign ES512 (132-byte P1363), fetch RFC 7517 `{"keys": [...]}` from `/credential-vault/jwks/{kid}`, cache keys, and enforce `±30s` leeway on expiry.
- **Rotation & lifecycle**: Sidecar recreate and K8s pause/resume rotate `<incarnation>` and invalidate the old `kid`; Fast Sandbox dual-kid rollout keeps both versions valid through `TTL + leeway`.
- **Scope & anti-impersonation**: Wrong `aud` (different host, scheme, port, or path prefix) → 401; `JWT.sub != body.subject` → 401; Sidecar `sbx-A` signing `sub = sbx-B` → 401; Fast Sandbox `pool-a` rejected when `allowed_pools = ["pool-b"]`.
- **Hardening**: Dotted pool names (such as `pool.team.a.v1`) verify and parse `<pool>` cleanly; malformed `kid` values (colons, `..`, leading/trailing dots, encoded slashes, `<pool>` > 253 chars) are rejected locally and by `AuthMiddleware`; sprayed unknown kids hit negative cache and never trigger cluster-wide listing.
- **Caches**: Positive key cache refreshes after 15m and honors `404`; Fast Sandbox subject teardown evicts cached JWTs and LRU bounds cache growth.
- **Crypto matrix**: Reject `none`, `HS256`, `RS256`, `ES256`, `ES384`, `EdDSA`, ASN.1 DER signatures, mismatched JWK `kty`/`crv`/`alg`, bad `typ`, and unknown headers (`jku`, `x5u`, `jwk`, `crit`); ignore unknown payload claims.
- **Isolation & gate**: Missing signing key rejects TCP exchange vaults only (`unix://` and `inline` still work); sidecar private key never appears in Pod/CR `env` or app container; direct sandbox dial to resolver returns 401; egress records `401` as `caller_auth_rejected`; signing Secret stays independent of `opensandbox-mitm-ca-*`.

### Example Instantiations

- **Local UDS**: A SPIFFE-compatible signing daemon runs next to egress on a Unix socket, fetches SVIDs, and signs headers per request.
- **Remote HTTPS**: One central signing service serves many egress instances and sandboxes using the same `POST /resolve` contract.

### Fast Sandbox Profile

- Same behavior as Sidecar; `subject` lets one shared resolver tell sandboxes apart.
- Exchanged values never touch disk; restarts recover bindings from persisted policy and resolve on demand.
- Exchange binding hosts join the OSEP-0023 TLS decrypt set.

### Observability

- **Audit logs** record `credential`, `resolution` (`resolved | denied | timeout`), `target_host`, and `subject` — never secret values.
- **Metrics** use only low-cardinality outcome labels (`resolution` + latency buckets). Tenant-defined credential and binding names stay in audit logs only (per OSEP-0010).

### Relationship to Prior OSEPs

- **OSEP-0012**: Adds `source.type: "exchange"`, typeless exchange auth, and additive multi-binding composition for non-overlapping headers/surfaces (R15). Single-binding static vaults work identically.
- **OSEP-0023**: Exchange binding hosts join the credential-bound TLS decrypt set; resolve errors deny at the HTTP layer just like static denials.

## Test Plan

### Integration Tests

- **Static regression**: Inline-only vaults behave identically.
- **Exchange happy path**: Both UDS and HTTPS resolvers inject fresh headers on bound requests.
- **Fail-closed**: Resolver down, timeout, and captured-binding invalidation all deny (`407` / kill) without pass-through.
- **In-flight stability**: Unrelated patches do not fail an in-flight resolve; deleting/replacing the captured binding does.
- **Response bounds (R14)**: Oversized or over-count resolver responses fail per request without affecting other traffic.
- **Subject isolation (R6)**: Wire `subject` is always the egress-derived `sandboxId` in both profiles; no protocol surface accepts a client-supplied subject.
- **Access control & reachability (R4)**: Direct sandbox calls to the resolver fail; in Sidecar default-deny with an egress exclusion, egress reaches the HTTPS resolver while the sandbox cannot.
- **Redaction (R9)**: Returned headers are stripped/redacted from responses by name and value; logs stay clean.
- **Layered bindings (R15)**: Non-overlapping static + exchange (or multiple exchange) bindings compose cleanly; static secrets never leak to resolvers; dynamic header collisions fail closed (`403` / kill); resolver failure prevents static injection; redactions merge.
- **Restart recovery (R12)**: Exchange bindings reactivate from persisted policy with no secret values on disk.

### E2E Tests

- Local UDS signing service injects fresh headers while the sandbox holds no secrets.
- Shared HTTPS resolver selects different identities per sandbox using `subject`.
- Unreachable resolver denies exchange traffic while static bindings keep working.

## Drawbacks

- Adds one per-request network/socket hop to the resolver (bounded by timeout; resolvers cache internally).
- Availability of exchange-bound hosts now depends on resolver uptime.
- TCP caller authentication adds operator key-management setup for Fast Sandbox pools.

## Alternatives

- **App-driven signing addons**: Requires app changes and bypasses egress policy, ambiguity checks, audit, and fail-closed handling. Rejected.
- **Pre-rendering at revision time**: Breaks request-bound signatures/scopes and lets stale tokens flow after resolver failure. Rejected.
- **Addon calling resolver directly**: Splits validation, revision checks, redaction, and audit across processes. Rejected.
- **External refresh loops pushing `inline` values**: Reintroduces plaintext secret delivery and loses per-request binding. Rejected.

## Infrastructure Needed

- **Egress**: `exchange` source, typeless auth, UDS/HTTPS resolver client, response bounds, and ES512 signing (Go stdlib `crypto/ecdsa`). No new component or image.
- **Lifecycle server & specs**: Extended `Credential.source` and `auth` schemas, sanitization/merge relay, regenerated SDKs, and P-521 keygen + JWKS endpoint (adding `cryptography` to server).
- **Operator config**: Resolver timeout, ES512 signing key provisioning / JWKS config, and egress capability gate.
- **Docs & examples**: Operator guide and one runnable example per transport.

## Upgrade & Migration Strategy

Exchange credentials are additive and opt-in. One intentional tightening from R15: overlapping wildcard (`*.example.com`) and exact-host (`api.example.com`) static bindings that write the same header or substitution surface now fail with `400` on write (and fail reload verification) instead of silently shadowing. Split those scopes by method/path or remove duplicate headers before upgrading.

Rollout steps:

1. Ship the schema and resolver proxy behind the egress capability gate (timeout; plus ES512 signing key for TCP endpoints) so unconfigured setups fail closed.
2. Ship lifecycle server schema/relay updates and regenerated SDKs.
3. Validate end-to-end with a local UDS signing service.
4. Migrate operator templates off bespoke per-sandbox signing addons.
5. Publish operator docs covering narrow binding scopes, resolver monitoring, and egress-only reachability under Sidecar default-deny.

Scope note: initial implementation targets Fast Sandbox with one reference resolver and fails closed on unsupported combinations. Full OSEP-0023 depth, shutdown draining, body signing, and soak benchmarks are tracked as follow-ups.
