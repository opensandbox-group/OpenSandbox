# OpenSandbox E2B Shim (Scaffold)

`components/e2b-shim` is the optional component proposed by [OSEP-0027](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0027-optional-e2b-compatibility.md). This README describes the current development scaffold only. It stays out of the docs site until the proof of concept works end to end.

> **Scaffold only.** Gate 0 of OSEP-0027 is pending. The binary loads and validates configuration and serves a liveness check. It registers no E2B routes and makes no calls to OpenSandbox or envd. This scaffold makes no SDK compatibility commitment.

[`pkg/rules`](pkg/rules) handles token derivation, template resolution, metadata encoding, timeouts and create options. [`pkg/native`](pkg/native) implements template-based create, get, delete, endpoint lookup and metadata patch against the [native lifecycle API](../../specs/sandbox-lifecycle.yml). The client retries selected read failures within a fixed attempt limit. It submits each mutation once. A lost response, a `429` on create or a `404` on metadata patch leaves the outcome ambiguous because the server may already have applied the write.

The client honors the caller's context deadline. A positive `ClientConfig.RequestTimeout` overrides the supplied HTTP client's timeout. When both a deadline and a timeout apply, the earlier one wins. With neither set, each create request has 45 seconds and other requests have 15 seconds per attempt. These limits govern HTTP requests. The sandbox lifetime is set separately by `TimeoutSeconds`.

[`pkg/adapter`](pkg/adapter) provides a standalone HTTP handler for one trusted administrative scope. It requires `X-API-KEY` and matches routes only under the configured compatibility prefix. Its constructor reserves the top-level `v1`, `v2` and `sandboxes` paths and requires an expected envd version in `MAJOR.MINOR.PATCH` format, at least `0.1.0`.

- `POST /v2/sandboxes` validates options before allocation. It returns `201` after observing a running sandbox with a finite lifetime, initializing envd, confirming the native state again and opening route admission.
- If initialization or admission fails, the handler attempts to revoke access and reads native state again before cleanup. It skips deletion if it cannot verify ownership, the template revision or a previously observed creation time. The read and delete are separate operations, so an external writer can still change the sandbox between them. The request log records `admission_revoked` and `native_delete` independently when cleanup runs.
- `DELETE /sandboxes/{id}` checks ownership and revokes access before requesting deletion. A `204` requires confirmed revocation and either native acceptance or confirmation that the sandbox has terminated or no longer exists. If DELETE returns `404` for a previously live sandbox or loses its reply, the handler checks native state without repeating the mutation. An unresolved outcome returns `503` with `Should-Retry: false`. Physical cleanup can continue asynchronously.
- A conflicting delete for the same ID on the same handler returns `409`. List, info, connect, pause and timeout changes return `501`.

The caller supplies the native client, envd initializer and admission controller. Its own tests use an in-memory native backend and stand-ins for initialization and admission. Neither subcommand mounts this handler.

[`pkg/envdinit`](pkg/envdinit) is the envd initializer for newly created sandboxes. Through the native endpoint, it sends one `POST /init` with the access token, the template's `default_user` and `envVars`. envd must report the template's `expected_envd_version` in `X-Envd-Version` and the same user in `X-Envd-Defaults`. envd accepts every request until it has a token, so the initializer also requires `GET /metrics` to succeed with the token and to return `401` with a wrong token and without one. It does not retry any request. By default, it connects directly and ignores proxy environment variables. If any step fails, the adapter runs the cleanup described above.

With envd `0.4.0` or later, the pinned SDK names no user unless the caller does. envd would then run commands and file operations as `root`, so every template needs an explicit `default_user`. This is a default, not a restriction: a client with the access token can still name another user, including `root`. The initializer does not check that the user exists in the guest image. If it does not, envd rejects requests that name no user. Sandboxes resumed from a pause need separate handling.

[`pkg/router`](pkg/router) forwards E2B data-plane requests to envd and implements the adapter's admission controller. Neither subcommand uses it.

- **Request checks.** The sandbox ID and port come from the host name `<port>-<sandbox-id>.<domain>`, from the `E2b-Sandbox-Id` and `E2b-Sandbox-Port` headers, or from both if they agree. Only port `49983` is allowed. `X-Access-Token` must match the token derived for that sandbox, and a request that fails this check causes no native request. Signed file URLs without the token are therefore rejected. `/init`, `/upgrade` and envd's freeze operations return `403`. All other envd methods pass, including those the shim has not tested.
- **Forwarding.** The path, query, body and response are not changed. The router removes native routing headers sent by the client and `X-API-KEY`, then adds the headers of the native endpoint. It uses HTTP/1.1, ignores proxy environment variables and opens a connection for each request, so `net/http` never resends one. It does not forward connection upgrades.
- **Admission.** A request is forwarded only while native state shows a `Running` sandbox that this adapter owns and that has not expired. A successful read is valid for two seconds from its start, or until the expiration that it reported if that is earlier. While requests are active, the router reads the state and route again halfway through this period, which is normally after one second (`GetSandbox` and `GetEndpoint`, about two native reads per second for each sandbox with active requests, and none while a sandbox is idle). It repeats a failed read at shorter and shorter intervals. Native changes take effect at the next read, for new requests as well: a deletion, a pause or a changed route then ends all active requests to that sandbox, and an earlier expiration observed by `GetSandbox` immediately caps the admission, endpoint lookup and retries even if `GetEndpoint` stalls or fails. If no further read succeeds before the period ends, active requests end too, even if a native read is still in progress. This also happens when native reads are slow: sequential reads that keep taking more than one second interrupt long requests. Per-sandbox polling and the two-second validity window are a Gate 1a implementation over the `/v1` API, not a long-term scale design. No request is replayed.
- **Restart.** The adapter returns a token only after envd is initialized, so a verified token also admits sandboxes created before the router started. No admission records need to be restored.
- **Close.** `Close` rejects new requests, interrupts active ones and waits up to five seconds for them to end. Access then stays closed in memory until a successful `Open`. Once active requests have ended, the router checks native state after `timeout_max_seconds` and drops the closed record only if the sandbox is absent (`404`) or `Terminated`; if a deletion failed or native renewal extended the lifetime beyond `timeout_max_seconds`, access stays denied and the router checks again later. At most eight of these checks run at once and the rest wait, so after a bulk deletion, records can be kept for longer while access stays denied. This state is lost on restart: if a native deletion failed and the router restarts, the token holder can reach the sandbox again until it is deleted or expires. `Close` covers only requests handled by the same `Handler` and is not shared across replicas. It does not stop commands that envd has already started.
- **Errors.** A sandbox that is closed, expired, terminated or not found returns `502` with a message that the pinned SDK reports as not running. An unconfirmed state returns `503`.

The router does not detect an envd restart in a running sandbox. envd then has no token until it is initialized again. The router still checks the token, but other network paths to envd are not protected.

Development commands and dependency guidelines: [DEVELOPMENT.md](DEVELOPMENT.md)

## What the scaffold does

The binary has two service subcommands that share the same skeleton, plus `version` (build information) and `help`:

| Subcommand | Planned role (not implemented) | Current behavior |
|---|---|---|
| `adapter` | Translate E2B lifecycle requests to the native lifecycle API | Validate configuration, serve `/healthz` |
| `router` | Forward E2B command and file traffic to upstream envd | Validate configuration, serve `/healthz` |

HTTP behavior:

- `GET /healthz` and `HEAD /healthz` return `200`. The check needs no API key and its body contains no configuration. It only reports that the process is running; it does not check the native backend, envd readiness, or E2B compatibility. There is no `/readyz`.
- Other methods on `/healthz` return `405`.
- Every other path returns `404`, including `/`, `/v2/sandboxes`, `/sandboxes`, and the same paths under the compatibility prefix. No E2B route is registered at the root or under the prefix.

All configuration errors are reported before the server starts listening. Errors name the field or category only; they never echo secret values, raw configuration, or URLs.

## Build and run

```bash
make build
./bin/e2b-shim --help
./bin/e2b-shim adapter --config ./e2b-shim.json
```

`--listen` overrides the listen address from the environment and the file. An explicitly empty `--config` is a usage error (exit code `2`). `SIGINT` and `SIGTERM` stop the server with a bounded graceful shutdown.

## Configuration file

The file must contain a JSON object. The loader rejects unknown fields, trailing data, and `null` for top-level fields. Field names match exactly, including inside template entries and secret references; a key that differs only in case is an unknown field. Secret fields accept references only. The loader decodes file-based secret references even when an environment override is present. Scalar settings are decoded after applying overrides. Decode and secret-resolution errors precede semantic validation errors.

```json
{
  "listen": "127.0.0.1:8080",
  "compat_prefix": "/compat/e2b",
  "native_api_url": "https://opensandbox.example.internal/v1",
  "adapter_id": "e2b-shim-dev",
  "domain": "sandbox.example.internal",
  "hmac_key_version": "v1",
  "timeout_default_seconds": 300,
  "timeout_min_seconds": 60,
  "timeout_max_seconds": 3600,
  "templates": [
    {
      "template_id": "base",
      "aliases": ["base-envd"],
      "native_template_id": "envd-only-base",
      "revision": "envd-only-base.rev-1",
      "expected_envd_version": "0.8.0",
      "default_user": "user"
    }
  ],
  "adapter_api_key": { "env": "MY_ADAPTER_API_KEY" },
  "native_api_key": { "file": "/run/secrets/native-api-key" },
  "hmac_key": { "file": "/run/secrets/hmac-key" }
}
```

| Field | Required | Default | Rules |
|---|---|---|---|
| `listen` | No | `127.0.0.1:8080` | `host:port` with a decimal port `0`–`65535`. The host may contain letters, digits, and `.-_:[]`. An empty host listens on all interfaces. |
| `compat_prefix` | No | `/compat/e2b` | Absolute path below `/`. One trailing `/` is removed. Disallows queries, fragments, `%`, `\`, whitespace, control characters, and empty, `.` or `..` segments. Must not be `/healthz` or start with `/healthz/`. |
| `native_api_url` | Yes | — | Hierarchical `http` or `https` URL with a host. A base path such as `/v1` is allowed. An explicit port must be `1`–`65535`. No user info, query, or fragment. The scaffold does not connect to it. |
| `adapter_id` | Yes | — | Deployment identity for the future E2B `clientID`, persisted as a native sandbox metadata label value. Must match Fast Sandbox label-value syntax `^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$` (1–63 ASCII characters; no whitespace, control characters, or `@`). |
| `domain` | No | empty | Bare host name. Disallows `/`, `?`, `#`, `@`, `:`, whitespace, and control characters. |
| `hmac_key_version` | Yes | — | HMAC key configuration label, persisted as a native sandbox metadata label value. Must match Fast Sandbox label-value syntax `^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$` (1–63 ASCII characters; no whitespace, control characters, or `@`). |
| `timeout_default_seconds` | No | `300` | Integer. Omitted-timeout default for create and connect policy evaluation. |
| `timeout_min_seconds` | No | `60` | Integer, at least `60`, the OSEP-0027 initial-profile create minimum. The native create API also requires at least 60 seconds. |
| `timeout_max_seconds` | Yes | — | Integer. Copy it explicitly from the native deployment; the scaffold does not verify it against the native server. |
| `templates` | No | `[]` | See below. An empty list means no template is available. |
| `adapter_api_key`, `native_api_key`, `hmac_key` | Yes | — | Secret reference: exactly one of `{"env": "NAME"}` or `{"file": "/path"}`. |

Timeouts must be integer seconds and satisfy `timeout_min_seconds` ≤ `timeout_default_seconds` ≤ `timeout_max_seconds`. Each value must fit in a Go `time.Duration` after conversion to nanoseconds (at most `9223372036` seconds). Request-level timeout evaluation is implemented as pure functions in `pkg/rules` and is not yet wired to HTTP endpoints.

Each element of `templates` must be an object with a non-empty `template_id`, `native_template_id`, `revision`, `expected_envd_version`, and `default_user`. `revision` is persisted as a native sandbox metadata label value and must match Fast Sandbox label-value syntax `^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$` (1–63 ASCII characters; `@` is disallowed). Omitting `aliases` or setting it to `null` means an empty list, and each alias must be non-empty. Whitespace and control characters are disallowed in the five required fields and in aliases. Template IDs and aliases share one selector namespace and must be unique across all mappings, and each `revision` must be unique. Three optional per-template fields are also supported (explicit JSON `null` is rejected on all three): `ready` (boolean, default `true`; `false` blocks new creates while keeping `revision` lookup available for existing owned instances), `profile_compatible` (boolean, default `true`; `false` blocks new creates for incompatible mappings), and `timeout_max_seconds` (integer tightening the per-template ceiling within `timeout_min_seconds`..`timeout_max_seconds`). The configuration loader does not query native template readiness over the network.

## Gate 1a Create Options Inventory

`pkg/rules.ValidateCreateRequest` evaluates every field of the pinned `e2b==2.62.1` `NewSandboxV2` and legacy `NewSandbox` models before any allocation or side effect:

| Field | Gate 1a disposition | Rationale & validation rule |
|---|---|---|
| `templateID` | Accept | Required non-empty JSON string; resolved against approved, ready, profile-compatible `templates` (`template_id` or `aliases`) and recorded by canonical `revision`. |
| `timeout` | Accept | Optional JSON integer seconds (`timeout_default_seconds` = `300` when omitted); must satisfy `timeout_min_seconds`..effective template/profile max without clamping or rounding; `null`, booleans, floats (including `60.0`), scientific notation, strings, and overflow are rejected. |
| `metadata` | Accept | Optional `map[string]string` (`{}` or omitted accepted; `null`, non-object, duplicate keys, or non-string values rejected); keys must be 1–63 character Fast Sandbox DNS labels (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`) outside reserved `opensandbox.io/` and `e2b-shim-` prefixes, and values must be 1–63 character label values (`^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$`). |
| `envVars` | Accept | Optional `map[string]string` (`{}` or omitted accepted; `null`, non-object, duplicate keys, or non-string values rejected); keys must be non-empty without `=` or NUL bytes, and values must contain no NUL bytes. `pkg/envdinit` sends them in the private envd `POST /init` rather than as native template-mode `env` overrides. Not yet accepted on Fast Sandbox (E10). |
| `autoPause` | Accept default only | Omitted or `false` accepted; `true` rejected (`ErrUnsupportedOption`) because automatic pause on timeout is excluded from Gate 1a; `null` or non-boolean rejected. |
| `autoPauseMemory` | Reject | Omitted only; any explicit value (`true`, `false`, `null`, etc.) rejected (`ErrUnsupportedOption`) because auto-pause snapshot modes are excluded. |
| `autoResume` | Reject | Omitted only; any explicit value rejected (`ErrUnsupportedOption`) because automatic resume is excluded. |
| `secure` | Accept default only | Legacy `NewSandbox` field; omitted or `true` accepted because envd communication is always authenticated; `false` rejected (`ErrUnsupportedOption`); `null` or non-boolean rejected. |
| `allow_internet_access` | Accept default only | Omitted or `true` accepted; `false` rejected (`ErrUnsupportedOption`) rather than ignoring requested internet egress denial; `null` or non-boolean rejected. |
| `network` | Reject | Omitted only; any explicit value rejected (`ErrUnsupportedOption`) rather than ignoring per-sandbox network policy rules. |
| `mcp` | Reject | Omitted only; any explicit value rejected (`ErrUnsupportedOption`) because E2B MCP server configuration is unsupported. |
| `iam` | Reject | Omitted only; any explicit value rejected (`ErrUnsupportedOption`) because E2B workload identity is unsupported. |
| `volumeMounts` | Reject | Omitted only; any explicit value rejected (`ErrUnsupportedOption`) because E2B volume mounts are unsupported and rejected in native template mode. |
| Unknown fields | Reject | Any unrecognized field (`ErrUnknownField`), duplicate JSON key (`ErrDuplicateField`), non-object body, or trailing token is rejected before side effects. |

## Environment variables

Environment variables override the file. An explicit empty value is used as the override and checked against the field rules.

| Variable | Overrides |
|---|---|
| `E2B_SHIM_LISTEN` | `listen` (the `--listen` flag overrides this variable) |
| `E2B_SHIM_COMPAT_PREFIX` | `compat_prefix` |
| `E2B_SHIM_NATIVE_API_URL` | `native_api_url` |
| `E2B_SHIM_ADAPTER_ID` | `adapter_id` |
| `E2B_SHIM_DOMAIN` | `domain` |
| `E2B_SHIM_HMAC_KEY_VERSION` | `hmac_key_version` |
| `E2B_SHIM_TIMEOUT_DEFAULT_SECONDS` | `timeout_default_seconds` |
| `E2B_SHIM_TIMEOUT_MIN_SECONDS` | `timeout_min_seconds` |
| `E2B_SHIM_TIMEOUT_MAX_SECONDS` | `timeout_max_seconds` |
| `E2B_SHIM_TEMPLATES` | `templates`, as a JSON array with the same schema |
| `E2B_SHIM_ADAPTER_API_KEY` or `E2B_SHIM_ADAPTER_API_KEY_FILE` | `adapter_api_key` |
| `E2B_SHIM_NATIVE_API_KEY` or `E2B_SHIM_NATIVE_API_KEY_FILE` | `native_api_key` |
| `E2B_SHIM_HMAC_KEY` or `E2B_SHIM_HMAC_KEY_FILE` | `hmac_key` |

Precedence, highest first: `--listen` flag, environment variable, configuration file, default. `--config` is optional; without it, all required settings must come from the environment.

## Secrets

- A secret comes from one source. Setting both `E2B_SHIM_X` and `E2B_SHIM_X_FILE` for the same secret is an error.
- Missing, empty, or unreadable secrets are errors.
- For file sources, one trailing `\n` or `\r\n` is removed. No other trimming is applied. Environment values are used as is.
- The standalone handler constructor (`adapter.New`) rejects `adapter_api_key` values with control characters or leading or trailing ASCII spaces. Spaces inside the key are significant.
- Loaded secrets are redacted in every formatted, JSON, and log output of the configuration.

## Limitations

- The binary exposes no E2B routes. The regular Go tests use local fixtures. The [optional Docker test](DEVELOPMENT.md#run-the-python-sdk-against-envd) runs `e2b==2.62.1` against envd `0.8.0` with a simulated native lifecycle API. Fast Sandbox requires separate verification.
- `/healthz` is liveness only.
- `timeout_max_seconds` is not checked against the native server.
- Template mappings are not checked against native templates.
