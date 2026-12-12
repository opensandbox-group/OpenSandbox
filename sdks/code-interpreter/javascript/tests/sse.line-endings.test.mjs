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

import { DefaultAdapterFactory } from "../dist/index.js";

function eventResponse(ending, format, fragmented) {
  const events = [
    { type: "init", text: "exec-line-endings", timestamp: 1 },
    { type: "stdout", text: "你好\r\n", timestamp: 2 },
    { type: "execution_complete", timestamp: 3, execution_time: 4, exit_code: 0 },
  ];
  const framed = format !== "NDJSON";
  const wire = events.map((event) => {
    if (format === "multiline SSE") {
      return JSON.stringify(event, null, 2).split("\n")
        .map((line) => `data: ${line}`).join(`${ending}: keep-alive${ending}`);
    }
    return `${framed ? "data: " : ""}${JSON.stringify(event)}`;
  }).join(framed ? ending + ending : ending);
  const bytes = new TextEncoder().encode(wire);
  return new Response(new ReadableStream({
    start(controller) {
      if (fragmented) {
        // Split CRLF pairs, JSON tokens and UTF-8 characters across reads.
        for (let index = 0; index < bytes.length; index += 1) {
          controller.enqueue(bytes.subarray(index, index + 1));
        }
      } else {
        controller.enqueue(bytes);
      }
      controller.close();
    },
  }), { headers: { "content-type": framed ? "text/event-stream" : "application/x-ndjson" } });
}

for (const [name, ending] of [["LF", "\n"], ["CRLF", "\r\n"], ["CR", "\r"]]) {
  for (const format of ["SSE", "multiline SSE", "NDJSON"]) {
    for (const fragmented of [true, false]) {
      test(`CodesAdapter.run parses ${format} ${name} lines (${fragmented ? "byte chunks" : "one chunk"})`, async () => {
        const fetchImpl = async () => eventResponse(ending, format, fragmented);
        const adapter = new DefaultAdapterFactory().createCodes({
          sandbox: { connectionConfig: { headers: {}, fetch: fetchImpl, sseFetch: fetchImpl } },
          execdBaseUrl: "http://sandbox.invalid",
          endpointHeaders: {},
        });
        const execution = await adapter.run("print(1)");

        assert.equal(execution.id, "exec-line-endings");
        assert.deepEqual(execution.logs.stdout.map((entry) => entry.text), ["你好\r\n"]);
        assert.equal(execution.complete?.executionTimeMs, 4);
        assert.equal(execution.exitCode, 0);
      });
    }
  }
}

test("runStream yields a multiline result as one event and releases the response on break", async () => {
  let cancelled = false;
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode([
        // Joining with LF leaves this split string invalid. Discard just this frame.
        'data: {"type":"std',
        'data: out","text":"unexpected"}',
        "",
        'data: {"type":"result","results":',
        'data: {"text":"你好"}',
        'data: }',
        "",
        "",
      ].join("\n")));
    },
    pull() { assert.fail("read past the complete result"); },
    cancel() { cancelled = true; },
  }, { highWaterMark: 0 });
  const sseFetch = async () => new Response(body, { headers: { "content-type": "text/event-stream" } });
  const adapter = new DefaultAdapterFactory().createCodes({
    sandbox: { connectionConfig: { headers: {}, sseFetch } },
    execdBaseUrl: "http://sandbox.invalid",
  });
  const events = [];
  for await (const event of adapter.runStream({ code: "1", context: { language: "python" } })) {
    events.push(event);
    break;
  }

  assert.deepEqual(events, [{ type: "result", results: { text: "你好" } }]);
  assert.equal(cancelled, true);
  assert.equal(body.locked, false);
});
