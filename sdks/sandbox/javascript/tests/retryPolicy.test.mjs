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
import { createServer as createTcpServer } from "node:net";
import test from "node:test";

import { ConnectionConfig, RetryPolicy, SandboxWakeTimeoutException } from "../dist/index.js";
import {
  classifyFetchError,
  computeBackoffMs,
  createRetryFetch,
  sdkTimeoutError,
  shouldRetry,
} from "../dist/internal.js";

// No sleeping between attempts unless a test asks for it.
const FAST = { initialBackoffSeconds: 0, maxBackoffSeconds: 0, jitter: "none" };

function socketError(code) {
  return new TypeError("fetch failed", { cause: Object.assign(new Error(code), { code }) });
}

function scripted(steps) {
  const calls = [];
  const fetch = async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    calls.push({
      method: (init?.method ?? request.method).toUpperCase(),
      body: init?.body ?? (request.body ? await request.clone().text() : undefined),
      signal: init?.signal,
    });
    const step = steps[Math.min(calls.length - 1, steps.length - 1)];
    if (typeof step === "function") return step(init);
    if (step instanceof Error) throw step;
    return new Response(step.body ?? "", { status: step.status, headers: step.headers });
  };
  return { fetch, calls };
}

test("GET retries a 503 and returns the success", async () => {
  const { fetch, calls } = scripted([{ status: 503 }, { status: 200, body: "ok" }]);
  const f = createRetryFetch({ baseFetch: fetch, policy: new RetryPolicy(FAST) });
  const res = await f("http://x/v1/sandboxes");
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "ok");
  assert.equal(calls.length, 2);
});

test("POST is not retried on a 503 by default, and is when the caller opts in", async () => {
  const plain = scripted([{ status: 503 }, { status: 200 }]);
  const res = await createRetryFetch({ baseFetch: plain.fetch, policy: new RetryPolicy(FAST) })(
    "http://x/v1/sandboxes",
    { method: "POST", body: "{}" },
  );
  assert.equal(res.status, 503);
  assert.equal(plain.calls.length, 1);

  const optIn = scripted([{ status: 503 }, { status: 200 }]);
  const res2 = await createRetryFetch({
    baseFetch: optIn.fetch,
    policy: new RetryPolicy({ ...FAST, retryableStatusCodesNonIdempotent: [503] }),
  })("http://x/v1/sandboxes", { method: "POST", body: "{}" });
  assert.equal(res2.status, 200);
  assert.deepEqual(optIn.calls.map((c) => c.body), ["{}", "{}"]);
});

test("POST is retried after a refused connection but not after a reset", async () => {
  const refused = scripted([socketError("ECONNREFUSED"), { status: 201 }]);
  const res = await createRetryFetch({ baseFetch: refused.fetch, policy: new RetryPolicy(FAST) })(
    "http://x/v1/sandboxes",
    { method: "POST", body: "{}" },
  );
  assert.equal(res.status, 201);
  assert.equal(refused.calls.length, 2);

  const reset = scripted([socketError("ECONNRESET"), { status: 201 }]);
  await assert.rejects(
    createRetryFetch({ baseFetch: reset.fetch, policy: new RetryPolicy(FAST) })("http://x/v1/sandboxes", {
      method: "POST",
      body: "{}",
    }),
    (err) => err.cause.code === "ECONNRESET",
  );
  assert.equal(reset.calls.length, 1);
});

test("GET is retried after a reset and after a bare TypeError", async () => {
  const s = scripted([socketError("ECONNRESET"), new TypeError("Failed to fetch"), { status: 200 }]);
  const res = await createRetryFetch({ baseFetch: s.fetch, policy: new RetryPolicy(FAST) })("http://x/a");
  assert.equal(res.status, 200);
  assert.equal(s.calls.length, 3);
});

test("a request body from a Request object is replayed on the retry", async () => {
  const s = scripted([{ status: 502 }, { status: 200 }]);
  const f = createRetryFetch({ baseFetch: s.fetch, policy: new RetryPolicy(FAST) });
  const req = new Request("http://x/v1/sandboxes/s1/metadata", { method: "PUT", body: '{"a":"1"}' });
  const res = await f(req);
  assert.equal(res.status, 200);
  assert.deepEqual(s.calls.map((c) => c.body), ['{"a":"1"}', '{"a":"1"}']);
});

test("a streaming body gets one pre-send retry and no status retry", async () => {
  const stream = () =>
    new ReadableStream({
      start(c) {
        c.enqueue(new TextEncoder().encode("x"));
        c.close();
      },
    });
  const preSend = scripted([socketError("ECONNREFUSED"), socketError("ECONNREFUSED"), { status: 200 }]);
  await assert.rejects(
    createRetryFetch({ baseFetch: preSend.fetch, policy: new RetryPolicy(FAST) })("http://x/up", {
      method: "PUT",
      body: stream(),
      duplex: "half",
    }),
  );
  assert.equal(preSend.calls.length, 2);

  const status = scripted([{ status: 503 }, { status: 200 }]);
  const res = await createRetryFetch({ baseFetch: status.fetch, policy: new RetryPolicy(FAST) })("http://x/up", {
    method: "PUT",
    body: stream(),
    duplex: "half",
  });
  assert.equal(res.status, 503);
  assert.equal(status.calls.length, 1);
});

test("the budget is maxRetries after the first attempt", async () => {
  const s = scripted([{ status: 503 }]);
  const res = await createRetryFetch({ baseFetch: s.fetch, policy: new RetryPolicy({ ...FAST, maxRetries: 2 }) })(
    "http://x/a",
  );
  assert.equal(res.status, 503);
  assert.equal(s.calls.length, 3);
});

test("RetryPolicy.disabled() sends once", async () => {
  const s = scripted([{ status: 503 }, { status: 200 }]);
  const res = await createRetryFetch({ baseFetch: s.fetch, policy: RetryPolicy.disabled() })("http://x/a");
  assert.equal(res.status, 503);
  assert.equal(s.calls.length, 1);
});

test("Retry-After sets the wait and onRetry reports the attempt", async () => {
  const events = [];
  const s = scripted([
    { status: 429, headers: { "Retry-After": "0", "x-request-id": "req-1" } },
    { status: 200 },
  ]);
  const policy = new RetryPolicy({ initialBackoffSeconds: 5, onRetry: (e) => events.push(e) });
  const res = await createRetryFetch({ baseFetch: s.fetch, policy })("http://x/a");
  assert.equal(res.status, 200);
  assert.equal(events.length, 1);
  assert.equal(events[0].attempt, 2);
  assert.equal(events[0].retriesUsed, 1);
  assert.equal(events[0].cause, "status_429");
  assert.equal(events[0].statusCode, 429);
  assert.equal(events[0].backoffSeconds, 0);
  assert.equal(events[0].requestId, "req-1");
});

test("an onRetry hook that throws does not stop the retry", async () => {
  const s = scripted([{ status: 503 }, { status: 200 }]);
  const policy = new RetryPolicy({
    ...FAST,
    onRetry: () => {
      throw new Error("hook broke");
    },
  });
  assert.equal((await createRetryFetch({ baseFetch: s.fetch, policy })("http://x/a")).status, 200);
});

test("caller cancellation is terminal", async () => {
  const ac = new AbortController();
  const s = scripted([
    () => {
      ac.abort(new Error("caller gave up"));
      throw socketError("ECONNRESET");
    },
    { status: 200 },
  ]);
  await assert.rejects(
    createRetryFetch({ baseFetch: s.fetch, policy: new RetryPolicy(FAST) })("http://x/a", { signal: ac.signal }),
  );
  assert.equal(s.calls.length, 1);
});

test("SDK exceptions such as the wake timeout are not retried", async () => {
  const wake = new SandboxWakeTimeoutException({ message: "wake", attempts: 5, waitedMs: 1 });
  const s = scripted([wake, { status: 200 }]);
  await assert.rejects(
    createRetryFetch({ baseFetch: s.fetch, policy: new RetryPolicy(FAST) })("http://x/a"),
    (err) => err === wake,
  );
  assert.equal(s.calls.length, 1);
});

test("a per-attempt timeout ends a hung attempt and the GET is retried", async () => {
  const hang = (init) =>
    new Promise((_, reject) => init.signal.addEventListener("abort", () => reject(init.signal.reason)));
  const s = scripted([hang, { status: 200 }]);
  const res = await createRetryFetch({
    baseFetch: s.fetch,
    policy: new RetryPolicy({ ...FAST, perAttemptTimeoutSeconds: 0.05 }),
  })("http://x/a");
  assert.equal(res.status, 200);
  assert.equal(s.calls.length, 2);
});

test("the overall deadline stops further retries", async () => {
  const s = scripted([{ status: 503 }]);
  const started = Date.now();
  const res = await createRetryFetch({
    baseFetch: s.fetch,
    policy: new RetryPolicy({ maxRetries: 10, initialBackoffSeconds: 0.04, maxBackoffSeconds: 0.04, jitter: "none", overallDeadlineSeconds: 0.1 }),
  })("http://x/a");
  assert.equal(res.status, 503);
  assert.ok(s.calls.length >= 2 && s.calls.length <= 3, `attempts: ${s.calls.length}`);
  assert.ok(Date.now() - started < 1000);
});

test("classification follows the OSEP-0017 table", () => {
  assert.equal(classifyFetchError(socketError("ENOTFOUND")).cause, "pre_send");
  assert.equal(classifyFetchError(socketError("UND_ERR_CONNECT_TIMEOUT")).preSend, true);
  assert.equal(classifyFetchError(socketError("ERR_TLS_CERT_ALTNAME_INVALID")).cause, "pre_send");
  assert.equal(classifyFetchError(socketError("CERT_HAS_EXPIRED")).cause, "pre_send");
  assert.equal(classifyFetchError(socketError("UND_ERR_SOCKET")).cause, "unexpected_eof");
  assert.equal(classifyFetchError(socketError("UND_ERR_HEADERS_TIMEOUT")).cause, "read_timeout");
  assert.equal(classifyFetchError(sdkTimeoutError("t")).cause, "read_timeout");
  assert.equal(classifyFetchError(new TypeError("Failed to fetch")).cause, "opaque_transport");
  assert.equal(classifyFetchError(new Error("not transport")), null);

  const policy = new RetryPolicy();
  const status = (code) => ({ transportError: false, preSend: false, statusCode: code, cause: "status_other" });
  assert.equal(shouldRetry({ method: "GET", outcome: status(503), retriesUsed: 0, policy, elapsedMs: 0 }), true);
  assert.equal(shouldRetry({ method: "GET", outcome: status(500), retriesUsed: 0, policy, elapsedMs: 0 }), false);
  assert.equal(shouldRetry({ method: "GET", outcome: status(404), retriesUsed: 0, policy, elapsedMs: 0 }), false);
  assert.equal(shouldRetry({ method: "PATCH", outcome: status(429), retriesUsed: 0, policy, elapsedMs: 0 }), false);
  assert.equal(shouldRetry({ method: "GET", outcome: status(503), retriesUsed: 3, policy, elapsedMs: 0 }), false);
});

test("backoff: exponential without jitter, decorrelated within bounds", () => {
  const none = new RetryPolicy({ jitter: "none", initialBackoffSeconds: 0.1, maxBackoffSeconds: 1 });
  assert.deepEqual([0, 1, 2, 3, 4].map((n) => computeBackoffMs(n, none, 0)), [100, 200, 400, 800, 1000]);

  const dec = new RetryPolicy({ initialBackoffSeconds: 0.1, maxBackoffSeconds: 1 });
  assert.equal(computeBackoffMs(0, dec, 0), 100);
  assert.equal(computeBackoffMs(1, dec, 100, () => 0), 100);
  assert.equal(computeBackoffMs(1, dec, 100, () => 0.999999), 100 + 0.999999 * 100);
  assert.equal(computeBackoffMs(5, dec, 900, () => 1), 1000);

  const full = new RetryPolicy({ jitter: "full", initialBackoffSeconds: 0.1 });
  assert.equal(computeBackoffMs(2, full, 0, () => 0.5), 200);
});

test("invalid policies are rejected", () => {
  assert.throws(() => new RetryPolicy({ maxRetries: -1 }));
  assert.throws(() => new RetryPolicy({ maxRetries: 1.5 }));
  assert.throws(() => new RetryPolicy({ backoffMultiplier: 0.5 }));
  assert.throws(() => new RetryPolicy({ perAttemptTimeoutSeconds: 0 }));
  assert.throws(() => new RetryPolicy({ jitter: "sometimes" }));
});

test("ConnectionConfig retries plain requests over the network but never SSE", async (t) => {
  let hits = { "/plain": 0, "/sse": 0 };
  const server = createServer((req, res) => {
    hits[req.url] += 1;
    if (hits[req.url] < 3) {
      res.writeHead(503).end();
      return;
    }
    res.writeHead(200, { "content-type": "text/plain" }).end("ok");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  const base = `http://127.0.0.1:${server.address().port}`;

  const config = new ConnectionConfig({
    domain: base,
    retryPolicy: new RetryPolicy({ initialBackoffSeconds: 0.001, maxBackoffSeconds: 0.005 }),
  }).withTransportIfMissing();
  t.after(() => config.closeTransport());

  const plain = await config.fetch(`${base}/plain`);
  assert.equal(plain.status, 200);
  assert.equal(await plain.text(), "ok");
  assert.equal(hits["/plain"], 3);

  const sse = await config.sseFetch(`${base}/sse`);
  assert.equal(sse.status, 503);
  await sse.body?.cancel();
  assert.equal(hits["/sse"], 1);

  const fastFail = new ConnectionConfig({ domain: base, retryPolicy: RetryPolicy.disabled() }).withTransportIfMissing();
  t.after(() => fastFail.closeTransport());
  hits["/plain"] = 0;
  const once503 = await fastFail.fetch(`${base}/plain`);
  assert.equal(once503.status, 503);
  await once503.body?.cancel();
  assert.equal(hits["/plain"], 1);
});

test("a cloned ConnectionConfig keeps its retry policy", () => {
  const policy = new RetryPolicy({ maxRetries: 7 });
  const clone = new ConnectionConfig({ retryPolicy: policy }).withTransportIfMissing();
  assert.equal(clone.retryPolicy, policy);
  return clone.closeTransport();
});

test("a POST whose TLS handshake fails is retried as pre-send", async (t) => {
  // A plain TCP server answering an HTTPS client fails the handshake before
  // any HTTP byte is sent (ERR_SSL_WRONG_VERSION_NUMBER in Node).
  let connections = 0;
  const server = createTcpServer((socket) => {
    connections += 1;
    socket.end("HTTP/1.1 400 not tls\r\n\r\n");
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());

  const f = createRetryFetch({ baseFetch: fetch, policy: new RetryPolicy({ ...FAST, maxRetries: 2 }) });
  await assert.rejects(
    f(`https://127.0.0.1:${server.address().port}/v1/sandboxes`, { method: "POST", body: "{}" }),
    (err) => err.cause?.code?.startsWith("ERR_SSL_"),
  );
  assert.equal(connections, 3);
});

test("a POST whose connection closes during the TLS handshake is retried as pre-send", async (t) => {
  // Node reports this as ECONNRESET, the same code as a reset after sending.
  let connections = 0;
  const server = createTcpServer((socket) => {
    connections += 1;
    socket.once("data", () => socket.end());
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());

  const f = createRetryFetch({ baseFetch: fetch, policy: new RetryPolicy({ ...FAST, maxRetries: 2 }) });
  await assert.rejects(
    f(`https://127.0.0.1:${server.address().port}/v1/sandboxes`, { method: "POST", body: "{}" }),
    (err) => {
      assert.equal(err.cause?.code, "ECONNRESET");
      assert.match(err.cause.message, /before secure TLS connection was established/);
      return true;
    },
  );
  assert.equal(connections, 3);
});
