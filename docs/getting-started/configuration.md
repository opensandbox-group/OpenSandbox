---
title: Configuration
description: Configure the OpenSandbox server using TOML and environment variables for Docker and Kubernetes runtimes.
---

# Configuration

The OpenSandbox server reads a **TOML** configuration file from `~/.sandbox.toml` by default. Override the path with `--config /path/to/sandbox.toml` or the `SANDBOX_CONFIG_PATH` environment variable.

## Generate and Run

```bash
# Generate a starter configuration for Docker or Kubernetes
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server init-config ~/.sandbox.toml --example k8s

# Overwrite an existing file
opensandbox-server init-config ~/.sandbox.toml --example docker --force

# Start the server
opensandbox-server --config ~/.sandbox.toml
```

Once running, interactive OpenAPI documentation is served at `http://<host>:<port>/docs` (Swagger UI) and `/redoc`.

## Authentication

When `server.api_key` (or `OPENSANDBOX_SERVER_API_KEY`) is set, every API request except `/health`, `/version`, `/docs`, `/redoc`, and `/openapi.json` must send the `OPEN-SANDBOX-API-KEY` header. SDKs and `osb` send this header automatically when configured with an API key or `OPEN_SANDBOX_API_KEY`.

::: warning Production Security
If `server.api_key` is unset, authentication is disabled. In non-interactive environments (containers or CI), the server refuses to start without an API key unless `OPENSANDBOX_INSECURE_SERVER=YES` is explicitly set. **Always configure an API key in shared or production environments.**
:::

## Key Configuration Areas

| Section | Purpose |
|---------|---------|
| `[server]` | Bind host/port, API key, creation timeout cap (`max_sandbox_timeout_seconds`), and concurrency limits |
| `[tenants]` | Multi-tenant provider configuration (`file`, `http`, `configmap`) and optional read-only `admin_api_keys` ([Multi-Tenancy](/guides/multi-tenancy)) |
| `[runtime]` | **Required.** Runtime type (`docker` or `kubernetes`), `execd_image`, init mode, and isolation config path |
| `[docker]` | Docker network mode (`host`, `bridge`, etc.), port allocation range, capabilities, and default binds/env |
| `[kubernetes]` | Workload provider (`batchsandbox` or `agent-sandbox`), namespace, templates, creation timeouts, and Fast Sandbox (`fastpath_*`) settings |
| `[agent_sandbox]` | Template and shutdown policy when `kubernetes.workload_provider = "agent-sandbox"` |
| `[ingress]` | Endpoint exposure (`direct` for Docker; `gateway` with `wildcard`, `uri`, or `header` routing and `[ingress.secure_access]` on Kubernetes) |
| `[egress]` | Egress sidecar image, mode (`dns`, `dns+nft`, or `forward`), upstream proxy chaining, and scan detection |
| `[storage]` | Host bind-mount allowlist (`allowed_host_paths`), OSSFS mount root, and default PVC size |
| `[store]` | Metadata persistence backend (`sqlite` by default, or `postgresql` for cluster deployments) |
| `[secure_runtime]` | Strong isolation profile (`gvisor`, `kata`, or Kubernetes `firecracker`) |
| `[execd]` | Kubernetes HMAC key ring (`auth_signing_key_file`) for derived `execd` access tokens |
| `[renew_intent]` | Automatic TTL extension on observed traffic ([Renew-on-Access](/guides/renew-on-access)) |
| `[automation]` | Fast Sandbox lifecycle automation, including `[automation.idle_pause]` ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake)) |
| `[otel]` | OTLP HTTP export for server latency metrics, SDK create metrics, and W3C distributed traces ([Telemetry](/guides/telemetry)) |
| `[log]` | Log level and optional rotating file output |

For every key, type, default, and validation rule, see the complete [server configuration reference](https://github.com/opensandbox-group/OpenSandbox/blob/main/server/configuration.md).

## Host Bind Mounts

`storage.allowed_host_paths` defaults to `[]`, rejecting all host bind mounts by default. Each configured prefix allows that directory and its descendants (preserving directory boundaries). Prefer narrow directory prefixes over broad roots (`/` or `D:/`) in shared environments.

## Command Output Storage

By default, `execd` captures foreground and background command output in `opensandbox-execd` under the system temporary directory. If a workload can fill or change permissions under `/tmp`, mount a separate writable filesystem at `/execd-output` inside each sandbox and set `EXECD_COMMAND_OUTPUT_DIR=/execd-output/private` in the sandbox environment before `execd` starts. This leaves the workload's `TMPDIR` unchanged. A different directory on the same filesystem still shares its free space and inodes.

Even with a dedicated command output directory, `execd` still needs write access to the system temporary directory to create scripts for Bash sessions.

The `execd` flag `--command-output-dir` overrides the environment variable. Use a writable absolute path dedicated to one `execd` instance. On Unix, `execd` creates missing parent directories with mode `0755` and the output directory with mode `0700`, subject to the process umask. An existing output directory must belong to the effective user of `execd` and grant no permissions to the group or others.

With the default path, whether implicit or set explicitly, `execd` also cleans up expired logs that older versions wrote directly in the system temporary directory. If you choose a different path, cleanup stays in that directory.

## Sandbox Expiration

- **Creation cap**: `server.max_sandbox_timeout_seconds` (minimum `60` when set) caps the `timeout` accepted on sandbox creation. Omit it to allow unbounded initial timeouts. It does not cap subsequent renewals or total lifetime.
- **Absolute renewal**: `POST /v1/sandboxes/{sandboxId}/renew-expiration` sets an absolute future `expiresAt` timestamp (which may extend or shorten the current expiration, and is not bounded by `max_sandbox_timeout_seconds`).
- **SDK `renew(duration)` semantics**: Duration-based SDK helpers compute `now + duration` rather than `current_expires_at + duration`. Calling `renew(5m)` when 30 minutes remain shortens the remaining lifetime to 5 minutes.

## Kubernetes Creation Wait

For `batchsandbox` and `agent-sandbox` workloads, `Sandbox.create()` waits until the Kubernetes workload reaches `Running` or `Allocated` (container scheduling readiness, not application-port readiness inside the sandbox). Watch events wake pending creates immediately, with periodic fallback reads when watches are unavailable:

| `[kubernetes]` Key | Default | Description |
|--------------------|---------|-------------|
| `sandbox_create_timeout_seconds` | `60` | Maximum total time to wait for a new sandbox to become ready |
| `pool_acquisition_timeout_seconds` | `30` | Maximum wait while blocked on exhausted `Pool` capacity (bounded by the overall create timeout) |
| `sandbox_create_poll_interval_seconds` | `1.0` | Fallback poll interval (seconds) when watch notifications do not arrive |

## Updating Kubernetes Pod labels from metadata

By default, `PATCH /v1/sandboxes/{sandboxId}/metadata` updates labels on the Kubernetes workload CR only. To propagate metadata changes onto dedicated `BatchSandbox` Pods (for example, so Kubernetes `NetworkPolicy` selectors match updated labels on running Pods), enable:

```toml
[kubernetes]
metadata_sync_pods = true
```

Key behaviors and constraints:

- Applies only to **dedicated (non-pooled) `BatchSandbox` Pods**. Pooled Pods, `agent-sandbox`, Fast Sandbox, and Docker keep their standard behavior.
- Synchronizes all accepted metadata updates (including `null` label deletions) to the live Pod and persists overrides in `sandbox.opensandbox.io/pod-label-overrides` so replacement Pods inherit them without incrementing CR generation.
- System prefixes (`opensandbox.io/` and `batch-sandbox.sandbox.opensandbox.io/`) are reserved and cannot be modified.
- Writes span the CR and Pod non-atomically: if a transient API error occurs partway through, retry the same `PATCH` request. Treat metadata write access as equivalent to `NetworkPolicy` label control.

## Environment Variables

| Variable | Description |
|----------|-------------|
| `SANDBOX_CONFIG_PATH` | Path to the server TOML file (overrides `~/.sandbox.toml`) |
| `OPENSANDBOX_SERVER_API_KEY` | Overrides `server.api_key` |
| `OPENSANDBOX_INSECURE_SERVER` | Set to `YES` to allow running without an API key in non-interactive environments |
| `OPENSANDBOX_STORE_POSTGRESQL_DSN` | Overrides `store.postgresql.dsn` when `[store].type = "postgresql"` |
| `OPENSANDBOX_SECURE_ACCESS_KEYS` / `OPENSANDBOX_SECURE_ACCESS_ACTIVE_KEY` | Injects `[ingress.secure_access]` signing keys from Secrets |
| `DOCKER_HOST` | Custom Docker daemon socket or TCP address |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Default OTLP collector URL when `[otel].enabled = true` and `[otel].endpoint` is unset |

## Related

- [Kubernetes Deployment](/deployment/) — Helm charts, Secrets, PostgreSQL persistence, and Ingress setup
- [Secure Container](/guides/secure-container) — Configure gVisor, Kata, or Firecracker isolation
- [Sandbox Network Security](/guides/network-security) — Outbound CIDR, domain, and port policies
- [Telemetry](/guides/telemetry) — Server, controller, ingress, and egress metrics and tracing
