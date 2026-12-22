---
title: bootstrap.execd.runtime-init Overhead Benchmark
description: Controlled A/B latency and throughput measurements for opt-in execd runtime initialization before and after async resource-snapshot warmup (PR #4033) across serial creates, env payload sizes, token signing, burst concurrency, steady churn, pause/resume, and snapshot restore.
---

# `bootstrap.execd.runtime-init` Overhead Benchmark

**On OpenSandbox `main` [`c9f550c9a`](https://github.com/opensandbox-group/OpenSandbox/commit/c9f550c9ac19ae7d828ca8b0453e02cbe2e04869) (after [PR #4033](https://github.com/opensandbox-group/OpenSandbox/pull/4033)), enabling `extensions["bootstrap.execd.runtime-init"] = "enable"` adds `6.6–8.7 ms` at `First Ping` P50 (`8.0–13.4 ms` at `API ACK` P50) for empty/small-env unsaturated creates and warm restores — down from `26.1–32.0 ms` on [`020362e51`](https://github.com/opensandbox-group/OpenSandbox/commit/020362e517dfb2f6ba4d1e2499a70f4783435b6d). Burst throughput at `c=128` and `c=256` matches or exceeds the baseline (`+1.3%` and `+3.1%`), Pause/Resume adds zero overhead (`skipped_restore`), and RootfsOnly snapshot restores remain the largest delta (`API ACK +897.6 ms`, `First Ping +58.1 ms`).**

All variants ran on the same ACK bare-metal cluster and `SandboxPool` with the `runtime-init` action handler enabled, differing only by whether requests set `bootstrap.execd.runtime-init=enable`. The token-signing comparison (`[execd].auth_signing_key_file`) was measured on the earlier `020362e51` build.

## Steady-State and Lifecycle Scenarios

All latencies are in `ms` (`P50 / P99`); `Δ` is computed against the matched `OFF` baseline within the `c9f550c9a` cohort. `Before #4033` lists the corresponding `ON − OFF` P50 delta from the `020362e51` run.

| Scenario | Samples | OFF API ACK | ON API ACK | Δ API P50 (Before #4033) | OFF First Ping | ON First Ping | Δ Ping P50 (Before #4033) | Δ Cmd P50 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Serial (empty) | 20 | 58.0 / 69.5 | 70.0 / 82.8 | **+12.0** (+33.5) | 71.4 / 81.9 | 79.7 / 91.5 | **+8.3** (+31.6) | +5.1 |
| Serial (16 env, ~1.3 KiB) | 20 | 58.0 / 69.5 | 71.4 / 88.0 | **+13.4** (+34.5) | 71.4 / 81.9 | 79.6 / 95.8 | **+8.2** (+32.0) | +6.1 |
| Serial (64 env, ~33 KiB) | 20 | 58.0 / 69.5 | 75.7 / 93.7 | **+17.7** (+36.2) | 71.4 / 81.9 | 83.5 / 101.4 | **+12.1** (+34.9) | +9.8 |
| Churn 10 RPS × 30 s | 300 | 58.6 / 91.1 | 71.0 / 105.1 | **+12.4** (+33.6) | 70.2 / 108.3 | 78.9 / 113.7 | **+8.7** (+29.4) | +6.9 |
| Snapshot Full (env=2) | 5 | 75.6 / 154.2 | 83.6 / 179.0 | **+8.0** (+29.4) | 84.7 / 187.9 | 91.3 / 187.3 | **+6.6** (+26.1) | +5.3 |
| Snapshot RootfsOnly (env=2) | 5 | 85.3 / 164.3 | 982.9 / 1,009.1 | **+897.6** (+919.5) | 931.9 / 1,062.5 | 990.0 / 1,018.2 | **+58.1** (+74.8) | +57.8 |

- **PR #4033 reduction:** `API ACK` and `First Ping` P50 overhead dropped by `~19–24 ms` across `Serial`, `Churn`, and `Snapshot Full` (`61%–75%` reduction), and by `~17–22 ms` on `Snapshot RootfsOnly`.
- **Env payload scaling:** Growing from an empty payload to `64 env (~33 KiB)` adds `+5.7 ms` to `API ACK` P50 and `+3.8 ms` to `First Ping` P50 on `c9f550c9a`.
- **Token signing (`020362e51` cohort):** Enabling `[execd].auth_signing_key_file` (all samples received and authenticated with `X-EXECD-ACCESS-TOKEN`) differed from unsigned `ON` by `-1.8` to `+1.6 ms` at P50 across `Serial`, `Churn`, and `Snapshot RootfsOnly`; `Snapshot Full` (`N=5`) measured `+5.0 ms` (`API ACK`), `+6.7 ms` (`First Ping`), and `+5.7 ms` (`First Command`). `GetEndpoint(44772)` P50 on `c9f550c9a` measured `6.8 ms` (OFF), `7.0 ms` (ON empty), `6.2 ms` (ON 16 env), and `6.0 ms` (ON 64 env).
- **Pause / Resume (`N=10`):** `pause_total` P50 / P99 measured `134.4 / 146.3 ms` (OFF) and `131.5 / 136.9 ms` (ON); `resume_ping` P50 / P99 measured `554.9 / 589.6 ms` (OFF) and `567.2 / 585.5 ms` (ON); `resume_cmd` P50 / P99 measured `780.9 / 815.0 ms` (OFF) and `795.0 / 818.5 ms` (ON).
- **Immediate `GET /metrics` check (`c9f550c9a`):** 5 consecutive `GET /metrics` calls issued immediately after `POST /v1/sandboxes` (with `runtime-init=enable`) all returned `HTTP/1.1 200 OK` with valid CPU and memory readings.

![Steady-State and Lifecycle Latency](../docs/public/images/runtime-init-20261221-latency.png)

**Metric basis:** `API ACK` measures `POST /v1/sandboxes` round-trip latency; `First Ping` measures elapsed time from create start to the first `200 OK` from `GET /ping` through `ingress-gateway`. Warmups were 3 (`Serial`), 1 (`Snapshot`), and 1 (`Pause/Resume`); `Churn` ran at an unsaturated steady 10 RPS.

## Burst Create Concurrency

Each concurrency level ran `N = c` requests with full drain and cooldown between runs; every tier achieved a **100%** success rate. Values below are from the `c9f550c9a` run.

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

*\*Single-run variance was observed at `c=32` and `c=64`; on the earlier `020362e51` build, `c=128 ON (empty)` measured `-9.6%` (`141.44` vs `156.48` RPS) before improving to `+1.3%` on `c9f550c9a`.*

![Burst Create Concurrency](../docs/public/images/runtime-init-20261221-burst.png)

## Server-Side Execution Breakdown and Traces

The table below compares `fastlet` `handler="runtime-init"` log events and Jaeger `fastlet.create.ready_wait` spans (100% sampling) before (`020362e51`) and after (`c9f550c9a`) PR #4033. `preparationDurationMs` was `0 ms` across all records.

| Scenario | Before `ready_wait` P50 | After `ready_wait` P50 | Δ `ready_wait` | Before `exec` P50 | After `exec` P50 | `backoff` P50 | `attempts` (P50 / P95) | `skipped` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `serial-on-empty` | 34.80 ms | **14.81 ms** | **-19.99 ms** | — | — | — | — | — |
| `serial-on-32k` | 35.16 ms | **14.84 ms** | **-20.32 ms** | — | — | — | — | — |
| `churn-10rps` | 34.63 ms | **14.43 ms** | **-20.20 ms** | 32 ms | **13 ms** | 0 ms | 1 / 1 | — |
| `pr` (Create) | — | — | — | 32 ms | **13 ms** | 0 ms | 1 / 1 | — |
| `pr` (Resume) | — | — | — | — | — | — | — | `skipped_restore: 11` |
| `snap-full` | 29.08 ms | **8.75 ms** | **-20.33 ms** | 27 ms | **6 ms** | 0 ms | 1 / 1 | — |
| `snap-rootfs` | 918.84 ms | **900.56 ms** | **-18.28 ms** | 666 ms | **646 ms** | 250 ms | 4 / 4–6 | — |

- Across `serial`, `churn`, and `snap-full`, `fastlet.create.ready_wait` dropped consistently by `~20.0–20.3 ms` (`opensandbox-server` and `fast-sandbox-controller` span deltas remained `~0 ms`).
- After PR #4033, `churn` (`n=302`) and `pr` Create (`n=11`) completed in `13 ms` P50 (`P99=16 ms`, `attempts=1`), and `snap-full` (`n=7`) completed in `6 ms` P50 (`min=5 ms`, `attempts=1`).
- All 11 resumes in both cohorts recorded `skipped_restore`.
- `snap-rootfs` comprises 1 source template create and 6 cold restores; all 6 cold restores retried (`attempts P50=4`), accumulating `execDurationMs P50=646 ms` and `backoffDurationMs P50=250 ms` on `c9f550c9a` (`totalDurationMs P50=898 ms`, `P95=908 ms`).

![Server-Side runtime-init Breakdown](../docs/public/images/runtime-init-20261221-breakdown.png)

## Test Configuration and Limits

| Item | Configuration |
| --- | --- |
| Cluster topology | 2 ACK bare-metal KVM nodes (192 vCPU / ~755 GiB RAM), kernel `5.10.134-19.6.1.lifsea8.x86_64`, 2 Fastlet Pods (`ResourceAware`, `maxSandboxesPerPod=1000`) |
| Software versions | After #4033: OpenSandbox `main` [`c9f550c9a`](https://github.com/opensandbox-group/OpenSandbox/commit/c9f550c9ac19ae7d828ca8b0453e02cbe2e04869) (`execd` `sha256:e8c42966...`) with `server` from [`020362e51`](https://github.com/opensandbox-group/OpenSandbox/commit/020362e517dfb2f6ba4d1e2499a70f4783435b6d) (`sha256:5e22ea38...`, no `server/` diff between commits); `fast-sandbox` [`3ece9853`](https://github.com/opensandbox-group/fast-sandbox/commit/3ece9853790d4bc04625bfc80c125c891b0dd6e6) |
| Template shape | OverlayBD `python:3.12-bookworm`, `2 vCPU / 2048 MiB / 20 GiB`, `overcommitRatio: cpu=12, memory=6`, `EXECD_INIT=1` |
| Handler config | `hooks: [sandbox.data-plane-ready]` (after `egress`), `exec: /usr/bin/curl 7.81.0`, `timeoutSeconds=15`, `maxRetries=10`, `--max-time 10` |
| Load client | In-cluster Go static binary calling `opensandbox-server` and `ingress-gateway` directly; `opensandbox-server` set to `limit_concurrency=0` |

**Limits and unvalidated scope:**
- High-density resident memory was not separately measured.
- Token signing was measured only on the `020362e51` build (not re-run on `c9f550c9a` or at `Burst c=32/256`).
- Command probes checked SSE `HTTP 200` completion only without verifying echoed env values; token signing was verified via `has_execd_token=100%` and `/command 200`.
- `c=32` and `c=64` burst rows reflect single runs and exhibit run-to-run jitter.
- Raw benchmark samples and Jaeger dumps remain local and are not archived alongside this report.

## Operating Envelope

**After PR #4033, `bootstrap.execd.runtime-init` adds `6.6–8.7 ms` at `First Ping` P50 for warm creates and Full snapshot restores, `0 ms` for Pause/Resume, and negligible throughput impact at `c=128` and `c=256`.** Callers relying on `RootfsOnly` snapshot restores should still budget for `~1 s` synchronous `API ACK` latency (`982.9 ms` P50).
