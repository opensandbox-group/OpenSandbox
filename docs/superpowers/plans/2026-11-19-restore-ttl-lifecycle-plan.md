# Restored sandbox TTL lifecycle implementation plan

> Execute inline with executing-plans, test-driven-development and verification-before-completion. No commit, deployment or runtime restart.

**Goal:** implement OSEP-0015 section 8 rule 9's ordinary TTL/renewal semantics for restored sandboxes without re-running a completed restore.
**Specification:** original OSEP-0015; approved local-storage/consumer design; existing BatchSandbox expireTime API.
**Architecture:** preserve the existing expiry timer when restore dispatch returns early. Before deleting an expired restore consumer, reread the authoritative CR, honor renewal/removal, and delete only the same UID/resourceVersion. Return immediately after accepted deletion so no executor can run on an expiring request.
**Constraints:** OpenSandbox only; preserve source/business Pods and server replicas; no containerd/Kata edits or deployment. S3/GCS, T2 and vsock deferred. Source-local artifacts and cross-node work remain separate; this plan does not substitute a singleton selector for the full affinity story.

## Review focus
1. Succeed/Failed restore terminals must retain TTL requeue without executor side effects or source-snapshot dependence.
2. Expiration may race renewal/removal, deletion, or UID replacement; stale reads must not delete the current consumer.
3. Pending poll uses the earlier TTL/restore delay, and deletion never executes restore in the same reconcile.
4. No source snapshot, unrelated sandbox or Pod may be deleted by expiry handling.
5. Private API manager watches must prove automatic expiry and renewal beyond the old deadline; production inventories must remain read-only.

## Tasks
- [x] RED unit tests at the real Reconcile entry for terminal TTL, Pending minimum, renewal/removal, expiry identity/preconditions, API errors and changed UID.
- [x] Implement expiry admission helper and preserve timers only on restore dispatch. Document lifecycle behavior and keep consumer cleanup fences.
- [x] GREEN focused tests, standard suite, vet and Linux Controller build.
- [x] Private API manager expiry/renewal checks on 221; full controller suite and before/after inventories.
- [x] Archive source/logs/timings and report in Obsidian, keeping original goal active.

## Ledger
Pre-flight: shared interface is Reconcile's existing DurationStore and restore terminal dispatch. Consumer deletion retains its existing finalizer/deadline/Pod ownership fence; no runtime capability bypass is introduced.
Ruling: multi-node affinity depends on cross-node artifact availability, which the approved local-storage design explicitly excludes for this phase. Record that original-design gap honestly and fix the demonstrated restore lifecycle defect first; do not count source-only placement as full affinity implementation.

Verified: RED 5 top-level failures (26.015s), GREEN 5 top-level/6 subcases (21.912s), standard Go 519 pass/28 top-level and 5 subcase skips (54.587s), vet (12.419s), Linux production controller build (25.212s), docs build (107.047s). Node 221 lifecycle 5 top-level/6 subcases passed (0.032s), independent API Controller suite 41 business scenarios plus BeforeSuite/AfterSuite passed (134.245s), no residual control-plane processes. No deployment or production writes. Stage 28 scenario count corrected from 39 records to 37 business scenarios, with old report/manifest preserved.
