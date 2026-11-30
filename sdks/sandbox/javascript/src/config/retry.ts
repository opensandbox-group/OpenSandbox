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

import { SandboxConnectionException, SandboxTimeoutException } from "../core/exceptions.js";
import { isWakeTimeoutResponse, parseRetryAfterMs, RETRY_AFTER_CAP_MS, sleepWithAbort } from "./wakeRetry.js";

export interface RetryEvent {
  /** Number of the failed attempt, starting at one. */
  attempt: number;
  retriesUsed: number;
  method: string;
  url: string;
  cause: string;
  statusCode?: number;
  backoffMs: number;
  requestId?: string;
  exception?: unknown;
}

/** Transport retries. Set maxRetries to zero for fast-fail behavior. */
export interface RetryPolicy {
  maxRetries?: number;
  initialBackoffMs?: number;
  maxBackoffMs?: number;
  backoffMultiplier?: number;
  jitter?: "none" | "full" | "decorrelated";
  retryableStatusCodesIdempotent?: readonly number[];
  retryableStatusCodesNonIdempotent?: readonly number[];
  perAttemptTimeoutMs?: number;
  overallDeadlineMs?: number;
  onRetry?: (event: RetryEvent) => void;
}

export const RetryPolicy = {
  disabled: (): RetryPolicy => ({ maxRetries: 0 }),
};

export function resolveRetryPolicy(options: RetryPolicy = {}) {
  const policy = {
    maxRetries: options.maxRetries ?? 3,
    initialBackoffMs: options.initialBackoffMs ?? 500,
    maxBackoffMs: options.maxBackoffMs ?? 30_000,
    backoffMultiplier: options.backoffMultiplier ?? 2,
    jitter: options.jitter ?? "decorrelated",
    retryableStatusCodesIdempotent: Object.freeze([...(options.retryableStatusCodesIdempotent ?? [408, 425, 429, 500, 502, 503, 504])]),
    retryableStatusCodesNonIdempotent: Object.freeze([...(options.retryableStatusCodesNonIdempotent ?? [])]),
    perAttemptTimeoutMs: options.perAttemptTimeoutMs,
    overallDeadlineMs: options.overallDeadlineMs,
    onRetry: options.onRetry,
  };
  const timerMax = 2_147_483_647;
  if (!Number.isSafeInteger(policy.maxRetries) || policy.maxRetries < 0 ||
      !(policy.initialBackoffMs >= 0 && policy.initialBackoffMs <= policy.maxBackoffMs && policy.maxBackoffMs <= timerMax) ||
      !Number.isFinite(policy.backoffMultiplier) || policy.backoffMultiplier < 1 ||
      !["none", "full", "decorrelated"].includes(policy.jitter) ||
      [policy.perAttemptTimeoutMs, policy.overallDeadlineMs].some((ms) => ms !== undefined && !(ms > 0 && ms <= timerMax))) {
    throw new RangeError("Invalid transport retry policy");
  }
  return Object.freeze(policy);
}

function isReplayableBody(body: BodyInit | null | undefined): boolean {
  return body == null || typeof body === "string" || body instanceof ArrayBuffer ||
    ArrayBuffer.isView(body) || body instanceof Blob || body instanceof FormData || body instanceof URLSearchParams;
}

const requestBodies = new WeakMap<Request, BodyInit>();

// openapi-fetch converts even an in-memory serialized body to a stream on
// Request. Capture the actual input at construction; never tee arbitrary streams.
export class ReplayableRequest extends Request {
  constructor(input: RequestInfo | URL, init?: RequestInit) {
    super(input, init);
    // Re-encoding Request-owned FormData would generate a different boundary
    // than the one already present in the Request's Content-Type header.
    if (init?.body != null && !(init.body instanceof FormData) && isReplayableBody(init.body)) {
      requestBodies.set(this, init.body);
    }
  }
}

const IDEMPOTENT = new Set(["GET", "HEAD", "PUT", "DELETE", "OPTIONS"]);
const PRE_SEND_CODES = new Set(["ENOTFOUND", "EAI_AGAIN", "ECONNREFUSED", "UND_ERR_CONNECT_TIMEOUT",
  "ERR_TLS_CERT_ALTNAME_INVALID", "CERT_HAS_EXPIRED", "DEPTH_ZERO_SELF_SIGNED_CERT", "UNABLE_TO_VERIFY_LEAF_SIGNATURE"]);

export function createRetryFetch(baseFetch: typeof fetch, policy: ReturnType<typeof resolveRetryPolicy>): typeof fetch {
  return async (input, init) => {
    const request = input instanceof Request ? input : undefined;
    const body = init?.body ?? (request && requestBodies.get(request));
    const replayable = isReplayableBody(body) && !(body == null && request?.body != null);
    const method = (init?.method ?? request?.method ?? "GET").toUpperCase();
    const url = request?.url ?? String(input);
    const idempotent = IDEMPOTENT.has(method);
    const statuses = idempotent ? policy.retryableStatusCodesIdempotent : policy.retryableStatusCodesNonIdempotent;
    const caller = init?.signal ?? request?.signal ?? undefined;
    const deadline = policy.overallDeadlineMs === undefined ? undefined : new AbortController();
    const timer = deadline && setTimeout(() => deadline.abort(new SandboxTimeoutException({
      message: "The HTTP retry deadline expired",
    })), policy.overallDeadlineMs);
    const signal = deadline && caller ? AbortSignal.any([caller, deadline.signal]) : deadline?.signal ?? caller;
    let previous = policy.initialBackoffMs;
    try {
      for (let used = 0; ; used++) {
        caller?.throwIfAborted();
        signal?.throwIfAborted();
        let response: Response | undefined;
        let exception: unknown;
        let retry: boolean;
        let cause: string;
        try {
          const attemptInit = signal === caller ? init : { ...init, signal };
          // The client-IP transport can copy the Request before fetch consumes
          // it. Give it a fresh Request as well as fresh bytes on replay.
          const retryInput = used > 0 && request && body != null ? new Request(request, { method: init?.method, body }) : input;
          response = await baseFetch(retryInput, attemptInit);
          retry = !response.ok && !isWakeTimeoutResponse(response) && statuses.includes(response.status);
          cause = `STATUS_${response.status}`;
        } catch (error) {
          caller?.throwIfAborted();
          signal?.throwIfAborted();
          if (error instanceof SandboxTimeoutException) {
            exception = error;
            cause = "READ_TIMEOUT";
            retry = idempotent;
          } else if (error instanceof TypeError) {
            const code = (error.cause as { code?: string } | undefined)?.code;
            const preSend = code !== undefined && PRE_SEND_CODES.has(code);
            exception = new SandboxConnectionException({ message: error.message, cause: error, isPreSend: preSend });
            cause = preSend ? "PRE_SEND" : "OPAQUE_TRANSPORT";
            // A failure on a natively followed redirect can occur after the
            // original mutation reached the first origin. Only retry one known hop.
            const redirect = init?.redirect ?? request?.redirect ?? "follow";
            retry = idempotent || (preSend && redirect !== "follow");
          } else {
            throw error;
          }
        }
        if (signal?.aborted) {
          void response?.body?.cancel().catch(() => undefined);
          caller?.throwIfAborted();
          signal.throwIfAborted();
        }
        if (!replayable || !retry || used >= policy.maxRetries) {
          if (response) return response;
          throw exception;
        }
        const initial = policy.initialBackoffMs;
        const max = policy.maxBackoffMs;
        const exponential = initial === 0 ? 0 : Math.min(max, initial * policy.backoffMultiplier ** used);
        previous = policy.jitter === "none" ? exponential : policy.jitter === "full" ? Math.random() * exponential :
          (used === 0 || initial === 0 ? initial : Math.min(max, initial + Math.random() * (previous * policy.backoffMultiplier - initial)));
        const retryAfter = parseRetryAfterMs(response?.headers.get("retry-after"));
        const backoffMs = retryAfter === null ? previous : Math.min(retryAfter, RETRY_AFTER_CAP_MS);
        const requestId = response?.headers.get("x-request-id") ?? undefined;
        void response?.body?.cancel().catch(() => undefined);
        // eslint-disable-next-line no-console
        console.warn("[opensandbox] HTTP retry", { attempt: used + 1, method, cause, backoffMs, requestId });
        try {
          policy.onRetry?.({ attempt: used + 1, retriesUsed: used, method, url, cause,
            statusCode: response?.status, backoffMs, requestId, exception });
        } catch {
          // eslint-disable-next-line no-console
          console.warn("[opensandbox] HTTP retry callback failed");
        }
        await sleepWithAbort(backoffMs, signal);
      }
    } finally {
      clearTimeout(timer);
    }
  };
}
