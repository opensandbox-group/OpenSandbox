---
title: gVisor memory templates for Kubernetes
authors:
  - "@lingdie"
creation-date: 2026-12-17
last-updated: 2026-12-21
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
  - [Template API and ownership](#template-api-and-ownership)
  - [Worker and trust boundary](#worker-and-trust-boundary)
  - [Build and capture](#build-and-capture)
  - [Artifact security and lifetime](#artifact-security-and-lifetime)
  - [Restore and activation](#restore-and-activation)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Allow a Kubernetes operator to offer gVisor memory templates on selected workers without `/dev/kvm`. Capture a service once after its readiness check succeeds. Each create restores that process tree into an independent sandbox.

The template records its backend at build time. Callers keep using `templateId` on create. The first gVisor version restores only on the worker that built the template, into a fresh Pod on each request.

## Motivation

Consider a Python service that builds a search index at startup. An image can contain the source data, but the service still has to construct its in-memory index. A useful readiness check issues a lookup and verifies the answer. Capturing the service at that point lets many independent sandboxes answer their first query without rebuilding the index.

[Fast Sandbox](https://github.com/opensandbox-group/OpenSandbox/blob/main/docs/architecture/fast-sandbox/index.md) already provides template-based creation on Firecracker. This proposal explores the same workflow on Kubernetes workers where operators can install gVisor and a trusted node service but cannot expose KVM.

### Goals

- Let authors specify the image, startup command and application readiness check once.
- Restore multiple sandboxes from one immutable build, with independent memory, writable state, credentials and network identities.
- Keep the runtime choice explicit and preserve existing Fast Sandbox behavior.

### Non-Goals

- Migrating snapshots between runtimes, changing pause/resume, or extending the `rootfs-v1` format.
- Cross-node restore, warm Pod pools, writable image layers, user volumes, multi-process services or live external sessions.
- Adding a dependency on Kontinue.

## Requirements

The operator must opt in per worker. A build must be private to one tenant and reproducible from the pinned image, empty scratch space and an authenticated checkpoint. Every restore must bind a fresh identity before the first application thread runs. If any prerequisite fails, fail the request. Never switch runtimes or rerun the entrypoint.

## Proposal

1. The server records the build intent and assigns one worker. A trusted supervisor starts the HTTP service in a disposable gVisor Pod and checks a known lookup over loopback.
2. The supervisor stops the application. A node daemon checkpoints the sandbox and publishes an encrypted local artifact. The server marks the template `Succeeded` only after publication.
3. For each create the server allocates a new Pod on that worker. The daemon restores the stopped application, binds the new identity through the supervisor and releases the application. The server publishes the route after a second successful lookup.

### Notes/Constraints/Caveats

The [Kontinue implementation](https://github.com/lingdie/kontinue/blob/10e7fc1eaf658cd63737f48621cf453eb9242488/docs/TEMPLATE_TO_SANDBOX.md) separates checkpoint, restore and guest initialization. This proposal uses that split with a narrower workload contract. A Kubernetes `RuntimeClass` selects the runtime. The operator must also install the checkpoint handler, restore path and supervisor described below.

### Risks and Mitigations

- A checkpoint copies application memory, including embedded secrets, cached identities and user-space random generators. Build without credentials or external access. Only use services whose initialized state can safely be copied. Applications that need independent random streams must reseed from fresh entropy after restore before serving requests. Changing an execd token cannot repair secrets or PRNG state already in the application heap.
- A privileged daemon can read tenant memory. Treat the worker, runtime, supervisor, control plane and key service as trusted. A compromised host is outside the isolation guarantee. Tenants cannot supply runtime flags, checkpoint paths, host mounts or initialization commands.
- A worker outage makes its templates unavailable. Losing the disk requires a new build with a new ID. This trade-off keeps cross-node transfer and artifact replication out of the first implementation.

## Design Details

### Template API and ownership

The [lifecycle spec](../specs/sandbox-lifecycle.yml) currently routes `templateId` to Fast Sandbox. Generalize the server's template catalog and keep one ID space. Store an immutable `backend` column alongside `templateId`, the authenticated tenant scope, build spec and status. Only Fast Sandbox rows project to a `SandboxTemplate` CRD. A gVisor row stores the worker UID, build attempt and private manifest reference in the server database. A gVisor-only cluster can use the catalog without provisioning any Fast Sandbox resources.

Use the [server's tenant context](../server/opensandbox_server/tenants/context.py) to resolve the tenant and Kubernetes namespace. Single-tenant installations use the configured namespace and one installation-local owner. Bind gVisor rows to that owner and namespace UID so recreating a namespace cannot transfer ownership. Scope all reads, lists, creates, deletes and key grants to that binding. Never take it from request metadata.

| Operation | Proposed contract |
| --- | --- |
| `POST /templates` | Top-level `backend` is `fast-sandbox` (default) or `gvisor`. Reject unknown values with 400. Keep the current Fast Sandbox build fields and defaults. For gVisor require `image`, non-empty `entrypoint` and `readiness.probe`. Allow optional `metadata` and `readiness.warmupSeconds`. Reject other fields, including `publish`, `format`, `env` and `resourceLimits`, with 400. The operator fixes sizing and storage. Return 201 with the new template in `Pending`. |
| `GET /templates/{templateId}` | Return the owning backend's representation, including in-progress or failed builds for the owner. Unknown, foreign and deleted IDs return 404. |
| `GET /templates` | Keep the existing Fast Sandbox list by default or with `?backend=fast-sandbox`. Use `?backend=gvisor` for gVisor. Apply tenant, backend and metadata filters before pagination. Return `{items, pagination}` with the same item shape as GET. |
| `POST /sandboxes` | Use the existing `templateId` and required `timeout`. Reject a caller-supplied `backend` with 400. Resolve once, persist the backend and build ID on the allocation, and use that binding for subsequent lifecycle operations even after template deletion. |
| `DELETE /templates/{templateId}` | Use the same scope as GET. For gVisor, hide the row immediately and complete the deletion protocol below. Existing running sandboxes keep their private state. |

For example, a gVisor build request can use an image with its dependencies already installed.

```json
{
  "backend": "gvisor",
  "image": "registry.example.org/search:v1",
  "entrypoint": ["python", "-B", "/app/search.py"],
  "readiness": {"probe": "http://127.0.0.1:8080/ready", "warmupSeconds": 60}
}
```

The gVisor create, get and list item schema contains `templateId`, `backend: "gvisor"`, `image`, `entrypoint`, `readiness`, optional `metadata`, `status`, `createdAt` and `updatedAt`. Use the existing timestamps and phases (`Pending`, `Building`, `Succeeded`, `Failed`). Return a sanitized `status.message` on failure. Omit `publish`, `format` and `status.manifestRef`. The existing closed `FsbTemplate` response stays unchanged, with an implicit `fast-sandbox` backend. Document both shapes in OpenAPI without making old clients parse gVisor items in their default list.

On sandbox create, look up the ID in the caller's scope before checking worker availability. Unknown, foreign, deleted or non-`Succeeded` templates all yield the same 404. For an authorized gVisor template, return 503 if the backend is disabled, the original worker is unavailable or incompatible, or the artifact cannot be verified. Reject new gVisor builds with 503 if no qualified worker is available. Preserve Fast Sandbox errors and the existing unsupported-runtime 501.

A sandbox request with `templateId` still rejects `image`, `snapshotId`, `entrypoint`, `env`, `resourceLimits`, `resourceRequests`, `platform`, `secureAccess` and lifecycle hooks with 400. Keep Fast Sandbox PVC support on volume-enabled pools and its existing `lifecycle.idlePolicy` behavior. Reject volumes and idle pause on gVisor with 400. Both backends accept and ignore `credentialProxy` at create. Scratch storage, network identity and execd credentials are server-owned allocation state. No create-time override or vault secret enters the checkpoint.

Move template lookup ahead of the [current Fast Sandbox dispatch](../server/opensandbox_server/services/composite_service.py). Send gVisor creates to the Kubernetes provider with a server-resolved build reference. Keep ordinary Kubernetes sandbox IDs and endpoint behavior. The `OPEN-SANDBOX-ORIGIN: template` header selects Fast Sandbox egress handling and must not be inferred from the presence of `templateId` alone. Reject unsupported network policy requests before allocation.

### Worker and trust boundary

The initial qualification target is Linux arm64, Kubernetes and kubelet v1.37.0, CRI v1, containerd 2.3.4 and `runsc` release-20261116.0 with `systrap` and sandbox networking. This combination still needs qualification in OpenSandbox. Enable only an exact tuple that passes the capture and restore tests, including preservation of a stopped thread group. Pin the runtime binary, flags, supervisor and execd by digest. Recheck the worker UID, versions, digests, CPU architecture and required features at allocation and immediately before restore. Drain and requalify on change.

Install a separate privileged daemon on opted-in workers. Keep the collection node agent's permissions unchanged. The daemon owns the protected artifact directory and talks to a dedicated CRI proxy and containerd runtime handler over root-only Unix sockets with peer credential checks. Only the handler can translate a server-authorized restore into `runsc restore` in place of normal container start. Ordinary Pods continue through their existing handler.

The server authenticates the daemon with a node-UID-bound mTLS certificate. The daemon authenticates the controller and requires a short-lived, signed, single-operation grant binding tenant, namespace UID, node UID, Pod UID, container name, template ID, attempt, action and expiry. Restore also binds sandbox ID and generation. Resolve and pin the actual container ID from the local runtime, check the Pod assignment and current server record, and reject mismatches or expired grants before accessing state. A Pod annotation alone grants nothing. Journal each operation before executing it. A replay of the same operation returns its recorded state, never a second allocation.

### Build and capture

1. **Prepare the filesystem.** Resolve the image tag once to a platform manifest digest. Mount that rootfs read-only without a writable upper layer. Pin the trusted supervisor and execd separately. Allow only the declared private scratch directory (`/tmp`) for application files, with no user mounts, projected credentials or service account token. Block external traffic in both directions. The unprivileged application cannot change mounts, signal the supervisor, trace it or open its control channel.
2. **Start and probe.** A trusted PID 1 launches one application process in its own process group. Apply a workload-only syscall filter that permits threads but denies new processes, process group changes and signal delivery to the supervisor. Close inherited descriptors except sanitized stdio. The supervisor sends an HTTP GET to the literal loopback address and declared port/path once per second, with a one-second request timeout, no redirects or proxy, and `Connection: close`. Require `http://127.0.0.1:<port>/<path>`, a port in 1024–65535 other than the execd port (44772 by default) and no userinfo, query or fragment. The endpoint must perform the known lookup and return 200 only on the expected result. The total deadline from launch is `warmupSeconds` (default 60, range 1–300). Timeout or process exit fails the build and destroys the Pod without checkpointing.
3. **Stop and inspect.** Close the successful probe and allow up to five seconds for the accepted connection to drain. PID 1 sends `SIGSTOP` to the workload group and waits up to five seconds for `waitid` with `WSTOPPED` and confirmation that every application thread is stopped. Keep PID 1 runnable. Recheck the process tree, descriptors, mappings and sockets under the stop. Permit the declared wildcard TCP listener with an empty backlog, sanitized stdio, read-only image files and process-private kernel objects such as epoll. Reject connected sockets, queued accepts, extra listeners, external sessions, unknown descriptors and uninspectable state. No tenant exec, signal or ingress path is available during capture or initialization.
4. **Check the filesystem under the same stop.** Fail the build on a write outside scratch. The read-only mount enforces this and the builder must observe write denials even if the application ignores them. Collect filesystem mutation results from the runtime's [SecCheck](https://github.com/google/gvisor/blob/release-20261116.0/pkg/sentry/seccheck/README.md) stream. Require coverage of all allowed mutation calls, drain through a supervisor marker after the stop and fail on a denied write, incomplete coverage or lost events. Keep only a violation flag and counters. Reject nonempty scratch, open or unlinked scratch files, working directories or file mappings backed by scratch. Never package an upper layer. [OSEP-0047](https://github.com/opensandbox-group/OpenSandbox/pull/3867) addresses exporting filesystem changes for `rootfs-v1`. This design does not invoke its exporter.
5. **Capture.** The controller calls the authenticated [kubelet checkpoint endpoint](https://kubernetes.io/docs/reference/node/kubelet-checkpoint-api/) for the builder using a dedicated service account with `create nodes/checkpoint` on the selected node. Require webhook authorization and refuse a configuration that needs broad `nodes/proxy` access. The CRI proxy matches `CheckpointContainer` against the pending grant and pinned container ID. The daemon runs [`runsc checkpoint`](https://gvisor.dev/docs/user_guide/checkpoint_restore/) without `--leave-running`, capturing the supervisor, stopped workload, memory and kernel state. Keep plaintext output in bounded, non-swappable private memory. Only an encrypted envelope may reach the kubelet output path. Register that path for cleanup.

Any failed inspection, timeout or checkpoint error ends the attempt as `Failed`. Destroy the disposable builder, including a partially stopped one. Never promote partial output or continue a failed capture from a running process.

### Artifact security and lifetime

Treat every checkpoint as sensitive tenant data. Keep one encrypted copy on the build worker's persistent disk. There is no remote download, cross-node scheduling, cross-tenant copy or deduplication. A fresh Pod never receives a host path or storage credentials. The daemon reads and verifies the artifact on behalf of that allocation.

- **Reserve.** Require finite operator limits for bytes per build, total bytes and template count per tenant, and concurrent staging bytes per worker. Reserve capacity atomically before allocating a builder. Reject an over-quota request with 429. Enforce the byte ceiling while writing, including temporary copies. Abort an oversized build, and account for orphaned bytes until collection.
- **Encrypt and publish.** Use a fresh data key per attempt, wrapped by a destroyable per-build key in the tenant's KMS scope. Bind authenticated encryption to the tenant, template, attempt and file name. The manifest lists file names, lengths, SHA-256 digests, key reference, image digest, mount layout, worker UID and runtime fingerprint. Authenticate the manifest with a tenant-scoped KMS MAC and pin its digest in the catalog. Sync the encrypted files and manifest, atomically rename the staging directory and sync its parent. Only then may a conditional update of the current attempt publish `Succeeded`. Remove the kubelet export after import.
- **Verify.** Grant unwrap only to the assigned daemon for a current, authorized restore. Check the pinned manifest digest, MAC, ownership, compatibility and size bounds. Authenticate and check every file against the manifest in private memory before passing anything to runsc. Reject missing, extra or substituted files and path traversal. Erase temporary plaintext and keys on completion or failure. Keep key material, probe bodies, memory contents and credentials out of logs and API responses.
- **Reconcile.** Renew a build lease while work is active. After five minutes without renewal, fence the attempt, mark it failed and revoke its grants. On startup and at least every five minutes, reconcile the journal, staging directories, exports and unpublished artifacts against the catalog. Destroy failed attempts' keys and collect abandoned files within one hour on healthy workers. Retain successful artifacts until deletion. If ownership cannot be checked, quarantine the files and retry.
- **Delete.** Atomically tombstone the template, fence publication and refuse new restores and unwraps. Cancel builders and uncommitted restores. Wait for their cleanup or confirmed fencing and for all restore readers to release their leases. Destroy the per-build KMS key, remove wrapped keys and manifest references, then return 204. If key destruction or fencing cannot be confirmed, return 503 and retry from the durable tombstone, including on repeated DELETE by the owner. Remove ciphertext within one hour or on worker recovery. Running sandboxes have finished reading the artifact and keep no dependency on its key.

### Restore and activation

1. **Allocate.** Persist a restore lease and a fresh sandbox ID and generation. Pin a new Pod to the recorded worker and verify its UID after scheduling. Require a new CNI network namespace, blocked ingress and egress, the same read-only image and mount layout, and a new empty private `/tmp`. Reject a different node even if its runtime matches.
2. **Restore under the stop.** The runtime handler waits for the grant and verified files, prepares a new OCI container in the Pod's network namespace and substitutes `runsc restore --background=false` for start. Wait for all reads to finish before dropping staging memory. Synchronous loading alone does not stop execution. The application must inherit the completed group stop from the checkpoint. PID 1 checks the stopped tasks before accepting initialization. A worker whose runtime can execute even one workload instruction before release must stay disabled.
3. **Bind identity.** The daemon uses a fixed, operator-provided `runsc exec` helper with input over stdin to reach a supervisor-only Unix socket inside the guest. Check peer credentials and accept one binding for the current allocation. No bootstrap token is baked into the image. While the application is stopped, the supervisor starts a fresh, pinned execd with `--runtime-init`, `--init-auth` and no user entrypoint. Only the supervisor can reach the initial loopback bootstrap endpoint. It sends [`POST /internal/init`](../components/execd/pkg/web/model/init.go) with `sandboxId`, `generation`, a fresh `accessTokenHash` and `entrypointPolicy: "keep"`. Check the matching identity on `GET /ready`. Use the server's [ExecdTokenManager](../server/opensandbox_server/services/execd_auth.py) with a new nonce per allocation. Keep the versioned verifier on the server, send only its two-part `sha256:<hex>` digest to execd and derive the raw token on demand for authorized endpoint requests. The application keeps its original environment and cannot inherit a tenant token from the builder.
4. **Release.** Recheck ownership, lease and generation with the server and install the allocation's network policy. Check the guest network configuration against the assigned Pod IP. PID 1 then sends `SIGCONT` to the workload group. Keep external traffic blocked while repeating the application probe with the same bound. Commit the allocation only if the template and lease are still current, then publish the generation-bound route and allow authorized traffic. A failed probe, expired lease or failed initialization destroys the allocation without exposing it.

[OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md) describes Fastlet delivery of the execd binding. This OSEP reuses the existing execd request and readiness contract directly. The gVisor supervisor, stop and release protocol belong here and do not depend on Fastlet, its action handlers or completion of OSEP-0035. The server and daemon enforce generation ordering because execd treats the generation as an opaque value.

After a crash, recover the recorded Pod UID and generation before retrying. If the server committed that allocation, reconcile the route idempotently. Otherwise keep traffic blocked, revoke its credential and destroy the instance before issuing a new generation. If destruction is uncertain, refuse a replacement until the old instance is fenced. A stale acknowledgement cannot publish a route.

## Test Plan

1. **API and compatibility.** Run existing Fast Sandbox builds, get/list/delete and creates with the feature off and on. Decode responses with an existing strict client. Cover PVC-capable pools, ignored `credentialProxy`, metadata pagination, mixed catalogs, gVisor without FastPath, ordinary image and snapshot creates, invalid overrides (400), foreign or unready IDs on create (404), quota refusal (429) and unavailable workers (503). Check the endpoint origin header for each backend. Assert no fallback and no cross-tenant discovery, including namespace recreation.
2. **Capture boundary.** Verify that a wrong lookup, probe timeout or process exit produces no checkpoint. Hold a connection open, queue a second accept, spawn another process, attempt a write to `/usr` and ignore the error, leave a cache in `/tmp`, or retain an unlinked scratch descriptor or mapping. Each case must fail without a usable template. Repeat with missing audit events and a failed stop.
3. **Clone correctness.** Build a Python index with a random non-secret marker in memory. Record the marker at capture and remove the builder. Create A and B concurrently. Both must answer the first lookup with the original marker. Increment A's counter and write to its scratch. B and a later C must start at zero with empty scratch. Check distinct Pod IPs, sandbox IDs and credentials, and reject A's token on B. Verify that an application which reseeds on restore produces independent random streams.
4. **First instruction and recovery.** Run a continuously incrementing application thread alongside the listener. Inspect its counter at the stop and again before release while deliberately delaying identity binding. Require an unchanged counter and no external traffic, then observe progress after release. Interrupt the daemon before binding, after binding, after release and after commit. Replay the operation and a stale generation. Assert at most one live allocation and one authorized route.
5. **Trust and retention.** Reject wrong-node, wrong-Pod, expired and cross-tenant grants, substituted images, mismatched runtime versions, a bad MAC and a corrupt page before restore. Interrupt publication on both sides of rename, exhaust staging capacity, delete during restore and take the key service offline during deletion. Verify fencing, retry, key destruction, orphan collection and quota recovery. Confirm an already running clone survives template deletion.
6. **Performance.** Compare create to first correct lookup with a cold image start on the same worker. Record hardware, workload, image and checkpoint sizes, cache state, concurrency, sample count, failures and latency distribution. Use fresh Pods for both paths.

The [two-copy demonstration](https://github.com/lingdie/kontinue/blob/10e7fc1eaf658cd63737f48621cf453eb9242488/examples/demo_memory_template.py) covers basic in-memory behavior in Kontinue. It does not verify this supervisor, security model or integration in OpenSandbox. All OpenSandbox checks above are proposed work.

## Drawbacks

A worker needs privileged integration and enough memory to stage a verified checkpoint. A lost worker can strand builds. The one-process, read-only profile excludes services that install packages at startup or rely on external sessions. A small application may start faster from its image.

## Alternatives

- A separate gVisor create API would avoid changing the meaning of `templateId`, but callers would have to track backend selection for every create.
- [Native Pool prewarming](https://github.com/opensandbox-group/OpenSandbox/pull/3852) can prepare a listener when a pool is available. This design lets many fresh Pods reuse an index built once.
- An exported rootfs layer can preserve installed packages. The service would still need to construct its in-memory index on startup.

## Infrastructure Needed

One disposable worker matching the qualification target, a tenant-aware key service with per-build destruction, bounded staging memory, persistent local storage, a network policy provider and a test service with a deterministic lookup.

## Upgrade & Migration Strategy

This PR changes only the proposal and index. An implementation must ship the lifecycle schema, server validation, catalog changes and SDK support together. Keep the backend disabled by default. Backfill existing rows as `fast-sandbox` without rebuilding artifacts or changing IDs. Keep the existing Fast Sandbox operation IDs, types and wire shapes. Document `templateId` as tenant-scoped across backends and retain the indistinguishable create-time 404. A client that only knows Fast Sandbox can continue its existing workflow. A client managing gVisor builds must opt into the new schema and list filter.

To retire a worker, stop admitting builds and restores there, drain in-flight attempts and retain management of running sandboxes. Delete templates through the normal key destruction and collection path before removing the daemon. Do not downgrade to a catalog reader unaware of gVisor while gVisor records remain.
