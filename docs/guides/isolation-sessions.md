---
title: Isolation Sessions
description: Run fast, mutually isolated bubblewrap bash sessions inside a single Linux sandbox.
---

# Isolation Sessions

Isolation sessions run a long-lived `bash` process inside a [bubblewrap (`bwrap`)](https://github.com/containers/bubblewrap) namespace so a single sandbox can host many mutually isolated task executions (such as RL rollouts, batch code grading, or multi-tool agent runs) without spinning up a new container per task.

| Mechanism | Isolation Boundary | Startup Cost | Best Fit |
|---|---|---|---|
| **Isolation session** | Linux namespaces (`PID`, `mount`, `tmpfs`, env, optional `userns`/`netns`) inside one sandbox | ~100 ms to create; sub-millisecond per `run` | Many isolated tasks sharing one worker sandbox |
| **Standard shell session** (`commands`) | Separate `bash` process, shared filesystem/PID view | Milliseconds | Sequential REPL commands in one shared workspace |
| **Separate sandbox / [Secure Container](/guides/secure-container)** | Container, user-space kernel, or microVM | Hundreds of ms to seconds | Multi-tenant or untrusted kernel-exploit boundary |

![Isolation session runtime layout](../public/images/isolation-sessions-layout.svg)

## Quick Start

Use `run_once` for single self-cleaning executions, or open a persistent `session` to reuse shell state (such as `export` variables and copy-on-write files) across multiple runs:

::: code-group

```python [Python]
from opensandbox import Sandbox
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedRunOpts,
    IsolatedWorkspaceSpec,
)

sandbox = await Sandbox.create("python:3.11", connection_config=config)
try:
    # 1. One-shot isolated execution (creates, runs, and deletes automatically)
    await sandbox.isolation.run_once(
        "python -c 'print(42)'",
        workspace="/workspace",
        profile="strict",
    )

    # 2. Persistent isolated session
    async with sandbox.isolation.session(
        CreateIsolatedSessionRequest(
            workspace=IsolatedWorkspaceSpec(path="/workspace", mode="overlay"),
            profile="strict",
            idle_timeout_seconds=300,
        )
    ) as session:
        await session.run("export STAGE=train")
        await session.run("python train.py", opts=IsolatedRunOpts(timeout_seconds=600))
        data = await session.files.read_bytes("/workspace/metrics.json")
finally:
    await sandbox.destroy()
```

```ts [TypeScript]
await sandbox.isolation.runOnce("node -e 'console.log(42)'", "/workspace", {
  profile: "strict",
});

await sandbox.isolation.withSession(
  {
    profile: "strict",
    workspace: { path: "/workspace", mode: "overlay" },
    idle_timeout_seconds: 300,
  },
  async (session) => {
    await session.run("export STAGE=test");
    await session.run("npm test");
  }
);
```

```go [Go]
_, err := sandbox.IsolationRunOnce(ctx, "echo isolated-ok", "/workspace", opensandbox.CreateIsolatedSessionRequest{
	Profile: "strict",
})

err = sandbox.IsolationWithSession(ctx, opensandbox.CreateIsolatedSessionRequest{
	Profile:   "strict",
	Workspace: &opensandbox.IsolatedWorkspaceSpec{Path: "/workspace", Mode: "overlay"},
}, func(session *opensandbox.IsolationSession) error {
	_, runErr := session.Run(ctx, opensandbox.IsolatedRunRequest{Code: "go test ./..."}, nil)
	return runErr
})
```

```kotlin [Kotlin]
sandbox.isolation().runOnce(code = "python -c 'print(42)'", workspace = "/workspace")

sandbox.isolation().withSession(request) { session ->
    session.run("ls /workspace")
}
```

:::

### Background runs

For long-running commands where you prefer polling over holding an SSE connection open, start a detached background run (requires an `rw` workspace or an `overlay` workspace with `persist: true`; per-run log retention is capped at `16 MiB` with cursor pagination):

```python
run = await session.run_background("sleep 5 && echo done")
while (status := await session.run_status(run.run_id)).running:
    await asyncio.sleep(0.5)
logs = await session.run_logs(run.run_id)
print(status.exit_code, logs.text)
```

## Workspace Modes, Mounts, and Profiles

### Workspace modes

| Mode | Behavior |
|---|---|
| `overlay` (default) | Copy-on-write via `overlayfs`. Writes stay isolated to the session and are deleted when the session closes. |
| `rw` | Read-write bind mount; changes persist directly in the sandbox filesystem. |
| `ro` | Read-only bind mount; writes fail with `EROFS`. |

::: warning File API Directionality on `overlay` Workspaces
Kernel `overlayfs` caches directory entries at mount time: files written inside `session.run` are always readable via `session.files`, **but files uploaded via `session.files` after an `overlay` session has started are invisible to `session.run`**. Use `mode: "rw"` or `binds` when you need bidirectional file uploads into a running session.
:::

- **Multiple overlays (`overlays`)**: Supply an `overlays` array (for example, `[{"path": "/", "mode": "overlay"}, {"path": "/workspace", "mode": "overlay", "persist": true}]`) to isolate system directories and project folders independently. Setting `persist: false` uses an in-namespace `tmpfs` upper invisible to `session.files`.
- **Bind mounts (`binds` and `extra_writable`)**: Expose host/sandbox paths inside the session (`binds: [{"source": "/data/in", "dest": "/mnt/in", "readonly": true}]`). Every `source` must fall under `allowed_writable` (default: `/workspace`, `/mnt`, `/media`, `/data`), `dest` must already exist in the image, and destinations cannot overlap, nest as strict ancestors, or target `/run`, `/dev`, or `/proc`.
- **Profiles (`profile`)**: `strict` (default) gives each session an empty private `/tmp` (accessible via both `session.run` and `session.files`); `balanced` shares the sandbox's `/tmp`.
- **Environment, UID, and network**: Host environment variables default to `env_passthrough.mode: "deny"` (whitelist specific keys via `mode: "allow"` + `keys`). Choose `uid_mode: "setpriv"` (default) or `"userns"`, and set `share_net: false` to isolate the session in a private loopback-only network namespace (default `share_net: true` shares the sandbox network and Egress / Credential Vault rules).

## Capabilities and Probing

Query `sandbox.isolation.capabilities()` (execd `GET /v1/isolated/capabilities`) before requesting optional UID or private-network modes:

```json
{
  "available": true,
  "isolator": "bwrap",
  "version": "0.9.0",
  "setpriv_available": true,
  "userns_available": false,
  "setpriv_net_available": true,
  "userns_net_available": false
}
```

- `available: false` indicates Linux namespaces or `bwrap` cannot run (for example, non-Linux host or `CAP_SYS_ADMIN` explicitly dropped by the cluster Pod template). Note that `/capabilities` does not probe kernel `overlayfs` support.
- `setpriv_available` / `userns_available` and `setpriv_net_available` / `userns_net_available` indicate whether the corresponding `uid_mode` and `share_net: false` combinations are supported (`503 NOT_SUPPORTED` if requested when `false`).

## Execution Limits and Host Configuration

- **Execution rules**: Foreground runs on the same session execute serially (create multiple sessions for parallelism), read `stdin` from `/dev/null`, and receive `SIGINT` on timeout or client disconnect while keeping the session shell alive.
- **Execd isolation config (`EXECD_ISOLATION_CONFIG` / `--isolation-config`)**: Operators or image authors can tune overlay storage limits and writable bind allowlists via TOML:

```toml
upper_root = "/var/lib/execd/isolation"
upper_max_bytes = 8589934592  # 8 GiB soft admission cap across overlay sessions and mediated file writes (0 = unlimited)
allowed_writable = ["/workspace", "/mnt", "/media", "/data"]
```
