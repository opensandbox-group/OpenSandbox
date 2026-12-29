---
title: Secure Access
description: Authenticate inbound HTTP and WebSocket traffic to Kubernetes sandbox endpoints using static tokens or signed short-lived URLs.
---

# Secure Access

Secure Access enforces **inbound** authentication on sandbox endpoints (HTTP and WebSocket) as well as pod-to-pod `execd` access. When `secureAccess: true` is enabled on a sandbox, every caller must present either a per-sandbox **static header token** or a **signed short-lived URL** before traffic reaches the workload.

- Looking to protect **outbound** API keys? See [Credential Vault](/guides/credential-vault).
- Looking to isolate the **container runtime**? See [Secure Container Runtime](/guides/secure-container).

## Backend Support and Prerequisites

| Backend / Mode | `secureAccess: true` | Notes |
|---|---|---|
| **Kubernetes Pod (`BatchSandbox` / `agent-sandbox`, on-demand)** | Supported | Requires `[ingress] mode = "gateway"` with `[ingress.secure_access]` keys shared with Ingress Gateway (static tokens are derived statelessly from `opensandbox.io/secure-access: "v1:<key_id>"` and CR identity, avoiding plaintext token annotations; configure `[execd].auth_signing_key_file` as well to avoid plaintext `EXECD_ACCESS_TOKEN` in Pod env). |
| **Fast Sandbox (`fsb-`, image / template / snapshot)** | Supported | Requires `[ingress] mode = "gateway"` with `[ingress.secure_access]` keys shared with Ingress Gateway; Header/URI modes use expiring `f2.` signed scopes, Wildcard uses OSEP-0011 signed labels. When `[execd].auth_signing_key_file` is configured, guest `execd` token auth is layered automatically for `image` creates, and for `templateId` creates or `snapshotId` restores when `extensions["bootstrap.execd.runtime-init"] = "enable"` is passed on a `runtime-init`-capable pool (template creates without `runtime-init` are accepted with ingress protection only). |
| **Kubernetes `extensions.poolRef` (pre-warmed `Pool`)** | Rejected (`400`) | Pre-created pool Pods cannot receive per-sandbox `EXECD_ACCESS_TOKEN` at startup. |
| **Docker** | Rejected (`400`) | Not supported via per-sandbox `secureAccess: true`. |

![Secure Access request flow](../public/images/secure-access.svg)

## Enable and Call Secured Endpoints

### 1. Create a sandbox with `secureAccess`

When `secureAccess` is enabled, `getEndpoint(port)` returns the static `OpenSandbox-Secure-Access` token in `endpoint.headers` (and when guest `execd` authentication is active—always on Kubernetes Pods, on Fast Sandbox `image` creates with `[execd].auth_signing_key_file`, and on Fast Sandbox `templateId`/`snapshotId` creates that also enable `bootstrap.execd.runtime-init` on a `runtime-init`-capable pool—`getEndpoint(44772)` also returns `X-EXECD-ACCESS-TOKEN` so SDKs authenticate `execd` command/file calls directly). To hand out a shareable browser or webhook URL without exposing the static token, call `getSignedEndpoint(port, expiresUnixSeconds)` (epoch **seconds**, not milliseconds):

::: code-group

```python [Python]
import time
from opensandbox import Sandbox

sandbox = await Sandbox.create(
    "python:3.11",
    connection_config=config,
    secure_access=True,
)

# Option A: Static header token (returned in endpoint.headers["OpenSandbox-Secure-Access"])
ep = await sandbox.get_endpoint(8080)
# Pass ep.headers when calling https://{ep.endpoint}/ from your backend

# Option B: Signed URL valid for 1 hour (no extra header required)
signed = await sandbox.get_signed_endpoint(8080, expires=int(time.time()) + 3600)
print(signed.endpoint)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "python:3.11",
  secureAccess: true,
});

// Option A: Static header token in ep.headers["OpenSandbox-Secure-Access"]
const ep = await sandbox.getEndpoint(8080);

// Option B: Signed URL valid for 1 hour (Unix epoch seconds)
const expires = Math.floor(Date.now() / 1000) + 3600;
const signed = await sandbox.getSignedEndpoint(8080, expires);
console.log(signed.endpoint);
```

```go [Go]
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image:        "python:3.11",
	SecureAccess: true,
})
if err != nil {
	return err
}
defer sandbox.Close()

// Option A: Static header token in ep.Headers["OpenSandbox-Secure-Access"]
ep, err := sandbox.GetEndpoint(ctx, 8080)

// Option B: Signed URL valid for 1 hour (Unix epoch seconds)
signed, err := sandbox.GetSignedEndpoint(ctx, 8080, time.Now().Add(time.Hour).Unix())
```

:::

### 2. How the gateway evaluates credentials

The Ingress Gateway checks inbound requests in fixed order and strips authentication artifacts before forwarding to the sandbox:

1. **`OpenSandbox-Secure-Access` header present**: Validated in constant time against the sandbox token. A mismatch returns `401 Unauthorized` immediately (no fallback to a signed URL).
2. **Header absent**: Parses and verifies the signed route token (`{sandbox_id}-{port}-{expires_b36}-{signature}` for Pod sandboxes and Fast Sandbox wildcard mode, or `f2.<ns>.<id>.<port>.<expires_b36>.<kid>.<mac>` for Fast Sandbox header/URI modes) and checks `now <= expires`:
   - `wildcard` route mode: `{token}.<gateway-domain>`
   - `header` route mode: value of the sandbox routing header
   - `uri` route mode: `/{sandbox_id}/{port}/{expires_b36}/{signature}/...` (or `/{f2-scope}/...` for Fast Sandbox)

## Server and Gateway Configuration (Administrators)

Enabling `secureAccess: true` (static header tokens and signed short-lived URLs) on Kubernetes Pod (`BatchSandbox` / `agent-sandbox`) or Fast Sandbox (`fsb-`) backends requires `[ingress] mode = "gateway"` and at least one HMAC signing key shared between the Lifecycle Server and the Ingress Gateway:

```toml
[ingress]
mode = "gateway"

[ingress.gateway]
address = "*.sandbox.example.com"   # Wildcard host for "wildcard" mode, or plain host for "header"/"uri"

[ingress.gateway.route]
mode = "wildcard"                   # "wildcard", "header", or "uri"

[ingress.secure_access]
active_key = "a"                    # 1-char [0-9a-z], must exist in keys

[[ingress.secure_access.keys]]
key_id = "a"
key = "<raw-base64-encoded-secret>"
```

- **Helm & Kubernetes Secrets**: Configure `server.gateway.secureAccess` (or `server.gateway.secureAccess.existingSecret`) on the `opensandbox-server` chart, or inject `OPENSANDBOX_SECURE_ACCESS_KEYS` (`a=<base64>[,b=...]`) and `OPENSANDBOX_SECURE_ACCESS_ACTIVE_KEY` (`a`) via environment variables (and `--secure-access-keys` on `opensandbox-ingress-gateway`).
- **Zero-downtime key rotation**: Append a new `key_id` entry to both Server and Gateway, deploy, then switch `active_key` to the new ID. Keep the retired key entry until both all previously issued signed URLs have expired and all secured Kubernetes Pod (`BatchSandbox` / `agent-sandbox`) and Fast Sandbox instances created with that key (pinned in `opensandbox.io/secure-access`) have terminated; removing it earlier causes `503` on endpoint lookup and existing static-token requests (newly minted signed URLs under the new `active_key` continue to work).
- **Rolling upgrade from legacy plaintext annotations**: Upgrade Ingress Gateway (with `--secure-access-keys` configured) **before** upgrading Lifecycle Server so Gateway understands `opensandbox.io/secure-access` before Server stops writing `opensandbox.io/secure-access-token`. Both components continue reading legacy `opensandbox.io/secure-access-token` on pre-existing sandboxes during migration.

## Troubleshooting

| HTTP Status | Common Cause |
|---|---|
| `400 Bad Request` | `secureAccess: true` requested on Docker, with `extensions.poolRef`, or without gateway mode / `[ingress.secure_access]` keys; or `expires` query parameter is malformed (must be Unix epoch **seconds**). |
| `401 Unauthorized` | Missing credential, mismatched `OpenSandbox-Secure-Access` header, expired signed URL, or gateway missing the `key_id` configured on the server. |
| `503 Service Unavailable` | `opensandbox.io/secure-access` annotation is malformed, CR `uid` is missing, its pinned `key_id` is missing from server/gateway signing keys, or FastPath backend predates annotation propagation support. |
