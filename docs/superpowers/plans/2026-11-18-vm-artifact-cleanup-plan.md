# VM snapshot artifact cleanup

OSEP-0015 remains the acceptance baseline. CPU profile and vsock work are deferred. This phase changes OpenSandbox only and does not restart or rebuild runtime components.

## Acceptance and sequence

1. Add a UID-scoped local store deletion capability. Remove the archive, interrupted archive staging file, and OCI layout for exactly that UID; preserve other snapshots and source checkpoint data. Reject empty roots, traversal, symlinks, and cancellation before mutation. Exercise real temporary files and retries.
2. Add containerd lease cleanup through the existing leases API. Release only leases whose UID/key labels, deterministic lease ID, and resource bindings all agree. Missing leases are idempotent; an ownership mismatch or RPC failure must stop cleanup. Never delete tasks, devices, source snapshots, or shared content.
3. Journal manifest/image ownership before publishing runtime side effects. Add an agent deletion path fenced by current CR UID/generation, source node, checkpoint deadline, and active restore references. Retain the controller finalizer until node cleanup succeeds; errors remain retryable. Cover restart and partial-publication cases before connecting the finalizer.
4. Verify focused tests, related package tests, vet, chart rendering, and documentation build. Cluster validation uses newly created test resources only, with Pod and containerd baselines. Preserve the existing source Pod and v5 snapshot.
5. Record evidence, measured durations, deployment status, and remaining gaps in Obsidian. A local component test does not count as deployed lifecycle cleanup or real Guest restore.

## Progress ledger — November 18, 2026

- Steps 1–2: component deletion and ownership-checked lease release implemented;
  exercised with temporary assets and in-process runtime APIs. Real v5 retention
  leases have been inspected read-only, not released.
- Step 3 prerequisite: durable publication journal, archive/OCI/checkpoint byte
  inventory, UID/operation staging, sealed runtime context, and rejection of
  unaccounted publishers implemented. Subprocess termination at transport
  creation leaves attributable residual files. Import and restore image
  references must agree before checkpointing.
- Step 3 lifecycle integration remains pending: consumer ordering/protection,
  current-request fencing, node acknowledgment, finalizer integration, and
  verified historical adoption. WarmMapping and public warm routes remain
  pending under the associated local warm design.
- Focused Go suites and vet pass locally. Linux node tests and current evidence
  are recorded in the Obsidian stage report. Full non-e2e unit execution failed
  because Windows envtest could not start etcd; its 36 controller scenarios did
  not run. Documentation build remains unavailable because Vite is missing.
- No new application code has been deployed in this phase; no runtime rebuild,
  restart, business Pod operation, or historical directory deletion occurred.
- Node-221 Linux checkpoint-agent suite: 113 top-level passes, three opt-in
  skips, 6.341 seconds. Explicit read-only v5 lease verification passed in
  0.0145 seconds. Existing checkpoint/archive/OCI inventory comparison first
  exceeded 180 seconds, then passed unchanged production checks with phase
  timing in 263.794 seconds. Both attempts are retained in Obsidian report 13.

## Object storage discovery

Read-only inspection on November 18 found a historical MinIO Pod in `kube-system`, terminated on November 2. Its Deployment, ReplicaSet, Service, and referenced PVC are absent. No usable endpoint, bucket, or credential Secret has been established. Existing network cloud credentials are unrelated evidence and must not be reused. Local cleanup and adapter implementation can continue without activating or replacing that historical storage deployment.

## Progress ledger — November 19, 2026

- Step 3 remains partial. Added shared uncached consumer scanning, sealed
  restore bindings, restore consumer finalizers, deletion of precisely owned
  Pods, and snapshot finalizer gates requiring a matching node acknowledgment.
  The acknowledgment producer and agent cleanup integration do not exist yet.
- Review correction: metadata writes consumed time outside the relative timeout.
  RED tests reproduced both deadline extension and creation after expiry; the
  executor now uses the persisted absolute deadline and checks cancellation
  before subsequent operations.
- Ruling: a deadline plus an empty Pod list cannot fence a late Create. Use
  two-stage scheduling-gated Pod creation and resource-version-locked
  activation. Clear nodeName and retain the strict source-node selector;
  preserve caller gates. Fresh consumer/snapshot checks prevent activation
  after consumer deletion; a late activation cannot recreate a deleted Pod.
  Existing ungated Pods retain conservative deletion protection.
- RED/GREEN coverage includes delayed metadata, late Create after consumer
  deletion, activation racing Pod deletion, spec retargeting, attempt changes,
  current UID/generation fencing, and missing/mismatched cleanup acknowledgments.
- Local final validation: 180 standard controller tests passed (11.969 seconds
  wall time); related packages passed (20.803 seconds), with six explicit
  checkpoint-agent skips. Vet and diff checks passed. Thirteen Helm tests passed
  (26.647 seconds wall time). The first controller regression exposed two stale
  test fixture versions; fixtures now activate before simulating readiness.
- Node-221 binary-only validation: 176 controller tests passed in 1.176540
  seconds; three snapshotuse tests passed in 0.015774 seconds. The first node
  attempt failed four repository file/package checks because no checkout was
  uploaded. Those four passed locally and are explicitly excluded from the
  final node run; both attempts are preserved. No assertions were weakened.
- Full envtest remains blocked by the previously observed Windows etcd startup
  failure; the 36 scenarios have not been accepted. Documentation build remains
  blocked by missing Vite. These checks were not rerun unchanged in this phase.
- Evidence is in Obsidian report 14. No application code deployed. All 50 Pod
  identities/statuses/restart counts matched before and after, Server stayed
  2/2, and containerd PIDs/restart counts were unchanged on 219 and 221.
- Object storage was rechecked at 00:26 CST: no usable endpoint/bucket/Secret
  established. The historical MinIO was not restarted or reconstructed.
- Remaining: node cleanup acknowledgment producer, agent-side consumer gate,
  verified historical adoption, WarmMapping/leases and public warm APIs, then
  deployed cleanup acceptance. Guest restore and source-deletion cold restore
  remain unaccepted; CPU/vsock and external storage retain their deferred scope.

## Node cleanup acknowledgment producer — November 19, 2026

- Step 3 advanced: deleting VM snapshots now use the authoritative consumer
  gate, UID/generation/node/operation/deadline checks, sealed publication roots
  and runtime context, resolver byte inventory and UID-derived lease checks.
  Exact imported image cleanup, local file deletion, owned retention lease
  release, durable progress and resource-version-locked acknowledgment exist.
- Ruling: historical, interrupted and failed publishers without the new
  PublisherFinished receipt remain blocked until verified adoption exists.
  This preserves unknown assets but can retain their cleanup finalizers;
  failed-publication garbage collection is not accepted yet.
- Independent review found deletion-parent sync missing before CleanupComplete.
  RED reproduced premature completion; deletion now syncs surviving parents on
  each storage filesystem before completion. Sync failure prevents completion
  and ack; retry succeeds. Cleaner runtime drift was also reproduced and fixed.
- Local final related regression: 137 top-level passes, seven skips (agent
  111 passes), 21.539 seconds. Standard controller: 180 passes, 25.142 seconds.
  All 14 Helm checks passed in 24.466 seconds. Vet and diff checks passed.
  Initial new-runner Go commands failed to create system temporary directories;
  task-scoped temporary directories resolved that environment issue.
- Node-221: 122 agent passes, four opt-in skips, 6.613 seconds. Separately
  enabled real containerd image target-conditional deletion passed in 0.161
  seconds. It created one metadata record only in its dedicated namespace;
  image/task/container counts there were zero afterward. No Guest was started.
- Shared task/container inventories decreased on each node; matching runtime
  Stop/Remove calls preceded the node tests. Pod identities/status/restarts and
  deployment images were unchanged, Server 2/2, containerd PIDs unchanged.
- Report and evidence: Obsidian stage 15. New code remains undeployed. Remaining
  work: verified historical/failed-publication adoption, WarmMapping/public warm
  APIs and scheduling, deployed cleanup acceptance, and real restore acceptance.
  Envtest and docs-build environment limitations remain as recorded above.

## Successful sealed publication recovery — November 19, 2026

- Ruling: implement recovery for a successful snapshot with an existing sealed
  publication journal but no PublisherFinished receipt first. The recorded
  generation, source claim, node, OCI identity, runtime namespace/snapshotter,
  manifest and all byte inventories must agree. Verify both owned disk leases
  and the exact imported image without mutation; re-read authoritative status
  and consumers before persisting the completion receipt and beginning cleanup.
- Missing journals, missing checkpoint-node claims, incomplete publications,
  Failed/Committing snapshots and uncertain external RPC outcomes remain
  cleanup-pending. No historical object is rewritten or prefix-swept. The
  existing v5 snapshot remains read-only and outside this recovery subset.
- Sequence: first reproduce the missing-receipt cleanup failure; implement
  read-only evidence verification; cover corrupt/missing assets, wrong runtime
  and source bindings, changed status and concurrent consumers; run related
  package checks and isolated Linux tests on node-221; retain timing/evidence
  and explicitly report the remaining broader historical recovery work.
- Implemented this sealed-success subset. RED reproduced the missing receipt;
  recovery now verifies full archive/OCI/resolver bytes, both owned disk leases
  and the exact image before fresh uncached status/claim/consumer checks. An
  extra-resource lease test exposed premature receipt persistence; VerifyOwned
  now rejects anything except one exact source snapshot resource.
- Final local related regression: 140 top-level passes, seven top-level skips,
  104.595 seconds. Vet passed in 37.826 seconds; Linux build in 283.889 seconds;
  diff and targeted gofmt checks passed. Node-221: 125 passes, four opt-in skips,
  6.781 seconds, matching binary SHA-256. No shared-runtime mutation enabled.
- Independent read-only review found no blocking production defect in this
  subset. Final API Get/List failure injection is an optional coverage follow-up.
- Pod baselines contained the same original 50 identities/status/restarts. Two
  license DaemonSet Pods appeared after tests and disappeared by final check;
  task/container counts rose transiently by two per node and returned. Events
  and intermediate snapshots retained; not every runtime ID was attributable.
  Server stayed 2/2, images and containerd PIDs/restart counts unchanged.
- Storage recheck found no usable object-store endpoint/bucket/Secret. Existing
  ceph-msgr processes are kernel threads, not RGW evidence. Report/evidence in
  Obsidian stage 16. New code remains undeployed; all broader recovery, warm API
  and real restore acceptance work listed above remains outstanding.
