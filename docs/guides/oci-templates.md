---
title: Publish Templates to an OCI Registry
description: Build Golden Image templates in an OCI registry and boot Fast Sandbox instances from immutable artifacts.
---

# Publish Templates to an OCI Registry

Golden Image templates pre-bake an OCI container image into a boot-ready **Fast Sandbox (`fsb-`)** artifact (`overlaybd` for OCI registries, or `native` for S3-compatible object storage). When published to an OCI registry, each build produces an immutable digest (`oci://registry.example.com/sandbox/templates@sha256:...`) recorded on the template status, so later rebuilds of the same source tag never mutate existing templates.

## Build and Boot from a Template

Pass a repository-only `oci://` URI (without `:tag` or `@sha256:...`) to `publish` with `format: "overlaybd"` (the default format). Template builds are asynchronous: wait until `status.phase` reaches `Succeeded` before creating sandboxes from the template ID.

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
