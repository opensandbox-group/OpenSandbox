---
title: Bounded backfill for waiting Pool gangs
authors:
  - "@shaojunying"
creation-date: 2026-12-22
last-updated: 2026-12-22
status: draft
---

# OSEP-0055: Bounded backfill for waiting Pool gangs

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

Let a Pool operator limit how long smaller requests can keep passing a waiting gang. After a grace period, give the oldest eligible gang a short window to gather ready Pods. Resume normal packing when the window ends, even if the gang could not start.

This is a follow-up to [the minimum initial allocation discussion](https://github.com/opensandbox-group/OpenSandbox/issues/3839) and [the proposed allocator change](https://github.com/opensandbox-group/OpenSandbox/pull/3932). It depends on agreement on that contract. It does not propose a competing implementation of minimum allocation.

## Motivation

A four-Pod Pool has one busy Pod. A new request needs all four Pods to start. A stream of one-Pod jobs can keep finding room. Every individual admission is useful, but the Pool may never be empty at a scheduling boundary. Scaling cannot help when the Pool is already at its limit.

Here is a deterministic example. Release completed jobs before each scheduling pass. Within a pass use arrival order, breaking ties in table order. A job starting at tick 0 with duration 3 releases at tick 3.

| Job | Arrival | Pods required together | Duration |
| --- | --- | --- | --- |
| Seed | 0 | 1 | 3 |
| Gang | 0 | 4 | 2 |
| Seven small jobs | One per tick from 0 through 6 | 1 each | 2 each |

With unrestricted backfill the gang starts at tick 8. With a grace period of two ticks and a two-tick gathering window, the Pool holds off new admissions at tick 2. The seed and the last running small job finish at tick 3, so the gang starts then. The small job that arrived at tick 2 now waits three ticks. Both schedules consume 25 Pod-ticks through the end of tick 9. These are discrete scheduling examples, not measurements from a cluster.

### Goals

- Give an eligible waiting gang a predictable opportunity to start.
- Bound the time spent withholding idle capacity when workers cannot become ready.
- Preserve existing assignments, release processing and scale demand.

### Non-Goals

- Preemption, cross-Pool fairness, or a maximum start latency guarantee.
- A durable reservation of named Pods, or changes to the task executor.
- Changing the initial allocation semantics under discussion in #3839.

## Requirements

The default must leave current scheduling order and behavior unchanged. The policy applies only to new allocations in a single Pool. A controller restart must not restart a wait timer or create a lease. An impossible request must not block other admissions.

## Proposal

Add an optional Pool policy, provisionally named `spec.gangBackfill`, with two required positive integer fields, `graceSeconds` and `windowSeconds`. Reject zero, negative and overflowing durations. A missing policy disables the feature. Only the Pool operator chooses the time limits.

Use the initial allocation threshold agreed for BatchSandbox. For the purposes of this proposal, take the smaller of the requested replicas and the configured minimum. Exclude deleting objects, already allocated requests, zero demand, thresholds below two and thresholds above the current `spec.capacitySpec.poolMax` from consideration as a window owner.

### Notes/Constraints/Caveats

Use BatchSandbox creation time as an observable approximation of queue age. A previously allocated object returning to zero may qualify immediately. This trade-off avoids storing a new clock across controller restarts. A later revision could instead track continuous eligibility if that distinction proves important.

### Risks and Mitigations

An unhealthy Pod or a long-running job can keep a gang from starting indefinitely. Limit each hold to one window and restore backfill for a full grace interval before the same owner can hold again. An older eligible request remains the sole candidate even during its grace interval. Otherwise a sequence of younger windows could suppress backfill continuously. Owner turnover can still cause consecutive holds, so expose the owner and next transition in debug logs and allow operators to disable the policy.

## Design Details

1. In [the allocator](../kubernetes/internal/controller/allocator.go), take one clock sample and select the oldest eligible candidate by creation timestamp, then UID. Do this after allocation recovery and filtering available Pods. Do not use map iteration order. Treat future timestamps as age zero.
2. For that candidate compute the phase as age modulo the sum of grace and window. During grace, use the underlying scheduler unchanged. During a window, serve supplements to already running allocations first, preserving their order. Always carry forward releases, including orphan cleanup. A Pod requested for release is not immediately available.
3. If enough ready Pods remain, offer the candidate its normal initial allocation first, then let the scheduler pack the others. Otherwise defer all new admissions for this pass. Idle Pods stay unassigned in the Pool. No speculative ownership is written to the allocation store.
4. Count each unmet supplement exactly once, including deferred requests. Feed the normal action to [the Pool controller](../kubernetes/internal/controller/pool_controller.go). Existing buffer, scale pacing, maximum capacity and deletion rules still apply.
5. Reconcile at the next phase boundary or earlier on normal events. Combine this deadline with any earlier scheduled requeue. Recompute eligibility each time, including after cancellation, a Pool limit change or recovery. If the selected owner disappears, discard its deadline and re-evaluate the current queue.

Record a bounded reason such as `waiting`, `admitted` or `window_expired` along with idle count and threshold. Keep object identifiers out of metric labels.

## Test Plan

- Run the table above with a fake clock and assert both start times and the additional wait for small jobs. Permute the input list while keeping timestamps and UIDs fixed to check owner selection.
- Keep one Pod unavailable past the end of the window. Check that a small job starts at expiry without an intervening Pod event. Restart the controller mid-window and check that the deadline is unchanged.
- Lower the maximum below the threshold, delete the owner, and recreate a same-named object with a new UID. Verify that no prior hold survives.
- Include a running allocation needing a replacement, a terminating sandbox and orphaned Pods. Check releases, no duplicate assignment, and conservation of allocated plus unmet demand.
- With the policy absent, compare allocator actions against the existing scheduler for the same ordered input. Run controller integration tests with simultaneous scale-up and delayed readiness before enabling the option in a real Pool.

## Drawbacks

A hold trades immediate utilization and small-job latency for a chance to admit a large request. If the window is shorter than typical job durations the operator can pay the utilization cost without making progress. A long-lived owner can delay younger gangs.

## Alternatives

- Strict FIFO allows a blocked request to stall the queue without a time limit.
- Unrestricted backfill is preferable for independent tasks and remains the default.
- Dedicated Pools give stronger isolation when an operator can afford separate capacity.
- A single hold after an age threshold is simpler, but one unavailable Pod could then idle the rest of the Pool indefinitely.

## Infrastructure Needed

A controller clock, phase-boundary requeues and the existing Pool allocation store suffice. No external scheduler or new service is required.

## Upgrade & Migration Strategy

Introduce the optional fields with the controller and generated CRD changes after design agreement. Upgrade the CRD before enabling the policy. To roll back, remove the policy and wait for reconciliation before downgrading. Existing Pod assignments remain valid.
