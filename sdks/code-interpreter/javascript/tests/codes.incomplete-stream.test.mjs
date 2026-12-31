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

import { SandboxError, SandboxException } from "@alibaba-group/opensandbox";
import { DefaultAdapterFactory } from "../dist/index.js";

function createCodes(chunks) {
  const body = new ReadableStream({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(new TextEncoder().encode(chunk));
      }
      controller.close();
    },
  });

  return {
    body,
    codes: new DefaultAdapterFactory().createCodes({
      sandbox: {
        connectionConfig: {
          headers: {},
          sseFetch: async () =>
            new Response(body, {
              status: 200,
              headers: { "content-type": "text/event-stream" },
            }),
        },
      },
      execdBaseUrl: "http://sandbox.invalid:44772",
      endpointHeaders: {},
    }),
  };
}

function assertIncompleteError(error) {
  assert.ok(error instanceof SandboxException, `expected SandboxException, got ${String(error)}`);
  assert.equal(error.error.code, SandboxError.COMMAND_STREAM_INCOMPLETE);
  return true;
}

test("run() rejects an empty HTTP 200 /code stream", async () => {
  const { body, codes } = createCodes([]);
  await assert.rejects(() => codes.run("print('hi')"), assertIncompleteError);
  assert.equal(body.locked, false);
});

test("run() delivers partial output to handlers before rejecting an incomplete /code stream", async () => {
  const { body, codes } = createCodes([
    'data: {"type":"init","text":"exec-1","timestamp":1}\n\n',
    'data: {"type":"stdout","text":"partial output","timestamp":2}\n\n',
  ]);
  const seen = [];

  await assert.rejects(
    () =>
      codes.run("print('partial')", {
        handlers: {
          onStdout: (msg) => {
            seen.push(msg.text);
          },
        },
      }),
    assertIncompleteError,
  );

  assert.deepEqual(seen, ["partial output"]);
  assert.equal(body.locked, false);
});

test("run() rejects an NDJSON /code stream ending with a payload-less error event", async () => {
  const { body, codes } = createCodes([
    '{"type":"init","text":"exec-2","timestamp":1}\n',
    '{"type":"error","timestamp":2}\n',
  ]);

  await assert.rejects(() => codes.run("raise RuntimeError()"), assertIncompleteError);
  assert.equal(body.locked, false);
});

test("run() returns normally when the stream ends with execution_complete or a populated error", async () => {
  const complete = createCodes([
    'data: {"type":"stdout","text":"ok","timestamp":1}\n\n',
    'data: {"type":"execution_complete","timestamp":2,"execution_time":5}\n\n',
  ]);
  const execution = await complete.codes.run("print('ok')");
  assert.equal(execution.exitCode, 0);
  assert.equal(execution.complete?.executionTimeMs, 5);

  const errored = createCodes([
    'data: {"type":"error","timestamp":2,"error":{"ename":"SystemExit","evalue":"2","traceback":[]}}\n\n',
  ]);
  const failed = await errored.codes.run("raise SystemExit(2)");
  assert.equal(failed.exitCode, 2);
  assert.equal(failed.error?.name, "SystemExit");
});

test("runStream() still yields raw events without requiring a terminal event", async () => {
  const { codes } = createCodes([
    'data: {"type":"stdout","text":"chunk","timestamp":1}\n\n',
  ]);
  const events = [];
  for await (const event of codes.runStream({
    code: "print('chunk')",
    context: { language: "python" },
  })) {
    events.push(event);
  }
  assert.equal(events.length, 1);
  assert.equal(events[0].text, "chunk");
});
