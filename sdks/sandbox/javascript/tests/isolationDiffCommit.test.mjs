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
import test from "node:test";

import { IsolatedSessionsAdapter } from "../dist/internal.js";

test("IsolatedSessionsAdapter diff, diffStream cancel cleanup, and commit", async () => {
  const seen = [];
  let streamCancelled = false;

  const customFetch = async (input, init) => {
    const url = new URL(String(input));
    seen.push({ url: url.toString(), method: init?.method ?? "GET", headers: init?.headers, body: init?.body });

    if (init?.method === "POST" && url.pathname === "/v1/isolated/session") {
      return new Response(
        JSON.stringify({ session_id: "sess-js-1", created_at: "2026-06-01T00:00:00Z" }),
        { status: 201, headers: { "content-type": "application/json" } },
      );
    }

    if (init?.method === "GET" && url.pathname === "/v1/isolated/session/sess-js-1/diff") {
      if (url.searchParams.get("path") === "/oversize") {
        return new Response(
          JSON.stringify({ code: "PAYLOAD_TOO_LARGE", message: "diff exceeds limit" }),
          { status: 413, headers: { "content-type": "application/json" } },
        );
      }
      const chunks = [new Uint8Array([1, 2, 3]), new Uint8Array([4, 5])];
      let idx = 0;
      const body = new ReadableStream({
        pull(controller) {
          if (idx < chunks.length) {
            controller.enqueue(chunks[idx++]);
          } else {
            controller.close();
          }
        },
        cancel() {
          streamCancelled = true;
        },
      });
      return new Response(body, { status: 200, headers: { "content-type": "application/gzip" } });
    }

    if (init?.method === "POST" && url.pathname === "/v1/isolated/session/sess-js-1/commit") {
      const payload = JSON.parse(String(init.body ?? "{}"));
      if (Array.isArray(payload.paths) && payload.paths[0] === "/busy") {
        return new Response(
          JSON.stringify({ code: "SESSION_BUSY", message: "background run active" }),
          { status: 409, headers: { "content-type": "application/json" } },
        );
      }
      return new Response(
        JSON.stringify({
          committed_paths: payload.paths ?? ["/workspace"],
          files_written: 2,
          entries_deleted: 1,
          upper_reset: Boolean(payload.reset_upper_after),
        }),
        { status: 200, headers: { "content-type": "application/json" } },
      );
    }

    return new Response("not found", { status: 404 });
  };

  const adapter = new IsolatedSessionsAdapter({
    baseUrl: "http://127.0.0.1:44772",
    fetch: customFetch,
    headers: { "X-EXECD-ACCESS-TOKEN": "tok-js" },
  });

  const session = await adapter.create({
    workspace: { path: "/workspace", mode: "overlay" },
  });

  const fullBytes = await session.diff({ path: "/workspace" });
  assert.deepEqual(Array.from(fullBytes), [1, 2, 3, 4, 5]);
  assert.equal(new URL(seen.at(-1).url).searchParams.get("path"), "/workspace");

  // Early break from diffStream cancels the ReadableStream cleanly.
  for await (const firstChunk of session.diffStream()) {
    assert.deepEqual(Array.from(firstChunk), [1, 2, 3]);
    break;
  }
  assert.equal(streamCancelled, true);

  const commitRes = await session.commit({
    paths: ["/workspace"],
    reset_upper_after: true,
  });
  assert.deepEqual(commitRes, {
    committed_paths: ["/workspace"],
    files_written: 2,
    entries_deleted: 1,
    upper_reset: true,
  });

  await assert.rejects(
    () => adapter.diff("sess-js-1", { path: "/oversize" }),
    (err) => err && err.statusCode === 413 && err.error?.code === "PAYLOAD_TOO_LARGE",
  );
  await assert.rejects(
    () => adapter.commit("sess-js-1", { paths: ["/busy"] }),
    (err) => err && err.statusCode === 409 && err.error?.code === "SESSION_BUSY",
  );
  assert.throws(() => adapter.diffStream("   "));
});
