---
title: Node Agent
description: Architecture of the optional node-level collector for durable sandbox logs, Firecracker VM console output, and eBPF syscall streams.
---

# Node Agent

Sandboxes are ephemeral by design: once a sandbox is destroyed, its container logs and kernel traces disappear with it. **Node Agent** (`components/nodeagent/`) is an optional Linux DaemonSet that watches sandboxes from the host node and ships their output to durable storage (Alibaba Cloud OSS or local files) with crash-recoverable, at-least-once delivery and explicit completeness markers.

![Node Agent data path](../../public/images/node-agent-data-path.svg)

::: info Capacity Sizing
Collection and delivery are production-functional, while default Helm resource sizing remains conservative pending large-scale soak benchmarks ([OSEP-0019](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0019-node-agent-sandbox-collection.md)). Tune CPU, memory, and queue budgets for your node density; see [Node Agent Configuration](/guides/node-agent).
:::

## Pipeline Architecture

Each Node Agent runs a fixed compile-time pipeline: **Sources → Bounded Per-Sandbox Queues → Durable Sink**.

- **Workload-invisible collection**: Collection happens entirely on the host node; sandbox workloads hold no storage credentials and cannot tamper with already-collected records. Idle pre-warmed pool pods are excluded until allocated.
- **Bounded queues with explicit backpressure**: Memory is governed by global and per-sandbox budgets. Under the default `block` policy, sink slowdowns apply backpressure to sources without losing records; under `drop`, shed intervals are recorded explicitly in the stream's completeness marker.
- **Fail-closed readiness**: Invalid configuration, unreachable storage targets, or mismatched local checkpoint state marks `/readyz` unready with a low-cardinality reason code rather than crash-looping or silently resetting offsets.

## Collection Sources

- **`container-logs` (default)**: Tails kubelet CRI container logs for sandbox pods on the node using `inotify` plus periodic reconciliation, reassembling partial lines and tracking log rotation by file fingerprint.
- **`syscalls` (opt-in, Linux 5.11+ / cgroup v2)**: Attaches an embedded eBPF program to each sandbox pod's cgroup to emit kernel-level `syscall` audit records, tracking ring-buffer overflows or restart gaps in stream markers.
- **`vm-console` (opt-in)**: Collects raw serial console output from Fast Sandbox Firecracker microVMs alongside container logs.

### Firecracker VM console

For Fast Sandbox microVMs, the `vm-console` source discovers active VMs directly from node-local metadata (`fast-sandbox.json`) written by the Firecracker runtime driver — requiring no Kubernetes API informers on the node. Streams are keyed by the full Sandbox UID so output stays grouped under `<cluster>/_streams/vm-console/<namespace>/<sandbox_id>/<sandbox_uid>/console.log`, checkpointing acknowledged byte offsets across restarts and finalizing after a brief post-exit grace window.

## Storage Layout and Completeness Markers

Records are organized deterministically by `<cluster>/<namespace>/<sandbox_id>/<pod_uid>/` (or `<cluster>/_streams/<kind>/...` for non-container-log sources). When a sandbox terminates and its stream drains, Node Agent writes an immutable `*.finalized.<revision>.json` manifest containing object sizes, checksums, and an honest completeness verdict:

| Marker Status | Meaning |
|---|---|
| `complete` | All data from stream start to finish was durably delivered (duplicates remain possible under at-least-once semantics) |
| `complete-with-drops` | Delivery finished, with at least one accounted queue-drop interval recorded |
| `incomplete` | An agent outage, truncated file, or unverified interval occurred while the stream was open |

## Safety and Delivery Model

- **At-least-once cursor commit**: Source offsets advance only after the sink durably acknowledges a batch; finalization runs as a two-phase crash-recoverable commit.
- **Least-privilege storage**: OSS collection credentials require read, write, and append permissions only — never `DeleteObject`. Retention cleanup runs out-of-band under separate operator policies.
- **Startup preflight**: Before admitting streams, Node Agent validates host file-descriptor/inotify limits, disk headroom, cgroup memory vs. queue budgets, and target bucket safety (rejecting incompatible WORM or overlapping bucket lifecycle rules).

## Observability

Node Agent separates `/healthz` (process liveness) from `/readyz` (pipeline trustworthiness) and exports six low-cardinality OTLP pipeline metrics (admitted records, delivered records, drops, errors, queue bytes, and sink latency) with zero sandbox or pod labels. See [Node Agent Configuration](/guides/node-agent) and [Telemetry — Node Agent](/guides/telemetry#node-agent).
