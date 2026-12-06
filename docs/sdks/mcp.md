---
title: MCP Sandbox Server
description: OpenSandbox MCP Server exposes sandbox operations as MCP tools for Claude Code, Cursor, and other MCP-capable clients.
---

# OpenSandbox MCP Sandbox Server

## Overview

OpenSandbox MCP Server exposes the OpenSandbox Python SDK as MCP tools for Claude Code, Cursor, and other MCP-capable clients. It provides focused sandbox lifecycle management, command execution, and text file operations.

## Installation & Startup

### Source

```bash
cd sdks/mcp/sandbox/python
uv sync
uv run opensandbox-mcp
```

### Package

```bash
pip install opensandbox-mcp
opensandbox-mcp
```

### Configuration

Environment variables:

- `OPEN_SANDBOX_API_KEY`
- `OPEN_SANDBOX_DOMAIN`

CLI overrides:

```bash
opensandbox-mcp --api-key ... --domain ... --protocol https
```

Config fields:

- `api_key`: OpenSandbox API key for authentication.
- `domain`: OpenSandbox API domain, for example `api.opensandbox.io`.
- `protocol`: `http` or `https` for API requests.
- `request_timeout_seconds`: HTTP request timeout in seconds.
- `transport`: `stdio` by default, or `streamable-http`.

### Streamable HTTP

```bash
opensandbox-mcp \
  --transport streamable-http \
  --host 0.0.0.0 \
  --port 8000
```

The HTTP transport defaults to `127.0.0.1:8000`. Set `--host 0.0.0.0` when the MCP server must be reached from another container, and use `--port` to select a different listening port. Keep the default loopback host unless the container network or an upstream gateway protects the exposed endpoint.

## Integrations

### Claude Code stdio

```bash
claude mcp add opensandbox-sandbox --transport stdio -- \
  opensandbox-mcp --api-key "$OPEN_SANDBOX_API_KEY" --domain "$OPEN_SANDBOX_DOMAIN"
```

### Claude Code http

```bash
claude mcp add opensandbox-sandbox --transport http http://localhost:8000/mcp
```

### Cursor stdio

```json
{
  "mcpServers": {
    "opensandbox-sandbox": {
      "command": "opensandbox-mcp",
      "args": [
        "--api-key",
        "${OPEN_SANDBOX_API_KEY}",
        "--domain",
        "${OPEN_SANDBOX_DOMAIN}"
      ]
    }
  }
}
```

### Cursor http

```json
{
  "mcpServers": {
    "opensandbox-sandbox": {
      "url": "http://localhost:8000/mcp"
    }
  }
}
```

## Tools

::: info
- Tools that interact with a sandbox use an ID registered by `sandbox_create`, `sandbox_connect`, or `sandbox_resume`. `sandbox_list` lists server-side sandboxes without an existing local sandbox registration.
- `file_read`/`file_write` are text-only; use `encoding` and `range_header` for large files.
:::

The MCP server exposes the tool set below, not the complete Python SDK. It does not currently register tools for Client Pool, pool tracing, snapshots, templates, Credential Vault, or stable remote diagnostic logs/events. Use the [SDK guides](/sdks/) or [CLI](/cli/) for those workflows where supported.

### Sandbox

- `sandbox_create`: create a new sandbox and register it locally
- `sandbox_connect`: attach to an existing sandbox and register it locally
- `sandbox_pause`: request a sandbox pause while preserving state and evict any cached local connection (`{"status": "pause_accepted"}` by default, or pass `wait=True` to poll until `{"status": "paused"}` before calling `sandbox_resume`)
- `sandbox_resume`: resume a paused sandbox and register a fresh client locally
- `sandbox_kill`: terminate a sandbox by ID
- `sandbox_get_info`: fetch sandbox info by ID
- `sandbox_list`: list sandboxes with optional `filter` object
- `sandbox_renew`: set sandbox expiration to now + `timeout_seconds` (replaces, does not add to, the current expiration)
- `sandbox_healthcheck`: check if sandbox is healthy
- `sandbox_get_metrics`: get resource metrics
- `sandbox_get_endpoint`: get network endpoint for a port

### Command Execution

- `command_run`: run a command inside a sandbox
- `command_get_status`: get a command's running state, exit code, and error
- `command_get_logs`: read combined stdout/stderr of a background command, with an optional `cursor` for incremental reads
- `command_interrupt`: interrupt a running command

### Filesystem

- `file_read`: read a text file
- `file_write`: write a text file
- `file_delete`: delete files
- `file_list_directory`: list directory entries with metadata (optional bounded `depth`)
- `file_get_info`: fetch metadata for one or more file/directory paths
- `file_search`: search for files by glob
- `file_create_directories`: create directories
- `file_delete_directories`: delete directories
- `file_move`: move/rename files or directories
- `file_replace_contents`: replace file content

## Minimal Workflow

1. `sandbox_create` -> keep the `sandbox_id`.
2. `file_write` code or assets into the sandbox.
3. `command_run` to execute, install dependencies, or start a service.
4. `sandbox_get_endpoint` if you expose a port.
5. `sandbox_kill` when finished.

### Background Commands

1. `command_run` with `background=true` -> keep the execution `id`.
2. `command_get_status` until `running` is `false`; check `exit_code` and `error`.
3. Between status checks, `command_get_logs` with the `cursor` from the previous call to read only new output.
4. After `running` is `false`, keep calling `command_get_logs` with the last cursor until `content` is empty and the cursor stops advancing; each read returns at most 16 MiB, so a long log needs several reads.
5. `command_interrupt` to stop a command early.

::: tip
The `cursor` is a server-side position: pass back the returned value instead of computing it from the content length. Empty `content` does not mean the command finished. Completed command records are retained for at least 24 hours, so a "not found" error for an old execution does not mean the command failed.
:::

## Usage Examples

Here are some examples of what you can ask an LLM to do:

- "Create a Python sandbox and run a quick health command."
- "Write a Python script into the sandbox and run it."
- "Download a GitHub repo, install dependencies, and run its tests."
- "Run the test suite in the background, report progress, and tell me whether it passed."
- "Generate a CSV file with fake sales data and run a simple summary script."
- "Start a tiny web server on port 8000 and return the public URL."
- "Build a minimal REST API (hello + health) and expose it on port 8000."
- "Create a tar.gz of /app and report the file size."
- "Build a simple Snake game and return the web endpoint where it can be accessed."
