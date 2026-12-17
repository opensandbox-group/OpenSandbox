// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import type { paths as ExecdPaths } from "../api/execd.js";
import { SandboxError, SandboxException } from "../core/exceptions.js";
import type { FilesystemEvent } from "../models/filesystem.js";
import { parseJsonEventStream } from "./sse.js";

type ApiFilesystemEvent =
  ExecdPaths["/files/watch"]["get"]["responses"][200]["content"]["text/event-stream"];

function toFilesystemEvent(raw: ApiFilesystemEvent): FilesystemEvent {
  const event: FilesystemEvent = { type: raw.type, timestamp: raw.timestamp };
  if (raw.path !== undefined) event.path = raw.path;
  if (raw.new_path !== undefined) event.newPath = raw.new_path;
  if (raw.is_dir !== undefined) event.isDir = raw.is_dir;
  if (raw.recursive !== undefined) event.recursive = raw.recursive;
  if (raw.error !== undefined) event.error = raw.error;
  return event;
}

function watchInterrupted(cause?: unknown): SandboxException {
  return new SandboxException({
    message: "Filesystem watch stream ended before execd ended it",
    cause,
    error: new SandboxError(SandboxError.FILESYSTEM_WATCH_INTERRUPTED),
  });
}

/**
 * Yields the events of a watch response and tells how its stream ended.
 *
 * execd ends a watch on its own only with an `error` event, or after the
 * `remove` or `rename` of the watched directory. A stream that stops
 * otherwise was cut off: the connection dropped, or the last event was cut
 * short and could not be parsed.
 */
export async function* readFilesystemEvents(
  res: Response,
  signal?: AbortSignal,
): AsyncIterable<FilesystemEvent> {
  let root: string | undefined;
  let rootGone = false;
  try {
    for await (const raw of parseJsonEventStream<ApiFilesystemEvent>(res, {
      fallbackErrorMessage: "Watch files failed",
      strict: true,
    })) {
      // Aborting does not stop events that were already received.
      signal?.throwIfAborted();
      if (raw.type === "ping") continue;
      const event = toFilesystemEvent(raw);
      if (event.type === "init") {
        root = event.path;
      } else if ((event.type === "remove" || event.type === "rename") && root !== undefined && event.path === root) {
        rootGone = true;
      }
      yield event;
      if (event.type === "error") {
        throw new SandboxException({
          message: `Filesystem watch ended: ${event.error?.trim() ? event.error : "no reason given"}`,
          error: new SandboxError(SandboxError.FILESYSTEM_WATCH_FAILED, event.error),
        });
      }
    }
  } catch (err) {
    if (err instanceof SandboxException || signal?.aborted) throw err;
    // The watch already ended; what broke afterwards loses nothing.
    if (rootGone) return;
    throw watchInterrupted(err);
  }
  signal?.throwIfAborted();
  if (!rootGone) throw watchInterrupted();
}
