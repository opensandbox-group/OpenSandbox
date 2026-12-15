---
title: OpenCode
description: Run the OpenCode coding agent CLI inside an OpenSandbox container.
---

# OpenCode Example

Run [OpenCode](https://opencode.ai/) non-interactively (`opencode run`) inside an OpenSandbox container.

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
uv run python examples/opencode/main.py
```

The script installs `opencode-ai@latest` inside the sandbox, runs `opencode run` in an isolated directory, and destroys the sandbox on exit. Set `OPENCODE_MODEL` and `OPENCODE_API_KEY` to use an authenticated model instead of the demo free tier (do not send confidential code to public free-tier endpoints).

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `OPENCODE_MODEL` | `opencode/deepseek-v4-flash-free` | Model ID in `provider/model` format |
| `OPENCODE_API_KEY` | *(optional)* | Provider API key for authenticated models |

## References

- [OpenCode CLI Documentation](https://opencode.ai/docs/cli/)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/opencode)
