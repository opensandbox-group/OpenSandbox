---
title: Docker PVC Volume
description: Mount Docker named volumes into sandboxes using the runtime-neutral pvc volume backend.
---

# Docker PVC (Named Volume) Mount Example

OpenSandbox's `pvc` volume backend is runtime-neutral: on Kubernetes it mounts a `PersistentVolumeClaim`, while on the **Docker runtime** `pvc.claimName` mounts a **Docker named volume** — letting sandboxes persist and share files without exposing raw host directory paths or modifying `storage.allowed_host_paths`.

## Host Bind Mounts vs. Named Volumes (`pvc`) on Docker

| Aspect | `host` Backend | `pvc` Backend (Docker Named Volume) |
|---|---|---|
| **Host isolation** | Exposes explicit host filesystem paths | Managed under Docker's volume root; no host paths exposed |
| **Server allowlist** | Requires `storage.allowed_host_paths` | Works out of the box |
| **Portability** | Coupled to host directory layout | Same API payload runs on Docker and [Kubernetes PVCs](/examples/kubernetes-pvc-volume-mount) |

*(Note: `mountPath` must be a unique, normalized non-root POSIX path without `:` and must not collide with internal runtime mounts.)*

## Run the Example

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

In another terminal (the script automatically creates and seeds `opensandbox-pvc-demo`, then verifies read-write, read-only, cross-sandbox sharing, and `subPath` mounts):

```shell
uv run python examples/docker-pvc-volume-mount/main.py

# Clean up the demo named volume afterward:
docker volume rm opensandbox-pvc-demo
```

## SDK Usage

For a Docker `local` volume backed by a bind mount, use Docker Engine API 1.45 or later and create the `subPath` directory in the backing storage before starting the sandbox. Docker mounts the volume first and resolves the subdirectory within it.

::: code-group

```python [Python]
from opensandbox import Sandbox
from opensandbox.models.sandboxes import PVC, Volume

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    volumes=[
        Volume(
            name="my-data",
            pvc=PVC(claimName="my-named-volume"),
            mountPath="/mnt/data",
            readOnly=False,
            subPath="datasets/train",  # optional (requires Docker `local` volume driver)
        ),
    ],
)
```

```ts [JavaScript / TypeScript]
import { Sandbox } from "@alibaba-group/opensandbox";

const sandbox = await Sandbox.create({
  image: "ubuntu:24.04",
  volumes: [
    {
      name: "my-data",
      pvc: { claimName: "my-named-volume" },
      mountPath: "/mnt/data",
      readOnly: false,
      subPath: "datasets/train",
    },
  ],
});
```

```java [Kotlin / Java]
Volume volume = Volume.builder()
    .name("my-data")
    .pvc(PVC.of("my-named-volume"))
    .mountPath("/mnt/data")
    .readOnly(false)
    .subPath("datasets/train")
    .build();

Sandbox sandbox = Sandbox.builder().image("ubuntu:24.04").volume(volume).build();
```

:::

## References

- [Kubernetes PVC Volume Mount Example](/examples/kubernetes-pvc-volume-mount)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/docker-pvc-volume-mount)
