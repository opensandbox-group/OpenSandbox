---
title: OpenClaw
description: Host an OpenClaw Gateway inside a network-restricted OpenSandbox container and expose its HTTP endpoint.
---

# OpenClaw Gateway Example

Launch an [OpenClaw](https://github.com/openclaw/openclaw) Gateway inside an OpenSandbox container with an outbound egress allowlist, wait for its custom HTTP health probe on port `18789`, and resolve the reachable host endpoint.

## 1. Start the Local Server

Ensure a Docker daemon with bridge networking is running, pull the OpenClaw image, and start `opensandbox-server` (if enforcing `networkPolicy`, configure `[docker] network_mode = "bridge"` and `[egress].image` in `~/.sandbox.toml`):

```shell
docker pull ghcr.io/openclaw/openclaw:latest

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Run the Example

```shell
uv pip install opensandbox requests
export OPENCLAW_GATEWAY_TOKEN="$(openssl rand -hex 32)"
uv run python examples/openclaw/main.py
```

`main.py` starts the gateway via `SandboxSync.create()`, restricts outbound egress (`defaultAction="deny"` with `pypi.org` and `github.com` allowed), polls the resolved endpoint until it answers `200 OK`, and prints the live gateway address.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `OPEN_SANDBOX_SERVER` | `http://localhost:8080` | OpenSandbox server URL |
| `OPEN_SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `OPENCLAW_IMAGE` | `ghcr.io/openclaw/openclaw:latest` | OpenClaw container image |
| `OPENCLAW_PORT` | `18789` | Internal gateway port resolved via `sandbox.get_endpoint()` |
| `OPENCLAW_TIMEOUT` | `3600` | Sandbox TTL in seconds |
| `OPENCLAW_GATEWAY_TOKEN` | `OPENCLAW_TOKEN` or `dummy-token-for-sandbox` | Gateway token injected into the sandbox |

## References

- [OpenClaw Repository](https://github.com/openclaw/openclaw)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/openclaw)
