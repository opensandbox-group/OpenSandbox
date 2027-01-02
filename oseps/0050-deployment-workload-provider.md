---
title: Namespace-Scoped Deployment Workload Provider
authors:
  - "@Mucy-coder"
  - "@noxlys"
creation-date: 2026-12-11
last-updated: 2026-12-23
status: draft
---

# OSEP-0050: Namespace-Scoped Deployment Workload Provider

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintcaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [Provider registration and configuration](#provider-registration-and-configuration)
  - [Resource model](#resource-model)
  - [Lifecycle operations](#lifecycle-operations)
  - [Execd injection and authentication](#execd-injection-and-authentication)
  - [Endpoint resolution and ingress](#endpoint-resolution-and-ingress)
  - [Egress policy and credential proxy](#egress-policy-and-credential-proxy)
  - [Volumes](#volumes)
  - [Expiration and namespace-scoped cleanup](#expiration-and-namespace-scoped-cleanup)
  - [Pause, resume, snapshots, and pools](#pause-resume-snapshots-and-pools)
  - [Observability](#observability)
  - [Implementation plan](#implementation-plan)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Add a `deployment` Kubernetes workload provider that runs each sandbox as a plain `apps/v1` Deployment and a matching cluster-local Service. It requires no OpenSandbox CRDs, no controller Deployment, and only namespace-scoped RBAC, so OpenSandbox can run in namespaces where the tenant cannot install cluster-scoped CRDs or the OpenSandbox controller.

The provider implements the existing `WorkloadProvider` interface and keeps the lifecycle API, SDKs, and endpoint model unchanged. TTL expiry and cleanup move into the lifecycle server as a leader-elected sweeper with idempotent deletes, because this provider does not have a controller watching `spec.expireTime`.

## Motivation

The default `batchsandbox` provider requires the `sandbox.opensandbox.io` CRDs, the OpenSandbox controller, and cluster-scoped discovery and CRD installation. Many managed and shared clusters give an application team only a namespace and namespace-scoped RBAC. Installing cluster-scoped CRDs is an administrator task, and some platforms do not allow custom controllers at all.

In those clusters the sandbox lifecycle is still simple: one Pod per sandbox, a stable endpoint, execd, optional egress sidecar, and expiration. A Deployment already provides Pod creation, rollout status, restarts, and garbage collection through standard Kubernetes controllers. A Service provides a stable DNS name across Pod restarts. Using those native primitives removes the CRD and controller prerequisite without changing how applications use OpenSandbox.

### Goals

- Run sandboxes with `kubernetes.workload_provider = "deployment"` in a namespace using only namespace-scoped RBAC.
- Preserve the lifecycle API contract for create, get, list, delete, renew, metadata patch, endpoints, logs, and execd access.
- Support the same container, environment, image pull secret, resource, init container, volume, egress sidecar, and secure-access inputs as the standard single-replica sandbox path where they map to a Pod template.
- Enforce TTL expiry from the lifecycle server with a design that is safe when several server replicas run concurrently.
- Support direct endpoint resolution and `ingress.mode = "gateway"` routing through a Deployment-aware ingress gateway resolver.
- Fail fast for unsupported features instead of silently ignoring request fields.

### Non-Goals

- Warm pools and `extensions.poolRef`. The provider returns a clear `400` (`UNSUPPORTED_POOL_REF`).
- Pause and resume through rootfs snapshots. The provider returns `501`/`NOT_IMPLEMENTED` for pause, resume, and snapshots in the first phase.
- BatchSandbox `taskTemplate`, `Task`, and task-executor semantics.
- Multi-replica sandboxes. A sandbox is one Deployment with `replicas: 1`.
- `agent-sandbox` `shutdownPolicy`, `SandboxClaim`, and native Kruise features.
- Replacing or changing the existing `batchsandbox`, `agent-sandbox`, or Fast Sandbox providers.

## Requirements

| ID | Requirement |
|---|---|
| R1 | The provider is selected with `kubernetes.workload_provider = "deployment"` and registered in `_PROVIDER_REGISTRY` alongside `batchsandbox` and `agent-sandbox`. |
| R2 | The server needs only namespace-scoped permissions for Deployments, Services, Pods, ConfigMaps/Secrets it creates or reconciles, PersistentVolumeClaims it manages, and `coordination.k8s.io` Leases used for sweeper leader election. In gateway mode the ingress gateway needs read-only access to Deployments and Pods in tenant namespaces instead of BatchSandbox/AgentSandbox CRDs. It must not require listing CRDs or watching cluster-scoped resources. |
| R3 | Every sandbox has a unique public sandbox ID. The Deployment, Service, labels, and annotations are keyed by that ID so existing list/get/endpoint code works unchanged. |
| R4 | Create, get, list, delete, renew, metadata patch, and endpoint resolution preserve the lifecycle API status mapping and error semantics of the existing Kubernetes runtime. |
| R5 | Execd is injected into the main container, receives a per-sandbox access token, and is reachable through the same endpoint and secure-access paths as other Kubernetes providers. |
| R6 | Request-level `networkPolicy`, `credentialProxy`, image pull secrets, init containers, env, resources, volumes, and annotations that are supported by the BatchSandbox single-replica path either map to the Deployment Pod template or are rejected before creating any resource. |
| R7 | Expiration is enforced without a controller. A server-side sweeper deletes expired Deployments and reconciles Services and provider-owned side resources idempotently, so a server restart, a crash mid-delete, or multiple replicas do not leave orphaned resources or delete a renewed sandbox. The sweeper covers the server namespace and every tenant namespace returned by the tenant provider; complete cross-tenant coverage requires an enumerable tenant provider (`file` or `configmap`), while the non-enumerable `http` tenant provider is best-effort over observed tenants. |
| R8 | Unsupported features (`poolRef`, pause/resume, snapshots, task templates) return deterministic errors and do not partially create resources. |
| R9 | Deleting a sandbox removes its Deployment, Service, and provider-owned side resources. Deletion is idempotent and succeeds when resources are already gone. |
| R10 | The provider works with tenant namespaces from OSEP-0014: every read, write, and sweep is scoped to the request namespace or tenant namespace. |
| R11 | When `ingress.mode = "gateway"`, the ingress gateway resolves Deployment sandboxes through a `deployment` gateway provider, so a sandbox reported `Running` with a gateway address is routable without CRDs. |
| R12 | A container restart or replacement Pod is reported as terminal `Failed` (`ContainerRestarted`) by default. The provider setting `kubernetes.deployment_reset_is_terminal = false` (default `true`) makes a reset non-terminal: the sandbox stays `Running` and status surfaces `restartCount` and the reset reason instead of failing. |
| R13 | Managed PVCs follow the existing opt-in rule: a PVC is provider-managed (ownerReference, explicit delete, orphan sweep) only when the caller sets `deleteOnSandboxTermination = true`. Pre-existing PVCs and PVCs with `deleteOnSandboxTermination = false` are never deleted by sandbox delete, TTL expiry, or the orphan sweep, so "delete the workload, keep the volume" is supported. |

## Proposal

Register a `deployment` workload provider that maps each sandbox to one `apps/v1` Deployment and one `v1` Service in the sandbox namespace. The server remains the control plane for sandbox identity, expiration metadata, execd credentials, egress configuration, and endpoint resolution.

```mermaid
flowchart LR
    SDK["OpenSandbox SDK"] -->|lifecycle + endpoint lookup| Server["OpenSandbox Server"]
    Server -->|"Deployment + Service (namespace-scoped)"| API["Kubernetes API"]
    API -->|"ReplicaSet / Pod"| Pod["Sandbox Pod with execd"]
    SDK -.->|direct or Gateway data plane| Pod
    Server -->|"TTL sweeper (leader-elected)"| API
```

### Notes/Constraints/Caveats

- A Deployment is a pod controller, not a task scheduler. The provider owns Pod lifecycle only; commands, files, PTY, and metrics continue to go through execd in the sandbox Pod.
- The Service gives a stable DNS name, but a Deployment with `replicas: 1` and `strategy.type: Recreate` is still a single Pod. During a Pod restart the endpoint is temporarily unavailable; this matches single-replica sandbox semantics.
- Without a custom controller, the server cannot observe a Deployment deletion performed outside OpenSandbox and recreate it. External deletion is treated as sandbox termination.
- Expiration is cooperative: the sweeper reads the expiration recorded on the Deployment and only deletes when the deadline has passed. Renew updates the same annotation with resource-version checks so a stale sweep cannot race a renewal.
- The Deployment's Pod template must set `restartPolicy: Always`, which is the only policy allowed by `apps/v1` Deployments. Unlike the BatchSandbox default of `Never`, a crashed sandbox container is restarted in place by the kubelet, which recreates the container from its image and wipes the writable layer and in-memory state; the provider reports this as a visible terminal `Failed` state (`ContainerRestarted`) instead of silently returning to `Running` (see Lifecycle operations). A Deployment replacement Pod (after eviction, node loss, Pod deletion, or a rollout) is also a state reset even though its `restartCount` starts at zero, so the provider records the initial Pod UID during create and reports a replacement Pod with the same terminal `Failed` state. If the `opensandbox.io/pod-uid` baseline is missing (for example after a crash between Deployment creation and recording the Pod UID), status fails closed as `Failed` (`PodBaselineMissing`) instead of adopting whatever Pod is observed next, because a Pod replaced before the baseline was recorded is indistinguishable from the original. One-shot sandbox commands still run through execd.
- Because there is no CRD schema validation, request validation happens in the provider before creating the Deployment.

### Risks and Mitigations

- **Sweeper races with renew or manual delete.** Use an expiration annotation plus `resourceVersion` precondition on deletion, and treat `404`/conflict as retryable/idempotent outcomes.
- **Multiple server replicas sweeping the same namespace.** Each sweep is idempotent; a lease elects one active sweeper per deployment, while every replica can still clean up on explicit delete. Losing the lease only delays expiry, not correctness.
- **Deployment rollout replaces a Pod unexpectedly.** Use `strategy.type: Recreate` and `minReadySeconds: 0`, and never mutate the Pod template after creation: metadata patches update Deployment metadata and the live Pod labels in place, so they do not create a new ReplicaSet or restart the Pod.
- **Namespace RBAC is incomplete.** Document the exact Role rules (including the `coordination.k8s.io` `leases` verbs needed for the sweeper Lease) and add a startup self-check that reports missing verbs as a clear configuration error.
- **No CRD defaulting or admission.** The provider validates generated names, labels, and Pod specs before submitting and rolls back on partial create failure.

## Design Details

### Provider registration and configuration

Add `PROVIDER_TYPE_DEPLOYMENT = "deployment"` to `provider_factory.py` and register a `DeploymentProvider` class implementing `WorkloadProvider`.

```toml
[runtime]
type = "kubernetes"

[kubernetes]
workload_provider = "deployment"
namespace = "sandbox-team-a"
# Optional: report a container restart or replacement Pod as terminal Failed (default true).
# Set to false when all sandbox state lives on a PVC and a restart can be recovered from.
deployment_reset_is_terminal = true
```

Configuration uses the existing `kubernetes.namespace`, kubeconfig/in-cluster auth, rate limiters, and tenant namespace mapping. `deployment_reset_is_terminal` (default `true`) keeps the terminal `Failed`/`ContainerRestarted` behavior; when set to `false`, a container restart or replacement Pod leaves the sandbox `Running` and the reset is surfaced through status (see Lifecycle operations). No new top-level runtime type is required. The provider sets `group = "apps"`, `version = "v1"`, `plural = "deployments"` for workload reads and patches, and uses a separate Service client path for `v1/services`.

The provider reports `supports_image_auth() = True` only if it implements image pull secret injection; otherwise requests with `image.auth` fail before creation with the existing image-auth error. In the first implementation, image pull secrets are created and attached using the existing helper and cleaned up on delete.

### Resource model

For sandbox ID `<id>` in namespace `<ns>`:

- **Deployment** `<id>`: `replicas: 1`, `strategy.type: Recreate`, selector matching `opensandbox.io/id: <id>`, and an immutable Pod template whose labels are fixed at creation to `opensandbox.io/id`, `opensandbox.io/tenant` when present, and the initial request metadata labels.
- **Service** `<id>`: ClusterIP Service selecting `opensandbox.io/id: <id>`, exposing the main container ports and execd port 44772. The Service is cluster-local; external access uses the existing endpoint/ingress path.
- **Annotations** on the Deployment carry the provider's bookkeeping: `opensandbox.io/created-at`, `opensandbox.io/expires-at`, `opensandbox.io/pod-uid` (the UID of the first Pod created for the Deployment, recorded during create once the Deployment controller creates that Pod and before create returns, so a replacement Pod is detectable; a missing baseline fails closed instead of treating a later Pod as the original), `opensandbox.io/egress-auth-token` (when needed), secure-access token, metadata keys, and `opensandbox.io/metadata-label-overrides` holding the latest metadata label patch so it can be reapplied to a replacement Pod, matching the existing label/annotation constants where they already exist.
- **Owner references**: the Deployment and Service do not depend on a CRD. The Deployment owns its ReplicaSet and Pod through standard Kubernetes ownership. The Service, image pull Secrets, and managed PVCs carry an `ownerReference` to the Deployment (same namespace, `controller: false`) so Kubernetes garbage collection removes them even when the Deployment is deleted out of band; the server also deletes them explicitly on sandbox delete and sweeps labeled orphans.
- **Provider-owned side resources**: image pull Secrets, egress signing Secrets, managed PVCs, and egress sidecar resources follow the existing naming and labels used by `KubernetesSandboxService` so delete and PVC cleanup paths can be reused, and additionally carry the marker label `opensandbox.io/workload-provider: deployment` (on the Deployment metadata, Service, and side resources) so the sweeper can distinguish them from resources owned by other providers in a shared namespace. The Deployment and Pod template also carry the marker label at creation; existing `opensandbox.io/id` labels alone are not provider-specific.

`get_workload` reads the Deployment and treats `404` as not found. `list_workloads` lists Deployments with the existing sandbox label selector in the requested namespace. `list_workloads_all_namespaces` lists across namespaces only when the server has cluster-wide read permission; otherwise the namespace fallback continues to work.

### Lifecycle operations

| OpenSandbox operation | Deployment provider behavior |
| --- | --- |
| Create from image | Build the single-container Pod template using the shared helpers (image, entrypoint, env, resources, platform node selector, execd injection, egress sidecar, volumes), create the Deployment, then the Service, and record the initial Pod UID in `opensandbox.io/pod-uid` once the Deployment controller creates the first Pod before create returns; on failure or timeout delete both. |
| Create with `poolRef` | Rejected with `400 UNSUPPORTED_POOL_REF` before any resource is created. |
| Get / list / inspect | Read Deployment metadata, status, and owned Pod status; map to the existing lifecycle state model. |
| Delete | Delete Deployment and Service with background propagation; delete provider-owned Secrets/PVCs using existing cleanup helpers. `404` is success. |
| Renew expiration | Patch the expiration annotation with `resourceVersion` guard; preserve a later existing deadline like `extend_expiration`. |
| Metadata patch | Patch Deployment labels/annotations (including the durable `opensandbox.io/metadata-label-overrides` annotation) and patch the live Pod labels in place through the existing `sync_pod_metadata_labels` path; never mutate `spec.template`, so the Pod is not restarted; reject reserved labels. |
| Get endpoint | Resolve the ready Pod IP (direct mode) or return the Gateway route using the same endpoint response fields as `batchsandbox`. |
| Pause / resume | Return `501 NOT_IMPLEMENTED` with a clear message. |
| Snapshot / fork | Return `501 NOT_IMPLEMENTED` until a snapshot runtime is defined for Deployments. |
| Pools / `/v1/pools` | `create_pool_service` returns `None`, or a provider-specific implementation returns `501`; no pool resources are created. |

Status mapping uses the Deployment's `status.replicas`, `readyReplicas`, `availableReplicas`, `observedGeneration`, and conditions:

- `Pending` while the Deployment has no ready Pod and no terminal failure; include the Pod's `Pending` reason, `Unschedulable`/`FailedScheduling`, or the Deployment's `ProgressDeadlineExceeded` condition when available. A progress deadline is retryable, not terminal: Kubernetes keeps reconciling the Deployment and the Pod can still become ready later, so the sandbox stays `Pending` until the Pod becomes ready, is replaced, or reports an unrecoverable failure.
- `Running` when the Deployment is observed at the current generation, has one ready Pod whose UID matches the recorded `opensandbox.io/pod-uid` (a missing baseline never matches), and the main container's `restartCount` is zero. With `deployment_reset_is_terminal = false`, `Running` also covers a ready Pod after a container restart or replacement Pod (state is expected on a PVC); status includes the observed `restartCount` and a `resetReason` (`ContainerRestarted` or the replacement-Pod reason) so callers can see that a reset happened without the sandbox failing.
- `Failed` when the main container has restarted (`restartCount > 0`, reason `ContainerRestarted`), when the ready/current Pod UID differs from the recorded `opensandbox.io/pod-uid` (a replacement Pod created by the Deployment controller after eviction, node loss, Pod deletion, or rollout resets `restartCount` and has a fresh writable layer and in-memory state, reason `ContainerRestarted`), when the `opensandbox.io/pod-uid` baseline is missing (reason `PodBaselineMissing`, failing closed because a Pod replaced before the baseline was recorded cannot be distinguished from the original), or when the Pod reports a terminal failure that cannot recover. `apps/v1` forces `restartPolicy: Always`, so both an in-place restart and a replacement Pod have already recreated the container from its image and wiped the writable layer and in-memory state; reporting the reset as terminal keeps it visible instead of silently returning to `Running` (mounted PVC data survives). When `deployment_reset_is_terminal = false` the reset is not terminal: the sandbox stays `Running` (with `restartCount` and `resetReason` in status) so a restart on a PVC-backed sandbox does not turn routine node maintenance into mass `Failed` sandboxes. `PodBaselineMissing` still fails closed because the original Pod identity cannot be verified.
- `Terminating` when the Deployment still exists and `metadata.deletionTimestamp` is set. Once the Deployment is gone (TTL sweep or out-of-band deletion), `get`/`list` follow the existing Kubernetes provider behavior and return not found (`404`) rather than retaining a tombstone, so `Terminated` is only observable while the object is still present; clients that need a durable terminal record should observe deletion events or keep their own state.

Because Deployments restart crashed containers, a sandbox process exit is reported through execd command status, not by changing the sandbox state to `Succeeded`; a container restart is reported as `Failed`/`ContainerRestarted` as described above (or stays `Running` with `restartCount`/`resetReason` when `deployment_reset_is_terminal = false`). The first phase does not implement `Completed` terminal sandbox state.

### Execd injection and authentication

Reuse the existing `create_helpers` execd injection so the main container runs execd with the sandbox access token, `OPENSANDBOX_ID`, and required env. The server stores the per-sandbox token in the existing Secret/manager path and returns it through endpoint lookup. The Service exposes port 44772 for direct and Gateway resolution. The provider validates that the Pod template has one main container named as expected by the shared helpers.

### Endpoint resolution and ingress

`get_endpoint_info` resolves the ready Pod for the Deployment (using the existing Pod listing/label selector) and returns the same `Endpoint` shape as other Kubernetes providers: direct Pod IP plus port, or a Gateway address when `ingress.mode = "gateway"`.

Gateway mode requires a Deployment-aware gateway resolver. The ingress gateway resolves routes independently of the lifecycle server through its own provider factory (`components/ingress/pkg/sandbox/factory.go`), which today only constructs the `batchsandbox` and `agent-sandbox` providers and reads endpoints from their CRDs. A Deployment sandbox would otherwise be reported `Running` by the server with a gateway address that the gateway cannot resolve. This proposal adds `ProviderTypeDeployment = "deployment"` to the ingress gateway, selected with `--provider-type=deployment` (`gateway.providerType: deployment` in the ingress-gateway chart):

- The provider watches `apps/v1` Deployments and core `v1` Pods across namespaces (or the configured tenant namespaces) like the BatchSandbox provider, and selects the Deployment by `opensandbox.io/id: <id>` with the `opensandbox.io/workload-provider: deployment` marker; duplicate IDs in several namespaces remain an ambiguity error.
- It returns the ready Pod IP using the same recorded `opensandbox.io/pod-uid` and `restartCount == 0` rule as the server (including failing closed when the baseline is missing), and copies `opensandbox.io/secure-access-token` from the Deployment annotation so existing secure-access and signed-URL verification works unchanged. The Service is not used for data-plane routing and no new CRD or annotation is needed.
- Gateway RBAC adds `get`/`list`/`watch` on `apps` `deployments` and core `pods` instead of the BatchSandbox/AgentSandbox CRDs: namespace-scoped Roles per tenant namespace, or a ClusterRole when the gateway watches all namespaces as it does for BatchSandbox.
- Operators enabling the `deployment` provider with gateway ingress must upgrade the ingress gateway and set its provider type to `deployment`; the deployment guide documents the required gateway version and setting. A gateway that does not support the `deployment` provider fails route resolution with `unsupported provider type: deployment`.

### Egress policy and credential proxy

The provider builds the egress sidecar from `EgressWorkloadSettings` using the existing `apply_egress_to_spec`/helper functions. Request `networkPolicy` and `credentialProxy` create the same sidecar container, env, token annotation, and signing Secret as the BatchSandbox path. Post-create network policy updates go through the existing sidecar management endpoint using the egress auth token stored on the Deployment annotation; if no sidecar exists, return the existing 502/unsupported semantics.

### Volumes

Reuse `Volume` and PVC validation helpers for request volumes:

- Existing PVCs mount directly into the main container. They are pre-existing caller-owned claims and are never deleted by the provider.
- Server-managed PVCs follow the existing opt-in rule: a PVC is managed (created with existing labels, an `ownerReference` to the Deployment, and the `opensandbox.io/workload-provider: deployment` marker) only when the caller sets `deleteOnSandboxTermination = true`. Pre-existing PVCs and PVCs with `deleteOnSandboxTermination = false` (or unset) are only mounted; they are never deleted by sandbox delete, TTL expiry, or the orphan sweep. Managed PVCs are deleted on sandbox delete through the existing cleanup path and reconciled by the sweeper.
- EmptyDir and supported projected volumes map directly into the Pod spec.
- Unsupported volume features for this provider (for example Fast Sandbox-only options) are rejected before create.

### Expiration and namespace-scoped cleanup

The lifecycle server starts a sweeper when `workload_provider = "deployment"`. Each sweep:

1. Lists Deployments in the configured namespace or in tenant namespaces with the sandbox label selector.
2. Parses `opensandbox.io/expires-at` and skips entries without an expiration or with a future deadline.
3. Deletes expired Deployments using a `resourceVersion` precondition or JSON patch test, then deletes the matching Service and provider-owned side resources.
4. Reconciles side resources independently of the Deployment list: lists Services, image pull Secrets, egress signing Secrets, and managed PVCs that carry both the `opensandbox.io/id` label and the Deployment-provider marker (`opensandbox.io/workload-provider: deployment`, or an `ownerReference` to an `apps/v1` Deployment in the same namespace), and deletes any whose sandbox ID has no Deployment, so a crash between deleting the Deployment and its side resources, or an out-of-band Deployment deletion, cannot orphan them. Only provider-marked resources are considered: `KubernetesSandboxService` also stamps `opensandbox.io/id` on managed PVCs for BatchSandbox and AgentSandbox workloads, and those live claims must not be deleted when a Deployment provider shares the namespace. For PVCs the marker and `ownerReference` are only attached to opt-in managed claims (`deleteOnSandboxTermination = true`); pre-existing PVCs and opt-out PVCs (`deleteOnSandboxTermination = false` or unset) carry neither and are never deleted by the sweeper, so a PVC-backed sandbox whose workload is deleted on expiry keeps its volume. Side resources created within a short grace period are skipped so a sweep cannot race an in-flight create; owner references provide a second cleanup path through Kubernetes garbage collection.
5. Treats `404` and `409` as benign: `404` means already cleaned, `409` means the object changed and will be reconsidered on the next sweep.
6. Reapplies `opensandbox.io/metadata-label-overrides` to the current Pod labels (without touching `spec.template`) when a replacement Pod is observed.

Tenant namespace discovery uses the configured OSEP-0014 tenant provider. Complete TTL coverage across tenants requires an enumerable provider (`tenants.provider = "file"` or `"configmap"`, `supports_enumeration = true`), whose `list_tenants()` returns the full tenant set at startup and is kept current by reload/watch. With `tenants.provider = "http"` the provider cannot enumerate tenants: `HTTPTenantProvider.supports_enumeration` is false and `list_tenants()` only returns tenants observed through prior API-key lookups on that replica (cleared on restart), so an idle tenant's expired Deployments are not visited until that tenant sends a request. The sweeper therefore logs a startup warning when the tenant provider does not support enumeration and limits the cross-tenant expiry guarantee to namespaces returned by `list_tenants()`; operators that need guaranteed cross-tenant expiry must use `file` or `configmap` tenancy or an external inventory. Single-tenant deployments (no `[tenants]`) always sweep `kubernetes.namespace`.

A Kubernetes `Lease` (namespace-scoped `coordination.k8s.io/leases`) elects the active sweeper when multiple server replicas run; every replica still handles explicit `DELETE /sandboxes/{id}` and cleans up on create rollback. The server Role must grant `get`, `create`, and `update` on `coordination.k8s.io` `leases` in the namespace (plus `patch` if the election client uses patching); without those verbs the Lease cannot be acquired and the sweeper falls back to idempotent all-replica sweeping. If the Lease API is unavailable, the sweeper may run idempotently on all replicas with jitter, and the docs state the extra API load. The sweep interval and lease name are configurable under `[kubernetes]` with conservative defaults (for example 30 seconds and `opensandbox-deployment-sweeper`).

### Pause, resume, snapshots, and pools

These features require controller or snapshot semantics that a plain Deployment does not provide. The first phase returns explicit `501` errors from `pause_sandbox`, `resume_sandbox`, and snapshot routes when the provider reports unsupported, rather than accepting the request and doing nothing. Pool APIs return `501` unless a later phase adds a Deployment-based pool implementation.

### Observability

Expose the provider name in startup logs and existing lifecycle metrics/logs (`workload_provider=deployment`). Sweeper logs include namespace, sandbox ID, deadline, and delete outcome; sweeper counts can reuse existing server metrics without new labels. Kubernetes Events are emitted by the Deployment controller as usual.

### Implementation plan

1. Add `DeploymentProvider` and register it in `provider_factory.py` with unit tests for registration and config selection.
2. Implement Pod template construction reusing shared helpers, Deployment/Service create with rollback, get/list/delete, status mapping, and endpoint resolution.
3. Add execd injection, egress sidecar, image pull secret, volume, and metadata paths; reject unsupported request fields before create.
4. Implement expiration annotation updates and the leader-elected namespace-scoped sweeper with idempotent deletion, including the enumerable-tenant-provider check and startup warning for non-enumerable providers.
5. Add the Deployment-aware ingress gateway provider (`ProviderTypeDeployment`, `--provider-type=deployment`) with namespace/ClusterRole RBAC for Deployments and Pods.
6. Document configuration, RBAC Role examples for the server (including `coordination.k8s.io` `leases` `get`/`create`/`update` for sweeper leader election) and ingress gateway, supported/unsupported features, and migration notes in the Kubernetes deployment guide.
7. Add provider and gateway-resolver unit tests and an envtest/integration test that runs without any OpenSandbox CRDs.

## Test Plan

- Unit tests for provider registration, configuration selection, Pod/Deployment/Service construction, label/annotation bookkeeping, status mapping, expiration parsing, and unsupported-feature errors.
- Verify create records the initial Pod UID in `opensandbox.io/pod-uid` before returning and rolls back when no Pod is observed, and that a missing baseline fails closed as `Failed`/`PodBaselineMissing` instead of adopting a later Pod as the original.
- Create/get/list/renew/delete tests against a fake Kubernetes API and envtest with only namespace-scoped RBAC, no OpenSandbox CRDs or controller installed.
- Verify create rollback removes the Deployment and Service when Service creation or Secret creation fails.
- Verify a metadata patch updates Deployment metadata and live Pod labels without changing `spec.template`, the ReplicaSet, or the Pod UID, and that the override is reapplied to a replacement Pod.
- Verify a container restart (`restartCount > 0`) and a replacement Pod with a new UID (`restartCount == 0`) both map to `Failed`/`ContainerRestarted`, and that `ProgressDeadlineExceeded` stays `Pending` while the Deployment continues reconciling.
- Verify `deployment_reset_is_terminal = false`: a container restart and a replacement Pod keep the sandbox `Running` and surface `restartCount` and `resetReason`; `PodBaselineMissing` still fails closed.
- Verify PVC opt-in semantics: a pre-existing PVC and an opt-out PVC (`deleteOnSandboxTermination = false`) survive sandbox delete, TTL expiry, and the orphan sweep, while an opt-in managed PVC (`deleteOnSandboxTermination = true`) is deleted on sandbox delete and swept when orphaned.
- Verify status while a Deployment is being deleted reports `Terminating`, and that a missing Deployment follows the existing `404` behavior.
- Verify the sweeper removes provider-marked Service, image pull Secret, egress signing Secret, and managed PVC left behind after a Deployment delete crash or an out-of-band Deployment deletion, while leaving a live BatchSandbox/AgentSandbox PVC that shares the `opensandbox.io/id` label untouched.
- Verify `poolRef`, pause/resume, snapshot, and task-template requests return deterministic errors before creating resources.
- Verify renew updates the deadline with resource-version conflict handling, and a stale sweeper does not delete a renewed sandbox.
- Run two server replicas against the same namespace and verify the Lease elects one sweeper and expiry cleanup is idempotent.
- Verify the sweeper sweeps every tenant namespace with `file`/`configmap` tenant providers, and with `tenants.provider = "http"` sweeps only observed tenants and logs the non-enumerable warning.
- Verify execd injection and endpoint resolution through direct and Gateway paths, including secure-access tokens.
- Verify the ingress gateway `deployment` provider resolves a ready Deployment's Pod IP and secure-access token, rejects not-ready or replaced Pods and ambiguous IDs, and routes with only Deployment/Pod read RBAC (no CRDs).
- Verify egress sidecar creation and post-create network policy updates with an egress token annotation.
- Verify deleting a sandbox removes Deployment, Service, image pull Secret, egress signing Secret, and provider-owned PVCs, and is idempotent when called twice.

## Drawbacks

The provider relies on Deployments, which restart containers and do not represent one-shot sandbox completion. It has no controller to reconcile external edits, and expiration is handled by the server instead of the controller. Pooling, snapshots, and pause/resume need later work or remain on the BatchSandbox provider.

## Alternatives

- **Keep using `batchsandbox` with a namespace-scoped controller.** Requires the OpenSandbox controller and CRDs in the cluster, which is the blocker this proposal removes.
- **Use raw Pods directly.** A Pod has no built-in replacement or rollout status and a bare Pod is not managed by a controller; a Deployment gives standard status and ownership without a custom controller.
- **Use `agent-sandbox` or OpenKruise Agents.** Both require their own CRDs and controllers, so they do not solve the zero-CRD namespace-scoped deployment case.
- **Implement a standalone external service.** It would duplicate lifecycle API, endpoint lookup, egress, and SDK integration already present in the server. The provider registry is the intended extension point.

## Infrastructure Needed

Only the Kubernetes API server and standard namespace-scoped resources (`apps/v1` Deployments, `v1` Services, Pods, Secrets, PVCs, and `coordination.k8s.io` Leases for sweeper election). No OpenSandbox CRDs, controller, or cluster-admin permissions are required. In gateway mode the ingress gateway reads Deployments and Pods instead of BatchSandbox/AgentSandbox CRDs. The sandbox image must include execd or use the existing execd injection path.

## Upgrade & Migration Strategy

Existing `batchsandbox`, `agent-sandbox`, and Fast Sandbox configurations are unchanged. Operators opt in per deployment by setting `kubernetes.workload_provider = "deployment"` and granting the documented namespace Role. Sandboxes created by different providers are distinguished by labels and provider configuration; changing the provider does not migrate existing sandboxes, so operators drain or recreate them. Removing the provider setting restores the previous default. The feature is additive and does not change the lifecycle OpenAPI schema or generated SDKs.
