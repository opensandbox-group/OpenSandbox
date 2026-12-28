---
title: Feature Guides
description: Task-oriented guides for sandbox lifecycle, workload isolation, access control, cluster administration, and observability.
---

# Feature Guides

Use these guides to add capabilities to a working [sandbox application](/getting-started/) or operate an OpenSandbox [Kubernetes deployment](/deployment/). Check the [SDK capability matrix](/sdks/#capability-coverage) for per-language SDK support.

## Lifecycle, Templates & Snapshots

Manage sandbox startup, expiration, snapshots, and client-side warm pools:

- [Pause & Resume](/guides/pause-resume) — Commit sandbox state to a snapshot and restore it on demand.
- [Auto-Pause & Wake-on-Access](/guides/auto-pause-wake) — Pause idle Fast Sandbox instances automatically and wake them on incoming requests.
- [Renew-on-Access](/guides/renew-on-access) — Extend sandbox expiration automatically while ingress traffic is active.
- [Rootfs-Only Snapshots](/guides/rootfs-only-snapshots) — Capture near-zero-downtime, CPU-portable disk snapshots on Fast Sandbox.
- [QEMU VMState Snapshots](/guides/qemu-vmstate-snapshots) — Experimental process-level memory and device snapshots for QEMU workloads in `runc` containers.
- [OCI Templates](/guides/oci-templates) — Build and publish Golden Image templates to an OCI registry with `osb template create`.
- [Fast Sandbox Volumes](/guides/fast-sandbox-volumes) — Attach persistent `ext4` `virtio-blk` workspaces and shared read-only datasets to Fast Sandbox microVMs.
- [Lifecycle Hooks](/guides/lifecycle-hooks) — Run declarative `preStart` setup commands and `periodic` background jobs.
- [Client Pool](/guides/client-pool) — Maintain a client-side buffer of pre-created sandboxes for low-latency acquisition.
- [Sandbox Extensions](/guides/sandbox-extensions) — Pass provider-specific, experimental, and pool-selection parameters via `CreateSandboxRequest.extensions`.

## Workload Isolation & Runtimes

Control how processes and guest environments run inside sandboxes:

- [Isolation Sessions](/guides/isolation-sessions) — Run sub-millisecond `bubblewrap`-isolated bash sessions inside a single sandbox.
- [Filesystem Watch](/guides/filesystem-watch) — Stream the changes under a sandbox directory as they happen.
- [In-Sandbox Privilege Reduction](/guides/privilege-reduction) — Enforce capability, seccomp, and Landlock baselines inside the sandbox image.
- [Secure Container](/guides/secure-container) — Isolate untrusted workloads with gVisor, Kata Containers, or Firecracker microVMs.
- [Windows Sandbox](/guides/windows-sandbox) — Run KVM/QEMU-backed Windows guests through the standard sandbox lifecycle API.

## Access Control & Outbound Credentials

Protect inbound sandbox endpoints and broker outbound credentials without exposing secrets to workloads:

- [Secure Access](/guides/secure-access) — Authenticate inbound HTTP and WebSocket traffic using static tokens or signed short-lived URLs.
- [Credential Vault](/guides/credential-vault) — Inject API keys and auth headers into outbound HTTPS requests from the egress sidecar.
- [Egress Forward Mode](/guides/egress-forward-mode) — Tunnel all sandbox outbound TCP connections via HTTP CONNECT to a centralized egress gateway.

## Platform Administration & Cluster Security

Configure multi-tenancy, cluster network guardrails, scheduling, and failure recovery:

- [Developer Console](/guides/developer-console) — Deploy the optional web UI and BFF for sandbox lifecycle management.
- [Multi-Tenancy](/guides/multi-tenancy) — Isolate tenants across Kubernetes namespaces with per-tenant API keys.
- [Fast Sandbox System Authentication](/guides/fast-sandbox-system-auth) — Enable verified TLS and Kubernetes TokenRequest auth between Server, Ingress, and FastPath.
- [Fast Sandbox Volume Store](/guides/fast-sandbox-volume-setup) — Configure shared-filesystem `volumeStore` mounts, Helm values, volume-enabled `SandboxPool`s, and VirtIO-PCI template builds.
- [Sandbox Network Security](/guides/network-security) — Enforce cluster-wide private CIDR isolation, dangerous-domain blocks, and port caps.
- [Chained Upstream Proxy](/guides/egress-upstream-proxy) — Route sandbox outbound traffic through a mandatory corporate forward proxy.
- [Scan Detection and Quarantine](/guides/scan-detection) — Detect blocked network scans and automatically quarantine offending sidecars.
- [Resource-Aware Scheduling](/guides/resource-aware-scheduling) — Configure `LegacySlot` or `ResourceAware` overcommit scheduling for Fast Sandbox pools.
- [Soft Memory Reclamation](/guides/soft-memory-reclamation) — Opt-in watermark-driven L1 soft memory reclamation for short-idle Firecracker sandboxes on `ResourceAware` pools.
- [Pod Provision Failure Recovery](/guides/pod-recovery) — Automatically replace BatchSandbox pods stuck in startup provisioning failures.
- [Ingress HTTP Connection Pool](/guides/ingress-connection-pool) — Tune upstream idle connection pools for high-concurrency short-request workloads.

## Observability & Auditing

Export metrics, logs, syscalls, and kernel drop events across components:

- [Telemetry](/guides/telemetry) — OpenTelemetry metrics reference and OTLP exporter configuration for all components.
- [Node Agent Configuration](/guides/node-agent) — Collect sandbox stdout/stderr and optional syscalls to local files or OSS.
- [Kernel Drop Telemetry](/guides/egress-drop-telemetry) — Enable opt-in nftables drop counters and sampled blocked-packet audit logs.
