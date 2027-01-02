---
title: Filesystem Watch
description: Stream the changes under a sandbox directory as they happen, instead of polling it.
---

# Filesystem Watch

A filesystem watch streams the changes under one directory of a sandbox: entries created, written, removed, renamed, or having their metadata changed. Use it to follow what a workload writes, such as build output or files an agent edits, without listing the directory again and again.

Watches run in `execd` on Linux and use inotify, so they see changes made through the sandbox's own kernel. The API is described in [OSEP-0036](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0036-filesystem-watch-api.md) and in [`specs/execd-api.yaml`](https://github.com/opensandbox-group/OpenSandbox/blob/main/specs/execd-api.yaml) (`GET /files/watch`).

## Quick Start

Watch `/workspace` and everything below it:

::: code-group

```python [Python]
from opensandbox.services import WatchFilesystem

files = sandbox.files
assert isinstance(files, WatchFilesystem)  # WatchFilesystemSync for SandboxSync
async with files.watch("/workspace", recursive=True) as events:
    async for event in events:
        print(event.type, event.path, event.new_path)
```

```ts [TypeScript]
for await (const event of sandbox.files.watch!("/workspace", { recursive: true })) {
  console.log(event.type, event.path, event.newPath);
}
```

```java [Java / Kotlin]
try (FilesystemWatch watch = sandbox.files().watch(
        "/workspace",
        WatchOptions.builder().recursive(true).build(),
        event -> System.out.println(event.getType() + " " + event.getPath()))) {
    watch.await();
}
```

```go [Go]
err := sandbox.WatchFiles(ctx, "/workspace", opensandbox.WatchOptions{Recursive: true},
    func(event opensandbox.FilesystemEvent) error {
        fmt.Println(event.Type, event.Path, event.NewPath)
        return nil
    })
```

```csharp [C#]
await foreach (var ev in sandbox.Files.WatchAsync(
    "/workspace", new WatchOptions { Recursive = true }, cancellationToken))
{
    Console.WriteLine($"{ev.Type} {ev.Path}");
}
```

:::

The path is checked before the stream starts: a missing path fails with `404`, and a file or a symbolic link with `400`, as on `GET /directories/list`.

## Events

| Event | Meaning |
|---|---|
| `init` | The watch is live. Always first; changes before it are not reported. |
| `create` | An entry appeared, including one moved into the watched tree. |
| `write` | A file was written. It can arrive while the writer is still writing. |
| `remove` | An entry was removed. |
| `rename` | An entry moved. With `new_path` it moved within the watched tree; without it, out of the tree. |
| `chmod` | Any metadata change, not only the mode. |
| `overflow` | Events were lost. Rescan the parts you care about; the watch goes on. |
| `error` | The watch cannot go on, with the reason in `error`. Always last. |

Change events carry `is_dir`. execd also sends a `ping` every 3 seconds to keep the connection open; the SDKs drop it. Ignore event types and fields you do not know, so newer servers do not break your client.

## How a Watch Ends

A watch ends in one of three ways:

- **The watched directory was removed or moved away.** Its `remove` or `rename` is delivered, then the watch ends normally.
- **execd ended it with an `error` event**, delivered first. This happens when the directory becomes unreadable or a limit is reached. Even a temporary I/O error can end a recursive watch if it prevents execd from listing a directory or watching its subdirectories. On `GET /files/watch` the watch also ends with an `error` when execd shuts down, the sandbox moves to another allocation or its access token rotates. A [watch as another identity](#watching-as-another-identity) is cut off in those cases without an `error` event.
- **The stream was cut off**, for example by a dropped connection. Events may have been lost in between.

| SDK | Directory removed or moved | `error` event | Cut off |
|---|---|---|---|
| Python, TypeScript, C# | The loop ends | `SandboxException` with `FILESYSTEM_WATCH_FAILED` | `SandboxException` with `FILESYSTEM_WATCH_INTERRUPTED` |
| Java / Kotlin | `await()` returns | `await()` throws `SandboxException` with `FILESYSTEM_WATCH_FAILED` | `await()` throws `SandboxException` with `FILESYSTEM_WATCH_INTERRUPTED` |
| Go | `WatchFiles` returns `nil` | `WatchFiles` returns an error naming the reason | `WatchFiles` returns an error matching `opensandbox.ErrWatchInterrupted` |

A watch is never resumed, because the events in the gap would be lost unseen. After a watch fails or is cut off, rescan the directory and watch it again. To stop a watch yourself, leave the loop (TypeScript, C#), call `close()` (Java / Kotlin), return an error from the handler (Go, which returns it), or cancel the context, token or abort signal; a cancellation is reported the way the language usually reports one. In Python, leaving the loop is not enough: leave the watch's `async with` / `with` block or call `aclose()` / `close()` from the task that reads it, or cancel that task. Until then the stream stays open and counts against `EXECD_WATCH_MAX_STREAMS`.

## Options

- **`recursive`** also watches the directories below the path, including ones created later. Symbolic links are not followed. An entry found in a directory that was just created may be reported as `create` twice.
- **`events`** limits delivery to the listed kinds of change, such as `create` and `write`. `init`, `overflow`, `error` and the event that ends the watch are always delivered, and filtering does not stop new subdirectories from being watched.

## Watching as Another Identity

Under `GET /v1/filesystem/{uid}/{gid}/files/watch`, the watch runs with that user's and group's credentials, so it only sees directories they can read. Keep the API credentials in a trusted backend that selects the identity. In each SDK, watch through the client that `files_with_identity` / `filesWithIdentity` / `FilesWithIdentity` returns. In Python, that client is typed as `Filesystem`, so check it with `isinstance(user_files, WatchFilesystem)` (`WatchFilesystemSync` from `opensandbox.sync.services` for `SandboxSync`), as in the quick start. In Go, it exposes watching through the optional `WatchFilesystem` capability:

```go
userFiles, err := sandbox.FilesWithIdentity(1001, 1001)
if err != nil {
    return err
}
if watcher, ok := userFiles.(opensandbox.WatchFilesystem); ok {
    err = watcher.WatchFiles(ctx, "/home/app", opensandbox.WatchOptions{},
        func(event opensandbox.FilesystemEvent) error {
            fmt.Println(event.Type, event.Path)
            return nil
        })
}
```

## execd Configuration

inotify watches come from a kernel budget the workload shares, so execd bounds them:

| Environment variable | Flag | Default | Meaning |
|---|---|---|---|
| `EXECD_WATCH_MAX_STREAMS` | `--watch-max-streams` | `16` | Watch streams open at once, across both routes. `0` disables watching. |
| `EXECD_WATCH_MAX_DIRECTORIES` | `--watch-max-directories` | `4096` | Directories one stream may watch. |
| `EXECD_WATCH_MAX_TOTAL_DIRECTORIES` | `--watch-max-total-directories` | `16384` | Directories all streams may watch together. |
| `EXECD_WATCH_QUEUE_SIZE` | `--watch-queue-size` | `4096` | Events one stream holds for a slow client before reporting `overflow`. |

Opening a watch fails with `429` when too many streams are open, `501` when watching is disabled or execd is not on Linux, and `503` when the directory limit or the kernel's is reached. On the identity route, `503` also means the identity could not be established or its worker failed; execd does not fall back to its own identity. A recursive watch as another identity counts as the full `EXECD_WATCH_MAX_DIRECTORIES` against `EXECD_WATCH_MAX_TOTAL_DIRECTORIES` from the start, so with the defaults at most four fit at once. A limit reached after the watch started ends it with an `error` event instead. An `execd` without watch support answers `404`.

## Limitations

- Only changes made through the sandbox's kernel are seen. Writes from other machines to shared network storage are not reported.
- A `write` does not mean the file is complete; wait for the writer, or act on the next change.
- Changes made inside a new subdirectory before execd starts watching it are reported as what execd finds when it scans that directory, not as the individual changes.
