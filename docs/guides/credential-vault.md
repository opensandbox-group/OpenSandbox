---
title: Credential Vault
description: Inject outbound API keys, tokens, and dynamic headers from the egress layer without exposing secrets inside the sandbox.
---

# Credential Vault

Credential Vault brokers **outbound** credentials for sandboxed AI agents and CLI tools (such as Claude Code, `git`, `curl`, and SDK clients). Your host application writes real secrets to the egress control plane, while the sandbox receives only dummy placeholders or empty variables. When the sandbox makes an allowed outbound HTTPS request, the egress proxy matches the destination and injects authentication headers (or rewrites placeholders) on the wire — keeping real credentials out of sandbox environment variables, files, process memory, and logs.

![Credential Vault request flow](../public/images/credential-vault.png)

## Prerequisites and Compatibility

- **Server egress configuration**: `[egress].image` set and `[egress].mode = "dns+nft"` (DNS-only and `forward` modes cannot enforce Credential Vault).
- **Default-deny `networkPolicy` required**: Create the sandbox with `networkPolicy` (`defaultAction: "deny"`) explicitly allowing each bound target host, plus `credentialProxy` enabled (ignored on Fast Sandbox templates, where vaults are attached post-create via the same SDK API).
- **Unsupported combinations**:
  - `secure_runtime.type = "gvisor"` (rejected with `400`; use Kata Containers instead).
  - Kubernetes `extensions.poolRef` pre-warmed `BatchSandbox` pools (rejected with `400`; use on-demand Pods or Fast Sandbox templates).
  - Pods injected with a transparent service-mesh sidecar (e.g., Istio/Envoy) in the same network namespace — disable mesh injection on sandbox Pods using Credential Vault.

## Quick Start: Inject an API Key

Give the sandbox a dummy `ANTHROPIC_API_KEY` so CLI tools pass startup checks, allow `api.anthropic.com` in `networkPolicy`, and write the real secret to `credential_vault`:

::: code-group

```python [Python]
import os
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialProxyConfig,
    NetworkPolicy,
    NetworkRule,
)

sandbox = await Sandbox.create(
    "opensandbox/code-interpreter:latest",
    connection_config=config,
    timeout=timedelta(minutes=15),
    env={"ANTHROPIC_API_KEY": "dummy-sandbox-key"},
    network_policy=NetworkPolicy(
        defaultAction="deny",
        egress=[NetworkRule(action="allow", target="api.anthropic.com")],
    ),
    credential_proxy=CredentialProxyConfig(enabled=True),
)

await sandbox.credential_vault.create(
    credentials=[
        Credential(name="anthropic-key", source={"value": os.environ["ANTHROPIC_API_KEY"]}),
    ],
    bindings=[
        CredentialBinding(
            name="anthropic-api",
            match={
                "schemes": ["https"],
                "hosts": ["api.anthropic.com"],
                "methods": ["GET", "POST"],
                "paths": ["/v1/*"],
            },
            auth={"type": "apiKey", "name": "x-api-key", "credential": "anthropic-key"},
        )
    ],
)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "opensandbox/code-interpreter:latest",
  env: { ANTHROPIC_API_KEY: "dummy-sandbox-key" },
  networkPolicy: {
    defaultAction: "deny",
    egress: [{ action: "allow", target: "api.anthropic.com" }],
  },
  credentialProxy: { enabled: true },
});

await sandbox.credentialVault.create({
  credentials: [{ name: "anthropic-key", source: { value: process.env.ANTHROPIC_API_KEY! } }],
  bindings: [
    {
      name: "anthropic-api",
      match: {
        schemes: ["https"],
        hosts: ["api.anthropic.com"],
        methods: ["GET", "POST"],
        paths: ["/v1/*"],
      },
      auth: { type: "apiKey", name: "x-api-key", credential: "anthropic-key" },
    },
  ],
});
```

```go [Go]
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image: "opensandbox/code-interpreter:latest",
	Env:   map[string]string{"ANTHROPIC_API_KEY": "dummy-sandbox-key"},
	NetworkPolicy: &opensandbox.NetworkPolicy{
		DefaultAction: "deny",
		Egress:        []opensandbox.NetworkRule{{Action: "allow", Target: "api.anthropic.com"}},
	},
	CredentialProxy: &opensandbox.CredentialProxyConfig{Enabled: true},
})
if err != nil {
	return err
}
defer sandbox.Kill(ctx)

_, err = sandbox.CreateCredentialVault(ctx, opensandbox.CredentialVaultCreateRequest{
	Credentials: []opensandbox.Credential{
		{Name: "anthropic-key", Source: opensandbox.CredentialSource{Value: os.Getenv("ANTHROPIC_API_KEY")}},
	},
	Bindings: []opensandbox.CredentialBinding{
		{
			Name: "anthropic-api",
			Match: opensandbox.CredentialMatch{
				Schemes: []opensandbox.CredentialScheme{opensandbox.CredentialSchemeHTTPS},
				Hosts:   []string{"api.anthropic.com"},
				Methods: []string{"GET", "POST"},
				Paths:   []string{"/v1/*"},
			},
			Auth: opensandbox.CredentialAuth{
				Type:       opensandbox.CredentialAuthAPIKey,
				Name:       "x-api-key",
				Credential: "anthropic-key",
			},
		},
	},
})
```

:::

| SDK | Create-Time Option | Vault Handle |
|---|---|---|
| Python | `credential_proxy=CredentialProxyConfig(enabled=True)` | `sandbox.credential_vault` (`create`, `patch`, `get`, `delete`) |
| TypeScript | `credentialProxy: { enabled: true }` | `sandbox.credentialVault` (`create`, `patch`, `get`, `delete`) |
| Go | `CredentialProxy: &opensandbox.CredentialProxyConfig{Enabled: true}` | `sandbox.CreateCredentialVault` / `PatchCredentialVault` |
| Kotlin / Java | `.credentialProxyEnabled(true)` | `sandbox.credentialVault()` (`create`, `patch`, `get`, `delete`) |
| C# | `CredentialProxy = new CredentialProxyConfig { Enabled = true }` | `sandbox.CredentialVault` (`CreateCredentialVaultAsync`, `PatchCredentialVaultAsync`) |

Credential values are **write-only**: `get` and `patch` responses return sanitized metadata and revision numbers only, and injected secret values are redacted from upstream response headers.

## Auth Types and Placeholder Substitutions

### Static auth types

| `auth.type` | Example `auth` Configuration | Wire Effect |
|---|---|---|
| `bearer` | `{"type": "bearer", "credential": "gh-token"}` | `Authorization: Bearer <token>` |
| `basic` | `{"type": "basic", "credential": "git-basic"}` | `Authorization: Basic <base64(user:token)>` (useful for `GIT_TERMINAL_PROMPT=0 git clone https://...`) |
| `apiKey` | `{"type": "apiKey", "name": "x-api-key", "credential": "key"}` | `x-api-key: <value>` |
| `customHeaders` | `{"type": "customHeaders", "headers": [{"name": "X-Id", "credential": "id"}]}` | Injects multiple headers from separate credentials |
| `passthrough` | `{"type": "passthrough", "substitutions": [...]}` | Injects no auth header; performs placeholder replacement only |

### Scoped placeholder substitutions (`path`, `query`, `header`, `body`)

When an upstream API requires a secret inside a URL path, query string, or UTF-8 request body rather than a header, add `substitutions` to any static `auth` rule:

```python
auth={
    "type": "passthrough",
    "substitutions": [
        {"credential": "tenant-id", "placeholder": "__tenant_id__", "in": ["path"]},
        {"credential": "api-key", "placeholder": "__api_key__", "in": ["query"]},
        {"credential": "client-secret", "placeholder": "__client_secret__", "in": ["body"]},
    ],
}
```

- Substitutions are literal, case-sensitive, single-pass, and context-encoded (`path` and `query` URL-encode; `application/json` escapes JSON string contents; `application/x-www-form-urlencoded` form-encodes; compressed/multipart/streamed bodies are skipped).
- **Binding safety & composition**:
  - Narrow `match.schemes` (`["https"]` → port 443, `["http"]` → port 80; legacy `match.ports` is deprecated), `match.methods`, and `match.paths` (e.g., `["/v1/*"]`).
  - Multiple matching bindings compose additively only when their injected header names (case-insensitive) and substitution surfaces are **disjoint**; overlapping static headers (including wildcard + exact-host overlaps) are rejected with `400`.
  - Requests matching a binding that contain path-traversal primitives (`..`, `\`, `%5c`, or `%2f` crossing a binding boundary) fail closed with `403` (or connection drop for streamed bodies).

### Persistence across pause and resume

- **Kubernetes Pod sandboxes**: Vault state lives only in egress sidecar memory. Pausing deletes the Pod, so **re-inject credentials after `resume` reaches `Running`**.
- **Docker**: `docker pause` freezes containers in place, preserving sidecar memory unless the sidecar restarts.
- **Fast Sandbox (`fsb-`)**: Vault revisions relay through the server to the shared Fastlet egress (`medium: Memory` volume) and are exported/imported across pause/resume snapshots. Under default Actions v1, if a vault file is missing after an abnormal egress restart, re-create the vault once `Running`.

## Exchange Credentials (Dynamic Per-Request Headers)

For short-lived or request-signed credentials (STS, OAuth2 client-credentials, SPIFFE, or request-body HMACs; requires OpenSandbox `1.2.1+` and Python / TypeScript / Go SDKs), declare a credential with `source: {"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"}` (or `"https://resolver.internal"`) and reference it with a **typeless** `auth` rule (`{"credential": "spi-signer"}`, optionally adding `"bodyDigest": "sha256"` for buffered bodies `<= 1 MiB`):

```python
await sandbox.credential_vault.create(
    credentials=[
        Credential(
            name="spi-signer",
            source={"type": "exchange", "endpoint": "unix:///run/spi/spi.sock"},
        )
    ],
    bindings=[
        CredentialBinding(
            name="internal-api",
            match={"schemes": ["https"], "hosts": ["api.internal.example.com"], "methods": ["GET"], "paths": ["/v1/*"]},
            auth={"credential": "spi-signer"},  # Omit "type" for exchange credentials
        )
    ],
)
```

On every matching request, egress calls `POST /resolve` on the resolver with `{subject: sandboxId, credential, binding, destination, request}` and injects the returned `{headers: {...}}`. Any resolver timeout, error, or header collision fails closed (`407` or stream termination) — never forwarding unauthenticated traffic.

- **TCP resolver caller authentication (OSEP-0025)**: For `https://` (or loopback `http://`) resolvers, egress signs an ES512 JWT in `OpenSandbox-Egress-Credential` using its mounted `0400` P-521 key (`OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR`, auto-injected by the server on sidecars or mounted via `kubernetes.egress_signing_key_secrets` on Fast Sandbox pools). Verify incoming requests in your resolver against `GET /v1/credential-vault/jwks/{kid}` using the SDK helper (`opensandbox.resolver_auth.CredentialVaultCallerAuth` in Python — install `opensandbox[resolver-auth]`, `@alibaba-group/opensandbox/resolver-auth` in TS, `sdks/sandbox/go/resolverauth` in Go, `com.alibaba.opensandbox.sandbox.resolverauth` in Kotlin, or `OpenSandbox.ResolverAuth` in C#). Keep the resolver host out of sandbox egress allowlists.

### Resolver Contract and Multi-User Credentials

An exchange resolver is the supported way to serve credentials for multiple users or sandboxes without keeping a user-scoped secret in OpenSandbox. Keep the user-to-secret mapping in your identity or secret store, and let the resolver choose the headers for the request context. The complete wire contract is in [OSEP-0025](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0025-credential-vault-provider-spi.md#resolver-contract).

- **Request**: Egress sends `POST /resolve` with `subject` (the sandbox ID), `credential`, `binding`, `destination` (`scheme`, `authority`, and the verified TLS `sni`), and `request` (`method`, `host`, `path` including the query string, original `headers`, and optional `bodySha256` when `bodyDigest` is configured).
- **Response**: Return `200` with a strict JSON object `{"headers": {...}}`, optionally adding `"redactions"` as an object mapping header names to arrays of secret strings to scrub from upstream responses, for example `{"redactions": {"authorization": ["Bearer ..."]}}`. Unknown fields, non-200 statuses, timeouts, malformed or oversized responses, reserved header names, and duplicate or conflicting headers fail closed (`407` or stream termination) and never fall back to an unauthenticated request. Responses are capped at 64 KiB total, 16 headers, 8 KiB per header value, and 64 redaction values.
- **Caller authentication**: `https://` and loopback `http://` resolvers must verify the ES512 `OpenSandbox-Egress-Credential` JWT against `GET /v1/credential-vault/jwks/{kid}`: `aud` must match the resolver, `sub` must equal `body.subject`, and `kid` must be in the resolver's allowed scope. `unix://` resolvers rely on socket permissions and do not carry this header. Keep the resolver reachable only by egress; never add its host to a sandbox egress allowlist.
- **Caching and TTL**: Egress resolves on every matching request and does not cache returned headers. Cache short-lived upstream tokens inside the resolver, and respect `OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_TIMEOUT` (default 2 s) and `OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_MAX_CONCURRENCY`; a slow or unavailable resolver denies the request instead of reusing a stale credential.
- **Provisioning and rotation**: Create a per-sandbox vault with an `exchange` credential and a binding scoped to the expected host, method, and path. Map `subject` to the owner's credential set in your resolver. Rotate by refreshing the resolver's token cache or by `PATCH`ing the vault credential or binding with `expectedRevision`; new requests use the updated binding and revision, while requests already admitted may finish with the prior credential.
- **Revocation**: Remove the binding first, or delete the binding and credential together in one vault `PATCH` (deleting a credential that is still referenced by a binding is rejected), then revoke the token in your identity store. Removing a binding stops future injection (Fast Sandbox drain bounds apply to in-flight requests), and an unresolvable or failing resolver denies matching requests.

## Operator Configuration and Experimental Modes

### Egress sidecar and resolver environment variables

| Variable | Default | Purpose |
|---|---|---|
| `OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_REQUIRE_TLS` | `off` | Require TLS, loopback, or trusted `X-Forwarded-Proto: https` for vault write operations (`TRUSTED_PROXY_CIDRS` configures trusted proxies). |
| `OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_REQUIRE_SCOPED_MATCH` | `off` | Reject bindings that omit `match.methods` or `match.paths`, or use host-wide `/*`. |
| `OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_TIMEOUT` | `2` | Integer seconds (`1`–`120`) per exchange `POST /resolve` call. |
| `OPENSANDBOX_EGRESS_CREDENTIAL_RESOLVER_MAX_CONCURRENCY` | `32` | Process-wide concurrent exchange resolves (`1`–`1024`); Fast Sandbox automatically derives a per-sandbox cap of `max(1, limit/4)` when `limit > 1` (`8` by default). |
| `OPENSANDBOX_EGRESS_ACTIVE_VAULT_TIMEOUT_MS` | `2000` | Integer milliseconds (`50`–`30000`) per-flight timeout for active-vault UDS lookups in classic pull mode (queued requests coalesce into one follow-up flight with a `2×` total wait budget); raise under heavy CPU contention to reduce fail-closed `503` spikes. |

### Prepare for scoped-match enforcement

With enforcement off, egress emits one migration warning when a committed write includes any binding that strict mode would reject. The logger may sample repeated warnings, so log counts cannot tell you how many writes were affected. Reloads emit no migration warnings.

Each warning counts bindings with missing or empty `match.methods`, missing or empty `match.paths`, or an explicit `/*` path. A binding can contribute to multiple counts. A direct sidecar patch checks only added or replaced bindings. Fast Sandbox sends a full replacement on each patch, so even a credential rotation can trigger a warning for an unchanged wildcard.

Before setting `OPENSANDBOX_EGRESS_CREDENTIAL_VAULT_REQUIRE_SCOPED_MATCH=true`, check both the requests that write bindings and the existing vault. Specify the required methods and restrict paths to the intended endpoints, for example `"methods": ["GET"], "paths": ["/v1/models"]`. Persisted bindings contain the expanded defaults, so an omitted path list becomes `["/*"]` and fails strict reload.

Use the async Python SDK to find bindings with missing or host-wide paths. Update these bindings before restarting with enforcement enabled.

```python
state = await sandbox.credential_vault.get()
bindings_to_review = [
    binding.name
    for binding in state.bindings
    if binding.match is None or not binding.match.paths or "/*" in binding.match.paths
]
```

### Fast Sandbox: Credential-Bound Vault Usage (Experimental)

On Fast Sandbox pools, one shared egress per Fastlet Pod serves all sandboxes on that Pod. By default (`OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE` unset or `"credential-bound"`), TLS/443 connections to **unbound** SNI hosts pass through opaquely without MITM decryption, while **bound** hosts are decrypted (`HTTP/1.1` only — do not bind gRPC/HTTP2-only hosts). See [Fast Sandbox Networking](/architecture/fast-sandbox/networking#interception-mode) for architecture details.

Key caller behaviors on Fast Sandbox credential-bound pools:

- **Reconnect after first binding**: Connections opened to a host *before* its first binding was added stay opaque; recycle pooled HTTP connections after adding a binding.
- **Atomic `PATCH` (`412`) and relay confirmation (`503`)**: Re-read and retry with fresh `expectedRevision` on `412`. On both Vault and policy relay writes, `503` means the mutation was committed and persisted locally while proxy installation was not confirmed (not a rollback) — `GET` the current revision before retrying with `expectedRevision`.
- **Rotation drain**: In-flight requests admitted under an older revision have up to `OPENSANDBOX_EGRESS_REVISION_DRAIN_TIMEOUT_SECONDS` (default `30`, range `1`–`300`) before the transport is force-closed; reconnect long-lived SSE/WebSocket streams across rotations.

#### Enabling and rolling back credential-bound (operators)

Credential-bound mode requires `OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT=true`, `OPENSANDBOX_EGRESS_MODE=dns+nft`, default ports `80,443` only (`EXTRA_PORTS` unset), pool CA seed mounted (`OPENSANDBOX_EGRESS_MITM_CA_SEED_DIR`), and no `SSL_INSECURE`, `UPSTREAM_PROXY`, or non-empty mitmproxy `ignore_hosts`/`allow_hosts`.

- **Opt out / roll back to intercept-all**: Set `OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE=all` explicitly on the pool's egress container (setting an empty string `""` fails startup closed; removing the variable selects `credential-bound`).
- **Connection memory budgets**: Tune per-sandbox `OPENSANDBOX_EGRESS_FSB_TLS_CAPACITY` (default `32`) and per-Pod `OPENSANDBOX_EGRESS_FSB_PROCESS_TLS_CAPACITY` (default `32768`, ~166 KB per active decrypted connection above a ~70 MB baseline) so peak decrypted connections fit within the egress container's memory limit.

### Experimental Live Credential-Bound Admission (OSEP-0023)

An internal, default-off sidecar revision runtime ([OSEP-0023](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0023-credential-bound-tls-interception.md)) applies the same selective TLS decryption and 30-second transport drain barrier to single-sandbox Docker `dns+nft` sidecars (with optional static TLS/443 bypass via `OPENSANDBOX_EGRESS_MITMPROXY_PASSTHROUGH_HOSTS` JSON array). It is an internal engineering gate without public server configuration; any unconfirmed external nft/IPC effect latches fail-closed quarantine requiring sandbox replacement.
