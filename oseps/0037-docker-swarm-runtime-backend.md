---
title: Docker Swarm Runtime Backend
authors:
  - "linchen"
creation-date: 2026-12-12
last-updated: 2026-12-12
status: draft
---

# OSEP-0037: Docker Swarm Runtime Backend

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

Add Docker Swarm as an opt-in runtime for Linux sandboxes. The lifecycle server creates one Swarm service per sandbox, and the OpenSandbox ingress gateway routes execution and application traffic to that sandbox on its assigned worker. This proposal addresses [issue #2636](https://github.com/opensandbox-group/OpenSandbox/issues/2636).

## Motivation

Self-hosted operators with an existing Swarm cluster need the same OpenSandbox API they use on a single Docker host or a Kubernetes cluster. Swarm can place sandbox workloads across worker nodes and enforce per-task resource limits, while OpenSandbox can retain ownership of sandbox identity, expiration, and endpoint access.

### Goals

- Schedule sandboxes on eligible Linux workers using operator-defined placement constraints and per-sandbox CPU and memory limits.
- Use the existing lifecycle API for creation, status, listing, metadata, expiration renewal, and deletion.
- Use the existing endpoint API and SDKs for commands, files, terminals, and HTTP or WebSocket services inside a sandbox on any eligible worker.
- Restore lifecycle tracking after a server restart and prevent a replacement task from inheriting a previous task's sandbox identity.

### Non-Goals

- Live migration, task failover with state transfer, or server high availability in the first release.
- Snapshots, pause/resume, warm pools, volumes, Windows, alternate OCI runtimes, and Kubernetes feature parity in the first release.
- Arbitrary IPv4/IPv6 or TCP/UDP service publication outside the existing HTTP and WebSocket ingress contract.

## Requirements

- Deploy one lifecycle server and one ingress gateway against a Linux Swarm manager. Eligible workers must be able to pull the prepared sandbox images from a registry.
- Restrict Docker Engine access to trusted lifecycle-server code. Sandbox tasks and the ingress gateway run without a daemon socket or manager credentials.
- Preserve per-sandbox access boundaries on the data path. A sandbox must be unable to reach a peer's private address, bypass gateway authentication, or use an endpoint for another sandbox.
- Use the existing lifecycle and endpoint request and response shapes. Reject unsupported requested features explicitly before provisioning resources.

## Proposal

Add an in-tree implementation of the server's [`SandboxService`](../server/opensandbox_server/services/sandbox_service.py) interface and a matching [ingress provider](../components/ingress/pkg/sandbox/provider.go). The proposed runtime selector is `runtime.type = "swarm"`, with a dedicated configuration block for the deployment scope, operator-defined placement constraints, and the prepared image catalog. The server and gateway continue to expose their existing APIs.

The lifecycle server owns the Swarm service, private overlay, and trusted relay for each sandbox. The relay joins its sandbox overlay and the management bridge. Ingress uses the existing proxy and access checks, resolves each request through an authenticated management interface, and forwards over the trusted bridge.

### Notes/Constraints/Caveats

- The first release uses a single manager-local lifecycle server and Ingress gateway. Each relay is a manager-local container with a distinct credential and one sandbox overlay attachment. Sandbox services can run on any eligible worker. [Docker overlay networks](https://docs.docker.com/engine/network/drivers/overlay/)
- The sandbox overlay is internal. The first release provides inbound execution and application access and blocks external egress. Requests for `networkPolicy` or credential proxying receive an explicit unsupported-feature error.
- Pause is optional in the lifecycle specification. Pause and resume return a conflict with a runtime-specific reason. Scaling a Swarm service to zero destroys the running task and its writable layer. [Lifecycle specification](../specs/sandbox-lifecycle.yml) · [Docker service scale](https://docs.docker.com/reference/cli/docker/service/scale/)

### Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| Lateral access over the overlay or through the gateway | Give each sandbox an encrypted internal overlay. The relay listens on its management address, authenticates requests, dials from its overlay address, and runs with IP forwarding disabled. |
| Requests reach a different task after churn or address reuse | Require each route to match the managed service ID, recorded task ID, and overlay ID. A relay authenticates with a credential scoped to those IDs, and removing it closes its active connections before the overlay is released. |
| Expiry races with renewal, deletion, or manager outages | Serialize updates per sandbox with one lifecycle process and re-read the current expiry immediately before cleanup. Use the Swarm service version on metadata updates. Deny new routes when deletion starts. Retry cleanup and restore it at startup. |
| Manager permissions or credentials leak into the data plane | Give manager access only to the lifecycle server and keep its resolver on a separate authenticated management connection. Filter reserved environment variables and strip gateway access credentials before forwarding traffic. |
| Per-sandbox networks exhaust network or address capacity | Measure network creation and gateway attachment limits on a real cluster. Limit concurrent sandbox creation by a tested capacity and surface allocation failures explicitly. |

## Design Details

### Scheduling and bootstrap

- Generate an OpenSandbox UUID and create a labelled internal overlay plus a replicated Swarm service with one task. Use a deployment-scoped service name and reserved labels for object discovery. Combine the default `node.role == worker` and Linux eligibility constraints with operator constraints and compatible image platforms. Map CPU and memory limits to Swarm task limits and requests to reservations. Reject unsupported resource types and unsatisfiable platform requests explicitly.
- Use an operator-managed catalog that maps each accepted request image to a prepared image pinned by digest. Prepare it from the requested base image and matching OpenSandbox execd release. Package the bootstrap, execd, and required launcher artifacts into the image and start the existing bootstrap with the requested entrypoint. Swarm workers can pull these images without node-local staging. Docker Configs have a 500 KB limit. [Docker Configs](https://docs.docker.com/engine/swarm/configs/)
- Set the Swarm restart condition to `none`. Persist the first accepted task ID before reporting the sandbox `Running` or returning a usable route. Require a running task and successful execd readiness probe through the gateway. If a manager reports another task after the binding, revoke the route and transition the sandbox to `Failed`. No replacement task is eligible to receive traffic under that sandbox ID.

### Lifecycle and recovery

- Persist sandbox ownership scope, creation deadline, expiration, user metadata, and task binding on managed Swarm resources. Recover owned services and expired resources after server restart, with bounded retries for manager failures. A sandbox without an expiration remains until explicit deletion or failed provisioning cleanup.
- Project task state into lifecycle status. Scheduling and startup are `Pending`, readiness is `Running`, and startup timeout, task failure, or worker loss produces a terminal state. Gateway or manager unavailability returns a retriable error and blocks new routing until ownership and readiness can be verified.
- Make explicit deletion and expiration use the same cleanup path. Revoke routing, remove the relay and service, and remove the network after the task leaves. Reconciliation retries partial cleanup and only collects objects that carry matching ownership labels.

### Endpoint resolution

- Return the configured gateway address for each requested sandbox port and the existing `OPENSANDBOX-SECURE-ACCESS` header in `Endpoint.headers`. Use the existing signed-route format when clients supply `expires`. Clients can obtain the locator while the task is starting and then poll execd readiness. The gateway forwards requests only after a ready task is bound. Every sandbox has a gateway access credential, and endpoint lookup uses the lifecycle API's authorization. [OSEP-0011](0011-secure-access-endpoint.md)
- Resolve the sandbox UUID and validated port to the recorded task's attachment on the expected overlay. Check ownership, lifecycle state, expiration, and attachment on the trusted side before dialing. Route execd requests on port 44772 and service traffic on the caller's requested port under the same rules. Reuse the ingress gateway's HTTP streaming and WebSocket handling.
- Authenticate the Ingress resolver with a deployment key. Each relay listens on the management bridge and accepts a relay credential for its bound task. Ingress injects this credential after checking public access, and the relay removes it before sending the request to the sandbox.

## Test Plan

- Unit tests cover service spec translation, image selection, task-state mapping, metadata patching, endpoint authorization, task binding, startup rollback, and manager error handling.
- Integration tests use one manager and two Linux workers labelled for placement. Create sandboxes on both workers, assert CPU and memory settings on the tasks, and use an unchanged SDK to run a command, round-trip a file, open a terminal, and call an HTTP and WebSocket service on a non-execd port.
- Verify sandbox-to-sandbox and sandbox-to-management isolation, rejection of unauthenticated and cross-sandbox gateway access, and denial of routes with stale task or overlay IDs. Repeat during rapid network deletion and reallocation.
- Restart the lifecycle server and gateway, renew one expiration, let another expire, and delete a third. Verify task identity and remaining deadlines after recovery. Drain a worker and verify that no replacement inherits the previous endpoint. Inject failures between service removal and network cleanup and verify reconciliation leaves no orphaned resources.
- Run the Docker and Kubernetes regression suites with the new runtime disabled. Verify invalid Swarm configuration fails startup with an actionable message.

## Drawbacks

The first release requires prepared sandbox images, a manager-local gateway, and one overlay and relay per sandbox. Image preparation adds an operator workflow. Relays add a network hop and consume manager resources. A manager or gateway outage temporarily interrupts new endpoint connections.

## Alternatives

- Publish task ports using the Swarm routing mesh. Published ports listen on every Swarm node and need explicit gateway-bypass controls. Publishing new ports also adds service updates to the endpoint lookup path. [Docker routing mesh](https://docs.docker.com/engine/swarm/ingress/)
- Use one shared sandbox overlay. All services on that network can reach one another's ports, so this approach requires a separate, enforced network isolation mechanism. [Docker Swarm service networking](https://docs.docker.com/engine/swarm/networking/)
- Attach a single Ingress gateway to every sandbox overlay. This saves relay processes but requires a way to fence all upstream dials against overlay identity and address reuse in the shared network namespace.
- Keep the provider out of tree. A standalone implementation can validate the design against the existing lifecycle contract. Shipping it as a plugin inside the OpenSandbox server would require an external registration contract for both the lifecycle service and the ingress provider. Maintainer review should confirm the preferred distribution model.

## Infrastructure Needed

Use a Linux Swarm test environment with one manager and two workers, a registry reachable by the workers, and support for encrypted overlay networking. Establish the cross-node route and isolation test before committing to configuration and gateway interfaces.

## Upgrade & Migration Strategy

Deploy a separate OpenSandbox instance with the Swarm runtime, prepared image catalog, and its own gateway endpoint. Existing Docker and Kubernetes installations retain their runtime settings. Moving workloads across runtimes requires recreating sandboxes through the destination lifecycle endpoint.
