---
title: Filesystem Watch
description: Stream the changes under a sandbox directory with GET /files/watch, and the limits that bound it.
---

# Filesystem Watch

On Linux, execd can stream the changes under a directory in the sandbox, so a client does not have to poll it. The design is in [OSEP-0036](https://github.com/opensandbox-group/OpenSandbox/blob/main/oseps/0036-filesystem-watch-api.md), and how it fits into execd is described in the [execd architecture page](/architecture/data-plane/execd#watching-for-changes).

## Starting a watch

`GET /files/watch?path=<dir>` streams JSON events in the same framing as command output:

- `create`, `write`, `remove`, and `chmod` for any metadata change;
- `rename`, with `new_path` for a move within the watched tree. A move out of the tree is a `remove`, and a move into it is a `create`.

Add `recursive=true` to watch the subdirectories too, and `events=create,write` to deliver only some kinds of change.

The first event, `init`, says the watch is live, so start the watch before the work whose changes you want to see.

## What a client has to handle

- `overflow` means events were lost, for example because the client read too slowly. Rescan what you care about.
- The stream ends after the watched directory itself is removed or renamed.
- It ends with an `error` event when the watch cannot go on: the directory became unavailable or unreadable, a limit was reached, execd is shutting down, or `POST /internal/init` moved the sandbox to another allocation or rotated its access token.
- A `write` can arrive before the writer has finished, and an entry in a directory that was just created can be reported as created twice.
- Staging files that execd writes for uploads and replacements are never reported.
- The stream does not resume after a disconnect. Reconnect and rescan.

The identity-prefixed routes do not serve watches yet.

## Limits

Watches use the kernel's inotify budget, which the workload's own tools share, so execd limits them:

| Env | Flag | Default | Meaning |
|---|---|---|---|
| `EXECD_WATCH_MAX_STREAMS` | `--watch-max-streams` | 16 | Watch streams open at once; more get `429`. `0` disables the endpoint (`501`). |
| `EXECD_WATCH_MAX_DIRECTORIES` | `--watch-max-directories` | 4096 | Directories one stream watches. |
| `EXECD_WATCH_MAX_TOTAL_DIRECTORIES` | `--watch-max-total-directories` | 16384 | Directories all streams watch together. |
| `EXECD_WATCH_QUEUE_SIZE` | `--watch-queue-size` | 4096 | Events a stream holds for a slow client before reporting `overflow`. |

Reaching a directory limit, or the kernel's, answers `503` when the watch starts and ends the stream with an `error` event later.
