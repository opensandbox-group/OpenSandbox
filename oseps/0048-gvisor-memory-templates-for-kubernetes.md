---
title: gVisor memory templates for Kubernetes
authors:
  - "@lingdie"
creation-date: 2026-12-17
last-updated: 2026-12-17
status: draft
---

# OSEP-0048: gVisor memory templates for Kubernetes

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Allow a Kubernetes operator to offer gVisor memory templates on selected workers without `/dev/kvm`. Capture a service once after its readiness check succeeds. Each create restores that process tree into an independent sandbox.

The first decision for review is whether a template should record which backend owns it, allowing callers to keep using `templateId`. The [current lifecycle specification](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml) reserves that field for Fast Sandbox.

## Motivation

Consider a Python service that builds a search index at startup. An image can contain the source data, but the service still has to construct its in-memory index. A useful readiness check issues a lookup and verifies the answer. Capturing the service at that point lets many independent sandboxes answer their first query without rebuilding the index.

[Fast Sandbox](https://github.com/opensandbox-group/OpenSandbox/blob/main/docs/architecture/fast-sandbox/index.md) already provides template-based creation on Firecracker. This proposal explores the same workflow on Kubernetes workers where operators can install gVisor and a trusted node service but cannot expose KVM.

### Goals

- Let authors specify the image, startup command and application readiness check once.
- Restore multiple sandboxes from one immutable build, with independent memory, writable state, credentials and network identities.
- Keep the runtime choice explicit and preserve existing Fast Sandbox behavior.

### Non-Goals

- Migrating snapshots between runtimes, changing pause/resume, or extending the `rootfs-v1` format.
- Requiring a warm Pod pool, supporting arbitrary mounts or preserving live connections to external services.
- Adding a dependency on Kontinue.

## Requirements

Start with a tenant-private template, one worker running gVisor on the `systrap` platform and a single HTTP service. A template must become usable only after the readiness check passes and all required artifacts are durable. A missing artifact, incompatible runtime or failed activation must fail the request without switching isolation models or silently rerunning the startup command.

## Proposal

1. **Build.** Run the entrypoint in a temporary gVisor sandbox. Wait for a bounded application probe. Quiesce the workload and capture process state, memory and the matching filesystem view. Record the image digest, CPU architecture and features, `runsc` version and platform in the manifest. Release the builder after publication or clean up a failed attempt.
2. **Create.** Authorize the tenant and resolve a successful build to its immutable manifest. Allocate a fresh Pod on a compatible worker. Prepare private writable state and use `runsc restore` in that Pod’s network namespace.
3. **Activate.** Keep application threads stopped while trusted initialization code installs the new sandbox identity and credentials. Resume the workload, check the application and publish its route only if the allocation is still current.

### Notes/Constraints/Caveats

The [Kontinue implementation](https://github.com/lingdie/kontinue/blob/10e7fc1eaf658cd63737f48621cf453eb9242488/docs/TEMPLATE_TO_SANDBOX.md) uses kubelet’s checkpoint endpoint. A CRI shim forwards `CheckpointContainer` to a node daemon that invokes `runsc checkpoint`. A separate node-side restore path and a guest initialization process handle activation. An OpenSandbox prototype would need to demonstrate both mechanisms. A standard `RuntimeClass` alone does not supply them.

Kontinue can also reserve generic Pods whose IPs and network namespaces already exist. A pool hit moves Pod scheduling and CNI setup off the create path. Each request still restores its own process tree. Start with on-demand Pods so the first test measures correctness independently of pooling.

### Risks and Mitigations

- **Captured secrets and duplicated state.** Exclude tenant credentials from the build. Treat memory as sensitive tenant data. A new token cannot erase secrets already copied into application memory. Test for inherited authentication state, duplicated random streams and stale outbound connections.
- **Privilege and isolation.** Restrict checkpoint and restore to an authorized worker and a specific Pod UID and container. Verify artifact integrity before restore. Reject cross-tenant lookups and runtime mismatches. Block network access until the required identity and policy are in place.
- **Interrupted activation.** Bind each attempt to a sandbox ID and generation. A retried worker request for the same generation must find its existing allocation. A stale completion must never publish a route. On uncertain ownership, reconcile or destroy the held instance before retrying.

## Design Details

The preferred design would record an immutable backend choice at build time. Existing builds would continue to select Fast Sandbox. A gVisor build would require an explicit choice and operator enablement. On `POST /sandboxes`, the server would resolve `templateId` within the caller’s tenant, dispatch to the owning backend and persist that choice for later lifecycle operations. An unknown, unready or foreign template would keep the existing 404 behavior.

This would require a change to the current Fast Sandbox-specific build schema, catalog lookup and create dispatch. Keep backend-specific artifacts separate. A gVisor build must bind its process image and memory to a reproducible filesystem view. For the initial service, pin the root filesystem by digest and mount it read-only. Allow an empty scratch directory at capture, with private scratch space for each restored sandbox. Reject unsupported mounts and writes that the builder cannot reproduce.

[OSEP-0035](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0035-near-end-runtime-init-for-fast-sandbox.md) describes how Fast Sandbox binds identity to a restored instance. A gVisor prototype should demonstrate how it holds the application through that step. Blocking external routing alone still allows a running process to act with stale state.

## Test Plan

1. Build a service that creates a random, non-secret marker and an index in RAM. Have the probe verify a known lookup and record the marker before capture. Delete the builder after publication. Create A and B concurrently. Both must return the original marker and lookup result. Increment A’s counter, then verify A reads one and B reads zero. Create C and verify it starts at zero.
2. Verify distinct sandbox IDs, private writes and rejected cross-instance credentials. Check that another tenant cannot discover the template. Attempt a restore on an incompatible worker and confirm no alternate backend runs.
3. Force a probe timeout, an interrupted upload and a corrupt memory artifact. Verify no incomplete build becomes usable. Interrupt activation before and after credential binding, retry the same worker request and verify at most one live route.
4. With the feature disabled, rerun Fast Sandbox template creation and ordinary Kubernetes image and snapshot creation. Confirm existing routing, tenant checks and error responses.
5. Compare time from create to the first correct lookup against starting the image directly. Record workload, worker hardware, concurrency, sample count, failures and artifact locality. Report fresh and pooled Pods separately if pooling is added.

The [two-copy demonstration](https://github.com/lingdie/kontinue/blob/10e7fc1eaf658cd63737f48621cf453eb9242488/examples/demo_memory_template.py) covers the basic in-memory behavior in Kontinue. All OpenSandbox checks above remain proposed work.

## Drawbacks

The worker needs privileged integration, compatible runtime versions and storage for sensitive memory artifacts. Some services depend on external sessions or process-local state that cannot safely be copied. Small services may start faster directly from an image.

## Alternatives

- Keep the catalog specific to Fast Sandbox and prototype gVisor outside the server until compatibility and demand are established. This avoids a public API change during the experiment.
- Use [native Pool prewarming](https://github.com/opensandbox-group/OpenSandbox/pull/3852) when an initialized listener is sufficient. The proposed experiment also preserves application data constructed in memory.
- Use [gVisor rootfs snapshots](https://github.com/opensandbox-group/OpenSandbox/pull/3867) as proposed for workloads whose reusable state consists of files. The application can rebuild its in-memory state at startup.

## Infrastructure Needed

One disposable Kubernetes worker with a supported non-KVM gVisor platform, controlled node integration, a protected artifact store, and a small test service. The first prototype can run on a single node.

## Upgrade & Migration Strategy

This draft changes no running system. Any implementation would default to disabled and preserve existing Fast Sandbox templates. To retire the backend, stop new builds and creates, retain lifecycle handling for existing sandboxes, and remove artifacts only after all references have been released.
