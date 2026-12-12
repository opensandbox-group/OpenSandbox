---
title: Bind egress policy and credentials before pooled task start
creation-date: 2026-12-04
last-updated: 2026-12-04
status: experimental
---

# Bind egress policy and credentials before pooled task start

## Summary

Bind one claim's network policy and credential to an opted-in pool pod before task scheduling. Related issue: #3230. In pool mode, protected APIs require a nonempty token and a bound claim.

## Motivation

Pre-created sidecars cannot receive claim-specific environment variables. Sharing the pool startup token between tenants breaks credential isolation.

### Goals

Authenticated binding, old-token rejection before success, policy-before-task ordering, and safe retry after an uncertain reply.

### Non-Goals

Recycled-pod claims, forward mode, credential-proxy pools, new cluster-wide Secret permissions and durable binding across process restart.

## Proposal

### User Stories

A gateway creates a pooled sandbox with a default-deny policy and a fresh private credential. No task starts until the sidecar acknowledges that binding.

### API Changes

Opt-in `OPENSANDBOX_EGRESS_POOL=true` enables authenticated `PUT /claim` with claim UID, token and networkPolicy. The server accepts pool networkPolicy and optional `extensions.poolEgressToken`. Pool mode requires a nonempty token and a bound claim for protected API access.

### Annotation / Label Contract Changes

Add `sandbox.opensandbox.io/claim-network-policy` on BatchSandbox; reuse `opensandbox.io/egress-auth-token`. All readers and writers are updated in this patch. No CRD shape or allocation annotation changes.

### Implementation Details

The controller binds before constructing the task scheduler. It first tries the new credential to reconcile an earlier success, and tries the bootstrap credential only after a definitive 401. The sidecar serializes binding against policy/vault API handlers and accepts only identical retries after binding. Pools must explicitly use Delete recycling and Never restart policy. A namespace Role may grant uncached get on only the named bootstrap Secret.

### Risks and Mitigations

Internal HTTP remains confidential only within the trusted, restricted cluster network. Keep annotation readers restricted. Missing permissions, policy application failures and transport ambiguity prevent task start. No recycling means prior claim credentials cannot survive into a new tenant's pod. Process restart requires rebinding; non-restarting pods are enforced.

## Alternatives

Restarting sidecars per claim adds workload disruption. Updating Pod environment does not change running processes. A general recycle/epoch protocol would be a larger change.

## Upgrade Strategy

Upgrade server, controller and egress together before opting in. Existing pools remain outside claim mode. Configure a nonempty bootstrap token before enabling pool mode.

## Test Plan

Go tests cover rotation, missing/empty/old tokens, policy binding and conflicting retries. Controller tests cover missing credentials/policy, redirect rejection and lifecycle constraints. Python tests cover pool-policy acceptance and token validation/custody. Cluster ordering, process loss and release isolation require live acceptance before deployment.

## Implementation History

2026-12-04: local experimental implementation; not published or deployed.
