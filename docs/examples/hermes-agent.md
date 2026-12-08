---
title: Hermes Agent
description: Run Hermes Agent (Nous Research) inside an OpenSandbox container.
---

# Hermes Agent Example

Run [Hermes Agent](https://github.com/NousResearch/hermes-agent), the open-source AI agent from Nous Research, inside an OpenSandbox container. The example installs a Hermes release and runs prompts non-interactively with the `hermes` CLI.

## Start OpenSandbox server [local]

Pre-pull the code-interpreter image (includes `git` and `uv`):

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

## Create and Access the Hermes Sandbox

```shell
# Install the OpenSandbox package
uv pip install opensandbox

# Run the example (requires SANDBOX_DOMAIN / SANDBOX_API_KEY / OPENAI_API_KEY)
uv run python examples/hermes-agent/main.py
```

The script clones the `v0.23.6` release of Hermes Agent and installs it with `uv sync --frozen` from the release's lockfile. `uv` downloads Python 3.14, which Hermes requires, so the install takes only a few seconds and does not change the image's Python. To use another release, change the tag in `main.py`.

It then runs a two-turn session with `hermes chat` (see below). Hermes detects the OpenAI provider from `OPENAI_API_KEY`. The model is passed with `-m`, because Hermes ignores the `HERMES_INFERENCE_MODEL` variable.

::: info
The official [installer](https://hermes-agent.nousresearch.com/docs/getting-started/installation) (`install.sh`) also installs Node.js, Chromium, FFmpeg, and other tools for the full desktop and browser experience. The example skips them, because a sandbox CLI run does not need them.
:::

## Multi-Turn Sessions: Resume a Previous Run

`hermes chat -Q -q "..."` runs one quiet turn and prints the `session_id`. `-c` continues the most recent session with a follow-up turn:

```shell
hermes chat -Q -q "Pick a random number between 1 and 1000. Reply with just the number." -m gpt-4o-mini
hermes chat -Q -c -q "Add 1 to the number you picked. Reply with just the result." -m gpt-4o-mini
```

The second reply is the first number plus one. To resume a specific session instead of the most recent one, use `--resume <session_id>`.

::: tip
Hermes also keeps long-term memory across sessions (`~/.hermes/memories/`). A fact you ask it to remember, such as "my favorite number is 42", is available to every later session, with or without `-c`. That is why the example checks resume with a number only the session knows.
:::

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | Sandbox service address |
| `SANDBOX_API_KEY` | _(optional for local)_ | API key if your server requires authentication |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Sandbox image to use |
| `OPENAI_API_KEY` | _(required)_ | Your OpenAI API key |
| `OPENAI_MODEL` | `gpt-4o-mini` | Model to use, passed to `hermes` as `-m` |

## References

- [Hermes Agent](https://github.com/NousResearch/hermes-agent) - Official Hermes Agent repository
- [CLI commands](https://hermes-agent.nousresearch.com/docs/reference/cli-commands) - `hermes chat`, sessions, and flags
- [Providers](https://hermes-agent.nousresearch.com/docs/integrations/providers) - Supported providers and how to configure them
- [Source code on GitHub](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/hermes-agent)
