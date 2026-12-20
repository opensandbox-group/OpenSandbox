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

import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { createExecdClient, IsolatedFilesystemAdapter } from "../dist/internal.js";

function createAdapter(mockFetch, sessionId = "sess-123") {
  const baseUrl = "http://localhost:44772";
  const client = createExecdClient({ baseUrl, fetch: mockFetch });
  return new IsolatedFilesystemAdapter(client, {
    baseUrl,
    sessionId,
    fetch: mockFetch,
  });
}

describe("IsolatedFilesystemAdapter replaceContents / replaceContentsDetailed", () => {
  it("replaceContentsDetailed sends verbose=true and parses per-file counts", async () => {
    const requests = [];
    const adapter = createAdapter(async (input) => {
      const req = input instanceof Request ? input : new Request(input);
      const url = new URL(req.url);
      requests.push({
        method: req.method,
        pathname: url.pathname,
        verbose: url.searchParams.get("verbose"),
        body: await req.json(),
      });

      // Mirror execd IsolatedSessionController.ReplaceContent():
      // only returns JSON counts when query param verbose=true is present.
      if (url.searchParams.get("verbose") === "true") {
        return new Response(
          JSON.stringify({
            "/workspace/app.txt": { replacedCount: 3 },
          }),
          { status: 200, headers: { "content-type": "application/json" } },
        );
      }
      return new Response(null, { status: 200 });
    });

    const results = await adapter.replaceContentsDetailed([
      { path: "/workspace/app.txt", oldContent: "foo", newContent: "bar" },
    ]);

    assert.equal(requests.length, 1);
    assert.equal(requests[0].method, "POST");
    assert.equal(requests[0].pathname, "/v1/isolated/session/sess-123/files/replace");
    assert.equal(requests[0].verbose, "true");
    assert.deepEqual(requests[0].body, {
      "/workspace/app.txt": { old: "foo", new: "bar" },
    });
    assert.deepEqual(results, [
      { path: "/workspace/app.txt", replacedCount: 3 },
    ]);
  });

  it("replaceContents succeeds on 200 OK with empty body and json content-type", async () => {
    const requests = [];
    const adapter = createAdapter(async (input) => {
      const req = input instanceof Request ? input : new Request(input);
      const url = new URL(req.url);
      requests.push({
        pathname: url.pathname,
        verbose: url.searchParams.get("verbose"),
      });
      return new Response("", {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    });

    await adapter.replaceContents([
      { path: "/workspace/app.txt", oldContent: "old", newContent: "new" },
    ]);

    assert.equal(requests.length, 1);
    assert.equal(requests[0].pathname, "/v1/isolated/session/sess-123/files/replace");
    assert.equal(requests[0].verbose, null);
  });

  it("replaceContentsDetailed returns [] on empty 200 OK body", async () => {
    const adapter = createAdapter(async () => {
      return new Response("", {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    });

    const results = await adapter.replaceContentsDetailed([
      { path: "/workspace/app.txt", oldContent: "old", newContent: "new" },
    ]);
    assert.deepEqual(results, []);
  });

  it("replaceContentsDetailed rejects invalid response shapes", async () => {
    const adapterInvalidJson = createAdapter(async () => {
      return new Response("not-json", {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    });
    await assert.rejects(
      () =>
        adapterInvalidJson.replaceContentsDetailed([
          { path: "/workspace/app.txt", oldContent: "a", newContent: "b" },
        ]),
      /Replace contents failed: unexpected response shape/,
    );

    const adapterMissingCount = createAdapter(async () => {
      return new Response(JSON.stringify({ "/workspace/app.txt": {} }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    });
    await assert.rejects(
      () =>
        adapterMissingCount.replaceContentsDetailed([
          { path: "/workspace/app.txt", oldContent: "a", newContent: "b" },
        ]),
      /Replace contents failed: unexpected response shape \(invalid entry for \/workspace\/app\.txt\)/,
    );
  });
});
