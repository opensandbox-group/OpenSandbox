---
title: Interactive PTY Sessions
description: Create, attach, observe, replay, and take over interactive PTY and pipe shell sessions over WebSockets across all five OpenSandbox SDKs.
---

# Interactive PTY Sessions

Interactive PTY sessions provide full-duplex terminal and pipe shell streaming inside a sandbox over WebSockets (`POST /pty`, `GET /pty/{sessionId}`, `DELETE /pty/{sessionId}`, and `GET /pty/{sessionId}/ws`). Unlike one-shot foreground commands (`commands.run`) or stateless line-oriented Bash sessions (`commands.run_in_session`), PTY sessions allocate a real pseudo-terminal (`TERM=xterm-256color` by default) suitable for interactive TUIs, REPLs, shells, terminal multiplexers, live human-in-the-loop debugging, and read-only session observers.

Available across all five OpenSandbox SDKs: Python (async and sync), JavaScript/TypeScript, Kotlin/Java, Go, and C#/.NET, as well as [`osb terminal`](/cli/) in the CLI.

::: info Platform support
Interactive PTY and pipe sessions are supported on Linux and macOS sandboxes. Windows `execd` instances return HTTP `501 Not Implemented` (`NOT_SUPPORTED`).
:::

## Session lifecycle and roles

A PTY session separates session record allocation from WebSocket attachment so clients can reconnect, replay output, attach concurrent read-only viewers, or transfer interactive ownership cleanly:

1. **Create (`POST /pty`)** allocates a session ID (`201 Created`) with an optional working directory (`cwd`) and optional one-shot shell command (`command`, executed via `-c`). Creating a session does **not** start the child process yet.
2. **Attach holder (`GET /pty/{sessionId}/ws`)** negotiates subprotocol `opensandbox-pty`. Connecting the first holder lazily spawns the underlying shell (`bash --noprofile --norc` when available, falling back to `sh`) and grants exclusive write/control ownership (`send_stdin`, `resize`, `send_signal`).
3. **Observe (`mode=viewer`)** attaches any number of concurrent read-only viewers to an already-running session without disturbing the active holder. Viewer connections receive replay and live output as `replay` (`0x03`) frames carrying byte offsets; mutating frames (`stdin`, `resize`, `signal`) are rejected with `{"type":"error","code":"READ_ONLY",...}`.
4. **Status & Replay (`GET /pty/{sessionId}` + `since`)** returns `{ session_id, running, output_offset }`. Passing `since=<offset>` when connecting replays retained output from `execd`'s bounded ring buffer before streaming live output.
5. **Takeover (`takeover=1`)** lets a new holder evict an existing holder cleanly. The displaced holder receives WebSocket close code `4001` (`TAKEN_OVER`), while a holder connection without `takeover` receives HTTP `409 Conflict` (`ALREADY_CONNECTED`) during the upgrade handshake.
6. **Delete (`DELETE /pty/{sessionId}`)** terminates the session's process group (`SIGHUP` followed by `SIGKILL`) and discards its replay buffer.

## Quick start across SDKs

::: code-group

```python [Python]
from opensandbox.models.pty import PtyOutputFrame

created = await sandbox.pty.create(cwd="/workspace")
try:
    async with sandbox.pty.connect(created.session_id) as conn:
        await conn.resize(120, 40)
        await conn.send_stdin("echo hello-pty && exit\n")
        async for frame in conn:
            if isinstance(frame, PtyOutputFrame):
                print(frame.text, end="")
finally:
    await sandbox.pty.delete(created.session_id)
```

```ts [JavaScript / TypeScript]
const created = await sandbox.pty.create({ cwd: "/workspace" });
try {
  const conn = await sandbox.pty.connect(created.sessionId);
  try {
    await conn.resize(120, 40);
    await conn.sendStdin("echo hello-pty && exit\n");
    for await (const frame of conn) {
      if (frame.type === "stdout" || frame.type === "stderr" || frame.type === "replay") {
        process.stdout.write(frame.text);
      }
    }
  } finally {
    await conn.close();
  }
} finally {
  await sandbox.pty.delete(created.sessionId);
}
```

```go [Go]
created, err := sandbox.CreatePTYSession(ctx, opensandbox.CreatePTYSessionRequest{
    Cwd: "/workspace",
})
if err != nil {
    return err
}
defer sandbox.DeletePTYSession(ctx, created.SessionID)

conn, err := sandbox.ConnectPTYSession(ctx, created.SessionID, nil)
if err != nil {
    return err
}
defer conn.Close()

_ = conn.Resize(ctx, 120, 40)
_ = conn.SendStdinString(ctx, "echo hello-pty && exit\n")
for {
    frame, err := conn.ReadFrame(ctx)
    if errors.Is(err, io.EOF) {
        break
    }
    if err != nil {
        return err
    }
    if frame.Type == opensandbox.PTYFrameStdout || frame.Type == opensandbox.PTYFrameStderr || frame.Type == opensandbox.PTYFrameReplay {
        _, _ = os.Stdout.Write(frame.Data)
    }
}
```

```kotlin [Kotlin]
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.CreatePtySessionRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyFrame

val created = sandbox.pty().create(
    CreatePtySessionRequest.builder().cwd("/workspace").build()
)
try {
    sandbox.pty().connect(created.sessionId).use { conn ->
        conn.resize(120, 40)
        conn.sendStdin("echo hello-pty && exit\n")
        for (frame in conn) {
            if (frame is PtyFrame.Output) {
                print(frame.text())
            }
        }
    }
} finally {
    sandbox.pty().delete(created.sessionId)
}
```

```csharp [C#]
using OpenSandbox.Models;

var created = await sandbox.Pty.CreateAsync(new CreatePtySessionOptions { Cwd = "/workspace" });
try
{
    await using var conn = await sandbox.Pty.ConnectAsync(created.SessionId);
    await conn.ResizeAsync(120, 40);
    await conn.SendStdinAsync("echo hello-pty && exit\n");
    await foreach (var frame in conn.ReadFramesAsync())
    {
        if (frame is PtyOutputFrame output)
        {
            Console.Write(output.GetText());
        }
    }
}
finally
{
    await sandbox.Pty.DeleteAsync(created.SessionId);
}
```

:::

## Connection modes: PTY vs Pipe, Viewer, Replay, and Takeover

| Option | Query parameter | Behavior |
| --- | --- | --- |
| `pty` (`true` default; Go: `PipeMode` `false` default) | `pty=0` when `false` (`PipeMode: true` in Go) | Launches a pseudo-terminal (`stdout` + merged terminal stream, supports `resize`) when `true`, or separate `stdin`/`stdout`/`stderr` OS pipes (`0x01` stdout + `0x02` stderr) when `false`. |
| `mode` (`holder` default) | `mode=viewer` | Attaches as the single read/write `holder` or as a concurrent read-only `viewer` (requires an already-running session, otherwise HTTP `409 VIEWER_REQUIRES_RUNNING_SESSION`). |
| `since` (optional `>= 0`) | `since=<offset>` | Replays retained output starting from byte offset `<offset>` (`0x03` frames carrying 8-byte big-endian signed `int64` offsets) before live output. Query `get_status` / `getStatus` / `GetStatusAsync` to inspect `output_offset`. |
| `takeover` (`false` default) | `takeover=1` when `true` | Evicts any currently attached holder with WebSocket close code `4001` (`TAKEN_OVER`) and promotes the new connection to holder. |

### Reconnecting with replay and holder takeover

::: code-group

```python [Python]
status = await sandbox.pty.get_status(session_id)
async with sandbox.pty.connect(
    session_id,
    since=0,
    takeover=True,
) as conn:
    await conn.ping()
    async for frame in conn:
        ...
```

```ts [JavaScript / TypeScript]
const status = await sandbox.pty.getStatus(sessionId);
const conn = await sandbox.pty.connect(sessionId, {
  since: 0,
  takeover: true,
});
```

```go [Go]
since := int64(0)
status, err := sandbox.GetPTYSessionStatus(ctx, sessionID)
_ = status
conn, err := sandbox.ConnectPTYSession(ctx, sessionID, &opensandbox.PTYConnectOptions{
    Since:    &since,
    Takeover: true,
})
```

```kotlin [Kotlin]
val status = sandbox.pty().getStatus(sessionId)
val options = PtyConnectOptions.builder()
    .since(0L)
    .takeover(true)
    .build()
sandbox.pty().connect(sessionId, options).use { conn ->
    conn.ping()
}
```

```csharp [C#]
var status = await sandbox.Pty.GetStatusAsync(sessionId);
await using var conn = await sandbox.Pty.ConnectAsync(sessionId, new PtyConnectOptions
{
    Since = 0,
    Takeover = true
});
```

:::

## Authentication and browser subprotocol transport

All five SDKs automatically forward endpoint headers (`X-EXECD-ACCESS-TOKEN` and gateway routing headers) on both REST lifecycle requests and the WebSocket upgrade handshake, and attach `OPEN-SANDBOX-API-KEY` only when `useServerProxy` is enabled (stripping sensitive headers on cross-origin redirects).

In browser runtimes where standard `WebSocket` constructors cannot attach custom HTTP headers, the JavaScript/TypeScript SDK automatically encodes `X-EXECD-ACCESS-TOKEN` (when it is unpadded RFC 4648 §5 base64url) using `execd`'s native `Sec-WebSocket-Protocol` bearer entry (`["opensandbox-pty", "base64url.bearer.execd.opensandbox.<token>"]`), while using standard HTTP headers on Node.js (`undici`).

## Wire protocol summary

| Direction | Frame kind | Format |
| --- | --- | --- |
| Client -> Server | Binary stdin | `0x00` + raw UTF-8/binary stdin bytes (holder only) |
| Server -> Client | Binary stdout | `0x01` + raw stdout bytes (holder) |
| Server -> Client | Binary stderr | `0x02` + raw stderr bytes (holder in pipe mode `pty=0`) |
| Server -> Client | Binary replay | `0x03` + 8-byte big-endian `int64` offset + raw bytes (initial holder replay and all viewer output) |
| Client -> Server | JSON control | `{"type":"resize","cols":120,"rows":40}`, `{"type":"signal","signal":"SIGINT"}`, `{"type":"ping"}` |
| Server -> Client | JSON control | `{"type":"connected","session_id":"...","mode":"pty"\|"pipe","role":"holder"\|"viewer"}`, `{"type":"pong","timestamp":...}`, `{"type":"exit","exit_code":0}`, `{"type":"error","code":"...","error":"..."}` |
