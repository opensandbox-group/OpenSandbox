---
title: Claude Code
description: Run Anthropic's Claude Code CLI (@anthropic-ai/claude-code) in headless and multi-turn modes inside an OpenSandbox container.
---

# Claude Code Example

Run Anthropic's official `@anthropic-ai/claude-code` CLI inside an OpenSandbox container, covering both single-turn print mode (`-p`) and deterministic multi-turn session resumption (`--resume`).

## 1. Start the Local Server

```shell
# Pre-pull the base image (includes Node.js; also available as opensandbox/code-interpreter:v1.1.0 on Docker Hub)
docker pull sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Run the Example

```shell
uv pip install opensandbox
export ANTHROPIC_AUTH_TOKEN="your-anthropic-token"
uv run python examples/claude-code/main.py
```

The script boots a sandbox, installs `@anthropic-ai/claude-code@latest`, executes a prompt, and destroys the sandbox on exit.

![Claude Code screenshot](../public/images/claude-code-screenshot.jpg)

## Headless Multi-Turn Pattern

For non-interactive agent pipelines, use `-p` (print mode) with `--output-format json` so Claude Code exits after each turn and returns `session_id`, usage, and reply metadata:

```shell
# Turn 1: capture `session_id` from JSON output
claude -p "Remember this for later: my favorite sandbox number is 42." --output-format json

# Turn 2: resume that exact conversation (add --fork-session to branch without mutating the original)
claude -p "What is my favorite sandbox number? Reply with just the number." \
  --resume <session_id> --output-format json
```

*(For token-by-token streaming in headless mode, pass `--output-format stream-json --verbose --include-partial-messages`.)*

### Handling tool permissions in unattended runs

Non-interactive `-p` runs have no TTY to answer permission prompts:

- **`--dangerously-skip-permissions`** (`--permission-mode bypassPermissions`): Allows file edits and shell commands without prompting — appropriate when the ephemeral OpenSandbox container/VM itself serves as the security boundary.
- **`--permission-mode dontAsk`**: Fail-closed; runs only tools pre-approved by your configured permission rules.

::: warning Interactive REPL Requires a PTY
Running `claude "..."` without `-p` launches the full terminal UI, which hangs over a plain command pipe if a prompt appears. Use `-p` for scripted automation, or attach via [`osb terminal`](/cli/) / `execd` `/pty` WebSocket sessions for interactive use.
:::

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `ANTHROPIC_AUTH_TOKEN` | *(required)* | Anthropic authentication token |
| `ANTHROPIC_BASE_URL` | *(optional)* | Custom Anthropic API endpoint |
| `ANTHROPIC_MODEL` | `claude_sonnet4` | Model identifier |

## References

- [`@anthropic-ai/claude-code` on npm](https://www.npmjs.com/package/@anthropic-ai/claude-code)
- [Claude Code Headless Mode Documentation](https://code.claude.com/docs/en/headless)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/claude-code)
