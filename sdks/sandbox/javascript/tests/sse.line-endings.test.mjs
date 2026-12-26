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

import { CommandsAdapter, parseJsonEventStream } from "../dist/internal.js";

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
      test(`CommandsAdapter.run parses ${format} ${name} lines (${fragmented ? "byte chunks" : "one chunk"})`, async () => {
        const fetchImpl = async () => eventResponse(ending, format, fragmented);
        const adapter = new CommandsAdapter({}, { baseUrl: "http://sandbox.invalid", fetch: fetchImpl });
        const execution = await adapter.run("printf test");

        assert.equal(execution.id, "exec-line-endings");
        assert.deepEqual(execution.logs.stdout.map((entry) => entry.text), ["你好\r\n"]);
        assert.equal(execution.complete?.executionTimeMs, 4);
        assert.equal(execution.exitCode, 0);
      });
    }
  }
}

test("background output and multiline completion are delivered before the next read", async () => {
  const seen = [];
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode('data: {"type":"stdout","text":"ready"}\r'));
    },
    pull(controller) {
      assert.deepEqual(seen, ["ready"]);
      controller.enqueue(new TextEncoder().encode(
        'data: {"type":"execution_complete",\rid: 2\rdata:"execution_time":3}\r\r',
      ));
      seen.push("sent");
    },
    cancel() { seen.push("cancelled"); },
  }, { highWaterMark: 0 });
  const adapter = new CommandsAdapter({}, {
    baseUrl: "http://sandbox.invalid",
    fetch: async () => new Response(body, { headers: { "content-type": "text/event-stream" } }),
  });
  const execution = await adapter.run("sleep 1", { background: true }, {
    onStdout: (message) => seen.push(message.text),
  });

  assert.deepEqual(seen, ["ready", "sent", "cancelled"]);
  assert.equal(execution.complete?.executionTimeMs, 3);
  assert.equal(execution.exitCode, undefined);
  assert.equal(body.locked, false);
});

test("malformed closed data object without blank line does not swallow later events", async () => {
  const wire = [
    'data: {"type":]}',
    'data: {"type":"stdout","text":"after-bad"}',
    'data: {"type":"execution_complete","timestamp":3,"execution_time":5,"exit_code":0}',
  ].join("\n") + "\n";

  const adapter = new CommandsAdapter({}, {
    baseUrl: "http://sandbox.invalid",
    fetch: async () => new Response(wire, { headers: { "content-type": "text/event-stream" } }),
  });

  const execution = await adapter.run("echo after-bad");
  assert.deepEqual(execution.logs.stdout.map((entry) => entry.text), ["after-bad"]);
  assert.equal(execution.complete?.executionTimeMs, 5);
  assert.equal(execution.exitCode, 0);
});

test("closed object with trailing open brace does not swallow later events", async () => {
  const wire = [
    'data: {"a":1} {',
    'data: {"type":"stdout","text":"still-delivered"}',
    'data: {"type":"execution_complete","timestamp":3,"execution_time":2,"exit_code":0}',
  ].join("\n") + "\n";

  const adapter = new CommandsAdapter({}, {
    baseUrl: "http://sandbox.invalid",
    fetch: async () => new Response(wire, { headers: { "content-type": "text/event-stream" } }),
  });

  const execution = await adapter.run("echo still-delivered");
  assert.deepEqual(execution.logs.stdout.map((entry) => entry.text), ["still-delivered"]);
  assert.equal(execution.complete?.executionTimeMs, 2);
  assert.equal(execution.exitCode, 0);
});

test("strict stream rejects malformed closed data object immediately without waiting for EOF", async () => {
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode('data: {"type":]}\n'));
    },
    pull() {
      // Keep the stream open indefinitely to verify immediate rejection without waiting for EOF.
      return new Promise(() => {});
    },
  }, { highWaterMark: 0 });

  const res = new Response(body, { headers: { "content-type": "text/event-stream" } });
  const events = [];
  await assert.rejects(
    async () => {
      for await (const ev of parseJsonEventStream(res, { strict: true })) {
        events.push(ev);
      }
    },
    SyntaxError,
  );
  assert.deepEqual(events, []);
  assert.equal(body.locked, false);
});

test("multiline JSON object with braces inside strings still buffers across data lines", async () => {
  const wire = [
    'data: {"text":"contains } and ] and \\"}\\" inside string",',
    'data: "type":"stdout"}',
    "",
    'data: {"type":"execution_complete","timestamp":3,"execution_time":2,"exit_code":0}',
    "",
  ].join("\n");

  const adapter = new CommandsAdapter({}, {
    baseUrl: "http://sandbox.invalid",
    fetch: async () => new Response(wire, { headers: { "content-type": "text/event-stream" } }),
  });

  const execution = await adapter.run("echo braces");
  assert.deepEqual(
    execution.logs.stdout.map((entry) => entry.text),
    ['contains } and ] and "}" inside string'],
  );
  assert.equal(execution.complete?.executionTimeMs, 2);
  assert.equal(execution.exitCode, 0);
});
