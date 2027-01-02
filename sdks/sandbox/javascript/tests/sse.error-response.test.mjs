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

import { SandboxApiException, SandboxError } from "../dist/index.js";
import { parseJsonEventStream } from "../dist/internal.js";

async function drain(res, opts) {
  const events = [];
  for await (const ev of parseJsonEventStream(res, opts)) {
    events.push(ev);
  }
  return events;
}

test("parseJsonEventStream preserves nested {error: {code, message}} error responses", async () => {
  const payload = {
    error: { code: "POD_NOT_READY", message: "sandbox is still starting" },
  };
  const res = new Response(JSON.stringify(payload), {
    status: 503,
    headers: { "content-type": "application/json", "x-request-id": "req-nested-1" },
  });

  await assert.rejects(
    () => drain(res, { fallbackErrorMessage: "Run command failed" }),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 503);
      assert.equal(err.requestId, "req-nested-1");
      assert.equal(err.error.code, "POD_NOT_READY");
      assert.equal(err.error.message, "sandbox is still starting");
      assert.equal(err.message, "sandbox is still starting");
      assert.deepEqual(err.rawBody, payload);
      return true;
    },
  );
});

test("parseJsonEventStream preserves string {error} payloads", async () => {
  const payload = { error: "upstream gateway timeout" };
  const res = new Response(JSON.stringify(payload), {
    status: 504,
    headers: { "content-type": "application/json" },
  });

  await assert.rejects(
    () => drain(res, { fallbackErrorMessage: "Run code failed" }),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 504);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "upstream gateway timeout");
      assert.deepEqual(err.rawBody, payload);
      return true;
    },
  );
});

test("parseJsonEventStream preserves plain-text error bodies", async () => {
  const res = new Response("upstream unavailable", {
    status: 502,
    headers: { "content-type": "text/plain", "x-request-id": "req-plain-1" },
  });

  await assert.rejects(
    () => drain(res, { fallbackErrorMessage: "Run command failed" }),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 502);
      assert.equal(err.requestId, "req-plain-1");
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "upstream unavailable");
      assert.equal(err.rawBody, "upstream unavailable");
      return true;
    },
  );
});

test("parseJsonEventStream uses fallbackMessage for empty or whitespace-only error bodies", async () => {
  for (const body of ["", "   \n\t  "]) {
    const res = new Response(body, { status: 500 });
    await assert.rejects(
      () => drain(res, { fallbackErrorMessage: "Watch files failed" }),
      (err) => {
        assert.ok(err instanceof SandboxApiException);
        assert.equal(err.statusCode, 500);
        assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
        assert.equal(err.message, "Watch files failed");
        return true;
      },
    );
  }
});

test("parseJsonEventStream preserves HTTP status, requestId, and read error cause when reading an error body fails", async () => {
  const readError = new TypeError("connection terminated");
  const res = {
    ok: false,
    status: 429,
    headers: new Headers({ "x-request-id": "req-429" }),
    async text() {
      throw readError;
    },
  };

  await assert.rejects(
    () => drain(res, { fallbackErrorMessage: "Run command failed" }),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 429);
      assert.equal(err.requestId, "req-429");
      assert.equal(err.cause, readError);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "Run command failed");
      return true;
    },
  );
});

test("parseJsonEventStream keeps top-level {code, message} and numeric error codes", async () => {
  const payload = { code: "FILE_NOT_FOUND", message: "no such directory" };
  const res = new Response(JSON.stringify(payload), {
    status: 404,
    headers: { "content-type": "application/json" },
  });

  await assert.rejects(
    () => drain(res, { fallbackErrorMessage: "Watch files failed" }),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 404);
      assert.equal(err.error.code, "FILE_NOT_FOUND");
      assert.equal(err.message, "no such directory");
      return true;
    },
  );
});
