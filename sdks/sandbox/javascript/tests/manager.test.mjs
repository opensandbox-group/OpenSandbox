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

import { ConnectionConfig, RetryPolicy, SandboxManager, SandboxRateLimitException } from "../dist/index.js";
import { createEgressClient, createLifecycleClient, _setClientIpForTest, _resetClientIpCacheForTest } from "../dist/internal.js";

test("transport retry: lifecycle GET recovers from an unmarked 503", async (t) => {
  const requests = [];
  t.mock.method(globalThis, "fetch", async (input, init) => {
    const request = new Request(input, init);
    requests.push([request.method, request.url, request.headers.get("open-sandbox-api-key")]);
    return requests.length === 1
      ? new Response(null, { status: 503, headers: { "retry-after": "0" } })
      : Response.json({ items: [] });
  });
  const manager = SandboxManager.create({
    connectionConfig: { domain: "http://example.test", apiKey: "tenant-test" },
  });
  try {
    assert.deepEqual((await manager.listSandboxInfos()).items, []);
    const expected = ["GET", "http://example.test/v1/sandboxes", "tenant-test"];
    assert.deepEqual(requests, [expected, expected]);
  } finally {
    await manager.close();
  }
});

test("transport retry: cloned manager policy requires PATCH status opt-in and replays identical JSON", async (t) => {
  const bodies = [];
  t.mock.method(globalThis, "fetch", async (input, init) => {
    const request = new Request(input, init);
    assert.equal(request.method, "PATCH");
    bodies.push(await request.text());
    return bodies.length < 3
      ? new Response(null, { status: 503, headers: { "retry-after": "0", "x-request-id": "attempt-id" } })
      : Response.json({ id: "sbx", createdAt: "2026-03-14T12:00:00Z", metadata: { team: "sdk" } });
  });
  const defaults = SandboxManager.create({ connectionConfig: { apiKey: "tenant-test" } });
  const events = [];
  const optedIn = SandboxManager.create({
    connectionConfig: new ConnectionConfig({
      apiKey: "tenant-test",
      retryPolicy: { maxRetries: 1, retryableStatusCodesNonIdempotent: [503], onRetry(event) {
        events.push(event);
        throw new Error("Callback errors must not prevent recovery");
      } },
    }).withCreateMetricsDisabled(),
  });
  try {
    await assert.rejects(defaults.patchSandboxMetadata("sbx", { team: "sdk" }), { statusCode: 503 });
    assert.equal(bodies.length, 1);
    assert.equal((await optedIn.patchSandboxMetadata("sbx", { team: "sdk" })).id, "sbx");
    assert.equal(bodies.length, 3);
    assert.equal(bodies[2], bodies[1]);
    assert.equal(events.length, 1);
    assert.equal(events[0].requestId, "attempt-id");
    assert.equal(events[0].attempt, 2);
    assert.equal(events[0].retriesUsed, 0);
    assert.equal(events[0].backoffSeconds, 0);
  } finally {
    await defaults.close();
    await optedIn.close();
  }
});

test("transport retry: opaque failures retry GET but not POST and can be disabled", async (t) => {
  const { SandboxConnectionException } = await import("../dist/index.js");
  let calls = 0;
  t.mock.method(globalThis, "fetch", async () => {
    if (++calls % 2 === 1) throw new TypeError("Failed to fetch");
    return new Response(null, { status: 204 });
  });
  const config = new ConnectionConfig({ retryPolicy: { initialBackoffSeconds: 0 } }).withFreshTransport();
  const disabled = new ConnectionConfig({ retryPolicy: RetryPolicy.disabled() }).withFreshTransport();
  try {
    assert.equal((await config.fetch("http://example.test")).status, 204);
    await assert.rejects(config.fetch("http://example.test", { method: "POST", body: "payload" }), SandboxConnectionException);
    assert.equal(calls, 3);
    calls = 0;
    await assert.rejects(disabled.fetch("http://example.test"), SandboxConnectionException);
    assert.equal(calls, 1);
  } finally {
    await config.closeTransport();
    await disabled.closeTransport();
  }
});

test("transport retry: generated Request body survives client-IP copying", async (t) => {
  _setClientIpForTest("192.0.2.10");
  const received = [];
  t.mock.method(globalThis, "fetch", async (input, init) => {
    const request = new Request(input, init);
    received.push([request.headers.get("open-sandbox-client-ip"), await request.json()]);
    return received.length === 1
      ? new Response(null, { status: 503, headers: { "retry-after": "0" } })
      : Response.json({ id: "sbx" });
  });
  const config = new ConnectionConfig({ retryPolicy: { retryableStatusCodesNonIdempotent: [503] } }).withFreshTransport();
  try {
    const client = createLifecycleClient({ baseUrl: "http://example.test/v1", fetch: config.fetch });
    const body = { metadata: { team: "sdk" } };
    const result = await client.PATCH("/sandboxes/{sandboxId}/metadata", { params: { path: { sandboxId: "sbx" } }, body });
    assert.equal(result.response.status, 200);
    assert.deepEqual(received, [["192.0.2.10", body], ["192.0.2.10", body]]);
  } finally {
    await config.closeTransport();
    _resetClientIpCacheForTest();
  }
});

test("transport retry: deadline interrupts Retry-After and caller cancellation is terminal", async (t) => {
  const { SandboxTimeoutException } = await import("../dist/index.js");
  let calls = 0;
  t.mock.method(globalThis, "fetch", async () => {
    calls++;
    return new Response(null, { status: 429, headers: { "retry-after": "3600" } });
  });
  const controller = new AbortController();
  const reason = new Error("stop now");
  let backoff;
  const config = new ConnectionConfig({ retryPolicy: { overallDeadlineSeconds: 0.5 } }).withFreshTransport();
  const cancelled = new ConnectionConfig({ retryPolicy: { onRetry(event) {
    backoff = event.backoffSeconds;
    controller.abort(reason);
  } } }).withFreshTransport();
  try {
    await assert.rejects(config.fetch("http://example.test"), SandboxTimeoutException);
    assert.equal(calls, 1);
    await assert.rejects(cancelled.fetch("http://example.test", { signal: controller.signal }), (err) => err === reason);
    assert.equal(calls, 2);
    assert.equal(backoff, 60);
  } finally {
    await config.closeTransport();
    await cancelled.closeTransport();
  }
});

test("transport retry: a serialized DELETE survives wake replay and a transient failure", async (t) => {
  const requests = [];
  t.mock.method(globalThis, "fetch", async (input, init) => {
    const request = new Request(input, init);
    requests.push([request.method, await request.json()]);
    if (requests.length === 1) {
      return new Response(null, { status: 503, headers: { "opensandbox-wake": "expired", "retry-after": "0" } });
    }
    if (requests.length === 2) {
      return new Response(null, { status: 503, headers: { "retry-after": "0" } });
    }
    return new Response(null, { status: 204 });
  });
  const config = new ConnectionConfig({ wakeRetryEnabled: true, retryPolicy: { maxRetries: 1 } }).withFreshTransport();
  try {
    const client = createEgressClient({ baseUrl: "http://example.test", fetch: config.fetch });
    const body = { rules: [{ target: "example.test" }] };
    const result = await client.DELETE("/policy", { body });
    assert.equal(result.response.status, 204);
    assert.deepEqual(requests, Array.from({ length: 3 }, () => ["DELETE", body]));
  } finally {
    await config.closeTransport();
  }
});

test("transport retry: a terminal rate limit reports Retry-After in seconds", async (t) => {
  t.mock.method(globalThis, "fetch", async () =>
    new Response(null, { status: 429, headers: { "retry-after": "3" } }));
  const manager = SandboxManager.create({ connectionConfig: { retryPolicy: RetryPolicy.disabled() } });
  try {
    await assert.rejects(manager.listSandboxInfos(), (error) =>
      error instanceof SandboxRateLimitException && error.retryAfterSeconds === 3);
  } finally {
    await manager.close();
  }
});

function createSandboxesStub() {
  const calls = [];
  const sandboxes = {
    async listSandboxes(filter) {
      calls.push({ method: "listSandboxes", args: [filter] });
      return { items: [{ id: "sbx-1" }] };
    },
    async patchSandboxMetadata(sandboxId, patch) {
      calls.push({ method: "patchSandboxMetadata", args: [sandboxId, patch] });
      return { id: sandboxId, metadata: { team: "platform" } };
    },
    async getSandbox(sandboxId) {
      calls.push({ method: "getSandbox", args: [sandboxId] });
      return { id: sandboxId };
    },
    async deleteSandbox(sandboxId) {
      calls.push({ method: "deleteSandbox", args: [sandboxId] });
    },
    async pauseSandbox(sandboxId) {
      calls.push({ method: "pauseSandbox", args: [sandboxId] });
    },
    async resumeSandbox(sandboxId) {
      calls.push({ method: "resumeSandbox", args: [sandboxId] });
    },
    async renewSandboxExpiration(sandboxId, body) {
      calls.push({ method: "renewSandboxExpiration", args: [sandboxId, body] });
      return { expiresAt: new Date(body.expiresAt) };
    },
    async createSnapshot(sandboxId, body) {
      calls.push({ method: "createSnapshot", args: [sandboxId, body] });
      return { id: "snap-1", sandboxId, status: { state: "Creating" }, createdAt: new Date() };
    },
    async getSnapshot(snapshotId) {
      calls.push({ method: "getSnapshot", args: [snapshotId] });
      return { id: snapshotId };
    },
    async listSnapshots(filter) {
      calls.push({ method: "listSnapshots", args: [filter] });
      return { items: [{ id: "snap-1" }] };
    },
    async deleteSnapshot(snapshotId) {
      calls.push({ method: "deleteSnapshot", args: [snapshotId] });
    },
  };
  return { sandboxes, calls };
}

test("SandboxManager delegates lifecycle operations and closes its transport", async () => {
  const { sandboxes, calls } = createSandboxesStub();
  const originalClose = ConnectionConfig.prototype.closeTransport;
  let closeCalls = 0;
  // The manager owns the transport it initialized from an uninitialized config.
  ConnectionConfig.prototype.closeTransport = async function () {
    closeCalls += 1;
  };

  const manager = SandboxManager.create({
    adapterFactory: {
      createLifecycleStack() {
        return { sandboxes };
      },
    },
  });

  const list = await manager.listSandboxInfos({
    states: ["Running"],
    metadata: { team: "sdk" },
    page: 2,
    pageSize: 5,
  });
  assert.equal(list.items[0].id, "sbx-1");

  const info = await manager.getSandboxInfo("sbx-42");
  assert.equal(info.id, "sbx-42");

  const patched = await manager.patchSandboxMetadata("sbx-42", {
    team: "platform",
    old: null,
  });
  assert.equal(patched.metadata.team, "platform");

  await manager.pauseSandbox("sbx-42");
  await manager.resumeSandbox("sbx-42");
  await manager.killSandbox("sbx-42");
  const renewed = await manager.renewSandbox("sbx-42", 30);
  assert.ok(renewed.expiresAt instanceof Date);
  const snapshot = await manager.createSnapshot("sbx-42", { name: "before-upgrade", mode: "rootfsOnly" });
  assert.equal(snapshot.id, "snap-1");
  assert.deepEqual(
    calls.find((entry) => entry.method === "createSnapshot").args,
    ["sbx-42", { name: "before-upgrade", mode: "rootfsOnly" }],
  );
  const snapshots = await manager.listSnapshots({
    sandboxId: "sbx-42",
    name: "toolchain:node@rev-1",
    states: ["Ready"],
  });
  assert.equal(snapshots.items[0].id, "snap-1");
  const loadedSnapshot = await manager.getSnapshot("snap-1");
  assert.equal(loadedSnapshot.id, "snap-1");
  await manager.deleteSnapshot("snap-1");
  await manager.close();

  assert.deepEqual(
    calls.map((entry) => entry.method),
    [
      "listSandboxes",
      "getSandbox",
      "patchSandboxMetadata",
      "pauseSandbox",
      "resumeSandbox",
      "deleteSandbox",
      "renewSandboxExpiration",
      "createSnapshot",
      "listSnapshots",
      "getSnapshot",
      "deleteSnapshot",
    ],
  );
  assert.deepEqual(calls[0].args[0], {
    states: ["Running"],
    metadata: { team: "sdk" },
    page: 2,
    pageSize: 5,
  });
  assert.deepEqual(calls[2].args, ["sbx-42", { team: "platform", old: null }]);
  assert.equal(calls[6].args[0], "sbx-42");
  assert.ok(typeof calls[6].args[1].expiresAt === "string");
  assert.ok(Number.isFinite(Date.parse(calls[6].args[1].expiresAt)));
  assert.deepEqual(calls[7].args, ["sbx-42", { name: "before-upgrade", mode: "rootfsOnly" }]);
  assert.deepEqual(calls[8].args[0], {
    sandboxId: "sbx-42",
    name: "toolchain:node@rev-1",
    states: ["Ready"],
  });
  assert.equal(calls[9].args[0], "snap-1");
  assert.equal(calls[10].args[0], "snap-1");
  assert.equal(closeCalls, 1);
  ConnectionConfig.prototype.closeTransport = originalClose;
});

test("SandboxManager.close leaves caller-initialized transports open", async () => {
  const { sandboxes } = createSandboxesStub();
  // Caller-initialized configs may back other SDK resources.
  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
  }).withTransportIfMissing();
  let closeCalls = 0;
  connectionConfig.closeTransport = async () => {
    closeCalls += 1;
  };

  const manager = SandboxManager.create({
    connectionConfig,
    adapterFactory: {
      createLifecycleStack() {
        return { sandboxes };
      },
    },
  });
  await manager.close();

  assert.equal(closeCalls, 0);
  await connectionConfig.closeTransport();
});
