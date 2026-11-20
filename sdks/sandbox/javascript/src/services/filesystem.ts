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

import type { SearchFilesResponse } from "../models/filesystem.js";
import type {
  ContentReplaceEntry,
  ContentReplaceResult,
  DirectoryListEntry,
  FileInfo,
  FilesystemEvent,
  MoveEntry,
  ReadBytesResponse,
  ReadBytesStream,
  SearchEntry,
  SetPermissionEntry,
  WatchOptions,
  WriteEntry,
} from "../models/filesystem.js";

/**
 * High-level filesystem facade (JS-friendly).
 *
 * This interface provides a convenience layer over the underlying execd filesystem API:
 * it offers common operations (read/write/search/move/delete) and supports streaming I/O for large files.
 */
export interface SandboxFiles {
  withIdentity?(uid: number, gid: number): SandboxFiles;
  getFileInfo(paths: string[], opts?: { literal?: boolean; follow?: boolean }): Promise<Record<string, FileInfo>>;
  search(entry: SearchEntry): Promise<SearchFilesResponse>;
  listDirectory(entry: DirectoryListEntry): Promise<FileInfo[]>;

  createDirectories(entries: Pick<WriteEntry, "path" | "mode" | "owner" | "group">[]): Promise<void>;
  deleteDirectories(paths: string[]): Promise<void>;

  writeFiles(entries: WriteEntry[]): Promise<void>;
  readFile(path: string, opts?: { encoding?: string; range?: string; offset?: number; limit?: number; literal?: boolean }): Promise<string>;
  readBytes(path: string, opts?: { range?: string; offset?: number; limit?: number; literal?: boolean }): Promise<Uint8Array>;
  readBytesDetailed?(path: string, opts?: { range?: string; offset?: number; limit?: number; literal?: boolean }): Promise<ReadBytesResponse<Uint8Array>>;
  readBytesStream(path: string, opts?: { range?: string; offset?: number; limit?: number; literal?: boolean }): AsyncIterable<Uint8Array>;
  readBytesStreamDetailed?(path: string, opts?: { range?: string; offset?: number; limit?: number; literal?: boolean }): Promise<ReadBytesResponse<ReadBytesStream>>;

  deleteFiles(paths: string[]): Promise<void>;
  moveFiles(entries: MoveEntry[]): Promise<void>;
  replaceContents(entries: ContentReplaceEntry[]): Promise<void>;
  replaceContentsDetailed(entries: ContentReplaceEntry[]): Promise<ContentReplaceResult[]>;
  setPermissions(entries: SetPermissionEntry[]): Promise<void>;

  /**
   * Watches the directory at `path`, yielding its changes as they happen,
   * starting with `init` once the watch is live.
   *
   * Iteration ends after the event that removes or moves the directory
   * itself. Otherwise it throws a `SandboxException`: with code
   * `FILESYSTEM_WATCH_FAILED` after an `error` event, or
   * `FILESYSTEM_WATCH_INTERRUPTED` when the stream stops without execd ending
   * it, while the directory may still be changing. A watch is never resumed,
   * since events in the gap would be lost unseen: rescan and watch again.
   * A failure to open the watch, such as a refused connection or an error
   * response from execd, is thrown as other calls throw it.
   *
   * Stop watching with `break` or `opts.signal`.
   */
  watch?(path: string, opts?: WatchOptions): AsyncIterable<FilesystemEvent>;
}
