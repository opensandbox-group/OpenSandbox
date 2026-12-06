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
import crypto from "node:crypto";
import http from "node:http";
import test from "node:test";

import {
  ConnectionConfig,
  InvalidArgumentException,
  PTY_WEBSOCKET_PROTOCOL,
  PTY_WEBSOCKET_TOKEN_PREFIX,
  Sandbox,
  SandboxApiException,
  SandboxInternalException,
  WS_CLOSE_TAKEN_OVER,
} from "../dist/index.js";
import {
  PtyAdapter,
  createDataPlaneHeaders,
  createExecdClient,
  encodeBrowserAccessTokenSubprotocol,
} from "../dist/internal.js";

const WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

function encodeWsServerFrame(opcode, payloadBytes) {
  const payload = Buffer.from(payloadBytes);
  const len = payload.length;
  let header;
  if (len < 126) {
    header = Buffer.alloc(2);
    header[0] = 0x80 | opcode;
    header[1] = len;
  } else if (len < 65536) {
    header = Buffer.alloc(4);
    header[0] = 0x80 | opcode;
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = 0x80 | opcode;
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  return Buffer.concat([header, payload]);
}

function encodeWsCloseFrame(code, reason) {
  const reasonBuf = Buffer.from(reason, "utf8");
  const payload = Buffer.alloc(2 + reasonBuf.length);
  payload.writeUInt16BE(code, 0);
  reasonBuf.copy(payload, 2);
  return encodeWsServerFrame(0x08, payload);
}

function createWsFrameReader(onFrame) {
  let buf = Buffer.alloc(0);
  return (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    while (buf.length >= 2) {
      const opcode = buf[0] & 0x0f;
      const masked = (buf[1] & 0x80) !== 0;
      let len = buf[1] & 0x7f;
      let offset = 2;
      if (len === 126) {
        if (buf.length < 4) return;
        len = buf.readUInt16BE(2);
        offset = 4;
      } else if (len === 127) {
        if (buf.length < 10) return;
        len = Number(buf.readBigUInt64BE(2));
        offset = 10;
      }
      const maskLen = masked ? 4 : 0;
      if (buf.length < offset + maskLen + len) return;
      const mask = masked ? buf.subarray(offset, offset + 4) : null;
      offset += maskLen;
      const payload = Buffer.from(buf.subarray(offset, offset + len));
      buf = buf.subarray(offset + len);
      if (mask) {
        for (let i = 0; i < payload.length; i += 1) {
          payload[i] ^= mask[i & 3];
        }
      }
      onFrame(opcode, payload);
    }
  };
}

test("PtyAdapter REST create (201), getStatus (200/404), and delete (empty 200 / 404 / 501)", async () => {
  const requests = [];
  const fetchMock = async (input, init) => {
    const req = input instanceof Request ? input : new Request(input, init);
    const bodyText = req.method === "POST" ? await req.clone().text() : "";
    requests.push({ method: req.method, url: req.url, headers: req.headers, bodyText });
    const { pathname } = new URL(req.url);

    if (req.method === "POST" && pathname.endsWith("/pty")) {
      return new Response(JSON.stringify({ session_id: "pty-js-1" }), {
        status: 201,
        headers: { "content-type": "application/json" },
      });
    }
    if (req.method === "GET" && pathname.endsWith("/pty/pty-js-1")) {
      return new Response(
        JSON.stringify({ session_id: "pty-js-1", running: true, output_offset: 1024 }),
        { status: 200, headers: { "content-type": "application/json" } },
      );
    }
    if (req.method === "GET" && pathname.endsWith("/pty/missing")) {
      return new Response(
        JSON.stringify({ code: "CONTEXT_NOT_FOUND", message: "pty session missing not found" }),
        { status: 404, headers: { "content-type": "application/json" } },
      );
    }
    if (req.method === "DELETE" && pathname.endsWith("/pty/pty-js-1")) {
      return new Response(null, { status: 200 });
    }
    if (req.method === "DELETE" && pathname.endsWith("/pty/missing")) {
      return new Response(
        JSON.stringify({ code: "CONTEXT_NOT_FOUND", message: "pty session missing not found" }),
        { status: 404, headers: { "content-type": "application/json" } },
      );
    }
    if (req.method === "DELETE" && pathname.endsWith("/pty/windows")) {
      return new Response(
        JSON.stringify({
          code: "NOT_SUPPORTED",
          message: "pty sessions are not supported on this platform",
        }),
        { status: 501, headers: { "content-type": "application/json" } },
      );
    }
    return new Response("unexpected", { status: 405 });
  };

  const baseUrl = "https://proxy.example.com/sandboxes/sbx-1/proxy/44772";
  const headers = createDataPlaneHeaders(
    {},
    { "X-EXECD-ACCESS-TOKEN": "execd-tok" },
    true,
    "tenant-api-key",
  );
  const client = createExecdClient({ baseUrl, headers, fetch: fetchMock });
  const pty = new PtyAdapter(client, { baseUrl, headers });

  const created = await pty.create({ cwd: "/workspace", command: "bash -i" });
  assert.equal(created.sessionId, "pty-js-1");
  assert.deepEqual(JSON.parse(requests[0].bodyText), { cwd: "/workspace", command: "bash -i" });
  assert.equal(requests[0].headers.get("open-sandbox-api-key"), "tenant-api-key");
  assert.equal(requests[0].headers.get("x-execd-access-token"), "execd-tok");

  const status = await pty.getStatus("pty-js-1");
  assert.deepEqual(status, { sessionId: "pty-js-1", running: true, outputOffset: 1024 });
  assert.deepEqual(await pty.get("pty-js-1"), status);

  await assert.rejects(
    () => pty.getStatus("missing"),
    (err) =>
      err instanceof SandboxApiException &&
      err.statusCode === 404 &&
      err.error.code === "CONTEXT_NOT_FOUND",
  );

  await pty.delete("pty-js-1");

  await assert.rejects(
    () => pty.delete("missing"),
    (err) =>
      err instanceof SandboxApiException &&
      err.statusCode === 404 &&
      err.error.code === "CONTEXT_NOT_FOUND",
  );

  await assert.rejects(
    () => pty.delete("windows"),
    (err) =>
      err instanceof SandboxApiException &&
      err.statusCode === 501 &&
      err.error.code === "NOT_SUPPORTED",
  );
});

test("PtyAdapter real local WebSocket loopback (undici, proxy vs direct headers, frames, 4001 TAKEN_OVER)", async () => {
  const handshakes = [];

  const server = http.createServer((req, res) => {
    res.writeHead(404, { "content-type": "application/json" });
    res.end(JSON.stringify({ code: "CONTEXT_NOT_FOUND", message: "not found" }));
  });

  server.on("upgrade", (req, socket) => {
    handshakes.push({ url: req.url, headers: { ...req.headers } });
    const parsedUrl = new URL(req.url, "http://127.0.0.1");

    if (parsedUrl.pathname === "/pty/conflict/ws") {
      const body = JSON.stringify({ code: "ALREADY_CONNECTED", message: "busy" });
      socket.write(
        `HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: ${Buffer.byteLength(body)}\r\nConnection: close\r\n\r\n${body}`,
      );
      socket.destroy();
      return;
    }

    const offered = String(req.headers["sec-websocket-protocol"] ?? "")
      .split(",")
      .map((s) => s.trim());
    assert.ok(offered.includes(PTY_WEBSOCKET_PROTOCOL));

    const accept = crypto
      .createHash("sha1")
      .update(String(req.headers["sec-websocket-key"]) + WS_GUID)
      .digest("base64");

    socket.write(
      [
        "HTTP/1.1 101 Switching Protocols",
        "Upgrade: websocket",
        "Connection: Upgrade",
        `Sec-WebSocket-Protocol: ${PTY_WEBSOCKET_PROTOCOL}`,
        `Sec-WebSocket-Accept: ${accept}`,
        "\r\n",
      ].join("\r\n"),
    );

    const mode = parsedUrl.searchParams.get("pty") === "0" ? "pipe" : "pty";
    const role = parsedUrl.searchParams.get("mode") === "viewer" ? "viewer" : "holder";

    // Send 0x03 replay frame (offset=128 + "replayed\n") then connected frame.
    const replayText = Buffer.from("replayed\n", "utf8");
    const replayPayload = Buffer.alloc(1 + 8 + replayText.length);
    replayPayload[0] = 0x03;
    replayPayload.writeBigInt64BE(128n, 1);
    replayText.copy(replayPayload, 9);
    socket.write(encodeWsServerFrame(0x02, replayPayload));

    socket.write(
      encodeWsServerFrame(
        0x01,
        Buffer.from(
          JSON.stringify({ type: "connected", session_id: "s1", mode, role }),
          "utf8",
        ),
      ),
    );

    const readFrames = createWsFrameReader((opcode, payload) => {
      if (socket.writableEnded || socket.destroyed) {
        return;
      }
      if (opcode === 0x08) {
        socket.write(encodeWsCloseFrame(1000, ""));
        socket.end();
        return;
      }
      if (opcode === 0x02 && payload.length > 0 && payload[0] === 0x00) {
        const stdin = payload.subarray(1);
        socket.write(encodeWsServerFrame(0x02, Buffer.concat([Buffer.from([0x01]), stdin])));
        socket.write(
          encodeWsServerFrame(0x02, Buffer.concat([Buffer.from([0x02]), Buffer.from("stderr!\n")])),
        );
        return;
      }
      if (opcode === 0x01) {
        const ctrl = JSON.parse(payload.toString("utf8"));
        if (ctrl.type === "ping") {
          socket.write(
            encodeWsServerFrame(0x01, Buffer.from(JSON.stringify({ type: "pong", timestamp: 99 }))),
          );
        } else if (ctrl.type === "resize") {
          socket.write(
            encodeWsServerFrame(
              0x02,
              Buffer.concat([
                Buffer.from([0x01]),
                Buffer.from(`resized:${ctrl.cols}x${ctrl.rows}\n`),
              ]),
            ),
          );
        } else if (ctrl.type === "signal" && ctrl.signal === "SIGINT") {
          socket.write(
            encodeWsServerFrame(
              0x01,
              Buffer.from(
                JSON.stringify({
                  type: "error",
                  code: "READ_ONLY",
                  error: "viewer connections are read-only",
                }),
              ),
            ),
          );
        } else if (ctrl.type === "signal" && ctrl.signal === "SIGTERM") {
          socket.write(
            encodeWsServerFrame(0x01, Buffer.from(JSON.stringify({ type: "exit", exit_code: 0 }))),
          );
          socket.write(encodeWsCloseFrame(1000, "process exited"));
          socket.end();
        } else if (ctrl.type === "signal" && ctrl.signal === "SIGHUP") {
          socket.write(encodeWsCloseFrame(WS_CLOSE_TAKEN_OVER, "TAKEN_OVER"));
          socket.end();
        }
      }
    });

    socket.on("data", readFrames);
  });

  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  const baseUrl = `http://127.0.0.1:${port}`;

  try {
    // 1. Proxy mode forwards OPEN-SANDBOX-API-KEY and X-EXECD-ACCESS-TOKEN
    const proxyHeaders = createDataPlaneHeaders(
      {},
      { "X-EXECD-ACCESS-TOKEN": "execd-tok-proxy" },
      true,
      "tenant-proxy-key",
    );
    const proxyPty = new PtyAdapter(createExecdClient({ baseUrl, headers: proxyHeaders }), {
      baseUrl,
      headers: proxyHeaders,
      requestTimeoutSeconds: 5,
    });

    const callbackEvents = [];
    const conn = await proxyPty.connect("s1", {
      pty: false,
      since: 128,
      takeover: true,
      mode: "viewer",
      handlers: {
        onConnected: (e) => callbackEvents.push(e.type),
        onReplay: (e) => callbackEvents.push(`${e.type}:${e.offset}`),
        onExit: (e) => callbackEvents.push(`${e.type}:${e.exitCode}`),
      },
    });

    const iterator = conn[Symbol.asyncIterator]();
    const ev1 = (await iterator.next()).value;
    assert.equal(ev1.type, "replay");
    assert.equal(ev1.offset, 128);
    assert.equal(ev1.text, "replayed\n");

    const ev2 = (await iterator.next()).value;
    assert.deepEqual(ev2, {
      type: "connected",
      sessionId: "s1",
      mode: "pipe",
      role: "viewer",
    });

    await conn.sendStdin("hi\n");
    const ev3 = (await iterator.next()).value;
    assert.equal(ev3.type, "stdout");
    assert.equal(ev3.text, "hi\n");

    const ev4 = (await iterator.next()).value;
    assert.equal(ev4.type, "stderr");
    assert.equal(ev4.text, "stderr!\n");

    await conn.resize(100, 30);
    const ev5 = (await iterator.next()).value;
    assert.equal(ev5.text, "resized:100x30\n");

    await conn.ping();
    const ev6 = (await iterator.next()).value;
    assert.deepEqual(ev6, { type: "pong", timestamp: 99 });

    await conn.sendSignal("SIGINT");
    const ev7 = (await iterator.next()).value;
    assert.deepEqual(ev7, {
      type: "error",
      code: "READ_ONLY",
      error: "viewer connections are read-only",
    });

    await conn.sendSignal("SIGTERM");
    const ev8 = (await iterator.next()).value;
    assert.deepEqual(ev8, { type: "exit", exitCode: 0 });

    const doneRes = await iterator.next();
    assert.equal(doneRes.done, true);
    assert.equal(conn.takenOver, false);
    assert.deepEqual(callbackEvents, ["replay:128", "connected", "exit:0"]);

    assert.equal(handshakes[0].headers["open-sandbox-api-key"], "tenant-proxy-key");
    assert.equal(handshakes[0].headers["x-execd-access-token"], "execd-tok-proxy");
    assert.match(handshakes[0].url, /pty=0/);
    assert.match(handshakes[0].url, /since=128/);
    assert.match(handshakes[0].url, /takeover=1/);
    assert.match(handshakes[0].url, /mode=viewer/);

    // 2. Direct mode omits OPEN-SANDBOX-API-KEY and surfaces 4001 TAKEN_OVER
    const directHeaders = createDataPlaneHeaders(
      { "Open-Sandbox-Api-Key": "should-not-leak" },
      { "X-EXECD-ACCESS-TOKEN": "execd-tok-direct" },
      false,
      "tenant-proxy-key",
    );
    const directPty = new PtyAdapter(createExecdClient({ baseUrl, headers: directHeaders }), {
      baseUrl,
      headers: directHeaders,
      requestTimeoutSeconds: 5,
    });

    const conn2 = await directPty.connect("s1");
    await conn2.sendSignal("SIGHUP");
    const collected = [];
    for await (const ev of conn2) {
      collected.push(ev);
    }
    assert.ok(collected.some((e) => e.type === "connected"));
    assert.equal(conn2.closeCode, WS_CLOSE_TAKEN_OVER);
    assert.equal(conn2.closeReason, "TAKEN_OVER");
    assert.equal(conn2.takenOver, true);
    assert.equal(handshakes[1].headers["open-sandbox-api-key"], undefined);
    assert.equal(handshakes[1].headers["x-execd-access-token"], "execd-tok-direct");

    // 3. Pre-upgrade 409 rejection wraps into SandboxInternalException (subclass of SandboxException)
    await assert.rejects(
      () => directPty.connect("conflict"),
      (err) => err instanceof SandboxInternalException,
    );
  } finally {
    await new Promise((resolve) => server.close(resolve));
  }
});

test("Browser 2-arg WebSocket subprotocol auth encoding + Blob FIFO ordering + custom factory fallback", async () => {
  const token = "a/token+with=separators";
  const encodedProto = encodeBrowserAccessTokenSubprotocol(token);
  assert.ok(encodedProto.startsWith(PTY_WEBSOCKET_TOKEN_PREFIX));
  assert.ok(!encodedProto.includes("="));
  assert.ok(!encodedProto.includes("+"));
  assert.ok(!encodedProto.includes("/"));
  const decoded = Buffer.from(
    encodedProto.slice(PTY_WEBSOCKET_TOKEN_PREFIX.length),
    "base64url",
  ).toString("utf8");
  assert.equal(decoded, token);

  let capturedProtocols;
  class FakeBrowserWebSocket {
    constructor(url, protocols) {
      this.url = url;
      capturedProtocols = protocols;
      this.readyState = 0;
      this.listeners = new Map();
      queueMicrotask(() => {
        this.readyState = 1;
        this.emit("open", {});
        // Deliver a Blob binary stdout frame immediately followed by synchronous JSON exit frame
        const blob = new Blob([new Uint8Array([0x01, 0x6f, 0x6b])]);
        this.emit("message", { data: blob });
        this.emit("message", { data: JSON.stringify({ type: "exit", exit_code: 0 }) });
        this.readyState = 3;
        this.emit("close", { code: 1000, reason: "" });
      });
    }
    addEventListener(type, fn) {
      const list = this.listeners.get(type) ?? [];
      list.push(fn);
      this.listeners.set(type, list);
    }
    emit(type, ev) {
      for (const fn of this.listeners.get(type) ?? []) {
        fn(ev);
      }
    }
    send() {}
    close() {
      this.readyState = 3;
    }
  }

  const pty = new PtyAdapter(createExecdClient({ baseUrl: "http://127.0.0.1:44772" }), {
    baseUrl: "http://127.0.0.1:44772",
    headers: { "X-EXECD-ACCESS-TOKEN": token },
  });

  await assert.rejects(
    () => pty.connect("s1", { since: -5 }),
    (err) => err instanceof InvalidArgumentException,
  );

  const conn = await pty.connect("s1", { WebSocket: FakeBrowserWebSocket });
  assert.deepEqual(capturedProtocols, [PTY_WEBSOCKET_PROTOCOL, encodedProto]);

  const events = [];
  for await (const ev of conn) {
    events.push(ev);
  }
  assert.equal(events.length, 2);
  assert.equal(events[0].type, "stdout");
  assert.equal(events[0].text, "ok");
  assert.equal(events[1].type, "exit");

  // Custom AdapterFactory omitting `pty` compiles and falls back to unavailablePtyService
  const customFactory = {
    createLifecycleStack: () => ({
      sandboxes: {
        getSandboxEndpoint: async () => ({ endpoint: "127.0.0.1:44772", headers: {} }),
      },
    }),
    createExecdStack: () => ({
      commands: {},
      files: {},
      health: { ping: async () => true },
      metrics: {},
    }),
    createEgressStack: () => ({
      egress: {},
    }),
  };

  const sbx = await Sandbox.connect({
    sandboxId: "sbx-custom-no-pty",
    connectionConfig: {
      domain: "http://127.0.0.1:8080",
      fetch: async () => new Response("{}"),
    },
    adapterFactory: customFactory,
    skipHealthCheck: true,
  });
  try {
    await assert.rejects(
      () => sbx.pty.create(),
      (err) => err instanceof SandboxInternalException,
    );
  } finally {
    await sbx.close();
  }
});

test("PtyAdapter handles close() inside callbacks, stream errors, and mid-init abort cleanly", async () => {
  class FakeControllableWebSocket {
    static lastInstance = null;
    constructor(url, protocols) {
      this.url = url;
      this.protocols = protocols;
      this.readyState = 0;
      this.listeners = new Map();
      FakeControllableWebSocket.lastInstance = this;
      queueMicrotask(() => {
        if (this.readyState === 0) {
          this.readyState = 1;
          this.emit("open", {});
        }
      });
    }
    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, new Set());
      this.listeners.get(type).add(fn);
    }
    removeEventListener(type, fn) {
      this.listeners.get(type)?.delete(fn);
    }
    emit(type, ev) {
      for (const fn of [...(this.listeners.get(type) ?? [])]) {
        fn(ev);
      }
    }
    send() {}
    close(code = 1000, reason = "") {
      if (this.readyState === 3) return;
      this.readyState = 3;
      this.emit("close", { code, reason });
    }
  }

  const pty = new PtyAdapter(createExecdClient({ baseUrl: "http://127.0.0.1:44772" }), {
    baseUrl: "http://127.0.0.1:44772",
  });

  // 1. Calling `await conn.close()` inside `onExit` does NOT deadlock
  let connRef = null;
  let onCloseSeen = false;
  connRef = await pty.connect("s-reentrant", {
    WebSocket: FakeControllableWebSocket,
    handlers: {
      onExit: async () => {
        await connRef.close();
      },
      onClose: async () => {
        onCloseSeen = true;
      },
    },
  });
  FakeControllableWebSocket.lastInstance.emit("message", {
    data: JSON.stringify({ type: "exit", exit_code: 0 }),
  });
  await connRef.closed;
  assert.equal(onCloseSeen, true);

  // 2. Throwing handler closes underlying transport and stops subsequent handlers
  let stdoutCalls = 0;
  const connErr = await pty.connect("s-err", {
    WebSocket: FakeControllableWebSocket,
    handlers: {
      onStdout: async () => {
        stdoutCalls += 1;
        throw new Error("consumer boom");
      },
    },
  });
  const sockErr = FakeControllableWebSocket.lastInstance;
  const iterErr = connErr[Symbol.asyncIterator]();
  const nextPromise = iterErr.next();
  sockErr.emit("message", { data: new Uint8Array([0x01, 0x61]) });
  sockErr.emit("message", { data: new Uint8Array([0x01, 0x62]) });
  await assert.rejects(
    () => nextPromise,
    (err) => err instanceof SandboxInternalException && err.message.includes("consumer boom"),
  );
  assert.equal(sockErr.readyState, 3);
  assert.equal(stdoutCalls, 1);

  // 3. Aborting signal during Node WebSocket initialization rejects and never leaves socket open
  const ac = new AbortController();
  const connectPromise = pty.connect("s-abort-gap", { signal: ac.signal });
  ac.abort(new Error("aborted-mid-init"));
  await assert.rejects(() => connectPromise);

  // 4. Real undici WebSocket closes cleanly (valid close code 1000) and resolves `closed` on throwing handler
  const liveSrv = http.createServer();
  let serverCloseCode = null;
  const serverClosePromise = new Promise((resolve) => {
    liveSrv.on("upgrade", (req, socket) => {
      const accept = crypto
        .createHash("sha1")
        .update(`${req.headers["sec-websocket-key"]}${WS_GUID}`)
        .digest("base64");
      socket.write(
        [
          "HTTP/1.1 101 Switching Protocols",
          "Upgrade: websocket",
          "Connection: Upgrade",
          `Sec-WebSocket-Accept: ${accept}`,
          `Sec-WebSocket-Protocol: ${PTY_WEBSOCKET_PROTOCOL}`,
          "",
          "",
        ].join("\r\n"),
      );
      socket.on(
        "data",
        createWsFrameReader((opcode, payload) => {
          if (opcode === 0x08) {
            serverCloseCode = payload.length >= 2 ? payload.readUInt16BE(0) : 1005;
            socket.end(encodeWsCloseFrame(serverCloseCode, ""));
            resolve(serverCloseCode);
          }
        }),
      );
      socket.write(encodeWsServerFrame(0x02, Buffer.from([0x01, 0x68, 0x69])));
    });
  });
  await new Promise((resolve) => liveSrv.listen(0, "127.0.0.1", resolve));
  const addr = liveSrv.address();
  try {
    const livePty = new PtyAdapter(createExecdClient({ baseUrl: `http://127.0.0.1:${addr.port}` }), {
      baseUrl: `http://127.0.0.1:${addr.port}`,
    });
    const liveConn = await livePty.connect("s-live-err", {
      handlers: {
        onStdout: async () => {
          throw new Error("live handler failure");
        },
      },
    });
    const liveIter = liveConn[Symbol.asyncIterator]();
    await assert.rejects(
      () => liveIter.next(),
      (err) => err instanceof SandboxInternalException && err.message.includes("live handler failure"),
    );
    const closeInfo = await liveConn.closed;
    assert.equal(closeInfo.code, 1000);
    const seenCode = await serverClosePromise;
    assert.equal(seenCode, 1000);
    assert.equal(serverCloseCode, 1000);
  } finally {
    await new Promise((resolve) => liveSrv.close(() => resolve()));
  }
});
