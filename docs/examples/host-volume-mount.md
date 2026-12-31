---
title: Host Volume Mount
description: Mount allowlisted host directories into sandboxes in read-write, read-only, or subPath modes using the OpenSandbox Volume API.
---

# Host Volume Mount Example

Mount host directories into sandbox containers for sharing datasets, model weights, or build outputs across three patterns: **read-write**, **read-only**, and **`subPath` subdirectory** mounts.

## 1. Allowlist Host Paths on the Server

By default, `storage.allowed_host_paths` is `[]`, which **rejects all host bind mounts** (secure-by-default). Add narrow allowed directory prefixes to `~/.sandbox.toml` before starting `opensandbox-server`:

```toml
[storage]
allowed_host_paths = ["/tmp/opensandbox-data", "/data/shared"]
```

```shell
uv pip install opensandbox-server opensandbox
opensandbox-server --config ~/.sandbox.toml
```

## 2. Seed a Test Directory & Run

```shell
mkdir -p /tmp/opensandbox-data/datasets/train
echo "hello-from-host" > /tmp/opensandbox-data/marker.txt
printf "id,value\n1,100\n2,200\n" > /tmp/opensandbox-data/datasets/train/data.csv

HOST_VOLUME_PATH=/tmp/opensandbox-data uv run python examples/host-volume-mount/main.py
```

## SDK Usage

::: code-group

```python [Python]
from opensandbox import Sandbox
from opensandbox.models.sandboxes import Host, Volume

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    volumes=[
        Volume(
            name="my-data",
            host=Host(path="/data/shared"),
            mountPath="/mnt/data",
            readOnly=False,
            subPath="subdir",  # optional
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
      host: { path: "/data/shared" },
      mountPath: "/mnt/data",
      readOnly: false,
      subPath: "subdir",
    },
  ],
});
```

```java [Kotlin / Java]
Volume volume = Volume.builder()
    .name("my-data")
    .host(Host.of("/data/shared"))
    .mountPath("/mnt/data")
    .readOnly(false)
    .build();

Sandbox sandbox = Sandbox.builder().image("ubuntu:24.04").volume(volume).build();
```

:::

## References

- [Configuration — Host Bind Mounts](/getting-started/configuration#host-bind-mounts)
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/host-volume-mount)
