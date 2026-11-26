# OpenSandbox Server configuration reference

All TOML configuration options for the OpenSandbox lifecycle server (`opensandbox-server`). Schema: [`opensandbox_server/config.py`](opensandbox_server/config.py) (`AppConfig`).

- **Default path:** `~/.sandbox.toml`; override with `SANDBOX_CONFIG_PATH` or `--config`.

Example files in this repository:

| File | Purpose |
|------|---------|
| [`example.config.toml`](opensandbox_server/examples/example.config.toml) | Docker runtime (English) |
| [`example.config.zh.toml`](opensandbox_server/examples/example.config.zh.toml) | Docker runtime (中文) |
| [`example.config.k8s.toml`](opensandbox_server/examples/example.config.k8s.toml) | Kubernetes runtime (English) |
| [`example.config.k8s.zh.toml`](opensandbox_server/examples/example.config.k8s.zh.toml) | Kubernetes runtime (中文) |
| [`example.config.flux.toml`](opensandbox_server/examples/example.config.flux.toml) | Flux + SandboxSched, single-instance SQLite default |
| [`example.config.flux.ha.toml`](opensandbox_server/examples/example.config.flux.ha.toml) | Flux + SandboxSched, multi-instance shared PostgreSQL |

---

## Table of contents

1. [Top-level sections](#top-level-sections)
2. [`[server]`](#server--lifecycle-api)
3. [`[log]`](#log)
4. [`[runtime]`](#runtime--required)
5. [`[flux_sandbox]`](#flux_sandbox--only-when-runtime--flux)
6. [`[docker]`](#docker--only-when-runtime--docker)
7. [`[kubernetes]`](#kubernetes--only-when-runtime--kubernetes)
8. [`[agent_sandbox]`](#agent_sandbox--only-with-kubernetes--agent-sandbox)
9. [`[ingress]`](#ingress)
10. [`[egress]`](#egress)
11. [`[storage]`](#storage)
12. [`[store]`](#store)
13. [`[secure_runtime]`](#secure_runtime)
14. [`[renew_intent]`](#renew_intent--experimental)
15. [Environment variables (outside TOML)](#environment-variables-outside-toml)
16. [Cross-field validation rules](#cross-field-validation-rules)

---

## Top-level sections

| Section | Required | When |
|---------|----------|------|
| `[server]` | No | Always |
| `[proxy]` | No | Always; server-side reverse-proxy target |
| `[log]` | No | Always |
| `[runtime]` | **Yes** | Always |
| `[flux_sandbox]` | Yes for Flux | `runtime.type = "flux"` |
| `[docker]` | No | `runtime.type = "docker"` |
| `[kubernetes]` | No | `runtime.type = "kubernetes"` (defaults applied if missing) |
| `[agent_sandbox]` | No | Only with `kubernetes.workload_provider = "agent-sandbox"` |
| `[ingress]` | No | Ingress exposure mode |
| `[egress]` | No | Needed when clients create sandboxes with `networkPolicy` |
| `[storage]` | No | Host bind allowlist / OSSFS mount root |
| `[store]` | No | Server-managed persistence backend |
| `[secure_runtime]` | No | gVisor / Kata / Firecracker |
| `[renew_intent]` | No | Auto-renew on access |
| `[automation]` | No | Lifecycle automation umbrella (idle auto-pause today) |
| `[otel]` | No | OTLP export for Server metrics and distributed traces |
| `[execd]` | No | Kubernetes-only HMAC signing key ring for execd authentication |
| `[tenants]` | No | Multi-tenant API key resolution and namespace isolation (Kubernetes runtime only) |

---

## `[server]` — Lifecycle API

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `host` | string | `"0.0.0.0"` | HTTP API bind address. |
| `port` | integer | `8080` | Listen port (1–65535). |
| `api_key` | string \| omitted | `null` | If set, requests must send header `OPEN-SANDBOX-API-KEY` (public routes like `/health`, `/docs` excluded). If unset, API key checks are skipped, and startup requires explicit risk acknowledgment: interactive TTY `YES` or `OPENSANDBOX_INSECURE_SERVER=YES`. |
| `cors_allow_origins` | array of strings | `["*"]` | Allowed CORS origins for browser requests. |
| `cors_allow_credentials` | boolean | `false` | Whether CORS responses emit `Access-Control-Allow-Credentials`. Cannot be `true` when `cors_allow_origins` includes `"*"`. |
| `eip` | string \| omitted | `null` | Public IP/hostname used as the host part of returned sandbox endpoint URLs (mainly Docker runtime). |
| `max_sandbox_timeout_seconds` | integer \| omitted | `null` | Cap on the `timeout` field of **create** requests (≥ 60). Does not apply to renew-expiration or total lifetime. Omit to disable. |
| `timeout_keep_alive` | integer | `30` | Idle keep-alive timeout (s) passed to uvicorn. |
| `timeout_graceful_shutdown` | integer | `5` | Seconds uvicorn waits for in-flight requests before forcing shutdown. |
| `limit_concurrency` | integer | `1024` | Max concurrent in-flight HTTP requests. At capacity, the server returns HTTP 503 with `SERVER::CONCURRENCY_LIMIT_EXCEEDED` and `Retry-After: 1` before dispatch. `/health` and `/version` are exempt. `0` disables the cap. |
| `backlog` | integer | `2048` | Socket listen backlog passed to uvicorn. |
| `thread_pool_size` | integer | `200` | Anyio threadpool size for sync route handlers. |
| `loop` | `"auto"` \| `"uvloop"` \| `"asyncio"` | `"auto"` | Event loop; `auto` prefers uvloop. |
| `http` | `"auto"` \| `"httptools"` \| `"h11"` | `"auto"` | HTTP parser; `auto` prefers httptools. |

For fleet updates, bound the total number of outstanding requests across both policy and vault operations. For example, updating both for 984 sandboxes can produce 1,968 requests. With the default cap, a shared client limit of 512 leaves room for other traffic.

An HTTP 503 with `SERVER::CONCURRENCY_LIMIT_EXCEEDED` means the middleware rejected the request before the handler ran. You can safely retry that rejected request even for a non-idempotent write. A generic 503 leaves the outcome of a write unknown.

The server sends the same `Retry-After` delay to every client it rejects. To avoid retrying in lockstep, clients must wait at least the advertised delay and add random jitter. Retry only the rejected items within a fixed deadline.

---

## `[proxy]`

> [!WARNING]
> **Deprecated — maintenance mode:** The server-proxied data path (`/sandboxes/{id}/proxy/{port}`) is deprecated: no new features, security and bug fixes only. Route data-plane traffic through the ingress gateway instead. With `runtime.type = "docker"` the server accepts only `mode = "direct"` in [`[ingress]`](#ingress), so on Docker the data path off the server proxy is the direct endpoint the server returns for each sandbox; see [Single-Host Network (Docker)](../docs/architecture/network/single-host-network.md).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `resolve_internal` | boolean | `true` | `true`: reverse-proxy targets the sandbox internal IP (Docker bridge / provider internal endpoint). `false`: targets the server-local host-mapped port — required when the server cannot route to sandbox bridge IPs (e.g. server container on a Compose network while sandboxes run on the default bridge; macOS launchd/systemd session). |

---

## `[log]`

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `level` | string | `"INFO"` | Server log level (e.g. `"DEBUG"`, `"WARNING"`). |
| `file_enabled` | boolean | `false` | Write logs to rotating files instead of stdout. |
| `file_path` | string \| omitted | `null` | Main log file; default `~/logs/opensandbox/server.log`. |
| `access_file_path` | string \| omitted | `null` | Access log file; default `~/logs/opensandbox/access.log`. |
| `file_max_bytes` | integer | `104857600` | Max bytes per file before rotation. |
| `file_backup_count` | integer | `5` | Rotated files to retain. |

---

## `[runtime]` — **required**

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `type` | string | — | **`docker`**, **`kubernetes`**, or **`flux`**. Selects which runtime implementation loads. |
| `execd_image` | string | — | OCI image containing the **execd** binary used to bootstrap command/file access inside the sandbox. |

---

## `[flux_sandbox]` — only when `runtime.type = "flux"`

Connects the server to the Flux `SandboxProviderService` exposed by SandboxSched or its controller adapter.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `endpoint` | string | — | SandboxSched gRPC endpoint, for example `flux-sandbox-controller.flux-system.svc:9091`. Every OpenSandbox replica should use an endpoint that can route requests to healthy SandboxSched replicas. |
| `timeout_seconds` | float | `15.0` | Timeout for each gRPC call. The Flux recovery stale window is `max(60, 2 * timeout_seconds)` seconds. |
| `auth_token` | string \| omitted | `null` | Optional bearer token for SandboxSched authentication. |
| `use_tls` | boolean | `false` | Whether to use a TLS-secured gRPC channel. |

The optional `[kubernetes]` block supplies the Flux namespace and enables direct CR patching for sandbox expiration updates. The default Flux namespace is `flux-system`.

---

## `[docker]` — only when `runtime.type = "docker"`

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `network_mode` | string | `"host"` | Sandbox network: **`host`**, **`bridge`**, **`none`**, **`pasta`**, **`slirp4netns`**, or a custom network name. Egress sidecar + `networkPolicy` require **`bridge`**. |
| `api_timeout` | integer \| omitted | `null` | Docker API timeout (s); default 180 when unset. |
| `host_ip` | string \| omitted | `null` | Host/IP used when rewriting bridge-mode endpoint URLs (e.g. `host.docker.internal`). |
| `drop_capabilities` | list of strings | See `config.py` | Linux capabilities dropped from sandbox containers. |
| `apparmor_profile` | string \| omitted | `null` | AppArmor profile name; empty uses Docker default. Also applied to the execd cache container. |
| `no_new_privileges` | boolean | `true` | Block privilege escalation. |
| `seccomp_profile` | string \| omitted | `null` | Seccomp profile name or absolute path; empty uses Docker default. Also applied to the execd cache container (e.g. set `unconfined` on hosts whose default profile blocks execd). |
| `pids_limit` | integer | `4096` | Max PIDs per sandbox container; `0` disables. |
| `sandbox_env` | table | `{}` | Env vars injected into every sandbox. Create-request keys override these defaults. When configured, `runtime.execd_isolation_config` supplies `EXECD_ISOLATION_CONFIG` regardless of either value. |
| `sandbox_binds` | string[] | `[]` | Bind mounts for every sandbox (`host:container[:mode]`); prepended to request-derived binds. |
| `port_range_min` / `port_range_max` | integer | `40000` / `60000` | Host port range for bridge-mode allocation. Range must span ≥ 100 ports; each sandbox needs 2–3 ports (3 with egress). |
| `publish_host` | string | `"0.0.0.0"` | Address Docker publishes sandbox ports on. Use `127.0.0.1` (server on host) or the bridge gateway IP (server in container) to keep ports off public interfaces; the server then reaches sandbox ports at that address. Must be an IPv4 address. |

---

## `[kubernetes]` — only when `runtime.type = "kubernetes"`

Missing table → defaults from `KubernetesRuntimeConfig`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `kubeconfig_path` | string \| omitted | `null` | Kubeconfig path; often unset in-cluster. |
| `insecure_skip_tls_verify` | boolean | `false` | Skip apiserver TLS verification (temporary workaround only). |
| `namespace` | string \| omitted | `null` | Namespace for sandbox workloads. |
| `workload_provider` | string \| omitted | `null` | **`batchsandbox`** (default) or **`agent-sandbox`**. |
| `metadata_sync_pods` | boolean | `false` | When enabled, synchronize all accepted metadata label changes to dedicated BatchSandbox Pods and persist recreation overrides. Pooled Pods and other providers are excluded. See [Pod label updates](../docs/getting-started/configuration.md#updating-kubernetes-pod-labels-from-metadata). |
| `batchsandbox_template_file` | string \| omitted | `null` | BatchSandbox CR YAML template path (batchsandbox only). For dedicated Pods, the server preserves an explicit `readinessProbe` on the container named `sandbox`. No probe is added by default. The probe controls Kubernetes Pod readiness. Clients should still check execd health before use. |
| `image_pull_policy` | string \| omitted | `"IfNotPresent"` | Main sandbox container pull policy for BatchSandbox and agent-sandbox (`Always`/`IfNotPresent`/`Never`). |
| `sandbox_create_timeout_seconds` | integer | `60` | Max wait for a new sandbox to become ready. |
| `pool_acquisition_timeout_seconds` | integer | `30` | Max wait blocked by Pool capacity (does not extend create timeout). |
| `sandbox_create_poll_interval_seconds` | float | `1.0` | Fallback status-check interval without informer events. |
| `informer_resync_seconds` | integer | `300` | **[Beta]** Informer full resync period. |
| `informer_watch_timeout_seconds` | integer | `60` | **[Beta]** Watch stream restart interval. |
| `read_qps` / `read_burst` | float / integer | `0` / `0` | K8s get/list rate limit; `0` = unlimited (burst `0` uses QPS). |
| `write_qps` / `write_burst` | float / integer | `0` / `0` | K8s write rate limit; same semantics. |
| `execd_init_resources` | table \| omitted | `null` | Resource requests/limits for the execd init container: `limits` / `requests` maps, e.g. `{ cpu = "100m", memory = "128Mi" }`. |

### BatchSandbox vs agent-sandbox

Workloads are created by a **workload provider**; there is no `[batchsandbox]` table. BatchSandbox is configured entirely under `[kubernetes]`.

| | BatchSandbox (default) | agent-sandbox |
|--|------------------------|---------------|
| Provider value | `"batchsandbox"` or omit | `"agent-sandbox"` |
| Template file | `kubernetes.batchsandbox_template_file` | `[agent_sandbox].template_file` |
| Image pull policy | `kubernetes.image_pull_policy` | `kubernetes.image_pull_policy` |
| Extra TOML table | None | `[agent_sandbox]` required |

All other `[kubernetes]` keys apply to both providers.

### fsb (fast-sandbox) settings under `[kubernetes]`

The kubernetes runtime also serves fsb (`fsb-`) sandboxes side by side; these fields are always available.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `fastpath_endpoint` | string | `"fast-sandbox-fastpath.opensandbox.svc:9090"` | Fast-Path Server gRPC endpoint. |
| `fastpath_auth_enabled` | boolean | `false` | Enable FastPath caller authentication and TLS; defaults to `false` (plaintext gRPC) for zero-prerequisite compatibility. |
| `fastpath_tls_ca_file` | string \| omitted | `null` | Trusted FastPath serving CA PEM file, reloaded when changed; omitted uses system roots. |
| `fastpath_tls_server_name` | string \| omitted | `null` | Explicit expected TLS DNS identity when different from the connection address. Certificate verification remains mandatory. |
| `fastpath_timeout_seconds` | number | `30.0` | Per-RPC gRPC deadline. |
| `fastpath_wait_ready_seconds` | number | `30.0` | Bounded readiness wait for DataPlaneReady after Create. |
| `fastpath_checkpoint_timeout_seconds` | number | `120.0` | Per-RPC gRPC deadline for synchronous snapshot and pause operations. |
| `fastpath_resource_pool` | string | `"default-pool"` | SandboxPool when `extensions.poolRef` is unset. |
| `fastpath_caller_service_account` | string \| omitted | `null` | ServiceAccount name requested in Kubernetes `TokenRequest` for FastPath caller authentication; omitted uses `OPENSANDBOX_FASTPATH_CALLER_SA` or `"opensandbox-server"`. |
| `template_s3_publish_secret` | string | `"sandbox-oss-credentials"` | Object-store credentials secret for server-created SandboxTemplates (`format: native`). |
| `template_oci_publish_secret` | string \| omitted | `null` | Name of a `kubernetes.io/dockerconfigjson` Secret in each template's namespace, used as `output.publishSecretRef` for `format: overlaybd` SandboxTemplate builds (fast-sandbox OCI publication). Required when creating overlaybd templates; native templates keep using `template_s3_publish_secret`. See [OCI templates](../docs/guides/oci-templates.md) for setup. |
| `template_mitm_ca_secret` | string \| omitted | `null` | Secret holding the pinned cluster MITM CA certificate (OSEP-0022). When set, server-created SandboxTemplates bake `spec.egressMitmCertificate` from it (certificate entry only, never the private key); unset keeps templates CA-free. The Secret must exist in each template's namespace (ops-runbook distribution); a missed copy fails the build observably. |
| `template_mitm_ca_secret_key` | string | `"ca.crt"` | Secret entry holding the CA certificate when `template_mitm_ca_secret` is set. |
| `template_pci_enabled` | boolean | `false` | When `true`, stamp `metadata.annotations["sandbox.fast.io/pci-enabled"] = "true"` on server-created `SandboxTemplate` CRs (OverlayBD/OCI and Native) to opt into VirtIO-PCI builds for OSEP-0037 volumes. Default `false` preserves existing MMIO behavior. |
| `egress_signing_key_secrets` | list of string | `[]` | Names of dedicated public-only Kubernetes Secrets in the server namespace holding Fast Sandbox pool ES512 public keys (`signing.pub` and `kid` entries only — keep private `signing.key` in a separate pool-mounted Secret, current version first) published at `GET /credential-vault/jwks/{kid}` (OSEP-0025). Entries must be non-empty, unique, and disjoint from `template_mitm_ca_secret`. Sidecar per-sandbox ES512 keys are provisioned automatically without listing them here. |

---

## `[agent_sandbox]` — only with `kubernetes.workload_provider = "agent-sandbox"`

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `template_file` | string \| omitted | `null` | Sandbox CR YAML template path. |
| `shutdown_policy` | string | `"Delete"` | **`Delete`** or **`Retain`** when the sandbox expires. |
| `ingress_enabled` | boolean | `true` | Whether ingress routing to agent-sandbox pods is expected. |

---

## `[ingress]`

Ingress exposure for sandbox endpoints. With `runtime.type = "docker"`, only `mode = "direct"` is allowed. `secure_access` is currently Kubernetes-only and requires `mode = "gateway"`.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `mode` | string | `"direct"` | **`direct`** — clients reach sandboxes without an L7 gateway. **`gateway`** — use `[ingress.gateway]`. |
| `gateway.address` | string | — | Gateway host, **no URL scheme**. Wildcard domain (e.g. `*.example.com`) required for `route.mode = "wildcard"`; forbidden otherwise. |
| `gateway.route.mode` | string | — | **`wildcard`** (host-based) / **`uri`** (path-prefix) / **`header`** routing. |
| `secure_access` | table \| omitted | `null` | OSEP-0011 signing config: signed route tokens + static SecureAccessTokens. Also injectable via `OPENSANDBOX_SECURE_ACCESS_KEYS` / `OPENSANDBOX_SECURE_ACCESS_ACTIVE_KEY`. |

### Fast Sandbox unsigned wildcard endpoints

For a single namespace, configure `[ingress.gateway]` with `address = "*.sandbox.example.com"` and `[ingress.gateway.route]` with `mode = "wildcard"`. Start ingress with `--mode header --fastpath-endpoint <host:port> --fast-sandbox-namespace <namespace>` (and `--provider-type fast-sandbox` for a standalone Fast Sandbox gateway). The namespace must match the namespace the server uses for these sandboxes; the option accepts exactly one Kubernetes namespace, not a list or wildcard. `getEndpoint` then returns `<sandbox-id>-<port>.sandbox.example.com` without routing headers. Configure wildcard DNS and TLS at the front proxy, preserving the Host header.

For the ingress-gateway Helm chart, set `gateway.fastSandboxNamespace` to the same namespace and `gateway.fastpathEndpoint` to the FastPath address; keep `gateway.gatewayRouteMode = "header"` for Host routing.

Signing keys are not required for this wildcard mode. It provides no client authentication: protect the gateway with network isolation or an authenticating front proxy, especially for execd access. The namespace restriction also rejects signed `f1.` routes for other namespaces. Header and URI endpoint generation still requires shared signing keys; `expires` remains unsupported for Fast Sandbox endpoints. See [Fast Sandbox networking](../docs/architecture/fast-sandbox/networking.md).

---

## `[egress]`

Egress sidecar image and enforcement mode. The sidecar is only attached to sandboxes created **with** a `networkPolicy`, except in `mode = "forward"`, where it is attached to every sandbox.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `image` | string \| omitted | `null` | Egress sidecar OCI image. **Required** when clients send `networkPolicy`. |
| `mode` | string | `"dns"` | **`dns`** — DNS-proxy enforcement (CIDR/IP rules not enforced); **`dns+nft`** — adds nftables for CIDR/IP enforcement where available; **`forward`** — relay every sandbox TCP connection to `upstream_proxy` via `CONNECT` (Docker bridge & Kubernetes non-pooled, see below). |
| `dns_upstreams` | list \| omitted | `null` | `forward` only: policy DNS resolver(s), literal IP with optional `:port`. `REFUSED` is final and there is no fallback resolver. |
| `disable_ipv6` | bool | `true` | IPv6 egress is incomplete (esp. Kubernetes); set `false` only deliberately. |
| `otlp_endpoint` | string \| omitted | `null` | OTLP/**HTTP** endpoint for sidecar metrics (both runtimes). Infrastructure config — not settable per request. |
| `readiness_timeout_seconds` | float | `30.0` | Docker only: max wait for sidecar health endpoint (> 0). |
| `requests` / `limits` | map \| omitted | `null` | Kubernetes only: sidecar resources. Omit independently; invalid quantities fail config load. |
| `upstream_proxy` | table \| omitted | `null` | Chain mitmproxy egress through an upstream HTTP(S) CONNECT proxy. Requires `mode = "dns+nft"`, or `mode = "forward"` (then `authorization` is required). See below. |

```toml
[egress]
image = "opensandbox/egress:release-1.3.0"
mode = "dns+nft"

[egress.upstream_proxy]
url = "http://proxy.example.com:3128"
# authorization = "Basic <base64>"
# ca_cert_path = "/etc/ssl/private-ca/upstream-proxy-ca.pem"   # Docker only
# ca_secret_name = "corp-proxy-ca"                            # Kubernetes only
```

**`otlp_endpoint` notes:** must be `http(s)://` (OTLP over HTTP/protobuf only; gRPC silently fails); use a fully qualified name or IP — the sidecar allow rule matches the configured host exactly; sidecar exports **delta** temporality (Prometheus/GMP needs `deltatocumulative`).

**`upstream_proxy` notes:**

- Requires `mode = "dns+nft"` (for `networkPolicy` + MITM chaining) or `mode = "forward"` (where all sandboxes tunnel TCP to the upstream proxy; see `forward` notes below).
- Each such create must enable transparent MITM (`credentialProxy.enabled=true` or env `OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT=true`), else `400`; `OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE` in request env is rejected.
- Admin config only: the same env var names in request `env` are rejected. Fast sandboxes reject `networkPolicy` on create/patch while configured (pool mode already rejects it).
- `url`: `http(s)://host[:port]` only; credentials, query, fragment, non-root paths, control/outside-charset characters rejected. Put credentials in `authorization` (injected as literal env var — visible in `docker inspect`/Pod spec; protect the config file).
- CA fields are runtime-specific and validated at load (`ca_cert_path`: absolute path on the Docker daemon host; `ca_secret_name`: Secret key `ca.crt`, mounted read-only into the sidecar only). They **augment** the system trust store and apply to all mitmproxy upstream TLS verification. Missing/invalid CA fails closed — traffic is never chained with reduced verification.
- Config changes affect newly created sandboxes only.
- Data-plane details: [`components/egress/docs/mitmproxy-transparent.md`](../components/egress/docs/mitmproxy-transparent.md#6-chain-through-an-upstream-proxy-corporateforward-egress); operations: [`docs/guides/egress-upstream-proxy.md`](../docs/guides/egress-upstream-proxy.md).

**`forward` notes (OSEP-0030):**

- Every sandbox gets the egress sidecar; all outbound TCP is tunneled byte-for-byte to `upstream_proxy.url` via `CONNECT <original-ip>:<port>` with `Proxy-Authorization`, `OpenSandbox-Sandbox-Id`, `OpenSandbox-Sandbox-Namespace` (Kubernetes, single- and multi-tenant), and `OpenSandbox-Tenant-Name` (Kubernetes multi-tenant only). No local TLS interception, no direct-dial fallback; UDP, ICMP, link-local and IPv6 TCP are dropped.
- Supported runtimes: Docker (`docker.network_mode = "bridge"`, `docker.drop_capabilities` dropping `NET_ADMIN` and `NET_RAW`) and Kubernetes non-pooled (`BatchSandbox` template mode and `AgentSandbox`). Requires `egress.image`, `upstream_proxy.url` and `upstream_proxy.authorization`; gVisor, Kubernetes pool mode (`extensions.poolRef`), Windows profile, pod templates enabling `shareProcessNamespace`/`hostPID`/`hostNetwork`/`privileged`/`NET_ADMIN`/`NET_RAW`, and Fast Sandbox are rejected.
- Pre-workload enforcement: Docker waits for `/healthz` before starting the sandbox container; Kubernetes installs a bootstrap default-deny nftables fence in an `egress-init` initContainer before workload containers start, which the egress sidecar atomically replaces once initialized.
- The sidecar reports ready only while the gateway is reachable, so creation fails if the gateway is not reachable within `readiness_timeout_seconds` (Docker) or `sandbox_create_timeout_seconds` (Kubernetes).
- Creates with `networkPolicy`, `credentialProxy`, or env `OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT` / `_SSL_INSECURE` return `400`, as do all `/sandboxes/{id}/networkpolicy` (`GET`/`PATCH`/`DELETE`) and `/sandboxes/{id}/credential-vault*` operations.
- Guide: [`docs/guides/egress-forward-mode.md`](../docs/guides/egress-forward-mode.md).

**Runtime notes:** Docker — `networkPolicy` requires `docker.network_mode = "bridge"`; raise `readiness_timeout_seconds` if the sidecar starts slowly. Kubernetes — set `requests`/`limits` when namespace `LimitRange` defaults are too large. Sidecar behavior: [`components/egress/README.md`](../components/egress/README.md).

### Administrator scan detection (`[egress.scan_detection]`)

`[egress.scan_detection]` defaults to `mode = "off"`. Supported enabled modes are `detect` and `quarantine` with ordinary `dns+nft` or `forward` sidecars. This configuration requires a matching egress image; enabled deployments use a feature-specific readiness path. See [scan detection and quarantine](../docs/guides/scan-detection.md) for parameters, fixed sampling precedence, workload capability restrictions, supported creation paths, notification semantics, and rollback boundaries. None of these security settings are forwarded from request environment variables. Quarantine is incompatible with workloads requiring NET_RAW or SYS_ADMIN; detect mode adds no workload capability restriction. The internal threshold keys (`sample_rate`, `canary_cidr_hits`, `canary_port_hosts`, `port_fanout`, `ip_fanout`) are deprecated in `1.3.2` (logging a startup warning when set) and scheduled for removal in `1.4.0`.

---

## `[storage]`

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `allowed_host_paths` | list of strings | `[]` | Absolute path prefixes allowed for host bind mounts; **empty rejects all** (secure-by-default). |
| `ossfs_mount_root` | string | `"/mnt/ossfs"` | Host directory under which OSSFS mounts resolve (`<root>/<bucket>/...`). |
| `volume_default_size` | string | `"1Gi"` | Default size for auto-created Kubernetes PVCs without an explicit size. |

Sandbox volume models (`host`, `pvc`, `ossfs`) are documented in the OpenAPI specs and OSEPs.

---

## `[store]`

Configures the persistence backend for **server-managed resources**. Snapshot metadata is the first resource persisted here.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `type` | string | `"sqlite"` | **`sqlite`** for local persistence or **`postgresql`** for shared persistence across multiple server instances. |
| `path` | string | `"~/.opensandbox/opensandbox.db"` | SQLite database path. Ignored when `type = "postgresql"`. |
| `postgresql` | table | defaults below | PostgreSQL connection pool and recovery settings. |

### `[store.postgresql]`

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `dsn` | string \| omitted | `null` | PostgreSQL connection string. Required when `store.type = "postgresql"`; prefer `OPENSANDBOX_STORE_POSTGRESQL_DSN` over plaintext TOML. |
| `auto_migrate` | boolean | `true` | Run the snapshot schema migration when the repository opens. Set `false` in production and run `opensandbox-server migrate-db` from a migration init container or Job with a DDL-capable DSN. |
| `min_pool_size` | integer | `1` | Minimum connections retained per server process. Must not exceed `max_pool_size`. |
| `max_pool_size` | integer | `10` | Maximum connections per server process. Size this together with the PostgreSQL connection limit and replica count. |
| `connect_timeout_seconds` | integer | `5` | Maximum time to establish initial PostgreSQL connections. |
| `pool_timeout_seconds` | float | `5.0` | Maximum time to wait for a pooled connection. |
| `snapshot_recovery_interval_seconds` | float | `15.0` | Interval between unfinished snapshot scans when PostgreSQL is used with Flux. |

**Multi-instance requirements**

- Every OpenSandbox replica must use the same PostgreSQL database and the same Flux/SandboxSched endpoint. The `snapshots` table is shared, and state transitions use conditional updates to prevent two replicas from winning the same transition.
- OpenSandbox's `snapshots` table and SandboxSched's `t_sandbox_snapshot` table are separate catalogs. OpenSandbox generates its own snapshot UUID, sends it as the additive Flux `CreateSandboxSnapshotRequest.snapshot_id`, and stores the SandboxSched/E2B image identifier in `restore_config.image`. For new records SandboxSched uses the OpenSandbox UUID as `t_sandbox_snapshot.snapshot_id` and keeps the E2B value in `image`; legacy image-keyed rows remain supported. Do not point either service at the other service's table.
- With Flux, fresh `Creating` records are not replayed by another replica. Recovery queries SandboxSched `SnapshotService.GetSnapshot` by the OpenSandbox UUID. A published `Ready` result is adopted without another create, an acknowledged `Creating/snapshot_accepted` result remains pending, and a published `Failed` result is copied. Records older than `max(60, 2 * flux_sandbox.timeout_seconds)` seconds whose result is still missing or cannot be queried transition to `Failed` with reason `snapshot_recovery_timeout`. `Deleting` records are retried idempotently.
- SandboxSched atomically claims the caller UUID before starting the runtime operation. Every claim has an immutable attempt token, and artifact writes, heartbeats, and terminal CAS transitions check both UUID and attempt so a stalled creator cannot overwrite a later claim after deletion and reuse. A concurrent or subsequent create carrying the same UUID returns the existing `Creating`, `Ready`, or `Failed` result instead of invoking Template Manager again; reusing that UUID for another source sandbox or namespace is rejected. SandboxSched persists the E2B image before invoking the checkpoint agent, heartbeats live claims, and rolls back the artifact if the terminal result cannot be recorded. Startup schema migration adds the attempt column to existing registries.
- This is still not exactly-once creation across every process-crash window. A crash before Template Manager allocates and returns an image can leave an uncertain backend operation that requires reconciliation. Once the image is allocated, SandboxSched persists it before checkpoint execution and retains it on failure for later cleanup. Separate OpenSandbox API create requests also generate separate UUIDs by design. Deploy the matching OpenSandbox and SandboxSched changes together: an older SandboxSched without the additive request field or `SnapshotService` retains the previous fail-closed timeout behavior.
- SQLite remains the default for backward-compatible local and single-instance deployments. Do not place a SQLite file on a shared network filesystem to emulate a multi-instance database.

**Migrating existing SQLite records**

Stop writes to the old SQLite catalog, then run a dry run and the actual migration before starting all replicas with PostgreSQL:

```bash
opensandbox-server migrate-snapshots --from ~/.opensandbox/opensandbox.db --to postgresql://user:password@postgres.example:5432/opensandbox --dry-run
opensandbox-server migrate-snapshots --from ~/.opensandbox/opensandbox.db --to postgresql://user:password@postgres.example:5432/opensandbox
```

The source is opened read-only. Existing target IDs are skipped, so the migration can be replayed safely; records created after the final copy are not captured.

---

## `[secure_runtime]`

Optional strong isolation runtimes.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `type` | string | `""` | `""` (runc), **`gvisor`**, **`kata`**, **`firecracker`** (Kubernetes-only). |
| `docker_runtime` | string \| omitted | `null` | Docker OCI runtime name (e.g. `runsc`, `kata-runtime`). |
| `k8s_runtime_class` | string \| omitted | `null` | Kubernetes RuntimeClass name (e.g. `gvisor`, `kata-qemu`). |

Validation: empty `type` → both runtime fields must be omitted; `firecracker` → `k8s_runtime_class` required; `gvisor`/`kata` → at least one required.

One server process has one `[secure_runtime]` profile; API requests cannot select a different runtime class. Multiple profiles in one cluster require separately addressed server releases — see [`docs/guides/secure-container.md`](../docs/guides/secure-container.md).

---

## `[renew_intent]`

Auto-renew sandbox expiration on observed access (lifecycle proxy and/or Redis queue). Off by default. Design: [OSEP-0009](../oseps/0009-auto-renew-sandbox-on-ingress-access.md). Redis uses dotted keys under the same table.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | boolean | `false` | Master switch. |
| `min_interval_seconds` | integer | `60` | Per-sandbox renewal cooldown (≥ 1). |
| `redis.enabled` | boolean | `false` | Enable Redis list consumer for gateway renew intents. |
| `redis.dsn` | string \| omitted | `null` | Redis URL. **Required** when `redis.enabled = true`. |
| `redis.queue_key` | string | `"opensandbox:renew:intent"` | Redis list key. |
| `redis.consumer_concurrency` | integer | `8` | Concurrent BRPOP workers (≥ 1). |

Per-sandbox enablement uses `lifecycle.renewalPolicy.extendSeconds` at create time (OSEP-0009). The deprecated `extensions["access.renew.extend.seconds"]` key remains supported throughout 1.x and is removed in 2.0; when both are set, their parsed values must match or creation fails with HTTP 400. See the [Renew-on-Access guide](../docs/guides/renew-on-access.md).

---

## `[automation]`

Umbrella for lifecycle automation of fast sandboxes (kubernetes runtime only). Only sandboxes declaring `lifecycle.idlePolicy` at create time are affected; absent that field everything below is a no-op. Design: [OSEP-0024](../oseps/0024-auto-pause-and-wake-on-access-for-fast-sandbox.md).

### `[automation.idle_pause]` — idle auto-pause / auto-wake

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | boolean | `false` | Master switch: enables the idle sweeper. |
| `sweep_interval_seconds` | integer | `15` | Period between sweeps per replica (≥ 1). |
| `sweep_concurrency` | integer | `16` | Concurrent candidate evaluations across namespaces within a sweep (≥ 1); also bounds the dedicated pause RPC thread pool. |
| `activity_ttl_seconds` | integer | `1800` | TTL of per-sandbox activity keys (≥ 30). Must stay >= the largest accepted `idlePolicy.idleTimeoutSeconds` (30–86400). Keep the ingress `--activity-ttl-seconds` equal. |
| `redis.dsn` | string \| omitted | `null` | Redis for activity keys and pause locks. **Required** when `enabled = true` (the sweeper cannot run without it). Must match the ingress `--activity-redis-dsn`. |
| `redis.lock_ttl_seconds` | integer | `30` | TTL of the per-sandbox pause admission lock (SET NX EX, ≥ 1). |

---

## `[otel]`

Optional OTLP export for Server HTTP/SDK metrics and distributed traces. Off by default (`enabled = false`); when `[otel].enabled = true`, both metrics and traces export to the same OTLP HTTP collector (`endpoint` + `/v1/metrics` and `/v1/traces`). Standard `OTEL_SDK_DISABLED=true` or `OTEL_TRACES_EXPORTER=none` can still disable traces individually.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `enabled` | boolean | `false` | Master switch for OTLP metrics and traces export. |
| `endpoint` | string \| omitted | `null` | Shared OTLP HTTP collector endpoint (e.g. `http://otel-collector:4318`; `/v1/metrics` and `/v1/traces` are appended automatically, and a `/v1/metrics` URL also derives `/v1/traces`). When omitted, uses `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` / `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. |
| `service_name` | string | `"opensandbox-server"` | `service.name` resource attribute for exported metrics and traces (`OTEL_SERVICE_NAME` takes precedence for traces when set). |
| `export_interval_millis` | integer | `60000` | Periodic metrics export interval (≥ 1000). |

| Metric | Type | Attributes | Description |
|--------|------|------------|-------------|
| `server.http.request.duration` | Histogram (`ms`) | `http_method`, `http_route`, `http_status_code` | HTTP latency. Matched route template; unmatched/auth-failed requests use `http_route=unknown`; extension methods use `http_method=OTHER`. Never includes IDs, keys, bodies, or other unbounded data. |
| `opensandbox.sandbox.create.duration` | Histogram (`ms`) | `sdk.language`, `sdk.version`, `success` | SDK-reported create latency until ready/failure. |

Distributed tracing uses **W3C Trace Context** (`traceparent` / `tracestate`) only, with OpenTelemetry's default `ParentBased(AlwaysOn)` sampler:

- Incoming HTTP requests inherit `traceparent`/`tracestate` when supplied by the caller, or start a new root SERVER span otherwise (`/health` and `/version` are skipped). `X-Request-ID` stays independent and is attached as the `opensandbox.request_id` span attribute.
- High-frequency single-resource status polling endpoints (`GET /sandboxes/{sandbox_id}`, `GET /v1/sandboxes/{sandbox_id}`, `GET /snapshots/{snapshot_id}`, `GET /v1/snapshots/{snapshot_id}`) use conditional sampling: fast 2xx polls without an explicit sampled `traceparent` emit no spans (and propagate an unsampled parent context downstream), while slow (`>= 500ms`), non-2xx, failing, or caller-sampled polls still export spans.
- Outgoing FastPath gRPC calls (both sync and `grpc.aio` async channels) record CLIENT spans (`rpc.system`, `rpc.service`, `rpc.method`, `rpc.grpc.status_code`, and `fast_sandbox.*` identity attributes) and inject lowercase `traceparent`/`tracestate` into gRPC metadata. Even when trace export is disabled, incoming `traceparent`/`tracestate` headers are transparently forwarded to FastPath.
- Background FastPath callers (`idle_pause.pause` and `renew_intent.renew`) start fresh root spans and propagate `traceparent` into FastPath.
- Sampling and opt-out: existing deployments with `[otel].enabled = true` export traces alongside metrics at 100% sampling by default. Control ratio sampling with `OTEL_TRACES_SAMPLER=parentbased_traceidratio` and `OTEL_TRACES_SAMPLER_ARG=0.1`, or export metrics only with `OTEL_TRACES_EXPORTER=none`.

---

## `[execd]`

Server-side configuration for the in-sandbox `execd` daemon.

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `auth_signing_key_file` | string \| null | `null` | Path to a JSON key ring file (typically mounted read-only from a Kubernetes Secret via `server.execdAuth.existingSecret`) containing versioned HMAC-SHA256 master keys. Supported only when `runtime.type = "kubernetes"`. When set, the server injects a one-way verifier (`sha256:<kid>:<nonce>:<verifier>`) into `EXECD_ACCESS_TOKEN` on workload creation, rejects create requests that explicitly set `env["EXECD_ACCESS_TOKEN"]` with `400 INVALID_PARAMETER`, and derives the raw `X-EXECD-ACCESS-TOKEN` header on `GetEndpoint(44772)`. Incompatible with `use_server_proxy=true` on port `44772` and with the Windows sandbox profile. |

Key ring JSON format:

```json
{
  "active": "v1",
  "keys": {
    "v1": "<base64-encoded-key-at-least-32-bytes>"
  }
}
```

- Key IDs (`active` and keys in `keys`) must match `^[0-9a-zA-Z_-]{1,16}$`, and `active` must exist in `keys`.
- Each key must decode from standard Base64 to at least 32 bytes (e.g. `openssl rand -base64 32`).
- **Hot reload & rotation**: the server detects file `mtime`/`inode` updates automatically (retaining the previous valid key ring if a reload fails). To rotate without breaking running sandboxes, add the new key ID and switch `active` while **retaining old key IDs in `keys` until every sandbox minted under them has terminated**.
- **Rollout order**: upgrade `runtime.execd_image` to a release that verifies `sha256:<kid>:<nonce>:<verifier>` and replace existing prewarmed pool pods **before** enabling `[execd].auth_signing_key_file`. Older `execd` releases compare `X-EXECD-ACCESS-TOKEN` literally against the environment variable and will reject derived tokens with `401`.

---

## `[tenants]`

Optional multi-tenant mode (`runtime.type = "kubernetes"` only; incompatible with `server.api_key`).

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `provider` | `"file"` \| `"http"` \| `"configmap"` | `"file"` | Tenant resolution backend: local `tenants.toml` (`file`), remote HTTP lookup (`http`), or labeled Kubernetes ConfigMaps holding API key digests (`configmap`). |
| `endpoint` | string \| omitted | `null` | `http(s)://` lookup endpoint URL; **required** when `provider = "http"`. |
| `max_stale_seconds` | float | `300.0` | Max seconds to serve stale tenant entries when the HTTP endpoint or Kubernetes watch is unreachable (`>= 0` for `http`, `>= 2` for `configmap`). |
| `timeout_seconds` | float | `5.0` | HTTP tenant lookup timeout in seconds (`> 0`). |
| `auth_header` / `auth_token` | string \| omitted | `null` | Optional provider-level authentication header name and token sent on `http` tenant lookups; both must be set together when used. |

---

## Environment variables (outside TOML)

| Variable | Where used | Description |
|----------|------------|-------------|
| `SANDBOX_CONFIG_PATH` | `config.py`, CLI | Path to the TOML file. Overrides the default `~/.sandbox.toml` when set. |
| `OPENSANDBOX_SERVER_API_KEY` | `config.py` | Overrides the API key from the TOML file. |
| `OPENSANDBOX_STORE_POSTGRESQL_DSN` | `config.py` | PostgreSQL DSN injected before model validation. Required for PostgreSQL when `store.postgresql.dsn` is absent. |
| `OPENSANDBOX_STORE_POSTGRESQL_AUTO_MIGRATE` | `config.py` | Overrides `store.postgresql.auto_migrate`. Accepts `true/false`, `1/0`, `yes/no`, `on/off`. Set `false` in production when a migration init container owns DDL. |
| `DOCKER_HOST` | Docker service | Standard Docker daemon address (e.g. `unix:///var/run/docker.sock`). |
| `PENDING_FAILURE_TTL` | Docker service | Seconds to retain **failed Pending** sandboxes before cleanup; default **`3600`**. |

---

## Cross-field validation rules

Enforced when `AppConfig` is parsed (`AppConfig.validate_runtime_blocks` in `config.py`):

1. **`runtime.type = "docker"`**  
   - Must **not** include `[kubernetes]` or `[agent_sandbox]`.  
   - If `[ingress]` is present, **`ingress.mode` must be `"direct"`**.  
   - **`secure_runtime.type = "firecracker"`** is not allowed.

2. **`runtime.type = "kubernetes"`**  
   - `[kubernetes]` is created with defaults if missing.  
   - `[agent_sandbox]` is **only** allowed when **`kubernetes.workload_provider`** (case-insensitive) is **`agent-sandbox`**.

3. **`runtime.type = "flux"`**
   - `[flux_sandbox]` is required; `[agent_sandbox]` is not allowed.
   - `store.type = "postgresql"` enables shared metadata and the Flux periodic recovery service.

4. **`ingress.mode = "gateway"`**
   - `[ingress.gateway]` is **required**; address and `route.mode` must satisfy the validators (wildcard domain for `wildcard` route mode, no URL scheme in `address`, etc.).

5. **`secure_runtime`**
   - See [Secure runtime](#secure_runtime) above.

---

## Source of truth

If this document and the running server disagree, prefer:

1. **`opensandbox_server/config.py`** — authoritative Pydantic schema and defaults.
2. **Example TOML files** in `server/` — reviewed snapshots.
3. **Release notes** — experimental flags and breaking changes.

For API request fields (`networkPolicy`, volumes, etc.), see the OpenAPI specs under [`specs/`](../specs/) and the [Server README](README.md).
