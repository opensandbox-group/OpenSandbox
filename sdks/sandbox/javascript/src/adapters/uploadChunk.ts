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

const encoder = new TextEncoder();

export function encodeUtf8(text: string): Uint8Array<ArrayBuffer> {
  return encoder.encode(text);
}

/**
 * Copies one chunk of a streamed upload into bytes of its own, since the source
 * may reuse its buffer for the next chunk.
 *
 * Text is encoded as UTF-8, as it is when `data` itself is a string. Node types
 * the chunks of its streams as `any`, so a stream with an encoding set, such as
 * `createReadStream(path, "utf8")`, passes as bytes but yields strings.
 *
 * Other chunks, such as a `Blob`, throw. Guessing at their bytes would leave an
 * empty or truncated file.
 */
export function toUploadBytes(chunk: unknown): Uint8Array<ArrayBuffer> {
  if (typeof chunk === "string") return encodeUtf8(chunk);
  if (chunk instanceof ArrayBuffer) return new Uint8Array(chunk.slice(0));
  if (ArrayBuffer.isView(chunk)) {
    return new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength).slice();
  }
  const type = (chunk as object | null | undefined)?.constructor?.name ?? typeof chunk;
  throw new TypeError(
    `Cannot upload a stream chunk of type ${type}: chunks must be bytes or text`
  );
}

export function isReadableStream(v: unknown): v is ReadableStream<Uint8Array> {
  return !!v && typeof (v as any).getReader === "function";
}

export function isAsyncIterable(v: unknown): v is AsyncIterable<Uint8Array> {
  return !!v && typeof (v as any)[Symbol.asyncIterator] === "function";
}

// Node streams each Blob part separately when sending FormData.
const MIN_UPLOAD_PART = 128 * 1024;
const MAX_BATCH_BYTES = 512 * 1024;
// Bound the number of live snapshots too, even for one-byte sources.
const MAX_BATCH_CHUNKS = 4096;

export async function collectUploadBlob(
  source: ReadableStream<Uint8Array> | AsyncIterable<Uint8Array>
): Promise<Blob> {
  const chunks: BlobPart[] = [];
  const pending: Uint8Array<ArrayBuffer>[] = [];
  let pendingBytes = 0;

  function flush() {
    if (!pending.length) return;
    if (pending.length === 1) {
      chunks.push(...pending);
    } else {
      const batch = new Uint8Array(pendingBytes);
      let offset = 0;
      for (const bytes of pending) {
        batch.set(bytes, offset);
        offset += bytes.length;
      }
      chunks.push(batch);
    }
    pending.length = 0;
    pendingBytes = 0;
  }

  function append(chunk: unknown) {
    const bytes = toUploadBytes(chunk);
    if (!bytes.length) return;
    if (bytes.length >= MIN_UPLOAD_PART) {
      flush();
      chunks.push(bytes);
      return;
    }
    if (pendingBytes + bytes.length > MAX_BATCH_BYTES || pending.length >= MAX_BATCH_CHUNKS) {
      flush();
    }
    pending.push(bytes);
    pendingBytes += bytes.length;
  }

  if (isReadableStream(source)) {
    const reader = source.getReader();
    let completed = false;
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) {
          completed = true;
          break;
        }
        if (value) append(value);
      }
    } finally {
      if (!completed) {
        await reader.cancel().catch(() => undefined);
      }
      reader.releaseLock();
    }
  } else {
    for await (const chunk of source) {
      append(chunk);
    }
  }

  flush();
  return new Blob(chunks, { type: "application/octet-stream" });
}
