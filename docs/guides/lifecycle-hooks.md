---
title: Lifecycle Hooks
description: Run setup commands before a sandbox entrypoint starts, schedule recurring background tasks, and flush or warm up state around pause and resume.
---

# Lifecycle Hooks

Lifecycle hooks run declarative commands inside a sandbox at defined points in its runtime:

| Hook | Count | When It Runs | Failure Behavior |
|---|---|---|---|
| `preStart` | `0` or `1` | After `execd` starts listening, **before** the user `entrypoint` starts | Blocks `entrypoint`; a non-zero exit or timeout fails startup |
| `periodic` | `0` or more | Scheduled after `preStart` succeeds while the sandbox is running | Logged without stopping the sandbox; later runs continue (a hung process that cannot be killed disables that hook) |
| `prePause` | `0` or `1` | When a [pause](/guides/pause-resume) is requested, before the sandbox freezes | `failurePolicy: Abort` (the default) cancels the pause and the sandbox keeps running; `Continue` pauses anyway |
| `postResume` | `0` or `1` | After a resume thaws the sandbox and `preStart` has succeeded | `failurePolicy: Abort` (the default) pauses the sandbox again; `Continue` leaves it running |

![Lifecycle hook timing in bootstrap and execd-as-init modes](../public/images/lifecycle-hooks-startup.png)

## Availability and Constraints

- Kubernetes Pod sandboxes and Linux Docker sandboxes support `preStart` and `periodic`. The Docker Windows profile and Fast Sandbox reject hooks with `400 Bad Request`.
- `prePause` and `postResume` are supported by Linux Docker sandboxes only. Kubernetes Pod sandboxes and Fast Sandbox reject them with `400 Bad Request`.
- Creating a snapshot of a Docker sandbox with lifecycle hooks returns `409 Conflict`.
- **On-demand image creation only**: Lifecycle hooks cannot be combined with `templateId` or `extensions.poolRef` (note that non-hook fields under `lifecycle`, such as [`renewalPolicy`](/guides/renew-on-access), remain compatible with `poolRef`).
- **Direct exec, no implicit shell**: `command` is executed directly as an argument vector without a shell. Wrap shell pipelines, redirections, or `$VAR` expansion with `["sh", "-c", "..."]`.

## Configure Hooks at Sandbox Creation

::: code-group

```python [Python]
from opensandbox import Sandbox
from opensandbox.models.sandboxes import (
    LifecycleHook,
    PeriodicLifecycleHook,
    SandboxLifecycle,
)

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    connection_config=config,
    lifecycle=SandboxLifecycle(
        pre_start=LifecycleHook(
            command=["sh", "-c", "echo ready > /tmp/prestart.done"],
            timeout_seconds=120,
        ),
        periodic=[
            PeriodicLifecycleHook(
                name="checkpoint",
                schedule="@every 5m",
                command=["sh", "-c", "date -u >> /tmp/checkpoints.log"],
                timeout_seconds=120,
            )
        ],
    ),
)
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu:24.04",
  lifecycle: {
    preStart: {
      command: ["sh", "-c", "echo ready > /tmp/prestart.done"],
      timeoutSeconds: 120,
    },
    periodic: [
      {
        name: "checkpoint",
        schedule: "@every 5m",
        command: ["sh", "-c", "date -u >> /tmp/checkpoints.log"],
        timeoutSeconds: 120,
      },
    ],
  },
});
```

```go [Go]
hookTimeout := 120
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image: "ubuntu:24.04",
	Lifecycle: &opensandbox.SandboxLifecycle{
		PreStart: &opensandbox.LifecycleHook{
			Command:        []string{"sh", "-c", "echo ready > /tmp/prestart.done"},
			TimeoutSeconds: &hookTimeout,
		},
		Periodic: []opensandbox.PeriodicLifecycleHook{
			{
				Name:           "checkpoint",
				Schedule:       "@every 5m",
				Command:        []string{"sh", "-c", "date -u >> /tmp/checkpoints.log"},
				TimeoutSeconds: &hookTimeout,
			},
		},
	},
})
```

:::

## Run Hooks Around Pause and Resume

`prePause` and `postResume` let a sandbox flush state to disk before it freezes and warm up caches after it thaws. The Lifecycle Server triggers them through `execd` and waits for each one before completing the transition, so a pause or resume request returns only after the hook finishes or times out. The commands below run as they are on the stock image; a real hook calls the application's own flush or warm-up script.

::: code-group

```python [Python]
from opensandbox import Sandbox
from opensandbox.models.sandboxes import SandboxLifecycle, TransitionLifecycleHook

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    connection_config=config,
    lifecycle=SandboxLifecycle(
        pre_pause=TransitionLifecycleHook(
            command=["sh", "-c", "sync"],
            timeout_seconds=30,
        ),
        post_resume=TransitionLifecycleHook(
            command=["sh", "-c", "echo resumed > /tmp/resumed"],
            failure_policy="Continue",
        ),
    ),
)
try:
    # Returns once prePause has finished.
    await sandbox.pause()
finally:
    await sandbox.destroy()
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "ubuntu:24.04",
  lifecycle: {
    prePause: {
      command: ["sh", "-c", "sync"],
      timeoutSeconds: 30,
    },
    postResume: {
      command: ["sh", "-c", "echo resumed > /tmp/resumed"],
      failurePolicy: "Continue",
    },
  },
});
try {
  // Returns once prePause has finished.
  await sandbox.pause();
} finally {
  await sandbox.kill();
  await sandbox.close();
}
```

```go [Go]
flushTimeout := 30
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image: "ubuntu:24.04",
	Lifecycle: &opensandbox.SandboxLifecycle{
		PrePause: &opensandbox.TransitionLifecycleHook{
			Command:        []string{"sh", "-c", "sync"},
			TimeoutSeconds: &flushTimeout,
		},
		PostResume: &opensandbox.TransitionLifecycleHook{
			Command:       []string{"sh", "-c", "echo resumed > /tmp/resumed"},
			FailurePolicy: opensandbox.FailurePolicyContinue,
		},
	},
})
if err != nil {
	return err
}
defer sandbox.Close()
defer sandbox.Kill(ctx)

// Returns once prePause has finished.
if err := sandbox.Pause(ctx); err != nil {
	return err
}
```

```bash [CLI (osb)]
# The hooks go in a create-request file; template mode does not accept them.
cat > sandbox-request.json <<'EOF'
{
  "image": "ubuntu:24.04",
  "lifecycle": {
    "prePause": {
      "command": ["sh", "-c", "sync"],
      "timeoutSeconds": 30
    },
    "postResume": {
      "command": ["sh", "-c", "echo resumed > /tmp/resumed"],
      "failurePolicy": "Continue"
    }
  }
}
EOF
osb sandbox create -f sandbox-request.json

# The hooks run on the usual commands.
osb sandbox pause <sandbox-id>
osb sandbox resume <sandbox-id>

osb sandbox kill <sandbox-id>
```

:::

- `prePause` runs while the sandbox is still running, before anything freezes. Under the default `failurePolicy: Abort`, a hook that exits non-zero, times out, or cannot be run cancels the pause: the sandbox stays `Running` and the request fails with `409 Conflict` and code `SANDBOX::LIFECYCLE_PRE_PAUSE_ABORTED`.
- `postResume` runs after the sandbox thaws, once lifecycle startup has succeeded. Under `failurePolicy: Abort` a failed hook pauses the sandbox again, and the request fails with `409 Conflict` and code `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`.
- `failurePolicy: Continue` completes the pause or resume anyway and logs the failure on the server. `postResume` is skipped, rather than run, when lifecycle startup did not succeed.
- The error `message` carries the exit code and the end of the hook's `stderr`.
- A sandbox paused while `preStart` is still running finishes `preStart` first. A resume with a `postResume` hook waits for that, for at most the `preStart` timeout.

::: warning Client request timeout
A pause or resume request stays open until its hook has finished, so the client's request timeout has to be longer than the hook's `timeoutSeconds`. The Python and Go SDKs give up after 30 seconds by default, which is shorter than the default hook timeout. Raise it when a hook can run that long, for example `request_timeout=timedelta(seconds=120)` in the Python `ConnectionConfig` or `RequestTimeout: 2 * time.Minute` in the Go one.
:::

## Field Reference

### `preStart`

| Field | Required | Default / Range | Description |
|---|---|---|---|
| `command` | Yes | Non-empty `string[]` | Command and arguments executed on every container start. Make it idempotent across container restarts or [Pause & Resume](/guides/pause-resume). |
| `timeoutSeconds` | No | `60` (`1`–`10800`, up to 3 hours) | Maximum execution time validated by the Lifecycle Server. |

### `periodic`

| Field | Required | Default / Range | Description |
|---|---|---|---|
| `name` | Yes | Unique string per sandbox | Identifier for logs and overlap tracking. Runs of the same named hook never overlap; if the prior run is still active, the next trigger is skipped. |
| `schedule` | Yes | 5-field cron or `@hourly` / `@every <Ns>` | Cron schedule or interval (`@every` requires whole seconds `>= 1s`, e.g., `@every 30s` or `@every 5m`). |
| `command` | Yes | Non-empty `string[]` | Command and arguments executed in the sandbox environment. |
| `timeoutSeconds` | No | `60` (`1`–`300`, up to 5 minutes) | Per-run timeout validated by the Lifecycle Server. |

### `prePause` and `postResume`

| Field | Required | Default / Range | Description |
|---|---|---|---|
| `command` | Yes | Non-empty `string[]` | Command and arguments executed in the sandbox when the transition is requested. |
| `timeoutSeconds` | No | `60` (`1`–`300`, up to 5 minutes) | Maximum execution time. The pause or resume request waits at most this long for the hook. |
| `failurePolicy` | No | `Abort` (`Abort` or `Continue`) | Whether a failed, timed-out, or unrunnable hook cancels the transition or lets it complete. |

## Check Hook Status

`GET /v1/lifecycle/status` on the `execd` endpoint (port `44772`) reports how startup and the hooks are doing. Unlike `/ping` and `/ready`, it requires the sandbox access token when one is configured:

```json
{
  "startup": { "state": "succeeded" },
  "preStart": {
    "lastRunAt": "2026-12-22T09:08:05Z",
    "lastExitCode": 0,
    "consecutiveFailures": 0
  },
  "periodic": [
    {
      "name": "checkpoint",
      "lastRunAt": "2026-12-22T09:13:05Z",
      "lastExitCode": 1,
      "consecutiveFailures": 2,
      "nextRunAt": "2026-12-22T09:18:05Z"
    }
  ]
}
```

- `startup.state` is `pending`, `running`, `succeeded`, or `failed`. A `preStart` failure also stops the container, so `failed` may only be visible briefly. A runtime restored from a snapshot reports `succeeded` without `preStart`, because the hook did not run in this `execd` process.
- The `last*` fields describe the most recent finished run. `lastExitCode` is missing when the command could not be started or was killed, for example on timeout.
- `nextRunAt` is missing once a periodic hook has been disabled.
- The status is kept in memory and starts over when the container restarts. Hook output is in the `execd` logs, not in the status.
- Older `execd` versions return `404`.

::: tip Best Practices
Keep `preStart` fast and deterministic since user workloads wait on it, avoid hardcoding secrets inside hook commands (use [Credential Vault](/guides/credential-vault) instead), and write outputs that must survive Pod eviction to a mounted persistent volume or external storage.
:::
