# OpenSandbox Roadmap

Last updated: 2026-12-18

This roadmap describes the intended project direction for roughly the next 12 months. It is a planning guide, not a release commitment. Implementation details are tracked through GitHub Issues, pull requests, and OpenSandbox Enhancement Proposals (OSEPs).

## Principles

- Keep public API contracts, SDKs, CLI behavior, implementation, examples, and documentation aligned.
- Prefer additive, backward-compatible changes for public interfaces.
- Use the OSEP process for major architecture, API, runtime, or security-model changes.
- Keep roadmap items focused on project direction instead of using this file as a full backlog.
- Move completed work into release notes, OSEP status, or stable documentation instead of keeping long historical task lists here.

## Current Focus: 2026 Q4 – 2027 H1

### Sandbox Runtime and Storage

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Pluggable Fastlet runtime drivers and Dragonball VMM | Implementing | [FSEP-0006](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0006-fastlet-direct-vm-runtime.md) | Fastlet's pluggable `SandboxRuntime`/`Backend` and `DirectVM` abstraction is implemented ([FSEP-0006](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0006-fastlet-direct-vm-runtime.md)) with the legacy driver removed; Dragonball VMM onboarding alongside Firecracker remains planned. |
| Persistent volumes and block storage | Implementing | [OSEP-0003](oseps/0003-volume-and-volumebinding-support.md), [OSEP-0037](oseps/0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md) | Close remaining runtime/backend gaps beyond Docker and Kubernetes `host`/`pvc`/`ossfs` mounts: implement host-backed shared-filesystem persistent volumes (such as JuiceFS) for Firecracker and Dragonball microVMs via `virtio-blk` ([OSEP-0037](oseps/0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md)), and support configurable rootfs sizes. |
| Fast Sandbox template, snapshot, and OverlayBD performance | Implementing | [OSEP-0028](oseps/0028-rootfs-only-create-overrides.md), [OCI templates guide](docs/guides/oci-templates.md) | Build on Firecracker OverlayBD OCI templates ([OSEP-0007](oseps/0007-fast-sandbox-runtime-support.md)) and RootfsOnly snapshots with chunked transfer, locality-aware caching, per-create resource overrides, broader runtime coverage, and further start/stop and concurrency optimizations in `overlaybd-ublk` and `overlaybd-kmld`. |
| Fast Sandbox ultra-high density and memory oversubscription | Implementing | [OSEP-0026](oseps/0026-resource-oversubscription-accounting-for-fast-sandbox.md), [resource-aware scheduling](docs/guides/resource-aware-scheduling.md), [soft memory reclamation](docs/guides/soft-memory-reclamation.md), [PR #2915](https://github.com/opensandbox-group/OpenSandbox/pull/2915) | Extend the implemented overcommit accounting, virtio-balloon free-page reporting, and experimental L1 soft memory reclamation with working-set-aware admission, KML-based memory sharing/reuse, and OOM-isolation guarantees. |
| Dynamic sandbox resource and rootfs resizing | Planned | TBD / OSEP needed | Evaluate CPU/memory resizing and configurable or expandable rootfs sizing for running or paused sandboxes. |
| In-sandbox privilege reduction and process QoS | Implementing | [OSEP-0018](oseps/0018-execd-as-sandbox-init.md), [OSEP-0031](oseps/0031-in-sandbox-process-qos-and-saturation-diagnostics.md), [privilege reduction guide](docs/guides/privilege-reduction.md) | Build on default-on `execd`-as-init hardening with server-managed `execd-ebpf` observation wiring, Fast Sandbox default hardening, and cgroup v2 process QoS isolation. |

### Scheduling and Control Plane

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Pluggable FastPath-to-Fastlet affinity scheduling | Planned | [Fast Sandbox scheduling](docs/architecture/fast-sandbox/scheduling.md), TBD / OSEP needed | Introduce pluggable affinity policies between FastPath and Fastlets to optimize extreme locality and custom placement strategies beyond default image-cache and load ranking. |
| Pause-to-resume transitional affinity | Implementing | [FSEP-0007](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0007-publishing-local-consumption-affinity.md) | OverlayBD/OCI local consumption, hard affinity to the producing Fastlet during `Publishing` transitions, and delayed checkpoint upload windows are implemented ([FSEP-0007](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0007-publishing-local-consumption-affinity.md)); Native/S3 Phase 3 support remains. |
| Fast Sandbox cross-CPU-model memory snapshots and scheduling | Implementing | [snapshot CPU compatibility guide](https://github.com/opensandbox-group/fast-sandbox/blob/main/docs/guides/snapshot-cpu-compatibility.md) | T2/T2A/FMS node qualification, CPU stepping labeling, and snapshot CPU-compatibility admission are implemented; per-microarchitecture multi-variant full-state template builds across heterogeneous fleets remain planned (RootfsOnly snapshots already avoid CPU-model pinning for cold-boot restores). |
| SandboxPool rollout and Fastlet upgrades | Implementing | [SandboxPool rolling upgrades design](https://github.com/opensandbox-group/fast-sandbox/blob/main/docs/design/sandboxpool-scaling-and-rolling-upgrades.md) | Non-disruptive `ResourceAware` `SandboxPool` rollouts with Fastlet draining, pre-draining blocked outdated Fastlets, and pause/resume migration across nodes are implemented; in-place Fastlet upgrades remain under evaluation. |
| Control-plane high availability and scalability | Implementing | [Fast Sandbox HA](docs/architecture/fast-sandbox/ha.md), TBD / OSEP needed | Ingress graceful rollout drain, HA chart defaults, FastPath pre-connect dial retry, server concurrency limiting, and heartbeat-gated `/readyz` are implemented; multi-replica Fast Sandbox (`N` FastPath instances paired with an optional leader-elected reconciler), reconciler sharding, and alternative state storage backends remain planned. |
| Paused sandbox CR compaction and apiserver scaling | Planned | TBD / OSEP needed | Evaluate pruning or offloading Kubernetes CRs from the apiserver once a sandbox completes pause to bound etcd and informer load in large fleets. |
| Thousand-node scheduling scale testing | Planned | [benchmark/](benchmark/README.md), TBD / OSEP needed | Run large-scale scheduling load tests at 1,000-node cluster scale to validate placement latency, admission throughput, and control-plane stability. |

### Security and Egress

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Zero-trust egress and credential brokering | Implementing | [OSEP-0022](oseps/0022-multi-sandbox-egress-control-plane.md), [OSEP-0023](oseps/0023-credential-bound-tls-interception.md), [OSEP-0025](oseps/0025-credential-vault-provider-spi.md), [credential vault guide](docs/guides/credential-vault.md) | Mature multi-sandbox egress, credential-bound TLS interception rollout, dynamic credential exchange with caller authentication, and vault hardening. |
| Centralized egress gateway forwarding | Implementing | [OSEP-0030](oseps/0030-egress-upstream-proxy-forward-mode.md), [egress forward mode guide](docs/guides/egress-forward-mode.md) | Extend transparent fail-closed `CONNECT` forwarding (implemented for Docker and non-pooled Kubernetes) to pooled and Fast Sandbox workloads for external gateways such as agentgateway. |
| Egress data-plane performance optimization | Implementing | [egress benchmarks](components/egress/docs/benchmark.md), [benchmark/](benchmark/README.md) | Direct netlink batching, sharded commit locks, batched nftables commits, PATCH policy fast path, non-blocking classic mitmproxy pull mode, per-Subject containment, and the `egress-scale` benchmark suite are implemented; further high-density tuning and eBPF-based data-plane acceleration remain under evaluation. |
| System-level control-plane authentication | Implementing | [OSEP-0032](oseps/0032-fastpath-caller-authentication.md), [FSEP-0003](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0003-fastlet-control-auth.md), [Fast Sandbox system auth guide](docs/guides/fast-sandbox-system-auth.md) | FastPath caller authentication ([OSEP-0032](oseps/0032-fastpath-caller-authentication.md)) is implemented; continue hardening Fastlet control authentication ([FSEP-0003](https://github.com/opensandbox-group/fast-sandbox/blob/main/fseps/0003-fastlet-control-auth.md)) and remaining service-to-service boundaries over TLS. |
| Network isolation guidance | Ongoing | [network security guide](docs/guides/network-security.md) | Continue documenting safe defaults and practical isolation patterns. |

### SDKs and Developer Experience

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| SDK parity and MCP interface | Ongoing | [sdks/](sdks/), [specs/](specs/README.md), [OSEP-0033](oseps/0033-mcp-native-oauth-resource-server.md), [OSEP-0036](oseps/0036-filesystem-watch-api.md) | Keep Python, Go, Kotlin, JavaScript/TypeScript, C# SDKs, and `opensandbox-mcp` (including native OAuth 2.1 for Streamable HTTP) aligned with public specs. |
| CLI usability and extensibility | Ongoing | [cli/](cli/README.md) | Continue improving `osb` lifecycle, terminal, diagnostics, agent-skill, and plugin workflows. |
| Developer console and lifecycle history | Implementing | [console/](console/README.md), [developer console guide](docs/guides/developer-console.md), [OSEP-0029](oseps/0029-optional-postgresql-sandbox-lifecycle-history.md) | Optional PostgreSQL lifecycle history ([OSEP-0029](oseps/0029-optional-postgresql-sandbox-lifecycle-history.md)) is implemented in the server; continue maturing the optional BFF + React console and operational visibility. |
| Optional E2B ecosystem compatibility | Implementing | [OSEP-0027](oseps/0027-optional-e2b-compatibility.md), [components/e2b-shim/](components/e2b-shim/) | Optional adapter/router shim (`components/e2b-shim`) is under active implementation—covering the native sandbox lifecycle client, token derivation, template mapping, and metadata/timeout rules—without altering native OpenSandbox contracts. |

### Observability and Operations

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| End-to-end tracing, metrics, and Grafana dashboards | Implementing | [OSEP-0010](oseps/0010-opentelemetry-instrumentation.md), [OSEP-0034](oseps/0034-fast-sandbox-overlaybd-benchmark-and-tracing.md), [telemetry guide](docs/guides/telemetry.md) | Complete end-to-end OpenTelemetry tracing and metrics across server, FastPath, Fastlet, egress, ingress, and execd, and provide ready-to-use Grafana dashboard templates. |
| Node and Fastlet pressure eviction and draining | Planned | TBD / OSEP needed | Validate real-world Fastlet cgroup pressure eviction behavior and introduce graceful, operations-aligned eviction and draining coordinated with FastPath for single-node and single-Fastlet pressure relief. |
| Fast Sandbox in-place rollout reliability | Implementing | [SandboxPool rolling upgrades design](https://github.com/opensandbox-group/fast-sandbox/blob/main/docs/design/sandboxpool-scaling-and-rolling-upgrades.md), [benchmark/](benchmark/README.md) | End-to-end rollout hardening across Fast Sandbox control-plane, `firecracker-runtime`, and Fastlet—including node create fencing, UDS retry alignment, graceful `SIGTERM`/`SIGINT` shutdown, and the `rollout-disruption` benchmark suite—is underway to prevent disrupting active sandboxes. |
| Sandbox stdout/stderr collection | Implementing | [OSEP-0019](oseps/0019-node-agent-sandbox-collection.md), [node agent guide](docs/guides/node-agent.md) | Node-level container log, Firecracker `vm-console`, and optional syscall collection with Helm chart are implemented; complete the real-OSS fault suite and published 24-hour soak report before GA. |
| Performance benchmarking and regression baselines | Implementing | [OSEP-0034](oseps/0034-fast-sandbox-overlaybd-benchmark-and-tracing.md), [benchmarks overview](docs/benchmarks/index.md), [benchmark/](benchmark/README.md), [PR #3065](https://github.com/opensandbox-group/OpenSandbox/pull/3065) | Standardize repeatable in-cluster latency, throughput, density, and tracing benchmarks via `opensandbox-bench` with archived release baselines. |
| Kubernetes deployment | Ongoing | [kubernetes/](kubernetes/README.md), [Helm charts](manifests/charts/) | Keep self-hosted deployment, umbrella chart, and operational documentation current. |

### Public Contracts, Community, and Governance

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Lifecycle API stability | Ongoing | [specs/](specs/README.md), [OSEPs](oseps/README.md) | Preserve compatibility and require clear migration paths for user-visible changes across unified `1.x` umbrella releases ([OSEP-0016](oseps/0016-unified-umbrella-release-governance.md)). |
| Public and security documentation governance | Ongoing | [docs/](docs/), [SECURITY.md](SECURITY.md) | Continuously govern public documentation, architecture guides, vulnerability reporting, and deployment guidance so docs stay accurate, structured, and aligned with releases. |
| Codebase architecture and maintainability | Ongoing | [AGENTS.md](AGENTS.md) | Govern repository structure, module boundaries, and code clarity so the codebase is easy to navigate and maintain for both human contributors and coding agents. |
| Benchmark-driven system self-improvement (RSI) | Planned | [benchmark/](benchmark/README.md), [OSEP-0034](oseps/0034-fast-sandbox-overlaybd-benchmark-and-tracing.md) | Explore closed-loop system optimization (recursive self-improvement) built on reproducible `opensandbox-bench` environments and verifiable regression baselines. |
| Open-source ecosystem integrations | Ongoing | [examples/](examples/), [docs/examples/](docs/examples/index.md) | Expand bidirectional collaborations with open-source projects—both getting OpenSandbox (`osb` and SDKs) integrated into external frameworks and integrating community projects into OpenSandbox. |
| Community outreach and technical advocacy | Ongoing | [docs/](docs/), [CHARTER.md](CHARTER.md) | Publish technical articles, architecture blogs, and conference talks to share engineering lessons and grow the contributor community. |
| Open project governance and OSEP progression | Ongoing | [CHARTER.md](CHARTER.md), [GOVERNANCE.md](GOVERNANCE.md), [MAINTAINERS.md](MAINTAINERS.md), [CONTRIBUTING.md](CONTRIBUTING.md), [OSEPs](oseps/README.md) | Operate transparently under the AAIF Charter and TSC process and keep community proposals moving steadily from draft to implementation. |

## Not Currently Planned

- Freezing the public API against additive evolution before cross-runtime lifecycle semantics and SDK parity are fully mature.
- Breaking public specs, SDK interfaces, CLI behavior, or documented workflows without an OSEP and migration path.
- Provider-specific features that cannot be documented, tested, or isolated cleanly from the public API surface.
- Fixed-calendar release trains beyond the lightweight unified umbrella release process ([OSEP-0016](oseps/0016-unified-umbrella-release-governance.md)) before maintainer capacity warrants it.

## How Roadmap Items Are Managed

- Small work is tracked as GitHub Issues and pull requests.
- Major features, architecture changes, public API changes, runtime behavior changes, and security-model changes start with an OSEP.
- Active roadmap entries should link to an issue, PR, OSEP, or documentation page once a stable tracking location exists.
- Completed work should be reflected in release notes, implemented OSEPs, and user documentation rather than remaining as an active roadmap item.
- Maintainers should review this file at least quarterly, or whenever a major OSEP changes status.
