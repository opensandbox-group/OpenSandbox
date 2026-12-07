# OpenSandbox Roadmap

Last updated: 2026-12-07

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
| Pluggable Fastlet runtime drivers and Dragonball VMM | Planned | TBD / OSEP needed | Refactor Fastlet's runtime driver abstraction to make onboarding alternative VMMs cleaner, and add Dragonball VMM support alongside Firecracker. |
| Persistent volumes and block storage | Implementing | [OSEP-0003](oseps/0003-volume-and-volumebinding-support.md) | Close remaining runtime/backend gaps beyond Docker and Kubernetes `host`/`pvc`/`ossfs` mounts: explore mounting host-backed persistent storage (such as JuiceFS) into Firecracker and Dragonball microVMs via `virtio-blk`, and support configurable rootfs sizes. |
| Automated lifecycle management | Implementing | [OSEP-0024](oseps/0024-auto-pause-and-wake-on-access-for-fast-sandbox.md), [auto-pause guide](docs/guides/auto-pause-wake.md) | Auto-pause and wake-on-access are implemented for Fast Sandbox; extend the idle-pause and wake-on-access model to Pod-backed Docker and Kubernetes runtimes. |
| Fast Sandbox template, snapshot, and OverlayBD performance | Implementing | [OSEP-0028](oseps/0028-rootfs-only-create-overrides.md), [OCI templates guide](docs/guides/oci-templates.md) | Build on Firecracker OverlayBD OCI templates ([OSEP-0007](oseps/0007-fast-sandbox-runtime-support.md)) and RootfsOnly snapshots with chunked transfer, locality-aware caching, per-create resource overrides, broader runtime coverage, and further start/stop and concurrency optimizations in `overlaybd-ublk` and `overlaybd-kmld`. |
| Fast Sandbox ultra-high density and memory oversubscription | Implementing | [OSEP-0026](oseps/0026-resource-oversubscription-accounting-for-fast-sandbox.md), [resource-aware scheduling](docs/guides/resource-aware-scheduling.md), [PR #2915](https://github.com/opensandbox-group/OpenSandbox/pull/2915) | Extend the implemented overcommit accounting and virtio-balloon free-page reporting with working-set-aware admission, bounded active reclaim, KML-based memory sharing/reuse, and OOM-isolation guarantees. |
| Dynamic sandbox resource and rootfs resizing | Planned | TBD / OSEP needed | Evaluate CPU/memory resizing and configurable or expandable rootfs sizing for running or paused sandboxes. |
| In-sandbox privilege reduction and process QoS | Implementing | [OSEP-0018](oseps/0018-execd-as-sandbox-init.md), [OSEP-0031](oseps/0031-in-sandbox-process-qos-and-saturation-diagnostics.md), [privilege reduction guide](docs/guides/privilege-reduction.md) | Build on default-on `execd`-as-init hardening with server-managed `execd-ebpf` observation wiring, Fast Sandbox default hardening, and cgroup v2 process QoS isolation. |
| Isolated execution sessions | Implementing | [OSEP-0013](oseps/0013-isolated-execution-api.md), [isolation sessions guide](docs/guides/isolation-sessions.md) | Complete remaining phase 2 artifact diff and commit workflows on top of the implemented bubblewrap isolated-session runtime and SDK APIs. |

### Scheduling and Control Plane

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Pluggable FastPath-to-Fastlet affinity scheduling | Planned | [Fast Sandbox scheduling](docs/architecture/fast-sandbox/scheduling.md), TBD / OSEP needed | Introduce pluggable affinity policies between FastPath and Fastlets to optimize extreme locality and custom placement strategies beyond default image-cache and load ranking. |
| Pause-to-resume transitional affinity | Planned | TBD / OSEP needed | Enforce placement affinity during pause-to-resume transitions so FastPath only admits sandboxes back onto their pre-pause Fastlet while transitional state is active. |
| Fast Sandbox cross-CPU-model memory snapshots and scheduling | Planned | TBD / OSEP needed | Build full-state memory-snapshot template variants per CPU microarchitecture and schedule restores onto matching Fastlet hosts across heterogeneous fleets (RootfsOnly snapshots already avoid CPU-model pinning for cold-boot restores). |
| SandboxPool rollout and Fastlet upgrades | Planned | TBD / OSEP needed | Support non-disruptive `SandboxPool` rollouts by draining target Fastlets (waiting a configurable grace window before pausing and resuming sandboxes across nodes) and evaluate in-place Fastlet upgrades. |
| Control-plane high availability and scalability | Planned | [Fast Sandbox HA](docs/architecture/fast-sandbox/ha.md), TBD / OSEP needed | Evolve beyond single-replica Fast Sandbox control plane to multi-replica Lifecycle Server and HA Fast Sandbox (`N` FastPath instances paired with an optional leader-elected reconciler), evaluate reconciler sharding and alternative state storage backends, and harden HA posture for ingress and node agent. |
| Paused sandbox CR compaction and apiserver scaling | Planned | TBD / OSEP needed | Evaluate pruning or offloading Kubernetes CRs from the apiserver once a sandbox completes pause to bound etcd and informer load in large fleets. |
| Thousand-node scheduling scale testing | Planned | [benchmark/](benchmark/README.md), TBD / OSEP needed | Run large-scale scheduling load tests at 1,000-node cluster scale to validate placement latency, admission throughput, and control-plane stability. |

### Security and Egress

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| Zero-trust egress and credential brokering | Implementing | [OSEP-0022](oseps/0022-multi-sandbox-egress-control-plane.md), [OSEP-0023](oseps/0023-credential-bound-tls-interception.md), [OSEP-0025](oseps/0025-credential-vault-provider-spi.md), [credential vault guide](docs/guides/credential-vault.md) | Mature multi-sandbox egress, credential-bound TLS interception rollout, dynamic credential exchange with caller authentication, and vault hardening. |
| Centralized egress gateway forwarding | Implementing | [OSEP-0030](oseps/0030-egress-upstream-proxy-forward-mode.md), [egress forward mode guide](docs/guides/egress-forward-mode.md) | Extend transparent fail-closed `CONNECT` forwarding (implemented for Docker and non-pooled Kubernetes) to pooled and Fast Sandbox workloads for external gateways such as agentgateway. |
| Egress data-plane performance optimization | Planned | TBD / OSEP needed | Optimize egress throughput and tail latency under high sandbox density, and evaluate whether eBPF-based data-plane acceleration should be introduced. |
| System-level control-plane authentication | Implementing | [OSEP-0032](oseps/0032-fastpath-caller-authentication.md), [Fast Sandbox system auth guide](docs/guides/fast-sandbox-system-auth.md) | Harden service-to-service boundaries across lifecycle server, ingress, and FastPath/Fastlet using Kubernetes-backed caller authentication over TLS. |
| Network isolation guidance | Ongoing | [network security guide](docs/guides/network-security.md) | Continue documenting safe defaults and practical isolation patterns. |

### SDKs and Developer Experience

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| SDK parity and MCP interface | Ongoing | [sdks/](sdks/), [specs/](specs/README.md), [OSEP-0033](oseps/0033-mcp-native-oauth-resource-server.md) | Keep Python, Go, Kotlin, JavaScript/TypeScript, C# SDKs, and `opensandbox-mcp` (including native OAuth 2.1 for Streamable HTTP) aligned with public specs. |
| CLI usability and extensibility | Ongoing | [cli/](cli/README.md) | Continue improving `osb` lifecycle, terminal, diagnostics, agent-skill, and plugin workflows. |
| Developer console and lifecycle history | Implementing | [console/](console/README.md), [developer console guide](docs/guides/developer-console.md), [OSEP-0029](oseps/0029-optional-postgresql-sandbox-lifecycle-history.md) | Mature the optional BFF + React console and add opt-in PostgreSQL lifecycle history for operational visibility. |
| Optional E2B ecosystem compatibility | Planned | [OSEP-0027](oseps/0027-optional-e2b-compatibility.md) | Evaluate an optional adapter/router shim (`components/e2b-shim`) enabling core E2B SDK agent workflows without altering native OpenSandbox contracts. |

### Observability and Operations

| Area | Status | Tracking | Notes |
|------|--------|----------|-------|
| End-to-end tracing, metrics, and Grafana dashboards | Implementing | [OSEP-0010](oseps/0010-opentelemetry-instrumentation.md), [OSEP-0034](oseps/0034-fast-sandbox-overlaybd-benchmark-and-tracing.md), [telemetry guide](docs/guides/telemetry.md) | Complete end-to-end OpenTelemetry tracing and metrics across server, FastPath, Fastlet, egress, ingress, and execd, and provide ready-to-use Grafana dashboard templates. |
| Node and Fastlet pressure eviction and draining | Planned | TBD / OSEP needed | Validate real-world Fastlet cgroup pressure eviction behavior and introduce graceful, operations-aligned eviction and draining coordinated with FastPath for single-node and single-Fastlet pressure relief. |
| Fast Sandbox in-place rollout reliability | Planned | TBD / OSEP needed | Harden end-to-end in-place rollout reliability across Fast Sandbox control-plane, node-runtime, and Fastlet components without disrupting active sandboxes. |
| Sandbox stdout/stderr collection | Implementing | [OSEP-0019](oseps/0019-node-agent-sandbox-collection.md), [node agent guide](docs/guides/node-agent.md) | Node-level container log, Firecracker `vm-console`, and optional syscall collection with Helm chart are implemented; complete the real-OSS fault suite and published 24-hour soak report before GA. |
| Agent in-sandbox audit trail | Planned | TBD / OSEP needed | Define auditable records for agent actions inside sandboxes—command/session execution, file operations, network access, identity context, retention, and privacy boundaries—building on [OSEP-0018](oseps/0018-execd-as-sandbox-init.md), [OSEP-0019](oseps/0019-node-agent-sandbox-collection.md), and [OSEP-0029](oseps/0029-optional-postgresql-sandbox-lifecycle-history.md). |
| Performance benchmarking and regression baselines | Implementing | [OSEP-0034](oseps/0034-fast-sandbox-overlaybd-benchmark-and-tracing.md), [benchmark/](benchmark/README.md), [PR #3065](https://github.com/opensandbox-group/OpenSandbox/pull/3065) | Standardize repeatable in-cluster latency, throughput, density, and tracing benchmarks via `opensandbox-bench` with archived release baselines. |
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
