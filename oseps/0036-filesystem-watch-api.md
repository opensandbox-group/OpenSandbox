---
title: Filesystem Watch API
authors:
  - "@acodercat"
creation-date: 2026-12-03
last-updated: 2026-12-26
status: implementing
---

# OSEP-0036: Filesystem Watch API

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Requirements](#requirements)
- [Proposal](#proposal)
  - [Notes/Constraints/Caveats](#notesconstraintscaveats)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
- [Test Plan](#test-plan)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed](#infrastructure-needed)
- [Upgrade & Migration Strategy](#upgrade--migration-strategy)
<!-- /toc -->

## Summary

Add a streaming execd endpoint, `GET /files/watch`, that reports changes under a directory inside the sandbox: entries created, written, removed, renamed, or having their metadata changed. Events arrive over the JSON event stream execd already uses for command output, and every SDK gets a `watch` method on its filesystem service. The first version targets Linux execd on the ordinary and identity-scoped filesystem routes; isolated sessions and non-Linux hosts are left for follow-ups.

## Motivation

Today a client can only find out what changed in a sandbox by polling: list or search a directory, compare it with the previous result, repeat. That is slow, costly on large trees, and misses short-lived files entirely. Agent workloads hit this constantly:

- After running a build, a test or a generated script, the agent wants to know which files appeared or changed, without guessing paths or rescanning the workspace.
- Editors, previews and sync tools on the client side want to mirror a workspace and react when a file changes (hot reload, re-render an output, re-index a repo).
- Long-running processes write results or progress files whose names aren't known in advance.

OSEP-0027 (optional E2B compatibility) lists filesystem watchers among the capabilities that stay unsupported "until that feature is separately designed and tested". This proposal is that design, so E2B-style directory watch workflows have something to map to.

### Goals

- A single, documented execd endpoint that streams filesystem change events for one directory, optionally recursive.
- Event types that cover the common cases and map cleanly to what other sandbox products expose: `create`, `write`, `remove`, `rename`, `chmod`, plus an explicit `overflow` signal when events were lost.
- The same access rules as the existing filesystem routes: the access token, and Linux DAC for `/v1/filesystem/{uid}/{gid}` callers.
- Bounded resource use, both per stream and across all streams, without starving the workload's own inotify budget.
- SDK support in Python, JavaScript, Go, Kotlin and C# with the cancellation idioms each language already uses for streams.

### Non-Goals

- Watching through an isolated session's view (`/v1/isolated/session/{id}/...`); see Notes.
- Windows and macOS execd. The routes return 501 there in this version.
- Reporting changes made outside the sandbox's kernel, such as another node writing to a shared network or object-store-backed volume.
- Resumable streams (`Last-Event-ID`) or server-side history. A client that reconnects rescans what it cares about.
- File contents or diffs in events, and "write finished" semantics. Clients fetch content with the existing download API.

## Requirements

- Every change event must describe a change that happened, at the path where it happened. The same change may occasionally be reported twice (see Recursion), but never one that didn't happen. Losing events is allowed only if the stream says so with `overflow`; a stream that can no longer keep that promise ends with an `error` event. One exception is inherent to inotify and is documented rather than signaled: inside a directory that appears after the watch started, changes made before execd has added its watch are reported only as the state the scan finds (see Recursion).
- A watch must not reveal entries the caller couldn't list with the existing filesystem API. On identity routes this follows from running the watcher with the caller's uid/gid, plus a recheck when a watched directory's permissions change (see Watcher).
- execd's internal staging files (`.osb-staging-*`, `.osb-upload-*`) must not appear in events, matching how listings and search already hide them.
- The stream must keep the connection alive well below the 30 s minimum read timeout the Python and Kotlin SDKs apply between bytes.
- Starting a watch on a path that doesn't exist, isn't a directory, or is a symlink must fail with a JSON error before the stream starts, as `/directories/list` does.
- No new privileged capability is required in the sandbox.

## Proposal

```http
GET /files/watch?path=/workspace&recursive=true HTTP/1.1
X-EXECD-ACCESS-TOKEN: ...

HTTP/1.1 200 OK
Content-Type: text/event-stream

{"type":"init","path":"/workspace","recursive":true,"timestamp":1764748800000}

{"type":"create","path":"/workspace/out/report.json","is_dir":false,"timestamp":1764748801234}

{"type":"write","path":"/workspace/out/report.json","is_dir":false,"timestamp":1764748801240}

{"type":"ping","text":"pong","timestamp":1764748804000}

{"type":"rename","path":"/workspace/a.txt","new_path":"/workspace/b.txt","is_dir":false,"timestamp":1764748805001}
```

The server resolves and checks `path` the way `/directories/list` does, then arms an inotify watcher. The first event is `init`, so a client knows the watch is live before it triggers any work. Events then follow as they happen, with the existing 3 s `ping` in between. The stream ends when the client disconnects, when the watched directory itself goes away (removed, moved, or its filesystem unmounted), when `POST /internal/init` moves the sandbox to a new allocation or rotates its access token, or when execd shuts down.

The same handler is mounted under `/v1/filesystem/{uid}/{gid}/files/watch`. That prefix runs each request in a worker process with the caller's credentials and streams the response back through a reverse proxy, so the watch only sees directories that user can read. For a watch, that worker lives as long as the stream.

SDK shape (Python shown; the other languages follow their existing stream patterns):

```python
async with sandbox.files.watch("/workspace", recursive=True) as events:
    async for event in events:
        if event.type == "overflow":
            await rescan()
        else:
            print(event.type, event.path)
```

### Notes/Constraints/Caveats

- **Isolated sessions.** Overlay-mode sessions see a kernel overlay that exists only inside the session's namespace. From execd's side only the upper directory and the lower (original) paths are visible, a tmpfs upper has no host path at all, and deleting a lower-only file shows up as a whiteout. Bind-mode sessions have no overlay and would be easier, but serving one session type and not the other would be confusing. Both are left to a follow-up; the isolated routes get no `watch` endpoint in this version.
- **Renames.** inotify reports a rename as two events linked by a cookie, normally queued back to back. execd pairs them: a move within the watched tree becomes one `rename` event with `path` and `new_path`. A move out of the tree becomes `rename` with no `new_path`; a move into the tree becomes `create`. Both halves are queued by the same `rename(2)` call, but other events can land between them, so an `IN_MOVED_FROM` without its match is held, together with every event read after it so order is kept, until the matching cookie arrives or the kernel queue has been read empty (`FIONREAD` returns 0) at least 10 ms after it was read. Only then is it reported as a move out. If pairing still fails, as after an overflow, the move is reported as a `rename` out followed by a `create`: less precise, but both describe changes that happened.
- **How existing writers show up.** Uploads normally write a hidden staging file and rename it over the target, so with staging names filtered out they appear as `create` on the target. The upload fallback for non-writable directories and `/files/replace` write in place, so they appear as `write`. Clients that only care about content should treat `create` and `write` alike.
- **`write` is not "done".** `write` comes from `IN_MODIFY` and can arrive while the writer is still writing. Clients that need the final content should read after the stream goes quiet for that path, or after the command that wrote it has finished.
- **`chmod` covers all metadata.** It comes from `IN_ATTRIB`, which fires on mode, owner, timestamp (`touch`) and link-count changes, not only `chmod(2)`.
- **Kernel scope.** inotify reports changes made through the same kernel: processes in the sandbox and execd itself. It does not see writes from other nodes to a shared network filesystem. Under gVisor it is expected to see changes made inside the sandbox but not changes made to a host-backed mount from outside; the test plan confirms this per runtime and the docs will say what was found.
- **Auto-pause.** OSEP-0024 does not count open streams as activity, so a watch alone does not keep a Fast Sandbox running. When the sandbox pauses the stream ends; after resume the client reconnects and rescans.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| A recursive watch on a large tree exhausts the kernel's per-user inotify budget (`max_user_watches`, and `max_user_instances` at one instance per stream), which the workload's own tools (editors, dev servers) also use | A per-stream cap and a global cap on watched directories across all streams (see Configuration). Hitting either, or the kernel's `ENOSPC`, fails with 503 before the stream starts, or ends the stream with an `error` event if it happens later. |
| Many concurrent watches pin execd memory or, on identity routes, one worker process each | A global stream cap enforced by the parent execd process, so it also counts identity-route streams; further requests get 429. |
| A slow client causes unbounded buffering | A bounded per-stream queue. When it is full, change events are dropped and one `overflow` is sent once there is room. Kernel `IN_Q_OVERFLOW` maps to the same event. Events that end the stream are never dropped. |
| Event storms from tight write loops | `write` events are merged only while they wait in the queue: if the newest queued event is a `write` for the same path, the new one is folded into it. Nothing is delayed by a timer and order across paths is unchanged. |
| A watch leaks information across users | Identity routes run the watcher with the caller's uid/gid, so the kernel refuses watches on unreadable directories, and a watched directory whose permissions change is rechecked and dropped if access is gone. The root routes keep today's semantics: they can already list any directory execd can read. |
| A watch outlives a re-allocation or token rotation and keeps streaming to a caller the new binding wouldn't admit | Streams are tied to the binding they were admitted under and end when `POST /internal/init` changes the allocation or the access token hash, using the same check as `/metrics/watch` (see Runtime binding changes). |
| Open watches delay execd shutdown | Watch streams are tied to a server-level context that is cancelled when shutdown starts, so they end promptly instead of waiting for the shutdown timeout. |

## Design Details

**Endpoint.** `GET /files/watch` and `GET /v1/filesystem/{uid}/{gid}/files/watch`.

| Query parameter | Type | Default | Meaning |
|---|---|---|---|
| `path` | string | required | Directory to watch. Expanded with `pathutil.ExpandAbsPath` and checked with `Lstat`, like `/directories/list`; a symlink root is rejected. |
| `recursive` | bool | `false` | Watch subdirectories too. Symlinks to directories are not followed. |
| `events` | comma-separated list | all | Deliver only some of `create,write,remove,rename,chmod`. This filters delivery only; execd still tracks every event it needs to keep the watch correct. `init`, `ping`, `overflow`, `error` and the event that ends the stream (`remove` or `rename` of the root) are always sent. |

Errors before the stream starts are ordinary JSON `ErrorResponse`s, mapped the way `/directories/list` maps them: 400 for a missing path, a non-directory, a symlink root or an invalid `events` value; 404 when the path doesn't exist; 500 for other access errors. On top of that: 429 when the stream cap is reached, 503 when a watch cap or the kernel's watch budget is exhausted, and 501 on non-Linux execd or when the endpoint is disabled.

**Event schema.** A new `FilesystemWatchEvent` in `specs/execd-api.yaml`:

| Field | Type | Present on | Notes |
|---|---|---|---|
| `type` | string | all | `init`, `create`, `write`, `remove`, `rename`, `chmod`, `overflow`, `error`, `ping` |
| `path` | string | change events, `init` | Absolute, cleaned path inside the sandbox |
| `new_path` | string | `rename` within the tree | Destination of the rename |
| `is_dir` | bool | change events | From `IN_ISDIR` |
| `recursive` | bool | `init` | Echo of the request |
| `error` | string | `error` | Reason; the stream ends after it |
| `text` | string | `ping` | `"pong"`, as sent by the existing ping helper |
| `timestamp` | int64 | all | Unix milliseconds when execd read the event (inotify carries no time), as in `ServerStreamEvent` |

Clients must ignore unknown event types and fields, as the spec already asks of isolated-run streams, so new types can be added later.

**Framing.** The same framing as the existing streams: each event is one JSON object followed by a blank line, with the existing SSE headers, a flush per event, lazy header commit (so pre-stream failures can still be JSON errors), the 3 s ping, and disconnect detection through the request context. Watch events are not logged one by one at info level, unlike command output, so a busy tree doesn't flood execd's log.

**Watcher.** A new Linux-only package, `pkg/watch`, built directly on `golang.org/x/sys/unix` inotify (already a dependency of execd). It owns:

- A map from watch descriptor to directory path, so every event is reported at its current path.
- Rename pairing by cookie. When a directory moves within the tree, the paths of all watch descriptors under it are rewritten. When it moves out, the watches under it are removed.
- Recursion. New directories get a watch as soon as their `create` (or moved-in `create`) is seen; then the directory is scanned, recursively for a directory that was moved in, and a `create` is emitted for each entry already present, with watches added for the subdirectories found. The scan runs on the event loop, so no synthetic event can overtake a later real one. A scanned entry may also get a real `create` if it raced with the watch being added; clients should tolerate duplicate `create`s. The reverse gap can't be closed: an entry created and removed inside a new directory before its watch is added is never seen by inotify or by the scan, and no `overflow` is sent for it because nothing was dropped. Every recursive inotify watcher has this window; clients that must see short-lived files should watch the directory they are written to before the work starts.
- Overflow recovery. On queue or kernel overflow in recursive mode, the watch set is reconciled with the tree before `overflow` is delivered. The rescan calls `inotify_add_watch` on every directory it finds, which returns the existing descriptor for an inode already watched; those descriptors get their current path, and any descriptor the rescan didn't return (a directory moved out or removed while events were lost) is removed with `inotify_rm_watch`. Later events are then complete and reported at current paths.
- Permission changes. On identity routes, an `IN_ATTRIB` on a watched directory makes the worker recheck read and search access to it with `faccessat` under its own credentials. If access is gone, the watches on that directory and below it are removed and `overflow` is sent, since later changes there will no longer be reported (a client rescan finds the directory unreadable, as a listing would); if it is the root, the stream ends with `error`. As with an open directory handle, a permission change on an ancestor above the root is not seen by the watch; it takes effect on the next request.
- End of stream. `IN_DELETE_SELF` on the root sends `remove` for the root; `IN_MOVE_SELF` on the root sends `rename` for the root; `IN_UNMOUNT` or `IN_IGNORED` on the root sends `error`. The stream then ends.
- Staging-name filtering, using the same `isAnyStagingName` helper as listings and search, and the queue and caps described above.

The controller only turns those events into stream events and applies the `events` filter.

**Identity routes.** The parent execd process admits the request before starting the worker and passes the effective per-stream limits to the worker on its command line, because the worker runs with a cleared environment and doesn't read execd's flags. The parent can't see how many directories a worker is watching, so a recursive identity-route stream reserves its full per-stream limit from the global directory budget for as long as it runs. A non-recursive one watches only its root, so it reserves 1 and passes 1 to the worker as its directory limit; with the defaults, non-recursive identity watches then run into the stream cap, not the directory budget. Streams on the root routes are charged for the directories they actually watch. The worker lives until the stream ends.

**Runtime binding changes.** The access token is checked only when a request starts, but a watch can outlive a `POST /internal/init` that hands the sandbox to a new allocation or rotates its access token. The parent execd process keeps the binding snapshot it admitted the stream under and ends the stream as soon as the current binding fails the check `/metrics/watch` applies before each frame: a different allocation, or a different access token hash. A renewal of the same allocation with the same credentials keeps the stream. So that this doesn't wait for the next event, the `binding` package gains a change notification that `Apply` fires; the root routes then send `error` and end, and identity routes cancel the proxied request, which stops the worker and closes the stream.

**Configuration.** Following execd's `EXECD_<NAME>` env and kebab-case flag convention in `pkg/flag`:

| Env | Flag | Default | Meaning |
|---|---|---|---|
| `EXECD_WATCH_MAX_STREAMS` | `--watch-max-streams` | 16 | Concurrent watch streams across all routes. 0 disables the endpoint. |
| `EXECD_WATCH_MAX_DIRECTORIES` | `--watch-max-directories` | 4096 | Watched directories per stream. |
| `EXECD_WATCH_MAX_TOTAL_DIRECTORIES` | `--watch-max-total-directories` | 16384 | Watched directories across all streams, kept well under the common `max_user_watches` defaults so the workload keeps its own budget. |
| `EXECD_WATCH_QUEUE_SIZE` | `--watch-queue-size` | 4096 | Buffered events per stream before `overflow`. |

**SDKs.** Each SDK adds a method on its filesystem service, and on the identity-scoped variant (`files_with_identity`, `FilesWithIdentity` and so on), using the stream parser it already has. The Kotlin shape follows the SDK's blocking, Java-friendly style rather than coroutines:

| SDK | API | Cancellation |
|---|---|---|
| Python | `files.watch(path, *, recursive=False, events=None)` returning an async iterator and context manager; the sync variant returns an iterator | leaving the context / `close()` |
| JavaScript | `files.watch(path, { recursive, events, signal })` returning `AsyncIterable<FilesystemEvent>` | `AbortSignal` |
| Go | `Sandbox.WatchFiles(ctx, path, WatchOptions, handler func(FilesystemEvent) error) error` | `ctx` |
| Kotlin | `files.watch(path, options, handler: OutputHandler<FilesystemEvent>): FilesystemWatch`, returning once `init` arrives and delivering events on a background thread | `FilesystemWatch.close()` (`AutoCloseable`) |
| C# | `Files.WatchAsync(path, options, CancellationToken)` returning `IAsyncEnumerable<FilesystemEvent>` | `CancellationToken` |

The initial request is an idempotent GET with nothing delivered yet, so SDKs may apply their normal transport retry (OSEP-0017) and the wake retry (OSEP-0024) until `init` arrives. After `init` they never reconnect on their own, because a silent reconnect would hide the gap; they surface the end of the stream and leave rescanning to the caller.

**Rollout.**

1. Spec, `pkg/watch`, both routes, configuration and docs in execd.
2. Go and Python SDKs.
3. JavaScript, Kotlin and C# SDKs.
4. Optional follow-ups, each with its own design: isolated sessions, macOS/Windows backends, an E2B compatibility mapping under OSEP-0027.

## Test Plan

| Area | Cases |
|---|---|
| `pkg/watch` unit tests (Linux) | Each event type for files and directories, with `is_dir`; rename within, out of and into the tree; a rename whose halves are separated by unrelated events still paired, with order kept; a directory moved within the tree, then a file written in its subdirectory, reported at the new path; a directory moved out, with no later events from it; recursion picking up a new subdirectory and files created in it before its watch was added; staging-name filtering for a staged upload; queue merging of `write`; queue and kernel overflow each producing one `overflow` and leaving recursion complete, including a directory moved out during the overflow whose watch is removed; per-stream, global and `ENOSPC` limits; the root removed, moved and unmounted each ending the stream with the documented event. |
| Controller tests | Pre-stream errors (missing, not a directory, symlink root, bad `events`, caps) return JSON with the documented status; `init` is the first event; pings arrive at the interval; an `events` filter does not stop subdirectory tracking; client disconnect and execd shutdown both release the watcher and the stream slot promptly; `POST /internal/init` with a new allocation or a rotated token ends an open stream with `error`, while a renewal with the same credentials keeps it. |
| Identity routes | Watching a directory the given uid can't read fails before the stream starts; events for a readable directory arrive through the worker; a watched subdirectory chmodded away from the uid is dropped with `overflow`, and the root chmodded away ends the stream with `error`; identity streams count against the parent's stream cap; a recursive one reserves its per-stream limit from the global budget and a non-recursive one reserves 1, so with the defaults a fifth non-recursive identity watch still starts; a binding change stops the worker and closes the stream; the worker exits when the client disconnects. |
| Runtimes | Run the controller and SDK e2e tests on runc, gVisor and Kata where CI has them, and inside a Fast Sandbox guest; record which runtimes see changes on host-backed volumes. |
| SDKs | Parsing of every event type and of unknown types; cancellation releases the HTTP connection; `overflow` is surfaced, not swallowed; no retry after `init`; an e2e test per SDK that starts a watch, writes a file through the files API and receives the event. |

## Drawbacks

- Another long-lived connection type for execd and for gateways in front of it, with its own limits to tune.
- inotify semantics leak through: `write` before the writer is done, `chmod` for any metadata change, duplicate `create`s after recursion. The API documents them rather than hiding them, which puts some burden on clients.
- Each identity-route watch holds a worker process for its lifetime.
- The watcher is a careful piece of Linux-specific code (rename pairing, path rewriting, overflow recovery) that execd has to own.

## Alternatives

- **Client-side polling** with `/directories/list` or `/files/search`. Works everywhere today, but costs a full scan per poll, misses short-lived files and gives no ordering. It stays the fallback for unsupported platforms.
- **fsnotify.** Already used by nodeagent and portable. But its inotify backend reports the two halves of a rename separately without the cookie, drops `IN_ISDIR`, and only removes the moved directory's own watch on `IN_MOVE_SELF`. Those are exactly what correct recursive watching needs, so execd would end up working around it. Using inotify directly keeps that logic in one place; a portable backend can be added behind `pkg/watch` later.
- **fanotify.** Can watch whole mounts and report the acting process, but needs `CAP_SYS_ADMIN`, which execd does not and should not require.
- **WebSocket instead of the JSON event stream.** Would allow changing the watch set on an open connection, but every SDK and gateway already handles the event stream, and a watch is one-directional.
- **A `changes since` endpoint** based on an mtime snapshot. Avoids long-lived connections but scales with tree size on every call and still misses intermediate states.

## Infrastructure Needed

None beyond CI jobs that already run execd tests on Linux. The runtime matrix in the test plan reuses the existing secure-runtime and Fast Sandbox test environments.

## Upgrade & Migration Strategy

The change is additive: new routes, a new schema and new SDK methods. Older execd returns 404 for `/files/watch`; SDKs report that as "watch not supported by this execd" so callers can fall back to polling. No existing behavior changes, and operators can disable the endpoint with `EXECD_WATCH_MAX_STREAMS=0`.
