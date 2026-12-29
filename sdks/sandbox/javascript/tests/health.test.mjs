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

import { HealthAdapter, createExecdClient } from "../dist/internal.js";
import { ConnectionConfig, Sandbox, SandboxApiException } from "../dist/index.js";

test("HealthAdapter treats empty 200 ping responses as healthy", async () => {
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    async fetch(request) {
      assert.equal(new URL(request.url).pathname, "/ping");
      return new Response("", { status: 200 });
    },
  }));

  assert.equal(await health.ping(), true);
});

test("HealthAdapter still maps ping API errors", async () => {
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    async fetch() {
      return Response.json({ code: "UNAVAILABLE", message: "not ready" }, { status: 503 });
    },
  }));

  await assert.rejects(() => health.ping(), SandboxApiException);
});

test("execd client error message carries unstructured plain-text body", async () => {
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    async fetch() {
      return new Response("slow down", { status: 400 });
    },
  }));

  await assert.rejects(
    () => health.ping(),
    (err) => {
      assert.ok(err instanceof SandboxApiException);
      assert.match(err.message, /slow down/);
      return true;
    },
  );
});

test("Sandbox.getLifecycleStatus reads execd on demand, independently of ping readiness", async (t) => {
  const connectionConfig = new ConnectionConfig({
    domain: "api.test",
    apiKey: "tenant-key",
    useServerProxy: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());
  const calls = [];
  const lastRunAt = "2026-12-22T09:08:05Z";
  const nextRunAt = "2026-12-22T09:13:05Z";
  connectionConfig._fetch = async (input, init) => {
    const request = new Request(input, init);
    const url = new URL(request.url);
    if (url.hostname === "api.test") {
      return Response.json({
        endpoint: "execd.test",
        headers: { "X-EXECD-ACCESS-TOKEN": "endpoint-token" },
      });
    }
    assert.equal(url.hostname, "execd.test");
    calls.push(`${request.method} ${url.pathname}`);
    if (url.pathname === "/ping") return new Response(null);
    assert.equal(request.headers.get("X-EXECD-ACCESS-TOKEN"), "endpoint-token");
    assert.equal(request.headers.has("OPEN-SANDBOX-API-KEY"), false);
    if (calls.length === 2) return Response.json({ startup: { state: "running", extra: "ignored" } });
    return Response.json({
      startup: { state: "succeeded" },
      preStart: { lastRunAt, lastExitCode: 0, consecutiveFailures: 0 },
      periodic: [
        { name: "waiting", consecutiveFailures: 0, nextRunAt },
        { name: "disabled", lastRunAt, lastExitCode: 1, consecutiveFailures: 3 },
      ],
    });
  };

  const sandbox = await Sandbox.connect({ sandboxId: "sb", connectionConfig });
  t.after(() => sandbox.close());
  assert.deepEqual(calls, ["GET /ping"]);
  assert.deepEqual(await sandbox.getLifecycleStatus(), { startup: { state: "running" } });
  assert.deepEqual(await sandbox.getLifecycleStatus(), {
    startup: { state: "succeeded" },
    preStart: { lastRunAt: new Date(lastRunAt), lastExitCode: 0, consecutiveFailures: 0 },
    periodic: [
      { name: "waiting", consecutiveFailures: 0, nextRunAt: new Date(nextRunAt) },
      { name: "disabled", lastRunAt: new Date(lastRunAt), lastExitCode: 1, consecutiveFailures: 3 },
    ],
  });
  assert.deepEqual(calls, ["GET /ping", "GET /v1/lifecycle/status", "GET /v1/lifecycle/status"]);
});

test("getLifecycleStatus preserves lastRunAt when a failed preStart has no exit code", async () => {
  const lastRunAt = "2026-12-22T09:08:05Z";
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    fetch: async () => Response.json({
      startup: { state: "failed" },
      preStart: { lastRunAt, consecutiveFailures: 1 },
    }),
  }));
  assert.deepEqual(await health.getLifecycleStatus(), {
    startup: { state: "failed" },
    preStart: { lastRunAt: new Date(lastRunAt), consecutiveFailures: 1 },
  });
});

test("getLifecycleStatus rejects a missing startup state and invalid timestamps", async () => {
  const responses = [
    { startup: {} },
    { startup: { state: "succeeded" }, preStart: { consecutiveFailures: 0, lastRunAt: "invalid" } },
  ];
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    fetch: async () => Response.json(responses.shift()),
  }));
  await assert.rejects(health.getLifecycleStatus(), /missing startup state/);
  await assert.rejects(health.getLifecycleStatus(), /Invalid lastRunAt/);
});

test("getLifecycleStatus surfaces a 404 from older execd versions", async () => {
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    fetch: async () => new Response("not found", {
      status: 404, headers: { "x-request-id": "req-1" },
    }),
  }));
  await assert.rejects(health.getLifecycleStatus(), (err) => {
    assert.ok(err instanceof SandboxApiException);
    assert.equal(err.statusCode, 404);
    assert.equal(err.requestId, "req-1");
    return true;
  });
});
