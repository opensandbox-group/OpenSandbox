---
title: CLI
description: Use the osb command-line interface to manage sandboxes, run commands, attach interactive PTY terminals, transfer files, and install agent skills.
---

# OpenSandbox CLI (`osb`)

`osb` is the official terminal client for OpenSandbox, built on top of the Python SDK for day-to-day sandbox management, interactive shell access, file transfers, egress/vault operations, troubleshooting diagnostics, and coding-agent skill installation.

## Installation

::: code-group

```bash [uv]
uv tool install opensandbox-cli
```

```bash [pip]
pip install opensandbox-cli
```

```bash [pipx]
pipx install opensandbox-cli
```

:::

## Quick Start

Point `osb` at a running OpenSandbox server, create a sandbox, run a command, and clean up:

```bash
# 1. Configure connection and optional create defaults
osb config init
osb config set connection.domain localhost:8080
osb config set connection.protocol http
osb config set connection.api_key <your-api-key>
osb config set defaults.image python:3.12
osb config set defaults.timeout 30m

# 2. Create and check readiness (exits 0 when healthy, 1 when unhealthy)
osb sandbox create -o json
osb sandbox health <sandbox-id> -o json

# 3. Run a command and read/write files
osb command run <sandbox-id> -o raw --argv -- python -c "print(1 + 1)"
osb file write <sandbox-id> /tmp/hello.txt -c "hello" -o json
osb file cat <sandbox-id> /tmp/hello.txt -o raw

# 4. Request deletion (`status: "deletion_requested"`)
osb sandbox kill <sandbox-id> -o json
```

## Command Groups

| Group | Purpose |
| --- | --- |
| `osb sandbox` | Create, list, inspect, pause, resume, renew, resolve port endpoints, watch metrics, and kill sandboxes |
| `osb template` | Build, inspect, list, and delete Fast Sandbox golden-image templates |
| `osb snapshot` | Create, inspect, list, and delete sandbox snapshots |
| `osb command` | Run foreground/background commands and manage persistent Bash sessions |
| `osb terminal` | Attach your local TTY to an interactive PTY shell inside a sandbox |
| `osb file` | Upload, download, cat, write, search, replace, chmod, and inspect files |
| `osb egress` | Inspect and patch runtime outbound network rules |
| `osb credential-vault` | Manage sandbox Credential Vault secrets and host bindings |
| `osb diagnostics` | Fetch control-plane backend routing context, runtime events, and container logs |
| `osb skills` | Install bundled OpenSandbox skills into Claude Code, Cursor, Codex, Copilot, and other coding agents |
| `osb config` | Manage `~/.opensandbox/config.toml` |

*(Client-side `SandboxPool` warmup is an SDK library feature and is not exposed via `osb`.)*

## Common Workflows

### Sandbox creation & lifecycle

`--image`, `--template`, and `--snapshot-id` are mutually exclusive:

```bash
# From public or private container image
osb sandbox create --image python:3.12 --timeout 30m
osb sandbox create --image registry.example.com/team/app:v1 \
  --image-auth-username alice --image-auth-password <token>

# Set Kubernetes scheduling requests independently of limits. Docker ignores requests.
osb sandbox create --image python:3.12 \
  --resource-request cpu=250m --resource-request memory=512Mi \
  --resource cpu=1 --resource memory=2Gi -o json

# Disable automatic TTL expiration, or override entrypoint / policies / volumes
osb sandbox create --image python:3.12 --timeout none \
  --entrypoint python --entrypoint -m --entrypoint http.server \
  --network-policy-file network-policy.json \
  --volumes-file volumes.json \
  --credential-proxy

# Enable secured endpoint access (gateway mode; supported on on-demand Kubernetes and Fast Sandbox; unsupported on Docker or poolRef)
osb sandbox create --image python:3.12 --secure-access -o json

# From a published Fast Sandbox template (--timeout is required) or snapshot
osb sandbox create --template <template-id> --timeout 30m -o json
osb sandbox create --snapshot-id <snapshot-id> --inherit-snapshot-resources -o json

# List, watch live metrics, resolve an exposed port, pause/resume, and renew
osb sandbox list --state running --state paused
osb sandbox metrics <sandbox-id> --watch -o raw
osb sandbox endpoint <sandbox-id> --port 8080 -o json
osb sandbox pause <sandbox-id> -o json
# Poll `osb sandbox get <sandbox-id>` until status.state == "Paused", then:
osb sandbox resume <sandbox-id> --resume-timeout 60s -o json
# Fast Sandbox only, with a new one-hour lifetime
osb sandbox resume <sandbox-id> --timeout 1h -o json
osb sandbox renew <sandbox-id> --timeout 30m -o json
```

For `--resource-request` and `--resource`, the CLI checks the `KEY=VALUE` format. Kubernetes validates CPU and memory quantities and rejects requests that exceed the corresponding limits.

Template mode fixes the workload shape on the server: `--image`, `--resource`, `--resource-request`, `--entrypoint`, and `--credential-proxy` cannot be combined with `--template`. Set a finite lifetime with `--timeout`. Template mode accepts `--env`, `--metadata`, `--extension`, `--network-policy-file`, and `--secure-access`. Experimental `--volumes-file` support is limited to `Volume.pvc` mounts on volume-enabled Firecracker pools with a VirtIO-PCI template. Keep mount paths clear of active process working directories in the golden image. `--env KEY=VALUE` sets runtime environment overrides for new commands and sessions; it does not restart the template entrypoint. Only templates in the `Succeeded` phase can be used. See [Manage templates](#manage-templates).

Create from a snapshot:

```bash
osb sandbox create --snapshot-id <snapshot-id> --timeout 30m -o json
```

The CLI accepts `--resource-request` alongside `--inherit-snapshot-resources`. It forwards the requests and omits explicit limits so a supporting backend can inherit them from the snapshot. Fast Sandbox rejects `resourceRequests` on restore.

`--image`, `--template`, and `--snapshot-id` are mutually exclusive.

### Manage templates & snapshots {#manage-templates}

Templates are golden-image builds; the build runs asynchronously, so poll `template get` until the status phase is `Succeeded`. Template management requires a Kubernetes-backed runtime.

```bash
# Build Fast Sandbox templates (S3 native or OCI OverlayBD repository)
osb template create --image python:3.12 --publish s3://bucket/publish --format native -o json
osb template create --image python:3.12 --publish oci://registry.example.com/sandbox/templates --format overlaybd -o json
osb template get <template-id> -o json
osb template list -o json
osb template delete <template-id> -o json

# Create and manage snapshots
osb snapshot create <sandbox-id> --name golden -o json
osb snapshot create <sandbox-id> --mode rootfsOnly -o json
osb snapshot get <snapshot-id> -o json
osb snapshot list --sandbox-id <sandbox-id> -o json
osb snapshot delete <snapshot-id> -o json
```

See [OCI Templates](/guides/oci-templates) and [Pause & Resume](/guides/pause-resume) for backend requirements.

### Commands, sessions & interactive terminal

Use `--` before the command payload. Pass `--argv` to bypass shell parsing, or invoke `sh -c '...'` explicitly when using shell pipes and sandbox-side variable expansion:

```bash
# Foreground streaming (stdout and stderr stay separate)
osb command run <sandbox-id> -o raw -- sh -c 'echo "$HOME" | tr a-z A-Z'
osb command run <sandbox-id> -o raw --argv -- python3 -c "import sys; print(sys.argv[1:])" "a b" '$HOME'

# Start a background command and inspect it once
osb command run <sandbox-id> --background -o json -- sh -c "sleep 10; echo done"
osb command status <sandbox-id> <execution-id> -o json
osb command logs <sandbox-id> <execution-id> -o json

# Continue from the last saved log page and wait for completion
osb command wait <sandbox-id> <execution-id> --cursor <byte-offset> --timeout 5m -o raw

# Cancel a running command explicitly
osb command interrupt <sandbox-id> <execution-id> -o json

# Persistent Bash session (preserves working directory and exported variables)
osb command session create <sandbox-id> --workdir /workspace -o json
osb command session run <sandbox-id> <session-id> -o raw -- export FOO=bar
osb command session run <sandbox-id> <session-id> -o raw -- sh -c 'echo $FOO && pwd'
osb command session delete <sandbox-id> <session-id> -o json

# Interactive full-TTY PTY shell (Linux/macOS; Ctrl-D or `exit` to detach cleanly)
osb terminal <sandbox-id> -w /workspace
```

`command wait` follows an existing background command and returns its exit code. By default it streams combined stdout and stderr from byte zero. Resume with the `cursor` returned by `command logs` or a previous wait. The optional `--timeout` limits local polling. A timeout (exit 124) or Ctrl+C (exit 130) leaves the remote command running. The global `--request-timeout` still applies to individual SDK requests.

Use `-o json` for one JSON object per line or `-o yaml` for separate YAML documents. Each nonempty log page contains `content` and its next byte `cursor`. Save them together. On completion or local timeout, the final record contains `cursor`, `exit_code`, `error` and `timed_out`.

### Files

To read part of a text file, use `--offset` for the first line (1-based) and `--limit` for the maximum number of lines. Both accept positive signed 64-bit integers. With only `--limit`, reading starts at line 1. With only `--offset`, reading continues to the end. In line mode, execd joins the selected lines with LF and does not append a final newline. Omit both flags to read the whole file as usual.

```bash
osb file cat <sandbox-id> /workspace/app.log --offset 101 --limit 20 -o raw
```

Regular-file downloads stage atomically into the target directory and replace the destination only after transfer succeeds (streaming directly when targeting `/dev/stdout`):

```bash
osb file upload <sandbox-id> ./local.txt /workspace/local.txt -o json
osb file download <sandbox-id> /workspace/result.json ./result.json -o json
osb file search <sandbox-id> /workspace --pattern "*.py" -o json
osb file info <sandbox-id> /workspace/main.py -o json
osb file replace <sandbox-id> /workspace/app.py --old old_val --new new_val -o json
osb file chmod <sandbox-id> /workspace/script.sh --mode 755 -o json
```

### Egress policy & Credential Vault

Works across both sidecar-backed sandboxes (created with `--network-policy-file` / `--credential-proxy`) and template-backed sandboxes:

```bash
# Inspect and merge outbound network rules
osb egress get <sandbox-id> -o json
osb egress patch <sandbox-id> --rule allow=pypi.org --rule deny=internal.example.com -o json

# Manage Credential Vault (use `--file -` to pipe secrets via stdin rather than CLI flags)
osb credential-vault create <sandbox-id> --file vault.yaml -o json
osb credential-vault get <sandbox-id> -o json
osb credential-vault patch <sandbox-id> --file mutation.yaml -o json
osb credential-vault credential list <sandbox-id> -o json
osb credential-vault binding list <sandbox-id> -o json
osb credential-vault delete <sandbox-id> -o json
```

To patch TCP port scopes, use `--rules-file` with a non-empty JSON array instead of `--rule`. For example, save this as `rules.json`:

```json
[
  { "action": "allow", "target": "203.0.113.10/32", "ports": [443] },
  { "action": "deny", "ports": [22] }
]
```

```bash
osb egress patch <sandbox-id> --rules-file rules.json -o json
```

Omitting `target` applies a port rule to all IPv4/IPv6 destinations. Port scopes support IP/CIDR targets, not domains. Patches merge matching scopes; they do not remove other rules or change the policy's default action.

### Collect diagnostics {#collect-diagnostics}

Fetch control-plane routing context, runtime events, and container logs even when `execd` inside the sandbox is unreachable:

```bash
osb diagnostics context <sandbox-id> -o json
osb diagnostics events <sandbox-id> --scope runtime -o raw
osb diagnostics logs <sandbox-id> --scope container -o raw
```

Supported scopes depend on the runtime backend (`container`/`all` logs on Docker & Kubernetes; `runtime`/`all` events across Docker, Kubernetes, and Fast Sandbox — see [Diagnostics API](/api/#diagnostics)).

### Install coding-agent skills

`osb skills` installs bundled OpenSandbox operational skills (`sandbox-lifecycle`, `command-execution`, `file-operations`, `network-egress`, `sandbox-troubleshooting`) for `claude`, `cursor`, `codex`, `copilot`, `windsurf`, `cline`, and `opencode` (`--scope project` or `--scope global`):

```bash
osb skills list
osb skills install --all-builtins --target claude --scope project
osb skills uninstall sandbox-troubleshooting --target claude --scope project
```

## Configuration, Output Formats & Plugins

### Configuration precedence

1. Root CLI flags (`--domain`, `--api-key`, `--protocol`, `--request-timeout`, `--config`, `--no-color`, `-v`)
2. Environment variables (`OPEN_SANDBOX_DOMAIN`, `OPEN_SANDBOX_API_KEY`)
3. TOML config file (`~/.opensandbox/config.toml`, containing `[connection]`, `[output]`, and `[defaults]` tables)
4. Built-in SDK defaults (`http://localhost:8080`, 30s request timeout)

### Output formats (`-o`)

Pass `-o` per subcommand: `table` (default rich terminal UI), `json`, `yaml`, or `raw` (unformatted payload/stream output; check `<subcommand> --help` for supported formats).

### Third-party CLI plugins

Python packages can extend `osb` with custom Click commands or groups via the `opensandbox.cli.plugins` entry-point group (receiving the root `ClientContext` via `ctx.obj`; built-in command names always take precedence):

```toml
[project.entry-points."opensandbox.cli.plugins"]
workflow = "my_pkg.cli:workflow"
```
