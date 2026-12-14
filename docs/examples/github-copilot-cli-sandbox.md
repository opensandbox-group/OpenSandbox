---
title: GitHub Copilot CLI
description: Run the official GitHub Copilot CLI non-interactively inside an OpenSandbox container.
---

# GitHub Copilot CLI Example

Run the official GitHub Copilot CLI non-interactively (`copilot -sp`) inside a local OpenSandbox container.

## 1. Start the Local Server

```shell
docker pull opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Configure Token & Run

Create a fine-grained GitHub personal access token with the **Copilot Requests** permission and export `GH_TOKEN` (never commit tokens to Git):

```shell
uv pip install opensandbox
export GH_TOKEN="github_pat_replace_me"
uv run python examples/github-copilot-cli-sandbox/main.py
```

The script boots a sandbox, installs the official GitHub Copilot CLI release, executes `copilot -sp` in an isolated workspace directory, and destroys the sandbox afterward.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `GH_TOKEN` / `GITHUB_TOKEN` | *(required)* | Fine-grained PAT with **Copilot Requests** permission |
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `opensandbox/code-interpreter:v1.1.0` | Sandbox container image |
| `COPILOT_PROMPT` | Arithmetic demo prompt | Prompt passed to `copilot -sp` |
| `COPILOT_VERSION` | Latest stable | Optional specific Copilot CLI release version |

## References

- [GitHub Copilot CLI](https://github.com/github/copilot-cli)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/github-copilot-cli-sandbox)
