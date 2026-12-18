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
import { SandboxException } from "../dist/index.js";

const CUT_OFF =
  'data: {"type":"init","text":"run-1","timestamp":1}\n\n' +
  'data: {"type":"stdout","text":"partial","timestamp":2}\n\n';
const COMPLETE = CUT_OFF + 'data: {"type":"execution_complete","timestamp":3}\n\n';

function adapterServing(body) {
  const fetch = async () =>
    new Response(body, {
      status: 200,
      headers: { "content-type": "text/event-stream" },
    });
  return new IsolatedSessionsAdapter({
    baseUrl: "http://localhost:8080",
    fetch,
    sseFetch: fetch,
  });
}

test("isolated run fails when the stream ends without a terminal event", async () => {
  await assert.rejects(adapterServing(CUT_OFF)._run("sess-1", "echo hi"), (err) => {
    assert.ok(err instanceof SandboxException);
    assert.equal(err.error.code, "COMMAND_STREAM_INCOMPLETE");
    return true;
  });
});

test("isolated run returns when the stream completes", async () => {
  const execution = await adapterServing(COMPLETE)._run("sess-1", "echo hi");
  assert.equal(execution.exitCode, 0);
  assert.deepEqual(
    execution.logs.stdout.map((m) => m.text),
    ["partial"],
  );
});
