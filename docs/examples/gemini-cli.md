---
title: Gemini CLI
description: Run Google's @google/gemini-cli inside an OpenSandbox container.
---

# Gemini CLI Example

Run Google's `@google/gemini-cli` inside an isolated OpenSandbox container.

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
export GEMINI_API_KEY="your-gemini-api-key"
uv run python examples/gemini-cli/main.py
```

The script creates a sandbox, installs `@google/gemini-cli@latest`, executes `gemini "Compute 1+1=?."`, streams the output, and destroys the sandbox.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `GEMINI_API_KEY` | *(required)* | Google Gemini API key |
| `GEMINI_BASE_URL` | *(optional)* | Custom Gemini API endpoint |
| `GEMINI_MODEL` | `gemini-2.5-flash` | Model identifier |

## References

- [`@google/gemini-cli` on npm](https://www.npmjs.com/package/@google/gemini-cli)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/gemini-cli)
