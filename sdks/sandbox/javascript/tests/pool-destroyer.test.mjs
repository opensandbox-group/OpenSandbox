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
  AcquirePolicy, ConnectionConfig, InMemoryPoolStateStore, PoolDestroyIncompleteException,
  PoolDestroyState, PoolLifecycleState, PoolNotRunningException, PoolState,
  PoolStateStoreUnavailableException, PooledSandboxDestroyReason as R,
  PooledSandboxKillOutcome as K, SandboxApiException, SandboxPool, SandboxPoolManager,
  SandboxReadyTimeoutException,
} from "../dist/index.js";

const eventually = async (check, ms = 2_000) => {
  for (const end = Date.now() + ms; Date.now() < end; await new Promise((r) => setTimeout(r, 10))) if (await check()) return;
  assert.fail("condition did not become true before timeout");
};
const deferred = () => { let resolve; return { promise: new Promise((r) => { resolve = r; }), resolve }; };
const within = async (p, ms = 500) => {
  let t; try { return await Promise.race([p, new Promise((_, rej) => { t = setTimeout(() => rej(new Error("timeout")), ms); })]); } finally { clearTimeout(t); }
};
const assertOrder = (events, ...seq) => {
  let i = -1; for (const ev of seq) { const n = events.indexOf(ev, i + 1); assert.ok(n > i, `missing ${ev} in [${events}]`); i = n; }
};
const seed = async (store, pool, ttl, ...ids) => {
  await store.setIdleEntryTtl(pool, ttl); for (const id of ids) await store.putIdle(pool, id);
};

function harness({ health = {}, connectFail = [], renewFail = [], killError = {}, creatorKill = "ok" } = {}) {
  const cf = new Set(connectFail), rf = new Set(renewFail);
  const events = [], warnings = [], created = [], calls = [];
  const logger = { warn: (message, fields) => warnings.push({ message, fields }) };
  const destroyer = (ctx) => { events.push(`destroyer:${ctx.sandboxId}`); calls.push(ctx); };
  const probe = async (id, s) => (typeof health[id] === "function" ? health[id](s) : (health[id] ?? true));
  const sandboxes = {
    createSandbox: async () => ({ id: "direct-1" }),
    getSandboxEndpoint: async (id, port) => { if (cf.has(id)) throw new Error(`connect failed:${id}`); return { endpoint: `${id}.internal:${port}`, headers: {} }; },
    renewSandboxExpiration: async (id, body) => { if (rf.has(id)) throw new Error(`renew failed:${id}`); return { expiresAt: new Date(body.expiresAt) }; },
    deleteSandbox: async (id) => { events.push(`kill:${id}`); if (killError[id]) throw killError[id]; },
  };
  const adapterFactory = {
    createLifecycleStack: () => ({ sandboxes }),
    createExecdStack: ({ execdBaseUrl }) => ({ commands: {}, files: {}, metrics: {}, health: { ping: (s) => probe(new URL(execdBaseUrl).hostname.split(".")[0], s) } }),
    createEgressStack: () => ({ egress: {} }),
  };
  const connectionConfig = new ConnectionConfig({ domain: "http://127.0.0.1:8080", disableMetrics: true });
  let n = 0;
  const sandboxCreator = async () => {
    const id = `warm-${++n}`;
    const sbx = {
      id, isHealthy: () => probe(id), renew: async () => { if (rf.has(id)) throw new Error(`renew failed:${id}`); },
      kill: () => {
        events.push(`kill:${id}`);
        if (creatorKill === "sync-throw") throw killError[id] ?? new Error(`sync kill:${id}`);
        return creatorKill === "async-reject" || killError[id] ? Promise.reject(killError[id] ?? new Error(`async kill:${id}`)) : Promise.resolve();
      },
      close: async () => { events.push(`close:${id}`); },
    };
    created.push(sbx); return sbx;
  };
  const makePool = (t, opts = {}) => {
    const store = opts.stateStore ?? new InMemoryPoolStateStore();
    const pool = SandboxPool.create({
      poolName: "p", ownerId: "owner-1", maxIdle: 0, stateStore: store, connectionConfig,
      creationSpec: { image: "ubuntu", adapterFactory }, logger, sandboxDestroyer: destroyer,
      acquireReadyTimeoutSeconds: 0.01, acquireHealthCheckPollingIntervalMillis: 1,
      warmupReadyTimeoutSeconds: 0.01, warmupHealthCheckPollingIntervalMillis: 1, ...opts,
    });
    t.after(() => pool.shutdown(false)); return { pool, store };
  };
  const makeManager = (store, opts = {}) => SandboxPoolManager.create({ stateStore: store, connectionConfig, ownerId: "mgr-1", adapterFactory, logger, sandboxDestroyer: destroyer, ...opts });
  return { events, warnings, created, calls, sandboxes, connectionConfig, sandboxCreator, makePool, makeManager };
}

test("reconcile, acquire, releaseAllIdle, and destroy report exact reasons, handles, and kill-first order", async (t) => {
  // RECONCILE_EXPIRED + RECONCILE_EXCESS (ID-only)
  const hRec = harness();
  const { pool: pRec, store: sRec } = hRec.makePool(t, { poolName: "rec", maxIdle: 1, idleTimeoutSeconds: 600, acquireMinRemainingTtlSeconds: 60, sandboxCreator: hRec.sandboxCreator });
  await seed(sRec, "rec", 30, "exp-1"); await seed(sRec, "rec", 600, "exc-1", "keep-1");
  await pRec.start(); await eventually(() => hRec.calls.length === 2);
  assert.deepEqual(hRec.calls, [
    { poolName: "rec", ownerId: "owner-1", sandboxId: "exp-1", reason: R.RECONCILE_EXPIRED, killOutcome: K.KILLED },
    { poolName: "rec", ownerId: "owner-1", sandboxId: "exc-1", reason: R.RECONCILE_EXCESS, killOutcome: K.KILLED },
  ]);
  for (const c of hRec.calls) assert.equal("sandbox" in c, false);
  assert.deepEqual(hRec.events, ["kill:exp-1", "destroyer:exp-1", "kill:exc-1", "destroyer:exc-1"]);

  // ACQUIRE_STALE + ACQUIRE_UNHEALTHY (connect fail = ID-only, probe fail = local handle); acquired excluded
  const hAcq = harness({ connectFail: ["conn"], health: { probe: false, good: true } });
  const { pool: pAcq, store: sAcq } = hAcq.makePool(t, { poolName: "acq", maxAcquireRetries: 3 });
  await pAcq.start(); await seed(sAcq, "acq", 30, "stale"); await seed(sAcq, "acq", 600, "conn", "probe", "good");
  const sbx = await pAcq.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE, minRemainingTtlSeconds: 60 });
  assert.equal(sbx.id, "good"); await sbx.close();
  await eventually(async () => hAcq.calls.length === 3 && (await pAcq.snapshot()).inFlightOperations === 0);
  const byId = new Map(hAcq.calls.map((c) => [c.sandboxId, c]));
  assert.equal(byId.get("stale")?.reason, R.ACQUIRE_STALE); assert.equal("sandbox" in byId.get("stale"), false);
  assert.equal(byId.get("conn")?.reason, R.ACQUIRE_UNHEALTHY); assert.equal("sandbox" in byId.get("conn"), false);
  assert.equal(byId.get("probe")?.reason, R.ACQUIRE_UNHEALTHY); assert.equal(byId.get("probe")?.sandbox?.id, "probe");
  assert.equal(byId.has("good"), false);
  for (const id of ["stale", "conn", "probe"]) assertOrder(hAcq.events, `kill:${id}`, `destroyer:${id}`);

  // ACQUIRE_ROLLBACK: idle renew fail, direct-create fail, caller abort, retired run
  const pStart = deferred(), pGate = deferred();
  const hRb = harness({ renewFail: ["rb-renew"], health: { "warm-1": false, "rb-abort": () => (pStart.resolve(), pGate.promise) } });
  t.after(() => pGate.resolve(true));
  const { pool: pRb, store: sRb } = hRb.makePool(t, { poolName: "rb", sandboxCreator: hRb.sandboxCreator });
  await pRb.start(); await sRb.putIdle("rb", "rb-renew");
  await assert.rejects(pRb.acquire({ sandboxTimeoutSeconds: 60, policy: AcquirePolicy.FAIL_FAST }), /renew failed:rb-renew/);
  await assert.rejects(pRb.acquire({ policy: AcquirePolicy.DIRECT_CREATE }), SandboxReadyTimeoutException);
  assert.equal(hRb.calls[0].reason, R.ACQUIRE_ROLLBACK); assert.equal(hRb.calls[0].sandbox?.id, "rb-renew");
  assert.equal(hRb.calls[1].reason, R.ACQUIRE_ROLLBACK); assert.equal(hRb.calls[1].sandbox, hRb.created[0]);
  assertOrder(hRb.events, "kill:rb-renew", "destroyer:rb-renew"); assertOrder(hRb.events, "kill:warm-1", "destroyer:warm-1", "close:warm-1");
  const { pool: pAb, store: sAb } = hRb.makePool(t, { poolName: "ab", acquireReadyTimeoutSeconds: 5 });
  await pAb.start(); await sAb.putIdle("ab", "rb-abort");
  const ac = new AbortController(), abortErr = new Error("canceled");
  const abReq = pAb.acquire({ policy: AcquirePolicy.FAIL_FAST, signal: ac.signal });
  await pStart.promise; ac.abort(abortErr); await assert.rejects(abReq, (e) => e === abortErr);
  await eventually(() => hRb.calls.length === 3);
  assert.equal(hRb.calls[2].reason, R.ACQUIRE_ROLLBACK); assert.equal(hRb.calls[2].sandbox?.id, "rb-abort");
  const cStart = deferred(), cGate = deferred(), origEp = hRb.sandboxes.getSandboxEndpoint;
  hRb.sandboxes.getSandboxEndpoint = async (...a) => { cStart.resolve(); await cGate.promise; return origEp(...a); };
  await sRb.putIdle("rb", "rb-retired");
  const retReq = pRb.acquire({ policy: AcquirePolicy.FAIL_FAST, skipHealthCheck: true });
  await cStart.promise; await pRb.shutdown(false); cGate.resolve();
  await assert.rejects(retReq, PoolNotRunningException);
  assert.equal(hRb.calls[3].reason, R.ACQUIRE_ROLLBACK); assert.equal(hRb.calls[3].sandbox?.id, "rb-retired");

  // RELEASE_ALL_IDLE + POOL_DESTROY + drain timeout guard
  const hDr = harness(); const { pool: pDr, store: sDr } = hDr.makePool(t, { poolName: "dr" });
  await pDr.start(); await seed(sDr, "dr", 600, "r-1", "r-2");
  assert.equal(await pDr.releaseAllIdle(2), 2);
  assert.deepEqual(hDr.calls.map((c) => [c.sandboxId, c.reason]).sort(), [["r-1", R.RELEASE_ALL_IDLE], ["r-2", R.RELEASE_ALL_IDLE]]);
  for (const c of hDr.calls) { assert.equal("sandbox" in c, false); assertOrder(hDr.events, `kill:${c.sandboxId}`, `destroyer:${c.sandboxId}`); }
  await seed(sDr, "mg", 600, "d-1", "d-2");
  const res = await hDr.makeManager(sDr).destroy("mg");
  assert.equal(res.state, PoolDestroyState.DESTROYED); assert.equal(res.killedIdleCount, 2);
  assert.deepEqual(hDr.calls.slice(2), [
    { poolName: "mg", ownerId: "mgr-1", sandboxId: "d-1", reason: R.POOL_DESTROY, killOutcome: K.KILLED },
    { poolName: "mg", ownerId: "mgr-1", sandboxId: "d-2", reason: R.POOL_DESTROY, killOutcome: K.KILLED },
  ]);
  for (const c of hDr.calls.slice(2)) { assert.equal("sandbox" in c, false); assertOrder(hDr.events, `kill:${c.sandboxId}`, `destroyer:${c.sandboxId}`); }
  await sDr.putIdle("st", "slow-1");
  const slowMgr = hDr.makeManager(sDr, { adapterFactory: { createLifecycleStack: () => ({ sandboxes: { deleteSandbox: () => new Promise(() => {}) } }) } });
  await assert.rejects(slowMgr.destroy("st", { drainTimeoutSeconds: 0.02 }), PoolDestroyIncompleteException);
  assert.equal(hDr.calls.length, 4);
});

test("warmup rollback covers readiness, preparer, !didCommit, and putIdle failures with local handle", async (t) => {
  const h = harness({ health: { "warm-1": false, "warm-2": true, "warm-3": true } });
  const { pool } = h.makePool(t, {
    poolName: "wb", maxIdle: 3, warmupCreateQps: 3, sandboxCreator: h.sandboxCreator,
    warmupSandboxPreparer: async (s) => { if (s.id === "warm-2") throw new Error("prep boom"); },
  });
  await pool.start(); await eventually(async () => h.calls.length === 2 && (await pool.snapshot()).idleCount === 1);
  const byId = new Map(h.calls.map((c) => [c.sandboxId, c]));
  assert.equal(byId.get("warm-1")?.reason, R.WARMUP_ROLLBACK); assert.equal(byId.get("warm-1")?.sandbox, h.created[0]);
  assert.equal(byId.get("warm-2")?.reason, R.WARMUP_ROLLBACK); assert.equal(byId.get("warm-2")?.sandbox, h.created[1]);
  assert.equal(byId.has("warm-3"), false);
  for (const id of ["warm-1", "warm-2"]) assertOrder(h.events, `kill:${id}`, `destroyer:${id}`, `close:${id}`);

  for (const mode of ["lost-lock", "put-idle-error"]) {
    const h2 = harness(), store = new InMemoryPoolStateStore();
    if (mode === "lost-lock") store.renewPrimaryLock = async () => false;
    else store.putIdle = async () => { throw new PoolStateStoreUnavailableException("putIdle"); };
    const { pool: p2 } = h2.makePool(t, { poolName: mode, maxIdle: 1, stateStore: store, warmupSkipHealthCheck: true, sandboxCreator: h2.sandboxCreator });
    await p2.start(); await eventually(() => h2.calls.length >= 1);
    assert.equal(h2.calls[0].reason, R.WARMUP_ROLLBACK); assert.equal(h2.calls[0].sandbox, h2.created[0]);
    assert.equal(h2.calls.filter((c) => c.sandboxId === "warm-1").length, 1);
  }
});

test("killOutcome classifies KILLED, NOT_FOUND (404), and FAILED (503/Error/manager-init) across all kill entry points", async (t) => {
  const err404 = new SandboxApiException({ statusCode: 404, message: "not found" });
  const err503 = new SandboxApiException({ statusCode: 503, message: "unavailable" });
  const errNet = new Error("network down");
  // 1) killSandboxIds + SandboxPoolManager.destroy: KILLED / NOT_FOUND / FAILED (503 + generic Error)
  const h = harness({ killError: { "id-404": err404, "id-503": err503, "id-net": errNet, "m-404": err404, "m-503": err503, "m-net": errNet } });
  const { pool, store } = h.makePool(t, { poolName: "ko" });
  await pool.start(); await seed(store, "ko", 600, "id-ok", "id-404", "id-503", "id-net");
  assert.equal(await pool.releaseAllIdle(), 4);
  assert.deepEqual(h.calls.map((c) => [c.sandboxId, c.killOutcome]), [["id-ok", K.KILLED], ["id-404", K.NOT_FOUND], ["id-503", K.FAILED], ["id-net", K.FAILED]]);
  for (const id of ["id-ok", "id-404", "id-503", "id-net"]) assertOrder(h.events, `kill:${id}`, `destroyer:${id}`);
  assert.equal(h.warnings.filter((w) => w.message === "failed to kill pooled sandbox").length, 3);

  await seed(store, "mko", 600, "m-ok", "m-404", "m-503", "m-net");
  const res = await h.makeManager(store).destroy("mko");
  assert.equal(res.state, PoolDestroyState.DESTROYED); assert.equal(res.drainedIdleCount, 4); assert.equal(res.killedIdleCount, 1);
  assert.deepEqual(h.calls.slice(4).map((c) => [c.sandboxId, c.killOutcome]), [["m-ok", K.KILLED], ["m-404", K.NOT_FOUND], ["m-503", K.FAILED], ["m-net", K.FAILED]]);
  assert.equal(h.warnings.filter((w) => w.message === "pool destroy failed to kill idle sandbox").length, 3);

  // 2) killAndClose: ok -> KILLED; 404 -> NOT_FOUND; 503, sync-throw, async-reject -> FAILED
  for (const [name, opts, expected] of [
    ["local-ok", {}, K.KILLED], ["local-404", { killError: { "warm-1": err404 } }, K.NOT_FOUND],
    ["local-503", { killError: { "warm-1": err503 } }, K.FAILED], ["sync-throw", { creatorKill: "sync-throw" }, K.FAILED],
    ["async-reject", { creatorKill: "async-reject" }, K.FAILED],
  ]) {
    const h2 = harness({ health: { "warm-1": false }, ...opts });
    const { pool: p2 } = h2.makePool(t, { poolName: name, sandboxCreator: h2.sandboxCreator });
    await p2.start(); await assert.rejects(p2.acquire(), SandboxReadyTimeoutException);
    assert.equal(h2.calls[0].killOutcome, expected); assert.equal(h2.calls[0].sandbox, h2.created[0]);
    assertOrder(h2.events, "kill:warm-1", "destroyer:warm-1", "close:warm-1");
  }
  // 3) Temporary manager init failure on stopped pool -> FAILED
  const { pool: p3, store: s3 } = h.makePool(t, { poolName: "bm", creationSpec: { image: "ubuntu", adapterFactory: { createLifecycleStack() { throw new Error("init boom"); } } } });
  await s3.putIdle("bm", "orphan-1"); assert.equal(await p3.releaseAllIdle(), 1);
  assert.equal(h.calls.at(-1)?.sandboxId, "orphan-1"); assert.equal(h.calls.at(-1)?.killOutcome, K.FAILED);
  assert.ok(h.warnings.some((w) => w.message === "failed to create manager for pooled sandbox cleanup"));
});

for (const mode of ["sync-throw", "async-reject"]) {
  test(`sandboxDestroyer ${mode} is isolated, logged, and never masks original errors`, async (t) => {
    const unhandled = [], calls = []; const onU = (e) => unhandled.push(e);
    process.on("unhandledRejection", onU); t.after(() => process.off("unhandledRejection", onU));
    const bad = (ctx) => { calls.push(ctx); const e = new Error(`${mode}:${ctx.sandboxId}`); if (mode === "sync-throw") throw e; return Promise.reject(e); };
    const h = harness({ health: { bad: false, good: true }, renewFail: ["good", "warm-2"] });
    const { pool, store } = h.makePool(t, {
      poolName: `iso-${mode}`, maxIdle: 1, idleTimeoutSeconds: 600, acquireMinRemainingTtlSeconds: 60, maxAcquireRetries: 2,
      warmupSkipHealthCheck: true, sandboxCreator: h.sandboxCreator, sandboxDestroyer: bad,
      warmupSandboxPreparer: async (s) => { if (s.id === "warm-1") throw new Error("orig prep boom"); },
    });
    await seed(store, `iso-${mode}`, 30, "exp-1"); await seed(store, `iso-${mode}`, 600, "exc-1", "keep-1");
    await pool.start(); await eventually(() => calls.length === 2);
    assert.equal((await pool.snapshot()).state, PoolState.HEALTHY); assert.equal((await pool.snapshot()).failureCount, 0);

    assert.equal(await pool.releaseAllIdle(), 1);
    await eventually(() => calls.some((c) => c.reason === R.WARMUP_ROLLBACK));
    assert.ok(h.warnings.some((w) => w.message === "pool warmup sandbox creation failed" && w.fields?.error?.message === "orig prep boom"));

    await pool.resize(0); await seed(store, `iso-${mode}`, 30, "stale"); await seed(store, `iso-${mode}`, 600, "bad", "good");
    await assert.rejects(pool.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE, minRemainingTtlSeconds: 60, sandboxTimeoutSeconds: 90 }), /renew failed:good/);
    await assert.rejects(pool.acquire({ policy: AcquirePolicy.DIRECT_CREATE, sandboxTimeoutSeconds: 90 }), /renew failed:warm-2/);
    await pool.shutdown(true); assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.STOPPED);

    await store.putIdle(`iso-${mode}`, "rel-err");
    const origTake = store.tryTakeIdle.bind(store); let n = 0;
    store.tryTakeIdle = async (p) => (++n === 1 ? origTake(p) : Promise.reject(new PoolStateStoreUnavailableException("tryTakeIdle")));
    await assert.rejects(pool.releaseAllIdle(), PoolStateStoreUnavailableException);

    const dmStore = new InMemoryPoolStateStore(); await seed(dmStore, "dm", 600, "d-1", "d-2");
    const res = await h.makeManager(dmStore, { sandboxDestroyer: bad }).destroy("dm");
    assert.equal(res.state, PoolDestroyState.DESTROYED); assert.equal(res.killedIdleCount, 2);
    await eventually(() => h.warnings.filter((w) => w.message === "pooled sandbox destroyer failed").length >= calls.length);
    assert.equal(unhandled.length, 0);
  });
}

test("never-settling sandboxDestroyer promise never blocks reconcile, destroy, acquire, warmup, releaseAllIdle, or shutdown", async (t) => {
  const hung = [], hang = (ctx) => { hung.push(ctx); return new Promise(() => {}); };
  const h = harness({ renewFail: ["warm-2"] });
  const { pool, store } = h.makePool(t, {
    poolName: "hr", maxIdle: 1, idleTimeoutSeconds: 600, acquireMinRemainingTtlSeconds: 60,
    warmupSkipHealthCheck: true, sandboxCreator: h.sandboxCreator, sandboxDestroyer: hang,
  });
  await seed(store, "hr", 30, "exp-hang"); await pool.start();
  await eventually(async () => (await pool.snapshot()).idleCount === 1);
  assert.deepEqual((await pool.snapshotIdleEntries()).map((e) => e.sandboxId), ["warm-1"]);
  assert.equal(hung.some((c) => c.sandboxId === "exp-hang" && c.reason === R.RECONCILE_EXPIRED), true);

  assert.equal(await within(pool.releaseAllIdle()), 1); await pool.resize(0);
  await assert.rejects(within(pool.acquire({ policy: AcquirePolicy.DIRECT_CREATE, sandboxTimeoutSeconds: 60 })), /renew failed:warm-2/);
  assertOrder(h.events, "kill:warm-2", "close:warm-2");
  await within(pool.shutdown(true)); assert.equal((await pool.snapshot()).lifecycleState, PoolLifecycleState.STOPPED);

  const hW = harness();
  const { pool: pW } = hW.makePool(t, {
    poolName: "hw", maxIdle: 2, warmupCreateQps: 2, warmupSkipHealthCheck: true, sandboxCreator: hW.sandboxCreator, sandboxDestroyer: hang,
    warmupSandboxPreparer: async (s) => { if (s.id === "warm-1") throw new Error("prep fail"); },
  });
  await pW.start(); await eventually(async () => (await pW.snapshot()).idleCount === 1 && hW.events.includes("close:warm-1"));

  const mStore = new InMemoryPoolStateStore(); await seed(mStore, "hd", 600, "m-1", "m-2");
  const started = Date.now();
  const res = await within(h.makeManager(mStore, { sandboxDestroyer: hang }).destroy("hd", { drainTimeoutSeconds: 0.2 }));
  assert.equal(res.state, PoolDestroyState.DESTROYED); assert.equal(res.killedIdleCount, 2);
  assert.ok(Date.now() - started < 180);
  assert.deepEqual(hung.filter((c) => c.poolName === "hd").map((c) => c.sandboxId), ["m-1", "m-2"]);
});

test("omitting sandboxDestroyer preserves full backward compatibility", async (t) => {
  const h = harness({ health: { bad: false, good: true } });
  const { pool, store } = h.makePool(t, { poolName: "compat", maxAcquireRetries: 2, sandboxDestroyer: undefined });
  await pool.start(); await seed(store, "compat", 600, "bad", "good", "extra");
  const sbx = await pool.acquire({ policy: AcquirePolicy.RETRY_NEXT_IDLE });
  assert.equal(sbx.id, "good"); await sbx.close();
  assert.equal(await pool.releaseAllIdle(), 1);
  await store.putIdle("compat", "mgr-1");
  const res = await h.makeManager(store, { sandboxDestroyer: undefined }).destroy("compat");
  assert.equal(res.state, PoolDestroyState.DESTROYED); assert.equal(res.killedIdleCount, 1);
});
