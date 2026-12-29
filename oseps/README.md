# OpenSandbox Enhancement Proposals

See the [OSEP contributing](CONTRIBUTING.md) for information on OSEPs and how to create and merge them.

This is the complete list of OpenSandbox Enhancement Proposals:

|                            OSEP                            |                   Title                    |    Status     | Last Updated |
|:----------------------------------------------------------:|:------------------------------------------:|:-------------:|:------------:|
|       [OSEP-0001](0001-fqdn-based-egress-control.md)       |         FQDN-based Egress Control          |  implemented  |  2026-01-22  |
| [OSEP-0002](0002-kubernetes-sigs-agent-sandbox-support.md) |   kubernetes-sigs/agent-sandbox Support    |  implemented  |  2026-01-23  |
|   [OSEP-0003](0003-volume-and-volumebinding-support.md)    |               Volume Support               |  implemented  |  2026-12-26  |
|       [OSEP-0004](0004-secure-container-runtime.md)        | Pluggable Secure Container Runtime Support |  implemented  |  2026-07-27  |
|       [OSEP-0005](0005-client-side-sandbox-pool.md)        |          Client-Side Sandbox Pool          |  implemented  |  2026-07-27  |
|           [OSEP-0006](0006-developer-console.md)           |  Developer Console for Sandbox Operations  |   withdrawn   |  2026-11-09  |
|     [OSEP-0007](0007-fast-sandbox-runtime-support.md)      |      Fast Sandbox Runtime Integration      |  implemented  |  2026-09-11  |
|     [OSEP-0008](0008-pause-resume-rootfs-snapshot.md)      |    Pause and Resume via Rootfs Snapshot    |  implemented  |  2026-03-13  |
| [OSEP-0009](0009-auto-renew-sandbox-on-ingress-access.md)  |    Auto-Renew Sandbox on Ingress Access    |  implemented  |  2026-03-23  |
| [OSEP-0010](0010-opentelemetry-instrumentation.md)             |      OpenTelemetry Metrics and Logs (execd, egress, and ingress)           |  implemented  |  2026-07-03  |
| [OSEP-0011](0011-secure-access-endpoint.md)                    |      Secure Access on GetEndpoint and Signed Endpoint                     |  implemented  |  2026-04-25  |
| [OSEP-0012](0012-credential-vault.md)                          |      Credential Vault and Credential Proxy                                |  implemented  |  2026-06-23  |
| [OSEP-0013](0013-isolated-execution-api.md)                    |      Isolated Execution API                                               |  implemented  |  2026-12-07  |
| [OSEP-0014](0014-multi-tenancy.md)                             |      Multi-Tenancy Support for Kubernetes Runtime                         |  implemented  |  2026-12-03  |
| [OSEP-0015](0015-pod-snapshot.md)                              |      Spec-Driven Pod Snapshot for Pause and Resume                        |  implemented  |  2026-06-27  |
| [OSEP-0016](0016-unified-umbrella-release-governance.md)       |      Unified Umbrella Release Governance                                  |  implemented  |  2026-09-21  |
| [OSEP-0017](0017-resilient-sdk-transport.md)                   |      Resilient SDK Transport                                              |  implemented  |  2026-07-22  |
| [OSEP-0018](0018-execd-as-sandbox-init.md)                     |      execd as Sandbox Init                                                | implementing  |  2026-11-13  |
| [OSEP-0019](0019-node-agent-sandbox-collection.md)             |      Node Agent for Node-Level Sandbox Collection                         | implementing  |  2026-08-27  |
| [OSEP-0020](0020-sandbox-lifecycle-hooks.md)                   |      Sandbox Lifecycle Hooks                                             | implementing  |  2026-12-22  |
| [OSEP-0021](0021-scalable-asynchronous-client-side-pool-warmup.md) |      Scalable Asynchronous Client-Side Pool Warmup                      |  implemented  |  2026-08-19  |
| [OSEP-0022](0022-multi-sandbox-egress-control-plane.md)        |      Multi-Sandbox Egress Control Plane                                  |  implemented  |  2026-12-26  |
| [OSEP-0023](0023-credential-bound-tls-interception.md)          |      Credential-Bound TLS Interception                                    | implementing  |  2026-12-23  |
| [OSEP-0024](0024-auto-pause-and-wake-on-access-for-fast-sandbox.md) |      Auto-Pause and Wake-on-Access for Fast Sandbox                  |  implemented  |  2026-10-13  |
| [OSEP-0025](0025-credential-vault-provider-spi.md)             |      Credential Vault Exchange and Delegated Header Resolution           |  implemented  |  2026-12-26  |
| [OSEP-0026](0026-resource-oversubscription-accounting-for-fast-sandbox.md) |      Resource Oversubscription Accounting for Fast Sandbox       |  implemented  |  2026-11-09  |
| [OSEP-0027](0027-optional-e2b-compatibility.md)              |      Optional E2B Compatibility for Core Agent Workflows                 | implementing  |  2026-12-26  |
| [OSEP-0028](0028-rootfs-only-create-overrides.md) | CPU and Memory Overrides for Rootfs-Only Sandbox Creation | implemented | 2026-12-10 |
| [OSEP-0029](0029-optional-postgresql-sandbox-lifecycle-history.md)       |      Optional PostgreSQL Sandbox Lifecycle History               | implementing  |  2026-12-10  |
| [OSEP-0030](0030-egress-upstream-proxy-forward-mode.md)        |      Egress Upstream Proxy Forward Mode                                  | implementing  |  2026-11-25  |
| [OSEP-0031](0031-in-sandbox-process-qos-and-saturation-diagnostics.md) |      In-Sandbox Process QoS and Saturation Diagnostics            | implementing  |  2026-11-26  |
| [OSEP-0032](0032-fastpath-caller-authentication.md) | FastPath Caller Authentication | implemented | 2026-12-10 |
| [OSEP-0033](0033-mcp-native-oauth-resource-server.md)          |      Native OAuth 2.1 Resource-Server Support for OpenSandbox MCP |     draft     |  2026-11-23  |
| [OSEP-0034](0034-fast-sandbox-overlaybd-benchmark-and-tracing.md) | Standalone Go Benchmark Harness (benchmark/tools) and End-to-End OTel Tracing for Fast Sandbox (OverlayBD) | implemented | 2026-12-26 |
| [OSEP-0035](0035-near-end-runtime-init-for-fast-sandbox.md)    |      Near-End Runtime Initialization for Fast Sandbox             | implementing  |  2026-11-27  |
| [OSEP-0036](0036-filesystem-watch-api.md) | Filesystem Watch API | implementing | 2026-12-26 |
| [OSEP-0037](0037-shared-filesystem-virtio-blk-volumes-for-fast-sandbox.md) | Shared-Filesystem virtio-blk Volumes for Fast Sandbox | implementing | 2026-12-22 |
| [OSEP-0038](0038-openkruise-agents-workload-provider.md) | OpenKruise Agents Workload Provider | draft | 2026-12-10 |
| [OSEP-0039](0039-pre-pause-memory-reclaim-for-fast-sandbox.md) | Opt-In Pre-Pause Memory Reclaim for Fast Sandbox | provisional | 2026-12-22 |
| [OSEP-0040](0040-credential-vault-snapshot-encryption.md) | Credential Vault At-Rest Encryption for Snapshot and Egress Persistence | implemented | 2026-12-28 |
| [OSEP-0041](0041-kata-vm-snapshot-pause-resume.md)             |           Kata VM Snapshot and Full Snapshot Platform                    |  provisional  |  2026-08-27  |
