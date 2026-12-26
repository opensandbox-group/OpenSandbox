---
title: Runtime Prewarming for Native Kubernetes Pools
authors:
  - "@Aias00"
creation-date: 2026-12-16
last-updated: 2026-12-18
status: draft
---

# OSEP-0045: Runtime Prewarming for Native Kubernetes Pools

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Prototype results](#prototype-results)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Pool and claim contracts](#pool-and-claim-contracts)
  - [Allocation and activation](#allocation-and-activation)
  - [Credentials and endpoint access](#credentials-and-endpoint-access)
  - [Recovery and release](#recovery-and-release)
  - [Observability](#observability)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Allow an operator to start `execd` in each idle Pod of a named native Kubernetes `Pool` while keeping user commands disabled. A client claims a fixed template through the existing `extensions.poolRef` request. The controller binds the runtime to one `BatchSandbox` before the Server releases its endpoint, and the Pool deletes the Pod after that allocation ends.

## Motivation

A native Pool already saves Pod scheduling and image startup time. Today the [BatchSandbox provider](../server/opensandbox_server/services/k8s/batchsandbox_provider.py) submits a per-allocation `taskTemplate`. After allocation, the task executor starts `bootstrap.sh`, which starts `execd`. Pod readiness can precede both endpoint publication and the execution service listening. A client that arrives in this gap can pay another polling interval even for a very short command.

This matters for interactive workloads that use the same image and entrypoint but need a fresh identity, credentials and environment on every request. Starting the listener early moves work off the request path. Starting the user's entrypoint early would give it the wrong identity.

### Prototype results

A local prototype used the real Pool and BatchSandbox controllers, task executor, execd, lifecycle Server and Go SDK. The Server kept a single-process registry and used a Kubernetes port-forward to initialize the selected Pod. The production design below moves that responsibility to a controller and a Pod-local supervisor. The measured latencies apply only to the prototype. The implementation and raw samples are local experiments outside this proposal. An implementation PR should include a reproducible harness and sanitized per-request results.

Two independent single-node Kind clusters ran Kubernetes 1.34.3 on Linux ARM64. Each compared two full one-slot pools with 250m CPU and 512 MiB per sandbox, a fixed `sleep 300` entrypoint and a short foreground command that checked the sandbox ID and an allocation-specific variable. Each run alternated the order of 20 pairs, with one request at a time, a fresh Pod per allocation and default SDK polling. Timing starts at SDK create and excludes refill. All times are milliseconds.

| Run | Pool | SDK create P50 | Command completion event P50 | Method return P50 | Method return P95 |
| --- | --- | ---: | ---: | ---: | ---: |
| First | Ordinary | 234.61 | 235.59 | 436.40 | 464.64 |
| First | Prewarmed runtime | 56.68 | 57.63 | 258.79 | 275.78 |
| Repeat | Ordinary | 229.06 | 230.10 | 430.76 | 451.36 |
| Repeat | Prewarmed runtime | 53.33 | 54.25 | 255.16 | 266.37 |

In the first run, the median create HTTP response arrived later with prewarming (47.32 vs 27.95 ms). The ordinary pool incurred 14 endpoint retries and six Ping retries across 20 requests. The prewarmed pool incurred neither. Both still spent about 201 ms between command completion and SDK return. A separate experiment applying the foreground completion change from [PR #2767](https://github.com/opensandbox-group/OpenSandbox/pull/2767) to both arms reduced prewarmed return P50 to 61.83 and 59.43 ms. That client change is independent of this proposal.

The prototype forked from [0605c54bb](https://github.com/opensandbox-group/OpenSandbox/commit/0605c54bb) before [PR #3824](https://github.com/opensandbox-group/OpenSandbox/pull/3824) merged. Rebenchmark against current main before enabling the feature. These trials did not measure sustained traffic, multi-node placement, gVisor or control-plane failover.

### Goals

- Let unchanged SDKs claim a compatible runtime through a named Pool.
- Exclude uninitialized runtimes from user traffic and permit at most one successful binding per Pod lifetime.
- Let another Server replica resolve the same active endpoint and let a new controller leader recover or retire an interrupted claim.
- Reduce time to the first verified command result without increasing the default client polling rate.

### Non-Goals

- Reusing a Pod after it has run user code, restoring snapshots, or keeping a customer's application running across allocations.
- Supporting arbitrary entrypoints, multi-replica claims, wildcard pool selection, or pause and resume in the first version.
- Changing Docker, Fast Sandbox, Agent Sandbox, OpenKruise or SDK client pools.

## Requirements

1. Ordinary Pools retain the existing task, authentication and recycling behavior. Reject incompatible requests before allocation.
2. Pool capacity must distinguish a healthy, gated listener from a runtime authorized to serve a particular user.
3. Only the trusted control plane can authorize the first binding. The sandbox credential cannot initialize a runtime, control the task executor or rotate the binding.
4. No retry may transfer an allocation to a different Pod or cause a second entrypoint launch. A timeout alone is insufficient evidence that startup failed.
5. Deletion, release and expiration take precedence over activation. An uncertain or partially initialized Pod must never return to idle capacity.

## Proposal

Introduce an opt-in runtime prewarming mode on the native `sandbox.opensandbox.io` Pool. The Pool controller prepares the runtime before a claim. The BatchSandbox controller verifies the assignment and drives activation. The Server validates requests, issues per-allocation credentials and waits for an authenticated activation receipt. The SDK continues its normal endpoint lookup and health checks.

```text
Before demand   Pool controller -> task executor -> gated execd
Create          SDK -> Server -> BatchSandbox referencing the named Pool
Allocate        Pool controller -> reserve one prepared Pod for the claim UID
Activate        BatchSandbox controller -> task executor -> local /internal/init
Confirm         task executor -> authenticated receipt -> BatchSandbox status
Serve           Server -> authorized endpoint -> SDK Ping and command
Release         controller -> revoke routing -> delete Pod -> replenish
```

### Notes/Constraints/Caveats

[OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md) describes local runtime initialization for Fast Sandbox. Here the Pod-local supervisor owns the last hop. The Server does not call an address supplied by a user or require a public route to initialize a sandbox. [OSEP-0038](0038-openkruise-agents-workload-provider.md) describes a different provider that can prewarm an application and start execd after the claim. This proposal prewarms execd and defers the application.

### Risks and Mitigations

| Risk | Required mitigation |
| --- | --- |
| A stale informer or a reused IP directs work to a replacement Pod | Authenticate the target Pod identity and compare live UIDs before binding and before publishing the result. |
| A tenant obtains a management credential | Keep control credentials outside the workload's filesystem, environment and process visibility. Enforce authorization on loopback too. |
| A controller dies between two writes | Use conditional writes and an immutable reservation. Resolve ambiguous outcomes from durable state and the supervisor's receipt. |
| Idle runtimes consume memory and slow refill | Bound the pool with its existing capacity policy. Measure idle cost, sustainable refill and time spent waiting for a free slot. |

## Design Details

### Pool and claim contracts

The following fields are proposed for review. They are absent from current releases.

| Resource | Proposed field | Meaning |
| --- | --- | --- |
| Pool | `spec.runtimePrewarm` | Optional, immutable block containing a fixed entrypoint, an allowlist of claim environment names and the authorized tenant identity when tenancy is enabled. Absence selects today's behavior. |
| BatchSandbox | `spec.runtimeClaim` | Immutable request with the Pool UID, template revision, allocation nonce, execd verifier, a payload-required bit and activation deadline. Mutually exclusive with `taskTemplate` and shard task patches. |
| BatchSandbox | `status.runtimeBinding` | Controller-owned phase, observed claim UID, Pod name and UID, runtime instance ID, allocation nonce, revision, optional payload Secret UID and bounded failure reason. |

Use a dedicated operator-created Pool with `recycleStrategy.type: Delete`, Pod restart policy `Never`, a compatible executor and an authenticated control channel. Exclude these Pools from `poolRef: "*"` and ordinary task assignment. Admission must reject a normal task targeting a prewarmed Pool and a runtime claim targeting an ordinary Pool, including direct CR submissions. Validate the resolved Pool UID again during scheduling.

Only the trusted Server may submit runtime claims. The controller alone writes reservations and binding status. Reject tenant attempts to set or mutate those fields, forge a Pool owner reference or change the tenant identity.

The Server resolves the named Pool in the authenticated namespace. In [shared namespaces](../server/opensandbox_server/services/k8s/workload_access.py), require a single operator-approved tenant per prewarmed Pool. The Server stamps the claim from its authenticated context. Both the Server and the controller must verify that identity against the Pool, including during recovery. Reject missing or mismatched identities when tenancy is enabled and hide unauthorized resources using the existing 404 behavior. Recheck ownership on every endpoint lookup.

Compare the complete requested argv with the fixed argv. Resolve an omitted entrypoint to the [current Pool default](../specs/sandbox-lifecycle.yml) of `["tail", "-f", "/dev/null"]` before comparing. Reject mismatches, reserved runtime variables, disallowed environment names, conflicting image or resource overrides, and unsupported capabilities with HTTP 400. Retain existing Pool restrictions on snapshots, volumes, platform, per-request network policy, credential proxy and lifecycle hooks. Reject requests for unsupported isolation or secure access rather than dropping them. Start with direct execd access only. Reject unsupported routing and lifecycle operations explicitly.

A named Pool retains its current acquisition timeout and capacity errors. The existing [allocation annotation](../kubernetes/internal/controller/apis.go) records Pod names, a Pool reference and the observed generation. Keep its format and add the UID checks described below. The Server omits the ordinary `taskTemplate` for this mode only, so the task scheduler cannot replace the reserved task during recovery. The controller must reject any attempt to mix the two launch paths.

### Allocation and activation

Use one immutable allocation nonce across retries. A binding is identified by namespace, tenant, Pool UID, template revision, BatchSandbox UID, allocation nonce, Pod UID and runtime instance ID. A name, Pod IP or `metadata.generation` alone cannot identify it. Renewing `spec.expireTime` can advance the Kubernetes generation without changing the binding. Use a fixed runtime generation of `1` for this single-use process. Reject changes to launch inputs after admission.

Follow the existing [idle-only rollout strategy](../kubernetes/internal/controller/pool_update.go). A new desired Pool revision excludes stale idle Pods from new reservations. A claim still waiting for its old revision fails if that revision is no longer available. Reserved and active claims retain their pinned revision. A normal template rollout must not terminate them. Verify the actual bound Pod against its pinned revision throughout its lifetime.

The controller moves the claim through `Pending → Reserved → Activating → Active → Releasing`. A failure before or during use leads to `Releasing` with a recorded reason. Only the controller may commit a transition, using the current resource version. On a conflict it reloads both objects and checks the full identity before proceeding. The ordinary Pod-ready phase must not override a pending, failed or releasing binding.

1. **Prepare.** The supervisor starts a single gated execd task for the Pod lifetime. Each instance gets a fresh bootstrap credential. The controller counts it as idle only after verifying the expected revision and supervisor identity, listener liveness and uninitialized state. The ordinary task routes must be inaccessible to user code. No user command, environment or lifecycle hook runs during preparation.
2. **Reserve.** The allocator first installs cleanup protection on the claim. It conditionally records the claim UID and nonce in a controller-owned reservation annotation on the idle Pod using its UID and resource version. Exclude every reserved Pod from the free set, including during allocator recovery. Only one reservation can win. Before sending any binding, persist the winning Pod identity in the claim with a conditional update, and confirm that the existing allocation annotation names the same Pod. If two Pods were tentatively reserved for one claim, retire the loser. An orphan reservation never makes a Pod eligible for a second claim.
3. **Bind.** Re-read the reservation, Pool and claim. Check tenant, revision, deletion, expiration and both release annotations. The controller sends the immutable binding to the authenticated supervisor. The supervisor checks its own Pod and runtime identity and accepts one allocation. It calls `POST /internal/init` on the pinned local execd with `entrypointPolicy=restart`, a distinct user token hash and the allowed environment. Use [execd init mode](0018-execd-as-sandbox-init.md) so the fixed entrypoint starts under the new identity. Forbid runtime preservation.
4. **Confirm.** The supervisor verifies a successful init acknowledgement and matching local readiness. It returns an authenticated receipt covering the complete binding identity, the applied user verifier and the immutable payload UID. This requires a private receipt query on the supervisor, independent of the public readiness probe. A public `/ping` or `/ready` response alone cannot authorize publication. Recheck the live reservation, deadline and claim UID before committing `Active`. A late response after revocation cannot reopen the claim.
5. **Serve.** Only an active, matching binding permits the Server to report Running or return an endpoint. Apply this check to create, get, list, endpoint, proxy and ingress paths. Suppress the controller's ordinary Pod-ready endpoint publication for runtime claims. The supervisor reports entrypoint exit and startup failure to the controller, which clears access and propagates the corresponding completed or failed state. A lost supervisor blocks new endpoint issuance until the controller verifies the binding again.

The reservation and claim writes are separate Kubernetes operations. The supervisor must reject a stale activation after it has accepted a revoke for the same binding. A race can still start a process before revocation arrives. In that case suppress publication and destroy the Pod. This design cannot promise exactly-once external effects of an application that has already started.

### Credentials and endpoint access

Use three separate authorities. Require mutual TLS between the controller and the supervisor, a workload identity tied to the Pod UID and a controller-only authorization policy. The supervisor must run outside the user process's privilege boundary. Keep task management and initialization routes off the user-facing network, including proxy aliases and arbitrary port requests. The supervisor holds the unique bootstrap secret and gives execd only its verifier. After one successful initialization, reject all further init requests, including those authenticated by a valid sandbox token. A restart with a new instance ID invalidates the slot. Never restart a bound runtime with the old bootstrap secret.

Reuse the [Server token manager](../server/opensandbox_server/services/execd_auth.py) for the user credential. Persist only the qualified verifier with key ID and random nonce. A Server replica with the shared key ring can rederive and verify the raw token after checking ownership. Retain old signing keys until the last dependent claim expires. Fail closed on unknown keys. The init payload carries only the two-part SHA-256 digest.

Store approved environment values in a short-lived, immutable, namespace-local Secret when needed. After the API server assigns the claim UID, the Server creates the Secret under a deterministic name derived from that UID, with the claim as owner. Only the Server may create it. If the claim requires a payload, the controller verifies the namespace, owner UID, immutable flag and allowed keys, then pins the Secret UID in the reservation transition. A missing required Secret blocks activation and replacement of a pinned Secret fails the claim. Never mount it into the user Pod. Remove it after confirmation or cleanup. Protect reads with RBAC and encryption at rest. Keep secrets and environment values out of logs, events, status and metrics. An incomplete claim times out without dispatch.

### Recovery and release

| Observed state | Reconciliation action |
| --- | --- |
| No reservation, deadline still valid | Continue through the existing Pool allocation queue. |
| Reservation exists but claim persistence is incomplete | Finish the same selection only if both live identities still agree. Otherwise retire the reserved Pod. |
| Init sent, response lost or leadership changed | Ask the same authenticated supervisor for its receipt. Accept an exact match. If the outcome is unknown, retire the Pod. Never replay a possibly executed entrypoint. |
| Explicit rejection or failed startup | Mark failed, revoke access, delete the Pod and replenish. Do not fall back to an ordinary task on that Pod. |
| Active claim after Server restart | Reconstruct from the durable binding and key ring. Revalidate identity and expiration before returning credentials. |
| Delete, expiry, cancellation, lost Pod, bound Pod revision mismatch or identity mismatch | Deny access, conditionally retire the original allocation and complete cleanup without adopting a replacement. |

Before dispatch, enforce the earlier of the activation deadline and the current sandbox expiry. After activation only the current expiry applies. The activation deadline must fit within the create timeout. For a canceled or disconnected create, settle any in-flight write and roll back only the UID the Server created. If the create response was lost, reconcile by the original nonce and ownership or leave cleanup to the deadline. Never delete an unverified object by name. Different client POST requests retain current API semantics.

The controller owns cleanup even if the creating Server disappears. Require a finite TTL at admission so a lost response after activation cannot strand an unbounded allocation. Mark the binding as releasing, withdraw routing, stop the runtime, and delete the exact Pod with a UID precondition. Existing clients may retain a direct address and token until the listener stops. Do not rely on removing an annotation to revoke them. Hold the allocation finalizer until the old runtime is confirmed gone or independently fenced. If Kubernetes removes the Pod object before termination can be verified, retain the reservation identity in the claim for reconciliation. Node loss requires fencing before claiming revocation. Use a fresh Pod to refill capacity. Preserve ordinary TTL and [renewal](0009-auto-renew-sandbox-on-ingress-access.md) without changing the allocation nonce.

### Observability

Separate idle capacity, reservations, activation attempts, confirmed bindings, failures and retirement. Measure allocation wait, authenticated init, confirmation, refill, endpoint attempts, Ping attempts, first command completion and SDK method return. Use a bounded set of outcomes. Do not label time series with sandbox IDs, UIDs or nonces. Report idle CPU and memory alongside latency and throughput.

## Test Plan

- Unit and race tests must cover mismatched owner, Pod IP reuse, conflicting claims, malformed verifiers, duplicate init, expiry during activation, allowed renewals and cancellation during object creation. Assert that no failed or stale binding releases credentials.
- Use envtest to interleave reservation writes and controller failover. Restart after each durable transition, including between a successful init and receipt persistence. Check that a new leader either recovers the exact binding or retires it.
- Run Kind with multiple Server replicas, actual task executors and real SDK calls. Verify cross-tenant denial in a shared namespace and roll out a new template while a claim is active. Create through one replica, reconnect through another, rotate signing keys, delete and recreate the same name, and test an untrusted in-Pod process against management routes. Verify exact command output, exit code, a single entrypoint launch and deletion of the old Pod.
- Repeat with gVisor on multiple nodes. Compare ordinary and prewarmed Pools at equal capacity with the same SDK version and template. Report P50, P95 and P99, sample sizes, failure rate, retries, saturation, refill cost and pool misses under both bursts and sustained traffic. Require repeatable median improvement without a material tail or failure-rate regression before expanding rollout. Publish client changes separately.

## Drawbacks

Idle listeners cost resources. A durable reservation, authenticated receipt and extra Kubernetes writes can erase the latency gain on busy clusters. Fixed templates reduce flexibility, and a conservative recovery policy sacrifices capacity during partitions.

## Alternatives

- [SDK client pools](0005-client-side-sandbox-pool.md) already offer fast acquisition for clients that can maintain a buffer of live sandbox IDs. They have different ownership, quota and TTL semantics.
- Shorter endpoint polling requires fewer platform changes. It can increase probe traffic or move the wait to Ping while execd starts.
- A Server-local slot registry was sufficient for the prototype. Losing that process also loses its control connections and allocation knowledge.
- Rebinding a used runtime would save more startup work but requires proving that no user state survives. Delete-only recycling keeps that problem out of the first version.

## Infrastructure Needed

Use existing Kubernetes controllers, admission validation, an authenticated supervisor transport, a shared Server signing key ring and namespace-scoped permissions for claim payloads. The design does not require a separate distributed lock service. The test matrix needs a disposable multi-node cluster and an isolated runtime class.

## Upgrade & Migration Strategy

1. Ship the additive CRD schemas, generated clients, validation, Helm and Kustomize output first. Install admission safeguards and upgrade all controllers, supervisors, execd binaries, Servers and routing components with the feature disabled. An older reader must never interpret a gated Pod as a usable sandbox.
2. Enable only in a dedicated namespace after verifying component capabilities, credential isolation and delete-only recycling. Create a new named Pool, leave existing Pools unchanged and keep wildcard allocation separate. Update the [lifecycle specification](../specs/sandbox-lifecycle.yml) and SDK compatibility tests before exposing the mode.
3. To roll back, stop admitting new claims, keep the upgraded reconcilers and signing keys available, drain active claims, and verify that all reservations, Pods, payloads and finalizers have been removed. Only then downgrade binaries or schemas. Never convert a live prewarmed Pool in place.
