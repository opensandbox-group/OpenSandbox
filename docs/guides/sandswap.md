---
title: Sandswap Runtime
description: Run OpenSandbox sandboxes on Sandswap — pooled, time-shared KVM tinyVMs with per-sandbox persistent storage and no boot, image pull, or snapshot restore on create.
---

# Sandswap Runtime Guide

This guide sets up `runtime.type = "sandswap"`: the OpenSandbox lifecycle server drives Sandswap sandboxes, and the `sandswap-adapter` component gives SDKs the execd API they already use. Design and boundaries: [Sandswap architecture](/architecture/sandswap/). Proposal: [OSEP-0036](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0036-sandswap-runtime-support.md).

## What you get

- `Sandbox.create()` returns a running sandbox in tens of milliseconds without booting a VM, pulling an image, or restoring a snapshot: a sandbox is a persistent SandFS record on the gateway, mounted into a pooled tinyVM only while a command runs.
- Commands and files work through the normal SDK calls; file operations under `/workspace` take the warm execution path.
- An idle sandbox holds no CPU or memory. There is nothing to pause: Sandswap releases the VM when a sandbox goes idle and keeps only its files.

## Prerequisites

- A Sandswap deployment ([install bare metal](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/deployment/install-baremetal.md) or [Kubernetes](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/deployment/install-kubernetes.md)) reachable over HTTP from both the server and the adapter. The host needs `/dev/kvm`, `/dev/vhost-vsock`, kernel >= 5.10, and the `bpf` LSM.
- At least one template registered on the Sandswap storage plane in the mode you will use (`template-tool import` plus push, or a local template directory).
- The OpenSandbox server (`server/`) and the `sandswap-adapter` binary (`cd components/sandswap-adapter && make build`, or its image).

## Step 1: prepare Sandswap

Create one agent that owns every sandbox OpenSandbox manages, and keep its API key for the adapter and server:

```bash
sandctl api agent create --name opensandbox
# or: curl -s -X POST http://sandswap.local:3100/human/agent -d '{"name":"opensandbox"}'
```

Note the pool specs of your `sandlot.yaml` (`specs:` / `pool:`): every sandbox's `resourceLimits` must fit one of them, because Sandswap schedules a sandbox onto a pooled VM whose spec satisfies the request. With `small: {vcpus: 2, memory_mb: 256}`, pass `resource={"cpu": "2", "memory": "256Mi"}` (or less) when creating sandboxes. A request that fits no pooled spec still creates the sandbox, but every command answers `503 NO_AVAILABLE_SANDBOX`.

Register the images you want to use as templates (Sandswap templates are OCI artifacts; a plain image is converted once with `template-tool import`), for example `python-312:v1` from `python:3.12`.

## Step 2: share an execd key ring

The server mints a per-sandbox `X-EXECD-ACCESS-TOKEN` and the adapter verifies it from the same file:

```bash
openssl rand -base64 32 > /tmp/master.key
printf '{"active": "k1", "keys": {"k1": "%s"}}' "$(cat /tmp/master.key)" > /etc/opensandbox/execd-keys.json
chmod 0600 /etc/opensandbox/execd-keys.json
```

## Step 3: run the adapter

```bash
./bin/sandswap-adapter \
  --listen-addr 0.0.0.0:8080 \
  --agent-api-url http://sandswap.local:3000 \
  --agent-api-key-file /etc/opensandbox/sandswap-agent-key \
  --auth-key-ring-file /etc/opensandbox/execd-keys.json \
  --sandbox-records-dir ~/.opensandbox/sandswap
```

`--sandbox-records-dir` is the server's record directory, which supplies the `env` a sandbox was created with to every command; mount it into the adapter when the two run in different containers. `--sync-exec-cap-seconds` must match the gateway's `-max-exec-timeout-sec` if you changed it.

## Step 4: configure the server

```toml
[server]
api_key = "your-secret-api-key"

[runtime]
type = "sandswap"

[sandswap]
gateway_url = "http://sandswap.local:3100"
adapter_endpoint = "adapter.opensandbox.example:8080"   # where SDK clients reach the adapter
agent_id = "agent-..."
agent_api_key_file = "/etc/opensandbox/sandswap-agent-key"
default_template = "ubuntu:24.04"
template_map = { "python:3.12" = "python-312:v1" }
mode = "overlay"

[execd]
auth_signing_key_file = "/etc/opensandbox/execd-keys.json"
```

Start the server with `opensandbox-server --config server.toml`; it probes the gateway's `/ready` and fails fast if Sandswap is unreachable. See `server/opensandbox_server/examples/example.config.sandswap.toml` and the [configuration reference](https://github.com/opensandbox-group/OpenSandbox/blob/main/server/configuration.md#sandswap--only-when-runtimetype--sandswap).

## Step 5: use it

```python
from datetime import timedelta
from opensandbox import Sandbox   # the sync SDK: from opensandbox.sync import SandboxSync

sandbox = Sandbox.create(
    "python:3.12",                 # mapped to the python-312:v1 template
    entrypoint=["sleep", "infinity"],  # accepted for contract compatibility; nothing runs between commands
    timeout=timedelta(minutes=10),
    resource={"cpu": "2", "memory": "256Mi"},   # must fit a Sandswap pool spec
    connection_config=config,
)
sandbox.commands.run("echo hello > /workspace/hello.txt")
print(sandbox.files.read_file("/workspace/hello.txt"))
sandbox.kill()
```

The same works from the CLI (`osb sandbox create ...`, `osb command run ...`) and the other SDKs: nothing in the client changes. `scripts/sandswap-env/verify.py` runs the whole flow with timings.

## What is different from container runtimes

| Operation | On Sandswap |
|---|---|
| `pause()` / `resume()` | Refused with `SANDBOX::PAUSE_RESUME_NOT_SUPPORTED`. There is nothing to pause; delete the sandbox to release its storage. |
| `entrypoint` | Accepted only as an idling command and never executed; commands run through the execd API. |
| Snapshot, templates, `networkPolicy`, Credential Vault | Rejected at create time; the lifecycle routes answer 501. |
| Ports | Only the execd endpoint exists. `get_endpoint` for any user port answers 400: Sandswap sandboxes expose nothing inbound. |
| Sessions, PTY, code interpreter, metrics | 501 from the adapter. |
| Files | Only `/workspace` is reachable through the file API; other paths need a command. Commands run as root, so `uid`/`gid` are refused. |
| Long commands | A foreground command without a timeout (the SDK default) runs as a sync exec and is bounded by Sandswap's sync maximum (180 s by default), a Sandswap platform limit reported as `CommandTimeout`. A longer foreground command passes a timeout above the maximum; it then runs through the file-redirected path, which parks its output under `/workspace/.opensandbox-data/` until the command finishes, and is bounded by the gateway's background lease (1 hour by default). Both limits can be raised on the gateway, with `--sync-exec-cap-seconds` and `--max-background-lease-seconds` on the adapter set to match. |
| Output size | A foreground command on the sync path keeps 1 MiB per stream; the adapter emits a warning event when Sandswap truncated output. |

## Seeing where the time goes

Every command and file operation carries a timing breakdown: `GET <execd endpoint>/command/status/<id>` (with the execd token) returns an `X-Sandswap-Timing` header such as `strategy=sync lease=miss total_ms=15.2 adapter_ms=0.9 gateway_ms=13.9 sandlot_ms=13.2 exec_ms=12.4`, and the adapter logs the same values as one `command finished` line. `exec_ms` is the in-guest command itself, the `sandlot`/`gateway` layers are Sandswap's dispatch, `adapter_ms` is the adapter's share of the gateway call, and `lease=miss` means the command paid a cold mount. `scripts/sandswap-env/verify.py` prints these layers for each command next to the SDK-side time, so a slow call can be attributed to the guest, Sandswap, the adapter, or the client.

### Why a command costs what it costs

The dominant term is the template's `/bin/sh`. Measured on one nested-KVM host with the same Sandswap deployment, `echo hi` through the gateway:

| Template | Cold exec (mount + command) P50 | Warm exec P50 |
|---|---|---|
| Ubuntu 24.04 overlay (`/bin/sh` is dynamically linked `dash`) | 12.8 ms | 9.1 ms |
| BusyBox flat (`/bin/sh` is static `busybox`) | 5.6 ms | 2.8 ms |

A dynamically linked shell pays the dynamic loader and libc mapping on every exec, and inside a tinyVM those page faults cross virtio-fs, which nested virtualization amplifies; Sandswap also drops the guest page cache at every unmount, so each cold command re-reads the binary. Pick a small, statically linked template for latency-sensitive agent loops, and a full distribution when the workload needs its packages. The cold/warm difference (about 3.5 ms) is the mount itself, and every SDK command pays it because the sticky lease window is 3 ms.

## Troubleshooting

- **Every command returns `NO_AVAILABLE_SANDBOX`**: the sandbox's `resourceLimits` fit no pooled VM spec; recreate it with limits within `specs:`/`pool:` of `sandlot.yaml`.
- **`create` fails with `SANDSWAP::TEMPLATE_NOT_FOUND`**: the mapped template is not registered on the storage plane; `sandctl api template list` on the gateway.
- **SDK `create()` waits and times out**: the adapter is unreachable at `adapter_endpoint`, or the key ring differs between server and adapter (the SDK gets 401 from `/command`). Compare `execd-keys.json` on both sides.
- **`create` fails with `GATEWAY_UNREACHABLE`**: `gateway_url` must point at the human listener (`:3100`), `--agent-api-url` at the agent listener (`:3000`).
- **A listing answers 500 with gateway text**: Sandswap could not serialize the directory listing; the message is the gateway's.
