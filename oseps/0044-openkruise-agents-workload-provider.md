---
title: OpenKruise Agents Workload Provider
authors:
  - "@Kuromesi"
creation-date: 2026-12-02
last-updated: 2026-12-10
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
  - [Provider configuration](#provider-configuration)
  - [Lifecycle operations](#lifecycle-operations)
  - [Pool management](#pool-management)
  - [Pool allocation](#pool-allocation)
  - [Claim-time execd authentication](#claim-time-execd-authentication)
  - [Claim-time volumes](#claim-time-volumes)
  - [Pause and resume](#pause-and-resume)
  - [Snapshots and forks](#snapshots-and-forks)
  - [Ingress routing](#ingress-routing)
  - [Egress policy](#egress-policy)
  - [Observability and metrics](#observability-and-metrics)
  - [Implementation plan](#implementation-plan)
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
- Let operators manage named warm pools with fixed or elastic capacity. Let applications claim ready members from those pools.
- Expose Kruise state retention through explicit pause, resume, and snapshot-based creation.
- Support `secureAccess` on Kruise endpoints through the OpenSandbox Ingress Gateway.
- Set egress policy when creating a sandbox from an image and manage it after delivery through the existing OpenSandbox API.

### Non-Goals

The initial scope excludes automatic pool selection, total capacity limits for Kruise pools, and volume changes after delivery.

## Requirements

- Use the existing Kubernetes workload provider interface and the namespace selected by OpenSandbox for the request.
- Expose sandbox endpoints when the workload is ready. For a pooled sandbox, readiness includes completed allocation, requested mounts, and authenticated execd access.
- Preserve sandbox identity across pause and resume. Give each fork its own ID and lifetime.

## Proposal

Register `openkruise-agents` alongside the other providers in the OpenSandbox Kubernetes runtime. OpenSandbox serves the lifecycle API and assigns sandbox IDs. The provider submits native resources to the Kubernetes API and reads back their status. The OpenKruise Agents controllers provision Pods, replenish warm pools, and capture or restore sandbox state.

Extend the lifecycle specification to describe how each provider allocates sandboxes through `extensions.poolRef`. Kruise hands over a sandbox with its prewarmed application still running. The same request can use `volumes` to mount an existing, bound persistent volume claim (PVC) for that allocation. BatchSandbox continues to start a task per allocation and retains its existing volume restrictions. [OpenSandbox pool-mode specification](https://github.com/opensandbox-group/OpenSandbox/blob/45f46ccf6f4ea2a2e3ee44064ccc315dfa767e55/specs/sandbox-lifecycle.yml#L2351-L2358)

The proposal also makes `poolMin` and `poolMax` optional in the shared `/v1/pools` request and response schema. `bufferMin` and `bufferMax` remain required. The BatchSandbox backend continues to require and enforce its total capacity limits.

The SDK sends lifecycle and endpoint lookup requests to the Server. Dashed lines show the routes for sandbox traffic. Requests to sandboxes with `secureAccess` use the Ingress Gateway.

```mermaid
flowchart LR
    subgraph Server["OpenSandbox Server"]
        Lifecycle["Lifecycle API"] --> Provider["OpenKruise Agents provider"]
    end
    SDK["OpenSandbox SDK"] -->|lifecycle and endpoint lookup| Lifecycle
    Provider --> API["Kubernetes API"]
    API -->|resource events| Kruise["Kruise controllers"]
    Kruise -->|manage| Pod["Sandbox Pod with execd"]
    SDK -.->|gateway access| Gateway["OpenSandbox Ingress Gateway"]
    Gateway -->|resolve sandbox and Pod| API
    Gateway -.->|forward to Pod| Pod
    SDK -.->|direct access| Pod
```

### Notes/Constraints/Caveats

The initial provider targets Linux sandboxes.

### Risks and Mitigations

Kruise can replace a Pod on resume, so endpoint resolution follows the current ready Pod. A warm Pod can report readiness before the claim and requested mounts are complete. The provider waits for allocation and mounts before delivering the sandbox.

## Design Details

### Provider configuration

The OpenSandbox Server selects `openkruise-agents` through the Kubernetes workload provider setting.

```toml
[runtime]
type = "kubernetes"

[kubernetes]
workload_provider = "openkruise-agents"
```

### Lifecycle operations

The following table maps OpenSandbox operations to Kruise resources and provider actions.

| OpenSandbox operation | Kruise behavior |
| --- | --- |
| Create from an image with `Sandbox.create(image=...)` | Create a `Sandbox` with the requested command, resources, and volumes in its Pod template. |
| Create, list, inspect, resize, or delete a pool through `/v1/pools` | Manage a `SandboxSet`. An elastic pool also uses a `PoolAutoscaler`. |
| Claim from a named pool with `Sandbox.create(extensions={"poolRef": name})` | Create a one-replica `SandboxClaim` for the named `SandboxSet` and deliver an existing warm member. |
| Inspect, list, or connect | Read the native `Sandbox` status and resolve an endpoint for the public ID. |
| Pause and resume with `sandbox.pause()` and `Sandbox.resume(id)` | Set or clear `Sandbox.spec.paused`. |
| Renew or terminate with `sandbox.renew(duration)` or `sandbox.kill()` | Update the absolute expiry in `spec.shutdownTime`, or delete the sandbox and its associated Claim, if any. |
| Capture, query, or delete a snapshot | Use the OpenSandbox snapshot catalog with a Kruise `Checkpoint` and its restore template. |
| Fork with `Sandbox.create(snapshot_id=...)` | Create a separate `Sandbox` from a ready Checkpoint and assign it a new ID. |
| Set egress policy at image-based creation or manage it after delivery | Store the policy on the `Sandbox` for Agentio to apply. |

### Pool management

`/v1/pools` manages the `SandboxSet` resources it creates from Pod templates in the server's configured Kubernetes namespace. Applications can also use `poolRef` to claim from a `SandboxSet` that an operator created directly in Kubernetes.

The buffer bounds in `capacitySpec` apply to the desired number of unclaimed replicas. `status.available` reports how many are ready to claim as Kruise reconciles the pool.

| Requested buffer | Kruise configuration |
| --- | --- |
| `bufferMin == bufferMax` | Set `SandboxSet.spec.replicas` to the requested count. |
| `bufferMin < bufferMax` | Create one `PoolAutoscaler` targeting the `SandboxSet`. Map `bufferMin` to `spec.minReplicas` and `bufferMax` to `spec.maxReplicas`. |

For an elastic pool, the autoscaler adjusts the replica target within the requested range. When the lower bound is zero, it targets one ready sandbox so the pool can replenish from empty. [OpenKruise warm pool autoscaling](https://openkruise.io/kruiseagents/user-manuals/poolautoscaler)

Resizing preserves the `SandboxSet` and the name used by `poolRef`. When a pool switches back to fixed capacity, the provider takes over the replica target once the autoscaler stops reconciling it. Deleting the pool removes the `SandboxSet`, its idle sandboxes, and its autoscaler. Claimed sandboxes keep their own lifetimes.

`poolMin` and `poolMax` govern total capacity, including claimed sandboxes. Kruise pool management requires clients to omit both fields from create and resize requests. The server returns HTTP 400 for explicit total limits and omits those fields from Kruise pool responses.

### Pool allocation

A request with `extensions.poolRef` claims an existing warm member of the named `SandboxSet` in the sandbox namespace. The request supplies the pool name and any allocation-specific options. The pool provides the image, command, environment, resources, and platform. The prewarmed application continues running at handover.

The provider submits a `SandboxClaim`. If capacity stays unavailable through the acquisition timeout, the Server cancels the claim and returns HTTP 429.

The allocated `Sandbox` keeps its Kruise resource name. A label carries the public sandbox ID that the Server and Ingress Gateway use to resolve the allocated member.

The provider applies the requested lifetime at delivery. During cleanup, it cancels the claim before deleting any allocated member. A temporary lease bounds the lifetime of an allocation that completes during cleanup.

### Claim-time execd authentication

The pool stages execd alongside the prewarmed application. After a claim completes, the provider starts execd in the allocated Pod through `agent-runtime` while the application continues running.

Each allocation has its own execd credential. Server replicas share signing keys so any replica can resolve the credential for an endpoint request. The provider verifies authenticated execd access before delivering the sandbox. Clients receive the credential through the existing endpoint response.

### Claim-time volumes

Claim-time mounts require an existing bound PVC in the sandbox namespace and a mount path that the pool template leaves available. The provider resolves the PVC to its persistent volume and records the mount in `SandboxClaim.spec.dynamicVolumesMount`. This mount applies to the allocated sandbox. Mounts in the pool template apply to every member. [OpenSandbox volume model](0003-volume-and-volumebinding-support.md)

This example claims a sandbox and mounts an existing Object Storage Service (OSS) PVC at `/mnt/oss`.

```python
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

pvc = PVC(claim_name="workspace-oss", create_if_not_exists=False)
volume = Volume(name="workspace", pvc=pvc, mount_path="/mnt/oss", read_only=True)
sandbox = await Sandbox.create(
    extensions={"poolRef": "python-pool"},
    volumes=[volume],
)
```

### Pause and resume

With the default `Stop` strategy, Kruise starts a new Pod on resume. The Pod starts with a fresh writable layer and retains PVC-backed data. With `Hibernate`, the checkpoint driver and `persistentContents` determine which filesystem or memory state the sandbox recovers.

### Snapshots and forks

The Server selects a `SnapshotRuntime` for the configured workload provider and tracks captures in its snapshot catalog. The Kruise runtime creates a `Checkpoint` and a restore `SandboxTemplate` owned by the Checkpoint. The source sandbox keeps running during capture.

The snapshot reports `Creating` while capture or restore template preparation is in progress. It reports `Ready` when the Checkpoint succeeds, records a checkpoint ID, and has a restore template. Failed or missing Checkpoints map to `Failed`, and terminating Checkpoints map to `Deleting`.

The snapshot survives deletion of its source sandbox. Deleting the snapshot removes the Checkpoint and its restore template. Each fork starts a separate sandbox with its own ID and lifetime. When the snapshot includes the writable filesystem, each fork gets its own restored copy. PVC references in the saved template point to the same external volumes.

### Ingress routing

The SDK resolves endpoints by sandbox ID and port. In direct mode, the Server returns the current Pod address. In Gateway mode, the Ingress Gateway resolves the public ID to the current ready Pod owned by the Sandbox. [OpenSandbox endpoint API](https://github.com/opensandbox-group/OpenSandbox/blob/6d492ae324b7cd24700273c54b71cf7a182eacf5/specs/sandbox-lifecycle.yml#L1281)

Sandboxes with `secureAccess` use the Ingress Gateway. The Gateway authenticates traffic to application and execd ports using the existing access header or a signed URL. Execd on a pooled sandbox separately verifies the allocation credential. [OpenSandbox Secure Access](https://open-sandbox.ai/guides/secure-access)

The deprecated Server Proxy can forward application traffic when `secureAccess` is disabled. With execd signing enabled, execd clients connect through a direct or Gateway endpoint.

### Egress policy

Image-based creation accepts an initial `networkPolicy`. Applications set per-sandbox policy on claimed sandboxes after delivery.

The lifecycle network policy API routes Kruise requests to the Kubernetes service, which delegates policy handling to the Kruise provider. The Server reports the provider origin during endpoint lookup so the SDK uses this API. The provider stores the policy on the Sandbox, and Agentio enforces it through `traffic-proxy` using its native evaluation order. Agentio matches domains against HTTP Host or TLS SNI and applies IP, CIDR, and port rules to the forwarding destination.

### Observability and metrics

The provider maps Kruise resource status to OpenSandbox lifecycle states and reasons. Clients can read resource usage through the execd metrics endpoint.

| Kruise resource and condition | OpenSandbox state | Reason |
| --- | --- | --- |
| Claim waiting for a warm sandbox | `Pending` | `POOL_CAPACITY_EXHAUSTED` |
| Claim has reserved a member and is completing allocation | `Pending` | `AllocationPending` |
| Claim reports any other terminal failure | `Failed` | Native Claim completion reason |
| Sandbox reports `Running` and `Ready=True` for the current generation and its owned Pod is ready | `Running` | `Running` |
| Pause requested, or confirmed by phase `Paused` and condition `SandboxPaused=True` | `Pausing` or `Paused` | Native pause condition reason, or the mapped state |
| Pause cleared while the phase is `Paused` or `Resuming` | `Resuming` | `Resuming` |
| Sandbox reports `Failed` | `Failed` | `Failed` |
| Sandbox reports `Succeeded`, is being deleted, or has expired | `Terminated` | `Succeeded` for normal completion, otherwise `Terminated` |
| Sandbox has no ready endpoint yet | `Pending` | Native phase, or `Pending` |

### Implementation plan

1. Register the Kubernetes `WorkloadProvider` and implement sandbox creation, lookup, state transitions, endpoint resolution, and cleanup.
2. Allocate named pool members with `SandboxClaim` through the existing pool-only create flow.
3. Update the lifecycle spec to describe provider-supported warm process handover and claim-time mounts.
4. Start and authenticate execd at claim time. Register Kruise endpoint resolution in the Ingress Gateway and reuse the existing `secureAccess` checks.
5. Connect Kruise checkpoints to the snapshot catalog through `SnapshotRuntime`. Pass egress policy at image-based creation and route policy operations to delivered sandboxes.
6. Make total capacity limits optional in the shared pool API and retain BatchSandbox validation. Add Kruise pool management using `SandboxSet` and `PoolAutoscaler`.

## Test Plan

- Test resource construction and state mapping, including incomplete Claims and stale Pod status.
- Create sandboxes from an image and a named pool. Run a command, read a file, and renew each sandbox. After pause and resume, verify that the sandbox keeps its ID and a fresh endpoint lookup returns a reachable address. Delete the sandboxes.
- Verify that pool exhaustion returns HTTP 429 and removes the canceled Claim. Check that requested PVCs are mounted before the SDK returns and that unsupported volume requests fail before allocation.
- Switch a fixed pool to an elastic range above its current size and verify that the autoscaler raises the replica target. Switch back and verify that the target returns to the fixed count and the autoscaler is removed. Confirm that the `SandboxSet` keeps its UID and that the same `poolRef` works in both modes.
- Verify that the Kruise pool API accepts omitted total limits and rejects explicitly supplied limits. Verify that BatchSandbox still requires its total limits.
- Verify that claiming starts execd without replacing the prewarmed Pod or application process. Check that execd accepts its allocation credential and rejects a credential from another allocation.
- Through the Gateway, verify that application requests with a valid access header succeed and that missing or invalid headers return HTTP 401. Check valid and expired signed URLs. Run an execd command through both Gateway endpoint forms.
- Verify that a pool claim with `networkPolicy` fails. On both image-based and pool-claimed sandboxes, read, replace, patch, and delete policies after delivery. Check policy access after reconnect and resume.
- Verify traffic enforcement for a policy supplied on image-based creation and for rules updated after delivery. Cover IP, CIDR, and domain targets.
- Write a file to the writable layer and take a filesystem snapshot. Wait for `Ready`, delete the source sandbox, and create two forks. Change the file in one fork and verify that the other still reads the captured contents. Delete the snapshot and verify cleanup of the Checkpoint and restore template.

## Drawbacks

The cluster's checkpoint driver determines which state applications can recover from a snapshot.

## Alternatives

A standalone Kruise service could implement the OpenSandbox API, but it would duplicate lifecycle routing, endpoint discovery, and snapshot catalog integration. Implementing the provider inside the Kubernetes runtime reuses those services. [Existing Kubernetes provider proposal](0002-kubernetes-sigs-agent-sandbox-support.md)

## Infrastructure Needed

The integration requires the OpenKruise Agents controllers and custom resource definitions (CRDs). The provider uses the `agent-runtime` and `traffic-proxy` runtimes for direct creation, and SandboxSets used for pool claims declare those runtimes. Claim-time mounts use the `csi` runtime. Elastic pools require the `PoolAutoscaler` controller, snapshots require a checkpoint driver, and egress enforcement uses Agentio Sandbox mode.

The Server manages native resources in the configured sandbox namespaces, reads Pod and PVC state, and uses Kubernetes Pod port forwarding to reach `agent-runtime`. The Ingress Gateway watches Sandboxes and Pods to resolve endpoint routes.

## Upgrade & Migration Strategy

Kubernetes-backed deployments opt in by selecting `openkruise-agents`. Existing Kruise SandboxSets can serve claims when their templates support claim-time execd and declare the required runtimes.
