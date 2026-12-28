---
title: Publish Templates to an OCI Registry
description: Build Golden Image templates in an OCI registry and boot Fast Sandbox instances from immutable artifacts.
---

# Publish Templates to an OCI Registry

Golden Image templates pre-bake an OCI container image into a boot-ready **Fast Sandbox (`fsb-`)** artifact (`overlaybd` for OCI registries, or `native` for S3-compatible object storage). When published to an OCI registry, each build produces an immutable digest (`oci://registry.example.com/sandbox/templates@sha256:...`) recorded on the template status, so later rebuilds of the same source tag never mutate existing templates.

## Build and Boot from a Template

Pass a repository-only `oci://` URI (without `:tag` or `@sha256:...`) to `publish` with `format: "overlaybd"` (the default format). Template builds are asynchronous: wait until `status.phase` reaches `Succeeded` before creating sandboxes from the template ID.

Before enabling `runtime-init` for template creation or Full/RootfsOnly snapshot restores, upgrade the pool's runtime-init handler support and ensure the guest supports `/internal/init`; configure the handler on `sandbox.data-plane-ready` to read the payload from stdin. With the extension enabled, each create binds the new sandbox ID, even without env or signing. This increment does not change `manifests/third-party/fast-sandbox.commit` or deployment configuration: current deployments must prepare these prerequisites themselves rather than assuming the existing pin supplies them.

::: code-group

```bash [CLI (osb)]
# 1. Start an OCI template build (omit tags and digests on --publish)
osb template create \
  --image python:3.12 \
  --publish oci://registry.example.com/sandbox/templates \
  --format overlaybd

# 2. Poll until status.phase is "Succeeded"
osb template get <template-id>

# 3. Boot a Fast Sandbox instance from the template (--timeout is required)
osb sandbox create --template <template-id> --timeout 30m
```

```python [Python]
import asyncio
from datetime import timedelta
from opensandbox import Sandbox
from opensandbox.manager import SandboxManager
from opensandbox.models.templates import CreateTemplateRequest

async with await SandboxManager.create(connection_config=config) as manager:
    tpl = await manager.create_template(
        CreateTemplateRequest(
            image="python:3.12",
            publish="oci://registry.example.com/sandbox/templates",
            format="overlaybd",
        )
    )
    while tpl.status.phase in ("Pending", "Building"):
        await asyncio.sleep(3)
        tpl = await manager.get_template(tpl.template_id)
    if tpl.status.phase != "Succeeded":
        raise RuntimeError(f"Template build failed: {tpl.status.message}")

sandbox = await Sandbox.create_from_template(
    tpl.template_id,
    timeout=timedelta(minutes=30),
    connection_config=config,
)
```

```ts [TypeScript]
import { Sandbox, SandboxManager } from "@alibaba-group/opensandbox";

const manager = SandboxManager.create({ connectionConfig: config });
let tpl = await manager.createTemplate({
  image: "python:3.12",
  publish: "oci://registry.example.com/sandbox/templates",
  format: "overlaybd",
});

while (tpl.status.phase === "Pending" || tpl.status.phase === "Building") {
  await new Promise((r) => setTimeout(r, 3000));
  tpl = await manager.getTemplate(tpl.templateId);
}
if (tpl.status.phase !== "Succeeded") {
  throw new Error(`Template build failed: ${tpl.status.message}`);
}

const sandbox = await Sandbox.createFromTemplate({
  connectionConfig: config,
  templateId: tpl.templateId,
  timeoutSeconds: 1800,
});
```

```go [Go]
manager := opensandbox.NewSandboxManager(config)
tpl, err := manager.CreateTemplate(ctx, opensandbox.CreateTemplateRequest{
	Image:   "python:3.12",
	Publish: "oci://registry.example.com/sandbox/templates",
	Format:  opensandbox.TemplateFormatOverlayBD,
})
if err != nil {
	return err
}
// Poll manager.GetTemplate(ctx, tpl.TemplateID) until tpl.Status.Phase == opensandbox.TemplatePhaseSucceeded, then:
sandbox, err := opensandbox.CreateSandboxFromTemplate(ctx, config, tpl.TemplateID, opensandbox.SandboxFromTemplateOptions{
	TimeoutSeconds: 1800,
})
```

:::

::: tip Publishing to S3 Instead of OCI
For S3-compatible object storage, pass an `s3://` destination and select `--format native` (`format="native"`), for example: `osb template create --image python:3.12 --publish s3://bucket/templates --format native`.
:::

Deleting a template (`osb template delete <template-id>`) removes its catalog record and Kubernetes build resource; clean up pushed OCI blobs using your registry's retention policy.

### Track a build after a 503 response

Each `create` call allocates a new template ID and starts a separate build. If `template create` returns HTTP `503` alongside a template ID, inspect that ID before retrying:

```bash
osb template get <template-id> -o json
```

If the build was accepted by Kubernetes, its phase will progress to `Building` and `Succeeded`. If it stays `Pending` indefinitely because the backend never received it, delete that template ID and create a new one.

## Cluster Setup (Administrators)

### 1. Enable OverlayBD on Fast Sandbox nodes

OCI templates require kernel `ublk` support (`CONFIG_BLK_DEV_UBLK`, `/dev/ublkc*`) on Fast Sandbox runtime nodes and `runtime.overlaybd.enabled: true` in the `fast-sandbox` Helm chart (or `fast-sandbox.runtime.overlaybd.enabled: true` under the `opensandbox` umbrella chart). Ensure `runtime.overlaybd.poolSizeGB` matches your templates' virtual rootfs disk size (default `2` GiB), and configure registry pull credentials on your Fast Sandbox pool.

### 2. Configure build push credentials on the Lifecycle Server

1. Create a `kubernetes.io/dockerconfigjson` Secret in the template namespace with push/pull permissions for the target OCI registry (plus pull permissions for private base or `execd` images, or `{"auths":{}}` for anonymous registries; username/password auth is supported, identity-token-only helpers are not):

```bash
kubectl -n <template-namespace> create secret docker-registry sandbox-registry-credentials \
  --docker-server=registry.example.com \
  --docker-username="$REGISTRY_USER" \
  --docker-password="$REGISTRY_PASSWORD"
```

2. Reference the Secret in the Lifecycle Server's `config.toml` (this build Secret is used only by template build Jobs and is never mounted into user sandboxes):

```toml
[kubernetes]
template_oci_publish_secret = "sandbox-registry-credentials"
```
### Per-create environment variables

The Python (async/sync), JavaScript/TypeScript, Go, Kotlin, and C# SDK template-create APIs accept optional environment variables for new commands and sessions:

```python
from datetime import timedelta
from opensandbox import Sandbox

sandbox = await Sandbox.create_from_template(
    "<template-id>",
    timeout=timedelta(minutes=30),
    env={"APP_ENV": "production"},
    extensions={"bootstrap.execd.runtime-init": "enable"},
)
```

Near-end `runtime-init` is opt-in via `extensions["bootstrap.execd.runtime-init"] = "enable"` (omit to disable). It is required when passing `env` to a template or snapshot create or when restoring an authenticated fast-sandbox snapshot; without it, unauthenticated template creates and snapshot restores skip `runtime-init` and pool capability checks. When enabled, the selected pool must declare a `runtime-init` handler on `sandbox.data-plane-ready` and the template guest must support `/internal/init`. For templates, the binding follows egress, uses `entrypointPolicy: "keep"` and `preserveRuntimeState: false`, and sends `envs: request.env or {}`. Missing or unknown pool capability, including after a pool-read RBAC `403`, returns HTTP 400. The SDK forwards the server error rather than checking pool capabilities itself.

With `[execd].auth_signing_key_file` configured on the server, each template or snapshot create with `runtime-init` enabled mints and binds a distinct execd token, including creates without env; without signing, the binding omits token fields. The endpoint response for port 44772 includes `X-EXECD-ACCESS-TOKEN` for SDK authentication when signing is configured; pause/resume retains the same token without reinitialization. Keep old signing keys until all sandboxes using them have terminated. Server proxy access to execd is not supported with this configuration.

New Full and RootfsOnly snapshots record the source's declared runtime env and authentication requirement. With `runtime-init` enabled, restoring either snapshot binds the new sandbox ID after egress, inherits the recorded runtime env with caller-supplied overrides, and uses `keep` / `preserveRuntimeState: true` without an additional entrypoint launch. RootfsOnly cold-boots its captured startup configuration; overrides apply only to new execd commands/sessions. Source sandbox deletion does not prevent restore. Captured runtime env `{}` is known-empty and allows identity-only initialization without overrides or signing. Restoring an authenticated source without server signing configuration returns HTTP 503 rather than disabling authentication.

A Full restore without `runtime-init` keeps the runtime env in memory. Keep the original source snapshot for as long as you may take Full snapshots of that restored sandbox. Each capture reads the original record, even after a successful capture. Deleting it prevents further Full captures of that sandbox.

If the source record exists but its runtime env is unknown, the new Full snapshot also records an unknown env. You can restore it without `runtime-init` if authentication is disabled. Restoring it with `runtime-init` returns HTTP 400. To obtain a snapshot with a known env, capture a sandbox created with the intended `runtime-init` binding.

Sandboxes restored before the server began recording the source snapshot ID lack that marker. Without a `runtime-init` binding, they look like fresh sandboxes with an empty env. Capturing one and restoring it with `runtime-init` can clear the in-memory env. Restore the original snapshot again after upgrading before taking further Full snapshots.

Keep the guest's `EXECD_INIT_AUTH=false` for the current near-end handler: ordinary execd APIs are token-protected after binding, but authenticated initialization retries and interrupted-init recovery are separate follow-up work. Do not bake a shared access token into the template, and keep `/internal/init` blocked at external ingress.

The prewarmed entrypoint is not restarted, and existing processes and restored old sessions retain their original environment and identity. The supplied values and `OPENSANDBOX_ID` derived from the new sandbox binding apply only to new standard `/command` and bash/PTY `/session` invocations started by execd (not `bwrap` isolated sessions, which read from the execd process environment via `os.Environ()` / `os.LookupEnv`). Template initialization resets old sessions; snapshot initialization preserves them. Ordinary image creation and pause/resume are unchanged. Null values, `=` in keys, NUL characters in keys or values, reserved execd variable names, invalid keys, and runtime-init payloads exceeding 64 KiB are rejected by the server. See [template runtime initialization](/architecture/fast-sandbox/templates) for the runtime contract.
