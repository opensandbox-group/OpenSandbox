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

import {DEFAULT_REQUEST_TIMEOUT_SECONDS, DEFAULT_USER_AGENT} from "../core/constants.js";
import {ensureClientIpReady, withClientIp} from "./clientIp.js";
import {
  CROSS_ORIGIN_CREDENTIAL_HEADERS,
  PROTECTED_HEADER_NAMES,
  PROTECTED_HEADER_PREFIXES,
} from "./redirectFetch.js";
import {createRetryFetch, RetryPolicy, sdkTimeoutError} from "./retryPolicy.js";
import {createWakeRetryFetch, type WakeRetryOptions} from "./wakeRetry.js";

export type ConnectionProtocol = "http" | "https";

/**
 * Internal request-init marker set by the redirect-safe transport on
 * cross-origin redirect hops. When present, `createTimedFetch` skips injecting
 * the SDK host's client-IP header so that address is never delivered to a
 * redirect target.
 */
export const SUPPRESS_CLIENT_IP: unique symbol = Symbol(
  "opensandbox.suppressClientIp"
);

/**
 * Options for {@link ConnectionConfig}.
 *
 * Most users only need `domain`, `protocol`, and `apiKey`.
 */
export interface ConnectionConfigOptions {
  /**
   * API server domain (host[:port]) without scheme.
   * Examples:
   * - "localhost:8080"
   * - "api.opensandbox.io"
   *
   * You may also pass a full URL (e.g. "http://localhost:8080" or "https://api.example.com").
   * If the URL includes a path, it will be preserved and `/v1` will be appended automatically.
   */
  domain?: string;
  protocol?: ConnectionProtocol;
  apiKey?: string;
  headers?: Record<string, string>;

  /**
   * Request timeout applied to all SDK HTTP calls (best-effort; wraps fetch).
   * Defaults to 30 seconds.
   *
   * The timeout bounds the wait for a response, so it stops covering a request
   * as soon as the response headers arrive (streaming responses are not cut
   * off). Requests that send a caller-provided body (file uploads) use a
   * separate fetch without an overall timeout, because producing the body can
   * legitimately take longer than this value; see
   * {@link ConnectionConfig.uploadFetch}.
   */
  requestTimeoutSeconds?: number;
  /**
   * Enable basic debug logging for HTTP requests (best-effort).
   */
  debug?: boolean;
  /**
   * Use sandbox server as proxy for process execd requests.
   * Useful when the client SDK cannot access the created sandbox directly.
   *
   * @deprecated The server-proxied data path is in maintenance mode (security
   * and bug fixes only). Route data-plane traffic through the ingress gateway
   * instead.
   */
  useServerProxy?: boolean;
  /**
   * TTL in milliseconds for cached endpoint entries. Default: 600000 (10 minutes).
   */
  endpointCacheTtlMs?: number;
  /**
   * Maximum number of cached endpoint entries. Default: 1024.
   */
  endpointCacheSize?: number;
  /**
   * Disable endpoint caching entirely.
   */
  endpointCacheDisabled?: boolean;
  /**
   * Disable SDK telemetry (sandbox.create latency reports).
   * Also honored via `OPENSANDBOX_DISABLE_METRICS=1`.
   */
  disableMetrics?: boolean;
  /**
   * Enable OpenTelemetry tracing for client-side pool warmup.
   * Off by default.
   */
  enableTracing?: boolean;
  /**
   * Auto-retry gateway wake-timeout responses (OSEP-0024): a 503 carrying the
   * `OpenSandbox-Wake: expired` marker proves the request was never
   * forwarded, so the original request is resent for any method after
   * waiting per `Retry-After` — provided the body is replayable. On by
   * default; bare 503 responses are never affected.
   */
  wakeRetryEnabled?: boolean;
  /**
   * Maximum wake-timeout responses consumed before the wake retry gives up
   * and throws {@link SandboxWakeTimeoutException}. Default: 5.
   */
  wakeMaxAttempts?: number;
  /**
   * Wall-clock cap in seconds spanning all wake cycles of one logical
   * request (waits, retries, and request time). Set to `null` to remove the
   * time bound (the attempt count still applies). Default: 60.
   */
  wakeOverallDeadlineSeconds?: number | null;
  /**
   * General request retry (OSEP-0017). Idempotent requests retry on
   * transport failures and on 429/502/503; `POST`/`PATCH` retry only when
   * the request provably never left this process. SSE streams and uploads
   * are never retried. Pass `RetryPolicy.disabled()` to fail fast.
   */
  retryPolicy?: RetryPolicy;
}

function isNodeRuntime(): boolean {
  const p = (globalThis as any)?.process;
  return !!p?.versions?.node;
}

const REDACTED_LOG_HEADERS = new Set([
  ...PROTECTED_HEADER_NAMES,
  ...CROSS_ORIGIN_CREDENTIAL_HEADERS,
  "set-cookie",
]);

function isSensitiveLogHeader(lowerName: string): boolean {
  if (lowerName === "open-sandbox-client-ip") return false;
  if (REDACTED_LOG_HEADERS.has(lowerName)) return true;
  return PROTECTED_HEADER_PREFIXES.some((prefix) => lowerName.startsWith(prefix));
}

function redactHeaders(
  headers: Record<string, string>
): Record<string, string> {
  const out: Record<string, string> = { ...headers };
  for (const k of Object.keys(out)) {
    if (isSensitiveLogHeader(k.toLowerCase())) out[k] = "***";
  }
  return out;
}

function readEnv(name: string): string | undefined {
  const env = (globalThis as any)?.process?.env;
  const v = env?.[name];
  return typeof v === "string" && v.length ? v : undefined;
}

function stripTrailingSlashes(s: string): string {
  let end = s.length;
  while (end > 0 && s.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return end === s.length ? s : s.slice(0, end);
}

function stripV1Suffix(s: string): string {
  const trimmed = stripTrailingSlashes(s);
  return trimmed.endsWith("/v1") ? trimmed.slice(0, -3) : trimmed;
}

const DEFAULT_KEEPALIVE_TIMEOUT_MS = 30_000;

function normalizeDomainBase(input: string): {
  protocol?: ConnectionProtocol;
  domainBase: string;
} {
  // Accept a full URL (case-insensitive scheme) and preserve its path prefix (if any).
  if (/^https?:\/\//i.test(input)) {
    const u = new URL(input);
    const proto = u.protocol === "https:" ? "https" : "http";
    // Keep origin + pathname, drop query/hash.
    const base = `${u.origin}${u.pathname}`;
    return { protocol: proto, domainBase: stripV1Suffix(base) };
  }

  // No scheme: treat as "host[:port]" or "host[:port]/prefix" and normalize trailing "/v1" or "/".
  return { domainBase: stripV1Suffix(input) };
}

interface UndiciModule {
  Agent?: new (...args: any[]) => unknown;
}

let undiciPromise: Promise<UndiciModule | undefined> | null = null;

/**
 * Load undici once and share the outcome across transports, including a failed
 * load. The CommonJS build loads it through `require`, and Node re-evaluates a
 * module that threw on every later `require`; retrying for each new transport
 * would keep recompiling (and retaining) the failing module.
 */
function loadUndici(): Promise<UndiciModule | undefined> {
  const undiciModule = "undici";
  undiciPromise ??= import(/* @vite-ignore */ undiciModule).catch(() => undefined);
  return undiciPromise;
}

function createNodeFetch(opts: {
  /**
   * Response-header deadline (ms) for the upload dispatcher; 0 disables it.
   * Undici keeps this timer alive while the request body makes progress and
   * enforces it once the body has been sent (and if the transfer stalls), so
   * it never caps a healthy body send but still bounds the wait for response
   * headers. Pass undici's documented disable value 0; null/undefined would
   * silently fall back to its 300s default instead of disabling the deadline.
   */
  uploadHeadersTimeoutMs: number;
}): {
  fetch: typeof fetch;
  uploadFetch: typeof fetch;
  close: () => Promise<void>;
} {
  if (!isNodeRuntime()) {
    return {
      fetch,
      uploadFetch: fetch,
      close: async () => {
        // Browser fetch has no pooled dispatcher to close.
      },
    };
  }

  const baseFetch = fetch;
  let dispatcher: unknown | undefined;
  let uploadDispatcher: unknown | undefined;
  let dispatcherPromise: Promise<void> | null = null;

  const ensureDispatchers = (): Promise<void> => {
    dispatcherPromise ??= (async () => {
      try {
        const Agent = (await loadUndici())?.Agent;
        if (!Agent) {
          return;
        }
        dispatcher = new Agent({
          keepAliveTimeout: DEFAULT_KEEPALIVE_TIMEOUT_MS,
          keepAliveMaxTimeout: DEFAULT_KEEPALIVE_TIMEOUT_MS,
        });
        uploadDispatcher = new Agent({
          keepAliveTimeout: DEFAULT_KEEPALIVE_TIMEOUT_MS,
          keepAliveMaxTimeout: DEFAULT_KEEPALIVE_TIMEOUT_MS,
          // 0 disables the deadline (requestTimeoutSeconds <= 0); null would
          // silently fall back to undici's 300s default.
          headersTimeout: opts.uploadHeadersTimeoutMs,
        });
      } catch {
        // Undici is unavailable; fall back to the global fetch below.
      }
    })();
    return dispatcherPromise;
  };

  const fetchWithDispatcher = (
    getDispatcher: () => unknown | undefined
  ): typeof fetch => {
    return async (input: RequestInfo | URL, init?: RequestInit) => {
      await ensureDispatchers();

      const target = getDispatcher();
      if (target) {
        const mergedInit = { ...(init ?? {}), dispatcher: target } as RequestInit & {
          dispatcher?: unknown;
        };
        return baseFetch(input, mergedInit as RequestInit);
      }

      return baseFetch(input, init);
    };
  };

  const nodeFetch = fetchWithDispatcher(() => dispatcher);
  const nodeUploadFetch = fetchWithDispatcher(() => uploadDispatcher);

  return {
    fetch: nodeFetch,
    uploadFetch: nodeUploadFetch,
    close: async () => {
      if (dispatcherPromise) {
        await dispatcherPromise.catch(() => undefined);
      }
      for (const target of [dispatcher, uploadDispatcher]) {
        if (
          target &&
          typeof target === "object" &&
          typeof (target as any).close === "function"
        ) {
          try {
            await (target as any).close();
          } catch {
            // swallow close errors
          }
        }
      }
    },
  };
}

function createTimedFetch(opts: {
  baseFetch: typeof fetch;
  timeoutSeconds: number;
  debug: boolean;
  defaultHeaders?: Record<string, string>;
  label: string;
}): typeof fetch {
  const baseFetch = opts.baseFetch;
  const timeoutSeconds = opts.timeoutSeconds;
  const debug = opts.debug;
  const defaultHeaders = opts.defaultHeaders ?? {};
  const label = opts.label;

  return async (input: RequestInfo | URL, init?: RequestInit) => {
    const isRequestObj = typeof Request !== "undefined" && input instanceof Request;
    const method = init?.method ?? (isRequestObj ? input.method : "GET");
    const url =
      typeof input === "string"
        ? input
        : isRequestObj
          ? input.url
          : (input as any)?.toString?.() ?? String(input);

    const ac = new AbortController();
    const requestSignal =
      init?.signal ??
      (typeof Request !== "undefined" && input instanceof Request
        ? input.signal
        : undefined);
    const timeoutMs = Math.floor(timeoutSeconds * 1000);
    const t =
      Number.isFinite(timeoutMs) && timeoutMs > 0
        ? setTimeout(
            () =>
              ac.abort(
                sdkTimeoutError(
                  `[${label}] Request timed out (timeoutSeconds=${timeoutSeconds})`
                )
              ),
            timeoutMs
          )
        : undefined;

    try {
      // Caller cancellation covers the response body too; only the SDK's
      // response-header deadline is cleared when fetch resolves.
      const signal = requestSignal
        ? AbortSignal.any([requestSignal, ac.signal])
        : ac.signal;

      // Cross-origin redirects suppress the client IP to avoid exposing an intranet address.
      const suppressClientIp =
        (init as Record<PropertyKey, unknown> | undefined)?.[SUPPRESS_CLIENT_IP] === true;

      let reqInput: RequestInfo | URL = input;
      let effectiveInit: RequestInit | undefined = init;
      if (!suppressClientIp) {
        await ensureClientIpReady();
        const withIp = withClientIp(input, init);
        reqInput = withIp.input;
        effectiveInit = withIp.init;
      }
      const mergedInit: RequestInit = {
        ...(effectiveInit ?? {}),
        signal,
      };

      if (debug) {
        const outgoing = new Headers(
          effectiveInit?.headers ??
            (typeof Request !== "undefined" && reqInput instanceof Request
              ? reqInput.headers
              : undefined)
        );
        const mergedHeaders: Record<string, string> = { ...defaultHeaders };
        outgoing.forEach((value, key) => {
          mergedHeaders[key] = value;
        });
        // eslint-disable-next-line no-console
        console.log(
          `[opensandbox:${label}] ->`,
          method,
          url,
          redactHeaders(mergedHeaders)
        );
      }

      const res = await baseFetch(reqInput, mergedInit);
      if (debug) {
        // eslint-disable-next-line no-console
        console.log(`[opensandbox:${label}] <-`, method, url, res.status);
      }
      return res;
    } finally {
      if (t) clearTimeout(t);
    }
  };
}

export class ConnectionConfig {
  readonly protocol: ConnectionProtocol;
  readonly domain: string;
  readonly apiKey?: string;
  readonly headers: Record<string, string>;
  private _fetch: typeof fetch | null;
  private _transportFetch: typeof fetch | null;
  private _sseFetch: typeof fetch | null;
  private _uploadFetch: typeof fetch | null;
  readonly requestTimeoutSeconds: number;
  readonly debug: boolean;
  readonly userAgent: string = DEFAULT_USER_AGENT;
  /**
   * Use sandbox server as proxy for endpoint requests (default false).
   *
   * @deprecated The server-proxied data path is in maintenance mode (security
   * and bug fixes only). Route data-plane traffic through the ingress gateway
   * instead.
   */
  readonly useServerProxy: boolean;
  readonly endpointCacheTtlMs: number;
  readonly endpointCacheSize: number;
  readonly endpointCacheDisabled: boolean;
  readonly disableMetrics: boolean;
  readonly enableTracing: boolean;
  readonly wakeRetry: WakeRetryOptions;
  readonly retryPolicy: RetryPolicy;
  private _closeTransport: () => Promise<void>;
  private _closePromise: Promise<void> | null = null;
  private _transportInitialized = false;
  /** Whether this instance allocated the transport it wraps. */
  private _ownsTransport = false;
  /** Whether the caller explicitly supplied an `open-sandbox-api-key` header in `opts.headers`. */
  readonly _hasExplicitApiKeyHeader: boolean;
  /** Whether the caller explicitly supplied `opts.protocol`. */
  readonly _hasExplicitProtocol: boolean;

  /**
   * Create a connection configuration.
   *
   * Environment variables (optional):
   * - `OPEN_SANDBOX_DOMAIN` (default: `localhost:8080`)
   * - `OPEN_SANDBOX_API_KEY`
   * - `OPENSANDBOX_DISABLE_METRICS=1` to opt out of create-latency telemetry
   */
  constructor(opts: ConnectionConfigOptions = {}) {
    const envDomain = readEnv("OPEN_SANDBOX_DOMAIN");
    const envApiKey = readEnv("OPEN_SANDBOX_API_KEY");

    const rawDomain = opts.domain ?? envDomain ?? "localhost:8080";
    const normalized = normalizeDomainBase(rawDomain);

    this._hasExplicitProtocol = opts.protocol !== undefined;
    // Explicit `opts.protocol` overrides data-plane protocol; otherwise infer from `domain` scheme.
    this.protocol = opts.protocol ?? normalized.protocol ?? "http";
    this.domain = normalized.domainBase;
    this.apiKey = opts.apiKey ?? envApiKey;
    this.requestTimeoutSeconds =
      typeof opts.requestTimeoutSeconds === "number"
        ? opts.requestTimeoutSeconds
        : DEFAULT_REQUEST_TIMEOUT_SECONDS;
    this.debug = !!opts.debug;
    this.useServerProxy = !!opts.useServerProxy;
    this.endpointCacheTtlMs = opts.endpointCacheTtlMs ?? 600_000;
    this.endpointCacheSize = opts.endpointCacheSize ?? 1024;
    this.endpointCacheDisabled = !!opts.endpointCacheDisabled;
    this.disableMetrics = !!opts.disableMetrics;
    this.enableTracing = !!opts.enableTracing;

    const wakeEnabled = opts.wakeRetryEnabled ?? true;
    const wakeMaxAttempts = opts.wakeMaxAttempts ?? 5;
    if (!Number.isInteger(wakeMaxAttempts) || wakeMaxAttempts < 1) {
      throw new Error(`wakeMaxAttempts must be an integer >= 1, got ${String(opts.wakeMaxAttempts)}`);
    }
    const wakeDeadline = opts.wakeOverallDeadlineSeconds === undefined
      ? 60
      : opts.wakeOverallDeadlineSeconds;
    if (wakeDeadline !== null && (!Number.isFinite(wakeDeadline) || wakeDeadline <= 0)) {
      throw new Error(
        `wakeOverallDeadlineSeconds must be a positive number or null, got ${String(opts.wakeOverallDeadlineSeconds)}`
      );
    }
    this.retryPolicy = opts.retryPolicy ?? new RetryPolicy();
    this.wakeRetry = {
      enabled: wakeEnabled,
      maxAttempts: wakeMaxAttempts,
      overallDeadlineSeconds: wakeDeadline,
    };

    const headers: Record<string, string> = { ...(opts.headers ?? {}) };
    this._hasExplicitApiKeyHeader = Object.keys(headers).some(
      (name) => name.toLowerCase() === "open-sandbox-api-key"
    );
    // Attach API key via header unless the user already provided one.
    if (this.apiKey && !this._hasExplicitApiKeyHeader) {
      headers["OPEN-SANDBOX-API-KEY"] = this.apiKey;
    }
    // Best-effort user-agent (Node only).
    if (
      isNodeRuntime() &&
      this.userAgent &&
      !Object.keys(headers).some((name) => name.toLowerCase() === "user-agent")
    ) {
      headers["user-agent"] = this.userAgent;
    }
    this.headers = headers;
    this._fetch = null;
    this._transportFetch = null;
    this._sseFetch = null;
    this._uploadFetch = null;
    this._closeTransport = async () => {
      // No transport allocated yet; nothing to close.
    };
    this._transportInitialized = false;
  }

  get fetch(): typeof fetch {
    return this._fetch ?? fetch;
  }

  /**
   * @internal `fetch` without the general retry layer, for callers that put a
   * redirect guard under the retry with {@link withRetry}.
   */
  get transportFetch(): typeof fetch {
    return this._transportFetch ?? this.fetch;
  }

  /**
   * @internal Wraps `f` in this config's {@link RetryPolicy}, as `fetch` is.
   * Without an initialized transport `fetch` has no retry, so neither does this.
   */
  withRetry(f: typeof fetch): typeof fetch {
    if (!this._transportInitialized) return f;
    return createRetryFetch({ baseFetch: f, policy: this.retryPolicy, debug: this.debug });
  }

  get sseFetch(): typeof fetch {
    return this._sseFetch ?? fetch;
  }

  /**
   * Streams uploads without a total request deadline. On Node.js, response
   * headers are bounded by `requestTimeoutSeconds`; 0 disables that deadline.
   */
  get uploadFetch(): typeof fetch {
    return this._uploadFetch ?? fetch;
  }

  getBaseUrl(): string {
    // If `domain` already contains a scheme, treat it as a full base URL prefix.
    if (/^https?:\/\//i.test(this.domain)) {
      return `${stripV1Suffix(this.domain)}/v1`;
    }
    return `${this.protocol}://${stripV1Suffix(this.domain)}/v1`;
  }
  private initializeTransport(): void {
    if (this._transportInitialized) return;

    const requestTimeoutMs = Math.floor(this.requestTimeoutSeconds * 1000);
    const { fetch: baseFetch, uploadFetch: baseUploadFetch, close } = createNodeFetch({
      // Bound the wait for response headers after the body has been sent; 0
      // (or an invalid value) disables the deadline. Never pass null here:
      // undici treats null as "unset" and falls back to its 300s default.
      uploadHeadersTimeoutMs:
        Number.isFinite(requestTimeoutMs) && requestTimeoutMs > 0
          ? requestTimeoutMs
          : 0,
    });
    const timedFetch = createTimedFetch({
      baseFetch,
      timeoutSeconds: this.requestTimeoutSeconds,
      debug: this.debug,
      defaultHeaders: this.headers,
      label: "http",
    });
    const timedSseFetch = createTimedFetch({
      baseFetch,
      timeoutSeconds: this.requestTimeoutSeconds,
      debug: this.debug,
      defaultHeaders: this.headers,
      label: "sse",
    });
    // Wake retries reset each attempt's header timeout, not the overall wake budget.
    // Upload streams are not replayable and remain unwrapped.
    const wrapWake = (f: typeof fetch): typeof fetch =>
      this.wakeRetry.enabled ? createWakeRetryFetch({ baseFetch: f, wakeRetry: this.wakeRetry }) : f;
    // General retry sits outside the wake retry, so a marked wake 503 is
    // handled by the wake layer and never counted against maxRetries.
    this._transportFetch = wrapWake(timedFetch);
    this._fetch = createRetryFetch({
      baseFetch: this._transportFetch,
      policy: this.retryPolicy,
      debug: this.debug,
    });
    this._sseFetch = wrapWake(timedSseFetch);
    this._uploadFetch = createTimedFetch({
      baseFetch: baseUploadFetch,
      timeoutSeconds: 0,
      debug: this.debug,
      defaultHeaders: this.headers,
      label: "upload",
    });
    this._closeTransport = close;
    this._transportInitialized = true;
    this._ownsTransport = true;
  }

  /**
   * Ensure this configuration has transport helpers (fetch/SSE/upload) allocated.
   *
   * On Node.js this creates dedicated `undici` dispatchers (the upload one
   * enforces the post-send response-header deadline); on browsers it simply
   * reuses the global fetch. Returns either `this` or a cloned config with the
   * transport initialized.
   *
   * Ownership: an uninitialized input yields a clone the SDK may close; an
   * already-initialized input is returned as-is and stays caller-owned.
   */
  withTransportIfMissing(): ConnectionConfig {
    if (this._transportInitialized) {
      return this;
    }
    const clone = this.cloneWithOptions();
    clone.initializeTransport();
    return clone;
  }

  /** Return a clone that always allocates a fresh transport it owns. */
  withFreshTransport(): ConnectionConfig {
    const fresh = this.cloneWithOptions();
    fresh.initializeTransport();
    return fresh;
  }

  withCreateMetricsDisabled(): ConnectionConfig {
    return this.cloneWithOptions({ disableMetrics: true });
  }

  private cloneWithOptions(
    overrides: Partial<ConnectionConfigOptions> = {},
  ): ConnectionConfig {
    return cloneConnectionConfig(this, overrides);
  }

  /**
   * True when this instance allocated (and may close) its transport.
   */
  get ownsTransport(): boolean {
    return this._ownsTransport;
  }

  /**
   * Close the Node.js agent owned by this configuration (no-op for
   * caller-owned configs).
   */
  async closeTransport(): Promise<void> {
    if (!this._ownsTransport) return;
    this._closePromise ??= this._closeTransport();
    await this._closePromise;
  }
}

export function cloneConnectionConfig(
  config: ConnectionConfig,
  overrides: Partial<ConnectionConfigOptions> = {},
): ConnectionConfig {
  const clonedHeaders = { ...config.headers };
  if (overrides.headers === undefined && !config._hasExplicitApiKeyHeader) {
    for (const key of Object.keys(clonedHeaders)) {
      if (key.toLowerCase() === "open-sandbox-api-key") {
        delete clonedHeaders[key];
      }
    }
  }
  return new ConnectionConfig({
    domain: config.domain,
    ...(config._hasExplicitProtocol ? { protocol: config.protocol } : {}),
    apiKey: config.apiKey,
    headers: clonedHeaders,
    requestTimeoutSeconds: config.requestTimeoutSeconds,
    debug: config.debug,
    useServerProxy: config.useServerProxy,
    endpointCacheTtlMs: config.endpointCacheTtlMs,
    endpointCacheSize: config.endpointCacheSize,
    endpointCacheDisabled: config.endpointCacheDisabled,
    disableMetrics: config.disableMetrics,
    enableTracing: config.enableTracing,
    wakeRetryEnabled: config.wakeRetry.enabled,
    wakeMaxAttempts: config.wakeRetry.maxAttempts,
    wakeOverallDeadlineSeconds: config.wakeRetry.overallDeadlineSeconds,
    retryPolicy: config.retryPolicy,
    ...overrides,
  });
}
