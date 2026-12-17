---
title: Docker OSSFS Volume
description: Mount Alibaba Cloud OSS buckets into Docker sandboxes on demand using the OSSFS FUSE volume model.
---

# Docker OSSFS Volume Mount Example

Mount Alibaba Cloud OSS buckets (or specific `subPath` prefixes) into Docker sandboxes on demand using the `ossfs` volume backend.

## Prerequisites

- **Linux Docker host** with FUSE enabled, `ossfs` / `ossfs2` installed, and a writable host mount base (`[storage] ossfs_mount_root = "/mnt/ossfs"` by default; Windows server hosts are not supported).
- An Alibaba Cloud OSS bucket and RAM AccessKey credentials.

## Run the Example

Start `opensandbox-server` on the Linux Docker host, then run:

```bash
uv pip install opensandbox

export SANDBOX_DOMAIN=localhost:8080
export SANDBOX_API_KEY=your-api-key
export OSS_BUCKET=your-bucket
export OSS_ENDPOINT=oss-cn-hangzhou.aliyuncs.com
export OSS_ACCESS_KEY_ID=your-ak
export OSS_ACCESS_KEY_SECRET=your-sk

uv run python examples/docker-ossfs-volume-mount/main.py
```

## SDK Usage

```python
from opensandbox import Sandbox
from opensandbox.models.sandboxes import OSSFS, Volume

sandbox = await Sandbox.create(
    "ubuntu:24.04",
    volumes=[
        Volume(
            name="oss-data",
            ossfs=OSSFS(
                bucket="your-bucket",
                endpoint="oss-cn-hangzhou.aliyuncs.com",
                version="2.0",  # "2.0" (default, ossfs2) or "1.0" (ossfs)
                accessKeyId="your-ak",
                accessKeySecret="your-sk",
            ),
            mountPath="/mnt/data",
            subPath="train",  # optional bucket prefix
            readOnly=False,
        )
    ],
)
```

::: info Mount Behavior
- Buckets/prefixes are mounted on demand under `<ossfs_mount_root>/<bucket>/<subPath?>` and reused across concurrent sandboxes sharing that path.
- Custom `ossfs.options` entries must be passed without leading dashes (e.g. `allow_other`, `umask=0022`); the server encodes them as `-o <opt>` for `1.0` and `--<opt>` config entries for `2.0`.
:::

## References

- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/docker-ossfs-volume-mount)
