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
import { once } from "node:events";
import { createServer } from "node:http";
import test from "node:test";

import { SandboxApiException, SandboxError, SandboxException } from "../dist/index.js";
import { FilesystemAdapter, createExecdClient } from "../dist/internal.js";

const baseUrl = "http://execd.test";
const init = { type: "init", path: "/workspace", recursive: true, timestamp: 1 };
const rootRemoved = { type: "remove", path: "/workspace", is_dir: true, timestamp: 9 };

function createAdapter(sseFetch) {
  const fetch = async () => {
    throw new Error("watch must use the SSE transport");
  };
  const client = createExecdClient({ baseUrl, fetch });
  return new FilesystemAdapter(client, { baseUrl, fetch, sseFetch, headers: { "x-test": "1" } });
}

// Answers a watch the way execd does: one JSON object per event, each
// followed by a blank line. `tail` is written raw after the events, and
// `failure` errors the body once they are read, as a dropped connection does.
function serveEvents(events, { tail = "", failure, onRequest, onCancel } = {}) {
  return async (url, init) => {
    onRequest?.(new URL(url), init);
    const text = events.map((event) => JSON.stringify(event) + "\n\n").join("") + tail;
    const body = new ReadableStream({
      start(controller) {
        controller.enqueue(new TextEncoder().encode(text));
        if (!failure && !onCancel) controller.close();
      },
      pull(controller) {
        if (failure) controller.error(failure);
      },
      cancel: onCancel,
    });
    return new Response(body, { status: 200, headers: { "content-type": "text/event-stream" } });
  };
}

async function collect(iterable) {
  const got = [];
  try {
    for await (const event of iterable) got.push(event);
  } catch (err) {
    return { got, err };
  }
  return { got, err: undefined };
}

function assertWatchError(err, code) {
  assert.ok(err instanceof SandboxException, String(err));
  assert.equal(err.error.code, code);
}

test("watch delivers events until the watched directory goes", async () => {
  for (const end of [rootRemoved, { type: "rename", path: "/workspace", is_dir: true, timestamp: 9 }]) {
    const adapter = createAdapter(serveEvents([
      init,
      { type: "create", path: "/workspace/a", is_dir: true, timestamp: 2 },
      { type: "ping", text: "pong", timestamp: 3 },
      { type: "rename", path: "/workspace/a/b", new_path: "/workspace/c", is_dir: false, timestamp: 4 },
      { type: "overflow", timestamp: 5 },
      { type: "future", path: "/workspace/x", timestamp: 6 },
      end,
    ]));

    const { got, err } = await collect(adapter.watch("/workspace"));

    assert.equal(err, undefined);
    assert.deepEqual(got, [
      { type: "init", path: "/workspace", recursive: true, timestamp: 1 },
      { type: "create", path: "/workspace/a", isDir: true, timestamp: 2 },
      { type: "rename", path: "/workspace/a/b", newPath: "/workspace/c", isDir: false, timestamp: 4 },
      { type: "overflow", timestamp: 5 },
      { type: "future", path: "/workspace/x", timestamp: 6 },
      { type: end.type, path: "/workspace", isDir: true, timestamp: 9 },
    ]);
  }
});

test("watch sends its options over the SSE transport", async () => {
  for (const [opts, want] of [
    [undefined, { path: "/workspace" }],
    [{ recursive: false, events: [] }, { path: "/workspace" }],
    [
      { recursive: true, events: ["create", "rename"] },
      { path: "/workspace", recursive: "true", events: "create,rename" },
    ],
  ]) {
    let request;
    const adapter = createAdapter(serveEvents([init, rootRemoved], {
      onRequest: (url, init) => { request = { url, init }; },
    }));

    await collect(adapter.watch("/workspace", opts));

    assert.equal(request.url.pathname, "/files/watch");
    assert.deepEqual(Object.fromEntries(request.url.searchParams), want);
    assert.equal(request.init.method, "GET");
    assert.equal(request.init.headers.accept, "text/event-stream");
    assert.equal(request.init.headers["x-test"], "1");
  }
});

test("watch throws the error that ended the stream after delivering it", async () => {
  for (const [error, message] of [
    ["watch: watched directory is no longer available", /watched directory is no longer available/],
    [undefined, /no reason given/],
    ["", /: no reason given$/],
  ]) {
    const adapter = createAdapter(serveEvents([init, { type: "error", error, timestamp: 2 }]));

    const { got, err } = await collect(adapter.watch("/workspace"));

    assertWatchError(err, SandboxError.FILESYSTEM_WATCH_FAILED);
    assert.match(err.message, message);
    assert.equal(err.error.message, error);
    assert.equal(got.at(-1).type, "error");
  }
});

// Only execd ends a watch on its own with nothing to say: a stream that
// stops otherwise was cut off, and the directory may still be changing.
test("watch reports a stream that was cut off", async () => {
  for (const [name, events, options] of [
    ["before init", [], {}],
    ["after init", [init], {}],
    ["after a child was removed", [init, { type: "remove", path: "/workspace/a", timestamp: 2 }], {}],
    ["in the last event", [init], { tail: '{"type":"remove","path":"/work' }],
    ["in an event before the end", [init], { tail: '{"type":"cre\n\n' + JSON.stringify(rootRemoved) + "\n\n" }],
    ["by an event that is not an object", [init], { tail: 'data: "oops"\n\n' + JSON.stringify(rootRemoved) + "\n\n" }],
    ["by a dropped connection", [init], { failure: new TypeError("terminated") }],
  ]) {
    const adapter = createAdapter(serveEvents(events, options));

    const { err } = await collect(adapter.watch("/workspace"));

    assertWatchError(err, SandboxError.FILESYSTEM_WATCH_INTERRUPTED);
    if (options.failure) assert.equal(err.cause, options.failure, name);
    if (options.tail) assert.ok(err.cause instanceof SyntaxError, name);
  }
});

test("watch does not take a removal without a path for the watched directory", async () => {
  const adapter = createAdapter(serveEvents([{ type: "init", timestamp: 1 }, { type: "remove", timestamp: 2 }]));

  const { err } = await collect(adapter.watch("/workspace"));

  assertWatchError(err, SandboxError.FILESYSTEM_WATCH_INTERRUPTED);
});

test("watch ends normally when the connection drops after the watched directory went", async () => {
  const adapter = createAdapter(serveEvents([init, rootRemoved], { failure: new TypeError("terminated") }));

  const { got, err } = await collect(adapter.watch("/workspace"));

  assert.equal(err, undefined);
  assert.equal(got.at(-1).type, "remove");
});

test("aborting a watch stops events already received", async () => {
  for (const [name, events] of [
    ["while more are buffered", [init, { type: "create", path: "/workspace/a", timestamp: 2 }, rootRemoved]],
    ["as the stream ends", [init]],
  ]) {
    const controller = new AbortController();
    const adapter = createAdapter(serveEvents(events));

    const { got, err } = await collect((async function* () {
      for await (const event of adapter.watch("/workspace", { signal: controller.signal })) {
        yield event;
        controller.abort();
      }
    })());

    assert.equal(got.length, 1, name);
    assert.equal(err?.name, "AbortError", name);
  }
});

test("watch remembers that the watched directory went", async () => {
  const adapter = createAdapter(serveEvents([
    init,
    rootRemoved,
    { type: "remove", path: "/workspace/a", timestamp: 10 },
  ]));

  const { err } = await collect(adapter.watch("/workspace"));

  assert.equal(err, undefined);
});

test("watch throws execd's refusal", async () => {
  const adapter = createAdapter(async () =>
    Response.json({ code: "FILE_NOT_FOUND", message: "no such directory" }, { status: 404 }));

  const { err } = await collect(adapter.watch("/missing"));

  assert.ok(err instanceof SandboxApiException);
  assert.equal(err.statusCode, 404);
  assert.equal(err.error.code, "FILE_NOT_FOUND");
});

test("breaking out of a watch releases the stream", async () => {
  let canceled = false;
  const adapter = createAdapter(serveEvents([init], { onCancel: () => { canceled = true; } }));

  for await (const event of adapter.watch("/workspace")) {
    assert.equal(event.type, "init");
    break;
  }

  assert.equal(canceled, true);
});

test("aborting a watch throws the abort, not an interruption", { timeout: 5000 }, async (t) => {
  const closed = new Promise((resolve) => {
    const server = createServer((request, response) => {
      response.writeHead(200, { "content-type": "text/event-stream" });
      response.write(JSON.stringify(init) + "\n\n");
      request.socket.on("close", resolve);
    });
    server.listen(0, "127.0.0.1");
    t.after(() => {
      server.closeAllConnections();
      server.close();
    });
    t.server = server;
  });
  await once(t.server, "listening");
  const localUrl = `http://127.0.0.1:${t.server.address().port}`;
  const client = createExecdClient({ baseUrl: localUrl, fetch });
  const adapter = new FilesystemAdapter(client, { baseUrl: localUrl, fetch });
  const controller = new AbortController();

  const { got, err } = await collect((async function* () {
    for await (const event of adapter.watch("/workspace", { signal: controller.signal })) {
      yield event;
      // Abort while the next read is waiting on the connection.
      setTimeout(() => controller.abort(), 50);
    }
  })());

  assert.equal(got.length, 1);
  assert.equal(err.name, "AbortError");
  assert.ok(!(err instanceof SandboxException));
  await closed;
});
