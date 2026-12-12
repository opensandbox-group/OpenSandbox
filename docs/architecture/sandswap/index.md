---
title: Sandswap
description: OpenSandbox integration with Sandswap — sandbox lifecycle mapped onto SandFS records, and an execd-compatible data plane served outside the time-shared tinyVMs.
---

# Sandswap Integration

Sandswap is a runtime backend that connects OpenSandbox to the external [Sandswap](https://github.com/ChaoyiHuang/sandswap) platform: pools of warm KVM tinyVMs that are time-shared across sandboxes at millisecond granularity, with each sandbox's persistent filesystem (a SandFS directory) mounted on demand. Nothing boots, pulls, or restores when a sandbox is created, an idle sandbox holds no compute, and commands run on a millisecond execution path. The design is [OSEP-0037](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0037-sandswap-runtime-support.md); the setup walkthrough is the [Sandswap guide](/guides/sandswap).

## How it fits

- **Backend selection**: `runtime.type = "sandswap"` with a `[sandswap]` block. Sandswap has its own control plane and is reached over HTTP, so none of the pod-oriented blocks apply and no Kubernetes cluster is involved; the Docker and Kubernetes runtimes are unchanged.
- **Lifecycle**: one OpenSandbox sandbox maps onto one SandFS on the Sandswap gateway. Creation is a record on the gateway's human API (an overlay SandFS copies no template bytes); expiry and `kill` delete it. The server keeps OpenSandbox-only fields (metadata, env, image, expiry) in a local record store and re-arms expiration timers on restart.
- **Data plane**: a separate component, `sandswap-adapter`, serves the execd API that SDKs call. Sandswap tinyVMs run no execd and are shared between sandboxes, so there is no in-VM or per-sandbox address to reach; the adapter sits outside the VMs, addresses a sandbox by its id (`ssw-<sandfs_id>`), and translates to the Sandswap agent API. Endpoint lookups return `<adapter_endpoint>/sandboxes/<id>` with the per-sandbox execd token.

## Two command strategies

Sandswap executes a command as `/bin/sh -c` inside a chroot of the mounted SandFS and offers two forms, neither identical to execd's streaming contract:

| Strategy | Used for | How | What the SDK sees |
|---|---|---|---|
| Sync exec | Foreground commands whose timeout is within the Sandswap sync ceiling (180 s by default), including untimed ones, which are bounded by that ceiling | One `/agent/execute` call | `init`, keepalives, then the full stdout and stderr as separate events and `execution_complete` with the real exit code; a non-zero exit is an `error` event with `exit_code` |
| File-redirected background exec | Background commands and timeouts above the sync ceiling | The command is wrapped so stdout, stderr and the exit status land under `/workspace/.opensandbox-data/commands/<id>/`; the adapter polls those files at a fixed, configurable interval (500 ms by default) and removes them once collected | Output as it lands, separated streams, real exit code, interrupts that kill the exec |

Several limits are Sandswap's and are reported rather than hidden. Each sync stream is truncated at 1 MiB, and the adapter appends its truncation notice to `stderr` as an ordinary `stderr` event so the loss is never silent. A sync exec is clamped to the gateway's maximum (180 s by default), which is the default path's one limit: OpenSandbox and Sandswap both treat a foreground command as synchronous and `background: true` as the long-task form, and Sandswap has no unbounded sync exec, so a command without a timeout requests the whole maximum and fails with an explicit `CommandTimeout` beyond it. A background exec holds its VM for at most the gateway's background lease (1 hour by default), so timeouts beyond it are refused at start. Operators can raise both on the gateway, with `--sync-exec-cap-seconds` and `--max-background-lease-seconds` on the adapter set to match. A sync command cannot be interrupted on the Sandswap side; an interrupt still detaches the client and says so.

## Where the time goes

Sandswap reports its own breakdown on every sync exec and every file operation (`exec_duration_ns` for the in-guest work, `sandlot_duration_ns`, `gateway_duration_ns`) and marks warm-path requests with `X-Sandbox-Lease: hit`. The adapter copies these onto each command record together with what it observed (the gateway round trip, so the difference is its own share, and the total to the terminal event) and exposes them two ways: an `X-Sandswap-Timing` header on `/command/status/{id}`, `/command/{id}/logs`, and file responses (`op=stat` and the same three layers), and one `command finished` log line per command. `scripts/sandswap-env/verify.py` prints the layers for every command it runs. On a nested-KVM host the in-guest exec dominates a cold command (about 12 ms of a 13 ms gateway time, the rest is mount and dispatch), while the adapter adds under 1 ms and the Python SDK about 1–2 ms.

## Files and endpoints

- Sandswap's file API reaches the sandbox workspace only. Paths under `/workspace` map onto it directly (read, write, upload, download with Range, list, mkdir, remove, rename, chmod); other paths need a command and answer 400.
- Port `44772` resolves to the adapter; port `18080` resolves to the same URL and answers 501 so SDK create flows that look the policy port up keep working; every other port is refused because a Sandswap sandbox exposes nothing inbound.
- execd tokens are derived by the server from the shared key ring (`[execd].auth_signing_key_file`) and verified by the adapter with the same file, so rotation keeps existing sandboxes valid.

## Capability boundaries

| Capability | On Sandswap |
|---|---|
| create / get / list / delete / renew / metadata | Supported |
| Foreground and background commands, status, cursor-paged logs, interrupt | Supported (see the strategies above) |
| Files under `/workspace` | Supported |
| pause / resume | Refused with `SANDBOX::PAUSE_RESUME_NOT_SUPPORTED`: Sandswap has no pause; compute is released automatically when a sandbox goes idle |
| Snapshots, `/templates`, network policy, Credential Vault | Not supported in this revision |
| Inbound ports, PTY, Jupyter code execution, metrics, sessions, volumes, GPUs, multi-tenancy | Not supported; the adapter answers 501 naming the feature |

Resource limits select the VM: Sandswap schedules a sandbox onto a pooled tinyVM whose spec must satisfy `resourceLimits`, so operators align pool specs with the limits their users request; a request that fits no pooled spec creates the sandbox but every command then answers `NO_AVAILABLE_SANDBOX`.

## Security model

Isolation is Sandswap's: a KVM tinyVM with a minimized guest kernel, a PID 1 warden that chroots every command, a virtio-fs allow-list that decides which host directory the guest can see at all, and a per-tenant clearing chain before a VM is reused. OpenSandbox adds the usual control-plane pieces: API-key auth on the lifecycle server, per-sandbox execd tokens on the data plane, and strict sandbox-id validation. The adapter holds the Sandswap agent API key and can run code in every sandbox that agent owns, so it is deployed with the same trust as the lifecycle server. Sandswap ships no network policy; outbound control needs a separate enforcer consuming its [egress enabler contract](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/egress-enabler.md).
