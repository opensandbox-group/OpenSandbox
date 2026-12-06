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

export const PTY_WEBSOCKET_PROTOCOL = "opensandbox-pty";
export const PTY_WEBSOCKET_TOKEN_PREFIX = "base64url.bearer.execd.opensandbox.";
export const WS_CLOSE_TAKEN_OVER = 4001;

export type PtySessionMode = "pty" | "pipe";
export type PtySessionRole = "holder" | "viewer";

export interface CreatePtySessionOptions {
  cwd?: string;
  command?: string;
  signal?: AbortSignal;
}

export interface PtySession {
  sessionId: string;
}

export interface PtySessionStatus {
  sessionId: string;
  running: boolean;
  outputOffset: number;
}

export interface PtyConnectedEvent {
  type: "connected";
  sessionId: string;
  mode: PtySessionMode;
  role: PtySessionRole;
}

export interface PtyOutputEvent {
  type: "stdout" | "stderr" | "replay";
  data: Uint8Array;
  text: string;
  offset?: number;
}

export interface PtyExitEvent {
  type: "exit";
  exitCode: number;
}

export interface PtyErrorEvent {
  type: "error";
  code: string;
  error: string;
}

export interface PtyPongEvent {
  type: "pong";
  timestamp?: number;
}

export type PtyEvent =
  | PtyConnectedEvent
  | PtyOutputEvent
  | PtyExitEvent
  | PtyErrorEvent
  | PtyPongEvent;

export interface PtyCloseInfo {
  code: number;
  reason: string;
  takenOver: boolean;
}

export interface PtyEventHandlers {
  onConnected?: (event: PtyConnectedEvent) => void | Promise<void>;
  onStdout?: (event: PtyOutputEvent) => void | Promise<void>;
  onStderr?: (event: PtyOutputEvent) => void | Promise<void>;
  onReplay?: (event: PtyOutputEvent) => void | Promise<void>;
  onExit?: (event: PtyExitEvent) => void | Promise<void>;
  onError?: (event: PtyErrorEvent) => void | Promise<void>;
  onPong?: (event: PtyPongEvent) => void | Promise<void>;
  onClose?: (info: PtyCloseInfo) => void | Promise<void>;
}

/**
 * Minimal W3C / WHATWG / `ws` compatible WebSocket instance shape.
 */
export interface PtyWebSocketLike {
  readonly readyState: number;
  binaryType?: string;
  send(data: string | Uint8Array | ArrayBuffer): void;
  close(code?: number, reason?: string): void;
  addEventListener(type: string, listener: (event: any) => void): void;
  removeEventListener?(type: string, listener: (event: any) => void): void;
}

export type PtyWebSocketConstructor = new (
  url: string,
  protocols?: string | string[],
  options?: { headers?: Record<string, string> },
) => PtyWebSocketLike;

export interface PtyConnectOptions {
  /**
   * Launch or attach in PTY mode (`true`, default) or plain stdin/stdout/stderr pipe mode (`false` -> `pty=0`).
   */
  pty?: boolean;
  /**
   * Non-negative byte offset into the session replay buffer (`outputOffset` from `getStatus`).
   */
  since?: number;
  /**
   * Evict an existing read/write holder (`4001 TAKEN_OVER`) instead of failing with HTTP `409`.
   */
  takeover?: boolean;
  /**
   * Connection role: `"holder"` (default exclusive read/write) or `"viewer"` (concurrent read-only).
   */
  mode?: PtySessionRole;
  /**
   * Optional AbortSignal cancelling the WebSocket handshake or closing the active session.
   */
  signal?: AbortSignal;
  /**
   * Optional timeout in seconds bounding the WebSocket opening handshake.
   */
  connectTimeoutSeconds?: number;
  /**
   * Optional custom WebSocket constructor (for example `ws.WebSocket` on older runtimes or custom transports).
   */
  WebSocket?: PtyWebSocketConstructor;
  /**
   * Controls whether a custom `WebSocket` constructor receives `{ headers }` as its third argument (`true`)
   * or uses browser `Sec-WebSocket-Protocol` bearer-token encoding (`false`).
   * Defaults to `WebSocket.length >= 3` when `WebSocket` is provided.
   */
  allowCustomHeaders?: boolean;
  /**
   * Optional event callbacks invoked in stream order alongside `AsyncIterable<PtyEvent>` iteration.
   */
  handlers?: PtyEventHandlers;
}
