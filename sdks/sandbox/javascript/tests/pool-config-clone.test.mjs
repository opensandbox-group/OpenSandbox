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

import { propagation, trace } from "@opentelemetry/api";
import {
  ConnectionConfig,
  InMemoryPoolStateStore,
  SandboxPool,
  SandboxPoolManager,
} from "../dist/index.js";

async function eventually(check, timeoutMs = 2_000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (await check()) return;
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
  assert.fail("condition did not become true before timeout");
}

function fakeSandbox(id) {
  return {
    id,
    async isHealthy() { return true; },
    async renew() {},
    async kill() {},
    async close() {},
  };
}

test("SandboxPool preserves wakeRetry options when cloning ConnectionConfig (untraced)", async () => {
  const original = new ConnectionConfig({
    domain: "localhost:8080",
    wakeRetryEnabled: false,
    wakeMaxAttempts: 2,
    wakeOverallDeadlineSeconds: 15,
  });

  let seenConnectionConfig;
  let seenCreateConnectionConfig;
  const pool = SandboxPool.create({
    poolName: "wake-retry-untraced",
    maxIdle: 1,
    connectionConfig: original,
    creationSpec: { image: "test" },
    sandboxCreator: async (context) => {
      seenConnectionConfig = context.connectionConfig;
      seenCreateConnectionConfig = context.createConnectionConfig;
      return fakeSandbox("sbx-1");
    },
    warmupHealthCheck: async () => true,
  });

  try {
    await pool.start();
    await eventually(async () => (await pool.snapshot()).idleCount === 1);
    assert.notEqual(seenConnectionConfig, original);
    assert.deepEqual(seenConnectionConfig.wakeRetry, {
      enabled: false,
      maxAttempts: 2,
      overallDeadlineSeconds: 15,
    });
    assert.deepEqual(seenCreateConnectionConfig.wakeRetry, {
      enabled: false,
      maxAttempts: 2,
      overallDeadlineSeconds: 15,
    });
  } finally {
    await pool.shutdown(false);
  }
});

test("SandboxPool and PoolTracer preserve wakeRetry options including null deadline when tracing is enabled", async () => {
  trace.setGlobalTracerProvider({
    getTracer() {
      return {
        startActiveSpan(_name, _options, callback) {
          return callback({
            setAttribute() { return this; },
            setStatus() { return this; },
            recordException() {},
            end() {},
          });
        },
      };
    },
  });
  propagation.setGlobalPropagator({
    fields: () => ["traceparent"],
    inject(_context, carrier, setter) {
      setter.set(carrier, "traceparent", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01");
    },
    extract(context) { return context; },
  });

  const original = new ConnectionConfig({
    domain: "localhost:8080",
    enableTracing: true,
    wakeRetryEnabled: false,
    wakeMaxAttempts: 3,
    wakeOverallDeadlineSeconds: null,
  });

  let seenCreateConnectionConfig;
  const pool = SandboxPool.create({
    poolName: "wake-retry-traced",
    maxIdle: 1,
    connectionConfig: original,
    creationSpec: { image: "test" },
    sandboxCreator: async (context) => {
      seenCreateConnectionConfig = context.createConnectionConfig;
      return fakeSandbox("sbx-traced");
    },
    warmupHealthCheck: async () => true,
  });

  try {
    await pool.start();
    await eventually(async () => (await pool.snapshot()).idleCount === 1);
    assert.equal(
      seenCreateConnectionConfig.headers.traceparent,
      "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
    );
    assert.deepEqual(seenCreateConnectionConfig.wakeRetry, {
      enabled: false,
      maxAttempts: 3,
      overallDeadlineSeconds: null,
    });
  } finally {
    await pool.shutdown(false);
  }
});

test("SandboxPoolManager preserves wakeRetry options when cloning ConnectionConfig", async () => {
  const original = new ConnectionConfig({
    domain: "localhost:8080",
    wakeRetryEnabled: false,
    wakeMaxAttempts: 2,
    wakeOverallDeadlineSeconds: null,
  });

  let capturedConfig;
  const store = new InMemoryPoolStateStore();
  await store.putIdle("pool-a", "sbx-1");

  const manager = SandboxPoolManager.create({
    stateStore: store,
    connectionConfig: original,
    adapterFactory: {
      createLifecycleStack({ connectionConfig }) {
        capturedConfig = connectionConfig;
        return {
          sandboxes: {
            async deleteSandbox() {},
          },
        };
      },
      createExecutionStack() {
        throw new Error("not expected");
      },
    },
  });

  await manager.destroy("pool-a");
  assert.ok(capturedConfig);
  assert.notEqual(capturedConfig, original);
  assert.deepEqual(capturedConfig.wakeRetry, {
    enabled: false,
    maxAttempts: 2,
    overallDeadlineSeconds: null,
  });
});
