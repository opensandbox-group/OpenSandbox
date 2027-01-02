# OpenSandbox CLI

`osb` is the command-line interface for OpenSandbox. It is built for the common day-to-day flows:

- create and manage sandboxes
- build golden-image templates and create sandboxes from templates or snapshots
- run commands inside a sandbox
- read and modify sandbox files
- inspect runtime egress policy
- manage sandbox-local Credential Vault state
- collect low-level diagnostics
- install OpenSandbox-specific skills for coding agents

It uses the OpenSandbox Python SDK under the hood and is intended to be the shortest path from a terminal to a working sandbox workflow.

For Fast Sandbox, `osb sandbox resume <sandbox-id> --timeout 1h` sets a new lifetime. Use `--resume-timeout` separately to limit the readiness wait.

## Install

Choose one:

```bash
pip install opensandbox-cli
```

```bash
uv tool install opensandbox-cli
```

```bash
pipx install opensandbox-cli
```

Confirm the install:

```bash
osb --help
osb --version
```

## Before You Start

Make sure an OpenSandbox server is reachable. If you are running locally, start the server first and then point the CLI at it.

```bash
opensandbox-server
```

## Quick Start

### 1. Initialize config

```bash
osb config init
osb config set connection.domain localhost:8080
osb config set connection.protocol http
osb config set connection.api_key <your-api-key>
osb config show -o json
```

If you want a non-default config file, choose it at the root command level for the whole invocation:

```bash
osb --config /tmp/dev.toml config init
osb --config /tmp/dev.toml config set connection.domain localhost:8080
osb --config /tmp/dev.toml config show -o json
```

### 2. Create a sandbox

```bash
osb sandbox create --image python:3.12 --timeout 30m -o json
```

If you set defaults first, later create commands can be shorter:

```bash
osb config set defaults.image python:3.12
osb config set defaults.timeout 30m
osb sandbox create -o json
```

### 3. Verify it is usable

```bash
osb sandbox get <sandbox-id> -o json
osb sandbox health <sandbox-id> -o json
```

The health command exits with status 0 when the sandbox is healthy and status 1 when it is unhealthy. JSON and YAML output include the `healthy` boolean, so scripts can inspect the result while also relying on the process status.

### 4. Run a command inside the sandbox

Use `--` before the sandbox command payload.

```bash
osb command run <sandbox-id> -o raw -- python -c "print(1 + 1)"
```

### 5. Read or write a file

```bash
osb file write <sandbox-id> /workspace/hello.txt -c "hello" -o json
osb file cat <sandbox-id> /workspace/hello.txt -o raw
```

### 6. Clean up

```bash
osb sandbox kill <sandbox-id> -o json
```

## Common Tasks

### Create sandboxes

Basic:

```bash
osb sandbox create --image python:3.12
```

Set `--timeout` or `defaults.timeout` to at least 60 seconds (for example, `1m`) for automatic expiration. Use `none` for manual cleanup where supported.

Private image:

```bash
osb sandbox create \
  --image my-registry.example.com/team/app:latest \
  --image-auth-username alice \
  --image-auth-password <token>
```

Manual cleanup mode:

```bash
osb sandbox create --image python:3.12 --timeout none
```

Explicit entrypoint argv:

```bash
osb sandbox create \
  --image python:3.12 \
  --entrypoint python \
  --entrypoint -m \
  --entrypoint http.server
```

For Kubernetes, set scheduling requests with `--resource-request` and limits with `--resource`. Repeat each flag per resource. Docker ignores scheduling requests.

```bash
osb sandbox create --image python:3.12 \
  --resource-request cpu=250m --resource-request memory=512Mi \
  --resource cpu=1 --resource memory=2Gi -o json
```

Create with network policy and volumes:

```bash
osb sandbox create \
  --image python:3.12 \
  --network-policy-file network-policy.json \
  --volumes-file volumes.json
```

Create with Credential Vault proxy enabled:

```bash
osb sandbox create --image python:3.12 --network-policy-file network-policy.json --credential-proxy -o json
```

Create with secured endpoint access (gateway mode; supported for on-demand Kubernetes and Fast Sandbox; not supported for Docker or `extensions.poolRef`):

```bash
osb sandbox create --image python:3.12 --secure-access -o json
```

Create from a template (golden image):

```bash
osb sandbox create --template <template-id> --timeout 30m -o json
```

Template mode fixes the workload shape on the server: `--image`, `--resource`, `--resource-request`, `--entrypoint`, and `--credential-proxy` cannot be combined with `--template`. Only `--timeout` (required), `--env`, `--metadata`, `--extension`, `--network-policy-file`, `--secure-access`, and `--volumes-file` (experimental `Volume.pvc` on volume-enabled Firecracker pools) may accompany it. `--env KEY=VALUE` sets runtime environment overrides for new commands and sessions; it does not restart the template entrypoint. Only templates in the `Succeeded` phase can be used. See [Manage templates](#manage-templates).

Create from a snapshot:

```bash
osb sandbox create --snapshot-id <snapshot-id> --timeout 30m -o json
```

To inherit the snapshot's resource limits on a backend that supports it:

```bash
osb sandbox create --snapshot-id <snapshot-id> --inherit-snapshot-resources -o json
```

`--image`, `--template`, and `--snapshot-id` are mutually exclusive. To use `defaults.image`, omit all three options. The CLI rejects empty or whitespace-only template and snapshot IDs.

Create from a request file (`-f`, like `kubectl apply -f`):

```bash
osb sandbox create -f sandbox-request.json -o json
```

`sandbox-request.json` uses the public `CreateSandboxRequest` JSON format (camelCase keys):

```json
{
  "image": "python:3.12",
  "timeout": 1800,
  "resourceLimits": { "cpu": "1", "memory": "2Gi" },
  "entrypoint": ["python", "-m", "http.server"],
  "networkPolicy": {
    "defaultAction": "deny",
    "egress": [{ "action": "allow", "target": "pypi.org" }]
  }
}
```

- Exactly one of `image` (string or `{ "uri": ..., "auth": { "username": ..., "password": ... } }`), `templateId`, or `snapshotId` is required (unless `extensions.poolRef` selects a pool).
- Set `timeout` to an integer of at least 60 seconds or `null` for manual cleanup. If omitted, the CLI uses `defaults.timeout` when configured.
- Supported fields: `image`, `templateId`, `snapshotId`, `platform`, `timeout`, `resourceLimits`, `resourceRequests`, `env`, `metadata`, `extensions`, `entrypoint`, `networkPolicy`, `credentialProxy`, `secureAccess`, `volumes`, `lifecycle`.
- `-f` cannot be combined with request-building flags; `--skip-health-check`, `--ready-timeout`, and `-o` still apply. In template mode the file may only set `timeout`, `env`, `metadata`, `extensions`, `networkPolicy`, and `lifecycle.idlePolicy` alongside `templateId` (a finite `timeout` is required). Non-empty `env` requires `extensions["bootstrap.execd.runtime-init"] = "enable"` and has the same runtime override semantics as `--env`; an empty object is accepted without the extension.

### Manage templates

Templates are golden-image builds; the build runs asynchronously, so poll `template get` until the status phase is `Succeeded`. Template management requires a Kubernetes-backed runtime.

```bash
osb template create --image python:3.12 --publish s3://bucket/publish --format native -o json
osb template create --image python:3.12 --publish oci://registry.example.com/sandbox/templates --format overlaybd -o json
osb template get <template-id> -o json
osb template list -o json
osb template delete <template-id> -o json
```

`template create` also accepts `--resource cpu=1 memory=512Mi disk=2Gi`, `--entrypoint` (repeat per argv item), `--env KEY=VALUE`, `--metadata KEY=VALUE`, `--format native|overlaybd`, `--readiness-probe`, and `--warmup-seconds`. Or pass a request file in the public `CreateTemplateRequest` JSON format:

```bash
osb template create -f template-request.json -o json
```

```json
{
  "image": "python:3.12",
  "publish": "s3://bucket/publish",
  "format": "native",
  "resourceLimits": { "cpu": "1", "memory": "512Mi" },
  "readiness": { "probe": "tcp://127.0.0.1:44772", "warmupSeconds": 60 }
}
```

OCI targets must name a repository without a tag or digest. Use `overlaybd` (the default) for OCI and explicitly select `native` for S3. The builder returns an immutable OCI reference in `status.manifestRef`; `sandbox create --template` uses that reference automatically. See [OCI template setup](../docs/guides/oci-templates.md) for Registry Secrets and runtime prerequisites.

### Manage snapshots

Snapshots capture a sandbox's state and can back new sandboxes. `--mode` defaults to `full`; `--mode rootfsOnly` keeps only the writable filesystem (fast-sandbox only), so restoring it cold-boots and re-runs the entrypoint.

```bash
osb snapshot create <sandbox-id> --name golden -o json
osb snapshot create <sandbox-id> --mode rootfsOnly -o json
osb snapshot get <snapshot-id> -o json
osb snapshot list --sandbox-id <sandbox-id> -o json
osb snapshot delete <snapshot-id> -o json
```

### List and inspect sandboxes

```bash
osb sandbox list
osb sandbox list -o json
osb sandbox list --state running --state paused
osb sandbox get <sandbox-id> -o json
osb sandbox metrics <sandbox-id>
osb sandbox metrics <sandbox-id> -o raw
osb sandbox metrics <sandbox-id> --watch -o raw
```

With `-o raw`, a snapshot and each `--watch` sample print the same one-line CPU/memory summary. Use `-o json` for every metrics field.

### Pause a sandbox

Pause is asynchronous. `Pause request accepted` confirms that the server accepted the request, not that the sandbox has reached the `Paused` state. Poll the sandbox until the transition finishes:

```bash
osb sandbox pause <sandbox-id>
osb sandbox get <sandbox-id> -o json
```

### Expose a service

```bash
osb sandbox endpoint <sandbox-id> --port 8080 -o json
```

### Run commands

Foreground streaming:

```bash
osb command run <sandbox-id> -o raw -- sh -lc 'echo ready'
```

Foreground `command run` and `command session run` exit with the remote command's exit code. They exit 1 when there is no usable code, for example when the command could not start, was stopped by `--timeout`, or its output stream ended early. A command killed by a signal exits 1, or 128 plus the signal number (137 for `SIGKILL`) when a shell in the sandbox reports it, as `command session run` usually does. In scripts, treat any non-zero code as a failure instead of checking for exactly 1, which earlier releases returned for every failure.

Tracked background execution:

```bash
osb command run <sandbox-id> --background -o json -- sh -c "sleep 10; echo done"
osb command status <sandbox-id> <execution-id> -o json
osb command logs <sandbox-id> <execution-id> -o json
osb command wait <sandbox-id> <execution-id> --timeout 5m -o raw
```

Background start errors or a stream ending before startup confirmation make the CLI exit non-zero without success metadata. After a successful start, use `command status` and `command logs` for one-time checks, or `command wait` to follow the combined output and return the remote exit code. Pass the last saved byte offset with `--cursor` to resume reading. A local wait timeout (exit 124) or Ctrl+C (exit 130) leaves the remote command alone.

By default each payload word after `--` is quoted as a single shell token and the tokens are joined into one shell command line that the sandbox's shell runs. Shell syntax such as pipelines or redirection must therefore ride inside an explicit word (`-- sh -c 'echo hi > /tmp/x'`); an unquoted `$VAR` is expanded by your own terminal before the CLI sees it, while a quoted one reaches the sandbox shell literally. Add `--argv` to pass the arguments to the executable as a literal argv list (no shell) when values such as `$HOME`, quotes, embedded spaces, or empty strings must reach the process unchanged. `--argv` needs a sandbox image whose execd accepts argv requests:

```bash
osb command run <sandbox-id> -o raw --argv -- python3 -c "import sys; print(sys.argv[1:])" "a b" '$HOME' "x'y" ""
```

Persistent shell session:

```bash
osb command session create <sandbox-id> --workdir /workspace -o json
osb command session run <sandbox-id> <session-id> -o raw -- pwd
osb command session run <sandbox-id> <session-id> -o raw -- export FOO=bar
osb command session run <sandbox-id> <session-id> -o raw -- sh -c 'echo $FOO'
osb command session delete <sandbox-id> <session-id> -o json
```

### Open an interactive terminal

`osb terminal` attaches your current terminal to a real PTY inside the sandbox (colors, `stty`, and resize all behave like a local shell). Exit the remote shell (or press Ctrl-D) to leave; the remote exit code becomes the command's exit code.

To disconnect locally even if the sandbox freezes, press Enter then type `~.` (or type `~.` immediately after connecting). The CLI exits with status 0 and prints the retained PTY session ID. At the start of a line, type `~~` to send a literal `~`.

If the sandbox stops responding, the CLI restores your local terminal and reports the retained PTY session ID.

The CLI queues up to 1,024 input chunks while writes are stalled. A chunk can be a single keystroke or part of a paste. If another chunk arrives while the queue is full, the CLI disconnects with `Terminal input buffer full.`, exits with status 1, and prints the retained session ID and cleanup instructions. Unsent input is lost.

```bash
osb terminal <sandbox-id>
osb terminal <sandbox-id> -w /workspace
```

Requires an interactive TTY, and is supported on Unix, macOS, and Linux. If the connection drops while the shell is still running, the session is kept server-side and its id is printed so it can be inspected or removed via the execd API; a clean exit tears the session down.

### Work with files

To read lines 101 through 120 of a log, use `osb file cat <sandbox-id> /workspace/app.log --offset 101 --limit 20 -o raw`. The sandbox selects the lines before sending them. Omit `--offset` to start at line 1 or `--limit` to read to the end.

```bash
osb file upload <sandbox-id> ./local.txt /workspace/local.txt -o json
osb file download <sandbox-id> /workspace/result.json ./result.json -o json
osb file search <sandbox-id> /workspace --pattern "*.py" -o json
osb file info <sandbox-id> /workspace/main.py -o json
osb file replace <sandbox-id> /workspace/app.py --old old --new new -o json
osb file chmod <sandbox-id> /workspace/script.sh --mode 755 -o json
```

Downloads replace regular files only on success; a failed or interrupted download preserves any existing regular file. Existing devices and named pipes receive data directly. Stdout aliases (such as `/dev/stdout`) stream only the file bytes, without a success message. See the [CLI guide](../docs/cli/index.md#files).

### Manage runtime egress policy

Inspect current policy:

```bash
osb egress get <sandbox-id> -o json
```

Patch specific rules:

```bash
osb egress patch <sandbox-id> --rule allow=pypi.org --rule deny=internal.example.com -o json
```

Use `--rules-file rules.json` instead of `--rule` for IP/CIDR port scopes or port-only rules. See the [CLI guide](../docs/cli/index.md) for the JSON format.

If you are debugging connectivity, verify behavior with an actual command:

```bash
osb command run <sandbox-id> -o raw -- curl -I https://pypi.org
```

### Manage Credential Vault

Credential Vault operations call the sandbox egress sidecar through the Python SDK. Create the sandbox with `--credential-proxy` and an explicit network policy before writing vault state.

```bash
osb credential-vault create <sandbox-id> --file vault.yaml -o json
osb credential-vault get <sandbox-id> -o json
osb credential-vault patch <sandbox-id> --file mutation.yaml -o json
osb credential-vault credential list <sandbox-id> -o json
osb credential-vault binding list <sandbox-id> -o json
osb credential-vault delete <sandbox-id> -o json
```

Use `--file -` to read a JSON/YAML payload from stdin. Do not pass plaintext credential values as command-line flags; keep them in the payload stream or file.

### Collect diagnostics

Use context to identify the runtime backend, then collect log and event descriptors.

```bash
osb diagnostics context <sandbox-id> -o json
osb diagnostics events <sandbox-id> --scope runtime -o raw
osb diagnostics events <sandbox-id> --scope all -o raw
osb diagnostics logs <sandbox-id> --scope container -o raw
osb diagnostics logs <sandbox-id> --scope all -o json
osb diagnostics events <sandbox-id> --scope runtime -o json
osb diagnostics logs <sandbox-id> --scope container -o yaml
```

`context` returns backend routing information without connecting to execd and
supports table, JSON, and YAML output. `--scope` is required for logs/events.
The built-in server supports
`container` and `all` for logs, and `runtime` and `all` for events. It returns
`DIAGNOSTICS_SCOPE_UNSUPPORTED` for unavailable scopes, including lifecycle events.
Best-effort scopes may include a `warnings` field when the backend can only
provide a subset. Raw output prints inline
diagnostic text, or the content URL when diagnostics are delivered as a
temporary URL. Structured CLI output follows the SDK/Python field style, for
example `content_url`, `content_length`, and `expires_at`. Older server builds
may still return `DIAGNOSTICS_NOT_IMPLEMENTED` for scoped diagnostics.

The legacy `osb devops` command group was removed. Use `osb diagnostics logs/events` with `--scope` for log and event collection and `osb sandbox get` for sandbox state. The plain-text filters (`--tail`, `--since`, `--limit`) have no stable equivalents.

## Output Formats

Output selection is command-scoped, not global.

- `table`: human-readable tables and panels
- `json`: machine-readable JSON
- `yaml`: machine-readable YAML
- `raw`: unformatted text or streaming output

Examples:

```bash
osb sandbox list -o json
osb sandbox list -o yaml
osb file cat <sandbox-id> /workspace/hello.txt -o raw
```

Not every command supports every format. Use `--help` on the specific command when in doubt.

## Command Groups

The main command groups are:

- `osb sandbox`: lifecycle management
- `osb template`: golden-image template builds
- `osb snapshot`: snapshot management
- `osb command`: command execution and persistent sessions
- `osb terminal`: interactive PTY terminal into a sandbox
- `osb file`: file and directory operations
- `osb egress`: runtime egress policy
- `osb credential-vault`: sandbox-local Credential Vault
- `osb diagnostics`: stable diagnostics logs and events
- `osb config`: local CLI configuration
- `osb skills`: bundled skills for AI tools

Explore them directly:

```bash
osb sandbox --help
osb template --help
osb snapshot --help
osb command --help
osb file --help
osb credential-vault --help
osb skills --help
```

## Plugin Commands

Third-party packages can extend `osb` with their own command groups. Plugins are discovered through the `opensandbox.cli.plugins` Python entry-point group, declared in the plugin package's `pyproject.toml`:

```toml
[project.entry-points."opensandbox.cli.plugins"]
workflow = "my_pkg.cli:workflow"
```

The entry-point name is the command name, so this example adds `osb workflow` to the root command. The entry point must resolve to a `click.Command` or `click.Group`:

```python
import click

from opensandbox_cli.client import ClientContext


@click.group()
@click.pass_context
def workflow(ctx: click.Context) -> None:
    """Run team workflows against OpenSandbox."""
    client: ClientContext = ctx.obj
    click.echo(f"connected to {client.resolved_config['domain']}")


@workflow.command()
@click.argument("name")
def run(name: str) -> None:
    """Run a named workflow."""
    click.echo(f"running {name}")
```

Plugins are loaded once at startup, after the built-in commands, as installed code. They share the root `ctx.obj` (`ClientContext`), so plugin commands can use the same resolved configuration, SDK manager, and output formatting as built-in commands.

Built-in names win: if a plugin uses the name of an existing command, it is skipped and a one-line warning is printed to stderr. A plugin that fails to load, or whose entry point does not resolve to a Click command or group, is skipped the same way, and the rest of the CLI keeps working. With no plugins installed, `osb` behaves exactly as before.

## Agent Skills

The CLI ships with built-in OpenSandbox skills for coding agents and agent-oriented tools.

Bundled skills:

- `sandbox-lifecycle`
- `command-execution`
- `file-operations`
- `network-egress`
- `credential-vault`
- `sandbox-troubleshooting`

Supported targets:

| Target | Install location |
| --- | --- |
| `claude` | `./.claude/skills/<name>/SKILL.md` or `~/.claude/skills/<name>/SKILL.md` |
| `cursor` | `./.cursor/rules/<name>.mdc` or `~/.cursor/rules/<name>.mdc` |
| `codex` | `./.codex/skills/<name>/SKILL.md` or `~/.codex/skills/<name>/SKILL.md` |
| `copilot` | `./.github/copilot-instructions.md` or `~/.copilot/copilot-instructions.md` |
| `windsurf` | `./.windsurfrules` or `~/.windsurfrules` |
| `cline` | `./.clinerules` or `~/.cline/rules/opensandbox-<name>.md` |
| `opencode` | `./.agents/skills/<name>/SKILL.md` or `~/.agents/skills/<name>/SKILL.md` |

Common flows:

```bash
osb skills list
osb skills show sandbox-lifecycle
osb skills install sandbox-lifecycle --target codex --scope project
osb skills install --all-builtins --target codex --scope global
osb skills uninstall sandbox-troubleshooting --target claude --scope global
osb skills uninstall --all-builtins --target codex --scope global
```

For scripts or agents, use structured output:

```bash
osb skills install sandbox-lifecycle --target codex --scope project -o json
```

If a file without the osb marker already exists at a per-skill location, `install` keeps it, reports it as `unmanaged`, and exits with status 1 (`uninstall` likewise keeps it and reports it as `unmanaged`, exiting with status 0). Skills installed by an older CLI release that did not write the marker are reported the same way; inspect and back up any reported `unmanaged` files first, then run `osb skills install <skill> ... --force` only for older built-in files you have confirmed are safe to replace.

## Configuration Model

The CLI resolves configuration in this order:

1. root CLI flags such as `--api-key`, `--domain`, `--protocol`, `--request-timeout`, `--config`
2. environment variables such as `OPEN_SANDBOX_API_KEY` and `OPEN_SANDBOX_DOMAIN`
3. config file, defaulting to `~/.opensandbox/config.toml`
4. SDK defaults

Config commands:

```bash
osb config init
osb config show
osb config set connection.domain localhost:8080
osb config set connection.protocol http
osb config set defaults.image python:3.12
osb config set defaults.timeout 30m
```

`osb config set` validates the key and the value (for example, `connection.protocol` must be `http` or `https`), so a typo fails immediately instead of breaking every later command. Setting an unknown key prints the full list of supported keys.

Example config file:

```toml
[connection]
api_key = "your-api-key"
domain = "localhost:8080"
protocol = "http"
request_timeout = 30
# use_server_proxy is deprecated (maintenance mode); prefer the ingress gateway for data-plane traffic.
# use_server_proxy = false

[output]
color = true

[defaults]
image = "python:3.12"
timeout = "30m"
```

## Development

For local development in this monorepo:

```bash
cd cli
uv sync
uv run osb --help
uv run pytest
```

This repository uses a local `uv` source override for the OpenSandbox Python SDK, so running from `cli/` will resolve against the checked-out SDK in the monorepo.
