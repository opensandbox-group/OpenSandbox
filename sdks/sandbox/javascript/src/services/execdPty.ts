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

import type {
  CreatePtySessionOptions,
  PtyCloseInfo,
  PtyConnectOptions,
  PtyEvent,
  PtySession,
  PtySessionStatus,
} from "../models/pty.js";

export interface PtyConnection extends AsyncIterable<PtyEvent> {
  readonly closeCode: number | undefined;
  readonly closeReason: string | undefined;
  readonly takenOver: boolean;
  readonly closed: Promise<PtyCloseInfo>;

  sendStdin(data: Uint8Array | string): Promise<void>;
  resize(cols: number, rows: number): Promise<void>;
  sendSignal(signal: string): Promise<void>;
  ping(): Promise<void>;
  close(code?: number, reason?: string): Promise<void>;
}

export interface ExecdPty {
  create(opts?: CreatePtySessionOptions): Promise<PtySession>;
  getStatus(sessionId: string, opts?: { signal?: AbortSignal }): Promise<PtySessionStatus>;
  get(sessionId: string, opts?: { signal?: AbortSignal }): Promise<PtySessionStatus>;
  delete(sessionId: string, opts?: { signal?: AbortSignal }): Promise<void>;
  connect(sessionId: string, opts?: PtyConnectOptions): Promise<PtyConnection>;
}
