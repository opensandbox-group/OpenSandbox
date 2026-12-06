---
name: opensandbox-mcp
description: Install and operate the OpenSandbox MCP server (opensandbox-mcp) for sandbox create/connect/kill, command execution, and text file tools in MCP clients. Trigger when users mention MCP, Claude Code mcp add, Cursor mcpServers, or want agents to drive sandboxes over MCP.
---

# OpenSandbox MCP usage

`opensandbox-mcp` exposes a focused tool set from the Python SDK: sandbox lifecycle, commands (including background status/logs), and text file operations. It is not the full SDK (no Client Pool, snapshots/templates management, Credential Vault, or full diagnostics). Use the CLI/SDK skills for those.

## Install and run

Requires [uv](https://docs.astral.sh/uv/) on the host so the plugin can launch the server without a separate `pip install`.

```bash
# Preferred (no global install): same pattern as the bundled .mcp.json
uvx --from opensandbox-mcp opensandbox-mcp --domain localhost:8080 --protocol http

# Or from this repo: cd sdks/mcp/sandbox/python && uv sync && uv run opensandbox-mcp
# Or: pip install opensandbox-mcp && opensandbox-mcp ...
```

Required configuration (env or flags):

- `OPEN_SANDBOX_API_KEY` / `--api-key`
- `OPEN_SANDBOX_DOMAIN` / `--domain` (example local: `localhost:8080`)
- `--protocol http|https` when needed
- Default transport is `stdio`; use `--transport streamable-http` for HTTP

This plugin ships [`.mcp.json`](../../.mcp.json) that runs `uvx --from opensandbox-mcp opensandbox-mcp` and forwards `OPEN_SANDBOX_API_KEY` / `OPEN_SANDBOX_DOMAIN`.

### Claude Code

```bash
claude mcp add opensandbox-sandbox --transport stdio -- \
  uvx --from opensandbox-mcp opensandbox-mcp --api-key "$OPEN_SANDBOX_API_KEY" --domain "$OPEN_SANDBOX_DOMAIN"
```

### Generic stdio config

```json
{
  "mcpServers": {
    "opensandbox": {
      "command": "uvx",
      "args": ["--from", "opensandbox-mcp", "opensandbox-mcp", "--domain", "localhost:8080", "--protocol", "http"]
    }
  }
}
```

## Minimal tool workflow

1. `sandbox_create` → keep `sandbox_id` (or `sandbox_connect` for an existing id).
2. `file_write` assets / scripts (text only; use `encoding` / `range_header` for large files).
3. `command_run` to execute, install dependencies, or start a service.
4. `sandbox_get_endpoint` when a port should be reachable externally.
5. `sandbox_kill` when finished.

### Background commands

1. `command_run` with `background=true` → keep execution `id`.
2. Poll `command_get_status` until `running` is false; check `exit_code` / `error`.
3. Read `command_get_logs` with the opaque `cursor` from the previous call; empty content is not completion.
4. After completion, keep reading logs until content is empty and the cursor stops advancing (16 MiB max per read).
5. `command_interrupt` to stop early.

## Tool map (quick)

Sandbox: `sandbox_create`, `sandbox_connect`, `sandbox_kill`, `sandbox_get_info`, `sandbox_list`, `sandbox_renew`, `sandbox_healthcheck`, `sandbox_get_metrics`, `sandbox_get_endpoint`

Commands: `command_run`, `command_get_status`, `command_get_logs`, `command_interrupt`

Files: `file_read`, `file_write`, `file_delete`, `file_search`, `file_create_directories`, `file_delete_directories`, `file_move`, `file_replace_contents`

## Semantics to remember

- `sandbox_renew`'s `timeout_seconds` sets expiration to **now + timeout** (replaces remaining lifetime; it does not add).
- Tools that touch a sandbox need an id registered via `sandbox_create` / `sandbox_connect`; `sandbox_list` is server-side and does not require a local registration.
- Keep loopback HTTP transport unless the network path is protected.

Docs: `docs/sdks/mcp.md`, `sdks/mcp/sandbox/python/README.md`.
