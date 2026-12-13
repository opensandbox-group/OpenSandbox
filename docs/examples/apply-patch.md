---
title: Apply Model Patches
description: Apply Codex-style contextual file patches inside an OpenSandbox container using a custom image.
---

# Apply Model Patches

OpenSandbox's `/files/replace` endpoint performs exact literal string replacement rather than contextual unified/agent patch interpretation. When an agent emits Codex-style multi-hunk patches (adding, updating, moving, or deleting files), bundle the standalone `apply_patch` binary into your sandbox image and invoke it through `sandbox.commands.run()`.

## 1. Build a Sandbox Image with `apply_patch`

Compile `codex-apply-patch` from a pinned commit and copy it into your runtime image (match the builder libc/distro to your target base image):

```dockerfile
FROM rust:alpine AS apply-patch-builder
ARG CODEX_REF=<reviewed-commit>
RUN apk add --no-cache build-base git musl-dev
WORKDIR /src
RUN git clone --depth 1 https://github.com/openai/codex.git . \
    && git fetch --depth 1 origin ${CODEX_REF} \
    && git checkout ${CODEX_REF}
WORKDIR /src/codex-rs
RUN cargo build --release --locked -p codex-apply-patch

FROM opensandbox/execd:release-1.3.0
COPY --from=apply-patch-builder /src/codex-rs/target/release/apply_patch /usr/local/bin/apply_patch
RUN chmod 0755 /usr/local/bin/apply_patch
```

```shell
docker build --build-arg CODEX_REF=<reviewed-commit> -t my-registry/opensandbox-with-patch:1 .
```

## 2. Stage and Apply a Patch via the Python SDK

Write the model's patch payload to a temporary file inside the sandbox (avoiding shell-quoting and argv length limits) and pipe it into `apply_patch`:

```python
import sys
from opensandbox import Sandbox

patch = """*** Begin Patch
*** Update File: /workspace/hello.py
@@
-print("hello")
+print("hello from OpenSandbox")
*** End Patch
"""

sandbox = await Sandbox.create("my-registry/opensandbox-with-patch:1")
try:
    await sandbox.files.write_file("/tmp/change.patch", patch)
    result = await sandbox.commands.run("cd /workspace && apply_patch < /tmp/change.patch")
    print(result.text)
    if result.error or result.exit_code not in (None, 0):
        err_text = "".join(m.text for m in result.logs.stderr)
        raise RuntimeError(f"apply_patch failed ({result.exit_code}): {err_text}")
finally:
    await sandbox.destroy()
```

::: info Operational Notes
- Relative paths inside a patch resolve against the command's working directory (`cd /workspace`).
- Multi-file patches are not atomic: if a later hunk fails, earlier file edits remain on disk — always check exit status before continuing.
:::
