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

import type { paths as ExecdPaths } from "../api/execd.js";
import {
  InvalidArgumentException,
  SandboxException,
  SandboxInternalException,
} from "../core/exceptions.js";
import {
  PTY_WEBSOCKET_PROTOCOL,
  PTY_WEBSOCKET_TOKEN_PREFIX,
  WS_CLOSE_TAKEN_OVER,
  type CreatePtySessionOptions,
  type PtyCloseInfo,
  type PtyConnectOptions,
  type PtyEvent,
  type PtyEventHandlers,
  type PtySession,
  type PtySessionMode,
  type PtySessionRole,
  type PtySessionStatus,
  type PtyWebSocketLike,
} from "../models/pty.js";
import type { ExecdClient } from "../openapi/execdClient.js";
import type { ExecdPty, PtyConnection } from "../services/execdPty.js";
import { throwOnOpenApiFetchError } from "./openapiError.js";

const BIN_STDIN = 0x00;
const BIN_STDOUT = 0x01;
const BIN_STDERR = 0x02;
const BIN_REPLAY = 0x03;

const EXECD_ACCESS_TOKEN_HEADER = "X-EXECD-ACCESS-TOKEN";
const WS_OPEN = 1;
const WS_CLOSING = 2;
const WS_CLOSED = 3;

const utf8Encoder = new TextEncoder();
const utf8Decoder = new TextDecoder("utf-8");

type ApiCreatePtyRequest =
  NonNullable<ExecdPaths["/pty"]["post"]["requestBody"]>["content"]["application/json"];
type ApiCreatePtyOk =
  ExecdPaths["/pty"]["post"]["responses"][201]["content"]["application/json"];
type ApiPtyStatusOk =
  ExecdPaths["/pty/{sessionId}"]["get"]["responses"][200]["content"]["application/json"];

function isNodeRuntime(): boolean {
  const proc = (globalThis as { process?: { versions?: { node?: string } } }).process;
  return Boolean(proc?.versions?.node);
}

function assertNonBlankSessionId(sessionId: string): void {
  if (typeof sessionId !== "string" || !sessionId.trim()) {
    throw new InvalidArgumentException({ message: "sessionId cannot be empty" });
  }
}

function wrapAdapterError(err: unknown, fallbackMessage: string): SandboxException {
  if (err instanceof SandboxException) {
    return err;
  }
  const detail = err instanceof Error && err.message ? `${fallbackMessage}: ${err.message}` : fallbackMessage;
  return new SandboxInternalException({ message: detail, cause: err });
}

/**
 * Encodes a UTF-8 token using strict unpadded RFC 4648 §5 base64url for `pty_auth.go`.
 */
export function encodeBrowserAccessTokenSubprotocol(token: string): string {
  const bytes = utf8Encoder.encode(token);
  if (bytes.length === 0) {
    throw new InvalidArgumentException({ message: "X-EXECD-ACCESS-TOKEN cannot be empty" });
  }
  let binary = "";
  for (const byte of bytes) {
    binary += String.fromCharCode(byte);
  }
  const b64 = btoa(binary)
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/g, "");
  return `${PTY_WEBSOCKET_TOKEN_PREFIX}${b64}`;
}

function findHeaderIgnoreCase(
  headers: Record<string, string> | undefined,
  targetName: string,
): string | undefined {
  if (!headers) return undefined;
  const lower = targetName.toLowerCase();
  for (const [k, v] of Object.entries(headers)) {
    if (k.toLowerCase() === lower) {
      return v;
    }
  }
  return undefined;
}

export function buildPtyWebSocketUrl(
  baseUrl: string,
  sessionId: string,
  opts?: PtyConnectOptions,
): string {
  assertNonBlankSessionId(sessionId);
  if (opts?.since !== undefined) {
    if (!Number.isSafeInteger(opts.since) || opts.since < 0) {
      throw new InvalidArgumentException({
        message: "since must be a non-negative safe integer",
      });
    }
  }
  if (opts?.mode !== undefined && opts.mode !== "holder" && opts.mode !== "viewer") {
    throw new InvalidArgumentException({
      message: "mode must be 'holder' or 'viewer'",
    });
  }
  if (
    opts?.connectTimeoutSeconds !== undefined &&
    (!Number.isFinite(opts.connectTimeoutSeconds) || opts.connectTimeoutSeconds <= 0)
  ) {
    throw new InvalidArgumentException({
      message: "connectTimeoutSeconds must be a positive finite number",
    });
  }

  let parsed: URL;
  try {
    parsed = new URL(baseUrl);
  } catch (err) {
    throw new InvalidArgumentException({
      message: `Invalid execd baseUrl '${baseUrl}'`,
      cause: err,
    });
  }

  const scheme = parsed.protocol.toLowerCase();
  if (scheme === "http:") {
    parsed.protocol = "ws:";
  } else if (scheme === "https:") {
    parsed.protocol = "wss:";
  } else if (scheme !== "ws:" && scheme !== "wss:") {
    throw new InvalidArgumentException({
      message: `Unsupported protocol '${parsed.protocol}' for PTY WebSocket`,
    });
  }

  const basePath = parsed.pathname.replace(/\/+$/g, "");
  parsed.pathname = `${basePath}/pty/${encodeURIComponent(sessionId)}/ws`;

  if (opts?.pty === false) {
    parsed.searchParams.set("pty", "0");
  }
  if (opts?.since !== undefined) {
    parsed.searchParams.set("since", String(opts.since));
  }
  if (opts?.takeover === true) {
    parsed.searchParams.set("takeover", "1");
  }
  if (opts?.mode === "viewer") {
    parsed.searchParams.set("mode", "viewer");
  }

  return parsed.toString();
}

async function toUint8Array(data: unknown): Promise<Uint8Array | string> {
  if (typeof data === "string") {
    return data;
  }
  if (data instanceof Uint8Array) {
    return data;
  }
  if (data instanceof ArrayBuffer) {
    return new Uint8Array(data);
  }
  if (ArrayBuffer.isView(data)) {
    return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  }
  if (typeof Blob !== "undefined" && data instanceof Blob) {
    const buf = await data.arrayBuffer();
    return new Uint8Array(buf);
  }
  throw new SandboxInternalException({
    message: `Unsupported PTY WebSocket frame payload type: ${typeof data}`,
  });
}

function decodePtyFrame(payload: Uint8Array | string): PtyEvent {
  if (payload instanceof Uint8Array) {
    if (payload.byteLength === 0) {
      throw new SandboxInternalException({ message: "Received empty binary PTY frame" });
    }
    const prefix = payload[0]!;
    if (prefix === BIN_STDOUT) {
      const slice = payload.slice(1);
      return { type: "stdout", data: slice, text: utf8Decoder.decode(slice) };
    }
    if (prefix === BIN_STDERR) {
      const slice = payload.slice(1);
      return { type: "stderr", data: slice, text: utf8Decoder.decode(slice) };
    }
    if (prefix === BIN_REPLAY) {
      if (payload.byteLength < 9) {
        throw new SandboxInternalException({
          message: `Malformed PTY replay frame (${payload.byteLength} bytes)`,
        });
      }
      const view = new DataView(payload.buffer, payload.byteOffset + 1, 8);
      const offsetBig = view.getBigInt64(0, false);
      const slice = payload.slice(9);
      return {
        type: "replay",
        offset: Number(offsetBig),
        data: slice,
        text: utf8Decoder.decode(slice),
      };
    }
    throw new SandboxInternalException({
      message: `Unknown PTY binary frame prefix: 0x${prefix.toString(16).padStart(2, "0")}`,
    });
  }

  let parsed: unknown;
  try {
    parsed = JSON.parse(payload);
  } catch (err) {
    throw new SandboxInternalException({
      message: "Malformed JSON PTY control frame",
      cause: err,
    });
  }
  if (!parsed || typeof parsed !== "object") {
    throw new SandboxInternalException({
      message: "Expected JSON object in PTY control frame",
    });
  }

  const obj = parsed as Record<string, unknown>;
  switch (obj.type) {
    case "connected": {
      const mode: PtySessionMode = obj.mode === "pipe" ? "pipe" : "pty";
      const role: PtySessionRole = obj.role === "viewer" ? "viewer" : "holder";
      return {
        type: "connected",
        sessionId: typeof obj.session_id === "string" ? obj.session_id : "",
        mode,
        role,
      };
    }
    case "exit":
      return {
        type: "exit",
        exitCode: typeof obj.exit_code === "number" ? Math.trunc(obj.exit_code) : 0,
      };
    case "error":
      return {
        type: "error",
        code: typeof obj.code === "string" ? obj.code : "",
        error: typeof obj.error === "string" ? obj.error : "",
      };
    case "pong":
      return {
        type: "pong",
        timestamp: typeof obj.timestamp === "number" ? obj.timestamp : undefined,
      };
    default:
      throw new SandboxInternalException({
        message: `Unknown PTY JSON frame type: ${String(obj.type)}`,
      });
  }
}

async function dispatchPtyHandlers(
  event: PtyEvent,
  handlers: PtyEventHandlers | undefined,
): Promise<void> {
  if (!handlers) return;
  switch (event.type) {
    case "connected":
      await handlers.onConnected?.(event);
      break;
    case "stdout":
      await handlers.onStdout?.(event);
      break;
    case "stderr":
      await handlers.onStderr?.(event);
      break;
    case "replay":
      await handlers.onReplay?.(event);
      break;
    case "exit":
      await handlers.onExit?.(event);
      break;
    case "error":
      await handlers.onError?.(event);
      break;
    case "pong":
      await handlers.onPong?.(event);
      break;
  }
}

class PtyConnectionImpl implements PtyConnection {
  private readonly queue: PtyEvent[] = [];
  private readonly waiters: {
    resolve: (result: IteratorResult<PtyEvent>) => void;
    reject: (err: unknown) => void;
  }[] = [];

  private streamDone = false;
  private streamError: SandboxException | undefined;
  private _closeCode: number | undefined;
  private _closeReason: string | undefined;
  private socketCloseResolved = false;
  private closeResolved = false;
  private inCallbackDepth = 0;
  private resolveSocketClosed!: (info: PtyCloseInfo) => void;
  private resolveClosed!: (info: PtyCloseInfo) => void;
  private readonly socketClosed: Promise<PtyCloseInfo>;
  readonly closed: Promise<PtyCloseInfo>;

  constructor(private readonly ws: PtyWebSocketLike) {
    this.socketClosed = new Promise<PtyCloseInfo>((resolve) => {
      this.resolveSocketClosed = resolve;
    });
    this.closed = new Promise<PtyCloseInfo>((resolve) => {
      this.resolveClosed = resolve;
    });
  }

  get closeCode(): number | undefined {
    return this._closeCode;
  }

  get closeReason(): string | undefined {
    return this._closeReason;
  }

  get takenOver(): boolean {
    return this._closeCode === WS_CLOSE_TAKEN_OVER;
  }

  isStreamDone(): boolean {
    return this.streamDone;
  }

  async runInCallback<T>(fn: () => Promise<T>): Promise<T> {
    this.inCallbackDepth += 1;
    try {
      return await fn();
    } finally {
      this.inCallbackDepth -= 1;
    }
  }

  pushEvent(event: PtyEvent): void {
    if (this.streamDone) return;
    const waiter = this.waiters.shift();
    if (waiter) {
      waiter.resolve({ value: event, done: false });
      return;
    }
    this.queue.push(event);
  }

  recordSocketClosed(code: number, reason: string): PtyCloseInfo {
    if (this._closeCode === undefined) {
      this._closeCode = code;
      this._closeReason = reason;
    }
    const info: PtyCloseInfo = {
      code: this._closeCode,
      reason: this._closeReason ?? reason,
      takenOver: this._closeCode === WS_CLOSE_TAKEN_OVER,
    };
    if (!this.socketCloseResolved) {
      this.socketCloseResolved = true;
      this.resolveSocketClosed(info);
    }
    return info;
  }

  failStream(err: SandboxException): void {
    if (this.streamDone) return;
    this.streamError = err;
    this.streamDone = true;
    while (this.waiters.length > 0) {
      this.waiters.shift()!.reject(err);
    }
  }

  finishStream(code: number, reason: string): PtyCloseInfo {
    const info = this.recordSocketClosed(code, reason);
    this.streamDone = true;
    while (this.waiters.length > 0) {
      this.waiters.shift()!.resolve({ value: undefined as unknown as PtyEvent, done: true });
    }
    if (!this.closeResolved) {
      this.closeResolved = true;
      this.resolveClosed(info);
    }
    return info;
  }

  private assertOpen(): void {
    if (this.ws.readyState !== WS_OPEN) {
      throw new SandboxInternalException({
        message: "PTY WebSocket connection is not open",
      });
    }
  }

  async sendStdin(data: Uint8Array | string): Promise<void> {
    this.assertOpen();
    const raw = typeof data === "string" ? utf8Encoder.encode(data) : data;
    const frame = new Uint8Array(1 + raw.byteLength);
    frame[0] = BIN_STDIN;
    frame.set(raw, 1);
    try {
      this.ws.send(frame);
    } catch (err) {
      throw wrapAdapterError(err, "Failed to send PTY stdin frame");
    }
  }

  async resize(cols: number, rows: number): Promise<void> {
    if (!Number.isInteger(cols) || cols <= 0 || cols > 65535) {
      throw new InvalidArgumentException({ message: "cols must be an integer between 1 and 65535" });
    }
    if (!Number.isInteger(rows) || rows <= 0 || rows > 65535) {
      throw new InvalidArgumentException({ message: "rows must be an integer between 1 and 65535" });
    }
    this.assertOpen();
    try {
      this.ws.send(JSON.stringify({ type: "resize", cols, rows }));
    } catch (err) {
      throw wrapAdapterError(err, "Failed to send PTY resize frame");
    }
  }

  async sendSignal(signal: string): Promise<void> {
    if (typeof signal !== "string" || !signal.trim()) {
      throw new InvalidArgumentException({ message: "signal cannot be empty" });
    }
    this.assertOpen();
    try {
      this.ws.send(JSON.stringify({ type: "signal", signal: signal.trim() }));
    } catch (err) {
      throw wrapAdapterError(err, "Failed to send PTY signal frame");
    }
  }

  async ping(): Promise<void> {
    this.assertOpen();
    try {
      this.ws.send(JSON.stringify({ type: "ping" }));
    } catch (err) {
      throw wrapAdapterError(err, "Failed to send PTY ping frame");
    }
  }

  async close(code = 1000, reason = ""): Promise<void> {
    if (this.ws.readyState !== WS_CLOSED && this.ws.readyState !== WS_CLOSING) {
      try {
        this.ws.close(code, reason);
      } catch (err) {
        throw wrapAdapterError(err, "Failed to close PTY WebSocket");
      }
    }
    if (this.ws.readyState === WS_CLOSED) {
      this.recordSocketClosed(this._closeCode ?? code, this._closeReason ?? reason);
    }
    if (this.inCallbackDepth > 0) {
      await this.socketClosed;
      return;
    }
    await this.closed;
  }

  [Symbol.asyncIterator](): AsyncIterator<PtyEvent> {
    return {
      next: (): Promise<IteratorResult<PtyEvent>> => {
        if (this.queue.length > 0) {
          return Promise.resolve({ value: this.queue.shift()!, done: false });
        }
        if (this.streamError) {
          const err = this.streamError;
          this.streamError = undefined;
          return Promise.reject(err);
        }
        if (this.streamDone) {
          return Promise.resolve({ value: undefined as unknown as PtyEvent, done: true });
        }
        return new Promise<IteratorResult<PtyEvent>>((resolve, reject) => {
          this.waiters.push({ resolve, reject });
        });
      },
      return: async (): Promise<IteratorResult<PtyEvent>> => {
        await this.close();
        return { value: undefined as unknown as PtyEvent, done: true };
      },
    };
  }
}

export interface PtyAdapterOptions {
  baseUrl: string;
  headers?: Record<string, string>;
  requestTimeoutSeconds?: number;
}

export class PtyAdapter implements ExecdPty {
  constructor(
    private readonly client: ExecdClient,
    private readonly opts: PtyAdapterOptions,
  ) {}

  async create(opts?: CreatePtySessionOptions): Promise<PtySession> {
    const body: ApiCreatePtyRequest = {};
    if (opts?.cwd !== undefined) {
      body.cwd = opts.cwd;
    }
    if (opts?.command !== undefined) {
      body.command = opts.command;
    }

    let res: { data?: ApiCreatePtyOk; error?: unknown; response: Response };
    try {
      res = await this.client.POST("/pty", {
        body,
        signal: opts?.signal,
      });
    } catch (err) {
      throw wrapAdapterError(err, "Create PTY session failed");
    }
    throwOnOpenApiFetchError(res, "Create PTY session failed");
    if (!res.data?.session_id) {
      throw new SandboxInternalException({
        message: "Create PTY session failed: unexpected empty response",
      });
    }
    return { sessionId: res.data.session_id };
  }

  async getStatus(
    sessionId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<PtySessionStatus> {
    assertNonBlankSessionId(sessionId);
    let res: { data?: ApiPtyStatusOk; error?: unknown; response: Response };
    try {
      res = await this.client.GET("/pty/{sessionId}", {
        params: { path: { sessionId } },
        signal: opts?.signal,
      });
    } catch (err) {
      throw wrapAdapterError(err, `Get PTY session status failed (id=${sessionId})`);
    }
    throwOnOpenApiFetchError(res, `Get PTY session status failed (id=${sessionId})`);
    if (!res.data) {
      throw new SandboxInternalException({
        message: `Get PTY session status failed (id=${sessionId}): empty response`,
      });
    }
    return {
      sessionId: res.data.session_id,
      running: res.data.running,
      outputOffset: res.data.output_offset,
    };
  }

  async get(
    sessionId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<PtySessionStatus> {
    return await this.getStatus(sessionId, opts);
  }

  async delete(sessionId: string, opts?: { signal?: AbortSignal }): Promise<void> {
    assertNonBlankSessionId(sessionId);
    let res: { error?: unknown; response: Response };
    try {
      // Use parseAs: "text" (never "stream"): empty 200 bodies succeed cleanly
      // even without Content-Length: 0, while 404/501 JSON error bodies are
      // parsed by throwOnOpenApiFetchError.
      res = await this.client.DELETE("/pty/{sessionId}", {
        params: { path: { sessionId } },
        parseAs: "text",
        signal: opts?.signal,
      });
    } catch (err) {
      throw wrapAdapterError(err, `Delete PTY session failed (id=${sessionId})`);
    }
    throwOnOpenApiFetchError(res, `Delete PTY session failed (id=${sessionId})`);
  }

  async connect(sessionId: string, opts?: PtyConnectOptions): Promise<PtyConnection> {
    const wsUrl = buildPtyWebSocketUrl(this.opts.baseUrl, sessionId, opts);
    if (opts?.signal?.aborted) {
      throw wrapAdapterError(opts.signal.reason ?? new Error("Aborted"), "PTY WebSocket connect aborted");
    }

    const headers: Record<string, string> = { ...(this.opts.headers ?? {}) };
    const ws = opts?.WebSocket || !isNodeRuntime()
      ? this.instantiateSyncWebSocket(wsUrl, headers, opts)
      : await this.instantiateNodeWebSocket(wsUrl, headers, opts?.signal);
    if (opts?.signal?.aborted) {
      try {
        ws.close();
      } catch {
        // Ignore close error on aborted initialization.
      }
      throw wrapAdapterError(opts.signal.reason ?? new Error("Aborted"), "PTY WebSocket connect aborted");
    }
    try {
      ws.binaryType = "arraybuffer";
    } catch {
      // Custom transports without mutable binaryType ignore this assignment.
    }

    const connection = new PtyConnectionImpl(ws);
    let processingChain = Promise.resolve();

    const enqueueTask = (fn: () => Promise<void>): void => {
      processingChain = processingChain.then(fn).catch((err) => {
        connection.failStream(wrapAdapterError(err, "PTY WebSocket stream error"));
        if (ws.readyState !== WS_CLOSED && ws.readyState !== WS_CLOSING) {
          try {
            ws.close(1000, "Stream error");
          } catch {
            try {
              ws.close();
            } catch {
              // Ignore close failure on broken transport.
            }
          }
        }
        if (ws.readyState === WS_CLOSED) {
          connection.finishStream(connection.closeCode ?? 1000, connection.closeReason ?? "Stream error");
        }
      });
    };

    const timeoutSeconds = opts?.connectTimeoutSeconds ?? this.opts.requestTimeoutSeconds;

    await new Promise<void>((resolve, reject) => {
      let settled = false;
      let timer: ReturnType<typeof setTimeout> | undefined;

      const cleanupHandshake = (): void => {
        if (timer !== undefined) {
          clearTimeout(timer);
          timer = undefined;
        }
        opts?.signal?.removeEventListener("abort", onAbort);
      };

      const failHandshake = (err: SandboxException): void => {
        if (settled) return;
        settled = true;
        cleanupHandshake();
        try {
          ws.close();
        } catch {
          // Ignore close error during failed handshake.
        }
        reject(err);
      };

      const onAbort = (): void => {
        if (!settled) {
          failHandshake(
            wrapAdapterError(
              opts?.signal?.reason ?? new Error("Aborted"),
              "PTY WebSocket handshake aborted",
            ),
          );
          return;
        }
        void connection.close();
      };

      if (opts?.signal) {
        opts.signal.addEventListener("abort", onAbort, { once: true });
        if (opts.signal.aborted) {
          onAbort();
          return;
        }
      }

      if (timeoutSeconds !== undefined && timeoutSeconds > 0) {
        timer = setTimeout(() => {
          failHandshake(
            new SandboxInternalException({
              message: `PTY WebSocket handshake timed out after ${timeoutSeconds}s`,
            }),
          );
        }, timeoutSeconds * 1000);
      }

      ws.addEventListener("open", () => {
        if (settled) return;
        if (opts?.signal?.aborted) {
          onAbort();
          return;
        }
        settled = true;
        cleanupHandshake();
        if (opts?.signal) {
          opts.signal.addEventListener("abort", () => {
            void connection.close();
          }, { once: true });
          if (opts.signal.aborted) {
            void connection.close();
          }
        }
        resolve();
      });

      if (ws.readyState === WS_OPEN && !settled) {
        if (opts?.signal?.aborted) {
          onAbort();
          return;
        }
        settled = true;
        cleanupHandshake();
        if (opts?.signal) {
          opts.signal.addEventListener("abort", () => {
            void connection.close();
          }, { once: true });
        }
        resolve();
      }

      ws.addEventListener("message", (event: { data?: unknown }) => {
        if (connection.isStreamDone()) return;
        enqueueTask(async () => {
          if (connection.isStreamDone()) return;
          const normalized = await toUint8Array(event?.data);
          const decoded = decodePtyFrame(normalized);
          await connection.runInCallback(async () => {
            await dispatchPtyHandlers(decoded, opts?.handlers);
          });
          connection.pushEvent(decoded);
        });
      });

      ws.addEventListener("error", (event: unknown) => {
        const underlying = (event as { error?: unknown; message?: string } | undefined)?.error ?? event;
        if (!settled) {
          const rawMsg = (event as { message?: string } | undefined)?.message;
          const errMsg =
            (rawMsg && rawMsg.length > 0 ? rawMsg : undefined) ??
            (underlying instanceof Error ? underlying.message : "WebSocket handshake failed");
          failHandshake(
            new SandboxInternalException({
              message: `PTY WebSocket handshake failed: ${errMsg}`,
              cause: underlying,
            }),
          );
          return;
        }
        enqueueTask(async () => {
          connection.failStream(
            wrapAdapterError(underlying, "PTY WebSocket transport error"),
          );
          if (ws.readyState !== WS_CLOSED && ws.readyState !== WS_CLOSING) {
            try {
              ws.close(1000, "Transport error");
            } catch {
              try {
                ws.close();
              } catch {
                // Ignore close error on broken transport.
              }
            }
          }
        });
      });

      ws.addEventListener("close", (event: { code?: number; reason?: string }) => {
        const code = typeof event?.code === "number" ? event.code : 1006;
        const reason = typeof event?.reason === "string" ? event.reason : "";
        if (!settled) {
          failHandshake(
            new SandboxInternalException({
              message: `PTY WebSocket closed before handshake completed (code=${code}${reason ? `, reason=${reason}` : ""})`,
            }),
          );
          return;
        }
        connection.recordSocketClosed(code, reason);
        enqueueTask(async () => {
          const info = connection.finishStream(code, reason);
          await connection.runInCallback(async () => {
            await opts?.handlers?.onClose?.(info);
          });
        });
      });
    });

    return connection;
  }

  private instantiateSyncWebSocket(
    wsUrl: string,
    headers: Record<string, string>,
    opts?: PtyConnectOptions,
  ): PtyWebSocketLike {
    try {
      if (opts?.WebSocket) {
        const CustomWS = opts.WebSocket;
        const useHeaders = opts.allowCustomHeaders ?? CustomWS.length >= 3;
        if (useHeaders) {
          return new CustomWS(wsUrl, [PTY_WEBSOCKET_PROTOCOL], { headers });
        }
        return new CustomWS(wsUrl, this.buildBrowserProtocols(headers));
      }

      const GlobalWS = (globalThis as { WebSocket?: new (url: string, protocols?: string[]) => PtyWebSocketLike }).WebSocket;
      if (!GlobalWS) {
        throw new SandboxInternalException({
          message: "No WebSocket implementation available in this JavaScript runtime; pass opts.WebSocket",
        });
      }
      return new GlobalWS(wsUrl, this.buildBrowserProtocols(headers));
    } catch (err) {
      throw wrapAdapterError(err, "Failed to initialize PTY WebSocket");
    }
  }

  private async instantiateNodeWebSocket(
    wsUrl: string,
    headers: Record<string, string>,
    signal?: AbortSignal,
  ): Promise<PtyWebSocketLike> {
    try {
      const mod = await import("undici");
      if (signal?.aborted) {
        throw signal.reason ?? new Error("Aborted");
      }
      const UndiciWS = (mod as unknown as {
        WebSocket?: new (
          url: string,
          options?: { headers?: Record<string, string>; protocols?: string[] },
        ) => PtyWebSocketLike;
      }).WebSocket;
      if (UndiciWS) {
        return new UndiciWS(wsUrl, {
          headers,
          protocols: [PTY_WEBSOCKET_PROTOCOL],
        });
      }
      return this.instantiateSyncWebSocket(wsUrl, headers);
    } catch (err) {
      throw wrapAdapterError(err, "Failed to initialize PTY WebSocket");
    }
  }

  private buildBrowserProtocols(headers: Record<string, string>): string[] {
    const token = findHeaderIgnoreCase(headers, EXECD_ACCESS_TOKEN_HEADER);
    if (token !== undefined && token.length > 0) {
      return [PTY_WEBSOCKET_PROTOCOL, encodeBrowserAccessTokenSubprotocol(token)];
    }
    return [PTY_WEBSOCKET_PROTOCOL];
  }
}
