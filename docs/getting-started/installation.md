---
title: Installation
description: Install the OpenSandbox server, language SDKs, CLI, and MCP server.
---

# Installation

## Lifecycle Server

The OpenSandbox lifecycle server manages sandbox creation, state transitions, and expiration across Docker and Kubernetes runtimes.

::: code-group

```bash [uv]
uv tool install opensandbox-server
```

```bash [pip]
pip install opensandbox-server
```

:::

**Requirements:**

- Python 3.10+ on Linux, macOS, or Windows (WSL2)
- Docker Engine 20.10+ (for local Docker runtime) or Kubernetes 1.22+ (for cluster deployments)

For production Kubernetes clusters, deploy the containerized server with Helm instead — see [Kubernetes Deployment](/deployment/). For server setup, see [Configuration](/getting-started/configuration).

## Sandbox SDKs

Install the SDK for your application language to manage sandboxes, run commands, transfer files, and expose endpoints.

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

```xml [Kotlin / Java (Maven)]
<dependency>
    <groupId>com.alibaba.opensandbox</groupId>
    <artifactId>sandbox</artifactId>
    <version>{latest_version}</version>
</dependency>
```

```bash [Go]
go get github.com/alibaba/OpenSandbox/sdks/sandbox/go
```

```bash [C# / .NET]
dotnet add package Alibaba.OpenSandbox
```

:::

Replace `{latest_version}` in JVM builds with a published version from the [GitHub releases](https://github.com/opensandbox-group/OpenSandbox/releases) page. Use `sandbox-bom` when combining JVM modules such as `sandbox` and `sandbox-pool-redis`.

See [SDK Overview](/sdks/) and the [capability matrix](/sdks/#capability-coverage) for language-specific guides and feature parity.

## CLI (`osb`)

The `osb` CLI provides interactive terminal access, lifecycle commands, file operations, and diagnostic bundle collection.

::: code-group

```bash [uv]
uv tool install opensandbox-cli
```

```bash [pip]
pip install opensandbox-cli
```

:::

See the [CLI Reference](/cli/) for all commands and configuration options.

## MCP Server

The OpenSandbox MCP server exposes sandbox creation, command execution, and file tools to MCP-compatible agents such as Claude Code and Cursor.

::: code-group

```bash [uv]
uv tool install opensandbox-mcp
```

```bash [pip]
pip install opensandbox-mcp
```

:::

Add the server to your MCP client configuration:

```json
{
  "mcpServers": {
    "opensandbox": {
      "command": "opensandbox-mcp",
      "args": ["--domain", "localhost:8080", "--protocol", "http"]
    }
  }
}
```

See [MCP Server](/sdks/mcp) for authentication and client-specific setup.
