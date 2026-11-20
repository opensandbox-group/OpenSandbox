# Node runtime heartbeat and restore gate implementation plan

> Required skills: executing-plans, test-driven-development, verification-before-completion. Execute inline in the existing worktree; no commit/push/deploy or runtime restart.

**Goal:** Implement OSEP-0015 sections 10 and 12's fresh measured node-runtime hard gate before restore Pod creation, activation and endpoint publication.
**Architecture:** The agent periodically measures its allowlisted runtime and publishes a namespaced coordination Lease tied to its live Pod and node UID. The restore executor uses uncached Node/RuntimeClass/Lease/Pod reads and whole-fingerprint equality. Node-local artifact placement remains mandatory; cross-node distribution and Warm soft preference remain separate original-scope work.
**Stack:** existing Go/controller-runtime/Kubernetes coordination APIs; no dependency or new CRD.
**Specification:** oseps/0015-kata-vm-snapshot-pause-resume.md sections 10,12; docs/superpowers/specs/2026-11-16-osep-0015-full-implementation-design.md; approved 2026-11-18 local-warm-cleanup design.

## Constraints and decisions

- Fixed heartbeat TTL 5 minutes, renewal every minute; measurement start time is the conservative freshness timestamp. Never extend freshness using only declared inputs or a failed measurement.
- Node-runtime records use one deterministic Lease per node UID and RuntimeClass in the agent namespace. Require exact ownership/type/node/class/hash, fixed lease duration and Pod owner reference. An existing foreign record cannot be overwritten.
- Owner replacement requires authoritative proof that the old Pod disappeared or is terminating; a live competing reporter retains its record. API failures cannot stand in for NotFound.
- The writer and reader require a live matching Agent Pod and node identity; Ready node, pool membership and RuntimeClass handler checks form candidate admission. Missing/future/expired/incompatible evidence gives RUNTIME_INCOMPATIBLE; uncertain API reads retry.
- Production executor always defaults to the real gate; an injectable verifier is only an external boundary for existing lifecycle tests, like the existing health probe seam.
- Add rollout documentation: grant scoped Lease permissions and publish fresh records before deploying the gated controller. No Node patch permission, business Pod mutation, runtime rebuild or restart.
- New runtimeClass/Node reads are uncached. Namespaced agent source watches cannot accidentally hide its own deployment Pod.
- Preserve source-node-only restore. Do not claim multiple-node preference or real Guest acceptance from this change.
- Reports in Obsidian separate local, node component, actual API/deployment and real Guest evidence.

## File responsibilities

- kubernetes/internal/noderuntime/: fingerprint validation/hash, Lease identity/schema, authoritative candidate reader and reporter.
- kubernetes/internal/checkpoint-agent/fingerprint.go: delegate shared validation without changing existing callers.
- kubernetes/cmd/checkpoint-agent/main.go: register reporter using existing strict node measurement; downward API owner identity.
- kubernetes/internal/controller/restore_executor.go: default hard gate at creation, activation, post-health boundary; stable incompatible failure.
- kubernetes/cmd/controller/main.go: reader namespace aligned with POD_NAMESPACE; no production bypass flag.
- agent Helm template/RBAC and controller RBAC: namespace-scoped Lease publication, read-only node/runtimeclass/owner reads, Lease reader.
- docs/kubernetes/vm-snapshot-operations.md: schema/TTL/rollout/failure behavior.
- package, lifecycle and chart tests: ownership, expiry, measurement/reader errors and late gate changes.

## Review Focus

1. A restarted or deleted node must not inherit an old node UID's fresh heartbeat.
2. A measurement or API error must never refresh trusted compatibility evidence or authorize another owner's deletion.
3. Loss of heartbeat during Pod activation or execd health must block activation/endpoint publication.
4. Conflicting Agent Pods, changed RuntimeClass handler and stale caches must not create false compatibility.
5. The production wiring and RBAC must use the same namespace while preserving namespaced source watches.

## Task 1: Runtime info producer and reader

- [x] Write RED tests for exact measured equality, five-minute/future boundaries, UID/Pod/handler ownership, invalid or foreign record, measurement failure, CAS/owner replacement and API errors.
- [x] Observe RED with go test ./internal/noderuntime ./internal/controller -run 'TestNodeRuntime|TestRestoreRuntimeHeartbeat' -count=1 -json.
- [x] Implement shared fingerprint validation, deterministic Lease record/reader and reporter. Separate read-only candidate verification from publication. Preserve another reporter's active record.
- [x] Run targeted tests and related Agent tests; no runtime writes are allowed in heartbeat publication.

## Task 2: Restore gate and rollout wiring

- [x] Write RED executor tests for missing/incompatible heartbeat before create, expiry before activation, late disappearance during health and reader failure; valid record permits existing gated Pod lifecycle.
- [x] Default executor to authoritative runtime info reader; inject a narrow verifier in old unrelated lifecycle fixtures. Register production reporter and align namespace/owner identity in chart.
- [x] Add chart behavior tests for Lease/Node/Pod permissions and downward API identity. Generate RBAC and verify no Node patch access.
- [x] Run standard Go, vet, Linux builds, chart rendering, docs build.

## Task 3: Node evidence and remaining scope

- [x] Run NodeRuntime and related Agent/controller components on 221 with before/after Pod/runtime inventories.
- [x] If actual API acceptance is performed, use new test-owned namespaces/resources only and report separately; do not modify production Node labels or owner Pods to construct evidence.
- [x] Archive source/logs/timings/hashes, report results and remaining original design items in Obsidian.
- [x] Keep original goal and warm recovery/deployment work active. Independent review occurs once at the end of the complete implementation plan, not per component.

## Ledger

Ruling: the original approved design specifies NodeRuntimeInfo semantics and permits node annotations as an example, without requiring that storage shape. Use dedicated namespaced Lease records instead of patching shared Node metadata; preserve node/pod UID and complete fingerprint binding. This is an implementation choice within the authorized heartbeat feature, not a reduction of its compatibility or TTL requirements. Cost if wrong: stale admission after node/runtime replacement; tests cover each ownership and freshness boundary.

Task 1: complete — RED missing producer/reader, GREEN 5 top-level tests (25.543 s). Measured evidence uses complete validation and exact authoritative ownership; no runtime mutation.
Task 2: complete — restore RED demonstrated absent/stale evidence still created Pods and lost health evidence still published success; GREEN 4 restore groups, plus 1 reporter identity group and 22 chart tests. Production watcher uses strict existing measurement; controller defaults to real reader at all three boundaries.
Ruling: Windows OCI fixture rename Access denied was retained as a failed run, with no production workaround. Use a shorter task-only temp root under the repository; another run exposed the pre-existing 100 ms deadline fixture timing window. Capture the admission clock before fixture construction so that this test consistently exercises expiry during metadata initialization, not initial timeout cleanup. Production clocks/timeouts are unchanged. Final standard suite: 514 top-level pass, exit 0 (59.933 s); deadline diagnostic/final 5/5 each.
Ruling: controller-gen does not consume the new type-attached RBAC marker in this setup. Move it to the existing reconciler RBAC declaration block and generate only the affected controller package; generated Role and Helm both include RuntimeClass get, with no Node mutation permission. Initial generator failure and final success remain in evidence.
Task 3: verification complete; archive in progress — 221 component/private-API run exit 0: NodeRuntime 6 pass, Agent 190 pass/6 opt-in skip, restore 28 pass. Final controller binary restore checks pass; full controller envtest job job-mwmry1ts-f6dd exited 0, 39/39 scenarios, 111.128 s, no residual control-plane processes. Cluster inventories retain original 50 Pods, Server 2/2 and controller 1/1.

Task 3: complete — source/log/timing archive and report under Obsidian stage 28, manifest verified after writing. Private API test includes actual Lease creation/renewal, resourceVersion conflict, delete precondition and owned invalidation. Node input measurements remain typed test inputs; no production reporter deployment or Guest acceptance is claimed.
Lifecycle: 07:46:00–07:54:28 CST original 50 Pods identical; server 2/2, controller 1/1 and image references unchanged. Final 219 tasks 43/containers 58 versus 43/57: added sandbox container is positively labeled default/daemonset-license-1795045991469-mh7js, created 07:53:12; no deletion attempted. Final 221 tasks 45/containers 69 match baseline. Runtime PIDs/NRestarts unchanged. Earlier 221 +2/+2 correlated with periodic license events; individual vanished IDs were not positively attributed.
Original goal remains active: production reporter/controller rollout and API/CR acceptance, cross-node distribution/scheduling preference, older ambiguous warm effects and end-of-plan independent review remain. S3/GCS, T2 and vsock remain explicitly deferred. No commit/push/runtime deployment/restart or business Pod operation.
