---
title: MCP Sandbox Server
description: Expose OpenSandbox lifecycle, command execution, and file operations as MCP tools for Claude Code, Cursor, and MCP-compatible agents.
---

# OpenSandbox MCP Server

`opensandbox-mcp` wraps the OpenSandbox Python SDK as a Model Context Protocol (MCP) server so MCP-capable clients — such as Claude Code and Cursor — can create sandboxes, execute commands, manage text files, and expose service ports directly.

## Installation & Transport Modes

::: code-group

```bash [uv]
uv tool install opensandbox-mcp
```

```bash [pip]
pip install opensandbox-mcp
```

:::

`opensandbox-mcp` reads `OPEN_SANDBOX_DOMAIN` (default `localhost:8080`) and `OPEN_SANDBOX_API_KEY` from the environment, or accepts explicit CLI flags:

```bash
# Default stdio transport (launched directly by your MCP client)
opensandbox-mcp --domain api.opensandbox.io --api-key "$OPEN_SANDBOX_API_KEY" --protocol https

# Streamable HTTP transport (listens on 127.0.0.1:8000/mcp by default)
opensandbox-mcp --transport streamable-http --host 127.0.0.1 --port 8000
```

::: warning Network Exposure
When using `--transport streamable-http`, keep `--host 127.0.0.1` unless the container network or an authenticating reverse proxy protects the MCP endpoint.
:::

## Client Integration

::: code-group

```bash [Claude Code (stdio)]
claude mcp add opensandbox-sandbox --transport stdio -- \
  opensandbox-mcp --api-key "$OPEN_SANDBOX_API_KEY" --domain "$OPEN_SANDBOX_DOMAIN"
```

```bash [Claude Code (HTTP)]
claude mcp add opensandbox-sandbox --transport http http://localhost:8000/mcp
```

```json [Cursor (stdio)]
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

```json [Cursor (HTTP)]
{
  "mcpServers": {
    "opensandbox-sandbox": {
      "url": "http://localhost:8000/mcp"
    }
  }
}
```

:::

## Available MCP Tools

Tools operating on a sandbox require a `sandbox_id` registered via `sandbox_create`, `sandbox_connect`, or `sandbox_resume` (`sandbox_list` queries the server directly). Use the [SDKs](/sdks/) or [CLI](/cli/) to build or delete templates, work with [Client Pool](/guides/client-pool), or configure [Credential Vault](/guides/credential-vault).

### Sandbox Lifecycle

| Tool | Description |
|------|-------------|
| `sandbox_create` | Create and register a sandbox from exactly one of `image`, `template_id`, or `snapshot_id` |
| `sandbox_connect` | Attach to an existing running sandbox by ID |
| `sandbox_pause` | Pause a running sandbox, preserving its state; it leaves the MCP session until `sandbox_resume` |
| `sandbox_resume` | Resume a paused sandbox and register its `sandbox_id` in the MCP session |
| `sandbox_list` | List sandboxes on the server with optional state/metadata filters |
| `sandbox_get_info` | Inspect sandbox state, status reason, and expiration |
| `sandbox_renew` | Set sandbox expiration to `now + timeout_seconds` |
| `sandbox_healthcheck` | Run an `execd` health probe against the sandbox |
| `sandbox_get_metrics` | Read current sandbox CPU and memory utilization |
| `sandbox_get_endpoint` | Resolve the external endpoint URL and headers for a sandbox port |
| `sandbox_kill` | Terminate a sandbox |

### Snapshots and Templates

| Tool | Description |
|------|-------------|
| `snapshot_create` | Start a `full` or `rootfsOnly` snapshot of a sandbox; poll `snapshot_get` until it is `Ready` |
| `snapshot_get` | Inspect a snapshot's mode and status |
| `snapshot_list` | List snapshots with optional sandbox, name, state and paging filters |
| `snapshot_delete` | Delete a snapshot; sandboxes already restored from it are not affected |
| `template_get` | Inspect a Fast Sandbox template and its latest build status |
| `template_list` | List Fast Sandbox templates with optional metadata and paging filters |

Pass a `Ready` snapshot ID or a `Succeeded` template ID to `sandbox_create`. On Fast Sandbox, the server replies to `snapshot_create` only once the snapshot is taken, which can take longer than the default 30-second request timeout; start the MCP server with a higher `--request-timeout-seconds` (for example 120). If the call still times out, the snapshot may have been created anyway, so check `snapshot_list` before retrying. MCP does not build or delete templates: template builds are slow, operator-level jobs. It does not write Credential Vault entries or egress rules either, so secrets do not pass through the model's context and an agent cannot widen its own sandbox's network access.

When creating from a template, supply the ID of a `Succeeded` Fast Sandbox template. The template supplies its resource limits. MCP accepts empty `env` and `resource` maps for templates. To set [per-create environment variables](/guides/oci-templates#per-create-environment-variables) on a template, use a Python SDK version that supports template env overrides with runtime-init enabled. With `snapshot_id`, pass `resource` for snapshots that require explicit CPU and memory limits. Fast Sandbox rootfs-only snapshots inherit their recorded limits when `resource` is omitted or empty. Registry credentials and `entrypoint` apply to image-based creation.

### Command Execution

| Tool | Description |
|------|-------------|
| `command_run` | Execute a foreground command (or pass `background=true` to start detached) |
| `command_get_status` | Poll `running`, `exit_code`, and `error` for a background command ID |
| `command_get_logs` | Read incremental background output using the server-returned `cursor` (up to 16 MiB per page) |
| `command_interrupt` | Send an interrupt signal to a running command |

### Text Filesystem

| Tool | Description |
|------|-------------|
| `file_read` | Read a text file (supports `encoding` and byte `range_header` for large files) |
| `file_write` | Write or overwrite a text file |
| `file_replace_contents` | Perform in-place string replacement inside text files |
| `file_search` | Search files under a directory by glob pattern |
| `file_move` / `file_delete` | Rename/move or delete files |
| `file_create_directories` / `file_delete_directories` | Create or recursively delete directories |

## Typical Agent Workflow

1. Call `sandbox_create` (e.g., `python:3.12`) and keep `sandbox_id`.
2. Stage source files with `file_write`, then execute builds or tests with `command_run` (for long test suites, set `background=true` and poll `command_get_status` + `command_get_logs` until `running` is `false` and `cursor` stops advancing).
3. If running a web app inside the sandbox, call `sandbox_get_endpoint` for the listening port.
4. Call `sandbox_kill` to clean up compute resources when done.
