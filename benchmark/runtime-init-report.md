---
title: bootstrap.execd.runtime-init Overhead Benchmark
description: Controlled A/B latency and throughput measurements for opt-in execd runtime initialization across serial creates, env payload sizes, token signing, burst concurrency, steady churn, pause/resume, and snapshot restore.
---

# `bootstrap.execd.runtime-init` Overhead Benchmark

**Enabling `extensions["bootstrap.execd.runtime-init"] = "enable"` adds `26–35 ms` at P50 for unsaturated creates and warm restores, with negligible additional cost from env payload size or token signing. At `c=256` saturated concurrency, throughput and end-to-end latency converge within `±0.7%`. Pause/Resume adds zero overhead; RootfsOnly snapshot restores show the largest impact (`API ACK +919.5 ms`, `First Ping +74.8 ms`).**

All variants ran on the same ACK bare-metal cluster, image build, and `SandboxPool` with the `runtime-init` action handler enabled, differing only by whether requests set `bootstrap.execd.runtime-init=enable` and whether `[execd].auth_signing_key_file` was configured on the server.

## Steady-State and Lifecycle Scenarios

All latencies are in `ms` (`P50 / P99`); `Δ` is computed against the matched `OFF` baseline.

| Scenario | Samples | OFF API ACK | ON API ACK | Δ API P50 | OFF First Ping | ON First Ping | Δ Ping P50 | ON + Token Ping |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Serial (empty) | 20 | 57.2 / 71.1 | 90.7 / 105.4 | **+33.5** (+58.5%) | 68.9 / 83.1 | 100.5 / 116.0 | **+31.6** (+45.8%) | 99.8 / 128.0 |
| Serial (16 env, ~1.3 KiB) | 20 | 57.2 / 71.1 | 91.7 / 108.7 | **+34.5** (+60.3%) | 68.9 / 83.1 | 100.9 / 117.8 | **+32.0** (+46.4%) | 99.5 / 115.1 |
| Serial (64 env, ~33 KiB) | 20 | 57.2 / 71.1 | 93.4 / 107.1 | **+36.2** (+63.2%) | 68.9 / 83.1 | 103.8 / 117.8 | **+34.9** (+50.7%) | — |
| Churn 10 RPS × 30 s | 300 | 56.6 / 92.4 | 90.2 / 122.5 | **+33.6** (+59.4%) | 69.5 / 105.3 | 98.9 / 130.9 | **+29.4** (+42.2%) | 97.7 / 138.5 |
| Snapshot Full (env=2) | 5 | 62.4 / 163.2 | 91.8 / 202.4 | **+29.4** (+47.1%) | 73.0 / 200.7 | 99.1 / 210.0 | **+26.1** (+35.7%) | 105.8 / 214.3 |
| Snapshot RootfsOnly (env=2) | 5 | 78.3 / 159.3 | 997.7 / 1,026.6 | **+919.5** (+1,175%) | 931.8 / 1,096.4 | 1,006.6 / 1,035.0 | **+74.8** (+8.0%) | 1,007.1 / 1,280.3 |

- **Low sensitivity to env payload size:** Scaling from an empty payload to `64 env (~33 KiB)` adds only `+2.7 ms` to `API ACK` P50 and `+3.3 ms` to `First Ping` P50.
- **Minimal token-signing overhead:** Enabling `[execd].auth_signing_key_file` (all samples received and authenticated with `X-EXECD-ACCESS-TOKEN`) differs from the unsigned `ON` variant by `-1.8` to `+1.6 ms` at P50 across `Serial`, `Churn`, and `Snapshot RootfsOnly`; `Snapshot Full` (`N=5`) measured `+5.0 ms` (`API ACK`), `+6.7 ms` (`First Ping`), and `+5.7 ms` (`First Command`) higher at P50. `GetEndpoint(44772)` P50 measured `7.4 ms` (OFF), `5.9 ms` (ON), and `5.7 ms` (ON + Token).
- **Consistent First Command delta:** `First Command` P50 deltas track `First Ping` (`Serial +29.2~33.4 ms`, `Churn +25.9~27.2 ms`, `Snapshot Full +25.9~31.6 ms`, `Snapshot RootfsOnly +74.2~75.8 ms`), with single-command execution steady at `205–211 ms`.
- **Zero Pause/Resume overhead:** Across `N=10`, `pause_total` P50 / P99 measured `117.0 / 121.4 ms` (OFF), `116.8 / 123.7 ms` (ON), and `117.5 / 136.5 ms` (ON + Token); `resume_ping` P50 / P99 measured `575.6 / 591.3 ms`, `580.8 / 597.5 ms`, and `581.7 / 605.7 ms`.

![Steady-State and Lifecycle Latency](../docs/public/images/runtime-init-20261221-latency.png)

**Metric basis:** `API ACK` measures `POST /v1/sandboxes` round-trip latency; `First Ping` measures elapsed time from create start to the first `200 OK` from `GET /ping` through `ingress-gateway`. Warmups were 3 (`Serial`), 1 (`Snapshot`), and 1 (`Pause/Resume`); `Churn` ran at an unsaturated steady 10 RPS.

## Burst Create Concurrency

Each concurrency level ran `N = c` requests with full drain and cooldown between runs; every tier achieved a **100%** success rate.

| Concurrency | Variant | Success | Throughput (RPS) | Δ vs OFF | API ACK P50 / P99 | First Ping P50 / P99 | First Cmd P50 / P99 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=32` | OFF | 32/32 | 68.52 | — | 160.1 / 211.1 | 188.4 / 242.3 | 399.5 / 467.4 |
| `c=32` | ON (empty) | 32/32 | 71.11 | +3.8% | 177.6 / 215.9 | 185.8 / 241.0 | 394.0 / 449.6 |
| `c=64` | OFF | 64/64 | 109.22 | — | 217.6 / 334.9 | 320.4 / 375.2 | 531.0 / 585.6 |
| `c=64` | ON (empty) | 64/64 | 108.66 | -0.5% | 253.5 / 330.7 | 333.8 / 378.4 | 542.5 / 588.5 |
| `c=64` | ON (16 env) | 64/64 | 88.89 | -18.6%* | 259.1 / 480.6 | 273.5 / 511.5 | 483.6 / 720.3 |
| `c=64` | ON + Token | 64/64 | 103.73 | -5.0% | 283.0 / 375.5 | 317.3 / 406.8 | 525.7 / 616.7 |
| `c=128` | OFF | 128/128 | 156.48 | — | 427.0 / 589.8 | 475.7 / 605.9 | 687.1 / 816.4 |
| `c=128` | ON (empty) | 128/128 | 141.44 | **-9.6%** | 530.1 / 661.1 | 600.7 / 695.8 | 809.0 / 904.1 |
| `c=128` | ON (16 env) | 128/128 | 144.63 | **-7.6%** | 508.8 / 648.3 | 520.7 / 675.0 | 729.1 / 884.0 |
| `c=128` | ON + Token | 128/128 | 142.06 | **-9.2%** | 475.9 / 679.0 | 565.7 / 690.3 | 774.9 / 899.3 |
| `c=256` | OFF | 256/256 | 154.40 | — | 685.5 / 1,429.2 | 791.6 / 1,442.7 | 1,002.0 / 1,654.0 |
| `c=256` | ON (empty) | 256/256 | 155.15 | +0.5% | 673.4 / 1,424.4 | 794.7 / 1,432.1 | 1,003.1 / 1,640.2 |

*\*`c=64 ON (16 env)` showed a single-run tail spike (`P99 511.5 ms`); `c=128 ON (16 env)` tracked `ON (empty)`, indicating no systematic payload-size regression under concurrency.*

![Burst Create Concurrency](../docs/public/images/runtime-init-20261221-burst.png)

## Server-Side Execution Breakdown

The table below summarizes 141 `handler="runtime-init"` log events collected from the final 4-minute window of Phase 2 (token signing enabled). `preparationDurationMs` was `0 ms` across all records.

| Scenario | Events | Retried | `attempts` (P50 / P95) | `execDurationMs` (P50 / P95) | `backoffDurationMs` (P50 / P95) | `totalDurationMs` (P50 / P95) | `skipped` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `churn-10rps-token` | 99 | 0 | 1 / 1 | 32 / 33 | 0 / 0 | **32 / 33** | — |
| `pr-token` (Create) | 11 | 0 | 1 / 1 | 32 / 33 | 0 / 0 | **32 / 33** | — |
| `pr-token` (Resume) | 0 | 0 | — | — | — | **0** | `skipped_restore: 11` |
| `snap-full-token` | 7 | 0 | 1 / 1 | 27 / 38 | 0 / 0 | **27 / 38** | — |
| `snap-rootfs-token` | 7 | **6** | **4 / 6** | **666 / 720** | **250 / 451** | **917 / 1,171** | — |

- `churn-10rps-token`, `pr-token` (Create), and `snap-full-token` all completed in a single attempt (`backoff=0`), with `totalDurationMs` P50 of `27–32 ms`.
- All 11 `pr-token` resumes recorded `skipped_restore` and did not execute `runtime-init`.
- `snap-rootfs-token` comprises 1 source template create (`33 ms`) and 6 cold restores; all 6 cold restores retried (`attempts P50/P95=4/6`), accumulating `execDurationMs P50=666 ms` and `backoffDurationMs P50=250 ms`.

![Server-Side runtime-init Breakdown](../docs/public/images/runtime-init-20261221-breakdown.png)

## Test Configuration and Limits

| Item | Configuration |
| --- | --- |
| Cluster topology | 2 ACK bare-metal KVM nodes (192 vCPU / ~755 GiB RAM), kernel `5.10.134-19.6.1.lifsea8.x86_64`, 2 Fastlet Pods (`ResourceAware`, `maxSandboxesPerPod=1000`) |
| Software versions | OpenSandbox `main` [`020362e51`](https://github.com/opensandbox-group/OpenSandbox/commit/020362e517dfb2f6ba4d1e2499a70f4783435b6d) (`server` `sha256:5e22ea38...`, `execd` `sha256:82332120...`); `fast-sandbox` [`3ece9853`](https://github.com/opensandbox-group/fast-sandbox/commit/3ece9853790d4bc04625bfc80c125c891b0dd6e6) |
| Template shape | OverlayBD `python:3.12-bookworm`, `2 vCPU / 2048 MiB / 20 GiB`, `overcommitRatio: cpu=12, memory=6`, `EXECD_INIT=1` |
| Handler config | `hooks: [sandbox.data-plane-ready]` (after `egress`), `exec: /usr/bin/curl 7.81.0`, `timeoutSeconds=15`, `maxRetries=10`, `--max-time 10` |
| Load client | In-cluster Go static binary calling `opensandbox-server` and `ingress-gateway` directly; `opensandbox-server` set to `limit_concurrency=0` |

**Limits and unvalidated scope:**
- High-density resident memory was not separately measured.
- Token signing was not run at `Burst c=32` or `c=256`, and full `fastlet` logs were not collected for the `Burst` windows.
- Command probes checked SSE `HTTP 200` completion only without verifying echoed env values; token signing was verified via `has_execd_token=100%` and `/command 200`.
- `c=64 ON (16 env)` reflects a single run with a tail latency spike.
- Raw benchmark samples remain local and are not archived alongside this report.

## Operating Envelope

**For warm creates, Pause/Resume, and saturated bursts, `bootstrap.execd.runtime-init` adds modest latency (`+26–35 ms` steady-state, `0 ms` on Pause/Resume, flat at `c=256`).** Allow roughly `8%–10%` throughput headroom for unsaturated high-concurrency spikes around `c=128`, and budget for `~1 s` synchronous `API ACK` latency when callers rely on `RootfsOnly` snapshot restores.
