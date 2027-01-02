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

import type {
  ByteRange,
  ReadBytesResponse,
  ReadBytesStream,
} from "../models/filesystem.js";

function parseHeaderInteger(raw: string | null): number {
  if (raw === null || !/^\d+$/.test(raw)) return -1;
  const value = Number(raw);
  return Number.isSafeInteger(value) ? value : -1;
}

function parseContentRange(raw: string | null): ByteRange | undefined {
  if (raw === null || raw === "") return undefined;

  const invalid: ByteRange = { start: -1, end: -1, total: -1, raw };
  const match = /^bytes\s+(\d+)-(\d+)\/(\d+|\*)$/i.exec(raw);
  if (!match) return invalid;

  const start = parseHeaderInteger(match[1]);
  const end = parseHeaderInteger(match[2]);
  const total = match[3] === "*" ? -1 : parseHeaderInteger(match[3]);
  if (start < 0 || end < start || (total !== -1 && total <= end)) {
    return invalid;
  }
  return { start, end, total, raw };
}

export function createReadBytesResponse<TBody>(
  response: Response,
  body: TBody,
  lineBased: boolean,
): ReadBytesResponse<TBody> {
  const isPartial = response.status === 206;
  const contentRange = isPartial
    ? parseContentRange(response.headers.get("content-range"))
    : undefined;
  const contentLength = parseHeaderInteger(response.headers.get("content-length"));
  const contentEncoding = response.headers.get("content-encoding")?.trim().toLowerCase();
  // CORS can hide Content-Encoding while leaving Content-Length visible.
  const encodedOrUnknown = contentEncoding
    ? contentEncoding !== "identity"
    : response.type === "cors";

  return {
    body,
    statusCode: response.status,
    contentType: response.headers.get("content-type") ?? undefined,
    contentDisposition: response.headers.get("content-disposition") ?? undefined,
    contentLength,
    totalSize: encodedOrUnknown ? -1 : isPartial
      ? (contentRange?.total ?? -1)
      : (lineBased ? -1 : contentLength),
    contentRange,
    isPartial,
  };
}

class ResponseByteStream implements ReadBytesStream {
  private reader?: ReadableStreamDefaultReader<Uint8Array>;
  private started = false;
  private closed = false;
  private closePromise?: Promise<void>;

  constructor(private readonly response: Response) {}

  close(): Promise<void> {
    this.closePromise ??= this.cancelAndRelease();
    return this.closePromise;
  }

  private async cancelAndRelease(): Promise<void> {
    this.closed = true;
    const reader = this.reader;
    this.reader = undefined;
    if (reader) {
      try {
        await reader.cancel().catch(() => undefined);
      } finally {
        try {
          reader.releaseLock();
        } catch {
          // Ignore if pending read requests still prevent releasing the lock.
        }
      }
      return;
    }
    await this.response.body?.cancel().catch(() => undefined);
  }

  async *[Symbol.asyncIterator](): AsyncIterator<Uint8Array> {
    if (this.started) {
      throw new Error("Download body can only be read once");
    }
    this.started = true;
    if (this.closed) {
      await this.close();
      return;
    }

    const body = this.response.body as ReadableStream<Uint8Array> | null;
    if (!body) {
      this.closed = true;
      return;
    }

    const reader = body.getReader();
    this.reader = reader;
    try {
      // close() may run while the consumer holds a chunk; stop instead of
      // reading from the released reader.
      while (!this.closed) {
        const { done, value } = await reader.read();
        if (done) return;
        if (value) yield value;
      }
    } finally {
      await this.close();
    }
  }
}

export function readResponseBody(response: Response): ReadBytesStream {
  return new ResponseByteStream(response);
}
