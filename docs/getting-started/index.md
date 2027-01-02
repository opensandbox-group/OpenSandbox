---
title: Quick Start
description: Get OpenSandbox running locally in minutes with Docker, multi-language SDKs, and the CLI.
---

# Quick Start

OpenSandbox is a general-purpose sandbox platform for AI applications, providing multi-language SDKs, unified lifecycle and execution APIs, and Docker and Kubernetes runtimes.

## Prerequisites

- **Docker** Engine 20.10+ (for local sandbox execution)
- **Python** 3.10+ and **uv** (recommended) or `pip` (to run the local lifecycle server)

## 1. Start the Local Server

The Docker example leaves `server.api_key` unset. For local testing, run the commands below and type `YES` within 30 seconds when prompted to start without authentication.

For non-interactive startup, set `OPENSANDBOX_SERVER_API_KEY` before launching the server. Set `OPEN_SANDBOX_API_KEY` to the same value in the terminal where you run the SDK or CLI. See [Authentication](/getting-started/configuration#authentication) for other options.

```bash
uvx opensandbox-server init-config ~/.sandbox.toml --example docker
uvx opensandbox-server
```

By default, the server listens on `http://localhost:8080` (`/health` returns `{"status": "healthy"}`).

## 2. Install an SDK

::: code-group

```bash [Python]
pip install opensandbox
```

```bash [JavaScript / TypeScript]
npm install @alibaba-group/opensandbox
```

```kotlin [Kotlin / Java (Gradle)]
dependencies {
    implementation(platform("com.alibaba.opensandbox:sandbox-bom:{latest_version}"))
    implementation("com.alibaba.opensandbox:sandbox")
}
```

```bash [Go]
go get github.com/alibaba/OpenSandbox/sdks/sandbox/go
```

```bash [C#]
dotnet add package Alibaba.OpenSandbox
```

:::

For Maven setup, MCP server installation, and version pinning, see [Installation](/getting-started/installation).

## 3. Create and Use a Sandbox

Create an isolated container, run a command, read and write files, and destroy the sandbox when finished. If `server.api_key` is configured, set `OPEN_SANDBOX_API_KEY` in your environment.

```python
import asyncio
from datetime import timedelta

from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig
from opensandbox.models import WriteEntry


async def main() -> None:
    sandbox = await Sandbox.create(
        "python:3.12",
        timeout=timedelta(minutes=10),
        connection_config=ConnectionConfig(domain="localhost:8080"),
    )
    try:
        execution = await sandbox.commands.run("python -c 'print(1 + 1)'")
        for line in execution.logs.stdout:
            print(line.text)

        await sandbox.files.write_files([
            WriteEntry(path="/tmp/hello.txt", data="Hello World", mode=644)
        ])
        print(await sandbox.files.read_file("/tmp/hello.txt"))
    finally:
        await sandbox.destroy()


if __name__ == "__main__":
    asyncio.run(main())
```

::: info Cleanup
`destroy()` terminates the remote sandbox and closes local client connections. Closing the SDK client alone leaves the sandbox running until its `timeout` expires.
:::

## 4. Try the CLI

You can also manage sandboxes directly from your terminal with `osb`:

```bash
pip install opensandbox-cli

osb config init
osb config set connection.domain localhost:8080
osb config set connection.protocol http

osb sandbox create --image python:3.12 --timeout 30m -o json
osb command run <sandbox-id> -o raw --argv -- python -c "print(1 + 1)"
osb sandbox kill <sandbox-id>
```

## Next Steps

- [Installation](/getting-started/installation) — Install the server, SDKs, CLI, and MCP server
- [Configuration](/getting-started/configuration) — Configure runtimes, authentication, storage, and timeouts
- [SDKs](/sdks/) — Language guides and the [capability matrix](/sdks/#capability-coverage)
- [Guides](/guides/) — Snapshots, templates, Credential Vault, security, and observability
- [Kubernetes Deployment](/deployment/) — Production cluster deployment with Helm
- [Examples](/examples/) — Coding agents, browsers, desktops, and volume integrations
