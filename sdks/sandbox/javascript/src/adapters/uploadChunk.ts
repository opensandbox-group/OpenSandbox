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

/**
 * Copies one chunk of a streamed upload into bytes of its own, since the source
 * may reuse its buffer for the next chunk.
 *
 * Text is encoded as UTF-8, as it is when `data` itself is a string. Node types
 * the chunks of its streams as `any`, so a stream with an encoding set, such as
 * `createReadStream(path, "utf8")`, passes as bytes but yields strings.
 */
export function toUploadBytes(chunk: Uint8Array | ArrayBuffer | string): Uint8Array {
  if (typeof chunk === "string") return new TextEncoder().encode(chunk);
  if (chunk instanceof ArrayBuffer) return new Uint8Array(chunk.slice(0));
  return chunk instanceof Uint8Array ? new Uint8Array(chunk) : Uint8Array.from(chunk);
}
