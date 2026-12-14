---
title: Architecture
description: High-level architecture of OpenSandbox — client surfaces, protocol contracts, lifecycle control plane, runtime backends, and in-sandbox data plane.
---

# OpenSandbox Architecture

OpenSandbox is a general-purpose sandbox platform for AI applications. It combines multi-language client SDKs, OpenAPI protocol contracts, a unified lifecycle control plane, pluggable container and microVM runtime backends, and in-sandbox data-plane components for command execution, files, code interpreters, interactive terminals, and outbound network security.

## System Overview

![OpenSandbox Architecture](../public/images/architecture-overview.svg)

OpenSandbox separates traffic into three distinct planes so control-plane orchestration never bottlenecks interactive execution:

- **Lifecycle management (orange)**: Applications, agents, and operators call the lifecycle server to create, inspect, renew, pause, resume, snapshot, or delete sandboxes and templates. The server authenticates requests, persists catalog metadata, and delegates workload provisioning to a runtime backend.
- **Execution and service access (blue)**: Once a sandbox endpoint is resolved, SDKs and clients connect directly to the sandbox data plane (via mapped host ports on Docker or the Ingress Gateway on Kubernetes) for commands, files, PTY terminals, Jupyter kernels, and custom application ports.
- **Outbound controls (green)**: Outbound traffic from sandboxes to external APIs and networks passes through an isolated egress data plane (a per-sandbox sidecar for containers, or a shared per-Fastlet process for Fast Sandbox microVMs) enforcing DNS/nftables policies and optional Credential Vault secret injection.

## Six Architectural Surfaces

1. **Client surface** — Language SDKs (Python, JavaScript/TypeScript, Kotlin/Java, Go, C#), Code Interpreter SDKs, the `osb` CLI, the MCP server, and the Developer Console.
2. **Protocol surface** — OpenAPI specifications under [`specs/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/specs) defining the public contracts for lifecycle management, diagnostics, in-sandbox `execd` execution, and egress policy/vault operations.
3. **Lifecycle control plane** — The FastAPI server that owns authentication, multi-tenant scoping, endpoint formatting, and snapshot/template metadata persistence while staying decoupled from runtime internals.
4. **Runtime backends** — **Docker** for single-host development and testing; **Kubernetes** for cluster-scale container sandboxes (`BatchSandbox` with pre-warmed `Pool`s, or `agent-sandbox`) alongside **Fast Sandbox** for template-backed Firecracker microVMs.
5. **Sandbox data plane** — The user's workload running alongside `execd` inside the container or microVM, providing streaming command execution, filesystem APIs, isolated sessions, PTYs, and optional Jupyter code execution.
6. **Network and security plane** — Inbound routing and signed route tokens at the Ingress Gateway, outbound FQDN/CIDR/port filtering and zero-secret Credential Vault injection at Egress, and strong runtime isolation (gVisor, Kata, Firecracker).

| Layer | Components | Architecture Docs |
|---|---|---|
| **Control Plane** | Lifecycle Server, Kubernetes Controller (`BatchSandbox`, `Pool`, `SandboxSnapshot`) | [Server](/architecture/control-plane/server), [Kubernetes Controller](/architecture/control-plane/operator) |
| **Data Plane** | In-sandbox `execd` daemon, node-level durable log/audit collector | [Execd](/architecture/data-plane/execd), [Node Agent](/architecture/data-plane/node-agent) |
| **Network** | Kubernetes Ingress Gateway, Egress policy & TLS proxy, Docker single-host routing, idle auto-pause | [Ingress](/architecture/network/ingress), [Egress](/architecture/network/egress), [Kernel Drop Telemetry](/architecture/network/egress-drop-telemetry), [Single-Host Network](/architecture/network/single-host-network), [Auto-Pause & Wake-on-Access](/architecture/network/auto-pause-wake-on-access) |
| **Fast Sandbox** | Template-backed Firecracker microVMs on pre-warmed Fastlet pools | [Fast Sandbox Overview](/architecture/fast-sandbox/) |

## Runtime Composition Model

OpenSandbox exposes a single lifecycle API across every runtime backend:

- **Docker (`runtime.type = "docker"`)**: Provisions local containers directly via the Docker Engine API, stages `execd` at startup, multiplexes sandbox ports through a single host-mapped `execd` reverse-proxy port in bridge/user-mode networking, attaches a network-namespace-sharing egress container when `networkPolicy` is requested, and commits local OCI images for snapshots.
- **Kubernetes Containers (`runtime.type = "kubernetes"`, `image` / `snapshotId`)**: Delegates pod lifecycle to a Kubernetes workload provider — `batchsandbox` (default, backed by OpenSandbox's controller, `Pool` pre-warming, and registry-backed snapshots) or `agent-sandbox`. Egress runs as a pod sidecar holding `NET_ADMIN`, while inbound client traffic routes through the Ingress Gateway.
- **Fast Sandbox MicroVMs (`runtime.type = "kubernetes"`, `templateId` / `fsb-*`)**: `CompositeSandboxService` transparently dispatches template-based requests and `fsb-`-prefixed sandbox IDs to `FastSandboxService`, which communicates over FastPath gRPC to place Firecracker microVMs inside pre-warmed Fastlet pods without per-sandbox Kubernetes scheduling overhead.

## Core Interaction Flows

### 1. Provisioning and Lifecycle

1. A client submits `POST /v1/sandboxes` with an `image`, `snapshotId`, or `templateId`, plus resource limits, TTL, volumes, or `networkPolicy`.
2. The lifecycle server validates policy guardrails and creates the backing Docker container, Kubernetes CR, or FastPath microVM placement.
3. Creation is asynchronous: the API returns `Pending` immediately, and SDK readiness helpers (or status polling) wait until the runtime reaches `Running` and `execd` passes health checks.
4. Every sandbox carries an absolute `expiresAt` deadline; callers can explicitly renew expiration, opt into [Renew-on-Access](/guides/renew-on-access), or use [Pause & Resume](/guides/pause-resume) / [Snapshots](/guides/rootfs-only-snapshots) to release compute while preserving state.

### 2. Endpoint Resolution and Data-Plane Execution

1. Clients call `GET /v1/sandboxes/{sandboxId}/endpoints/{port}` for `execd` (`44772`), egress (`18080`), or any application port.
2. The server returns a ready-to-call endpoint (plus any required `OpenSandbox-Ingress-To`, `X-EXECD-ACCESS-TOKEN`, or [Secure Access](/guides/secure-access) credentials).
3. Subsequent command streams (SSE), interactive terminals (WebSocket), file transfers, and application traffic flow directly between the client and the data plane, bypassing the lifecycle server.

### 3. Outbound Policy and Credential Injection

1. When a sandbox is created with `networkPolicy` (or global [Egress Forward Mode](/guides/egress-forward-mode)), all outbound packets traverse the egress enforcement layer before leaving the sandbox network boundary.
2. DNS queries and Layer-3/4 packets are filtered against platform security floors (`deny.always`, `allow.always`, port caps) and per-sandbox rules.
3. When [Credential Vault](/guides/credential-vault) is enabled, egress terminates outbound TLS for bound hosts and injects authentication headers on the fly so raw API keys never enter the sandbox environment.

## Core Design Principles

- **Contract-first (`specs/`)**: Public behavior is defined in OpenAPI specs first. SDKs pair generated protocol clients with ergonomic handwritten adapters for streaming, retries, and lifecycle helpers.
- **Control plane vs. data plane separation**: The lifecycle server orchestrates resources and enforces tenancy; high-bandwidth, low-latency operations (`execd`, `ingress`, `egress`) run directly on the data path.
- **Runtime-neutral API, runtime-native execution**: Concepts like `resourceLimits`, `volumes`, `networkPolicy`, `pause`/`resume`, and `snapshots` keep a uniform API contract while mapping cleanly onto Docker containers, Kubernetes CRDs, or Firecracker microVMs.
- **Runtime resources as source of truth**: Live sandbox state lives in Docker containers or Kubernetes CRDs rather than a shadow database table; the server's relational store (`SQLite` or `PostgreSQL`) persists only server-owned catalog records (snapshots and templates).
- **Fail-closed security defaults**: Missing API keys in non-interactive deployments, disallowed host bind mounts, uninitialized egress rules, and unverified tenant namespaces fail fast rather than degrading into open access.
