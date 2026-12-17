---
title: Pause, Resume, and Snapshots
description: How Fast Sandbox checkpoints microVM state to content-addressed storage, migrates across Fastlets on resume, and supports both full and rootfs-only snapshots.
---

# Pause, Resume, and Snapshots

Fast Sandbox stores runtime checkpoints and user snapshots in the same content-addressed artifact store used for [Templates](/architecture/fast-sandbox/templates). Pausing a microVM persists its state and **completely releases its Fastlet compute slot**; resuming restores that checkpoint onto any available Fastlet in the pool. Public snapshots use the same capture engine to publish reusable starting points for new sandboxes.

All three lifecycle operations (`pause`, `resume`, and `snapshots`) return **`202 Accepted`** and converge asynchronously by writing intent to FastPath and observing `sandbox.fast.io` CR status.

## Checkpoint Composition (`full` vs. `rootfsOnly`)

| Mode | Captured Artifacts | Key Properties |
|---|---|---|
| **Full Checkpoint** *(used by `pause` and default `full` snapshots)* | Writable `rootfs` + Firecracker `vmstate` (vCPU/device registers) + guest `memory` dump + `SHA256SUMS` | Preserves live processes and in-memory state; resumes in sub-second/seconds on nodes with matching CPU identity (`fast-sandbox.io/cpu-identity`). |
| **Rootfs-Only Snapshot** *(`mode: "rootfsOnly"`)* | Writable `rootfs` + VM manifest/policy metadata (omits guest RAM and `vmstate`) | Cold-boots cleanly from disk; smaller artifact footprint, portable across same-architecture CPU generations, and supports CPU/memory resizing on `ResourceAware` pools ([Rootfs-Only Snapshots](/guides/rootfs-only-snapshots)). |

On `rootfsOnly` capture, Fastlet pre-flushes dirty upper pages online while the microVM continues serving traffic, then performs a brief `FIFREEZE` + XFS `FICLONE` reflink inside a millisecond pause window before publishing asynchronously.

## Pause, Resume, and Portable Restore

1. **Pause**: FastPath flips desired state to `Paused`, captures and publishes the digest-verified artifact set, records the checkpoint reference on the `Sandbox` CR, and tears down the microVM to free Fastlet capacity. Inbound routes return `503` (or trigger [Wake-on-Access](/architecture/network/auto-pause-wake-on-access) when configured).
2. **Resume**: FastPath schedules the recorded checkpoint onto an eligible Fastlet (not tied to the original node), restores the microVM, and advances the route generation.
3. **Public Snapshots**: `POST /v1/sandboxes/{id}/snapshots` creates a deterministic `SandboxSnapshot` CR and catalog entry; once `READY`, `POST /v1/sandboxes` with `snapshotId` boots brand-new sandboxes (with new IDs) from that immutable artifact while leaving the source sandbox independent.

## Why Copy-on-Write Keeps Restore Fast and Safe

- **Immutable digests**: Every checkpoint and snapshot is addressed by cryptographic manifest digest rather than mutable tags.
- **Node-local XFS reflinks**: Restored sandboxes clone cached rootfs blocks via instant copy-on-write reflinks inside each node's private state root — zero byte copying upfront and zero cross-node filesystem coupling.
- **Peer-to-peer block fan-out**: [DART](/architecture/fast-sandbox/storage) transfers 4 MiB blocks across node caches so cross-node resumes and multi-sandbox snapshot bursts rarely hit object/OCI origin storage more than once per block.

## Comparison with `BatchSandbox` Pause/Resume

Fast Sandbox checkpoints (`sandbox.fast.io`) and Kubernetes container snapshots (`sandbox.opensandbox.io` on `BatchSandbox`) share the exact same public OpenSandbox API (`202 Accepted` lifecycle endpoints) while operating independent data planes: Fast Sandbox captures Firecracker microVM memory/device/rootfs artifacts, whereas `BatchSandbox` commits container rootfs (and optional [QEMU VMState](/guides/qemu-vmstate-snapshots)) images to an OCI registry.
