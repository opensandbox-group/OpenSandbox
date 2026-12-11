---
title: Per-Claim Egress for BatchSandbox Pools
authors:
  - "@yangjj-iso"
creation-date: 2026-12-01
last-updated: 2026-12-12
status: draft
---

# OSEP-0041: Per-Claim Egress for BatchSandbox Pools

## Summary

Allow the Lifecycle Server to set the network policy and sidecar API credential of an individual claim against an operator-enabled BatchSandbox Pool. Provision the claim while network and workload admission are closed. Activate it only after the controller verifies the claim's policy and credential on the reserved Pod. This proposal addresses [#3230](https://github.com/opensandbox-group/OpenSandbox/issues/3230).

## Current behavior

The server refuses a create request that combines `extensions.poolRef` and `networkPolicy`. The provider's manifest path also refuses to generate that combination. In template mode the server generates a sidecar credential and stores it in workload metadata for endpoint proxying. A pre-created Pool Pod receives its environment from the Pool template, so a server annotation cannot update its sidecar. The Pool controller separately reserves Pods, records allocation and releases recycled capacity. None of these transitions currently proves the Pod is enforcing a claim-specific policy.

## Requirements

- Each successful claim has its own policy, management credential and immutable identity. State from a different allocation cannot authorize a policy read or change.
- The network starts in quarantine. Neither the API nor the allocator may admit user work, report the claim as Running or publish its endpoint before receiving current evidence from the reserved Pod.
- Warm Pods have only the connectivity needed for trusted bootstrap. The bootstrap policy, claim policy and credential are unavailable to the sandbox workload as configuration or credentials.
- Retry and restart preserve claim identity. An ambiguous or partially completed transition keeps admission closed. A stale release cannot reset or delete a replacement Pod.
- Existing Pool behavior remains available. The first release is opt-in, supports single-Pod claims in enforced sidecar mode and requires the Delete recycle strategy.

## Claim identity and authority

An opted-in Pool requires a valid operator-defined default claim policy. A create request supplies its initial policy through `networkPolicy` or receives an independent copy of that default. Both paths mint a fresh credential and use the same staged activation. If the selected policy is unavailable or invalid, admission stays closed.

Bind every operation to the namespace, Pool UID, BatchSandbox UID, Pod UID and a monotonically increasing allocation epoch. Use UID and resource version preconditions when publishing claim state and deleting a Pod. Pod names and addresses are routing hints. The controller must verify the current reservation before using either.

Store the initial requested policy and an operator-owned reference to the claim credential in durable claim state restricted by Kubernetes RBAC and owner references. Generate a high-entropy credential independently of the Pool template or the bootstrap identity and retain it across a retry of the same claim. Keep values out of public object status, log output, container arguments and metadata copied to workload Pods. The Lifecycle Server retrieves the value through the restricted management path when proxying policy operations to the current Pod. It verifies the active claim fence before using the value. Sidecar policy management authorizes only the active claim credential. Workloads cannot call the bootstrap management path, and a claim credential cannot authorize bootstrap or reset.

Use an authenticated controller-to-sidecar handoff on a protected management path to install the policy and credential. Authenticate the sidecar as the exact reserved Pod, and authenticate the controller as the claim authority. One candidate is a broker that verifies a Pod-bound service identity and supplies a one-use claim-scoped handoff to that sidecar. It needs a trust and reachability review for supported Kubernetes setups. A shared template token alone is insufficient. Pod environment is fixed when the Pod is created, so changing metadata cannot update the sidecar's credential.

## Allocation and cleanup

| Step | Required behavior |
| --- | --- |
| Warm | Start with an independently enforced network fence and a sidecar in bootstrap state. Sandbox workload execution, external endpoints and egress management for a claim remain closed. Controller status distinguishes warm capacity from a running claim. |
| Reserve | The Pool controller reserves one exact Pod for the BatchSandbox UID and records the epoch using a conditional update. The server durably records the policy and claim credential reference. Reconcile reads both records before staging. |
| Stage | The controller sends the tuple, expected policy revision and credential over the protected path. The sidecar installs the policy and credential under quarantine and acknowledges the exact tuple, configuration digest and policy revision. Repeated identical stages are idempotent. Reuse of a tuple with different configuration is rejected. |
| Activate | Read back a lost acknowledgement for the same tuple. Verify the active reservation and sidecar readiness, enable only the installed policy, then admit the workload and allow endpoint publication. The BatchSandbox may become Running only after these steps. |
| Recover | Sidecar restart closes workload egress until the current claim is authoritatively replayed. Controller restart rechecks the durable reservation and sidecar state. Missing or conflicting state quarantines the Pod and starts recovery through replacement rather than reusing uncertain capacity. |
| Release | Revoke endpoint and management access, reestablish quarantine, and invalidate the claim credential. Delete the exact Pod with a UID precondition. After that UID is gone, remove the claim credential and record. Warm replacement starts closed with a new Pod identity. |

The first release rejects Restart and Noop recycling for opted-in Pools. Reusing a Pod requires verified removal of all active credentials, policy and learned rules, previously admitted connections and guest state. Deleting the used Pod provides a boundary that an in-place sidecar reset alone cannot provide. Use the existing Delete strategy and keep the allocation occupied until deletion is observed.

Sidecar restarts must replay the latest acknowledged claim policy, including changes made via the public policy API. The existing policy read and update semantics remain on active claims. Define a durable, fenced policy writer and readback before enabling mutation through the Lifecycle Server. If the active policy cannot be determined after an uncertain write or restart, keep the network closed and retire the Pod. An initial-policy fallback could restore permissions the user already removed.

## Upgrade and test plan

A versioned Pool capability and operator-configured server allowlist permit the combined create request only when the CRDs, controller, Lifecycle Server and egress image implement the same contract. Use a separate opted-in Pool and pin components before migrating workload creation. Existing and opted-in Pools can coexist. An old controller or a mismatched egress image must fail provisioning safely. Roll back by draining opted-in claims and switching new requests to a legacy Pool or non-pooled template mode as appropriate.

- Server and admission tests cover explicit and omitted policies, an unavailable default, independent credentials, version skew, incompatible recycle modes, credentials absent from guest-visible metadata and wrong claim or namespace rejection.
- Controller tests cover concurrent claims, failed acknowledgement, duplicate reconcile, stale epochs, policy and Pod identity mismatch, Pod deletion and recreation with the same name, and loss of the claim during stage or activation.
- Egress tests cover management credential rotation and revocation, failed policy installation before activation, failure after policy update, crash and replay, and quarantine persistence across restart.
- In a real Kubernetes cluster, use a Pool of size one and two controlled receivers, A and B. Allow the first claim to reach only A and confirm that A records its marker. Release the claim and verify that the controller deletes the Pod before allocating a replacement with a different UID. Allow the second claim to reach only B. As soon as it reports Running, have its first workload send a fresh marker to A, then to B. Verify that A never records the second marker and B does.
- Verify that neither receiver sees traffic before activation or after revocation. Rotate the active claim's credential and verify that only the current credential can read or update its policy. Reject the previous claim's credential and keep partially initialized Pods out of circulation.
- Any future recycle mode that reuses a Pod must repeat the two-receiver test with the same Pod UID and a new allocation epoch.

## Review decisions

Confirm the fenced policy persistence and management handoff, the pre-activation workload and network gates, the versioned Pool capability, and the supported Kubernetes network and identity requirements before implementing the runtime contract.
