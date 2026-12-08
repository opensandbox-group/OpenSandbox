---
title: OpenKruise Agents Workload Provider
authors:
  - "@Kuromesi"
creation-date: 2026-12-02
last-updated: 2026-12-08
status: draft
---

# OSEP-0044: OpenKruise Agents Workload Provider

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
  - [Runtime Type and Configuration](#runtime-type-and-configuration)
  - [Lifecycle Flow](#lifecycle-flow)
  - [Ingress Routing](#ingress-routing)
  - [Observability and Metrics](#observability-and-metrics)
  - [Implementation Plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)

<!-- /toc -->

## Summary

Add OpenKruise Agents as a workload provider for OpenSandbox on Kubernetes. Applications can launch a sandbox from an image or claim one from a warm pool and use the OpenSandbox SDK to run commands and work with files. They can later resume a paused sandbox under the same ID or start an independent sandbox from a snapshot.

## Motivation

A coding service can keep development environments ready for new sessions, pause a sandbox during code review, and fork a snapshot to try two patches in separate sandboxes. OpenKruise Agents provides warm pools, hibernation, and checkpoints as Kubernetes resources. A native provider makes these workflows available to OpenSandbox applications while platform teams manage the underlying sandboxes with their existing Kruise controllers. [OpenKruise Agents](https://github.com/openkruise/agents)

### Goals

- Support the OpenSandbox lifecycle for Kruise sandboxes, from creation and connection through renewal and termination.
- Let operators manage named warm pools and let applications claim a ready member through OpenSandbox.
- Expose Kruise state retention through explicit pause, resume, and snapshot-based creation.

### Non-Goals

Ingress Gateway routing, automatic pool selection, elastic pool sizing, and changes to volume mounts after delivery are outside the initial scope.

## Requirements

- Use the existing Kubernetes workload provider interface and the namespace selected by OpenSandbox for the request.
- Return a usable endpoint once the sandbox is ready. For a pooled sandbox, allocation and any requested mount must also be complete.
- Preserve sandbox identity across pause and resume. Give each fork its own ID and lifetime.

## Proposal

Register `openkruise-agents` alongside the other providers in the OpenSandbox Kubernetes runtime. OpenSandbox serves the lifecycle API and assigns sandbox IDs. The provider submits native resources to the Kubernetes API and reads back their status. The OpenKruise Agents controllers provision Pods, replenish warm pools, and capture or restore sandbox state.

```mermaid
flowchart LR
    subgraph Server["OpenSandbox Server"]
        Lifecycle["Lifecycle API"] --> Provider["OpenKruise Agents provider"]
        Proxy["Server Proxy (deprecated)"]
    end
    SDK["OpenSandbox SDK"] -->|lifecycle and endpoint lookup| Lifecycle
    Provider --> API["Kubernetes API"]
    API -->|resource events| Kruise["Kruise controllers"]
    Kruise -->|manage| Pod["Sandbox Pod with execd"]
    SDK -.->|direct access| Pod
    SDK -.->|opt-in proxy access| Proxy
    Proxy -.->|forward to Pod| Pod
```

### Notes/Constraints/Caveats

The initial provider targets Linux sandboxes. Direct creation prepares execd at Pod startup. For warm pools, the `SandboxSet` Pod template must start execd during warm-up.

### Risks and Mitigations

Kruise may replace a Pod on resume, so resolve the endpoint from the Pod currently owned by the sandbox. A warm Pod can already be ready while Kruise is mounting volumes. Wait for the Claim to complete successfully and for the member owned by that Claim to have a ready Pod. During rollback, cancel the Claim before deleting its reserved member.

## Design Details

### Runtime Type and Configuration

Select the provider in an existing OpenSandbox Server configuration.

```toml
[runtime]
type = "kubernetes"

[kubernetes]
workload_provider = "openkruise-agents"

[ingress]
mode = "direct"
```

### Lifecycle Flow

| OpenSandbox operation | Kruise behavior |
| --- | --- |
| Create from an image with `Sandbox.create(image=...)` | Create a `Sandbox` with the requested command, resources, and volumes in its Pod template. |
| Claim from a named pool with `Sandbox.create(extensions={"poolRef": name})` | Create a one-replica `SandboxClaim` for an operator-managed or API-managed `SandboxSet`. Kruise applies the public sandbox ID as a label on the allocated member. |
| Inspect, list, or connect | Read the native `Sandbox` status. `Sandbox.connect(id)` resolves the ready Pod for that ID. |
| Pause and resume with `sandbox.pause()` and `Sandbox.resume(id)` | Set `Sandbox.spec.paused`. With the default `Stop` strategy, resume starts a new Pod with a fresh writable layer and retains PVC-backed data. With `Hibernate`, the driver and `persistentContents` determine which filesystem or memory state returns. |
| Renew or terminate with `sandbox.renew(duration)` or `sandbox.kill()` | Update the absolute expiry in `spec.shutdownTime`, or delete the sandbox and its associated Claim, if any. |
| Capture, query, or delete a snapshot | `sandbox.create_snapshot()` starts a `Checkpoint` and keeps the source running. The Checkpoint owns its restore template. The OpenSandbox snapshot catalog handles lookup, listing, and deletion. |
| Fork with `Sandbox.create(snapshot_id=...)` | Once the snapshot reaches `Ready`, each call creates a sandbox with its own ID. Callers can still fork from the snapshot after deleting the source sandbox. |
| Create, list, resize, or delete a pool through `/v1/pools` and `/v1/pools/{name}` | The pool API manages only the `SandboxSet` resources it creates. Equal `bufferMin` and `bufferMax` set the idle replica target. The API stores `poolMin` and `poolMax` as metadata and enforces only the idle target. |
| Set `network_policy` on direct create or update `/v1/sandboxes/{id}/networkpolicy` after delivery | Store the policy on the native `Sandbox`. Agentio translates the rules for enforcement by the Kruise traffic proxy. |

When a checkpoint includes the container's writable layer, each fork can modify its restored copy independently. An existing PersistentVolumeClaim (PVC) named in the saved Pod template still refers to the same external volume in every fork, including a volume backed by Alibaba Cloud Object Storage Service (OSS).

For named pools, we propose handing over the member's running process and using `volumes` for additional mounts on that allocation. Before it creates a Claim, the provider checks that each PVC already exists and is bound in the sandbox namespace and that the pool template leaves each requested mount path available. The current OpenSandbox pool contract specifies a new task per allocation and excludes `volumes` on pool requests. [OpenSandbox volume model](0003-volume-and-volumebinding-support.md), [OpenSandbox pool-mode specification](https://github.com/opensandbox-group/OpenSandbox/blob/6d492ae324b7cd24700273c54b71cf7a182eacf5/specs/sandbox-lifecycle.yml#L2307)

<details>
<summary>Example of claiming a sandbox with an OSS-backed workspace</summary>

The caller requests a read-only mount of an existing OSS-backed PVC.

```python
pvc = PVC(claim_name="workspace-oss", create_if_not_exists=False)
sandbox = await Sandbox.create(
    extensions={"poolRef": "python-pool"},
    volumes=[Volume(name="workspace", pvc=pvc, mount_path="/mnt/oss", read_only=True)],
)
```

The provider resolves the PVC to its bound volume, `workspace-oss-pv`, and adds the mount to this `SandboxClaim` only. Mounts in the pool template apply to every member.

```yaml
spec:
  templateName: python-pool
  dynamicVolumesMount:
    - pvName: workspace-oss-pv
      mountPath: /mnt/oss
      readOnly: true
```

</details>

### Ingress Routing

Both access paths use `ingress.mode = "direct"`. The SDK asks OpenSandbox Server for an endpoint by sandbox ID and port. On resume it resolves the endpoint again because the Pod address can change.

- **Direct access (default).** The Server returns the ready Pod's IP and the requested port. The client connects to that address and needs a route to the Pod network.
- **Server Proxy (opt-in).** With `ConnectionConfig(use_server_proxy=True)`, the Python SDK receives a Server URL. The Server forwards requests to the same Pod port. OpenSandbox maintains this deprecated path for security and bug fixes. [OpenSandbox endpoint API](https://github.com/opensandbox-group/OpenSandbox/blob/6d492ae324b7cd24700273c54b71cf7a182eacf5/specs/sandbox-lifecycle.yml#L1303)

### Observability and Metrics

Map Kruise phases and readiness conditions to the OpenSandbox state, reason, and message returned by `sandbox.get_info()`. Clients can read sandbox resource usage through the existing execd metrics endpoint.

### Implementation Plan

1. Register the Kubernetes `WorkloadProvider` and implement sandbox creation, lookup, state transitions, endpoint resolution, and cleanup.
2. Implement named allocation with `SandboxClaim` and back `create_pool_service(namespace)` with `SandboxSet`. Reuse the upstream Python SDK's pool-only create behavior so callers can select a pool with `extensions.poolRef` alone. The create response uses an empty `entrypoint` array when the request leaves the command to the pool. [OpenSandbox pool provider hooks](https://github.com/opensandbox-group/OpenSandbox/pull/2884), [Python pool-only creation](https://github.com/opensandbox-group/OpenSandbox/pull/3276)
3. Connect Kruise checkpoints to the snapshot catalog through `SnapshotRuntime` and route network policy operations to the allocated sandbox.

## Test Plan

- Test resource construction and lifecycle state mapping against representative Kruise resources.
- On a cluster with Kruise installed, create from an image and a named pool. Run a command, read a file, renew, pause, resume, and delete. Check direct access and the Server Proxy.
- Create and resize a warm pool. Verify that a requested workspace is mounted on its allocation before the SDK returns. Check that a missing or unbound PVC or an occupied mount path fails before resource creation. Exercise an outbound allow/deny policy.
- With filesystem capture enabled, write a file to the container's writable layer and take a snapshot. Wait for `Ready`, delete the source sandbox, and create two forks. Edit the file in one fork and verify that the other still reads the captured contents.

## Drawbacks

The cluster's checkpoint driver determines which state applications can recover from a snapshot.

## Alternatives

A standalone Kruise service could implement the OpenSandbox API, but it would duplicate lifecycle routing, endpoint discovery, and snapshot catalog integration. Implementing the provider inside the Kubernetes runtime reuses those services. [Existing Kubernetes provider proposal](0002-kubernetes-sigs-agent-sandbox-support.md)

## Infrastructure Needed

Install the OpenKruise Agents controllers and CRDs and grant the OpenSandbox Server service account access to their resources. Direct creation requests the Kruise `agent-runtime` and `traffic-proxy` runtimes. Operator-managed sets must declare both in `SandboxSet.spec.runtimes`, plus `csi` for claim-time mounts. API-managed sets declare all three. Snapshots require a checkpoint driver, and Agentio supplies the rules for outbound policy enforcement.

## Upgrade & Migration Strategy

Operators opt in by selecting `openkruise-agents` on a Kubernetes-backed Server. They can direct new sessions to that Server and use an existing named `SandboxSet` or create a warm pool through the OpenSandbox pool API.
