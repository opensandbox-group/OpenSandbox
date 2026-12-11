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

export function isReplayableBody(body: BodyInit | null | undefined): boolean {
  return body == null || typeof body === "string" || body instanceof ArrayBuffer ||
    ArrayBuffer.isView(body) || body instanceof Blob || body instanceof FormData || body instanceof URLSearchParams;
}

export const requestBodies = new WeakMap<Request, BodyInit>();

// openapi-fetch converts even an in-memory serialized body to a stream on
// Request. Capture the actual input at construction; never tee arbitrary streams.
export class ReplayableRequest extends Request {
  constructor(input: RequestInfo | URL, init?: RequestInit) {
    super(input, init);
    // Re-encoding Request-owned FormData would generate a different boundary
    // than the one already present in the Request's Content-Type header.
    if (init?.body != null && !(init.body instanceof FormData) && isReplayableBody(init.body)) {
      requestBodies.set(this, init.body);
    }
  }
}
