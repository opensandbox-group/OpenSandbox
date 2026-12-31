---
title: Google ADK
description: Integrate Google Agent Development Kit (ADK) with OpenSandbox using ADK's native OpenSandboxEnvironment toolset.
---

# Google ADK Example

Run a [Google Agent Development Kit (ADK)](https://google.github.io/adk-docs/) agent (`google-adk >= 2.13.0`, Python 3.11+) backed by ADK's native `OpenSandboxEnvironment` and `EnvironmentToolset` (`Execute`, `WriteFile`, `ReadFile`, and `EditFile`).

::: warning Experimental Integration
Google ADK currently marks `OpenSandboxEnvironment` and `EnvironmentToolset` as experimental APIs.
:::

## 1. Start the Local Server

```shell
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Run the Example

```shell
uv pip install "google-adk[opensandbox,extensions]>=2.13.0" "mcp>=2.2,<3"

export OPENAI_API_KEY="your-api-key"
export SANDBOX_DOMAIN="localhost:8080"
uv run python examples/google-adk/main.py
```

## Native ADK Wiring

```python
from google.adk.integrations.opensandbox import OpenSandboxEnvironment
from google.adk.tools.environment import EnvironmentToolset
from opensandbox.config import ConnectionConfig

toolset = EnvironmentToolset(
    environment=OpenSandboxEnvironment(
        image="sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0",
        timeout=300,
        connection_config=ConnectionConfig(domain="localhost:8080"),
    )
)
# Pass `tools=[toolset]` to your ADK Agent, and `await toolset.close()` in `finally:` to destroy the sandbox.
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Sandbox container image |
| `GOOGLE_ADK_MODEL` | `openai/deepseek-flash` | LiteLLM model identifier |
| `OPENAI_API_KEY` | *(required)* | API key for the configured model endpoint |
| `OPENAI_BASE_URL` | `https://api.deepseek.com/v1` | OpenAI-compatible tool-calling endpoint |

## References

- [Google ADK Documentation](https://google.github.io/adk-docs/)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/google-adk)
