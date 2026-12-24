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
import { Buffer } from "node:buffer";
import { createReadStream } from "node:fs";
import { readFile } from "node:fs/promises";
import { setTimeout as sleep } from "node:timers/promises";
import test from "node:test";

import {
  FilesystemAdapter,
  IsolatedSessionsAdapter,
  createExecdClient,
} from "../dist/internal.js";

const BASE_URL = "http://127.0.0.1:8080";

async function withBrowserRuntime(run) {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "process");
  Object.defineProperty(globalThis, "process", { configurable: true, value: undefined });
  try {
    return await run();
  } finally {
    Object.defineProperty(globalThis, "process", descriptor);
  }
}

async function createUploader(kind) {
  const uploads = [];
  const fetchImpl = async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (request.method === "GET") {
      return Response.json({ created_at: "2026-01-01T00:00:00Z" });
    }
    const form = await request.formData();
    uploads.push({
      path: new URL(request.url).pathname,
      metadata: JSON.parse(await form.get("metadata").text()),
      bytes: new Uint8Array(await form.get("file").arrayBuffer()),
    });
    return Response.json({});
  };
  const opts = { baseUrl: BASE_URL, fetch: fetchImpl };
  const files = kind === "isolated"
    ? (await new IsolatedSessionsAdapter(opts).attach("session-1")).files
    : new FilesystemAdapter(createExecdClient(opts), opts);
  return {
    uploads,
    upload(data) {
      const run = () => files.writeFiles([{ path: "/tmp/chunks.bin", data }]);
      return kind === "browser" ? withBrowserRuntime(run) : run();
    },
  };
}

async function* reuseBuffer(view) {
  view.fill(65);
  yield view;
  view.fill(66);
  yield view;
}

function reusedReadableStream() {
  const view = new Uint8Array(4).subarray(1, 3);
  let count = 0;
  return new ReadableStream({
    pull(controller) {
      view.fill(count++ === 0 ? 65 : 66);
      controller.enqueue(view);
      if (count === 2) controller.close();
    },
  }, { highWaterMark: 0 });
}

async function* reusedArrayBuffer() {
  const view = new Uint8Array(2);
  yield view.fill(65).buffer;
  yield view.fill(66).buffer;
}

async function* textChunks() {
  yield "héllo ";
  yield "w0rld\n";
}

function textReadableStream() {
  return new ReadableStream({
    start(controller) {
      controller.enqueue("héllo ");
      controller.enqueue("w0rld\n");
      controller.close();
    },
  });
}

// Node's test runner isolates files in separate processes and runs these tests
// serially. Only "browser" hides process to select the non-Node fallback; it
// exercises the real adapter and multipart body, not an actual browser engine.
for (const kind of ["browser", "isolated", "node"]) {
  for (const [name, source] of [
    ["Uint8Array subview", () => reuseBuffer(new Uint8Array(4).subarray(1, 3))],
    ["Buffer subview", () => reuseBuffer(Buffer.alloc(4).subarray(1, 3))],
    ["ReadableStream", reusedReadableStream],
    ["ArrayBuffer", reusedArrayBuffer],
  ]) {
    test(`${kind} upload snapshots a reused ${name}`, async () => {
      const { upload, uploads } = await createUploader(kind);
      await upload(source());
      assert.equal(uploads.length, 1);
      assert.equal(uploads[0].path, kind === "isolated"
        ? "/v1/isolated/session/session-1/files/upload" : "/files/upload");
      assert.equal(uploads[0].metadata.path, "/tmp/chunks.bin");
      assert.deepEqual(uploads[0].bytes, new Uint8Array([65, 65, 66, 66]));
    });
  }

  for (const [name, source] of [
    ["async iterable", textChunks],
    ["ReadableStream", textReadableStream],
  ]) {
    test(`${kind} upload encodes text chunks as UTF-8 (${name})`, async () => {
      const { upload, uploads } = await createUploader(kind);
      await upload(source());
      assert.equal(Buffer.from(uploads[0].bytes).toString(), "héllo w0rld\n");
    });
  }

  test(`${kind} upload copies a file opened with createReadStream(file, "utf8")`, async () => {
    const { upload, uploads } = await createUploader(kind);
    const file = new URL(import.meta.url);
    await upload(createReadStream(file, "utf8"));
    assert.ok(Buffer.from(uploads[0].bytes).equals(await readFile(file)));
  });

  test(`${kind} upload preserves independent binary chunks and empty input`, async () => {
    const { upload, uploads } = await createUploader(kind);
    async function* independentChunks() {
      yield new Uint8Array([0, 255]);
      yield new Uint8Array([128, 1]);
    }
    await upload(independentChunks());
    async function* empty() { /* No data. */ }
    await upload(empty());
    assert.deepEqual(uploads.map(({ bytes }) => Array.from(bytes)), [[0, 255, 128, 1], []]);
  });

  // The Node path starts sending before the producer is exhausted; only
  // buffering guarantees producer errors occur before an upload request.
  if (kind === "node") continue;

  test(`${kind} buffered upload propagates producer errors before sending`, async () => {
    const { upload, uploads } = await createUploader(kind);
    const failure = new Error("producer failed");
    let finalized = false;
    async function* source() {
      try {
        yield new Uint8Array([1]);
        throw failure;
      } finally {
        finalized = true;
      }
    }
    await assert.rejects(() => upload(source()), (error) => error === failure);
    assert.equal(finalized, true);
    assert.deepEqual(uploads, []);
  });

  test(`${kind} buffered upload releases an errored stream reader`, async () => {
    const { upload, uploads } = await createUploader(kind);
    const failure = new Error("stream failed");
    let count = 0;
    const source = new ReadableStream({
      pull(controller) {
        if (count++ === 0) controller.enqueue(new Uint8Array([1]));
        else controller.error(failure);
      },
    }, { highWaterMark: 0 });
    await assert.rejects(() => upload(source), (error) => error === failure);
    assert.equal(source.locked, false);
    assert.deepEqual(uploads, []);
  });
}

test("Node streaming upload cancels its source while a read is pending", async () => {
  let sourceCancelled = false;
  let pulls = 0;
  let resolveSecondPull;
  const secondPull = new Promise((resolve) => {
    resolveSecondPull = resolve;
  });
  const source = new ReadableStream({
    pull(controller) {
      pulls += 1;
      if (pulls === 1) controller.enqueue(new Uint8Array([1]));
      if (pulls === 2) resolveSecondPull();
    },
    cancel() {
      sourceCancelled = true;
    },
  }, { highWaterMark: 0 });

  let bodyCancellationCompleted = false;
  const fetchImpl = async (_input, init) => {
    const reader = init.body.getReader();
    // The multipart prefix has eight chunks before the first file chunk.
    for (let i = 0; i < 9; i += 1) {
      const { done } = await reader.read();
      assert.equal(done, false);
    }
    await Promise.race([
      secondPull,
      sleep(1000).then(() => {
        throw new Error("upload did not request a second source chunk");
      }),
    ]);

    bodyCancellationCompleted = await Promise.race([
      reader.cancel().then(() => true),
      sleep(50).then(() => false),
    ]);
    return new Response("early rejection", { status: 413 });
  };
  const opts = { baseUrl: BASE_URL, fetch: fetchImpl, uploadFetch: fetchImpl };
  const files = new FilesystemAdapter(createExecdClient(opts), opts);

  await assert.rejects(files.writeFiles([
    { path: "/tmp/pending.bin", data: source },
  ]));
  assert.equal(bodyCancellationCompleted, true);
  assert.equal(sourceCancelled, true);
  assert.equal(source.locked, false);
});

test("Node streaming upload does not prefetch async iterable chunks", async () => {
  let sourceNextPending = false;
  let sourceFinalized = false;
  let resolveSourceNext;
  const sourceNext = new Promise((resolve) => {
    resolveSourceNext = resolve;
  });
  async function* source() {
    try {
      yield new Uint8Array([1]);
      sourceNextPending = true;
      await sourceNext;
      yield new Uint8Array([2]);
    } finally {
      sourceFinalized = true;
    }
  }

  let bodyCancellationCompleted = false;
  let sourceNextPendingBeforeCancellation = false;
  const fetchImpl = async (_input, init) => {
    const reader = init.body.getReader();
    // The multipart prefix has eight chunks before the first file chunk.
    for (let i = 0; i < 9; i += 1) {
      const { done } = await reader.read();
      assert.equal(done, false);
    }
    await sleep(0);
    sourceNextPendingBeforeCancellation = sourceNextPending;

    const cancellation = reader.cancel();
    bodyCancellationCompleted = await Promise.race([
      cancellation.then(() => true),
      sleep(50).then(() => false),
    ]);
    resolveSourceNext();
    await Promise.race([cancellation, sleep(50)]);
    return new Response("early rejection", { status: 413 });
  };
  const opts = { baseUrl: BASE_URL, fetch: fetchImpl, uploadFetch: fetchImpl };
  const files = new FilesystemAdapter(createExecdClient(opts), opts);

  await assert.rejects(files.writeFiles([
    { path: "/tmp/pending.bin", data: source() },
  ]));
  assert.equal(sourceNextPendingBeforeCancellation, false);
  assert.equal(bodyCancellationCompleted, true, `next pending: ${sourceNextPending}`);
  assert.equal(sourceNextPending, false);
  assert.equal(sourceFinalized, true);
});
