# OpenSandbox MCP Sandbox Server

## 1. Overview

OpenSandbox MCP Server exposes the OpenSandbox Python SDK as MCP tools for Claude Code, Cursor, and other MCP-capable clients. It provides focused sandbox lifecycle management, command execution, and text file operations.

<!-- mcp-name: io.github.opensandbox-group/opensandbox-mcp -->

## 2. Installation & Startup

### Source

```bash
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
- `use-server-proxy`: when present, forces the SDK client to use server proxy mode.

### Streamable HTTP

```bash
opensandbox-mcp \
  --transport streamable-http \
  --host 0.0.0.0 \
  --port 8000
```

The HTTP transport defaults to `127.0.0.1:8000`. Set `--host 0.0.0.0` when the MCP server must be reached from another container, and use `--port` to select a different listening port. Keep the default loopback host unless the container network or an upstream gateway protects the exposed endpoint.

## 3. Integrations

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

## 4. Tools

Notes:

- All tools operate on a `sandbox_id` returned by `sandbox_create`, `sandbox_connect`, or `sandbox_resume`.
- `file_read`/`file_write` are text-only; use `encoding` and `range_header` for large files.

### Sandbox

- `sandbox_create`: create and register a sandbox from exactly one of `image`, `template_id`, or `snapshot_id`
- `sandbox_connect`: attach to an existing sandbox and register it locally
- `sandbox_pause`: pause a running sandbox by ID and forget its local handle
- `sandbox_resume`: resume a paused sandbox by ID and register it locally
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
- `command_session_create`: create a persistent bash session
- `command_session_run`: run a command in a session, starting from the working directory and exported variables the previous run left
- `command_session_delete`: delete a session

### Filesystem

- `file_read`: read a text file
- `file_write`: write a text file
- `file_delete`: delete files
- `file_search`: search for files by glob
- `file_create_directories`: create directories
- `file_delete_directories`: delete directories
- `file_move`: move/rename files or directories
- `file_replace_contents`: replace file content

## 5. Minimal Workflow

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

The `cursor` is a server-side position: pass back the returned value instead of computing it from the content length. Empty `content` does not mean the command finished.

### Bash Sessions

`command_run` starts from a fresh shell on every call, so a `cd` or `export` in one call is gone in the next. When later commands depend on earlier ones:

1. `command_session_create` -> keep the `session_id`.
2. `command_session_run` for each command; the working directory and exported variables carry over between runs.
3. `command_session_delete` when finished.

A session is held in memory by execd inside the sandbox. It ends with the sandbox, and whether it survives `sandbox_pause` and `sandbox_resume` depends on the runtime, so create a new session if the old one is not found after a resume.

## 6. Usage Examples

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
