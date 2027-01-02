---
title: Server
description: Architecture and design principles of the OpenSandbox lifecycle control plane — layered runtime abstraction, asynchronous lifecycle, and scoped persistence.
---

# Lifecycle Server

The lifecycle server is the control plane of an OpenSandbox deployment: a single authenticated HTTP API used by every SDK, CLI, and MCP client regardless of the underlying runtime. It owns request validation, authentication, tenant scoping, endpoint resolution, and catalog persistence, while delegating sandbox execution to pluggable runtime backends.

![Sandbox lifecycle states](../../public/images/server-lifecycle.svg)

## Layered Architecture

![Server internal architecture](../../public/images/server-architecture.svg)

The server is structured around clean internal boundaries so runtimes, identity providers, and storage backends can evolve independently:

- **API & Middleware** — Authenticates callers, attaches request IDs and OpenTelemetry spans, and validates OpenAPI request/response schemas.
- **Tenants** — Resolves multi-tenant API keys into isolated Kubernetes namespaces through pluggable local or remote identity providers.
- **Services** — Implements the unified `SandboxService` contract across Docker, Kubernetes container providers (`BatchSandbox` and `agent-sandbox`), and Fast Sandbox microVMs.
- **Repositories** — Persists server-owned catalog records (snapshot metadata and Fast Sandbox templates) in SQLite or PostgreSQL.
- **Integrations** — Runs background control loops such as [Renew-on-Access](/guides/renew-on-access) consumers and [Auto-Pause](/guides/auto-pause-wake) idle sweepers.

Two invariants keep the control plane simple and resilient:

1. **API routes never call runtimes directly.** Every operation goes through `SandboxService`, preventing Docker, Kubernetes, or FastPath specifics from leaking into public contracts.
2. **Live sandboxes are not database rows.** Containers and Kubernetes CRDs are the authoritative source of truth for sandbox state. The server database stores only catalog metadata that has no single live workload behind it (snapshots and templates).

## Key Design Decisions

### One contract over pluggable runtimes

Under `runtime.type = "docker"`, requests route to `DockerSandboxService`. Under `runtime.type = "kubernetes"`, `CompositeSandboxService` composes container workloads with [Fast Sandbox](/architecture/fast-sandbox/) microVMs in the same cluster: creation requests carrying `templateId` (and subsequent operations on `fsb-` IDs) dispatch to `FastSandboxService`, while `image` and `snapshotId` workloads dispatch to the Kubernetes container provider. Clients use identical SDK methods across all backends.

### Asynchronous lifecycle with absolute expiration

Sandbox creation returns `Pending` without holding HTTP connections open across slow image pulls or pod scheduling; clients await readiness via status polling or SDK helpers. Lifetimes are governed by an **absolute `expiresAt` timestamp** computed from creation (or explicit renewal), rather than a process-local idle timer, ensuring lifetimes remain deterministic and auditable across server restarts and pause/resume cycles.

A sandbox progresses from `Pending` to `Running`, optionally cycles through `Pausing` → `Paused` → `Resuming`, transitions through `Stopping` on deletion, and finishes in `Terminated` (clean exit) or `Failed` (non-zero exit or provisioning error). `resume()` restores a `Paused` sandbox and also supports an explicit retry after a recoverable Kubernetes BatchSandbox resume failure. Exited workloads still require replacement sandboxes.

### Endpoint resolution as a first-class API

Clients never hardcode network topology. `GET /v1/sandboxes/{id}/endpoints/{port}` returns a routable URL and required headers tailored to the deployment: a mapped host port on Docker, or a header-, URI-, or wildcard-routed Ingress Gateway endpoint (optionally signed via [Secure Access](/guides/secure-access)) on Kubernetes.

### Fail-fast security and namespace multi-tenancy

Rather than degrading silently on misconfiguration, the server refuses to boot if authentication is omitted in non-interactive environments without explicit acknowledgement, if runtime settings conflict, or if configured tenant namespaces are unreachable. When [Multi-Tenancy](/guides/multi-tenancy) is enabled on Kubernetes, each tenant's API key maps strictly to its own Kubernetes namespace so sandbox creation, lookup, and mutation are isolated at the cluster API boundary. Pool management and sandbox pool references use that same tenant namespace.

### Scoped persistence and single-active topology

By default, the server runs as a **single-active replica** backed by SQLite (or PostgreSQL on Kubernetes). Switching `[store]` to PostgreSQL makes snapshot and template metadata durable across pod replacements and enables two server replicas to coordinate Kubernetes public snapshot creation via deterministic CR names and compare-and-swap database transitions, without requiring distributed leases or leader election. General multi-replica load-balanced lifecycle HA remains outside the current single-active design.

## Related

- [Kubernetes Controller](/architecture/control-plane/operator) — How `BatchSandbox`, `Pool`, and `SandboxSnapshot` CRDs execute on Kubernetes
- [Fast Sandbox](/architecture/fast-sandbox/) — Template-backed Firecracker microVM integration
- [Configuration](/getting-started/configuration) — Server TOML sections and environment variables
- [Kubernetes Deployment](/deployment/) — Deploying the server and PostgreSQL persistence with Helm
