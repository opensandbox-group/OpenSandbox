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

// Retries through the real adapter stack (redirect guard, timed fetch, Node fetch).

import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer } from "node:http";
import { createServer as createTcpServer } from "node:net";
import test from "node:test";

import { ConnectionConfig, RetryPolicy, Sandbox, SandboxManager } from "../dist/index.js";

const FAST = { initialBackoffSeconds: 0.01, maxBackoffSeconds: 0.02, jitter: "none" };
const EMPTY_LIST = JSON.stringify({
  items: [],
  pagination: { page: 1, pageSize: 20, totalItems: 0, totalPages: 0, hasNextPage: false },
});

async function serve(t, respond) {
  let hits = 0;
  const server = createServer((req, res) => {
    hits += 1;
    respond(hits, res);
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  return { url: `http://127.0.0.1:${server.address().port}`, hits: () => hits };
}

function manager(t, url, requestTimeoutSeconds) {
  const m = SandboxManager.create({
    connectionConfig: { domain: url, requestTimeoutSeconds, retryPolicy: new RetryPolicy(FAST) },
  });
  t.after(() => m.close());
  return m;
}

function ok(res) {
  res.writeHead(200, { "content-type": "application/json" });
  res.end(EMPTY_LIST);
}

test("a GET whose first attempt outlasts requestTimeoutSeconds is retried", { timeout: 5000 }, async (t) => {
  const server = await serve(t, (hit, res) => {
    if (hit > 1) ok(res);
    // The first attempt never answers.
  });
  const list = await manager(t, server.url, 0.25).listSandboxInfos();
  assert.deepEqual(list.items, []);
  assert.equal(server.hits(), 2);
});

test("a Retry-After longer than requestTimeoutSeconds is waited out", { timeout: 5000 }, async (t) => {
  const server = await serve(t, (hit, res) => {
    if (hit > 1) return ok(res);
    res.writeHead(429, { "retry-after": "1" });
    res.end();
  });
  const list = await manager(t, server.url, 0.25).listSandboxInfos();
  assert.deepEqual(list.items, []);
  assert.equal(server.hits(), 2);
});

test("attempts that together outlast requestTimeoutSeconds each get their own budget", { timeout: 5000 }, async (t) => {
  const server = await serve(t, (hit, res) => {
    setTimeout(() => {
      if (hit > 2) return ok(res);
      res.writeHead(503);
      res.end();
    }, 100);
  });
  const list = await manager(t, server.url, 0.22).listSandboxInfos();
  assert.deepEqual(list.items, []);
  assert.equal(server.hits(), 3);
});

async function closedPort() {
  const probe = createTcpServer();
  probe.listen(0, "127.0.0.1");
  await once(probe, "listening");
  const { port } = probe.address();
  probe.close();
  await once(probe, "close");
  return port;
}

test("a POST redirected to a closed port is sent only once", { timeout: 5000 }, async (t) => {
  const deadPort = await closedPort();
  const server = await serve(t, (_hit, res) => {
    res.writeHead(303, { location: `http://127.0.0.1:${deadPort}/sandboxes` });
    res.end();
  });
  const err = await Sandbox.create({
    connectionConfig: { domain: server.url, retryPolicy: new RetryPolicy({ ...FAST, maxRetries: 2 }) },
    image: "python:3.12",
    skipHealthCheck: true,
  }).then(
    () => assert.fail("create should fail"),
    (e) => e,
  );
  assert.ok(err);
  assert.equal(server.hits(), 1);
});

test("a stream body that fetch locked is not resent, and the connect error survives", { timeout: 5000 }, async (t) => {
  const port = await closedPort();

  const config = new ConnectionConfig({
    domain: `http://127.0.0.1:${port}`,
    retryPolicy: new RetryPolicy(FAST),
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());
  const body = new ReadableStream({
    start(c) {
      c.enqueue(new TextEncoder().encode("x"));
      c.close();
    },
  });

  const err = await config
    .fetch(`http://127.0.0.1:${port}/up`, { method: "PUT", body, duplex: "half" })
    .then(
      () => assert.fail("the request should fail"),
      (e) => e,
    );
  assert.ok(body.locked, "fetch locks the stream before it connects");
  assert.doesNotMatch(String(err?.message), /disturbed or locked/);
  const codes = [];
  for (let e = err; e; e = e.cause) codes.push(e.code);
  assert.ok(codes.includes("ECONNREFUSED"), `expected ECONNREFUSED in the cause chain, got ${codes}`);
});
