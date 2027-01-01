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

import {
  ConnectionConfig,
  InvalidArgumentException,
  Sandbox,
  SandboxReadyTimeoutException,
} from "../dist/index.js";
import { SandboxesAdapter } from "../dist/internal.js";

const MAX_TIMER_MS = 2 ** 31 - 1;
const DAY_SECONDS = 24 * 60 * 60;

function createHarness() {
  const calls = [];
  const client = {
    async POST(path) {
      calls.push(`POST ${path}`);
      return {
        data: {
          id: "sbx-1",
          status: { state: "Running" },
          createdAt: "2026-01-02T03:04:05Z",
          entrypoint: ["sleep", "600"],
        },
        response: new Response(null, { status: 202 }),
      };
    },
    async GET(path) {
      calls.push(`GET ${path}`);
      // Stay in flight long enough for an overflowed timer to fire first.
      await new Promise((resolve) => setTimeout(resolve, 20));
      return {
        data: { endpoint: "sandbox.test:44772", headers: {} },
        response: new Response(null, { status: 200 }),
      };
    },
    async DELETE(path) {
      calls.push(`DELETE ${path}`);
      return { response: new Response(null, { status: 204 }) };
    },
  };
  const sandboxes = new SandboxesAdapter(client);
  const adapterFactory = {
    createLifecycleStack: () => ({ sandboxes }),
    createExecdStack: () => ({
      commands: {},
      files: {},
      health: {
        async ping() {
          calls.push("ping");
          return true;
        },
      },
      metrics: {},
    }),
    createEgressStack: () => ({ egress: {} }),
    createNetworkPolicyStack: () => ({ egress: {} }),
  };
  const connectionConfig = new ConnectionConfig({ domain: "sandbox.test", disableMetrics: true });
  return { calls, options: { adapterFactory, connectionConfig } };
}

const operations = {
  create: (options) => Sandbox.create({ image: "python:3.12", ...options }),
  createFromTemplate: (options) =>
    Sandbox.createFromTemplate({ templateId: "tpl-1", timeoutSeconds: 600, ...options }),
};

for (const [name, run] of Object.entries(operations)) {
  for (const readyTimeoutSeconds of [0, -1, NaN, Infinity]) {
    for (const skipHealthCheck of [false, true]) {
      test(`Sandbox.${name} rejects readyTimeoutSeconds ${readyTimeoutSeconds} before any request (skipHealthCheck=${skipHealthCheck})`, async () => {
        const { calls, options } = createHarness();

        await assert.rejects(
          run({ ...options, readyTimeoutSeconds, skipHealthCheck }),
          InvalidArgumentException,
        );
        assert.deepEqual(calls, []);
      });
    }
  }

  // 1e9 seconds is above the setTimeout() limit, and Number.MAX_VALUE
  // overflows to Infinity when converted to milliseconds.
  for (const readyTimeoutSeconds of [5, 1e9, Number.MAX_VALUE]) {
    test(`Sandbox.${name} becomes ready with readyTimeoutSeconds ${readyTimeoutSeconds}`, async () => {
      const { calls, options } = createHarness();

      const sandbox = await run({ ...options, readyTimeoutSeconds });
      try {
        assert.equal(sandbox.id, "sbx-1");
        assert.equal(calls[0], "POST /sandboxes");
        assert.equal(calls.at(-1), "ping");
        assert.ok(!calls.some((call) => call.startsWith("DELETE")));
      } finally {
        await sandbox.close();
      }
    });
  }
}

/** Replace the clock and timers, so a test can move past the setTimeout() limit. */
function mockTimers(t) {
  let now = 0;
  let pending;
  t.mock.method(performance, "now", () => now);
  t.mock.method(globalThis, "setTimeout", (callback, delay) => {
    pending = { callback, delay };
    return pending;
  });
  t.mock.method(globalThis, "clearTimeout", (timer) => {
    if (timer === pending) pending = undefined;
  });
  const settle = () => new Promise((resolve) => setImmediate(resolve));
  return {
    settle,
    delay: () => pending?.delay,
    async fire() {
      const { callback, delay } = pending;
      pending = undefined;
      now += delay;
      callback();
      await settle();
    },
  };
}

async function connectWithoutHealthCheck() {
  const { options } = createHarness();
  return Sandbox.connect({ ...options, sandboxId: "sbx-1", skipHealthCheck: true });
}

test("a health check in flight times out at the deadline, not at the timer limit", async (t) => {
  const sandbox = await connectWithoutHealthCheck();
  try {
    const timers = mockTimers(t);
    const readyTimeoutSeconds = 30 * DAY_SECONDS;
    let error;
    const waiting = sandbox
      .waitUntilReady({
        readyTimeoutSeconds,
        pollingIntervalMillis: 200,
        healthCheck: () => new Promise(() => {}),
      })
      .catch((reason) => { error = reason; });
    await timers.settle();

    assert.equal(timers.delay(), MAX_TIMER_MS);
    await timers.fire();
    assert.equal(error, undefined);

    assert.equal(timers.delay(), readyTimeoutSeconds * 1000 - MAX_TIMER_MS);
    await timers.fire();
    await waiting;
    assert.ok(error instanceof SandboxReadyTimeoutException);
  } finally {
    t.mock.restoreAll();
    await sandbox.close();
  }
});

test("a polling interval above the timer limit does not poll in a tight loop", async (t) => {
  const sandbox = await connectWithoutHealthCheck();
  try {
    const timers = mockTimers(t);
    let attempts = 0;
    const waiting = sandbox.waitUntilReady({
      readyTimeoutSeconds: 40 * DAY_SECONDS,
      pollingIntervalMillis: 30 * DAY_SECONDS * 1000,
      healthCheck: () => ++attempts === 2,
    });
    await timers.settle();

    assert.equal(attempts, 1);
    assert.equal(timers.delay(), MAX_TIMER_MS);
    await timers.fire();
    await waiting;
    assert.equal(attempts, 2);
  } finally {
    t.mock.restoreAll();
    await sandbox.close();
  }
});
