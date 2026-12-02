---
name: opensandbox-sdk
description: Use OpenSandbox language SDKs (Python, JavaScript/TypeScript, Kotlin/Java, Go, C#) to create sandboxes, run commands, manage files, renew/pause/kill, and clean up. Trigger when users want code samples, SDK install commands, ConnectionConfig, or cross-language sandbox workflows.
---

# OpenSandbox SDK usage

Drive sandboxes through the official SDKs. Prefer SDK facades over hand-rolled HTTP. Capability coverage and language quirks live in `docs/sdks/index.md`.

## Install

| Language | Package | Install |
| --- | --- | --- |
| Python | `opensandbox` | `pip install opensandbox` or `uv add opensandbox` |
| JavaScript/TypeScript | `@alibaba-group/opensandbox` | `npm install @alibaba-group/opensandbox` |
| Kotlin/Java | `com.alibaba.opensandbox:sandbox` | Gradle/Maven (see README / docs) |
| Go | `github.com/alibaba/OpenSandbox/sdks/sandbox/go` | `go get github.com/alibaba/OpenSandbox/sdks/sandbox/go` |
| C#/.NET | `Alibaba.OpenSandbox` | `dotnet add package Alibaba.OpenSandbox` |

Code Interpreter packages exist separately under `sdks/code-interpreter/` when the user needs notebook-style `codes.run` flows.

## Connection

Point clients at the control plane with domain / protocol / API key. Local Docker defaults:

- domain: `localhost:8080`
- protocol: `http`
- API key: only when `server.api_key` is set (`OPEN_SANDBOX_API_KEY`)

## Minimal Python workflow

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
        await sandbox.files.write_files([
            WriteEntry(path="/tmp/hello.py", data="print('Hello OpenSandbox!')\n"),
        ])
        execution = await sandbox.commands.run("python /tmp/hello.py")
        for line in execution.logs.stdout:
            print(line.text)
    finally:
        await sandbox.destroy()

asyncio.run(main())
```

Ephemeral run:

```bash
uv run --with opensandbox python quickstart.py
```

## Core operations agents should prefer

1. **Create** with an explicit image and timeout / TTL appropriate to the task.
2. **Write files** then **run commands** (or use Code Interpreter where installed).
3. **Get endpoints** only after the in-sandbox process is listening.
4. **Renew / pause / resume** when lifetime management matters; do not assume renew adds to remaining TTL — check language docs for replace-vs-add semantics where applicable.
5. **Destroy / kill** in `finally` / defer paths so sandboxes do not leak.

## When to switch tools

- Day-to-day terminal ops → `osb` CLI (`sandbox-lifecycle`, `command-execution`, `file-operations` skills)
- MCP-capable agents → `opensandbox-mcp` skill (lifecycle + text files + commands; not full SDK surface)
- Failures / OOM / pending forever → `troubleshoot-sandbox` / `sandbox-troubleshooting`

## Pitfalls

- Timeout units differ by language (Python `timedelta`, Go command timeout in milliseconds, JS/C# often seconds) — follow the language guide under `docs/sdks/`.
- Template-backed sandboxes need an explicit TTL and inherit workload config from the template.
- Do not expose secrets into sandbox env or agent transcripts; use Credential Vault guides when injecting outbound credentials.
