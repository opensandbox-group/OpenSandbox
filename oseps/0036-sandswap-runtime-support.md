---
title: Sandswap Runtime Support
authors:
  - "@ChaoyiHuang"
creation-date: 2026-11-28
last-updated: 2026-12-05
status: draft
---

# OSEP-0036: Sandswap Runtime Support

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

Add [Sandswap](https://github.com/ChaoyiHuang/sandswap) as a runtime backend behind `runtime.type = "sandswap"`: a new `sandswap-adapter` component implements the execd API that the SDKs already speak and translates it to Sandswap's agent API, while the lifecycle server drives sandboxes through Sandswap's human API. Existing SDKs work unchanged, and Sandswap itself is not modified.

Sandswap is a compute-and-disk decoupled tinyVM architecture built for AI agents: the tinyVM is pure compute, only a custom hardened guest kernel and a PID 1 warden with zero baked-in rootfs, and the disk is the agent's own rootfs directory (SandFS), which is mounted via virtio-fs allow-dirs on demand (~2.3 ms cold, ~0.96 ms warm) and keeps files and pip/apt installs persistent. Because nothing is baked into the VM, there is no boot, no image pull, and no snapshot/suspend/resume/restore; and once a sandbox is idle past a configurable threshold (down to 1 ms), its SandFS swaps out asynchronously off the response path (~3.1 ms), scrubbing state for the next agent, so one tinyVM serves many sandboxes and an idle one holds no compute. Sharing one tinyVM is safe because a custom-hardened guest kernel, the PID 1 warden, a purpose-built sandvmm, and host defenses enforce 4-layer isolation, matching or exceeding traditional VMs.

In a recorded bare-metal run, Claude Code completed a coding task entirely inside a Sandswap sandbox: with its local shell and file tools denied, every tool call went Claude Code → MCP → gateway → a tinyVM mounted with the agent's SandFS → back to the model. Sandswap's own overhead averaged 1.37 ms per tool call (8.2 ms across its six sandbox tool calls). The turn took 54.6 s over seven LLM calls, of which 54.3 s was the model; the six tool calls that reached the sandbox took 276 ms in total: 217.5 ms was the agent's commands actually executing, 8.2 ms was Sandswap's own overhead (mount, dispatch, file I/O), about 38 ms was the client's per-call MCP connection, and 12 ms was one call the analyzer does not split ([walkthrough](https://github.com/ChaoyiHuang/sandswap/blob/main/examples/claude-code/README.md#step-9--see-where-the-time-went)). On bare-metal KVM a command's gateway round trip is 0.88–0.96 ms warm and 1.99–2.19 ms cold including the mount at P95, a swap-out takes about 3 ms, and one tinyVM sustains up to 183 cold reuses per second, so a sandbox held per agent would have had work to do for 0.5% of that turn ([latency report](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/benchmark/baremetal.md), [load report](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/benchmark/baremetal-load.md)).

## Motivation

Every existing backend provisions a sandbox-shaped runtime per sandbox: a container (Docker, Kubernetes) or a microVM (FastSandbox), each with an `execd` inside it. For AI agent workloads, where tool calls take milliseconds and the model's reasoning takes seconds, that runtime idles for almost all of its life. Sandswap inverts the model: compute is a pool of warm tinyVMs time-shared across sandboxes at millisecond granularity, and only the sandbox's files persist. OpenSandbox users should be able to choose that trade-off without changing a line of SDK code.

### Goals

- Select Sandswap with `runtime.type = "sandswap"` and a `[sandswap]` config block; no Kubernetes, Docker, or secure-runtime configuration applies.
- Keep the public lifecycle API and SDKs unchanged: create, get, list, delete, renew expiration, patch metadata, and endpoint resolution behave as on other backends, and the execd endpoints the SDKs call (commands, background command status/logs, files under `/workspace`) work through the existing contracts.
- Make the data plane an independent component, `sandswap-adapter`, that translates the execd API to the Sandswap agent API and runs outside the VM (Sandswap tinyVMs run no execd and have no stable per-sandbox address).
- Preserve execd semantics where Sandswap allows it (real exit codes, separated stdout/stderr, cursor-paged logs, timeouts, interrupts) and refuse everything else with an explicit, named error instead of a silent approximation.

### Non-Goals

- pause/resume: Sandswap has no such concept; compute is released automatically when a sandbox goes idle.
- Snapshots, the `/templates` catalog, and runtime network policy / Credential Vault on this backend.
- Inbound port exposure, PTY terminals, Jupyter code execution, metrics, isolated sessions, volumes, GPUs, Windows sandboxes.
- Multi-tenancy (`[tenants]` is rejected with this runtime in this revision).
- Any change to Sandswap itself. Optional Sandswap-side enhancements that would remove the remaining approximations are listed under [Alternatives](#alternatives).
- Running more than one `sandswap-adapter` replica. The adapter is a singleton in this revision; sharing its command state so it can scale out is the follow-up.

## Requirements

| ID | Requirement | Priority |
|----|-------------|----------|
| R1 | A new `runtime.type = "sandswap"` with a `[sandswap]` block; incompatible blocks are rejected at configuration load | Must Have |
| R2 | Sandbox ids address the backing SandFS (`ssw-<sandfs_id>`), and endpoint lookups return the adapter's URL | Must Have |
| R3 | SDK command and file operations work through the execd contract with real exit codes | Must Have |
| R4 | execd access tokens are verified by the adapter with the same key ring the server uses for other runtimes | Must Have |
| R5 | Unsupported operations answer an explicit error (400 or 501) naming what is unsupported | Must Have |
| R6 | Sandswap stays unmodified | Must Have |
| R7 | Expiration, restart recovery of expiration timers, metadata patching, and listing parity with other backends | Should Have |

## Proposal

```
SDK / CLI / MCP
  | lifecycle (/v1)                        execd API (path-prefixed routes)
  v                                              v
OpenSandbox server (FastAPI)          sandswap-adapter (Go, components/sandswap-adapter)
  SandswapService                        /sandboxes/{sandbox-id}/command | /files | ...
  | human API (control plane)              | agent API (307-aware, bounded retries)
  +---------------> Sandswap gateway <-------+
                         | gRPC stream
                   sandlot (per node) -- KVM + virtio-fs allowed_dirs swap --> pooled tinyVMs
```

- **Lifecycle**: one OpenSandbox sandbox maps to one SandFS. Creation is a `POST /human/sandfs` record (an overlay SandFS copies no template bytes), deletion is `DELETE /human/sandfs/{id}`, and the server owns expiration with the same timer pattern Docker uses. OpenSandbox-only fields (metadata, env, image, expiry) live in a file-backed record store so timers survive a restart.
- **Endpoints**: `GET /sandboxes/{id}/endpoints/44772` returns `<adapter_endpoint>/sandboxes/<id>` plus the per-sandbox `X-EXECD-ACCESS-TOKEN` derived from the shared key ring; port 18080 resolves to the same URL so SDK create flows that look the policy port up keep working (the adapter answers 501); every other port is refused because Sandswap sandboxes expose nothing inbound.
- **Data plane**: the adapter serves the execd subset Sandswap can honor. Commands use one of two strategies: a Sandswap sync exec (separate streams, real exit code, output on completion) for foreground commands, the default untimed one included, and a background exec whose wrapper parks stdout/stderr/exit status under `/workspace/.opensandbox-data/commands/<id>/` for background commands (the long-task form, as in OpenSandbox) and timeouts beyond the sync ceiling, polled through the file API and cleaned up afterwards. Files under `/workspace` map onto the Sandswap file API; paths elsewhere are refused.
- **Status mapping**: an active SandFS is `Running`, `deleting` is `Stopping`; the operator-driven template swap (`detaching`/`detached`) leaves the sandbox `Running` with a `reason` explaining why commands are refused; pause/resume are refused with `SANDBOX::PAUSE_RESUME_NOT_SUPPORTED`.

### Notes/Constraints/Caveats

1. **Host prerequisites are Sandswap's**: `/dev/kvm`, `/dev/vhost-vsock`, host kernel >= 5.10, the `bpf` LSM, x86_64. Most managed Kubernetes node pools cannot run it.
2. **Resource limits select the VM.** Sandswap schedules a sandbox onto a pooled VM whose spec must satisfy `resourceLimits.cpu`/`memory`; a request that fits no pooled spec creates the sandbox but every command then answers `503 NO_AVAILABLE_SANDBOX`. Operators align pool specs with the limits their users request.
3. **Sandswap's exec limits are platform limits, stated rather than hidden**: OpenSandbox's default is a synchronous foreground command and `background: true` marks a long task; Sandswap makes the same split, so the default maps to a Sandswap sync exec. A sync exec is clamped to the gateway's configured maximum (180 s by default) and keeps 1 MiB per output stream; when Sandswap truncates a stream, the adapter appends its truncation notice to `stderr` as an ordinary `stderr` event, a standard execd event type every SDK already surfaces, so the loss is never silent and the exit code stays the command's own. A background exec holds its VM for at most the gateway's background lease (1 hour by default).
4. **A command without a timeout is bounded by the sync maximum**: execd promises that an omitted timeout is not enforced, and Sandswap has no unbounded sync exec. The adapter therefore requests the whole configured maximum for such a command and reports `CommandTimeout` explicitly if it is hit. A foreground command that needs longer declares it with a timeout above the maximum, which runs it as a background exec, or uses `background: true`. Operators can raise the maximum on the gateway (`-max-exec-timeout-sec`) together with the warden's matching limit, and the lease with `-max-background-lease-sec`; the adapter's `--sync-exec-cap-seconds` and `--max-background-lease-seconds` have to follow. Timeouts beyond the lease are refused at start.
5. **Only `/workspace` is reachable through the file API**; reading or writing other paths needs a command. Every command runs as root, so `uid`/`gid` are refused.
6. **The adapter holds the Sandswap agent API key** and can run code in every sandbox the agent owns; deploy it with the same trust as the lifecycle server. execd token verification and strict sandbox-id validation are the front gates.
7. **Sandbox env comes from the server's record store**: the adapter reads `--sandbox-records-dir`, so it must be colocated with, or share a volume with, the server in this revision.
8. **The adapter is a singleton with in-memory state in this revision**: command records and logs live in the adapter process, so every request for a sandbox must reach the same replica and `adapter_endpoint` addresses exactly one adapter instance. A restart forgets running background commands (they keep running on Sandswap until their lease ends) and finished command logs. Moving command state to a shared store, so the adapter can run with several replicas, is the follow-up.

### Risks and Mitigations

| Risk | Impact | Mitigation |
|------|--------|------------|
| A sync command cannot be interrupted on the Sandswap side | The process runs to completion or to its timeout, holding the VM | The interrupt still detaches the client and reports `CommandExecError`; the error text says the process keeps running |
| Parked output under `/workspace/.opensandbox-data` pollutes the workspace | Agents may `git add .` the directory | Removed as soon as the command is collected; the wrapper recreates its directory if the command removes it; long-running work should use background mode |
| An operator deletes a SandFS outside OpenSandbox | The server still lists the sandbox | `get` observes the 404, drops the local record, and returns 404; `list` joins records with the live SandFS list |
| Pool spec and requested limits disagree | Every command returns `NO_AVAILABLE_SANDBOX` | The adapter retries the never-dispatched 503 classes a bounded number of times, then surfaces the gateway error; the guide explains the alignment |
| Multi-gateway 307 redirects strip `Authorization` | Requests fail at the owning gateway | The adapter sends `X-Sandswap-Api-Key` as well, which survives cross-host redirects |
| The adapter is deployed with more than one replica | Status, log, and interrupt requests for a command reach a replica that does not hold it and answer 404 | Documented as unsupported: `adapter_endpoint` must address a single instance. A shared command store is the follow-up that lifts this |
| A foreground command without a timeout runs longer than Sandswap's sync maximum | Killed by Sandswap at the maximum (180 s by default) | A platform limit stated up front and reported as `CommandTimeout`; run longer with a timeout above the maximum or in background mode, or raise the gateway maximum and the adapter's matching setting |
| A background command reaches its lease | Killed by Sandswap at the lease (1 hour by default) | Timeouts beyond the lease are refused at start; an untimed background command runs with the lease and the adapter reports it explicitly when it is hit |

## Design Details

### Server configuration

```toml
[runtime]
type = "sandswap"          # runtime.execd_image is not needed: no execd runs in a tinyVM

[sandswap]
gateway_url = "http://sandswap.local:3100"            # human API (control plane)
adapter_endpoint = "sandswap-adapter.opensandbox.svc:8080"
agent_id = "agent-..."                                 # owns every SandFS OpenSandbox creates
agent_api_key_file = "/etc/opensandbox/sandswap-agent-key"
default_template = "ubuntu:24.04"
template_map = { "python:3.12" = "python-312:v1" }     # request image -> pre-registered Sandswap template
mode = "overlay"                                       # read-only template + writable /workspace

[execd]
auth_signing_key_file = "/etc/opensandbox/execd-keys.json"   # shared with the adapter
```

`validate_runtime_blocks` rejects `[kubernetes]`, `[agent_sandbox]`, `[secure_runtime]`, a non-direct `[ingress]`, egress forward mode, and `[tenants]` with this runtime, and requires `[sandswap]`. `execd.auth_signing_key_file`, previously Kubernetes-only, is now also accepted here. `runtime.execd_image` becomes optional and is required for the other runtimes by validation.

### Request mapping

`map_create_request` accepts `image.uri` (through `template_map`/`default_template`), `resourceLimits.cpu`/`memory` (rounded up to whole vCPUs and MiB), `env`, `metadata`, `timeout`, and an idling `entrypoint` (`tail -f /dev/null`, `sleep infinity`). Everything else — `snapshotId`, `templateId`, `volumes`, `platform`, `resourceRequests`, `networkPolicy`, `credentialProxy`, `secureAccess`, `lifecycle`, other resource keys, non-idling entrypoints, extension keys — is rejected with 400 and a reason, mirroring the fast-sandbox backend.

### Server modules

- `services/sandswap/client.py`: human API client; errors carry the gateway's `{error, error_code}` shape.
- `services/sandswap/mapping.py`: request mapping, id translation, status mapping.
- `services/sandswap/records.py`: file-backed record store (atomic writes, one file per sandbox).
- `services/sandswap/service.py`: `SandswapService(SandboxService, ExtensionService)` with per-sandbox lifecycle locks and expiration timers; `restore_expirations()` re-arms timers on startup.
- `factory.py`, `snapshot_runtime_factory.py` (`NoopSnapshotRuntime`), `main.py` (gateway `/ready` probe at startup), `tenants`, `cli.py` (config skeleton), `constants.py` (`SANDSWAP::*` and `SANDBOX::PAUSE_RESUME_NOT_SUPPORTED` codes).

### Adapter routes

| execd route | Implementation |
|---|---|
| `GET /ping`, `GET /ready` | Open, no token; SDK readiness probes |
| `POST /command` | SSE. Sync strategy or file-redirected strategy; `init`, `stdout`, `stderr`, `error{ename,evalue,traceback,exit_code}`, `execution_complete{exit_code}`, `ping` keepalives every 3 s |
| `DELETE /command?id=` | Interrupts the command: a file-redirected run is killed on Sandswap; a sync exec has no handle, so the client is detached and the error says the process keeps running (see Risks) |
| `GET /command/status/{id}`, `GET /command/{id}/logs?cursor=` | Served from the adapter's per-command record (bounded buffer, `EXECD-COMMANDS-TAIL-CURSOR` header, 24 h retention) |
| `/files/info`, `/files/upload`, `/files/download` (Range and line mode), `/files/mv`, `/files/permissions` (mode only), `/files` DELETE, `/directories/list`, `/directories` POST/DELETE | Translated to `/agent/file` |
| sessions, PTY, code, metrics, proxy, policy, search, replace, isolated, filesystem identity | 501 `NOT_SUPPORTED` naming the feature |

File operations carry Sandswap's timing as well (`X-Sandswap-Timing: op=stat ...`), and the adapter surfaces Sandswap's text fallbacks for a listing or stat it could not serialize as errors rather than empty results.

Polling exists only on the file-redirected strategy, whose commands are long tasks by declaration (background mode, or a timeout beyond the sync ceiling): the adapter checks once right after the start and then at a fixed, configurable interval (500 ms by default), a few file reads per poll.

Token verification derives `base64url(HMAC-SHA256(master, sandbox_id))` for every retained key in the ring, exactly as `ExecdTokenManager` mints it on the server, so rotation keeps old sandboxes valid and no verifier travels anywhere.

### Measurements

One run of `scripts/sandswap-env/verify.py` on a single-node Sandswap deployment (nested KVM on a cloud VM, 2 pooled `small` VMs, overlay template), through the Python SDK: `Sandbox.create` to ready 37–60 ms, warm file reads and listings 4–5 ms. Every command reports Sandswap's own breakdown next to the integration's share; for a cold foreground `echo`-class command of about 15 ms the in-guest exec is about 12 ms, Sandswap's sandlot and gateway layers about 1.5 ms, the adapter under 1 ms, and the SDK plus HTTP 1–2 ms. These are engineering observations, not a benchmark: the time is Sandswap's, and the breakdown exists so that a slow call can be attributed rather than guessed. The run was on nested virtualization, where every guest↔host crossing is amplified: Sandswap's own reports put bare metal 3–4× faster on the same path, with a warm command's round trip at 3.7 ms nested against 1.0 ms on bare metal and a cold one at 7.2 ms against 2.1 ms, so expect the Sandswap share of these figures to shrink accordingly on bare metal ([nested-virtualization report](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/benchmark/nested-virt.md), [bare-metal report](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/benchmark/baremetal.md)).

The template decides most of the remaining time: on the same host, the busybox template reproduces Sandswap's nested-virtualization benchmark (cold exec P50 5.6 ms, warm 2.8 ms) while an Ubuntu overlay template costs 12.8 ms cold and 9.1 ms warm, because its dynamically linked `sh` pays the loader and libc page faults through virtio-fs on every exec.

## Test Plan

- Server unit tests: configuration validation (`tests/test_sandswap_config.py`); lifecycle against a fake gateway over `httpx.MockTransport` (`tests/test_sandswap_service.py`): request mapping and rejections, template-not-found and storage-plane-unavailable errors, status mapping, pause/resume refusal, renew and metadata patch, endpoints and the derived token, expiry timers and restart recovery, factory and snapshot runtime selection.
- Adapter unit tests: key-ring verification and rotation, script wrapping, log buffers and cursors, client error parsing, retries, redirects, and an end-to-end suite against an in-memory fake of the agent API (sync and background commands, timeout, interrupt, files, auth, 501 routes).
- End-to-end: `scripts/sandswap-env/verify.py` on a Sandswap host, see [Measurements](#measurements).
- Regression: the full server suite passes with the new `runtime.type` branch points (3544 tests at the time of writing).

## Drawbacks

- A narrower contract than container backends: no pause/resume, snapshots, inbound ports, interactive terminals, or code interpreter.
- New deployable (`sandswap-adapter`) that must share a key ring and the records directory with the server.
- Sandswap's host requirements exclude most managed Kubernetes offerings.
- Output beyond 1 MiB per stream on the sync path is truncated by Sandswap and only reported, not prevented.
- The adapter must run as a single replica: command state is in memory, and a restart loses running background commands and finished logs.
- A command without a timeout is bounded by Sandswap's sync maximum (180 s by default) rather than unbounded as execd promises, and a longer foreground command has to say so with a timeout; the limit is configurable by the operator and reported explicitly.

## Alternatives

- **Run execd inside the tinyVM.** Rejected: tinyVMs are time-shared across sandboxes, so there is no stable per-sandbox address, and the warden kills every agent process when a mount is released.
- **Implement the execd routes inside the Sandswap gateway.** Rejected: it couples Sandswap to the execd contract and moves OpenSandbox-only semantics (command records, log cursors) into another project; the adapter keeps Sandswap unmodified.
- **Compose Sandswap under `runtime.type = "kubernetes"` like FastSandbox.** Deferred: Sandswap has its own control plane and works from bare metal, so a standalone type is the smaller, clearer first step; composition can follow.
- **Sandswap-side enhancements** (optional, none required): capturing exit codes and exposing byte-offset logs for background execs would remove the parked-output workaround; passing `warden.max_output_bytes` from sandlot would make the sync output cap configurable; overlay volume export/import would enable snapshots; pulling plain OCI images as templates would remove the template pre-registration step.

## Infrastructure Needed

- A Sandswap deployment reachable over HTTP from both the server and the adapter, with templates registered on its storage plane and pool specs aligned with requested resource limits.
- A shared execd key ring file and the server's records directory available to the adapter.

## Upgrade & Migration Strategy

Purely additive: a new `runtime.type` value, a new optional `[sandswap]` block, a new optional `execd.auth_signing_key_file` use, and `runtime.execd_image` becoming optional only for this runtime. Existing configurations validate exactly as before; no API, SDK, or CLI change.
