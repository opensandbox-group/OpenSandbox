# Node rollout preflight plan

Execute the approved OSEP-0015 deployment gate inline. Stage 29 made progress: TTL scheduling and renewal CAS fixed; local and independent API verification passed. Preserve the complete goal.

## Scope
Read actual node runtime measurement using current deployed Agent inputs before preparing any rollout. T2/vsock runtime execution stays deferred. No runtime source/config changes, restart, rebuild or deployment. No production CR/Pod writes at this preparation step. Prepare OpenSandbox deployment and rollback differences only after preflight succeeds.

## Review focus
- Real CRI, physical CPU, complete fingerprint and file/BOM equality; declarations cannot replace measured evidence.
- Preserve existing node/namespace scope and host mounts.
- Collector must not start runtime tasks or alter historical assets.
- Readiness/admission failure stops rollout; preserve Server replicas, source and business Pods.

## Tasks
- [ ] Add opt-in node preflight and run against current 221 deployment inputs, retaining negative evidence.
- [ ] Diagnose OpenSandbox input/implementation mismatch, fix with focused verification, preserve compatibility gates.
- [ ] Prepare versioned component artifacts and deployment/rollback differences after measurement succeeds.
- [ ] Record actual result, time, lifecycle and outstanding conditions in Obsidian.

## Ledger
Ruling: Measure the shared production path against real assets; a failed preflight blocks rollout and is never relabeled as readiness.

Actual node preflight: current deployment declares containerd version github.com/containerd/containerd/v2 60eef96af; live CRI Version returns 60eef96af. New measurement correctly rejects this mismatch. Next action: validate a candidate override equal to live CRI, retaining strict comparison and without modifying deployment.

Real node candidate result: exact CRI version override passed full measured fingerprint/BOM checks in 1.767s (current inputs failed in 0.916s). Found and fixed Helm Controller POD_NAMESPACE injection; 2 focused tests with 2 default subcases RED to GREEN; all 24 Helm tests passed. Existing Node 221 lacks opensandbox.io/runtime pool label; candidate includes a UID/label-map guarded addition after successful runtime preflight. Candidate OCI images are constructed from existing local image content with one binary layer, imported without unpack, and read back for exact binary digest and 0755 mode. Failed BuildKit/CLI attempts retained; no runtime rebuild or registry push.
