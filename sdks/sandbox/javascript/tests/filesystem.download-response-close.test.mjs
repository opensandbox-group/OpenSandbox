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

import { FilesystemAdapter, createExecdClient } from "../dist/internal.js";

const baseUrl = "http://execd.test";

function deferred() {
  let resolve;
  const promise = new Promise((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

function makeStreamAdapter(fetch) {
  const client = createExecdClient({ baseUrl, fetch });
  return new FilesystemAdapter(client, { baseUrl, fetch });
}

test("concurrent close() calls wait for body cancellation to finish", async () => {
  const cancelStarted = deferred();
  const cancelGate = deferred();
  let cancelFinished = false;

  let raw;
  const adapter = makeStreamAdapter(async () => {
    raw = new Response(
      new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("chunk"));
        },
        async cancel() {
          cancelStarted.resolve();
          await cancelGate.promise;
          cancelFinished = true;
        },
      }),
      { status: 200 },
    );
    return raw;
  });

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  const firstClose = download.body.close();
  await cancelStarted.promise;

  let secondSettled = false;
  const secondClose = download.body.close().then(() => {
    secondSettled = true;
  });

  await Promise.resolve();
  await Promise.resolve();
  assert.equal(secondSettled, false, "second close() resolved before cancel() finished");
  assert.equal(cancelFinished, false);

  cancelGate.resolve();
  await Promise.all([firstClose, secondClose]);
  assert.equal(cancelFinished, true);
  assert.equal(raw.body.locked, false);
});

test("starting iteration while close() is still cancelling waits for cancellation", async () => {
  const cancelStarted = deferred();
  const cancelGate = deferred();
  let cancelFinished = false;

  const adapter = makeStreamAdapter(async () =>
    new Response(
      new ReadableStream({
        async cancel() {
          cancelStarted.resolve();
          await cancelGate.promise;
          cancelFinished = true;
        },
      }),
      { status: 200 },
    ),
  );

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  const closing = download.body.close();
  await cancelStarted.promise;

  let iterationDone = false;
  const iterating = (async () => {
    for await (const _chunk of download.body) {
      assert.fail("closed stream must not yield chunks");
    }
    iterationDone = true;
  })();

  await Promise.resolve();
  await Promise.resolve();
  assert.equal(iterationDone, false, "iteration exited before cancel() finished");

  cancelGate.resolve();
  await Promise.all([closing, iterating]);
  assert.equal(cancelFinished, true);
  assert.equal(iterationDone, true);
});

test("breaking out of iteration after starting close() waits for cancel and lock release", async () => {
  const cancelStarted = deferred();
  const cancelGate = deferred();
  let cancelFinished = false;

  let raw;
  const adapter = makeStreamAdapter(async () => {
    raw = new Response(
      new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("first"));
          controller.enqueue(new TextEncoder().encode("second"));
        },
        async cancel() {
          cancelStarted.resolve();
          await cancelGate.promise;
          cancelFinished = true;
        },
      }),
      { status: 200 },
    );
    return raw;
  });

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  const seen = [];

  let loopSettled = false;
  const loopPromise = (async () => {
    for await (const chunk of download.body) {
      seen.push(new TextDecoder().decode(chunk));
      // Start close() without awaiting, then immediately exit the loop.
      void download.body.close();
      await cancelStarted.promise;
      break;
    }
    loopSettled = true;
  })();

  await cancelStarted.promise;
  // Let the loop body's `break` reach the async generator's `finally` block.
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(loopSettled, false, "for-await loop exited before cancel() finished");
  assert.equal(raw.body.locked, true);

  cancelGate.resolve();
  await loopPromise;

  assert.deepEqual(seen, ["first"]);
  assert.equal(cancelFinished, true);
  assert.equal(raw.body.locked, false);
});

test("concurrent close() after reading a chunk waits for reader lock release", async () => {
  const cancelStarted = deferred();
  const cancelGate = deferred();

  let raw;
  const adapter = makeStreamAdapter(async () => {
    raw = new Response(
      new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("first"));
          controller.enqueue(new TextEncoder().encode("second"));
        },
        async cancel() {
          cancelStarted.resolve();
          await cancelGate.promise;
        },
      }),
      { status: 200 },
    );
    return raw;
  });

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  let secondClose;
  let secondSettled = false;

  for await (const _chunk of download.body) {
    const firstClose = download.body.close();
    await cancelStarted.promise;
    secondClose = download.body.close().then(() => {
      secondSettled = true;
    });
    await Promise.resolve();
    await Promise.resolve();
    assert.equal(secondSettled, false, "second close() resolved while reader lock was still held");
    assert.equal(raw.body.locked, true);
    cancelGate.resolve();
    await firstClose;
    break;
  }

  await secondClose;
  assert.equal(secondSettled, true);
  assert.equal(raw.body.locked, false);
});

test("cancelling a reader releases the body lock even if reader.cancel() rejects", async () => {
  let raw;
  const adapter = makeStreamAdapter(async () => {
    raw = new Response(
      new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode("first"));
          controller.enqueue(new TextEncoder().encode("second"));
        },
        cancel() {
          return Promise.reject(new Error("cancel failed"));
        },
      }),
      { status: 200 },
    );
    return raw;
  });

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  for await (const _chunk of download.body) {
    await download.body.close();
    break;
  }

  assert.equal(raw.body.locked, false);
});

test("external close() while generator awaits an idle reader settles cleanly", async () => {
  let raw;
  const adapter = makeStreamAdapter(async () => {
    raw = new Response(
      new ReadableStream({
        // Intentionally never enqueue so the generator suspends in reader.read().
      }),
      { status: 200 },
    );
    return raw;
  });

  const download = await adapter.readBytesStreamDetailed("/data.bin");
  const iterator = download.body[Symbol.asyncIterator]();
  const pendingNext = iterator.next();

  // Allow the generator to enter `await reader.read()` before closing externally.
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(raw.body.locked, true);

  await download.body.close();
  const nextResult = await pendingNext;

  assert.equal(nextResult.done, true);
  assert.equal(nextResult.value, undefined);
  assert.equal(raw.body.locked, false);
});
