---
title: Fast Sandbox High Availability
description: Fault-tolerance design of Fast Sandbox — CRD-first durability, restartable single-instance FastPath, and converge-by-observation recovery.
---

# High Availability

Fast Sandbox separates **control-plane availability** from **data-plane availability** around a single invariant: **every sandbox's intent, placement, policy revision, and checkpoint status live in Kubernetes CRDs**, never exclusively in a controller's memory.

## Why FastPath Runs Single-Active

The Fast Sandbox Helm chart currently requires a single controller replica. FastPath and the reconcilers run together without leader election, keeping distributed consensus off the placement hot path.

- Keeping Fastlet slot occupancy and cache-affinity rankings in memory is what enables constant-time sub-second admission without per-sandbox distributed locking.
- Because no durable truth lives solely in that memory, a FastPath restart causes only a brief pause in new mutations — **running microVMs keep executing and Ingress-to-Fastlet traffic continues uninterrupted** while the new process rebuilds state from `sandbox.fast.io` CRDs.

The [OpenSandbox roadmap](https://github.com/opensandbox-group/OpenSandbox/blob/main/ROADMAP.md#scheduling-and-control-plane) tracks planned support for multiple FastPath instances.

## Converge-by-Observation Recovery

Across every layer, recovery relies on idempotent intent and state observation rather than fragile multi-step transactions:

- **Snapshots**: Deterministic CR naming and conditional database updates allow server replicas to resume unfinished snapshot tracking seamlessly after a crash.
- **Shared Egress**: If a Fastlet's egress container restarts, it clears kernel tables, publishes a fresh incarnation ID, and receives an automatic replay of all active bindings and fenced vault bundles from the Fastlet — holding subjects fail-closed until enforcement is reinstalled.
- **Orphan GC (Janitor)**: While reconcilers drive unfinished forward work to completion, a periodic janitor sweeps orphaned artifacts and stale resources left behind by aborted or timed-out operations.

## Failure Modes at a Glance

| Failure | Impact on Running Workloads | Recovery Path |
|---|---|---|
| **FastPath / controller restart** | None — running microVMs and existing network routes continue serving | New instance watches `sandbox.fast.io` CRDs and resumes mutations |
| **Lifecycle Server restart** | None — live microVM state lives in CRDs, catalog lives in SQLite/PostgreSQL | In-flight operations re-converge from CR status |
| **Fastlet Pod or node loss** | MicroVMs hosted on that Fastlet go offline | Handled per sandbox by `failurePolicy` after `recoveryTimeoutSeconds`; paused checkpoints resume cleanly on surviving nodes |
| **Artifact store (S3 / OCI) outage** | Running microVMs and fully cached templates keep working; uncached pulls wait/fail | [DART](/architecture/fast-sandbox/storage) serves peer-cached blocks and reconnects when origin recovers |
