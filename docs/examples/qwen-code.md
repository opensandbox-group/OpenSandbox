---
title: Qwen Code
description: Run Qwen Code CLI inside an OpenSandbox container against an OpenAI-compatible endpoint.
---

# Qwen Code Example

Run [Qwen Code](https://github.com/QwenLM/qwen-code) (`@qwen-code/qwen-code`) in headless mode (`qwen -p`) inside an OpenSandbox container.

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
export API_KEY="your-dashscope-or-openai-key"
export BASE_URL="https://dashscope.aliyuncs.com/compatible-mode/v1"
export MODEL_NAME="qwen3-coder-plus"

uv run python examples/qwen-code/main.py
```

The script installs `@qwen-code/qwen-code@latest`, writes `.qwen/settings.json` inside the sandbox (passing `API_KEY` via environment variable only), runs `qwen -p`, and destroys the sandbox.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `API_KEY` | *(required)* | OpenAI-compatible provider API key |
| `BASE_URL` | `https://dashscope.aliyuncs.com/compatible-mode/v1` | OpenAI-compatible endpoint URL |
| `MODEL_NAME` | `qwen3-coder-plus` | Model identifier |

## References

- [Qwen Code Repository](https://github.com/QwenLM/qwen-code)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/qwen-code)
