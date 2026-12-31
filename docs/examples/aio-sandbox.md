---
title: AIO Sandbox
description: Provision an agent-infra All-in-One (AIO) Sandbox with OpenSandbox and connect via its native SDK.
---

# All-in-One (AIO) Sandbox Example

Provision an [`agent-infra/sandbox`](https://github.com/agent-infra/sandbox) All-in-One container through OpenSandbox, resolve its service port (`8080`), and drive its browser/shell API using `agent-sandbox` (`AioSandboxClient`).

## 1. Pull Image & Start the Local Server

```shell
docker pull ghcr.io/agent-infra/sandbox:latest

uv pip install opensandbox-server
opensandbox-server init-config ~/.sandbox.toml --example docker
opensandbox-server
```

## 2. Run the Example

In a second terminal:

```shell
uv pip install opensandbox "agent-sandbox==0.0.18"
uv run python examples/aio-sandbox/main.py
```

`main.py` creates the sandbox via OpenSandbox, resolves port `8080`, connects `AioSandboxClient` to capture a browser screenshot (`sandbox_screenshot.png`), and cleans up.

![AIO Sandbox screenshot](../public/images/aio-sandbox-screenshot.png)

## References

- [agent-infra/sandbox Repository](https://github.com/agent-infra/sandbox)
- [Implementation Compatibility](/api/implementation-compatibility) — Using custom workload APIs alongside OpenSandbox endpoint resolution
- [Example Source Code](https://github.com/opensandbox-group/OpenSandbox/tree/main/examples/aio-sandbox)
