---
title: Fast Sandbox Storage
description: Storage architecture of Fast Sandbox — immutable S3/OCI artifacts, node-private XFS reflink caches, and DART peer-to-peer block delivery.
---

# Storage

Fast Sandbox unifies runtime storage around a single abstraction: **every bootable template, pause checkpoint, and user snapshot is an immutable, content-addressed artifact** stored in S3-compatible object storage (native format) or an OCI registry ([OverlayBD format](/guides/oci-templates)).

![Artifact storage and delivery](../../public/images/fast-sandbox-artifacts.svg)

## Three-Tier Storage Hierarchy

1. **Origin Store (S3 / OCI Registry)**: Holds durable golden images, `full` memory+VMstate checkpoints, and `rootfsOnly` snapshots referenced strictly by manifest digest (`SHA256SUMS` / OCI digest). Deleting a Kubernetes snapshot or template record never implicitly deletes underlying store objects — retention and garbage collection remain explicit operator policy.
2. **Peer-to-Peer Block Fan-Out ([DART](https://github.com/data-accelerator/dart))**: Each node runs a DART daemon discovered through a headless Kubernetes Service. Fixed-size (4 MiB) block reads resolve in `local cache → cluster peer → origin` order so a popular template or resumed checkpoint is fetched from S3/OCI roughly once across the entire cluster.
3. **Node-Private XFS State Root**: Each worker node maintains an isolated local cache (`runtime.stateRoot`, never a shared network filesystem like NFS) so storage hiccups on one node cannot cascade across failure domains. Per-sandbox writable root filesystems are provisioned instantaneously as **XFS copy-on-write reflinks** (`FICLONE`) of cached base artifacts.

## What Does Not Touch the Artifact Store

- **Outbound secrets**: [Credential Vault](/architecture/fast-sandbox/networking#credential-delivery) material stays in egress memory (or fenced memory-backed pod volumes) and never lands in object/OCI storage unsealed.
- **Ephemeral scratch writes**: Files written inside a running microVM live only on that node's CoW reflink slice unless captured by an explicit `pause` or `snapshot` operation.
- **Control-plane metadata**: Routing, policy bindings, and ownership stay in Kubernetes CRDs and the server's relational catalog.

## Node State Root Requirements

To guarantee instant CoW provisioning and node stability, worker nodes hosting Fast Sandbox should mount a **dedicated XFS volume formatted with `reflink=1`** (and `noatime`) at `runtime.stateRoot` *before* starting the Firecracker runtime DaemonSet (a helper script for loopback XFS setup in test environments is available at [`scripts/fast-sandbox-state-root-setup.sh`](https://github.com/opensandbox-group/OpenSandbox/blob/main/scripts/fast-sandbox-state-root-setup.sh)).

The node readiness probe continuously verifies XFS reflink capability and enforces a free-disk headroom floor (> 10 GiB free by default, budgeted across cached templates, guest RAM dumps, and active writable layers) before advertising the node as schedulable.
