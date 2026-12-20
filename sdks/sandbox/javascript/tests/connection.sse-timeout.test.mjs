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
import { once } from "node:events";
import { createServer } from "node:http";
import { setTimeout as sleep } from "node:timers/promises";
import test from "node:test";

import { ConnectionConfig, DefaultAdapterFactory } from "../dist/index.js";
import {
  createRedirectSafeFetch,
  _resetClientIpCacheForTest,
  _setClientIpForTest,
} from "../dist/internal.js";

async function startServer(t, handler) {
  const server = createServer(handler);
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(async () => {
    server.closeAllConnections?.();
    await new Promise((resolve) => server.close(resolve));
  });
  return `http://127.0.0.1:${server.address().port}`;
}

test("sseFetch aborts stalled response headers within requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, () => {
    // Accept request and never send response headers.
  });
  const config = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  const started = Date.now();
  await assert.rejects(
    () => config.sseFetch(`${url}/command`, { method: "POST", body: "{}" }),
    /\[sse\] Request timed out \(timeoutSeconds=0\.1\)/,
  );
  assert.ok(Date.now() - started < 2000, "header timeout should fire promptly");
});

test("sseFetch keeps an open SSE stream alive past requestTimeoutSeconds and honors mid-stream caller abort", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, (_req, res) => {
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write('data: {"type":"stdout","text":"first"}\n\n');
    const second = setTimeout(() => {
      if (!res.writableEnded) {
        res.write('data: {"type":"stdout","text":"second"}\n\n');
      }
    }, 400);
    res.on("close", () => clearTimeout(second));
  });
  const config = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.25,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  const controller = new AbortController();
  const res = await config.sseFetch(`${url}/command`, {
    method: "POST",
    body: "{}",
    signal: controller.signal,
  });
  const reader = res.body.getReader();
  t.after(() => reader.cancel().catch(() => {}));
  const decoder = new TextDecoder();

  const chunk1 = await reader.read();
  assert.equal(chunk1.done, false);
  assert.match(decoder.decode(chunk1.value), /first/);

  // Second chunk arrives well past requestTimeoutSeconds (400ms > 250ms).
  const chunk2 = await reader.read();
  assert.equal(chunk2.done, false);
  assert.match(decoder.decode(chunk2.value), /second/);

  // Mid-stream caller abort still cancels the open SSE body.
  const pending = reader.read().then(
    () => "resolved",
    (err) => err.name,
  );
  controller.abort();
  assert.equal(await pending, "AbortError");
});

test("sseFetch disables the response-header deadline for non-positive or infinite requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, (_req, res) => {
    const timer = setTimeout(() => {
      res.writeHead(200, { "content-type": "text/event-stream" });
      res.end('data: {"type":"execution_complete"}\n\n');
    }, 60);
    res.on("close", () => clearTimeout(timer));
  });

  for (const requestTimeoutSeconds of [0, -1, Infinity]) {
    const config = new ConnectionConfig({
      domain: url.replace(/^http:\/\//, ""),
      requestTimeoutSeconds,
      wakeRetryEnabled: false,
    }).withTransportIfMissing();
    t.after(() => config.closeTransport());

    const res = await config.sseFetch(`${url}/command`, { method: "POST", body: "{}" });
    assert.equal(res.status, 200, `requestTimeoutSeconds=${requestTimeoutSeconds}`);
    assert.match(await res.text(), /execution_complete/);
  }
});

test("DefaultAdapterFactory bounds pre-header hangs on commands.run, commands.runStream, and isolated.run", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, (req, res) => {
    if (req.method === "GET" && req.url === "/v1/isolated/session/sess-1") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ status: "active", created_at: "2026-01-01T00:00:00Z" }));
      return;
    }
    // Stall headers on POST /command and POST /v1/isolated/session/sess-1/run.
  });

  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const stack = new DefaultAdapterFactory().createExecdStack({
    connectionConfig,
    execdBaseUrl: url,
  });

  await assert.rejects(() => stack.commands.run("echo hi"), /timed out/);
  await assert.rejects(async () => {
    for await (const _ev of stack.commands.runStream("echo hi")) {
      // Never yields; headers stall.
    }
  }, /timed out/);

  const session = await stack.isolation.attach("sess-1");
  await assert.rejects(() => session.run("echo hi"), /timed out/);
});

test("DefaultAdapterFactory watches as another identity over the SSE transport", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  let watchedPath;
  const url = await startServer(t, (req, res) => {
    watchedPath = new URL(req.url, "http://execd").pathname;
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write('{"type":"init","path":"/w","timestamp":1}\n\n');
    const timer = setTimeout(() => res.end('{"type":"remove","path":"/w","timestamp":2}\n\n'), 400);
    res.on("close", () => clearTimeout(timer));
  });

  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.25,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const stack = new DefaultAdapterFactory().createExecdStack({
    connectionConfig,
    execdBaseUrl: url,
  });

  const types = [];
  for await (const event of stack.files.withIdentity(1000, 1001).watch("/w")) types.push(event.type);

  assert.deepEqual(types, ["init", "remove"]);
  assert.equal(watchedPath, "/v1/filesystem/1000/1001/files/watch");
});

test("DefaultAdapterFactory keeps SSE streams open past requestTimeoutSeconds once headers arrive", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, (req, res) => {
    if (req.method === "GET" && req.url === "/v1/isolated/session/sess-1") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ status: "active", created_at: "2026-01-01T00:00:00Z" }));
      return;
    }
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write('data: {"type":"init","text":"run-1","timestamp":1}\n\n');
    const timer = setTimeout(() => {
      if (!res.writableEnded) {
        res.write('data: {"type":"stdout","text":"done","timestamp":2}\n\n');
        res.end('data: {"type":"execution_complete","timestamp":3,"execution_time":400,"exit_code":0}\n\n');
      }
    }, 400);
    res.on("close", () => clearTimeout(timer));
  });

  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.25,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const stack = new DefaultAdapterFactory().createExecdStack({
    connectionConfig,
    execdBaseUrl: url,
  });

  const cmdExec = await stack.commands.run("echo done");
  assert.equal(cmdExec.logs.stdout[0]?.text, "done");
  assert.equal(cmdExec.exitCode, 0);

  const session = await stack.isolation.attach("sess-1");
  const isoExec = await session.run("echo done");
  assert.equal(isoExec.logs.stdout[0]?.text, "done");
  assert.equal(isoExec.exitCode, 0);
});

test("DefaultAdapterFactory bounds multi-hop SSE redirect chains with a single requestTimeoutSeconds budget", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  let hops = 0;
  const url = await startServer(t, async (req, res) => {
    hops += 1;
    // Drain request body before responding so keep-alive stays clean.
    req.resume();
    if (req.url === "/command") {
      await sleep(150);
      res.writeHead(307, { location: "/command-hop-2" });
      res.end();
      return;
    }
    // Stall hop 2: its fresh per-hop timer would fire at ~450ms, while the
    // single redirect-chain budget must fire at ~300ms.
  });

  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.3,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const stack = new DefaultAdapterFactory().createExecdStack({
    connectionConfig,
    execdBaseUrl: url,
  });

  await assert.rejects(
    () => stack.commands.run("echo redirected"),
    /Redirect chain timed out/,
  );
  assert.equal(hops, 2);
});

test("createTimedFetch and createRedirectSafeFetch clear armed timers on pre-dispatch throws", async () => {
  _setClientIpForTest("127.0.0.1");

  const origSetTimeout = globalThis.setTimeout;
  const origClearTimeout = globalThis.clearTimeout;
  const armed = new Set();
  let armedCount = 0;

  globalThis.setTimeout = (...args) => {
    const handle = origSetTimeout(...args);
    armed.add(handle);
    armedCount += 1;
    return handle;
  };
  globalThis.clearTimeout = (handle) => {
    armed.delete(handle);
    return origClearTimeout(handle);
  };

  const config = new ConnectionConfig({
    domain: "http://127.0.0.1:8080",
    requestTimeoutSeconds: 60,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();

  try {
    // Invalid header name throws inside withClientIp() after createTimedFetch arms its timer.
    await assert.rejects(
      () =>
        config.sseFetch("http://127.0.0.1:8080/command", {
          method: "POST",
          headers: { "bad\r\nheader": "value" },
          body: "{}",
        }),
      TypeError,
    );
    assert.ok(armedCount >= 1, "expected createTimedFetch to arm its timeout timer");
    assert.equal(armed.size, 0, "createTimedFetch must clear its timer when header preparation throws");

    const beforeRedirect = armedCount;
    // Invalid signal object throws inside combineSignals() after createRedirectSafeFetch arms chainTimer.
    const safeFetch = createRedirectSafeFetch(
      "http://127.0.0.1:8080",
      async () => new Response("ok"),
      { overallTimeoutMs: 60_000 },
    );
    await assert.rejects(
      () =>
        safeFetch("http://127.0.0.1:8080/command", {
          headers: { "OPEN-SANDBOX-API-KEY": "secret" },
          signal: {},
        }),
      TypeError,
    );
    assert.ok(armedCount > beforeRedirect, "expected createRedirectSafeFetch to arm chainTimer");
    assert.equal(armed.size, 0, "createRedirectSafeFetch must clear chainTimer when signal composition throws");
  } finally {
    globalThis.setTimeout = origSetTimeout;
    globalThis.clearTimeout = origClearTimeout;
    for (const handle of armed) origClearTimeout(handle);
    await config.closeTransport();
    _resetClientIpCacheForTest();
  }
});
