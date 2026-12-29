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
import { createRequire } from "node:module";
import test from "node:test";

import { EndpointCache } from "../dist/internal.js";

function ep(addr) {
  return { endpoint: addr, headers: {} };
}

test("EndpointCache: miss, hit, and defensive clone", () => {
  const c = new EndpointCache();
  assert.equal(c.get("sb-1", 8080, false), undefined);

  c.put("sb-1", 8080, false, ep("localhost:8080"));
  const hit = c.get("sb-1", 8080, false);
  assert.equal(hit?.endpoint, "localhost:8080");
  hit.headers["x-mutated"] = "1";
  assert.equal(c.get("sb-1", 8080, false)?.headers?.["x-mutated"], undefined);
});

test("EndpointCache: respects maxSize <= 0 and ttlMs <= 0", () => {
  const zeroCap = new EndpointCache({ maxSize: 0, ttlMs: 60_000 });
  zeroCap.put("sb-1", 8080, false, ep("localhost:8080"));
  assert.equal(zeroCap.size, 0);
  assert.equal(zeroCap.get("sb-1", 8080, false), undefined);

  const zeroTtl = new EndpointCache({ maxSize: 10, ttlMs: 0 });
  zeroTtl.put("sb-1", 8080, false, ep("localhost:8080"));
  assert.equal(zeroTtl.size, 0);
});

test("EndpointCache: expires entries after TTL", (t) => {
  t.mock.timers.enable({ apis: ["Date"] });
  const c = new EndpointCache({ ttlMs: 1000 });
  c.put("sb-1", 8080, false, ep("localhost:8080"));
  assert.ok(c.get("sb-1", 8080, false));
  t.mock.timers.tick(1001);
  assert.equal(c.get("sb-1", 8080, false), undefined);
});

test("EndpointCache: evicts LRU when at capacity and invalidates per sandbox", () => {
  const c = new EndpointCache({ maxSize: 3, ttlMs: 60_000 });
  c.put("sb-0", 8080, false, ep("h0"));
  c.put("sb-1", 8080, false, ep("h1"));
  c.put("sb-2", 8080, false, ep("h2"));
  c.get("sb-0", 8080, false);
  c.put("sb-3", 8080, false, ep("h3"));
  assert.equal(c.get("sb-1", 8080, false), undefined);
  assert.equal(c.get("sb-0", 8080, false)?.endpoint, "h0");

  const c2 = new EndpointCache();
  c2.put("sb-0", 8080, false, ep("h0"));
  c2.put("sb-0", 18080, false, ep("h0-egress"));
  c2.put("sb-2", 8080, false, ep("h2"));
  c2.invalidate("sb-0");
  assert.equal(c2.get("sb-0", 8080, false), undefined);
  assert.equal(c2.get("sb-0", 18080, false), undefined);
  assert.equal(c2.get("sb-2", 8080, false)?.endpoint, "h2");
});

test("EndpointCache: deduplicates concurrent fetches and skips caching failures", async () => {
  const c = new EndpointCache();
  let fetchCount = 0;
  const fetcher = async () => {
    fetchCount += 1;
    await new Promise((r) => setTimeout(r, 20));
    return ep("result");
  };

  const results = await Promise.all([
    c.getOrFetch("sb-1", 8080, false, fetcher),
    c.getOrFetch("sb-1", 8080, false, fetcher),
    c.getOrFetch("sb-1", 8080, false, fetcher),
  ]);
  assert.equal(fetchCount, 1);
  assert.ok(results.every((r) => r.endpoint === "result"));

  await assert.rejects(
    c.getOrFetch("sb-err", 8080, false, async () => {
      throw new Error("network error");
    }),
    /network error/,
  );
  assert.equal(c.get("sb-err", 8080, false), undefined);
});

test("CommonJS subpaths share exception and error class identities across entrypoints", () => {
  const require = createRequire(import.meta.url);
  const rootCjs = require("../dist/cjs/index.cjs");
  const poolRedisCjs = require("../dist/cjs/poolRedis.cjs");
  const resolverCjs = require("../dist/cjs/resolverAuth.cjs");

  assert.equal(rootCjs.VerifyError, resolverCjs.VerifyError);
  const redisStore = new poolRedisCjs.RedisPoolStateStore({
    client: {
      async sendCommand() {
        throw new Error("boom");
      },
    },
  });
  return assert.rejects(
    redisStore.getDestroyState("pool"),
    (err) => err instanceof rootCjs.PoolStateStoreUnavailableException && err instanceof rootCjs.SandboxException,
  );
});
