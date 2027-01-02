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
  AcquirePolicy,
  ConnectionConfig,
  InMemoryPoolStateStore,
  PoolEmptyException,
  PoolAcquireFailedException,
  PoolDestroyedException,
  PoolLifecycleState,
  PoolNotRunningException,
  PoolStateStoreUnavailableException,
  PooledSandboxCreateReason,
  Sandbox,
  SandboxApiException,
  SandboxPool,
  SandboxReadyTimeoutException,
} from "../dist/index.js";

async function eventually(check, timeoutMs = 2_000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (await check()) return;
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
  assert.fail("condition did not become true before timeout");
}

function createPoolFixture({ healthById = {}, renewFailureIds = new Set(), sdkSandbox = false } = {}) {
  const calls = [];
  const sandboxes = {
    async createSandbox(request) {
      calls.push({ method: "create", request });
      return { id: "direct-1" };
    },
    async getSandboxEndpoint(sandboxId, port) {
      calls.push({ method: "endpoint", sandboxId, port });
      return { endpoint: `${sandboxId}.internal:${port}`, headers: {} };
    },
    async renewSandboxExpiration(sandboxId, body) {
      calls.push({ method: "renew", sandboxId, body });
      if (renewFailureIds.has(sandboxId)) throw new Error("renew failed");
      return { expiresAt: new Date(body.expiresAt) };
    },
    async deleteSandbox(sandboxId) {
      calls.push({ method: "kill", sandboxId });
    },
  };
  const adapterFactory = {
    createLifecycleStack() {
      return { sandboxes };
    },
    createExecdStack({ execdBaseUrl }) {
      const sandboxId = new URL(execdBaseUrl).hostname.split(".")[0];
      return {
        commands: {},
        files: {},
        health: {
          async ping(signal) {
            const probe = healthById[sandboxId];
            return typeof probe === "function" ? await probe(signal) : probe ?? true;
          },
        },
        metrics: {},
      };
    },
    createEgressStack() {
      return { egress: {} };
    },
  };
  const connectionConfig = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    disableMetrics: true,
  });
  let nextId = 0;
  const created = [];
  const sandboxCreator = async () => {
    const id = `warm-${++nextId}`;
    const sandbox = sdkSandbox ? await Sandbox.connect({
      sandboxId: id,
      connectionConfig,
      adapterFactory,
      skipHealthCheck: true,
    }) : {
      id,
      async isHealthy() {
        const probe = healthById[id];
        return typeof probe === "function" ? await probe() : probe ?? true;
      },
      async close() {},
    };
    sandbox.renew = async (timeoutSeconds) => { calls.push({ method: "warmup-renew", id, timeoutSeconds }); };
    sandbox.kill = async () => { calls.push({ method: "creator-kill", id }); };
    const close = sandbox.close.bind(sandbox);
    sandbox.close = async () => {
      calls.push({ method: "creator-close", id });
      await close();
    };
    created.push(sandbox);
    return sandbox;
  };

  return { adapterFactory, calls, connectionConfig, created, sandboxCreator, sandboxes };
}

function deferred() {
  let resolve;
  const promise = new Promise((done) => { resolve = done; });
  return { promise, resolve };
}

async function within(promise, timeoutMs = 1_000) {
  let timer;
  try {
    return await Promise.race([
      promise,
      new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error("operation did not settle")), timeoutMs);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

for (const creator of ["SDK instance", "custom object"]) {
  const sdkSandbox = creator === "SDK instance";

  test(`pool readiness bounds polling delays during acquire (${creator})`, async (t) => {
    const fixture = createPoolFixture({ sdkSandbox, healthById: { "warm-1": false } });
    const pool = SandboxPool.create({
      poolName: "poll-budget-pool", maxIdle: 0,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
      sandboxCreator: fixture.sandboxCreator,
      acquireReadyTimeoutSeconds: 0.02,
      acquireHealthCheckPollingIntervalMillis: 2_000,
    });
    t.after(() => pool.shutdown(false));
    await pool.start();

    await assert.rejects(within(pool.acquire()), SandboxReadyTimeoutException);
    assert.equal(fixture.calls.filter(call => call.method === "creator-kill").length, 1);
    assert.equal(fixture.calls.filter(call => call.method === "creator-close").length, 1);
    assert.equal((await pool.snapshot()).inFlightOperations, 0);
  });

  for (const source of ["built-in", "custom"]) {
    for (const fromIdle of [false, true]) {
      if (fromIdle && !sdkSandbox) continue; // Idle acquisition always reconnects an SDK instance.
      test(`pool readiness times out a pending ${source} probe on ${fromIdle ? "idle" : "direct"} acquire (${creator})`, async (t) => {
        const pending = deferred();
        let probeSignal;
        const probe = (signal) => { probeSignal = signal; return pending.promise; };
        const id = fromIdle ? "idle" : "warm-1";
        const fixture = createPoolFixture({ sdkSandbox, healthById: source === "built-in" ? { [id]: probe } : {} });
        const store = new InMemoryPoolStateStore();
        const pool = SandboxPool.create({
          poolName: "pending-probe-pool", maxIdle: 0, stateStore: store,
          connectionConfig: fixture.connectionConfig,
          creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
          sandboxCreator: fixture.sandboxCreator,
          acquireReadyTimeoutSeconds: 0.02,
          acquireHealthCheck: source === "custom" ? () => pending.promise : undefined,
        });
        t.after(async () => {
          pending.resolve(true);
          await pool.shutdown(false);
        });
        await pool.start();
        if (fromIdle) await store.putIdle("pending-probe-pool", id);

        await assert.rejects(within(pool.acquire({
          policy: fromIdle ? AcquirePolicy.FAIL_FAST : AcquirePolicy.DIRECT_CREATE,
          sandboxTimeoutSeconds: 60,
        })), error => fromIdle
          ? error instanceof PoolAcquireFailedException && error.cause instanceof SandboxReadyTimeoutException
          : error instanceof SandboxReadyTimeoutException);
        if (source === "built-in" && (sdkSandbox || fromIdle)) assert.equal(probeSignal.aborted, true);
        await eventually(() => fixture.calls.some(call =>
          fromIdle ? call.method === "kill" && call.sandboxId === id : call.method === "creator-kill" && call.id === id));
        pending.resolve(true);
        await new Promise(resolve => setImmediate(resolve));
        assert.equal(fixture.calls.some(call => call.method === "renew" || call.method === "warmup-renew"), false);
        assert.equal((await pool.snapshot()).inFlightOperations, 0);
      });
    }

    test(`pool readiness cancels an in-flight ${source} probe with the caller's reason (${creator})`, async (t) => {
      const pending = deferred();
      const started = deferred();
      let probeSignal;
      const probe = (signal) => {
        probeSignal = signal;
        started.resolve();
        return pending.promise;
      };
      const fixture = createPoolFixture({ sdkSandbox, healthById: source === "built-in" ? { "warm-1": probe } : {} });
      const pool = SandboxPool.create({
        poolName: "cancel-probe-pool", maxIdle: 0,
        connectionConfig: fixture.connectionConfig,
        creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
        sandboxCreator: fixture.sandboxCreator,
        acquireHealthCheck: source === "custom" ? () => probe() : undefined,
      });
      t.after(async () => {
        pending.resolve(true);
        await pool.shutdown(false);
      });
      await pool.start();
      const controller = new AbortController();
      const reason = new Error("request canceled");
      const acquire = pool.acquire({ signal: controller.signal, sandboxTimeoutSeconds: 60 });
      await within(started.promise);
      controller.abort(reason);

      await assert.rejects(within(acquire), error => error === reason);
      if (source === "built-in" && sdkSandbox) assert.equal(probeSignal.aborted, true);
      assert.equal(fixture.calls.filter(call => call.method === "creator-kill").length, 1);
      assert.equal(fixture.calls.filter(call => call.method === "creator-close").length, 1);
      pending.resolve(true);
      await new Promise(resolve => setImmediate(resolve));
      assert.equal(fixture.calls.some(call => call.method === "warmup-renew"), false);
      assert.equal((await pool.snapshot()).inFlightOperations, 0);
    });
  }

  test(`pool readiness releases a stalled warmup so the pool can replenish (${creator})`, async (t) => {
    const pending = deferred();
    const fixture = createPoolFixture({ sdkSandbox });
    const pool = SandboxPool.create({
      poolName: "warmup-recovery-pool", maxIdle: 1,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
      sandboxCreator: fixture.sandboxCreator,
      warmupReadyTimeoutSeconds: 0.02,
      warmupHealthCheck: sandbox => sandbox.id === "warm-1" ? pending.promise : true,
    });
    t.after(async () => {
      pending.resolve(true);
      await pool.shutdown(false);
    });
    await pool.start();
    await eventually(async () => (await pool.snapshot()).idleCount === 1);

    assert.deepEqual((await pool.snapshotIdleEntries()).map(entry => entry.sandboxId), ["warm-2"]);
    assert.equal(fixture.calls.filter(call => call.method === "creator-kill" && call.id === "warm-1").length, 1);
    assert.equal(fixture.calls.filter(call => call.method === "creator-close" && call.id === "warm-1").length, 1);
    pending.resolve(true);
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(fixture.calls.some(call => call.method === "warmup-renew" && call.id === "warm-1"), false);
    assert.equal((await pool.snapshot()).inFlightOperations, 0);
  });
}

for (const source of ["idle acquire", "direct create", "warmup"]) {
  test(`pool ready timeout bounds the endpoint lookup (${source})`, async (t) => {
    const fixture = createPoolFixture();
    const endpoint = deferred();
    fixture.sandboxes.getSandboxEndpoint = () => endpoint.promise;
    const store = new InMemoryPoolStateStore();
    const pool = SandboxPool.create({
      poolName: "endpoint-timeout-pool",
      maxIdle: source === "warmup" ? 1 : 0,
      stateStore: store,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
      ...(source === "warmup" ? { warmupReadyTimeoutSeconds: 0.02 } : { acquireReadyTimeoutSeconds: 0.02 }),
    });
    t.after(() => pool.shutdown(false));
    await pool.start();

    if (source === "idle acquire") {
      await store.putIdle("endpoint-timeout-pool", "idle-1");
      await assert.rejects(
        within(pool.acquire({ policy: AcquirePolicy.FAIL_FAST })),
        error => error instanceof PoolAcquireFailedException && error.cause instanceof SandboxReadyTimeoutException,
      );
    } else if (source === "direct create") {
      await assert.rejects(within(pool.acquire()), SandboxReadyTimeoutException);
    }
    const sandboxId = source === "idle acquire" ? "idle-1" : "direct-1";
    await eventually(() => fixture.calls.some(call => call.method === "kill" && call.sandboxId === sandboxId));
  });
}

test("InMemoryPoolStateStore atomically takes idle entries in FIFO order", async () => {
  const store = new InMemoryPoolStateStore();
  await store.setIdleEntryTtl("pool", 60);
  await store.putIdle("pool", "one");
  await store.putIdle("pool", "two");
  await store.putIdle("pool", "one");

  const [first, second] = await Promise.all([
    store.tryTakeIdle("pool"),
    store.tryTakeIdle("pool"),
  ]);
  assert.deepEqual([first, second], ["one", "two"]);
  assert.equal(await store.tryTakeIdle("pool"), undefined);
});

test("InMemoryPoolStateStore enforces TTL filtering and primary ownership", async () => {
  const store = new InMemoryPoolStateStore();
  await store.setIdleEntryTtl("pool", 10);
  await store.putIdle("pool", "near-expiry");

  const taken = await store.tryTakeIdleWithMinTtl("pool", 20);
  assert.equal(taken.sandboxId, undefined);
  assert.deepEqual(taken.discardedAliveSandboxIds, ["near-expiry"]);

  assert.equal(await store.tryAcquirePrimaryLock("pool", "owner-a", 60), true);
  assert.equal(await store.tryAcquirePrimaryLock("pool", "owner-b", 60), false);
  assert.equal(await store.renewPrimaryLock("pool", "owner-b", 60), false);
  assert.equal(await store.tryAcquirePrimaryLock("pool", "owner-b", 60), false);
  await store.releasePrimaryLock("pool", "owner-a");
  assert.equal(await store.tryAcquirePrimaryLock("pool", "owner-b", 60), true);
});

test("InMemoryPoolStateStore removes stale FIFO positions before an id is reused", async () => {
  const store = new InMemoryPoolStateStore();
  await store.putIdle("pool", "one");
  await store.putIdle("pool", "two");
  await store.removeIdle("pool", "one");
  await store.putIdle("pool", "one");

  assert.equal(await store.tryTakeIdle("pool"), "two");
  assert.equal(await store.tryTakeIdle("pool"), "one");
});

test("concurrent start calls wait for the same initialization", async () => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const setMaxIdle = store.setMaxIdle.bind(store);
  let setMaxIdleCalls = 0;
  let initializationStarted;
  const started = new Promise((resolve) => { initializationStarted = resolve; });
  let releaseInitialization;
  const gate = new Promise((resolve) => { releaseInitialization = resolve; });
  store.setMaxIdle = async (...args) => {
    setMaxIdleCalls += 1;
    initializationStarted();
    await gate;
    await setMaxIdle(...args);
  };
  const pool = SandboxPool.create({
    poolName: "concurrent-start-pool",
    maxIdle: 0,
    stateStore: store,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });

  const firstStart = pool.start();
  let secondStartDone = false;
  const secondStart = pool.start().then(() => { secondStartDone = true; });
  await started;
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.equal(secondStartDone, false);

  releaseInitialization();
  await Promise.all([firstStart, secondStart]);
  assert.equal(setMaxIdleCalls, 1);
  assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.RUNNING);
  await pool.shutdown();
});

test("SandboxPool warms, acquires, renews, and replenishes an idle sandbox", async () => {
  const fixture = createPoolFixture();
  const pool = SandboxPool.create({
    poolName: "unit-pool",
    maxIdle: 2,
    warmupConcurrency: 2,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });

  await pool.start();
  await eventually(async () => (await pool.snapshot()).idleCount === 2);

  const sandbox = await pool.acquire({ sandboxTimeoutSeconds: 90 });
  assert.equal(sandbox.id, "warm-1");
  assert.ok(fixture.calls.some((call) => call.method === "renew" && call.sandboxId === "warm-1"));

  await eventually(async () => (await pool.snapshot()).idleCount === 2);
  assert.equal(fixture.created.length, 3);
  await sandbox.close();
  await pool.shutdown();
  assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.STOPPED);
});

test("SandboxPool does not close a caller-initialized connection transport", async () => {
  const fixture = createPoolFixture();
  const suppliedConfig = fixture.connectionConfig.withTransportIfMissing();
  const closeTransport = suppliedConfig.closeTransport.bind(suppliedConfig);
  let closeCalls = 0;
  suppliedConfig.closeTransport = async () => {
    closeCalls += 1;
    await closeTransport();
  };
  const pool = SandboxPool.create({
    poolName: "transport-ownership-pool",
    maxIdle: 1,
    connectionConfig: suppliedConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });

  try {
    await pool.start();
    await eventually(async () => (await pool.snapshot()).idleCount === 1);
    await pool.shutdown();
    assert.equal(closeCalls, 0);
  } finally {
    await pool.shutdown(false).catch(() => undefined);
    await suppliedConfig.closeTransport();
  }
});

test("SandboxPool renews primary ownership while warmup creation is in flight", async () => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const renewPrimaryLock = store.renewPrimaryLock.bind(store);
  let renewCount = 0;
  store.renewPrimaryLock = async (...args) => {
    renewCount += 1;
    return renewPrimaryLock(...args);
  };
  let creatorStarted;
  const started = new Promise((resolve) => { creatorStarted = resolve; });
  let releaseCreator;
  const gate = new Promise((resolve) => { releaseCreator = resolve; });
  const pool = SandboxPool.create({
    poolName: "heartbeat-pool",
    maxIdle: 1,
    stateStore: store,
    primaryLockTtlSeconds: 0.3,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: async (context) => {
      creatorStarted();
      await gate;
      return fixture.sandboxCreator(context);
    },
  });

  await pool.start();
  await started;
  await eventually(() => renewCount >= 2);
  releaseCreator();
  await eventually(async () => (await pool.snapshot()).idleCount === 1);
  await pool.shutdown();
});

test("SandboxPool fail-fast acquire reports an empty pool", async () => {
  const fixture = createPoolFixture();
  const pool = SandboxPool.create({
    poolName: "empty-pool",
    maxIdle: 0,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  await pool.start();
  await assert.rejects(
    pool.acquire({ policy: AcquirePolicy.FAIL_FAST }),
    PoolEmptyException,
  );
  await pool.shutdown();
});

test("direct-create fallback uses the pool idle TTL before applying the acquired TTL", async () => {
  const fixture = createPoolFixture();
  const pool = SandboxPool.create({
    poolName: "direct-pool",
    maxIdle: 0,
    idleTimeoutSeconds: 120,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
  });
  await pool.start();

  const sandbox = await pool.acquire({ sandboxTimeoutSeconds: 45 });
  assert.equal(sandbox.id, "direct-1");
  assert.equal(fixture.calls.find((call) => call.method === "create").request.timeout, 120);
  assert.ok(fixture.calls.some((call) => call.method === "renew" && call.sandboxId === "direct-1"));
  await sandbox.close();
  await pool.shutdown();
});

test("custom creator receives the cross-language direct-create reason", async () => {
  const fixture = createPoolFixture();
  let createContext;
  const pool = SandboxPool.create({
    poolName: "creator-context-pool",
    maxIdle: 0,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: async (context) => {
      createContext = context;
      return fixture.sandboxCreator(context);
    },
  });
  await pool.start();

  const sandbox = await pool.acquire();
  assert.equal(createContext.reason, PooledSandboxCreateReason.DIRECT_CREATE);
  await sandbox.close();
  await pool.shutdown();
});

test("SandboxPool resize and releaseAllIdle update observable state", async () => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const pool = SandboxPool.create({
    poolName: "resize-pool",
    maxIdle: 1,
    stateStore: store,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  await pool.start();
  await eventually(async () => (await pool.snapshot()).idleCount === 1);
  await pool.resize(2);
  await eventually(async () => (await pool.snapshot()).idleCount === 2);
  await store.setMaxIdle("resize-pool", 0);
  assert.equal(await pool.releaseAllIdle(), 2);
  assert.equal((await pool.snapshot()).idleCount, 0);
  await pool.shutdown(false);
});

test("retry-next-idle skips an unhealthy sandbox without duplicating acquisition", async () => {
  const fixture = createPoolFixture({ healthById: { bad: false, good: true } });
  const store = new InMemoryPoolStateStore();
  const pool = SandboxPool.create({
    poolName: "retry-pool",
    maxIdle: 0,
    stateStore: store,
    maxAcquireRetries: 2,
    acquireReadyTimeoutSeconds: 0.01,
    acquireHealthCheckPollingIntervalMillis: 1,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  await pool.start();
  await store.putIdle("retry-pool", "bad");
  await store.putIdle("retry-pool", "good");

  const sandbox = await pool.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE });
  assert.equal(sandbox.id, "good");
  await eventually(async () => fixture.calls.some((call) => call.method === "kill" && call.sandboxId === "bad"));
  assert.equal(await store.tryTakeIdle("retry-pool"), undefined);
  await sandbox.close();
  await pool.shutdown();
});

for (const [policy, creates] of [
  [AcquirePolicy.DIRECT_CREATE, true],
  [AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE, true],
  [AcquirePolicy.FAIL_FAST, false],
  [AcquirePolicy.RETRY_NEXT_IDLE, false],
]) {
  test(`acquire honors ${policy} when the store fails during idle connect`, async (t) => {
    const fixture = createPoolFixture();
    const store = new InMemoryPoolStateStore();
    const poolName = "outage-pool";
    const pool = SandboxPool.create({
      poolName,
      maxIdle: 0,
      stateStore: store,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    });
    t.after(() => pool.shutdown());
    await pool.start();
    await store.setIdleEntryTtl(poolName, 30);
    await store.putIdle(poolName, "near-expiry");
    await store.setIdleEntryTtl(poolName, 600);
    await store.putIdle(poolName, "stale");
    await store.putIdle(poolName, "next");

    const outage = new PoolStateStoreUnavailableException("getDestroyState");
    const getEndpoint = fixture.sandboxes.getSandboxEndpoint;
    fixture.sandboxes.getSandboxEndpoint = async (id, port) => {
      if (id !== "stale") return getEndpoint(id, port);
      store.getDestroyState = async () => { throw outage; };
      throw new Error("idle connect failed");
    };

    const acquire = pool.acquire({ policy, minRemainingTtlSeconds: 60 });
    if (creates) {
      const sandbox = await acquire;
      assert.equal(sandbox.id, "direct-1");
      await sandbox.close();
    } else {
      await assert.rejects(acquire, error => error === outage);
    }

    await eventually(async () => (await pool.snapshot()).inFlightOperations === 0);
    assert.equal(fixture.calls.filter(call => call.method === "create").length, creates ? 1 : 0);
    const kills = fixture.calls.filter(call => call.method === "kill").map(call => call.sandboxId);
    assert.deepEqual(kills.sort(), ["near-expiry", "stale"]);
    assert.deepEqual((await pool.snapshotIdleEntries()).map(entry => entry.sandboxId), ["next"]);
  });
}

for (const phase of ["before", "after"]) {
  test(`caller cancels ${phase} fallback creation during a store outage`, async (t) => {
    const fixture = createPoolFixture();
    const store = new InMemoryPoolStateStore();
    const controller = new AbortController();
    const reason = new Error("caller canceled");
    const pool = SandboxPool.create({
      poolName: "cancel-fallback",
      maxIdle: 0,
      stateStore: store,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
      sandboxCreator: fixture.sandboxCreator,
    });
    t.after(() => pool.shutdown());
    await pool.start();
    await store.putIdle("cancel-fallback", "stale");
    fixture.sandboxes.getSandboxEndpoint = async () => {
      store.getDestroyState = async () => {
        if (phase === "before" || fixture.created.length > 0) controller.abort(reason);
        throw new PoolStateStoreUnavailableException("getDestroyState");
      };
      throw new Error("idle connect failed");
    };

    await assert.rejects(pool.acquire({ signal: controller.signal }), error => error === reason);
    const expected = phase === "before" ? 0 : 1;
    assert.equal(fixture.created.length, expected);
    assert.equal(fixture.calls.filter(call => call.method === "creator-kill").length, expected);
    assert.equal(fixture.calls.filter(call => call.method === "creator-close").length, expected);
  });
}

for (const [change, ErrorType] of [["is destroyed", PoolDestroyedException], ["state is unknown", PoolStateStoreUnavailableException]]) {
  test(`pool acquire does not hand out an idle sandbox when the pool ${change}`, async (t) => {
    const store = new InMemoryPoolStateStore();
    const fixture = createPoolFixture({
      healthById: {
        "idle-1": async () => {
          if (ErrorType === PoolDestroyedException) await store.beginDestroy("changed-pool", "manager");
          else store.getDestroyState = async () => { throw new PoolStateStoreUnavailableException("getDestroyState"); };
          return true;
        },
      },
    });
    const pool = SandboxPool.create({
      poolName: "changed-pool", maxIdle: 0, stateStore: store,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    });
    t.after(() => pool.shutdown(false));
    await pool.start();
    await store.putIdle("changed-pool", "idle-1");

    await assert.rejects(pool.acquire(), ErrorType);
    assert.equal(fixture.calls.filter(call => call.method === "kill" && call.sandboxId === "idle-1").length, 1);
  });
}

test("acquire stops after the first idle sandbox rejects ping credentials", async (t) => {
  for (const statusCode of [401, 403]) {
    const error = new SandboxApiException({ message: "ping denied", statusCode });
    const denied = () => { throw error; };
    const fixture = createPoolFixture({ healthById: { first: denied, second: denied, "direct-1": denied } });
    const store = new InMemoryPoolStateStore();
    const poolName = "auth-pool";
    const pool = SandboxPool.create({
      poolName, maxIdle: 0, stateStore: store,
      connectionConfig: fixture.connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    });
    t.after(() => pool.shutdown());
    await pool.start();
    await store.putIdle(poolName, "first");
    await store.putIdle(poolName, "second");

    await assert.rejects(pool.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE }), e => e === error);
    await eventually(async () => (await pool.snapshot()).inFlightOperations === 0);
    assert.deepEqual(fixture.calls.filter(call => call.method === "kill").map(call => call.sandboxId), ["first"]);
    assert.deepEqual((await pool.snapshotIdleEntries()).map(entry => entry.sandboxId), ["second"]);
    assert.equal(fixture.calls.some(call => call.method === "create"), false);
  }
});

test("pool shutdown during acquire takes precedence over a ping auth error", async (t) => {
  let pool;
  const denied = () => {
    void pool.shutdown();
    throw new SandboxApiException({ message: "ping denied", statusCode: 401 });
  };
  const fixture = createPoolFixture({ healthById: { first: denied } });
  const store = new InMemoryPoolStateStore();
  pool = SandboxPool.create({
    poolName: "auth-shutdown", maxIdle: 0, stateStore: store,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
  });
  t.after(() => pool.shutdown());
  await pool.start();
  await store.putIdle("auth-shutdown", "first");

  await assert.rejects(pool.acquire(), PoolNotRunningException);
});

test("renew failure is terminal and does not consume another idle sandbox", async () => {
  const fixture = createPoolFixture({ renewFailureIds: new Set(["first"]) });
  const store = new InMemoryPoolStateStore();
  const tryTakeIdleWithMinTtl = store.tryTakeIdleWithMinTtl.bind(store);
  const acquiredIds = [];
  store.tryTakeIdleWithMinTtl = async (...args) => {
    const result = await tryTakeIdleWithMinTtl(...args);
    acquiredIds.push(result.sandboxId);
    return result;
  };
  const pool = SandboxPool.create({
    poolName: "renew-pool",
    maxIdle: 0,
    stateStore: store,
    maxAcquireRetries: 2,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  await pool.start();
  await store.putIdle("renew-pool", "first");
  await store.putIdle("renew-pool", "second");

  await assert.rejects(
    pool.acquire({
      sandboxTimeoutSeconds: 60,
      policy: AcquirePolicy.RETRY_NEXT_IDLE_THEN_CREATE,
    }),
    /renew failed/,
  );
  assert.deepEqual(acquiredIds, ["first"]);
  await pool.shutdown();
});

test("an acquire from a retired run cannot consume idle from a restarted run", async () => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const oldCheckStarted = deferred();
  const oldCheckGate = deferred();
  const pool = SandboxPool.create({
    poolName: "retired-acquire-pool",
    maxIdle: 0,
    stateStore: store,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    acquireHealthCheck: async (sandbox) => {
      if (sandbox.id === "old") {
        oldCheckStarted.resolve();
        await oldCheckGate.promise;
        return false;
      }
      return true;
    },
    acquireReadyTimeoutSeconds: 0.02,
    acquireHealthCheckPollingIntervalMillis: 1,
  });

  await pool.start();
  await store.putIdle("retired-acquire-pool", "old");
  const oldAcquire = pool.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE });
  await oldCheckStarted.promise;
  await pool.shutdown(false);
  await pool.start();
  await store.putIdle("retired-acquire-pool", "new");
  oldCheckGate.resolve();

  await assert.rejects(oldAcquire, /is not running/);
  assert.deepEqual((await pool.snapshotIdleEntries()).map((entry) => entry.sandboxId), ["new"]);
  await pool.shutdown(false);
});

test("graceful shutdown cleans up live IDs removed by an in-flight reap", async (t) => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const poolName = "reap-drain";
  await store.setIdleEntryTtl(poolName, 30);
  await store.putIdle(poolName, "near-expiry");
  await store.setIdleEntryTtl(poolName, 300);
  await store.putIdle(poolName, "healthy");

  const removed = deferred();
  const resume = deferred();
  const reap = store.reapExpiredIdleWithMinTtl.bind(store);
  store.reapExpiredIdleWithMinTtl = async (...args) => {
    const result = await reap(...args);
    if (result.discardedAliveSandboxIds.length) {
      removed.resolve();
      await resume.promise;
    }
    return result;
  };
  const pool = SandboxPool.create({
    poolName, maxIdle: 2, stateStore: store, acquireMinRemainingTtlSeconds: 60,
    idleTimeoutSeconds: 300, connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  t.after(async () => {
    resume.resolve();
    await pool.shutdown(false);
  });
  await pool.start();
  await within(removed.promise);
  const stopping = pool.shutdown(true);
  resume.resolve();
  await within(stopping);

  assert.deepEqual(fixture.calls.filter((c) => c.method === "kill"), [
    { method: "kill", sandboxId: "near-expiry" },
  ]);
  assert.equal(await store.tryTakeIdle(poolName), "healthy");
  assert.equal(fixture.created.length, 0);
});

test("graceful shutdown waits for the current shrink without taking another ID", async (t) => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const poolName = "shrink-drain";
  const started = deferred();
  const finish = deferred();
  const deleted = [];
  fixture.sandboxes.deleteSandbox = async (id) => {
    started.resolve();
    await finish.promise;
    deleted.push(id);
  };
  await store.setIdleEntryTtl(poolName, 300);
  for (const id of ["a", "b", "c"]) await store.putIdle(poolName, id);
  const pool = SandboxPool.create({
    poolName, maxIdle: 1, stateStore: store, connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  t.after(async () => {
    finish.resolve();
    await pool.shutdown(false);
  });
  await pool.start();
  await within(started.promise);
  const stopping = pool.shutdown(true);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.DRAINING);
  finish.resolve();
  await within(stopping);
  assert.deepEqual(deleted, ["a"]);
  assert.equal((await store.snapshotCounters(poolName)).idleCount, 2);
});

test("forced shutdown does not wait for a creator that ignores cancellation", async () => {
  const fixture = createPoolFixture();
  let creatorStarted;
  const started = new Promise((resolve) => { creatorStarted = resolve; });
  let releaseCreator;
  const creatorGate = new Promise((resolve) => { releaseCreator = resolve; });
  const pool = SandboxPool.create({
    poolName: "forced-shutdown-pool",
    maxIdle: 1,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: async () => {
      creatorStarted();
      await creatorGate;
      return fixture.sandboxCreator();
    },
  });

  await pool.start();
  await started;
  await pool.shutdown(false);
  assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.STOPPED);

  releaseCreator();
  await eventually(async () => fixture.calls.some((call) => call.method === "creator-kill"));
});

test("forced shutdown aborts a preparer that ignores cancellation and cleans the sandbox", async () => {
  const fixture = createPoolFixture();
  const preparerStarted = deferred();
  const preparerGate = deferred();
  const pool = SandboxPool.create({
    poolName: "forced-preparer-pool",
    maxIdle: 1,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
    warmupSandboxPreparer: async () => {
      preparerStarted.resolve();
      await preparerGate.promise;
    },
  });

  await pool.start();
  await preparerStarted.promise;
  await pool.shutdown(false);
  await eventually(async () => fixture.calls.some((call) => call.method === "creator-kill"));
  assert.equal((await pool.snapshot()).inFlightOperations, 0);
  preparerGate.resolve();
});

test("acquire disposes a sandbox if forced shutdown retires the pool run", async () => {
  const fixture = createPoolFixture();
  const store = new InMemoryPoolStateStore();
  const getSandboxEndpoint = fixture.sandboxes.getSandboxEndpoint.bind(fixture.sandboxes);
  let connectStarted;
  const started = new Promise((resolve) => { connectStarted = resolve; });
  let releaseConnect;
  const gate = new Promise((resolve) => { releaseConnect = resolve; });
  fixture.sandboxes.getSandboxEndpoint = async (...args) => {
    connectStarted();
    await gate;
    return getSandboxEndpoint(...args);
  };
  const pool = SandboxPool.create({
    poolName: "shutdown-acquire-pool",
    maxIdle: 0,
    stateStore: store,
    connectionConfig: fixture.connectionConfig,
    creationSpec: { image: "ubuntu", adapterFactory: fixture.adapterFactory },
    sandboxCreator: fixture.sandboxCreator,
  });
  await pool.start();
  await store.putIdle("shutdown-acquire-pool", "idle");

  const acquire = pool.acquire({ policy: AcquirePolicy.FAIL_FAST });
  await started;
  await pool.shutdown(false);
  releaseConnect();

  await assert.rejects(acquire, /is not running/);
  await eventually(async () => fixture.calls.some((call) => call.method === "kill" && call.sandboxId === "idle"));
});

test("pool warmup create uses a metrics-disabled connection config", async (t) => {
  const captured = [];
  const fixture = createPoolFixture();
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080" });
  const sandboxCreator = async (context) => {
    captured.push({
      reason: context.reason,
      disableMetrics: context.createConnectionConfig.disableMetrics,
    });
    return fixture.sandboxCreator(context);
  };

  const warmupPool = SandboxPool.create({
    poolName: "warmup-metrics-pool",
    maxIdle: 1,
    stateStore: new InMemoryPoolStateStore(),
    connectionConfig,
    creationSpec: { image: "ubuntu" },
    sandboxCreator,
  });
  t.after(() => warmupPool.shutdown(false));
  await warmupPool.start();

  await eventually(() => captured.some((entry) => entry.reason === PooledSandboxCreateReason.WARMUP));

  const acquirePool = SandboxPool.create({
    poolName: "acquire-metrics-pool",
    maxIdle: 0,
    stateStore: new InMemoryPoolStateStore(),
    connectionConfig,
    creationSpec: { image: "ubuntu" },
    sandboxCreator,
  });
  t.after(() => acquirePool.shutdown(false));
  await acquirePool.start();
  await acquirePool.acquire({ policy: AcquirePolicy.DIRECT_CREATE, skipHealthCheck: true });

  assert.equal(captured.find((entry) => entry.reason === PooledSandboxCreateReason.WARMUP).disableMetrics, true);
  assert.equal(captured.find((entry) => entry.reason === PooledSandboxCreateReason.DIRECT_CREATE).disableMetrics, false);
  assert.equal(connectionConfig.disableMetrics, false);
});
