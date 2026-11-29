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
import { Sandbox, SandboxApiException } from "../dist/index.js";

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

// Behaves like a health connection that is accepted but never answered.
function stalledFetch(request) {
  return new Promise((_, reject) => {
    request.signal.addEventListener("abort", () => reject(request.signal.reason), { once: true });
  });
}

test("HealthAdapter stops a stalled ping at the ping timeout", { timeout: 2000 }, async () => {
  const health = new HealthAdapter(createExecdClient({ baseUrl: "http://execd.test", fetch: stalledFetch }), 50);

  const start = performance.now();
  await assert.rejects(() => health.ping(), /Execd ping timed out after 50ms/);
  assert.ok(performance.now() - start < 1000);
});

test("HealthAdapter defaults to a five second ping timeout", async (t) => {
  const delays = [];
  const realSetTimeout = globalThis.setTimeout;
  t.mock.method(globalThis, "setTimeout", (callback, delay, ...args) => {
    delays.push(delay);
    return realSetTimeout(callback, delay, ...args);
  });
  const health = new HealthAdapter(createExecdClient({
    baseUrl: "http://execd.test",
    async fetch() {
      return new Response("", { status: 200 });
    },
  }));

  assert.equal(await health.ping(), true);
  assert.ok(delays.includes(5000), `expected a 5000ms ping timer, got ${delays.join(", ")}`);
});

test("HealthAdapter ping still honors the caller signal", async () => {
  const health = new HealthAdapter(createExecdClient({ baseUrl: "http://execd.test", fetch: stalledFetch }));
  const controller = new AbortController();
  const reason = new Error("caller gave up");

  const ping = health.ping(controller.signal);
  controller.abort(reason);
  await assert.rejects(ping, error => error === reason);
});

test("readiness recovers after a stalled health ping", { timeout: 3000 }, async () => {
  let calls = 0;
  const client = createExecdClient({
    baseUrl: "http://execd.test",
    fetch: request => (++calls === 1 ? stalledFetch(request) : Promise.resolve(new Response("", { status: 200 }))),
  });

  const sandbox = await Sandbox.connect({
    sandboxId: "sb",
    readyTimeoutSeconds: 1,
    healthCheckPollingInterval: 1,
    connectionConfig: { domain: "localhost:8080" },
    adapterFactory: {
      createLifecycleStack: () => ({
        sandboxes: { getSandboxEndpoint: async () => ({ endpoint: "localhost:44772", headers: {} }) },
      }),
      createExecdStack: () => ({ health: new HealthAdapter(client, 50) }),
      createEgressStack: () => ({}),
    },
  });

  assert.ok(calls >= 2);
  await sandbox.close();
});
