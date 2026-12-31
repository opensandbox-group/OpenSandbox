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
import { EgressAdapter } from "../dist/internal.js";

const unusedPolicyClient = {
  GET() {
    throw new Error("unexpected policy GET");
  },
  PATCH() {
    throw new Error("unexpected policy PATCH");
  },
  DELETE() {
    throw new Error("unexpected policy DELETE");
  },
};

function makeAdapter(response) {
  return new EgressAdapter(unusedPolicyClient, {
    baseUrl: "https://egress.example",
    fetch: async () => response,
  });
}

function brokenBodyResponse(status, readError, headers = {}) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers(headers),
    async text() {
      throw readError;
    },
  };
}

test("EgressAdapter wraps error-body stream read failures in SandboxApiException with HTTP metadata and cause", async () => {
  const readError = new TypeError("connection terminated");
  const adapter = makeAdapter(
    brokenBodyResponse(412, readError, { "x-request-id": "req-egress-412" }),
  );

  await assert.rejects(
    () => adapter.get(),
    (err) => {
      assert.ok(err instanceof SandboxApiException, `expected SandboxApiException, got ${String(err)}`);
      assert.equal(err.statusCode, 412);
      assert.equal(err.requestId, "req-egress-412");
      assert.equal(err.cause, readError);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "HTTP 412");
      return true;
    },
  );
});

test("EgressAdapter wraps 2xx body stream read failures in SandboxApiException with HTTP metadata and cause", async () => {
  const readError = new TypeError("socket hang up");
  const adapter = makeAdapter(
    brokenBodyResponse(200, readError, { "x-request-id": "req-egress-200" }),
  );

  await assert.rejects(
    () => adapter.get(),
    (err) => {
      assert.ok(err instanceof SandboxApiException, `expected SandboxApiException, got ${String(err)}`);
      assert.equal(err.statusCode, 200);
      assert.equal(err.requestId, "req-egress-200");
      assert.equal(err.cause, readError);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.match(err.message, /Get credential vault failed.*socket hang up/);
      return true;
    },
  );
});

test("EgressAdapter extracts nested {error: {code, message}} error payloads", async () => {
  const payload = {
    error: { code: "REVISION_CONFLICT", message: "vault revision mismatch" },
  };
  const adapter = makeAdapter(
    new Response(JSON.stringify(payload), {
      status: 412,
      headers: { "content-type": "application/json", "x-request-id": "req-nested" },
    }),
  );

  await assert.rejects(
    () => adapter.get(),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 412);
      assert.equal(err.requestId, "req-nested");
      assert.equal(err.error.code, "REVISION_CONFLICT");
      assert.equal(err.error.message, "vault revision mismatch");
      assert.equal(err.message, "vault revision mismatch");
      return true;
    },
  );
});

test("EgressAdapter extracts string {error} payloads", async () => {
  const payload = { error: "egress sidecar unavailable" };
  const adapter = makeAdapter(
    new Response(JSON.stringify(payload), {
      status: 503,
      headers: { "content-type": "application/json" },
    }),
  );

  await assert.rejects(
    () => adapter.get(),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 503);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "egress sidecar unavailable");
      return true;
    },
  );
});

test("EgressAdapter preserves existing top-level {code, message} and plain-text error behavior", async () => {
  const structured = makeAdapter(
    new Response(JSON.stringify({ code: "NOT_FOUND", message: "not found" }), {
      status: 404,
      headers: { "content-type": "application/json" },
    }),
  );
  await assert.rejects(
    () => structured.getCredential("missing"),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 404);
      assert.equal(err.error.code, "NOT_FOUND");
      assert.equal(err.message, "not found");
      return true;
    },
  );

  const plain = makeAdapter(new Response("upstream offline", { status: 502 }));
  await assert.rejects(
    () => plain.get(),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.equal(err.statusCode, 502);
      assert.equal(err.error.code, SandboxError.UNEXPECTED_RESPONSE);
      assert.equal(err.message, "upstream offline");
      return true;
    },
  );
});
