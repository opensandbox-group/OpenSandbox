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

// Regression tests for #4405. The CommonJS build loads undici through
// `require`, and Node forgets a module whose evaluation threw, so every fresh
// transport used to evaluate (and retain) the failing module again while its
// requests kept succeeding on the fetch fallback.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import Module, { createRequire } from "node:module";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

const require = createRequire(import.meta.url);
const CJS_ENTRY = require.resolve("../dist/cjs/index.cjs");
const CJS_DIR = path.dirname(CJS_ENTRY) + path.sep;

// The undici load outcome is remembered per SDK instance, so each test loads
// its own copy of the built CommonJS entry point.
function loadFreshCjsSdk() {
  for (const filename of Object.keys(require.cache)) {
    if (filename.startsWith(CJS_DIR)) delete require.cache[filename];
  }
  return require(CJS_ENTRY);
}

// Make `require("undici")` resolve to a module that throws while it is being
// evaluated, and report how many times that evaluation ran.
function installFailingUndici(t) {
  const dir = mkdtempSync(path.join(tmpdir(), "opensandbox-undici-"));
  const fixture = path.join(dir, "undici.cjs");
  writeFileSync(
    fixture,
    [
      "globalThis.__opensandboxUndiciEvaluations = (globalThis.__opensandboxUndiciEvaluations ?? 0) + 1;",
      'throw new ReferenceError("ReadableStream is not defined");',
      "",
    ].join("\n"),
  );

  const resolveFilename = Module._resolveFilename;
  Module._resolveFilename = function (request, ...rest) {
    return request === "undici" ? fixture : resolveFilename.call(this, request, ...rest);
  };
  t.after(() => {
    Module._resolveFilename = resolveFilename;
    delete globalThis.__opensandboxUndiciEvaluations;
    rmSync(dir, { recursive: true, force: true });
  });

  return () => globalThis.__opensandboxUndiciEvaluations ?? 0;
}

test("CommonJS build evaluates a failing undici once across fresh transports", async (t) => {
  const undiciEvaluations = installFailingUndici(t);
  const { ConnectionConfig } = loadFreshCjsSdk();

  const roundTrip = async () => {
    const config = new ConnectionConfig().withTransportIfMissing();
    try {
      const res = await config.fetch("data:text/plain,ok");
      return await res.text();
    } finally {
      await config.closeTransport();
    }
  };

  // Concurrent first use, then transports created after the load has failed.
  const bodies = await Promise.all(Array.from({ length: 5 }, () => roundTrip()));
  for (let i = 0; i < 5; i += 1) {
    bodies.push(await roundTrip());
  }

  assert.deepEqual(bodies, Array(10).fill("ok"));
  assert.equal(undiciEvaluations(), 1);
});

test("CommonJS build keeps undici agents independent per transport", async (t) => {
  const { ConnectionConfig } = loadFreshCjsSdk();
  const server = http.createServer((_req, res) => res.end("ok"));
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });
  const url = `http://127.0.0.1:${server.address().port}/`;

  const first = new ConnectionConfig().withTransportIfMissing();
  const second = new ConnectionConfig().withTransportIfMissing();
  t.after(() => Promise.all([first.closeTransport(), second.closeTransport()]));
  const get = async (config) => (await config.fetch(url)).text();

  assert.equal(await get(first), "ok");
  assert.equal(await get(second), "ok");

  await first.closeTransport();
  // The closed agent rejects further requests, which also proves the
  // transport was using its own undici agent rather than the fetch fallback.
  await assert.rejects(get(first));
  assert.equal(await get(second), "ok");
});
