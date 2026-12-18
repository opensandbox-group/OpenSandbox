---
title: Fast Sandbox Templates
description: Architecture of template-backed microVMs — two-layer catalog persistence, immutable golden-image compilation, and S3 vs. OverlayBD artifact formats.
---

# Templates

Templates shift workload preparation from sandbox creation time to an asynchronous build step. Because image layers, guest kernel wiring, `execd`, entrypoint, and machine shape are compiled upfront into an immutable golden image, creating a sandbox with `templateId` expresses pure runtime intent (who, which template, TTL, and network policy) and rejects per-request container mutations (`image`, `entrypoint`, `volumes`).

## Two-Layer Catalog Design

A template is represented across two coordinated layers:

1. **Server catalog (SQLite / PostgreSQL)**: Owns public template IDs, tenant ownership, and API visibility so clients manage templates under the exact same authentication and multi-tenancy model as sandboxes.
2. **`SandboxTemplate` CR (`sandbox.fast.io`)**: Drives the asynchronous cluster build job and publishes build status and content-addressed artifact digests back to the server via Kubernetes watches.

## What a Golden-Image Build Produces

Rather than copying an OCI tarball verbatim, the template builder compiles a boot-ready microVM artifact:

- **Pre-wired guest init and `execd`**: Injects the guest PID 1 init (readiness and heartbeat signaling) and `execd` (acting as workload subreaper when `execd_run_as_init` is enabled, plus optional [in-sandbox hardening](/guides/privilege-reduction) configs baked into the image).
- **Fixed workload & machine profile**: Captures the business entrypoint, static environment variables, guest kernel reference, and default vCPU/memory shape.
- **Immutable content-addressed output**: Publishes either **native** artifacts to S3-compatible object storage or **OverlayBD** block-streaming images to an OCI registry (see [OCI Templates](/guides/oci-templates)), recording immutable manifest digests on the CR.

## Versioning and Pool Interaction

Updating or rebuilding a template produces a new immutable artifact digest without disturbing running sandboxes. At creation time, capacity is drawn from a `SandboxPool`: `LegacySlot` pools enforce a uniform pool-wide VM size, whereas [Resource-Aware](/guides/resource-aware-scheduling) pools apply each template's recorded machine limits while deriving host resource requests from the pool's overcommit ratios.
