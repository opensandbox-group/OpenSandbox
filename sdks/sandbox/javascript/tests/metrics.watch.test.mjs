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
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import {
  ConnectionConfig,
  Sandbox,
  SandboxApiException,
  createDefaultAdapterFactory,
} from "../dist/index.js";
import { MetricsAdapter, _setClientIpForTest } from "../dist/internal.js";

test("MetricsAdapter.watchMetrics parses SSE, NDJSON, UTF-8 chunk splits, transient errors, and unknown fields", async () => {
  const encoder = new TextEncoder();
  const utf8Note = encoder.encode("状态正常🚀");
  const head = encoder.encode(
    '\uFEFF: keepalive\r\nevent: metric\nid: 1\nretry: 1000\ndata: {"cpu_count":2,"cpu_used_pct":12.5,"mem_total_mib":1024,"mem_used_mib":256,"timestamp":1000,"note":"',
  );
  const tail = encoder.encode(
    '","future_field":{"ok":true}}\n\n' +
      '{"error":"transient sampler error"}\n' +
      '{"cpu_count":4,"cpu_used_pct":55.0,"mem_total_mib":2048,"mem_used_mib":512,"timestamp":2000,"extra_num":99}\n' +
      "data: {\n" +
      'data: "cpu_count": 8, "cpu_used_pct": 80.0,\n' +
      'data: "mem_total_mib": 4096, "mem_used_mib": 1024, "timestamp": 3000\n' +
      "data: }\n\n",
  );

  const chunk1 = new Uint8Array(head.length + 5);
  chunk1.set(head, 0);
  chunk1.set(utf8Note.subarray(0, 5), head.length);

  const chunk2 = new Uint8Array(utf8Note.length - 5 + tail.length);
  chunk2.set(utf8Note.subarray(5), 0);
  chunk2.set(tail, utf8Note.length - 5);

  let requestedUrl = "";
  let requestedHeaders = {};
  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(chunk1);
      controller.enqueue(chunk2);
      controller.close();
    },
  });

  const adapter = new MetricsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:44772/",
      headers: { "X-EXECD-ACCESS-TOKEN": "tok-abc" },
      fetch: async (url, init) => {
        requestedUrl = String(url);
        requestedHeaders = init?.headers ?? {};
        return new Response(stream, {
          status: 200,
          headers: { "content-type": "text/event-stream" },
        });
      },
    },
  );

  const got = [];
  for await (const m of adapter.watchMetrics()) {
    got.push(m);
  }

  assert.equal(requestedUrl, "http://127.0.0.1:44772/metrics/watch");
  assert.equal(requestedHeaders.accept, "text/event-stream");
  assert.equal(requestedHeaders["X-EXECD-ACCESS-TOKEN"], "tok-abc");
  assert.deepEqual(got, [
    {
      cpuCount: 2,
      cpuUsedPercentage: 12.5,
      memoryTotalMiB: 1024,
      memoryUsedMiB: 256,
      timestamp: 1000,
    },
    {
      cpuCount: 4,
      cpuUsedPercentage: 55,
      memoryTotalMiB: 2048,
      memoryUsedMiB: 512,
      timestamp: 2000,
    },
    {
      cpuCount: 8,
      cpuUsedPercentage: 80,
      memoryTotalMiB: 4096,
      memoryUsedMiB: 1024,
      timestamp: 3000,
    },
  ]);
});

test("MetricsAdapter.watchMetrics cancels underlying ReadableStream on early break", async () => {
  const encoder = new TextEncoder();
  let cancelled = false;

  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(
        encoder.encode(
          '{"cpu_count":2,"cpu_used_pct":10,"mem_total_mib":1024,"mem_used_mib":128,"timestamp":1}\n',
        ),
      );
    },
    cancel() {
      cancelled = true;
    },
  });

  const adapter = new MetricsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:44772",
      fetch: async () =>
        new Response(stream, {
          status: 200,
          headers: { "content-type": "text/event-stream" },
        }),
    },
  );

  const seen = [];
  for await (const m of adapter.watchMetrics()) {
    seen.push(m.timestamp);
    break;
  }

  assert.deepEqual(seen, [1]);
  assert.equal(cancelled, true);
});

test("MetricsAdapter.watchMetrics cancels stream and throws AbortError on AbortController.abort()", async () => {
  const encoder = new TextEncoder();
  let cancelled = false;
  const ac = new AbortController();

  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(
        encoder.encode(
          '{"cpu_count":2,"cpu_used_pct":10,"mem_total_mib":1024,"mem_used_mib":128,"timestamp":1}\n',
        ),
      );
    },
    cancel() {
      cancelled = true;
    },
  });

  const adapter = new MetricsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:44772",
      fetch: async () =>
        new Response(stream, {
          status: 200,
          headers: { "content-type": "text/event-stream" },
        }),
    },
  );

  const seen = [];
  await assert.rejects(
    async () => {
      for await (const m of adapter.watchMetrics({ signal: ac.signal })) {
        seen.push(m.timestamp);
        setTimeout(() => ac.abort(), 10);
      }
    },
    (err) => err?.name === "AbortError",
  );

  assert.deepEqual(seen, [1]);
  assert.equal(cancelled, true);
});

for (const status of [401, 500]) {
  test(`MetricsAdapter.watchMetrics throws SandboxApiException on HTTP ${status}`, async () => {
    const adapter = new MetricsAdapter(
      {},
      {
        baseUrl: "http://127.0.0.1:44772",
        fetch: async () =>
          new Response(
            JSON.stringify({ code: "RUNTIME_ERROR", message: "metrics failed" }),
            {
              status,
              headers: {
                "content-type": "application/json",
                "x-request-id": "req-99",
              },
            },
          ),
      },
    );

    await assert.rejects(
      async () => {
        for await (const _ of adapter.watchMetrics()) {
          // unreachable
        }
      },
      (err) => {
        assert.ok(err instanceof SandboxApiException);
        assert.equal(err.statusCode, status);
        assert.equal(err.requestId, "req-99");
        assert.equal(err.error.code, "RUNTIME_ERROR");
        assert.equal(err.message, "metrics failed");
        return true;
      },
    );
  });
}

test("DefaultAdapterFactory wires metrics.watchMetrics over real HTTP SSE and closes socket on break", async (t) => {
  _setClientIpForTest("127.0.0.1");
  let capturedHeaders;
  let serverStreamClosedResolve;
  const serverStreamClosed = new Promise((resolve) => {
    serverStreamClosedResolve = resolve;
  });

  const server = createServer((req, res) => {
    capturedHeaders = req.headers;
    res.writeHead(200, { "content-type": "text/event-stream" });
    res.write(
      '{"cpu_count":1,"cpu_used_pct":2,"mem_total_mib":512,"mem_used_mib":64,"timestamp":42}\n',
    );
    res.on("close", () => serverStreamClosedResolve(true));
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const { port } = server.address();

  const config = new ConnectionConfig({
    domain: `127.0.0.1:${port}`,
    apiKey: "secret-api-key",
    useServerProxy: true,
    wakeRetryEnabled: false,
  }).withTransportIfMissing();

  t.after(async () => {
    await config.closeTransport();
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });

  const factory = createDefaultAdapterFactory();
  const stack = factory.createExecdStack({
    connectionConfig: config,
    execdBaseUrl: `http://127.0.0.1:${port}`,
    endpointHeaders: { "X-EXECD-ACCESS-TOKEN": "execd-tok" },
  });

  const got = [];
  for await (const m of stack.metrics.watchMetrics()) {
    got.push(m);
    break;
  }

  assert.equal(got.length, 1);
  assert.equal(got[0].timestamp, 42);
  assert.equal(capturedHeaders["x-execd-access-token"], "execd-tok");
  assert.equal(capturedHeaders["open-sandbox-api-key"], "secret-api-key");
  assert.equal(await serverStreamClosed, true);
});

test("MetricsAdapter.watchMetrics preserves multiline SSE across CRLF and split CR/LF chunks", async () => {
  const encoder = new TextEncoder();
  const chunks = [
    encoder.encode("data: {\r"),
    encoder.encode('\ndata: "cpu_count": 4, "cpu_used_pct": 25.0,\r\n'),
    encoder.encode('data: "mem_total_mib": 1024, "mem_used_mib": 256, "timestamp": 7777\r'),
    encoder.encode("\ndata: }\r\n\r\n"),
  ];

  const stream = new ReadableStream({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(chunk);
      }
      controller.close();
    },
  });

  const adapter = new MetricsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:44772",
      fetch: async () =>
        new Response(stream, {
          status: 200,
          headers: { "content-type": "text/event-stream" },
        }),
    },
  );

  const got = [];
  for await (const m of adapter.watchMetrics()) {
    got.push(m);
  }

  assert.deepEqual(got, [
    {
      cpuCount: 4,
      cpuUsedPercentage: 25,
      memoryTotalMiB: 1024,
      memoryUsedMiB: 256,
      timestamp: 7777,
    },
  ]);
});

test("MetricsAdapter.watchMetrics buffers multiline SSE split scalar and nested object until event boundary", async () => {
  const encoder = new TextEncoder();
  const payload = encoder.encode(
    "data: {\n" +
      'data:   "cpu_used_pct": 12.5,\n' +
      'data:   "mem_total_mib": 1024,\n' +
      'data:   "mem_used_mib": 256,\n' +
      'data:   "timestamp": 4000,\n' +
      'data:   "cpu_count":\n' +
      "data:   2\n" +
      "data: }\n\n" +
      "data: {\n" +
      'data:   "cpu_count": 4,\n' +
      'data:   "cpu_used_pct": 50.0,\n' +
      'data:   "mem_total_mib": 2048,\n' +
      'data:   "mem_used_mib": 512,\n' +
      'data:   "timestamp": 5000,\n' +
      'data:   "future_field":\n' +
      'data:   {"nested": true}\n' +
      "data: }",
  );

  const stream = new ReadableStream({
    start(controller) {
      controller.enqueue(payload);
      controller.close();
    },
  });

  const adapter = new MetricsAdapter(
    {},
    {
      baseUrl: "http://127.0.0.1:44772",
      fetch: async () =>
        new Response(stream, {
          status: 200,
          headers: { "content-type": "text/event-stream" },
        }),
    },
  );

  const got = [];
  for await (const m of adapter.watchMetrics()) {
    got.push(m);
  }

  assert.deepEqual(got, [
    {
      cpuCount: 2,
      cpuUsedPercentage: 12.5,
      memoryTotalMiB: 1024,
      memoryUsedMiB: 256,
      timestamp: 4000,
    },
    {
      cpuCount: 4,
      cpuUsedPercentage: 50,
      memoryTotalMiB: 2048,
      memoryUsedMiB: 512,
      timestamp: 5000,
    },
  ]);
});

test("Custom ExecdMetrics implementing only getMetrics remains source- and runtime-compatible", async () => {
  const pkgRoot = fileURLToPath(new URL("..", import.meta.url));
  const require = createRequire(import.meta.url);
  const tscBin = require.resolve("typescript/bin/tsc");
  const tmpDir = mkdtempSync(join(pkgRoot, ".tmp-metrics-typecheck-"));
  try {
    const sampleTs = join(tmpDir, "legacyMetricsAdapter.ts");
    writeFileSync(
      sampleTs,
      [
        'import type { AdapterFactory, ExecdMetrics, Sandbox } from "../dist/index.js";',
        "",
        "const legacyMetrics: ExecdMetrics = {",
        "  async getMetrics() {",
        "    return { cpuCount: 2, cpuUsedPercentage: 10, memoryTotalMiB: 512, memoryUsedMiB: 64, timestamp: 1 };",
        "  },",
        "};",
        "",
        "export async function consume(sandbox: Sandbox, _factory?: AdapterFactory): Promise<number> {",
        "  for await (const m of sandbox.watchMetrics()) {",
        "    return m.timestamp;",
        "  }",
        "  return (await legacyMetrics.getMetrics()).timestamp;",
        "}",
      ].join("\n"),
      "utf8",
    );

    execFileSync(
      process.execPath,
      [
        tscBin,
        "--noEmit",
        "--strict",
        "--module",
        "NodeNext",
        "--moduleResolution",
        "NodeNext",
        "--target",
        "ES2022",
        sampleTs,
      ],
      { cwd: pkgRoot, stdio: "pipe" },
    );
  } finally {
    rmSync(tmpDir, { recursive: true, force: true });
  }

  const sandbox = await Sandbox.connect({
    id: "sbx-legacy",
    skipHealthCheck: true,
    connectionConfig: new ConnectionConfig({
      domain: "127.0.0.1:8080",
      wakeRetryEnabled: false,
    }),
    adapterFactory: {
      createLifecycleStack: () => ({
        sandboxes: {
          getSandboxEndpoint: async () => ({ endpoint: "127.0.0.1:44772", headers: {} }),
        },
      }),
      createExecdStack: () => ({
        commands: {},
        files: {},
        health: { ping: async () => true },
        metrics: {
          getMetrics: async () => ({
            cpuCount: 2,
            cpuUsedPercentage: 10,
            memoryTotalMiB: 512,
            memoryUsedMiB: 64,
            timestamp: 99,
          }),
        },
      }),
      createEgressStack: () => ({ egress: {} }),
    },
  });

  try {
    const pointInTime = await sandbox.getMetrics();
    assert.equal(pointInTime.timestamp, 99);
    assert.throws(
      () => sandbox.watchMetrics(),
      /The selected metrics adapter does not support streaming metrics/,
    );
  } finally {
    await sandbox.close();
  }
});
