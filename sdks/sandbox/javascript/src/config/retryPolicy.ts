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

/**
 * General request retry (OSEP-0017), matching the Python, Go and Kotlin SDKs.
 *
 * Idempotent methods retry on transport failures and on the configured
 * statuses. `POST`/`PATCH` retry only on pre-send failures, which prove no
 * byte reached the server, unless the caller opts statuses in. The OSEP-0024
 * wake-timeout retry is a separate, inner layer and is not affected here.
 */

import {
  captureReplay,
  dispatchReplay,
  parseRetryAfterMs,
  releaseReplay,
  RETRY_AFTER_CAP_MS,
  sleepWithAbort,
} from "./wakeRetry.js";

export type JitterMode = "none" | "full" | "decorrelated";

export type RetryCause =
  | "pre_send"
  | "opaque_transport"
  | "read_timeout"
  | "write_timeout"
  | "unexpected_eof"
  | "status_408"
  | "status_425"
  | "status_429"
  | "status_500"
  | "status_502"
  | "status_503"
  | "status_504"
  | "status_other";

/** Passed to {@link RetryPolicyOptions.onRetry} before each backoff sleep. */
export interface RetryEvent {
  /** 1-based index of the upcoming attempt (the first retry is attempt 2). */
  attempt: number;
  /** Retries consumed so far, i.e. `attempt - 1`. */
  retriesUsed: number;
  method: string;
  url: string;
  cause: RetryCause;
  statusCode: number | null;
  backoffSeconds: number;
  /** `X-Request-ID` of the last response, if any. */
  requestId: string | null;
  error: unknown;
}

export interface RetryPolicyOptions {
  /** Retries after the first attempt. `0` turns general retry off. Default 3. */
  maxRetries?: number;
  /** Default 0.5. */
  initialBackoffSeconds?: number;
  /** Default 30. */
  maxBackoffSeconds?: number;
  /** Default 2. */
  backoffMultiplier?: number;
  /** Default `"decorrelated"`. */
  jitter?: JitterMode;
  /** Statuses that retry `GET/HEAD/PUT/DELETE/OPTIONS`. Default 429, 502, 503. */
  retryableStatusCodesIdempotent?: Iterable<number>;
  /** Statuses that retry `POST/PATCH`. Empty by default: opt in only when duplicates are acceptable. */
  retryableStatusCodesNonIdempotent?: Iterable<number>;
  /** Timeout for each attempt. `null` keeps only the connection's request timeout. */
  perAttemptTimeoutSeconds?: number | null;
  /** Wall-clock cap across all attempts of one request. `null` means no cap. */
  overallDeadlineSeconds?: number | null;
  /** Non-blocking hook fired before each backoff sleep. Errors it throws are ignored. */
  onRetry?: ((event: RetryEvent) => void) | null;
}

const IDEMPOTENT_METHODS = new Set(["GET", "HEAD", "PUT", "DELETE", "OPTIONS"]);

export const DEFAULT_RETRYABLE_STATUS_CODES_IDEMPOTENT: readonly number[] = [429, 502, 503];

export function isIdempotentMethod(method: string): boolean {
  return IDEMPOTENT_METHODS.has(method.toUpperCase());
}

function nonNegative(name: string, value: number): number {
  if (!Number.isFinite(value) || value < 0) {
    throw new Error(`${name} must be a finite number >= 0, got ${String(value)}`);
  }
  return value;
}

function positiveOrNull(name: string, value: number | null | undefined): number | null {
  if (value == null) return null;
  if (!Number.isFinite(value) || value <= 0) {
    throw new Error(`${name} must be a positive number or null, got ${String(value)}`);
  }
  return value;
}

export class RetryPolicy {
  readonly maxRetries: number;
  readonly initialBackoffSeconds: number;
  readonly maxBackoffSeconds: number;
  readonly backoffMultiplier: number;
  readonly jitter: JitterMode;
  readonly retryableStatusCodesIdempotent: ReadonlySet<number>;
  readonly retryableStatusCodesNonIdempotent: ReadonlySet<number>;
  readonly perAttemptTimeoutSeconds: number | null;
  readonly overallDeadlineSeconds: number | null;
  readonly onRetry: ((event: RetryEvent) => void) | null;

  constructor(opts: RetryPolicyOptions = {}) {
    const maxRetries = opts.maxRetries ?? 3;
    if (!Number.isInteger(maxRetries) || maxRetries < 0) {
      throw new Error(`maxRetries must be an integer >= 0, got ${String(opts.maxRetries)}`);
    }
    this.maxRetries = maxRetries;
    this.initialBackoffSeconds = nonNegative("initialBackoffSeconds", opts.initialBackoffSeconds ?? 0.5);
    this.maxBackoffSeconds = nonNegative("maxBackoffSeconds", opts.maxBackoffSeconds ?? 30);
    const multiplier = opts.backoffMultiplier ?? 2;
    if (!Number.isFinite(multiplier) || multiplier < 1) {
      throw new Error(`backoffMultiplier must be finite and >= 1, got ${String(multiplier)}`);
    }
    this.backoffMultiplier = multiplier;
    const jitter = opts.jitter ?? "decorrelated";
    if (jitter !== "none" && jitter !== "full" && jitter !== "decorrelated") {
      throw new Error(`jitter must be "none", "full" or "decorrelated", got ${String(jitter)}`);
    }
    this.jitter = jitter;
    this.retryableStatusCodesIdempotent = new Set(
      opts.retryableStatusCodesIdempotent ?? DEFAULT_RETRYABLE_STATUS_CODES_IDEMPOTENT,
    );
    this.retryableStatusCodesNonIdempotent = new Set(opts.retryableStatusCodesNonIdempotent ?? []);
    this.perAttemptTimeoutSeconds = positiveOrNull("perAttemptTimeoutSeconds", opts.perAttemptTimeoutSeconds);
    this.overallDeadlineSeconds = positiveOrNull("overallDeadlineSeconds", opts.overallDeadlineSeconds);
    this.onRetry = opts.onRetry ?? null;
  }

  /**
   * Never retry. The OSEP-0024 wake-timeout retry is configured on
   * `ConnectionConfig` (`wakeRetryEnabled`) and is not affected.
   */
  static disabled(): RetryPolicy {
    return new RetryPolicy({ maxRetries: 0 });
  }

  retryableStatusesFor(method: string): ReadonlySet<number> {
    return isIdempotentMethod(method)
      ? this.retryableStatusCodesIdempotent
      : this.retryableStatusCodesNonIdempotent;
  }

  /** Whether the retry layer has anything to do for this policy. */
  wrapsTransport(): boolean {
    return (
      this.maxRetries > 0 ||
      this.perAttemptTimeoutSeconds != null ||
      this.overallDeadlineSeconds != null
    );
  }
}

export interface RetryOutcome {
  transportError: boolean;
  preSend: boolean;
  statusCode: number | null;
  cause: RetryCause;
}

export function causeForStatus(status: number): RetryCause {
  switch (status) {
    case 408:
    case 425:
    case 429:
    case 500:
    case 502:
    case 503:
    case 504:
      return `status_${status}` as RetryCause;
    default:
      return "status_other";
  }
}

/** Marks the SDK's own request timeouts so they classify as read timeouts, not caller cancellation. */
export const SDK_TIMEOUT: unique symbol = Symbol("opensandbox.sdkTimeout");

export function sdkTimeoutError(message: string): Error {
  return Object.assign(new Error(message), { [SDK_TIMEOUT]: true });
}

/**
 * Marks a transport error from a redirect hop. The original request already
 * reached a server, so a connect failure on the redirect target is not pre-send.
 */
export const AFTER_REDIRECT: unique symbol = Symbol("opensandbox.afterRedirect");

export function markAfterRedirect(err: unknown): unknown {
  if (err !== null && typeof err === "object") {
    (err as Record<PropertyKey, unknown>)[AFTER_REDIRECT] = true;
  }
  return err;
}

// undici surfaces the socket error as `err.cause.code`. TLS handshake and
// certificate failures also happen before any HTTP byte is sent; httpx
// reports them as ConnectError, so they are pre-send here too.
const PRE_SEND_CODES = new Set([
  "ECONNREFUSED",
  "ENOTFOUND",
  "EAI_AGAIN",
  "EHOSTUNREACH",
  "ENETUNREACH",
  "UND_ERR_CONNECT_TIMEOUT",
  "CERT_HAS_EXPIRED",
  "DEPTH_ZERO_SELF_SIGNED_CERT",
  "SELF_SIGNED_CERT_IN_CHAIN",
  "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
  "UNABLE_TO_VERIFY_LEAF_SIGNATURE",
]);
const isPreSendCode = (code: string): boolean =>
  PRE_SEND_CODES.has(code) || code.startsWith("ERR_SSL_") || code.startsWith("ERR_TLS_");
const EOF_CODES = new Set(["ECONNRESET", "EPIPE", "UND_ERR_SOCKET", "UND_ERR_CLOSED"]);
const READ_TIMEOUT_CODES = new Set(["UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT", "ETIMEDOUT"]);

function errorCode(err: unknown): string | undefined {
  const cause = (err as { cause?: { code?: unknown } } | null)?.cause;
  const code = cause?.code ?? (err as { code?: unknown } | null)?.code;
  return typeof code === "string" ? code : undefined;
}

// Node reports a connection closed during the TLS handshake as ECONNRESET;
// only the message tells it apart from a reset after the request was sent.
function closedDuringTlsHandshake(err: unknown): boolean {
  const message = (err as { cause?: { message?: unknown } } | null)?.cause?.message;
  return typeof message === "string" && message.includes("before secure TLS connection was established");
}

/**
 * Classify a fetch rejection. Returns `null` for errors that are not
 * transport failures (caller aborts, SDK exceptions such as the wake
 * timeout); those are rethrown as they are.
 */
export function classifyFetchError(err: unknown): RetryOutcome | null {
  if ((err as Record<PropertyKey, unknown> | null)?.[SDK_TIMEOUT] === true) {
    return { transportError: true, preSend: false, statusCode: null, cause: "read_timeout" };
  }
  const code = errorCode(err);
  if (code && (isPreSendCode(code) || (code === "ECONNRESET" && closedDuringTlsHandshake(err)))) {
    if ((err as Record<PropertyKey, unknown>)[AFTER_REDIRECT] === true) {
      return { transportError: true, preSend: false, statusCode: null, cause: "opaque_transport" };
    }
    return { transportError: true, preSend: true, statusCode: null, cause: "pre_send" };
  }
  if (code && EOF_CODES.has(code)) {
    return { transportError: true, preSend: false, statusCode: null, cause: "unexpected_eof" };
  }
  if (code && READ_TIMEOUT_CODES.has(code)) {
    return { transportError: true, preSend: false, statusCode: null, cause: "read_timeout" };
  }
  // Browser and custom fetch report network failures as a bare TypeError.
  if (err instanceof TypeError) {
    return { transportError: true, preSend: false, statusCode: null, cause: "opaque_transport" };
  }
  return null;
}

export function shouldRetry(args: {
  method: string;
  outcome: RetryOutcome;
  retriesUsed: number;
  policy: RetryPolicy;
  elapsedMs: number;
  cancelled?: boolean;
  bodyReplayable?: boolean;
}): boolean {
  const { method, outcome, retriesUsed, policy, elapsedMs } = args;
  const bodyReplayable = args.bodyReplayable ?? true;
  if (retriesUsed >= policy.maxRetries) return false;
  if (policy.overallDeadlineSeconds != null && elapsedMs >= policy.overallDeadlineSeconds * 1000) return false;
  if (args.cancelled) return false;

  if (outcome.transportError) {
    if (outcome.preSend) {
      // No byte was written, so even a one-shot body is intact, but only once.
      return bodyReplayable || retriesUsed < 1;
    }
    return isIdempotentMethod(method) && bodyReplayable;
  }
  if (outcome.statusCode == null || !bodyReplayable) return false;
  return policy.retryableStatusesFor(method).has(outcome.statusCode);
}

/** Backoff for retry `retryIndex` (0-based). `previousMs` is used by decorrelated jitter only. */
export function computeBackoffMs(
  retryIndex: number,
  policy: RetryPolicy,
  previousMs: number,
  random: () => number = Math.random,
): number {
  const max = policy.maxBackoffSeconds * 1000;
  const base = policy.initialBackoffSeconds * 1000;
  const m = policy.backoffMultiplier;
  const exp = base > 0 ? Math.min(max, base * m ** retryIndex) : 0;
  let sleep: number;
  if (policy.jitter === "none") {
    sleep = exp;
  } else if (policy.jitter === "full") {
    sleep = exp > 0 ? random() * exp : 0;
  } else if (retryIndex === 0 || previousMs <= 0) {
    sleep = Math.min(base, max);
  } else {
    const upper = Math.min(max, previousMs * m);
    sleep = upper < base ? upper : base + random() * (upper - base);
  }
  return Math.max(0, sleep);
}

function isLockedStream(body: BodyInit | null | undefined): boolean {
  return typeof ReadableStream !== "undefined" && body instanceof ReadableStream && body.locked;
}

function describeRequest(input: RequestInfo | URL, init?: RequestInit): { method: string; url: string } {
  const isRequest = typeof Request !== "undefined" && input instanceof Request;
  const method = (init?.method ?? (isRequest ? input.method : "GET")).toUpperCase();
  const url = typeof input === "string" ? input : isRequest ? input.url : String(input);
  return { method, url };
}

/**
 * Wrap `baseFetch` with OSEP-0017 retry. Streaming request bodies are not
 * replayable: they get one extra attempt on a pre-send failure, unless the
 * transport already locked the stream (Node and WHATWG fetch do), and none
 * otherwise. SSE and upload transports must not be wrapped.
 */
export function createRetryFetch(opts: {
  baseFetch: typeof fetch;
  policy: RetryPolicy;
  debug?: boolean;
  random?: () => number;
}): typeof fetch {
  const { baseFetch, policy } = opts;
  const random = opts.random ?? Math.random;

  return async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    if (!policy.wrapsTransport()) {
      return baseFetch(input, init);
    }
    const { method, url } = describeRequest(input, init);
    const callerSignal: AbortSignal | undefined =
      init?.signal ??
      (typeof Request !== "undefined" && input instanceof Request ? input.signal : undefined) ??
      undefined;
    const deadlineMs = policy.overallDeadlineSeconds == null ? null : policy.overallDeadlineSeconds * 1000;
    const attemptTimeoutMs =
      policy.perAttemptTimeoutSeconds == null ? null : policy.perAttemptTimeoutSeconds * 1000;
    const replay = await captureReplay(input, init);
    const bodyReplayable = replay != null;
    const startedAt = performance.now();

    const deadline = new AbortController();
    const deadlineTimer =
      deadlineMs != null
        ? setTimeout(
            () =>
              deadline.abort(
                sdkTimeoutError(`Request exceeded the retry overall deadline (${policy.overallDeadlineSeconds}s)`),
              ),
            deadlineMs,
          )
        : undefined;
    const waitSignal = callerSignal ? AbortSignal.any([callerSignal, deadline.signal]) : deadline.signal;

    let retriesUsed = 0;
    let previousBackoffMs = 0;
    try {
      while (true) {
        const attempt = new AbortController();
        const attemptTimer =
          attemptTimeoutMs != null
            ? setTimeout(
                () =>
                  attempt.abort(sdkTimeoutError(`Request attempt timed out (${policy.perAttemptTimeoutSeconds}s)`)),
                attemptTimeoutMs,
              )
            : undefined;
        const signal = AbortSignal.any([waitSignal, attempt.signal]);

        let response: Response | undefined;
        let error: unknown;
        try {
          if (retriesUsed === 0) {
            response = await baseFetch(input, { ...init, signal });
          } else if (replay != null) {
            response = await dispatchReplay(baseFetch, input, init, replay, signal);
          } else {
            // Pre-send retry of a one-shot body: the stream was never read.
            response = await baseFetch(input, { ...init, signal });
          }
        } catch (err) {
          error = err;
        } finally {
          clearTimeout(attemptTimer);
        }

        if (callerSignal?.aborted) {
          if (response) return response;
          throw error;
        }
        const outcome: RetryOutcome | null = response
          ? {
              transportError: false,
              preSend: false,
              statusCode: response.status,
              cause: causeForStatus(response.status),
            }
          : classifyFetchError(error);
        if (outcome == null) throw error;

        const elapsedMs = performance.now() - startedAt;
        // Fetch locks a ReadableStream body while it builds the request, before
        // it connects, so a second send would only fail with "disturbed or
        // locked" and hide the first error.
        const retry =
          !deadline.signal.aborted &&
          !(replay == null && isLockedStream(init?.body)) &&
          shouldRetry({ method, outcome, retriesUsed, policy, elapsedMs, bodyReplayable });
        if (!retry) {
          if (response) return response;
          throw error;
        }

        const retryAfterMs = response ? parseRetryAfterMs(response.headers.get("Retry-After")) : null;
        const backoffMs =
          retryAfterMs != null
            ? Math.min(retryAfterMs, RETRY_AFTER_CAP_MS)
            : computeBackoffMs(retriesUsed, policy, previousBackoffMs, random);
        previousBackoffMs = backoffMs;
        if (deadlineMs != null && elapsedMs + backoffMs >= deadlineMs) {
          if (response) return response;
          throw error;
        }

        const requestId = response?.headers.get("x-request-id") ?? null;
        if (response) void response.body?.cancel().catch(() => undefined);
        retriesUsed += 1;
        const event: RetryEvent = {
          attempt: retriesUsed + 1,
          retriesUsed,
          method,
          url,
          cause: outcome.cause,
          statusCode: outcome.statusCode,
          backoffSeconds: backoffMs / 1000,
          requestId,
          error: response ? null : error,
        };
        if (opts.debug) {
          // eslint-disable-next-line no-console
          console.warn(
            `[opensandbox] retrying ${method} ${url} (attempt ${event.attempt}, cause ${event.cause}, backoff ${Math.round(backoffMs)}ms${requestId ? `, request ${requestId}` : ""})`,
          );
        }
        try {
          policy.onRetry?.(event);
        } catch {
          // The hook is observability only.
        }
        await sleepWithAbort(backoffMs, waitSignal);
      }
    } finally {
      clearTimeout(deadlineTimer);
      if (replay != null) releaseReplay(replay);
    }
  };
}
