# OSEP-0015 local prewarming and cleanup

## Scope and decisions

Implement the existing OSEP-0015 warm and deletion design for node-local storage first. S3/GCS, cross-node copying, T2 CPU compatibility, vsock, real Guest restore, and source-deletion cold restore remain separate work. Prewarming must never create a container, task, Pod, or VM. Existing business Pods and historical test directories are outside the cleanup scope.

The implementation stays in OpenSandbox. No containerd or Kata source changes, runtime rebuilds, or runtime restarts are included. Existing Server replicas remain two. Code is not committed or published automatically.

## Current evidence

- Archive and OCI publication, local containerd import, measured manifests, and source snapshot retention leases exist.
- Shared SnapshotRecord metadata and the restore executor exist; real Guest restoration remains unaccepted.
- WarmMapping and its control plane do not exist yet.
- The existing snapshot finalizer only deletes orchestration Jobs. Local archive/OCI UID cleanup and ownership-checked retention lease cleanup now have component tests; they are not yet connected to that finalizer.
- The historical MinIO Pod is terminated and its Deployment, Service, and PVC are absent. External storage is not a prerequisite for this phase.

## WarmMapping contract

Add a namespaced WarmMapping CRD referencing a snapshot name and an explicit target node. Resolve and persist the immutable snapshot UID/generation, manifest digest, artifact digest, and RuntimeClass before side effects. Status is Pending, Ready, or Failed, with observed generation, operation identity, node, conditions, error reason, and start/completion timestamps. Ready requires all recorded identities to match the current source CR and measured node data.

For this phase the target must be the snapshot's recorded source node. Requests for another node fail with a clear locality reason rather than inventing a download path. Runtime/BOM compatibility gates remain active. The known CPU/vsock runtime-start gates are not invoked because warming does not start a Guest.

An unchanged Ready request is revalidated against the actual image/content/lease state; missing content invalidates Ready and enters a new idempotent attempt or fails if the node-local source is absent. Explicit spec changes trigger a new generation. A failed attempt may be retried only after cleaning or positively adopting its UID-owned side effects. A crash never permits blindly replaying a runtime checkpoint.

## Agent warm operation

1. Read current WarmMapping and SandboxSnapshot through an uncached reader. Verify UID/generation, snapshot readiness, target/source node, RuntimeClass, artifact metadata, and manifest identity.
2. Validate the local OCI layout, every referenced blob's size/digest, and the measured manifest's memory/state/config/disk correspondence. Verify every manifest disk lease against the snapshot UID, deterministic lease ID, exact snapshot key, and snapshotter resource. Do not log guest initialization tokens.
3. Persist a small node ownership journal before import/lease changes. Journal entries contain immutable ownership and descriptors, not guest secrets. Scope image references, leases, and journals to WarmMapping UID, generation, and operation ID, so a late cleanup cannot remove a newer attempt. Import with the existing no-unpack adapter; do not create a task or container.
4. Create a WarmMapping-owned content lease protecting the index and referenced content. Lease labels bind mapping UID, snapshot UID/generation, manifest digest, and artifact digest. Manifest disk lease IDs remain unchanged and are separately validated; a content lease cannot substitute for source-disk retention evidence.
5. Re-read all request identities before publishing Ready. Failure or replacement leaves a retryable, ownership-accounted cleanup record; late results cannot write to a different CR UID or generation.

The OCI archive and the resolver's staged copies must have a shared byte-level
publication record, including config and raw-disk digests. Verifying two
independent top-level digests is insufficient. Persist a trusted file inventory
with the publish journal and validate both representations against it. Keep
guest tokens out of that inventory and reports.

Use the existing 15-minute warm timeout. Reconcile Ready mappings periodically
and on relevant snapshot changes. A replacement agent can adopt only verified
journaled side effects. Node loss retains an explicit cleanup-pending condition
and residual inventory; no acknowledgment is issued for unreachable assets.

## Deletion and use protection

Persist publication ownership before archive/import/manifest side effects so a failed operation can be collected without relying solely on success status. New snapshots record the cleanup node in the checkpoint claim. Existing successful snapshots can be adopted only using their recorded node, UID-derived paths, verified manifest, and exact lease evidence. Unknown ownership fails closed and is reported explicitly.

The snapshot controller keeps its cleanup finalizer until a matching UID/generation node acknowledgment arrives. An unclaimed request with no publication evidence can be finalized without a node. Node cleanup waits for an in-progress checkpoint deadline and checks all active restore references through uncached reads. Failed/terminating restore Pods must finish releasing resources before their backing data is collected. Until source disk independence has real restore evidence, local source retention leases also remain protected while a live restored Pod references them; record this conservative limitation separately from the intended final independent-clone behavior.

Consumers must persist their CR before checking that the snapshot is not
deleting, and retain their consumer finalizer until imports and lease mutations
have ended. Snapshot deletion examines Pending/active/deleting consumer CRs as
well as Pods, including restores that have not created a Pod yet. The
implementation must prove this ordering with concurrent tests, or use a
persisted per-snapshot reference registry with equivalent fencing.

Restore Pod creation is a two-stage operation. The initial Pod carries the
executor scheduling gate and no nodeName (which would bypass the scheduler).
Its source-node selector remains mandatory. Activation requires fresh reads of
the consumer and snapshot, matching immutable identities, an unexpired absolute
attempt deadline, and the consumer finalizer. Remove only the executor gate with
a Pod resource-version CAS. Pod deletion uses UID/resource-version preconditions,
so an activation racing deletion cannot resurrect a deleted Pod. A late Create
after the consumer disappears leaves an unscheduled Pod; it cannot start runtime
work. Existing ungated restore Pods remain protected until they disappear.

WarmMapping cleanup removes only its own imported image and content lease, with target/label/descriptor validation and idempotent NotFound handling. Snapshot deletion coordinates dependent WarmMapping cleanup before removing the snapshot's publications. It must not delete an active restore or a business Pod to unblock itself.

Node snapshot cleanup validates all owned paths first, then removes exact imported image references, digest-owned resolver manifests and copies, UID archive/OCI publications, and UID scratch/lease-evidence files. Release source retention leases only after all use and ownership checks pass. Never force-delete containerd content, tasks, devices, or source snapshotter resources; ordinary containerd GC remains responsible for unreferenced resources. A runtime API error retains the finalizer for retry and produces a condition/event with actionable context.

New temporary publications use UID/operation-owned staging directories. Journal
writes are atomic and synced before side effects. A corrupt journal or changed
configured root fails closed with its residual inventory retained. Historical
random staging directories have no proven owner and are not swept by prefix.
Path preflight assumes directories writable only by the node agent; deployment
permissions must preserve that boundary against concurrent path replacement.

## Verification and deployment

Use focused TDD with real temporary files and an in-process runtime API service, then the relevant Go suites, vet, schema generation, chart rendering, and documentation build. Cover valid and corrupted content, wrong UID/generation/node, cancellation, crash/partial publication, imported-image target mismatch, foreign/shared leases, failed cleanup retries, and concurrent restore protection.

Real-node acceptance uses a new isolated namespace and test-owned CRs/assets. Capture Pod UIDs/restarts, source identity, Server replicas, and containerd PID/restarts before and after. Compare runtime task/container inventories to prove prewarming starts no VM. Verify content/image/lease existence before and after warm deletion and snapshot deletion; preserve the existing source/v5 snapshot and historical directories. Report component tests, deployed tests, failures, and unrun checks separately with measured times in Obsidian.

The public POST/GET snapshot warm endpoints remain part of the original OSEP
contract. CRD-only acceptance must be labeled as such until those routes,
validation, status projection, and API tests are implemented.

## Builder review

Read-only review on November 18 identified six requirements now incorporated:
strict device/runtime/deterministic lease agreement; generation/attempt-scoped
ownership; consumer/deletion ordering; OCI/resolver byte binding; owned staging
and durable journals; explicit timeouts, Ready revalidation, and API scope.
No additional user decision is required within the approved local-storage scope.
