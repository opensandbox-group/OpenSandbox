---
title: Goose CLI
description: Run the goose CLI agent inside an OpenSandbox container.
---

# Goose CLI Example

Run [goose](https://github.com/aaif-goose/goose), an open-source AI agent, inside an OpenSandbox container. The example installs the goose CLI and runs prompts non-interactively with `goose run`.

## Start OpenSandbox server [local]

Pre-pull the code-interpreter image:

```shell
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0

# use Docker Hub
# docker pull opensandbox/code-interpreter:v1.1.0
```

Then start the local OpenSandbox server. Logs will be visible in the terminal:

```shell
uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## Create and Access the Goose Sandbox

```shell
# Install the OpenSandbox package
uv pip install opensandbox

# Run the example (requires SANDBOX_DOMAIN / SANDBOX_API_KEY / OPENAI_API_KEY)
uv run python examples/goose-cli/main.py
```

The script first downloads the goose CLI binary from the official `stable` release into `/usr/local/bin`, then runs a two-turn session with `goose run` (see below). goose takes its configuration from environment variables, so the script sets `GOOSE_PROVIDER=openai` and passes `GOOSE_MODEL`, `OPENAI_API_KEY`, and `OPENAI_HOST` into the sandbox. Without `GOOSE_PROVIDER`, `goose run` exits with `No provider configured. Run 'goose configure' first.`

## Multi-Turn Sessions: Resume a Previous Run

Each `goose run` is a session. Name it with `-n`, then resume it by the same name with `-r` to send a follow-up turn that keeps the earlier context:

```shell
goose run -n opensandbox-demo -t "Remember this for later: my favorite sandbox number is 42."
goose run -n opensandbox-demo -r -t "What is my favorite sandbox number? Reply with just the number."
```

The second run prints `42`.

## Use Another Provider

goose supports many providers. To use one, change `GOOSE_PROVIDER` in `main.py` and pass that provider's key instead of `OPENAI_API_KEY`, for example `GOOSE_PROVIDER=anthropic` with `ANTHROPIC_API_KEY`. Set `GOOSE_MODEL` to a model of that provider.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | Sandbox service address |
| `SANDBOX_API_KEY` | _(optional for local)_ | API key if your server requires authentication |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Sandbox image to use |
| `OPENAI_API_KEY` | _(required)_ | Your OpenAI API key |
| `OPENAI_HOST` | _(optional)_ | OpenAI-compatible API host, without `/v1` (goose defaults to `https://api.openai.com`) |
| `GOOSE_MODEL` | `gpt-4o-mini` | Model to use |

## References

- [goose](https://github.com/aaif-goose/goose) - Official goose repository
- [goose installation](https://goose-docs.ai/docs/getting-started/installation) - CLI install options and release binaries
- [goose CLI commands](https://goose-docs.ai/docs/guides/goose-cli-commands) - `goose run`, sessions, and flags
- [goose providers](https://goose-docs.ai/docs/getting-started/providers) - Supported providers and their environment variables
- [Source code on GitHub](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/goose-cli)
