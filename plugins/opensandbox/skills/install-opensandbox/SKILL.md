---
name: install-opensandbox
description: Install and configure OpenSandbox for local Docker use or point clients at an existing server. Covers opensandbox-server, API keys, health checks, osb CLI config, and SDK/MCP env vars. Trigger when users ask to set up OpenSandbox, start the sandbox server, or connect clients to a domain.
---

# Install OpenSandbox

Get a reachable OpenSandbox control plane, then configure CLI / SDK / MCP clients against it. Prefer published packages over building from source unless the user is developing this repository.

## Prerequisites

- Docker Engine 20.10+ for local Docker-backed sandboxes
- Python 3.10+ and [`uv`](https://docs.astral.sh/uv/) (recommended) or pip
- For Kubernetes / Fast Sandbox deployments, follow `docs/deployment/` and `docs/architecture/fast-sandbox/` instead of this local path

## 1. Start the local server

```bash
uvx opensandbox-server init-config ~/.sandbox.toml --example docker

# Start the server. Example config leaves server.api_key unset; type YES at the
# startup prompt, or pass OPENSANDBOX_INSECURE_SERVER=YES in non-interactive shells.
# If you set server.api_key in ~/.sandbox.toml, also export OPEN_SANDBOX_API_KEY
# for client calls.
uvx opensandbox-server
```

Health check:

```bash
curl http://127.0.0.1:8080/health
# → {"status": "healthy"}
```

Default local domain for clients is `localhost:8080` with `http`.

## 2. Configure the CLI (`osb`)

```bash
pip install opensandbox-cli
# or: uv tool install opensandbox-cli

osb config init
osb config set connection.domain localhost:8080
osb config set connection.protocol http
# Required when server.api_key is configured:
# osb config set connection.api_key <your-api-key>
osb config show -o json
```

Smoke test:

```bash
osb sandbox create --image alpine --timeout 10m -o json
osb command run <sandbox-id> -o raw -- echo ok
osb sandbox kill <sandbox-id> -o json
```

## 3. Client environment for SDKs and MCP

Export when talking to a secured or remote server:

- `OPEN_SANDBOX_API_KEY` — API key expected by the server
- `OPEN_SANDBOX_DOMAIN` — host or `host:port` (for example `localhost:8080` or `api.opensandbox.io`)

Python quick check without a venv:

```bash
# export OPEN_SANDBOX_API_KEY if required
uv run --with opensandbox python -c "import asyncio; from opensandbox import Sandbox; print('ok')"
```

MCP server package:

```bash
pip install opensandbox-mcp
opensandbox-mcp --domain localhost:8080 --protocol http
```

## 4. What to read next

- Local config details: `docs/getting-started/configuration.md`
- Kubernetes install: `docs/deployment/index.md`
- SDKs: `docs/sdks/index.md`
- CLI reference: `cli/README.md`
- MCP tools: `docs/sdks/mcp.md` / `sdks/mcp/sandbox/python/README.md`

Hard stops: do not invent API keys, do not print secrets into chat, and do not claim Kubernetes is running until `kubectl` / Helm checks succeed.
