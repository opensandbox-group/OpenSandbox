---
title: BatchSandbox Pool Budget Replay
description: Replay a BatchSandbox workload offline to compare Pool warm capacity, readiness delays, and idle Pod-hours.
---

# BatchSandbox Pool Budget Replay

## Overview

Compare `bufferMin` and `poolMax` settings for one BatchSandbox Pool before changing its configuration. Replay the same workload for each candidate to see how much demand can use Ready Pods immediately, how long a batch waits for all its replicas, and how much Ready idle capacity each budget carries.

## Prerequisites

Use Python 3.9 or later and a checkout of the [example source](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/batchsandbox-pool-budget-replay). The replay runs offline using the Python standard library and a local UTF-8 JSON file.

## Setup & Run

From the repository root, run the bundled steady, burst, and at-capacity workloads.

```bash
cd examples/batchsandbox-pool-budget-replay
python replay.py testdata/steady.json
python replay.py testdata/burst.json
python replay.py testdata/at-cap.json
```

To replay your own workload, pass its JSON file to the same command. Use integer values throughout.

| Field | Value |
| --- | --- |
| `horizon_seconds` | Positive replay duration. The window starts at second zero and excludes its endpoint. |
| `warmup_seconds` | Positive time for each new Pod to become Ready. |
| `requests` | Array of batches with `arrival_seconds` in the replay window, positive `replicas`, and positive `hold_seconds`. An empty array represents no demand. |
| `candidates` | Array of budgets containing `bufferMin` and `poolMax`. Both are nonnegative and `bufferMin` must be at most `poolMax`. |

The Markdown table follows candidate input order. Immediate replicas counts the replicas assigned at arrival out of all requested replicas. The longest batch wait is measured in seconds from arrival to the final replica assignment, among batches that become fully Ready within the window. A dash indicates that no batch reached that point. Unfinished batches and unallocated replicas count the work still waiting at the end of the window. Ready idle Pod-hours accumulate only while Pods are Ready and unassigned within the window.

An infeasible budget identifies the first request in input order whose replica count exceeds `poolMax`. Other candidates still produce results and the command exits successfully. Invalid input or an unreadable file prints a diagnostic to stderr and exits with code `2`.

### Add a GitHub Actions job summary

After checkout and Python setup, add a step that appends the table to the [job summary](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary).

```yaml
- name: Compare BatchSandbox Pool budgets
  shell: bash
  run: |
    python examples/batchsandbox-pool-budget-replay/replay.py \
      examples/batchsandbox-pool-budget-replay/testdata/at-cap.json \
      >> "$GITHUB_STEP_SUMMARY"
```

### Replay model

- Each candidate begins with `bufferMin` Ready idle Pods. The replay sets `poolMin` to zero and `bufferMax` to `bufferMin`.
- The model uses the Pool's default `Delete` recycling policy with immediate deletion. New Pods can warm up in parallel and count toward `poolMax` from startup. The replay starts enough Pods to cover allocations, unmet demand, and the idle target within that cap, accounting for Pods already present or warming up.
- The replay ignores `scaleStrategy.maxUnavailable`. If an empty Pool with no idle buffer and a `poolMax` of 2 receives a two-replica request at second 0 and each Pod takes 10 seconds to become Ready, the replay assigns both replicas at second 10. With the default 25% limit, the controller starts one Pod at a time, so the second replica becomes Ready at second 20 even with immediate reconciliation. A 15-second window therefore counts the batch as fully Ready in the replay while the live batch is still waiting.
- At each event time, releases and warmup completions take effect before new arrivals. The replay assigns Ready Pods by arrival time and breaks ties by request input order. A partial assignment reserves capacity immediately. The hold period starts when the last replica is assigned, then all replicas are deleted together.
- Use the reported waits to compare budgets under these assumptions. Live creation also depends on Kubernetes startup and reconciliation, and the server limits how long it waits for Pool capacity. See the [Pool capacity model](/architecture/control-plane/operator#pool-two-level-pre-warmed-capacity).
