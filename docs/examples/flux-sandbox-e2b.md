---
title: Flux-sandbox E2B
description: Create an E2B-mode sandbox, run commands, and transfer files by talking to envd's Connect RPC interface directly.
---

# Flux-sandbox E2B Example

Create an E2B-mode sandbox, run commands, and transfer files.

## Why this example bypasses the SDK's commands/files APIs

A sandbox running under the `flux` runtime in E2B mode exposes **envd** on port 49983.
envd's interface is Connect RPC:

| Operation | envd endpoint |
|-----------|---------------|
| Run a command | `POST /process.Process/Start` (server-streaming) |
| Upload | `POST /files?path=...` (multipart; form field name must be `file`) |
| Download | `GET /files?path=...` |
| Health | `GET /health` (204) |

The OpenSandbox SDK's `commands` / `files` APIs are built against the execd REST
contract (`/command`, `/files/upload`, `/files/download`). Those paths do not exist
on envd, so calling them against an E2B sandbox fails with 404.

OpenSandbox provides two things for such a sandbox:

1. **Control plane** — create / inspect / destroy, and endpoint resolution
   (delegated to the flux-sandbox controller over gRPC).
2. **Generic forwarding** — `/sandboxes/{id}/proxy/{port}`, a protocol-agnostic
   L7 reverse proxy.

What it does not provide is protocol adaptation. This example fills that gap:

```
lifecycle   -> OpenSandbox SDK (SandboxSync)     # the only part needing an API key
exec/files  -> envd wire protocol, stdlib only   # see envd_client.py
```

## Files

| File | Purpose |
|------|---------|
| `main.py` | Runnable demo, plus a small CLI over the same code |
| `envd_client.py` | Reusable client: envd protocol (protobuf + Connect framing) and lifecycle helpers |

`envd_client.py` is the part to lift into a real integration. It implements the
protobuf wire format and Connect framing itself, so the data plane has no third-party
dependencies at all.

## Prerequisites

An OpenSandbox deployment with the `flux` runtime configured, and a sandbox group
routed to E2B. Set:

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `127.0.0.1:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | _(optional)_ | API key; needed by the SDK calls, not by `--endpoint` mode |
| `SANDBOX_IMAGE` | `ubuntu-22-04-custom` | E2B **template name** (see below) |
| `E2B_SANDBOX_GROUP` | `sg-e2b` | Sandbox group routed to E2B (see below) |
| `ENVD_VIA` | `proxy` | `proxy` (through the server) or `direct` (straight to the CNI IP) |
| `ENVD_ACCESS_TOKEN` | _(optional)_ | envd's `X-Access-Token`, if envd is configured with one |

## Filling in the values

`SANDBOX_IMAGE` and `E2B_SANDBOX_GROUP` are deployment-specific -- the defaults above
come from one test environment. Find yours before creating anything.

**Server address.** The OpenSandbox server Service (port 8080 by default):

```shell
kubectl get svc -A | grep -i opensandbox
```

**API key.** Check `[server] api_key` in the server's `config.toml`. When it is empty
the server requires an explicit acknowledgment at startup and does not authenticate
incoming requests, so `SANDBOX_API_KEY` can be omitted.

**Sandbox group.** E2B mode is decided by the SandboxGroup's `agentEnv.RUNTIME_TYPE`,
not by any server-side setting:

```shell
kubectl get sandboxgroups -A -o custom-columns=\
NAME:.metadata.name,NS:.metadata.namespace,RUNTIME:.spec.agentEnv.RUNTIME_TYPE
```

Pick the group whose `RUNTIME` is `e2b`, or empty -- an absent value defaults to `e2b`.
Use its `NAME`. SandboxGroup CRs live in the `flux-system` namespace by default.

This parameter is required on every create; there is no server-level default. Without
it the server rejects the request with `extensions['sandboxGroup'] is required for
flux-sandbox runtime`.

**Template.** In E2B mode `SANDBOX_IMAGE` is not a container image but an **E2B
template name**. The scheduler resolves it through the Template Manager into the
`template-id` / `build-id` / `team-id` annotations the sandbox boots from, and
creation fails early when it cannot. Ask whoever built the templates for the name
they used.

## Run the demo

```shell
uv pip install opensandbox
python examples/flux-sandbox-e2b/main.py
```

The demo creates a sandbox, waits for envd to come up, runs a command (streaming
stdout and stderr), uploads a file and reads it back from inside the sandbox, writes
a file in the sandbox and downloads it, then destroys the sandbox. Each round trip is
checked against what was sent, so a silent failure shows up as an error rather than a
misleading success.

## Use it as a CLI

The same code drives the full lifecycle from the shell:

```shell
python examples/flux-sandbox-e2b/main.py create                          # prints the sandbox id
python examples/flux-sandbox-e2b/main.py exec <sandbox_id> "uname -sr"
python examples/flux-sandbox-e2b/main.py upload <sandbox_id> ./local.txt /home/user/remote.txt
python examples/flux-sandbox-e2b/main.py download <sandbox_id> /home/user/remote.txt ./back.txt
python examples/flux-sandbox-e2b/main.py health <sandbox_id>
python examples/flux-sandbox-e2b/main.py rm <sandbox_id>
```

`create` takes `--image`, `--group`, and `--ttl-minutes`. `exec` streams output as it
arrives and exits with the command's exit code, so it composes in shell pipelines.

`create`, `rm`, and any command given a sandbox_id resolve the endpoint through the
OpenSandbox API, so they need the SDK installed and `SANDBOX_DOMAIN` /
`SANDBOX_API_KEY` set.

Commands that resolve by sandbox_id also **wait for the sandbox to become ready**
before talking to it, up to `--wait-timeout` seconds (default 60; `0` probes once
without waiting). This is not optional politeness: `create` skips the SDK's health
check on purpose (see below), so nothing else has waited, and a create immediately
followed by exec would otherwise fail intermittently. Only transient conditions are
retried -- a missing sandbox or a rejected request fails immediately.

To drive a sandbox without installing the SDK at all, pass the envd address directly.
The endpoint is in the Sandbox CR (`kubectl -n flux-system get sandbox <id> -o jsonpath='{.status.endpoints}'`):

```shell
python examples/flux-sandbox-e2b/main.py --endpoint 10.233.69.159:49983 exec <id> "echo hi"
python examples/flux-sandbox-e2b/main.py --endpoint 10.233.32.2/sandboxes/<id>/proxy/49983 exec <id> "echo hi"
```

## Choosing between `proxy` and `direct`

| | `proxy` (default) | `direct` |
|---|---|---|
| Address | `<server>/sandboxes/<id>/proxy/49983` | `<CNI-IP>:49983` |
| Client network requirements | none beyond reaching the server | must reach the sandbox CNI network |
| API key needed | no | no |

## Known limitations

- **`proxy` mode cannot select the executing user.** The proxy strips the
  `Authorization` header, so Basic Auth cannot be used. envd's Basic Auth only picks
  the OS user anyway — the password is never checked
  (`packages/envd/internal/permissions/authenticate.go`). To run as a specific user,
  use `sudo -u <user>` inside the command, switch to `direct` mode, or pass
  `user=` for file operations, which travels as the `username` query parameter and is
  unaffected by header filtering.
- **`X-Access-Token` is not stripped** by the proxy, so `ENVD_ACCESS_TOKEN` works in
  both modes. envd enforces it only when an access token is configured, and always
  allows `GET /health`, `GET /files`, `POST /files`, and `POST /init`.
- **The server applies a 180s timeout** to its upstream request. Commands that produce
  no output for longer than that may time out; long-running commands that keep emitting
  output are fine.
- **A sandbox is not usable the moment it is created.** `status.endpoints` stays empty
  until it is published, and envd boots after that. `wait_for_envd` (and the CLI, which
  calls it) handles this; if you drive the SDK yourself, expect a 404
  (`KUBERNETES::POD_IP_NOT_AVAILABLE`) during that window.
- **Do not call `SandboxSync.create` without `skip_health_check=True`.** The SDK's
  health check targets the execd contract port; in E2B mode it times out while envd is
  still starting and then deletes the sandbox it just created.
- **Uploads must carry a `Content-Length`.** The server proxy does not support chunked
  multipart; passing a bytes body (as `envd_client.py` does) makes urllib set the header.

## Troubleshooting

Failures are reported as a single `error: ...` line, naming the operation that failed,
rather than as a traceback.

| Symptom | Cause |
|---------|-------|
| `extensions['sandboxGroup'] is required for flux-sandbox runtime` | `E2B_SANDBOX_GROUP` is unset. See [Filling in the values](#filling-in-the-values). |
| `create sandbox (image=..., group=...) failed`, logs mention `template-id` / `build-id` | `SANDBOX_IMAGE` is not a valid E2B template name. |
| 401 from the server | The server has `[server] api_key` set, but `SANDBOX_API_KEY` is missing or wrong. |
| `envd for sandbox ... was not ready within Ns` | The readiness wait expired. Check the sandbox phase (`kubectl -n flux-system get sandbox <id> -o jsonpath='{.status.phase}'`), or raise `--wait-timeout`. |
| `HTTP 404 ... POD_IP_NOT_AVAILABLE` when driving the SDK directly | The sandbox has not published an endpoint yet. `wait_for_envd` retries this; a raw SDK call does not. |
| 502 from the proxy | The server cannot reach the sandbox network. Check server-to-CNI connectivity. |
| `No such file or directory` for `/bin/bash` | Commands run as `/bin/bash -c <command>`; the template must provide bash. |
