---
title: Fast Sandbox
description: High-level architecture of OpenSandbox's Fast Sandbox integration — template-backed Firecracker microVMs scheduled into pre-warmed Fastlet pools via FastPath.
---

# Fast Sandbox Integration

Fast Sandbox integrates OpenSandbox with the [fast-sandbox](https://github.com/opensandbox-group/fast-sandbox) microVM platform. Under `runtime.type = "kubernetes"`, it provisions template-backed **Firecracker microVMs** inside pre-warmed **Fastlet** pods — removing per-sandbox Kubernetes pod scheduling, watch propagation, and kubelet startup from the creation critical path while keeping the public OpenSandbox API and SDKs unchanged.

![Fast Sandbox architecture](../../public/images/fast-sandbox-architecture.svg)

👉 <a href="/architecture/fast-sandbox/architecture.html" target="_blank" rel="noopener">Interactive architecture diagram</a> — explore sandbox placement, template artifact delivery, checkpoints, and network topology.

## Architectural Boundaries

- **Unified lifecycle dispatch**: `CompositeSandboxService` routes creation requests carrying `templateId` (and operations on `fsb-`-prefixed sandbox IDs) to `FastSandboxService`, while container `image` and `snapshotId` workloads continue using Kubernetes container providers (`BatchSandbox` or `agent-sandbox`).
- **FastPath gRPC mutations, CRD durability**: `opensandbox-server` and `ingress-gateway` issue live mutations and endpoint resolutions over FastPath v2 gRPC, while durable sandbox intent, placement, and observations live in Kubernetes `sandbox.fast.io` CRDs read via informer watches.
- **Namespace multi-tenancy**: Authenticated tenants map directly to Kubernetes namespaces so templates, sandboxes, and snapshots remain isolated by namespace.

## Core Components

| Component | Role | Architectural Principle |
|---|---|---|
| **FastPath (gRPC)** | Handles create, pause/resume, snapshot, policy, and endpoint-resolution mutations | Sub-second placement from in-memory pool state; stateless and restartable because durable state lives in CRDs |
| **Reconcilers & Janitor** | Reconcile templates, pools, sandboxes, and snapshots; sweep orphaned artifacts | Converge by observing CRDs without distributed leader-election bottlenecks |
| **Fastlet Pods** | Pre-warmed host pods running multiple Firecracker microVMs in pre-provisioned network slots | High density with hardware VM isolation and zero cold-start network setup |
| **Runtime Agent (Node)** | Node DaemonSet driving Firecracker VMs over a local Unix socket and verifying host readiness | Autonomous node self-validation (`/dev/kvm`, XFS reflink, disk/RAM headroom) before receiving workloads |
| **DART (Node P2P)** | Peer-to-peer 4 MiB block delivery daemon across node-local XFS caches | Fetches each artifact block from object/OCI storage roughly once per cluster |
| **Shared Egress (per Fastlet)** | Multi-subject DNS, `nftables`, and Credential Vault proxy for all microVMs on a Fastlet | Fail-closed per-sandbox outbound control without per-VM container sidecars |
| **Template Builder** | Compiles standard OCI images into immutable microVM golden images (`execd` + guest init baked in) | Shifts image extraction and runtime wiring from create time to build time |

## Design Subsystems

| Topic | Focus |
|---|---|
| [Templates](/architecture/fast-sandbox/templates) | Two-layer catalog (`SQLite`/`PostgreSQL` + `SandboxTemplate` CR) and immutable golden-image builds |
| [Scheduling](/architecture/fast-sandbox/scheduling) | `SandboxPool` capacity, `LegacySlot` vs. `ResourceAware` admission, and lifecycle convergence |
| [Networking](/architecture/fast-sandbox/networking) | Signed `f1.` inbound route scopes and multi-subject outbound egress + Credential Vault |
| [Pause, Resume, and Snapshots](/architecture/fast-sandbox/checkpoints) | Full memory+VMstate checkpoints vs. portable `rootfsOnly` snapshots |
| [High Availability](/architecture/fast-sandbox/ha) | Single-control-plane trade-off, CRD-first durability, and crash recovery |
| [Storage](/architecture/fast-sandbox/storage) | Content-addressed S3/OCI artifacts, private XFS reflink caches, DART peer delivery, and shared-filesystem `virtio-blk` volumes |
| [Firecracker](/architecture/fast-sandbox/firecracker) | MicroVM pod topology, host readiness checks, and per-VM network isolation |
