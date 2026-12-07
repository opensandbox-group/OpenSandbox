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

import { ConnectionConfig } from "@alibaba-group/opensandbox";
import {
  WAKE_MARKER_HEADER,
  WAKE_MARKER_VALUE,
  _resetClientIpCacheForTest,
  _setClientIpForTest,
} from "@alibaba-group/opensandbox/internal";
import { DefaultAdapterFactory } from "../dist/index.js";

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

test("code-interpreter codes.run aborts stalled SSE headers within requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, () => {
    // Accept request and never send response headers.
  });
  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const codes = new DefaultAdapterFactory().createCodes({
    sandbox: { connectionConfig },
    execdBaseUrl: url,
  });

  await assert.rejects(() => codes.run("print('hi')"), /timed out/);
});

test("code-interpreter codes.run keeps an open SSE stream alive past requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  const url = await startServer(t, (_req, res) => {
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write('data: {"type":"init","text":"exec-1","timestamp":1}\n\n');
    const timer = setTimeout(() => {
      if (!res.writableEnded) {
        res.write('data: {"type":"stdout","text":"ok","timestamp":2}\n\n');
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

  const codes = new DefaultAdapterFactory().createCodes({
    sandbox: { connectionConfig },
    execdBaseUrl: url,
  });

  const execution = await codes.run("print('ok')");
  assert.equal(execution.logs.stdout[0]?.text, "ok");
  assert.equal(execution.exitCode, 0);
});

test("code-interpreter codes.run bounds multi-hop SSE redirect chains with requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  let hops = 0;
  const url = await startServer(t, async (req, res) => {
    hops += 1;
    req.resume();
    if (req.url === "/code") {
      await sleep(150);
      res.writeHead(307, { location: "/code-hop-2" });
      res.end();
      return;
    }
    // Stall hop 2 so the single redirect-chain budget fires before hop 2's fresh timer.
  });
  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.3,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const codes = new DefaultAdapterFactory().createCodes({
    sandbox: { connectionConfig },
    execdBaseUrl: url,
  });

  await assert.rejects(() => codes.run("print('redirect')"), /Redirect chain timed out/);
  assert.equal(hops, 2);
});

test("code-interpreter codes.run preserves wake retries across requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  t.after(() => _resetClientIpCacheForTest());

  let attempts = 0;
  const url = await startServer(t, async (req, res) => {
    attempts += 1;
    req.resume();
    await sleep(110);
    if (attempts < 3) {
      res.writeHead(503, {
        [WAKE_MARKER_HEADER]: WAKE_MARKER_VALUE,
        "Retry-After": "0",
      });
      res.end("{}");
      return;
    }
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.end(
      'data: {"type":"stdout","text":"awake","timestamp":1}\n\n' +
      'data: {"type":"execution_complete","timestamp":2,"execution_time":1,"exit_code":0}\n\n',
    );
  });
  const connectionConfig = new ConnectionConfig({
    domain: url.replace(/^http:\/\//, ""),
    requestTimeoutSeconds: 0.25,
    wakeMaxAttempts: 5,
    wakeOverallDeadlineSeconds: 5,
  }).withTransportIfMissing();
  t.after(() => connectionConfig.closeTransport());

  const codes = new DefaultAdapterFactory().createCodes({
    sandbox: { connectionConfig },
    execdBaseUrl: url,
    endpointHeaders: { "X-EXECD-ACCESS-TOKEN": "execd-token" },
  });

  const execution = await codes.run("print('awake')");
  assert.equal(execution.logs.stdout[0]?.text, "awake");
  assert.equal(attempts, 3);
});
