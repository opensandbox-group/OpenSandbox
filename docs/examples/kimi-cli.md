---
title: Kimi CLI
description: Run Moonshot AI's Kimi Code CLI inside an OpenSandbox container.
---

# Kimi CLI Example

Run [Kimi Code CLI](https://github.com/MoonshotAI/kimi-cli) (`kimi -p`) inside an OpenSandbox container.

## 1. Start the Local Server

```shell
# Also available on Docker Hub as opensandbox/code-interpreter:v1.1.0
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Run the Example

```shell
uv pip install opensandbox
export KIMI_API_KEY="your-moonshot-api-key"
uv run python examples/kimi-cli/main.py
```

The script installs `kimi-cli`, runs a non-interactive prompt via `kimi -p`, streams output, and destroys the sandbox.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `KIMI_API_KEY` | *(required)* | Moonshot AI / Kimi API key |
| `KIMI_BASE_URL` | *(optional)* | Custom Kimi API endpoint |
| `KIMI_MODEL_NAME` | `kimi-k2.5` | Model identifier |

## References

- [Kimi Code CLI Repository](https://github.com/MoonshotAI/kimi-cli)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/kimi-cli)
