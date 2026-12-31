---
title: Fast Sandbox Scheduling
description: How Fast Sandbox achieves sub-second microVM creation using pre-warmed Fastlet pools, in-memory placement, and CRD-first admission.
---

# Scheduling

Fast Sandbox schedules microVMs into **`SandboxPool`s** of pre-warmed **Fastlet** pods. Each pool defines a Firecracker runtime profile and resource policy; each Fastlet hosts multiple microVMs inside pre-provisioned network slots. Provisioning a sandbox becomes an in-memory slot claim against running capacity rather than a cold Kubernetes Pod scheduling round-trip.

![The create hot path](../../public/images/fast-sandbox-create-path.svg)

## `SandboxPool` Architecture

A `SandboxPool` governs capacity, density, and infrastructure revisions:

- **Fleet sizing (`capacity` & `maxSandboxesPerPod`)**: Controls warm Fastlet buffering, maximum pool scale, and microVM density per Fastlet pod.
- **Resource policy (`sandboxResources`)**: Supports fixed-shape `LegacySlot` allocation or heterogeneous, overcommit-capable `ResourceAware` scheduling (see [Resource-Aware Scheduling](/guides/resource-aware-scheduling)).
- **Pod placement & warm caches (`fastletTemplate` & `warmImages`)**: Uses standard Kubernetes node selectors, taints/tolerations, and topology spreads to place Fastlets onto KVM-ready nodes, while pre-pulling pinned template artifacts so admission never blocks on cold downloads.
- **Pod-local infrastructure (`infraComponents`)**: Binds shared services (such as the multi-subject egress handler) as immutable revisions — configuration rollouts replace idle/new Fastlets while running sandboxes finish on their admitted revision.

## FastPath Placement and Safe Admission

When a create request arrives, FastPath ranks candidate Fastlets in memory — prioritizing **warm artifact cache affinity**, then **normalized load**, with a **deterministic tiebreaker** — and admits the microVM atomically:

1. **Durable CRD intent first**: The `Sandbox` CR (intent, TTL, pool reference, and initial network policy) is persisted before the microVM boots, ensuring reconciliation can complete or clean up any interrupted admission without leaking orphan VMs.
2. **Pre-wired network slot**: The microVM attaches to an already-created network namespace and veth slot whose egress subject starts in a fail-closed `denying` state until policy installation acknowledges readiness (see [Networking](/architecture/fast-sandbox/networking)).

## Lifecycle Transitions

Once admitted, the `Sandbox` CR drives state transitions declaratively:

- **Active vs. Paused (`state`)**: `Running` holds a live microVM slot; `Paused` checkpoints memory, VM state, and rootfs to the artifact store and **releases the Fastlet slot completely**. Resuming admits the checkpoint onto any eligible Fastlet in the pool.
- **Expiration & Fault Handling**: `expireTime` enforces absolute TTL deletion, while `failurePolicy` and `recoveryTimeoutSeconds` govern whether sandboxes on a lost Fastlet await manual intervention or reset automatically (see [High Availability](/architecture/fast-sandbox/ha)).
