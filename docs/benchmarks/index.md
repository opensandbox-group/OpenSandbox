---
title: Benchmarks
description: Performance baselines, interactive benchmark charts, suite methodology, and opensandbox-bench usage for OpenSandbox runtimes.
---

# Benchmarks

OpenSandbox measures runtime lifecycle latency, multi-node density, checkpoint/snapshot throughput, data-plane isolation, and post-run resource reclamation on real Kubernetes clusters using the standalone [`opensandbox-bench`](https://github.com/opensandbox-group/OpenSandbox/tree/main/benchmark) harness. Archived release bundles in [`benchmark/reports/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/benchmark/reports) are rendered into interactive HTML chart reports during each documentation build.

## Published Release Baselines

All archived baselines below run [Fast Sandbox](/architecture/fast-sandbox/) (Firecracker MicroVMs + OverlayBD) on a standardized two-node bare-metal Kubernetes environment (`2 × 192 vCPU / ~755 GiB RAM`).

| Release | Artifacts | Scope & Highlights |
| --- | --- | --- |
| `release-1.3.2` | <a href="/benchmarks/release-1.3.2-54b110f/" target="_blank" rel="noopener">Interactive charts</a> · [Summary](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.2-54b110f/summary.md) · [Raw JSON](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.2-54b110f/report.json) | 10-suite baseline (`2 Fastlets × 1,000` slots): `100%` burst create across `c=4..512` (`64.3 ms` Create API P50 at `c=4`, `117.6 RPS` peak at `c=128`, `111.4 RPS` at `c=512`), `100%` sustained churn (`9.98 RPS`, `56.0 ms` P50 / `109.3 ms` Ready-to-Ping P99), **1,996** live soak sandboxes (`2.69x`, `0` OOM, `82.0 s` Drain Recovery), `800 / 800` live MicroVMs on a single Fastlet (`4.40 ms` Health Ping P99, `14.90 MiB` FC PSS), `158–193 ms` settled warm / `333–358 ms` cache-evicted Resume Ping, `63–73 ms` published / `218 ms` cross-node full-snapshot clone, and `100%` `8/8` leak-audit pass across all 10 suites |
| `release-1.3.1` | <a href="/benchmarks/release-1.3.1-0ffc3cf/" target="_blank" rel="noopener">Interactive charts</a> · [Summary](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.1-0ffc3cf/summary.md) · [Raw JSON](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.1-0ffc3cf/report.json) | 10-suite baseline (`2 Fastlets × 1,000` slots): `100%` burst create across `c=4..512` (`62.6 ms` Create API P50 at `c=4`, `123.6 RPS` peak at `c=128`), `100%` sustained churn (`9.98 RPS`, `62.4 ms` P50), **1,993** live soak sandboxes (`2.69x`, `0` OOM, `74.2 s` Drain Recovery), `800 / 800` live MicroVMs on a single Fastlet (`4.70 ms` Health Ping P99, `10.10 MiB` FC PSS), `110–215 ms` Pause ACK / `192–245 ms` settled warm Resume Ping, and `73–75 ms` published full-snapshot clone |
| `release-1.3.0` | <a href="/benchmarks/release-1.3.0-d3791ea/" target="_blank" rel="noopener">Interactive charts</a> · [Summary](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.0-d3791ea/summary.md) · [Raw JSON](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/reports/release-1.3.0-d3791ea/report.json) | 6-suite baseline (`2 Fastlets × 1,000` slots): `100%` burst create across `c=4..512` (`65.8 ms` Create API P50 at `c=4`, `131.2 RPS` peak at `c=128`), `100%` sustained churn (`9.98 RPS`, `63.4 ms` P50), **1,994** live soak sandboxes (`2.69x`, `0` OOM, `10.57 MiB` FC PSS), and `778` live MicroVMs on a single Fastlet |

## Topic & Subsystem Benchmarks

| Study | Scope | Key Findings |
| --- | --- | --- |
| [Firecracker Free-Page Reporting (FPR)](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/FPR-report.md) | Native vs. OCI/OverlayBD `virtio-balloon` memory reclamation, [resource-aware](/guides/resource-aware-scheduling) admission recovery, snapshots, and OOM boundaries | `93.7%–93.9%` idle PSS reduction within ~12 s after 3 GiB anonymous bursts; `43.5%–45.0%` after 2.5 GiB Maven heap bursts |
| [Egress Credential-Bound Interception](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/egress-credential-bound-interception-report.md) | Fast Sandbox `credential-bound` vs. `all` TLS interception mode ([Egress](/architecture/network/egress) & [Credential Vault](/guides/credential-vault)) | `54%–57%` lower egress CPU per request and `~75%` lower per-connection memory when 5% of connections target credential-bound hosts |
| [Egress Sidecar Microbenchmarks](https://github.com/opensandbox-group/OpenSandbox/blob/main/components/egress/docs/benchmark.md) | Standalone Docker benchmarks for `dns`, `dns+nft`, transparent MITM overhead, and multi-subject revision scaling | Reproducible local harness under `components/egress/tests/` for evaluating DNS filtering, `nftables` enforcement, and TLS proxy overhead |

## Benchmark Suites

`opensandbox-bench` organizes cluster measurements into 10 standard suites plus 2 opt-in operational suites:

| Suite | What It Measures |
| --- | --- |
| `schedule-burst` | Sandbox creation latency (`Create API` and `Ready-to-Ping`) and throughput across stepped concurrency tiers |
| `steady-churn` | Sustained fixed-RPS create-exec-delete churn, tail latency, host CPU cost, and pool slot conservation |
| `pause-resume` | Full VM checkpoint [pause/resume](/guides/pause-resume) across warm, settled warm, cache-evicted, and cross-node restores, heavy incompressible dirty disk/RAM, concurrent pauses, rapid same-host loops, and multi-layer squash chains |
| `full-snapshot` | Live full-VM snapshot capture and clone across baseline and heavy incompressible workloads, immediate clone while publishing, settled published clone, cross-node clone, and repeated incremental snapshots |
| `rootfs-only-restore` | [Rootfs-only snapshot](/guides/rootfs-only-snapshots) capture and fork across multi-GiB dirty uppers (`16–4,096 MiB`), continuous source downtime probing, warm/cold caches, fan-out clones, and resource overrides |
| `wake-storm` | [Auto-pause and ingress wake-on-access](/guides/auto-pause-wake) under concurrent multi-sandbox fan-out and singleflight bursts targeting a single sandbox |
| `high-density-soak` | Multi-node active sandbox capacity across memory oversubscription tiers, admission denials, Firecracker PSS/RSS, exec P99, OOM events, and full drain recovery |
| `density-ramp` | Single-Fastlet live MicroVM scaling up to bridge/slot limits, tracking `Health Ping P99`, `Host Memory Delta`, `FC PSS`, and `Kernel Slab Delta` at each step |
| `dataplane-microbench` | Guest multi-sandbox CPU scaling efficiency, direct-I/O (`O_DIRECT`) writable-layer storage IOPS/bandwidth, and egress/proxy network RTT |
| `noisy-neighbor` | Co-located victim command execution tail latency and failure delta under sustained background CPU, disk, and network aggressor load |
| `rollout-disruption` *(opt-in)* | Upgrade-time create outage windows, success rate, and survivor continuity across `SandboxPool` rollouts, multi-Fastlet co-location, and `firecracker-runtime` DaemonSet upgrades |
| `egress-scale` *(opt-in)* | Single-Fastlet/Egress scaling up to ~1,000 live sandboxes, measuring marginal create latency alongside concurrent `NetworkPolicy` and `CredentialVault` update waves |

## Reference Environment

Archived Firecracker + OverlayBD baselines execute on a standardized two-node bare-metal Kubernetes environment (`2 × ecs.ebmg9ae.48xlarge`, 192 vCPU / ~755 GiB RAM per node, Linux KVM + `ublk_drv.ublks_max=65535`):

```mermaid
flowchart TB
    CLI["Local CLI: opensandbox-bench"] -->|"kubeconfig + pods/exec"| APIServer["Kubernetes API Server"]

    subgraph BenchNS["Namespace: opensandbox-bench-run"]
        Runner["Runner Pod (opensandbox-bench worker)"]
        Reg["Local OCI Registry (registry:2 :5000)"]
    end

    subgraph SysNS["Namespace: opensandbox-system"]
        Server["opensandbox-server"]
        Ingress["opensandbox-ingress-gateway (x2)"]
        FSBCtrl["fast-sandbox-controller (/20 guest CIDR)"]
    end

    subgraph DataPlane["2x Bare-Metal Nodes (192 vCPU / 755 GiB RAM each)"]
        RuntimeDS["firecracker-runtime DaemonSet (firecracker-agent + overlaybd-ublkd + janitor)"]
        PoolPod["SandboxPool Fastlet Pod (fastlet + fastlet-proxy + egress -> Firecracker MicroVMs)"]
    end

    APIServer --> Runner
    Runner -->|"POST /v1/sandboxes"| Server
    Runner -->|"Health & Exec Probes"| Ingress
    Runner -->|"Host Telemetry"| RuntimeDS
    Server -->|"FastPath gRPC"| FSBCtrl
    Ingress -->|"Proxy"| PoolPod
    FSBCtrl -->|"Placement & CIDR"| PoolPod
    PoolPod --> RuntimeDS -->|"Plain HTTP OCI"| Reg
```

- **Network & bridge topology**: `fast-sandbox-controller` manages a `/20` guest CIDR (4,093 usable guest IPs) across the pool; each Fastlet `fsb0` bridge remains bounded by Linux `BR_MAX_PORTS=1024` (typically configured at `maxSandboxesPerPod: 1000`).
- **Warm caches & local registry**: An in-cluster `registry:2` (`plainHTTP: true`) keeps template and checkpoint OCI transfers on the cluster network, paired with pre-warmed `overlaybd-ublkd` device pools, local OCI blob caches, and unmeasured warmup creations before timed runs.
- **Automated leak audits**: After each suite, `opensandbox-bench` audits host and cgroup OOM counters, residual `Sandbox` and `Snapshot` custom resources, Firecracker processes, `/dev/ublkb*` device counts, admission slot conservation, and stateroot disk headroom, recording any failed check in the report.

## Running `opensandbox-bench`

### Offline Validation, Comparison & Plotting

Build the CLI from [`benchmark/tools/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/benchmark/tools) to validate profiles, check for regressions across archived bundles, or render standalone interactive HTML reports locally without cluster access:

```bash
cd benchmark/tools
make build

# Validate the embedded reference BenchmarkProfile and list available suites
./bin/opensandbox-bench profile validate
./bin/opensandbox-bench suites --json

# Check a candidate run against an archived baseline (exits 3 on regression)
./bin/opensandbox-bench compare \
  --fail-on-regression \
  ../reports/release-1.3.0-d3791ea/report.json \
  ../reports/release-1.3.1-0ffc3cf/report.json

# Render a standalone interactive HTML report (or pass two reports to render a visual diff)
./bin/opensandbox-bench plot \
  ../reports/release-1.3.1-0ffc3cf/report.json \
  --output /tmp/report.html
```

### In-Cluster Execution

From the repository root, `opensandbox-bench` can verify node prerequisites, provision the reference stack (including optional in-cluster OpenTelemetry + Jaeger tracing), launch an isolated in-cluster Runner Pod to execute suites, and tear down cleanly:

```bash
# Export and customize the reference profile
./benchmark/tools/bin/opensandbox-bench profile init -o /tmp/bench-profile.yaml

# Verify KVM, ublk_drv, XFS reflink, and node readiness, then provision the stack
./benchmark/tools/bin/opensandbox-bench preflight --kubeconfig ~/.kube/config --profile /tmp/bench-profile.yaml
./benchmark/tools/bin/opensandbox-bench env up --kubeconfig ~/.kube/config --profile /tmp/bench-profile.yaml
./benchmark/tools/bin/opensandbox-bench env status --kubeconfig ~/.kube/config --profile /tmp/bench-profile.yaml --wait

# Run a suite via an in-cluster Runner Pod and pull the report bundle locally
./benchmark/tools/bin/opensandbox-bench run \
  --kubeconfig ~/.kube/config \
  --profile /tmp/bench-profile.yaml \
  --suite schedule-burst \
  --api-key "$OPEN_SANDBOX_API_KEY" \
  --output ./bench-out
```

For full CLI flags, in-cluster BuildKit image builds (`opensandbox-bench build`), OpenTelemetry trace probing (`opensandbox-bench trace`), RBAC requirements, and the JSON automation contract, see [`benchmark/README.md`](https://github.com/opensandbox-group/OpenSandbox/blob/main/benchmark/README.md).
