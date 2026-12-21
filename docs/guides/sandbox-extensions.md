---
title: Sandbox Extensions
description: Reference for CreateSandboxRequest.extensions keys, validation rules, persistence, and runtime backend compatibility.
---

# Sandbox Extensions

`CreateSandboxRequest.extensions` is a `string -> string` map for provider-specific, experimental, or transient creation parameters that are not part of the core structured fields in [`specs/sandbox-lifecycle.yml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/sandbox-lifecycle.yml).

::: warning Compatibility, Multi-Provider Portability, and Schema Promotion
- **No standard schema compatibility or multi-provider portability**: Unlike typed fields in the public OpenAPI schema, `extensions` keys do not carry standard API compatibility guarantees or cross-provider portability across provisioning backends. Validation and runtime semantics vary by provider — verify the active server and provider implementation under [`server/opensandbox_server/extensions/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/server/opensandbox_server/extensions) and [`server/opensandbox_server/services/`](https://github.com/opensandbox-group/OpenSandbox/tree/main/server/opensandbox_server/services) before relying on an extension key.
- **Promotion to future OpenAPI schema fields**: Extension keys may graduate into structured OpenAPI schema fields in future releases, after which the corresponding extension key may be deprecated and removed. Watch the [Release Notes](https://github.com/opensandbox-group/OpenSandbox/releases) when upgrading to adopt promoted schema fields early.
:::

## Conventions and Backend Enforcement

- **`extensions` vs. `metadata`**: Use `metadata` for mutable user labels that support list filtering and runtime updates (`PATCH /v1/sandboxes/{sandboxId}/metadata`). Use `extensions` for creation-time runtime parameters; `extensions` cannot be patched after creation.
- **Opaque pass-through vs. backend allowlists**: SDKs and the `osb` CLI forward `extensions` as-is without client-side key filtering. On the server, well-known keys are validated at `POST /v1/sandboxes`. While Docker and Kubernetes container providers ignore unrecognized non-prefixed keys, **Fast Sandbox enforces a strict allowlist (`{"poolRef"}`)** and rejects any other extension key with HTTP `400 Bad Request` (`SANDBOX::INVALID_PARAMETER`).
- **What `Sandbox.extensions` returns on reads**:
  - **Docker and Kubernetes (`BatchSandbox`, `agent-sandbox`)**: Only user-defined `opensandbox.extensions.<name>` entries persisted on workload metadata are restored in `Sandbox.extensions` (omitted/`null` when none are present). Control keys such as `bootstrap.execd.isolation` and `kubernetes.podNamePrefix` are consumed during workload creation and are not echoed on subsequent `get` or `list` calls; confirmed `BatchSandbox` pool claims report their pool under `Sandbox.allocation.poolRef`.
  - **Fast Sandbox**: Reads populate `Sandbox.extensions` with `{"poolRef": "<sandbox-pool-name>"}` from `Sandbox.spec.poolRef`.

::: info Reserved Internal Workload Annotations
Keys under `sandbox.opensandbox.io/*` and `opensandbox.io/*` — such as `sandbox.opensandbox.io/idle-policy` — are reserved internal Kubernetes CR annotations and Docker container labels, **not** `CreateSandboxRequest.extensions` keys. Configure Fast Sandbox idle auto-pause and wake-on-access through the structured `lifecycle.idlePolicy` field ([Auto-Pause & Wake-on-Access](/guides/auto-pause-wake)); passing `sandbox.opensandbox.io/idle-policy` in `extensions` fails with `400 Bad Request`.
:::

## Supported Extension Keys

| Key | Purpose | Validation & Persistence | Runtime Compatibility |
| --- | --- | --- | --- |
| `poolRef` | Claims a pre-warmed Pod from a Kubernetes `Pool` CR (`BatchSandbox`, or `"*"` for controller auto-assignment) or selects a target `SandboxPool` CR on Fast Sandbox (overriding `[kubernetes].fastpath_resource_pool`). | Trimmed non-empty pool name (whitespace-only values are treated as unset and fall back to `[kubernetes].fastpath_resource_pool` on Fast Sandbox); cannot be combined with `snapshotId`. On `BatchSandbox`, verified against `Pool` CRs in the namespace (`404 K8S::POOL_NOT_FOUND` if missing, except `"*"`) and written to `BatchSandbox.spec.poolRef`. On Fast Sandbox, written to `Sandbox.spec.poolRef` and returned in `Sandbox.extensions["poolRef"]`. | Supported on **Kubernetes `BatchSandbox`** and **Fast Sandbox** (`image` and `templateId` creates). Rejected (`400`) on **Docker** (`SANDBOX::UNSUPPORTED_POOL_REF`) and **Kubernetes `agent-sandbox`**. |
| `kubernetes.podNamePrefix` | Sets a custom name prefix for dedicated `BatchSandbox` Pods (the controller appends a stable suffix and replica index). | Lowercase DNS subdomain up to `126` characters; written to `BatchSandbox.spec.podNamePrefix`. | **Kubernetes `BatchSandbox` (non-pooled)** only. Rejected (`400`) with `poolRef` (in request or base template) and on **Fast Sandbox**; ignored on Docker and `agent-sandbox`. |
| `bootstrap.execd.isolation` | When set to `"enable"`, grants container privileges and scratch storage so `execd` can run `bubblewrap` (`bwrap`) [Isolation Sessions](/guides/isolation-sessions). | Exact string `"enable"` (other values leave isolation disabled on container backends). Adds `CAP_SYS_ADMIN`, `Unconfined` seccomp/AppArmor profiles, and `/var/lib/execd/isolation` (`tmpfs` on Docker, `emptyDir` on Kubernetes). Rejected (`400`) if the `BatchSandbox` template explicitly drops `SYS_ADMIN` or if Docker [scan quarantine](/guides/scan-detection) is enabled with an egress sidecar. Consumed at creation. | Supported on **Docker**, non-pooled **Kubernetes `BatchSandbox`**, and **Kubernetes `agent-sandbox`**. Rejected (`400`) on **Fast Sandbox**; has no effect on pooled `BatchSandbox` (`poolRef`) Pods. |
| `opensandbox.extensions.<name>` | Persists caller-defined extension entries onto workload metadata and restores them in `Sandbox.extensions` on `get` and `list` calls. | `<name>` must be non-empty and `extensions.<name>` must form a valid Kubernetes annotation name (`<= 63` characters, alphanumeric start and end, containing only `-`, `_`, `.`); invalid names return `400`. Stored as `opensandbox.io/extensions.<name>` on Pod annotations or Docker labels. Empty values (`""`) read back as unset. | Supported on **Docker**, **Kubernetes `BatchSandbox`** (on-demand and `poolRef`), and **Kubernetes `agent-sandbox`**. Rejected (`400`) on **Fast Sandbox** (use `metadata` instead). |

## Passing Extensions

Pass `extensions` when creating a sandbox from an SDK, or use repeatable `--extension KEY=VALUE` flags (or `--file request.json`) with the [CLI (`osb`)](/cli/).

### Container runtime extensions (`bootstrap.execd.isolation` and `opensandbox.extensions.*`)

The following example enables [Isolation Sessions](/guides/isolation-sessions) and attaches a persisted `opensandbox.extensions.trace-id` key on Docker or non-pooled Kubernetes container runtimes:

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import Sandbox

sandbox = await Sandbox.create(
    "python:3.12",
    connection_config=config,
    timeout=timedelta(minutes=10),
    extensions={
        "bootstrap.execd.isolation": "enable",
        "opensandbox.extensions.trace-id": "req-42",
    },
)
try:
    info = await sandbox.get_info()
    print(info.extensions)  # {'opensandbox.extensions.trace-id': 'req-42'}
finally:
    await sandbox.destroy()
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  connectionConfig: config,
  image: "python:3.12",
  timeoutSeconds: 600,
  extensions: {
    "bootstrap.execd.isolation": "enable",
    "opensandbox.extensions.trace-id": "req-42",
  },
});
try {
  const info = await sandbox.getInfo();
  console.log(info.extensions);
} finally {
  try {
    await sandbox.kill();
  } finally {
    await sandbox.close();
  }
}
```

```go [Go]
ttl := 600
sandbox, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	Image:          "python:3.12",
	TimeoutSeconds: &ttl,
	Extensions: map[string]string{
		"bootstrap.execd.isolation":       "enable",
		"opensandbox.extensions.trace-id": "req-42",
	},
})
if err != nil {
	return err
}
defer sandbox.Close()
defer sandbox.Kill(context.Background())

info, err := sandbox.GetInfo(ctx)
if err != nil {
	return err
}
fmt.Println(info.Extensions)
```

```kotlin [Kotlin]
import java.time.Duration
import com.alibaba.opensandbox.sandbox.Sandbox

Sandbox.builder()
    .connectionConfig(config)
    .image("python:3.12")
    .timeout(Duration.ofMinutes(10))
    .extension("bootstrap.execd.isolation", "enable")
    .extension("opensandbox.extensions.trace-id", "req-42")
    .build()
    .use { sandbox ->
        try {
            val info = sandbox.getInfo()
            println(info.extensions)
        } finally {
            sandbox.kill()
        }
    }
```

```csharp [C#]
await using var sandbox = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    Image = "python:3.12",
    TimeoutSeconds = 600,
    Extensions = new Dictionary<string, string>
    {
        ["bootstrap.execd.isolation"] = "enable",
        ["opensandbox.extensions.trace-id"] = "req-42",
    },
});
try
{
    var info = await sandbox.GetInfoAsync();
    Console.WriteLine(info.Extensions?["opensandbox.extensions.trace-id"]);
}
finally
{
    await sandbox.KillAsync();
}
```

```bash [CLI (osb)]
# Using repeatable --extension flags
osb sandbox create \
  --image python:3.12 \
  --timeout 10m \
  --extension bootstrap.execd.isolation=enable \
  --extension opensandbox.extensions.trace-id=req-42 \
  -o json

# Inspect restored extensions and clean up
osb sandbox get <sandbox-id> -o json
osb sandbox kill <sandbox-id> -o json
```

:::

You can also pass `extensions` in a `CreateSandboxRequest` JSON file via `osb sandbox create --file request.json -o json`:

```json
{
  "image": { "uri": "python:3.12" },
  "timeout": 600,
  "entrypoint": ["tail", "-f", "/dev/null"],
  "resourceLimits": { "cpu": "1", "memory": "2Gi" },
  "extensions": {
    "kubernetes.podNamePrefix": "eval-worker",
    "opensandbox.extensions.trace-id": "req-42"
  }
}
```

### Selecting a pool (`poolRef`)

`extensions.poolRef` means different things depending on the cluster backend:

- **Kubernetes `BatchSandbox` (`Pool` CR)**: Claims an already-running Pod from a pre-warmed `Pool` (see [Client Pool — Use a Kubernetes Pool as the backend](/guides/client-pool#use-a-kubernetes-pool-as-the-backend)). Because the `Pool` template defines the Pod image and resources, `image`, `entrypoint`, and `resourceLimits` can be omitted at creation.
- **Fast Sandbox (`SandboxPool` CR)**: Routes scheduling to a specific `SandboxPool` instead of `[kubernetes].fastpath_resource_pool` (see [Resource-Aware Scheduling](/guides/resource-aware-scheduling)). A `SandboxPool` defines Fastlet infrastructure and resource profiles rather than the workload image, so `image` or `templateId` and an explicit `timeout` are still required (`snapshotId` restores cannot be combined with `extensions.poolRef`).

::: code-group

```python [Python]
from datetime import timedelta
from opensandbox import Sandbox

# Claim a pre-warmed Kubernetes BatchSandbox Pool Pod (no image required)
pooled = await Sandbox.create(
    connection_config=config,
    timeout=timedelta(minutes=10),
    extensions={"poolRef": "python-warm-pool"},
)
try:
    await pooled.commands.run("python --version")
finally:
    await pooled.destroy()
```

```ts [TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const pooled = await Sandbox.create({
  connectionConfig: config,
  timeoutSeconds: 600,
  extensions: { poolRef: "python-warm-pool" },
});
try {
  await pooled.commands.run("python --version");
} finally {
  try {
    await pooled.kill();
  } finally {
    await pooled.close();
  }
}
```

```go [Go]
ttl := 600
pooled, err := opensandbox.CreateSandbox(ctx, config, opensandbox.SandboxCreateOptions{
	TimeoutSeconds: &ttl,
	Extensions:     map[string]string{"poolRef": "python-warm-pool"},
})
if err != nil {
	return err
}
defer pooled.Close()
defer pooled.Kill(context.Background())
```

```kotlin [Kotlin]
import java.time.Duration
import com.alibaba.opensandbox.sandbox.Sandbox

Sandbox.builder()
    .connectionConfig(config)
    .timeout(Duration.ofMinutes(10))
    .extension("poolRef", "python-warm-pool")
    .build()
    .use { pooled ->
        try {
            pooled.commands().run("python --version")
        } finally {
            pooled.kill()
        }
    }
```

```csharp [C#]
await using var pooled = await Sandbox.CreateAsync(new SandboxCreateOptions
{
    ConnectionConfig = config,
    TimeoutSeconds = 600,
    Extensions = new Dictionary<string, string> { ["poolRef"] = "python-warm-pool" },
});
try
{
    await pooled.Commands.RunAsync("python --version");
}
finally
{
    await pooled.KillAsync();
}
```

```bash [CLI (osb)]
# Kubernetes BatchSandbox Pool claim (--image can be omitted)
osb sandbox create --timeout 10m --extension poolRef=python-warm-pool -o json

# Fast Sandbox SandboxPool selection (combine with --template or --image, plus --timeout)
osb sandbox create --template <template-id> --timeout 30m --extension poolRef=fsb-highmem-pool -o json

osb sandbox kill <sandbox-id> -o json
```

:::

## `BatchSandbox` Pool Mode (`poolRef`) Restrictions

On Kubernetes `BatchSandbox`, `Pool` Pods are pre-created before a `CreateSandboxRequest` arrives. Rather than silently ignoring Pod-level settings that can no longer be injected, the server rejects (`400 Bad Request`) combining `extensions.poolRef` with any of the following:

- **Snapshot restore (`snapshotId`)**: Snapshots boot new dedicated workloads ([Pause & Resume](/guides/pause-resume)).
- **Per-sandbox `volumes`**: Pre-mount shared PVCs directly in the `Pool` PodSpec instead ([Kubernetes PVC](/examples/kubernetes-pvc-volume-mount#pool-mode-pre-mount-a-shared-pvc)).
- **Per-sandbox egress and sidecar controls**: `networkPolicy` ([Sandbox Network Security](/guides/network-security)), `credentialProxy.enabled` ([Credential Vault](/guides/credential-vault)), cluster `egress.mode = "forward"` ([Egress Forward Mode](/guides/egress-forward-mode)), and active sidecar scan detection ([Scan Detection and Quarantine](/guides/scan-detection)).
- **Inbound token injection (`secureAccess: true`)**: Pre-created Pods cannot receive a per-sandbox `EXECD_ACCESS_TOKEN` at container startup ([Secure Access](/guides/secure-access)).
- **Lifecycle hooks (`lifecycle.preStart`, `lifecycle.periodic`)**: Hooks are transported at container startup ([Lifecycle Hooks](/guides/lifecycle-hooks)). Non-hook control-plane policies such as `lifecycle.renewalPolicy` ([Renew-on-Access](/guides/renew-on-access)) **remain compatible** with `poolRef`.
- **Pod scheduling and naming**: `platform` constraints and `extensions["kubernetes.podNamePrefix"]`.

::: warning `bootstrap.execd.isolation` on Pre-Warmed `BatchSandbox` Pools
`extensions["bootstrap.execd.isolation"] = "enable"` modifies Pod container capabilities (`CAP_SYS_ADMIN`, seccomp/AppArmor profiles) and volumes only when building a new Pod. Passing it alongside `extensions.poolRef` on `BatchSandbox` does not modify an already-running `Pool` Pod — configure the required security context and `/var/lib/execd/isolation` mount in the `Pool` Pod template instead.
:::
