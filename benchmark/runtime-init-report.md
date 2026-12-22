---
title: bootstrap.execd.runtime-init Overhead Benchmark
description: Controlled A/B latency and throughput measurements for opt-in execd runtime initialization across serial creates, env payload sizes, burst concurrency, steady churn, pause/resume, and snapshot restore.
---

# `bootstrap.execd.runtime-init` Overhead Benchmark

**Enabling `extensions["bootstrap.execd.runtime-init"] = "enable"` adds `6.6–8.7 ms` at `First Ping` P50 (`8.0–13.4 ms` at `API ACK` P50) for empty or small-env unsaturated creates and warm restores. Burst throughput at `c=128` and `c=256` matches or exceeds the baseline (`+1.3%` and `+3.1%`), Pause/Resume adds zero overhead (`skipped_restore`), and RootfsOnly snapshot restores show the largest delta (`API ACK +897.6 ms`, `First Ping +58.1 ms`).**

All variants ran on the same ACK bare-metal cluster, image build, and `SandboxPool` with the `runtime-init` action handler enabled, differing only by whether requests set `bootstrap.execd.runtime-init=enable`.

## Steady-State and Lifecycle Scenarios

All latencies are in `ms` (`P50 / P99`); `Δ` is computed against the matched `OFF` baseline.

| Scenario | Samples | OFF API ACK | ON API ACK | Δ API P50 | OFF First Ping | ON First Ping | Δ Ping P50 | Δ Cmd P50 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Serial (empty) | 20 | 58.0 / 69.5 | 70.0 / 82.8 | **+12.0** (+20.7%) | 71.4 / 81.9 | 79.7 / 91.5 | **+8.3** (+11.6%) | +5.1 |
| Serial (16 env, ~1.3 KiB) | 20 | 58.0 / 69.5 | 71.4 / 88.0 | **+13.4** (+23.1%) | 71.4 / 81.9 | 79.6 / 95.8 | **+8.2** (+11.5%) | +6.1 |
| Serial (64 env, ~33 KiB) | 20 | 58.0 / 69.5 | 75.7 / 93.7 | **+17.7** (+30.6%) | 71.4 / 81.9 | 83.5 / 101.4 | **+12.1** (+17.0%) | +9.8 |
| Churn 10 RPS × 30 s | 300 | 58.6 / 91.1 | 71.0 / 105.1 | **+12.4** (+21.1%) | 70.2 / 108.3 | 78.9 / 113.7 | **+8.7** (+12.4%) | +6.9 |
| Snapshot Full (env=2) | 5 | 75.6 / 154.2 | 83.6 / 179.0 | **+8.0** (+10.6%) | 84.7 / 187.9 | 91.3 / 187.3 | **+6.6** (+7.8%) | +5.3 |
| Snapshot RootfsOnly (env=2) | 5 | 85.3 / 164.3 | 982.9 / 1,009.1 | **+897.6** (+1,052%) | 931.9 / 1,062.5 | 990.0 / 1,018.2 | **+58.1** (+6.2%) | +57.8 |

- **Moderate env payload scaling:** Growing from an empty payload to `64 env (~33 KiB)` adds `+5.7 ms` to `API ACK` P50 and `+3.8 ms` to `First Ping` P50.
- **Endpoint lookup:** `GetEndpoint(44772)` P50 measured `6.8 ms` (OFF), `7.0 ms` (ON empty), `6.2 ms` (ON 16 env), and `6.0 ms` (ON 64 env).
- **Pause / Resume (`N=10`):** `pause_total` P50 / P99 measured `134.4 / 146.3 ms` (OFF) and `131.5 / 136.9 ms` (ON); `resume_ping` P50 / P99 measured `554.9 / 589.6 ms` (OFF) and `567.2 / 585.5 ms` (ON); `resume_cmd` P50 / P99 measured `780.9 / 815.0 ms` (OFF) and `795.0 / 818.5 ms` (ON).
- **Immediate `GET /metrics` check:** 5 consecutive `GET /metrics` calls issued immediately after `POST /v1/sandboxes` (with `runtime-init=enable`) all returned `HTTP/1.1 200 OK` with valid CPU and memory readings.

![Steady-State and Lifecycle Latency](../docs/public/images/runtime-init-20261221-latency.png)

**Metric basis:** `API ACK` measures `POST /v1/sandboxes` round-trip latency; `First Ping` measures elapsed time from create start to the first `200 OK` from `GET /ping` through `ingress-gateway`. Warmups were 3 (`Serial`), 1 (`Snapshot`), and 1 (`Pause/Resume`); `Churn` ran at an unsaturated steady 10 RPS.

## Burst Create Concurrency

Each concurrency level ran `N = c` requests with full drain and cooldown between runs; every tier achieved a **100%** success rate.

| Concurrency | Variant | Success | Throughput (RPS) | Δ vs OFF | API ACK P50 / P99 | First Ping P50 / P99 | First Cmd P50 / P99 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `c=32` | OFF | 32/32 | 62.75 | — | 230.4 / 267.2 | 258.1 / 298.6 | 470.0 / 509.4 |
| `c=32` | ON (empty) | 32/32 | 69.87 | +11.3% | 168.8 / 235.5 | 180.8 / 249.1 | 391.9 / 457.7 |
| `c=64` | OFF | 64/64 | 103.90 | — | 252.3 / 388.6 | 263.5 / 404.6 | 474.7 / 615.8 |
| `c=64` | ON (empty) | 64/64 | 92.09 | -11.4%* | 270.1 / 475.3 | 283.7 / 485.3 | 491.2 / 694.6 |
| `c=128` | OFF | 128/128 | 145.79 | — | 407.1 / 651.5 | 512.8 / 663.0 | 727.4 / 874.2 |
| `c=128` | ON (empty) | 128/128 | 147.64 | +1.3% | 432.3 / 648.0 | 476.2 / 657.3 | 684.2 / 865.9 |
| `c=256` | OFF | 256/256 | 153.48 | — | 709.6 / 1,426.1 | 816.7 / 1,437.2 | 1,027.9 / 1,647.4 |
| `c=256` | ON (empty) | 256/256 | 158.22 | +3.1% | 715.1 / 1,397.3 | 840.5 / 1,406.0 | 1,049.7 / 1,614.3 |

*\*`c=32` and `c=64` rows reflect single runs and exhibit run-to-run jitter.*

![Burst Create Concurrency](../docs/public/images/runtime-init-20261221-burst.png)

## Server-Side Execution Breakdown and Traces

The table below combines `fastlet` `handler="runtime-init"` execution logs (`preparationDurationMs=0` across all records) with Jaeger `fastlet.create.ready_wait` spans (100% sampling).

| Scenario | `ready_wait` OFF P50 | `ready_wait` ON P50 | Δ `ready_wait` | `attempts` (P50 / P95) | `exec` P50 / P95 | `backoff` P50 | `total` P50 / P95 | `skipped` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `serial-on-empty` | 1.28 ms | 14.81 ms | **+13.53 ms** | — | — | — | — | — |
| `serial-on-32k` | 1.28 ms | 14.84 ms | **+13.56 ms** | — | — | — | — | — |
| `churn-10rps` (n=302) | 1.29 ms | 14.43 ms | **+13.15 ms** | 1 / 1 | 13 / 14 ms | 0 ms | **13 / 14 ms** | — |
| `pr` (Create, n=11) | — | — | — | 1 / 1 | 13 / 17 ms | 0 ms | **13 / 17 ms** | — |
| `pr` (Resume, n=11) | — | — | — | — | — | — | **0 ms** | `skipped_restore: 11` |
| `snap-full` (n=7) | 2.31 ms | 8.75 ms | **+6.44 ms** | 1 / 1 | 6 / 18 ms | 0 ms | **6 / 18 ms** | — |
| `snap-rootfs` (n=7) | 2.77 ms | 900.56 ms | **+897.79 ms** | 4 / 4 | 646 / 656 ms | 250 ms | **898 / 908 ms** | — |

- `opensandbox-server` and `fast-sandbox-controller` span deltas remained `~0 ms`; the end-to-end latency delta is accounted for by `fastlet.create.ready_wait`.
- `churn` (`n=302`), `pr` Create (`n=11`), and `snap-full` (`n=7`) all completed on the first attempt (`backoff=0`).
- All 11 resumes recorded `skipped_restore` and did not invoke `runtime-init`.
- `snap-rootfs` comprises 1 source template create and 6 cold restores; all 6 cold restores retried (`attempts P50=4`), accumulating `execDurationMs P50=646 ms` and `backoffDurationMs P50=250 ms`.

![Server-Side runtime-init Breakdown](../docs/public/images/runtime-init-20261221-breakdown.png)

## Test Configuration and Limits

| Item | Configuration |
| --- | --- |
| Cluster topology | 2 ACK bare-metal KVM nodes (192 vCPU / ~755 GiB RAM), kernel `5.10.134-19.6.1.lifsea8.x86_64`, 2 Fastlet Pods (`ResourceAware`, `maxSandboxesPerPod=1000`) |
| Software versions | OpenSandbox `main` [`c9f550c9a`](https://github.com/opensandbox-group/OpenSandbox/commit/c9f550c9ac19ae7d828ca8b0453e02cbe2e04869) (`execd` `sha256:e8c42966...`, `server` `sha256:5e22ea38...` from `020362e51` with no `server/` diff); `fast-sandbox` [`3ece9853`](https://github.com/opensandbox-group/fast-sandbox/commit/3ece9853790d4bc04625bfc80c125c891b0dd6e6) |
| Template shape | OverlayBD `python:3.12-bookworm`, `2 vCPU / 2048 MiB / 20 GiB`, `overcommitRatio: cpu=12, memory=6`, `EXECD_INIT=1` |
| Handler config | `hooks: [sandbox.data-plane-ready]` (after `egress`), `exec: /usr/bin/curl 7.81.0`, `timeoutSeconds=15`, `maxRetries=10`, `--max-time 10` |
| Load client | In-cluster Go static binary calling `opensandbox-server` and `ingress-gateway` directly; `opensandbox-server` set to `limit_concurrency=0` |

**Limits and unvalidated scope:**
- High-density resident memory and token signing (`[execd].auth_signing_key_file`) were not measured on this `c9f550c9a` cohort.
- Command probes checked SSE `HTTP 200` completion only without verifying echoed env values.
- `c=32` and `c=64` burst rows reflect single runs with run-to-run jitter; full `fastlet` logs were not collected for the `Burst` windows.
- Raw benchmark samples and Jaeger dumps remain local and are not archived alongside this report.

## Operating Envelope

**`bootstrap.execd.runtime-init` adds `6.6–8.7 ms` at `First Ping` P50 for warm creates and Full snapshot restores, `0 ms` for Pause/Resume, and negligible throughput impact at `c=128` and `c=256`.** Callers relying on `RootfsOnly` snapshot restores should budget for `~1 s` synchronous `API ACK` latency (`982.9 ms` P50).
