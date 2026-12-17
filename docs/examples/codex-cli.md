---
title: Codex CLI
description: Run OpenAI's @openai/codex CLI in non-interactive single-turn and multi-turn modes inside OpenSandbox.
---

# Codex CLI Example

Run OpenAI's official `@openai/codex` CLI (`codex exec`) inside an OpenSandbox container, including JSONL session capture and multi-turn resumption.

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
export OPENAI_API_KEY="your-openai-api-key"
uv run python examples/codex-cli/main.py
```

The script installs `@openai/codex@latest` inside the sandbox, maps `OPENAI_API_KEY` to `CODEX_API_KEY` (and forwards `OPENAI_MODEL` / `OPENAI_BASE_URL` via `-m` and `-c openai_base_url=...`), runs `codex exec`, and destroys the sandbox on exit.

## Multi-Turn Session Resume & Sandbox Flags

Pass `--json` to `codex exec` to emit a JSONL event stream whose opening `thread.started` event contains `thread_id` for deterministic multi-turn resumption:

```shell
# Turn 1: capture thread_id from {"type": "thread.started", "thread_id": "..."}
codex exec --json "Remember this for later: my favorite sandbox number is 42." --skip-git-repo-check

# Turn 2: resume the session by thread_id (or use `--last` for single-session workspaces)
codex exec resume "<thread_id>" "What is my favorite sandbox number?" --skip-git-repo-check
```

Useful unattended flags inside an OpenSandbox container:

- `--sandbox workspace-write` (or `read-only`) + `-a never` (`--ask-for-approval never`) for non-interactive tool runs (prefer `--sandbox workspace-write` over deprecated `--full-auto`).
- `-o <path>` (`--output-last-message`) and `--output-schema <file>` to capture and validate structured final output.
- Pair `--dangerously-bypass-approvals-and-sandbox` only with hardened VM isolation such as Kata or Firecracker ([Secure Container](/guides/secure-container)).

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `SANDBOX_DOMAIN` | `localhost:8080` | OpenSandbox server address |
| `SANDBOX_API_KEY` | *(optional)* | Server API key when authentication is enabled |
| `SANDBOX_IMAGE` | `sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/code-interpreter:v1.1.0` | Base sandbox image |
| `OPENAI_API_KEY` | *(required)* | OpenAI API key (forwarded as `CODEX_API_KEY`) |
| `OPENAI_BASE_URL` | `https://api.openai.com/v1` | OpenAI-compatible API endpoint |
| `OPENAI_MODEL` | `gpt-4o-mini` | Model identifier |

## References

- [`@openai/codex` on npm](https://www.npmjs.com/package/@openai/codex)
- [Codex Non-Interactive Mode](https://developers.openai.com/codex/noninteractive)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/codex-cli)
