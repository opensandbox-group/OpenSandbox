---
title: Microsoft Agent Framework
description: Orchestrate sandbox jobs and LLM turns using Microsoft Agent Framework's functional workflow API and OpenSandbox.
---

# Microsoft Agent Framework Example

Combine [Microsoft Agent Framework](https://github.com/microsoft/agent-framework)'s functional workflow API with OpenSandbox to provision a sandbox, execute a Python job (with automatic fallback retry), pass results to an OpenAI or Azure OpenAI agent, and destroy the sandbox cleanly.

## 1. Start the Local Server

```shell
docker pull opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Install Dependencies & Configure Model

```shell
uv pip install agent-framework-core agent-framework-openai opensandbox "python-dotenv>=1.0,<2"
cp examples/microsoft-agent-framework/.env.example .env
```

Configure either **OpenAI** (`OPENAI_API_KEY` + `OPENAI_MODEL=gpt-6-luna`) or **Azure OpenAI** (`AZURE_OPENAI_API_KEY`, `AZURE_OPENAI_ENDPOINT`, and `AZURE_OPENAI_MODEL`) in `.env` (`OPENAI_API_KEY` takes precedence when both are set).

## 3. Run the Example

```shell
AGENT_QUESTION="Explain what OpenSandbox does." \
  uv run python examples/microsoft-agent-framework/main.py
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `opensandbox/code-interpreter:v1.1.0` | Sandbox container image |
| `AGENT_QUESTION` | `What model are you using?` | Prompt sent to the Agent Framework agent |
| `OPENAI_API_KEY` / `OPENAI_MODEL` | — | OpenAI credentials and model, for example `gpt-6-luna` |
| `AZURE_OPENAI_API_KEY` / `AZURE_OPENAI_ENDPOINT` / `AZURE_OPENAI_MODEL` | — | Azure OpenAI credentials |

## References

- [Microsoft Agent Framework Python Samples](https://github.com/microsoft/agent-framework/tree/main/python/samples)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/microsoft-agent-framework)
