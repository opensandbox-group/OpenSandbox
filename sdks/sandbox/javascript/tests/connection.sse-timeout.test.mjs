// Copyright 2026 The OpenSandbox Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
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
import { _setClientIpForTest } from "../dist/internal.js";

test("sseFetch times out when response headers never arrive within requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  const server = createServer((_req, _res) => {
    // Intentionally hang before sending response headers.
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });

  const url = `http://127.0.0.1:${server.address().port}/command`;
  const config = new ConnectionConfig({
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  await assert.rejects(
    () => config.sseFetch(url, { method: "POST" }),
    /\[sse\] Request timed out \(timeoutSeconds=0\.1\)/,
  );
});

test("sseFetch keeps long-lived SSE stream open past requestTimeoutSeconds once headers arrive", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  const server = createServer(async (_req, res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.write('data: {"type":"stdout","text":"first"}\n\n');
    await sleep(200);
    res.end('data: {"type":"stdout","text":"second"}\n\n');
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });

  const url = `http://127.0.0.1:${server.address().port}/command`;
  const config = new ConnectionConfig({
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  const response = await config.sseFetch(url, { method: "POST" });
  const body = await response.text();
  assert.match(body, /first/);
  assert.match(body, /second/);
});

test("execd commands.runStream redirect chain respects requestTimeoutSeconds", { timeout: 5000 }, async (t) => {
  _setClientIpForTest("127.0.0.1");
  let hops = 0;
  const server = createServer((_req, res) => {
    hops += 1;
    res.writeHead(307, { Location: `/hop/${hops}` });
    res.end();
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });

  const baseUrl = `http://127.0.0.1:${server.address().port}`;
  const config = new ConnectionConfig({
    requestTimeoutSeconds: 0.1,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  // Make each hop pause slightly so the overall redirect chain exceeds 0.1s
  server.removeAllListeners("request");
  server.on("request", async (_req, res) => {
    await sleep(60);
    hops += 1;
    res.writeHead(307, { Location: `/hop/${hops}` });
    res.end();
  });

  const factory = new DefaultAdapterFactory();
  const stack = factory.createExecdStack({
    connectionConfig: config,
    execdBaseUrl: baseUrl,
    endpointHeaders: {},
  });

  await assert.rejects(
    async () => {
      for await (const _event of stack.commands.runStream("echo hi")) {
        // consume
      }
    },
    /Redirect chain timed out/,
  );
});
