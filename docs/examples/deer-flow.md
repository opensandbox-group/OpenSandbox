---
title: DeerFlow
description: Run DeerFlow deep-research agent tools inside OpenSandbox using DeerFlow's built-in OpenSandboxProvider.
---

# DeerFlow Example

[DeerFlow](https://github.com/bytedance/deer-flow) (`2.1.0+`) includes a built-in OpenSandbox backend (`deerflow.community.opensandbox:OpenSandboxProvider`) so agent `bash`, file, and search tools execute inside isolated OpenSandbox containers rather than on the DeerFlow host.

## Option A: Local OpenSandbox Server + DeerFlow Checkout

### 1. Start `opensandbox-server`

```shell
uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

### 2. Install DeerFlow with the `opensandbox` Extra

DeerFlow requires Python 3.12+:

```shell
git clone https://github.com/bytedance/deer-flow.git
cd deer-flow/backend && uv sync --all-packages --extra opensandbox
```

*(Note: Running a plain `uv sync --locked` or `make install` prunes optional extras — re-run `uv sync --all-packages --extra opensandbox` if pruned.)*

### 3. Verify the Provider or Run a Full Agent Turn

From your OpenSandbox checkout, run the model-free provider smoke test:

```shell
uv run --project ../deer-flow/backend python examples/deer-flow/main.py
```

To wire full DeerFlow agent sessions to OpenSandbox, configure the `sandbox` block in DeerFlow's `config.yaml`:

```yaml
sandbox:
  use: deerflow.community.opensandbox:OpenSandboxProvider
  image: python:3.11
  domain: localhost:8080      # falls back to OPEN_SANDBOX_DOMAIN
  # api_key: ...              # falls back to OPEN_SANDBOX_API_KEY
  protocol: http
  ready_timeout: 120
  sandbox_timeout: 14400
  bash_command_timeout: 600
  replicas: 3                 # active + warm sandboxes per gateway process
  idle_timeout: 600
```

Then execute a headless turn from the DeerFlow checkout:

```shell
deerflow --print "Run python3 -c 'print(2 ** 16)' and report the output"
```

## Option B: All-in-One Lab Container (Server + DeerFlow Web UI)

`examples/deer-flow/Dockerfile` bundles `opensandbox-server` (`:8080`) and the DeerFlow Web UI (`:2026`), driving the host Docker daemon via `/var/run/docker.sock`:

```shell
cd examples/deer-flow
docker build -t deerflow-opensandbox .
docker run -d --name deerflow-opensandbox \
  -p 2026:2026 -p 8080:8080 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  --add-host host.docker.internal:host-gateway \
  deerflow-opensandbox
```

Open `http://localhost:2026` to configure your model and run sandboxed research turns.

::: warning Local Lab Credentials Only
The lab container ships a fixed demo API key (`deerflow-lab-key`) for single-laptop workshops. Mount your own `.sandbox.toml` and secret `OPEN_SANDBOX_API_KEY` before sharing across a network.
:::

## References

- [DeerFlow Repository](https://github.com/bytedance/deer-flow)
- [DeerFlow OpenSandboxProvider README](https://github.com/bytedance/deer-flow/blob/main/backend/packages/harness/deerflow/community/opensandbox/README.md)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/deer-flow)
