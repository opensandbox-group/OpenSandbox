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

import { decodeProtectedHeader, errors as joseErrors, importJWK, jwtVerify, type JWK } from "jose";

class BoundedLruMap<K, V> {
  private readonly map = new Map<K, V>();

  constructor(private readonly max: number) {}

  get(key: K): V | undefined {
    if (!this.map.has(key)) return undefined;
    const value = this.map.get(key)!;
    this.map.delete(key);
    this.map.set(key, value);
    return value;
  }

  set(key: K, value: V): void {
    if (this.map.has(key)) {
      this.map.delete(key);
    } else if (this.map.size >= this.max) {
      const oldest = this.map.keys().next();
      if (!oldest.done) this.map.delete(oldest.value);
    }
    this.map.set(key, value);
  }

  delete(key: K): void {
    this.map.delete(key);
  }
}

export const CREDENTIAL_HEADER = "OpenSandbox-Egress-Credential";
export const DEFAULT_ISSUER = "opensandbox";
export const DEFAULT_ALLOWED_ALGS: readonly string[] = Object.freeze(["ES512"]);
export const TYP = "JWT";
export const LEEWAY_SECONDS = 30;
export const TTL_MAX_SECONDS = 900;
export const MAX_POOL_NAME_LEN = 253;
export const DEFAULT_MAX_CACHE_AGE_SECONDS = 900;
export const DEFAULT_NEGATIVE_TTL_SECONDS = 300;
export const DEFAULT_CACHE_CAP = 4096;
export const DEFAULT_FETCH_TIMEOUT_SECONDS = 5;
export const DEFAULT_MAX_CONCURRENT_FETCHES = 16;

export const SIDECAR_KID_RE = /^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$/;
export const POOL_KID_RE =
  /^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$/;

const SUPPORTED_ALGS = new Set<string>(["ES512"]);
const ALLOWED_HEADER_PARAMS = new Set<string>(["alg", "kid", "typ"]);
const LOOPBACK_HOSTS = new Set<string>(["localhost", "127.0.0.1", "::1", "[::1]"]);
const MAX_JWKS_RESPONSE_BYTES = 1024 * 1024;

export type VerifyErrorCode =
  | "alg_pinned"
  | "typ_invalid"
  | "kid_missing"
  | "kid_grammar"
  | "header_parameter"
  | "audience"
  | "kid_scope_mismatch"
  | "pool_not_allowed"
  | "unknown_kid"
  | "issuer"
  | "signature"
  | "window"
  | "expired"
  | "iat_future"
  | "jti_missing"
  | "subject_mismatch";

export interface ParsedSidecarKid {
  readonly kind: "sidecar";
  readonly raw: string;
  readonly scope: string;
  readonly sandboxId: string;
  readonly incarnation: string;
}

export interface ParsedPoolKid {
  readonly kind: "pool";
  readonly raw: string;
  readonly pool: string;
  readonly version: string;
}

export type ParsedKid = ParsedSidecarKid | ParsedPoolKid;

export function parseKid(kid: string): ParsedKid | null {
  if (typeof kid !== "string") return null;
  if (kid.startsWith("sbx.")) {
    const sbx = SIDECAR_KID_RE.exec(kid);
    if (sbx) {
      return { kind: "sidecar", raw: kid, scope: sbx[1]!, sandboxId: sbx[2]!, incarnation: sbx[3]! };
    }
    return null;
  }
  if (kid.startsWith("pool.")) {
    const vIdx = kid.lastIndexOf(".v");
    if (vIdx <= 5 || vIdx - 5 > MAX_POOL_NAME_LEN) return null;
    const poolMatch = POOL_KID_RE.exec(kid);
    if (poolMatch && poolMatch[1]!.length <= MAX_POOL_NAME_LEN) {
      return { kind: "pool", raw: kid, pool: poolMatch[1]!, version: `v${poolMatch[2]!}` };
    }
  }
  return null;
}

export function isValidKid(kid: string): boolean {
  return parseKid(kid) !== null;
}

export function canonicalResolverAudience(endpoint: string): string {
  const trimmed = endpoint.trim();
  if (trimmed.includes("?") || trimmed.includes("#")) {
    throw new Error("Resolver endpoint must not carry query or fragment");
  }
  const schemeSep = trimmed.indexOf("://");
  if (schemeSep <= 0) throw new Error(`Unsupported resolver endpoint: ${JSON.stringify(endpoint)}`);
  const scheme = trimmed.slice(0, schemeSep).toLowerCase();
  if (scheme !== "https" && scheme !== "http") {
    throw new Error(`Unsupported resolver endpoint scheme: ${JSON.stringify(scheme)}`);
  }
  const rest = trimmed.slice(schemeSep + 3);
  const slashIdx = rest.indexOf("/");
  const rawAuthority = slashIdx === -1 ? rest : rest.slice(0, slashIdx);
  if (rawAuthority.includes("@")) {
    throw new Error("Resolver endpoint must not carry userinfo");
  }

  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch (cause) {
    throw new Error(`Invalid resolver endpoint: ${JSON.stringify(endpoint)}`, { cause });
  }
  if (parsed.username !== "" || parsed.password !== "") {
    throw new Error("Resolver endpoint must not carry userinfo");
  }
  const parsedHost = parsed.hostname.toLowerCase();
  if (!parsedHost) throw new Error(`Resolver endpoint missing host: ${JSON.stringify(endpoint)}`);
  // Preserve configured bracketed IPv6 literal spelling to match Go egress signing.
  let rawHost = parsedHost;
  if (rawAuthority.startsWith("[")) {
    const closeIdx = rawAuthority.indexOf("]");
    if (closeIdx > 1) {
      rawHost = rawAuthority.slice(0, closeIdx + 1).toLowerCase();
    }
  }
  if (scheme === "http" && !LOOPBACK_HOSTS.has(rawHost)) {
    throw new Error(`Plaintext http:// resolver endpoint must target loopback: ${JSON.stringify(endpoint)}`);
  }
  const hostDisplay = rawHost.includes(":") && !rawHost.startsWith("[") ? `[${rawHost}]` : rawHost;
  let port = parsed.port;
  if ((scheme === "https" && port === "443") || (scheme === "http" && port === "80")) port = "";
  const authority = port ? `${hostDisplay}:${port}` : hostDisplay;
  return `credential-resolver@${scheme}://${authority}${parsed.pathname.replace(/\/+$/, "")}`;
}

/** Verification failure; map every VerifyError to HTTP 401. */
export class VerifyError extends Error {
  readonly code: VerifyErrorCode;
  readonly detail: string;

  constructor(code: VerifyErrorCode, detail = "", options?: { cause?: unknown }) {
    super(detail ? `${code}: ${detail}` : code, options);
    this.name = "VerifyError";
    this.code = code;
    this.detail = detail;
  }
}

/** Transient JWKS fetch failure (5xx, network, malformed body); never negative-cached. */
export class JWKSFetchError extends Error {
  constructor(message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = "JWKSFetchError";
  }
}

export interface VerifierConfig {
  readonly jwksBase: string;
  readonly expectedIssuer?: string;
  readonly expectedAudience: string;
  readonly allowedPools?: Iterable<string> | null;
  readonly allowedAlgs?: Iterable<string>;
}

export interface NormalizedVerifierConfig {
  readonly jwksBase: string;
  readonly expectedIssuer: string;
  readonly expectedAudience: string;
  readonly allowedPools: ReadonlySet<string> | null;
  readonly allowedAlgs: ReadonlySet<string>;
}

export interface PrecheckResult {
  readonly alg: string;
  readonly parsedKid: ParsedKid;
}

export interface VerifyCredentialOptions {
  readonly jwk: Record<string, unknown> | null | undefined;
  readonly documentSubject: string;
  readonly config: VerifierConfig | NormalizedVerifierConfig;
  readonly now: number;
}

const NORMALIZED_CONFIG = Symbol("opensandbox.normalizedVerifierConfig");

interface InternalNormalizedConfig extends NormalizedVerifierConfig {
  readonly [NORMALIZED_CONFIG]: true;
}

function normalizeConfig(config: VerifierConfig | NormalizedVerifierConfig): InternalNormalizedConfig {
  if (NORMALIZED_CONFIG in config) return config as InternalNormalizedConfig;
  const allowedAlgs = new Set<string>(config.allowedAlgs ?? DEFAULT_ALLOWED_ALGS);
  if (allowedAlgs.size === 0 || [...allowedAlgs].some((a) => !SUPPORTED_ALGS.has(a))) {
    throw new Error(`allowedAlgs must be a non-empty subset of ${JSON.stringify([...SUPPORTED_ALGS])}`);
  }
  return {
    [NORMALIZED_CONFIG]: true,
    jwksBase: config.jwksBase,
    expectedIssuer: config.expectedIssuer ?? DEFAULT_ISSUER,
    expectedAudience: config.expectedAudience,
    allowedPools: config.allowedPools != null ? new Set<string>(config.allowedPools) : null,
    allowedAlgs,
  };
}

function assertKidScope(parsedKid: ParsedKid, subject: string, allowedPools: ReadonlySet<string> | null): void {
  if (parsedKid.kind === "sidecar" && parsedKid.sandboxId !== subject) {
    throw new VerifyError("kid_scope_mismatch", `sidecar kid sandboxId ${JSON.stringify(parsedKid.sandboxId)} != subject ${JSON.stringify(subject)}`);
  }
  if (parsedKid.kind === "pool" && allowedPools !== null && !allowedPools.has(parsedKid.pool)) {
    throw new VerifyError("pool_not_allowed", `pool ${JSON.stringify(parsedKid.pool)} is not in allowedPools`);
  }
}

/** Validate unverified JWS header and kid scope locally before any JWKS fetch. */
export function precheckCredentialHeader(
  credential: string,
  documentSubject: string,
  config: VerifierConfig | NormalizedVerifierConfig,
): PrecheckResult {
  const norm = normalizeConfig(config);
  let header: Record<string, unknown>;
  try {
    header = decodeProtectedHeader(credential) as Record<string, unknown>;
  } catch (cause) {
    throw new VerifyError("signature", "credential header is not decodable", { cause });
  }
  const alg = header.alg;
  if (typeof alg !== "string" || !norm.allowedAlgs.has(alg)) {
    throw new VerifyError("alg_pinned", `alg ${JSON.stringify(alg)} is not allowed`);
  }
  if (header.typ !== undefined && header.typ !== null && header.typ !== TYP) {
    throw new VerifyError("typ_invalid", `typ ${JSON.stringify(header.typ)} is not ${TYP}`);
  }
  const kid = header.kid;
  if (typeof kid !== "string" || !kid) throw new VerifyError("kid_missing", "header carries no kid");
  const parsedKid = parseKid(kid);
  if (!parsedKid) throw new VerifyError("kid_grammar", "kid does not match the platform identifier grammar");

  const unknown = Object.keys(header).filter((k) => !ALLOWED_HEADER_PARAMS.has(k)).sort();
  if (unknown.length > 0) throw new VerifyError("header_parameter", `unexpected header parameters: ${JSON.stringify(unknown)}`);
  if (!norm.expectedAudience) throw new VerifyError("audience", "expectedAudience is not configured");

  assertKidScope(parsedKid, documentSubject, norm.allowedPools);
  return { alg, parsedKid };
}

type ImportedVerifyKey = Awaited<ReturnType<typeof importJWK>>;

async function verifyCredentialWithPrecheck(
  credential: string,
  precheck: { alg: string; parsedKid: ParsedKid },
  jwk: Record<string, unknown> | null,
  importedKey: ImportedVerifyKey | undefined,
  documentSubject: string,
  norm: NormalizedVerifierConfig,
  now: number,
): Promise<string> {
  const { alg, parsedKid } = precheck;
  if (!jwk) throw new VerifyError("unknown_kid", `kid ${JSON.stringify(parsedKid.raw)} absent from JWKS`);
  if ("d" in jwk || jwk.kty !== "EC" || jwk.crv !== "P-521" || jwk.use !== "sig" || jwk.alg !== alg || jwk.kid !== parsedKid.raw) {
    throw new VerifyError("unknown_kid", "JWK does not match public EC/P-521/sig and header alg/kid");
  }

  let key: ImportedVerifyKey;
  if (importedKey !== undefined) {
    key = importedKey;
  } else {
    try {
      key = await importJWK(jwk as unknown as JWK, alg);
    } catch (cause) {
      throw new VerifyError("unknown_kid", "JWK is not a valid EC P-521 public key", { cause });
    }
  }

  let claims: Record<string, unknown>;
  try {
    // Delegate RFC 7518 132-byte P1363 ES512 verification (rejects ASN.1 DER),
    // algorithm pinning, issuer, and audience checks to jose.jwtVerify.
    // jose treats exp boundary exclusively (exp <= now - clockTolerance), so add
    // 1s here and enforce OSEP-0025's inclusive now <= exp + 30s check below.
    const verified = await jwtVerify(credential, key, {
      algorithms: [...norm.allowedAlgs],
      issuer: norm.expectedIssuer,
      audience: norm.expectedAudience,
      currentDate: new Date(now * 1000),
      clockTolerance: LEEWAY_SECONDS + 1,
    });
    claims = verified.payload as Record<string, unknown>;
  } catch (cause) {
    if (cause instanceof joseErrors.JWTExpired) {
      throw new VerifyError("expired", cause.message, { cause });
    }
    if (cause instanceof joseErrors.JWTClaimValidationFailed) {
      if (cause.claim === "iss") throw new VerifyError("issuer", cause.message, { cause });
      if (cause.claim === "aud") throw new VerifyError("audience", cause.message, { cause });
      if (cause.claim === "iat" || cause.claim === "exp") throw new VerifyError("window", cause.message, { cause });
    }
    throw new VerifyError("signature", cause instanceof Error ? cause.message : String(cause), { cause });
  }

  // OSEP-0025 requires aud to be a single JSON string (not an array).
  if (typeof claims.aud !== "string" || claims.aud !== norm.expectedAudience) {
    throw new VerifyError("audience", "aud must match expectedAudience exactly");
  }
  const { iat, exp, jti, sub } = claims;
  if (typeof iat !== "number" || !Number.isInteger(iat) || typeof exp !== "number" || !Number.isInteger(exp)) {
    throw new VerifyError("window", "iat/exp must be integer seconds");
  }
  if (exp - iat <= 0 || exp - iat > TTL_MAX_SECONDS) {
    throw new VerifyError("window", `exp-iat must be in (0, ${TTL_MAX_SECONDS}]`);
  }
  if (now > exp + LEEWAY_SECONDS) throw new VerifyError("expired", "credential expired");
  if (iat > now + LEEWAY_SECONDS) throw new VerifyError("iat_future", "iat is too far in the future");
  if (typeof jti !== "string" || !jti) throw new VerifyError("jti_missing", "jti claim must be a non-empty string");
  if (typeof sub !== "string" || !sub || sub !== documentSubject) {
    throw new VerifyError("subject_mismatch", "JWT sub does not equal the resolve document subject");
  }
  assertKidScope(parsedKid, sub, norm.allowedPools);
  return sub;
}

/** Verify one OpenSandbox-Egress-Credential ES512 JWT via `jose`. */
export async function verifyCredential(credential: string, options: VerifyCredentialOptions): Promise<string> {
  const norm = normalizeConfig(options.config);
  const precheck = precheckCredentialHeader(credential, options.documentSubject, norm);
  return await verifyCredentialWithPrecheck(
    credential,
    precheck,
    options.jwk ?? null,
    undefined,
    options.documentSubject,
    norm,
    options.now,
  );
}

export interface JWKSTransportResponse {
  readonly status: number;
  readonly body: Uint8Array;
}

export type JWKSTransport = (
  url: string,
  options: { readonly timeoutMs: number },
) => Promise<JWKSTransportResponse>;

export type CACertInput = string | Uint8Array | readonly (string | Uint8Array)[];

export interface JWKSClientOptions {
  readonly config: VerifierConfig;
  readonly transport?: JWKSTransport;
  readonly caCert?: CACertInput;
  readonly caCertFile?: string;
  readonly now?: () => number;
  readonly maxCacheAgeSeconds?: number;
  readonly negativeTtlSeconds?: number;
  readonly fetchTimeoutSeconds?: number;
  readonly cacheCap?: number;
  readonly maxConcurrentFetches?: number;
}

interface SlotWaiter {
  readonly grant: () => void;
  readonly cancel: () => void;
}

/** Bounded-caching RFC 7517 JWKS client backed by `jose`. */
export class JWKSClient {
  private readonly config: NormalizedVerifierConfig;
  private readonly transport: JWKSTransport;
  private readonly nowFn: () => number;
  private readonly fetchTimeoutMs: number;
  private readonly maxConcurrent: number;
  private readonly maxCacheAgeSeconds: number;
  private readonly negativeTtlSeconds: number;
  private readonly keys: BoundedLruMap<string, { jwk: Record<string, unknown>; importedKey: ImportedVerifyKey; fetchedAt: number }>;
  private readonly misses: BoundedLruMap<string, number>;
  private readonly inflight = new Map<string, Promise<{ jwk: Record<string, unknown>; importedKey: ImportedVerifyKey } | null>>();
  private readonly waiters: SlotWaiter[] = [];
  private activeFetches = 0;
  private totalFetches = 0;
  private dispatcher: { close(): Promise<void> } | undefined;
  private dispatcherPromise: Promise<{ close(): Promise<void> } | undefined> | null = null;
  private closedGeneration = 0;

  constructor(options: JWKSClientOptions) {
    if (!options.config.jwksBase.startsWith("https://")) {
      throw new Error("jwksBase must be an https:// URL; TLS verification is never disabled");
    }
    if (typeof (options.caCert as unknown) === "boolean") {
      throw new Error("TLS verification cannot be disabled");
    }
    const maxConcurrent = options.maxConcurrentFetches ?? DEFAULT_MAX_CONCURRENT_FETCHES;
    const cacheCap = options.cacheCap ?? DEFAULT_CACHE_CAP;
    const fetchTimeoutSec = options.fetchTimeoutSeconds ?? DEFAULT_FETCH_TIMEOUT_SECONDS;
    if (!Number.isInteger(maxConcurrent) || maxConcurrent < 1) throw new Error("maxConcurrentFetches must be >= 1");
    if (!Number.isInteger(cacheCap) || cacheCap < 1) throw new Error("cacheCap must be >= 1");
    if (!Number.isFinite(fetchTimeoutSec) || fetchTimeoutSec <= 0) throw new Error("fetchTimeoutSeconds must be > 0");

    this.config = normalizeConfig(options.config);
    this.nowFn = options.now ?? (() => Date.now() / 1000);
    this.fetchTimeoutMs = Math.max(1, Math.round(fetchTimeoutSec * 1000));
    this.maxConcurrent = maxConcurrent;

    this.maxCacheAgeSeconds = options.maxCacheAgeSeconds ?? DEFAULT_MAX_CACHE_AGE_SECONDS;
    this.negativeTtlSeconds = options.negativeTtlSeconds ?? DEFAULT_NEGATIVE_TTL_SECONDS;
    if (!Number.isFinite(this.maxCacheAgeSeconds) || this.maxCacheAgeSeconds < 0) {
      throw new Error("maxCacheAgeSeconds must be >= 0");
    }
    if (!Number.isFinite(this.negativeTtlSeconds) || this.negativeTtlSeconds < 0) {
      throw new Error("negativeTtlSeconds must be >= 0");
    }
    this.keys = new BoundedLruMap(cacheCap);
    this.misses = new BoundedLruMap(cacheCap);

    this.transport = options.transport ?? ((url, opts) => this.defaultFetch(url, opts, options.caCert, options.caCertFile));
  }

  get fetchCount(): number {
    return this.totalFetches;
  }

  async close(): Promise<void> {
    this.closedGeneration += 1;
    const queued = this.waiters.splice(0);
    for (const waiter of queued) {
      waiter.cancel();
    }
    const pending = this.dispatcherPromise;
    const active = this.dispatcher;
    this.dispatcher = undefined;
    this.dispatcherPromise = null;
    if (active) {
      await active.close();
    } else if (pending) {
      const pendingAgent = await pending.catch(() => undefined);
      if (pendingAgent) await pendingAgent.close();
    }
  }

  async verify(credential: string, options: { readonly documentSubject: string; readonly now?: number }): Promise<string> {
    const precheck = precheckCredentialHeader(credential, options.documentSubject, this.config);
    let resolved: { jwk: Record<string, unknown>; importedKey: ImportedVerifyKey } | null;
    try {
      resolved = await this.keyForKid(precheck.parsedKid.raw);
    } catch (cause) {
      if (cause instanceof VerifyError) throw cause;
      throw new VerifyError("unknown_kid", cause instanceof Error ? cause.message : String(cause), { cause });
    }
    return await verifyCredentialWithPrecheck(
      credential,
      precheck,
      resolved?.jwk ?? null,
      resolved?.jwk.alg === precheck.alg ? resolved.importedKey : undefined,
      options.documentSubject,
      this.config,
      options.now ?? Math.floor(this.nowFn()),
    );
  }

  private async defaultFetch(
    url: string,
    opts: { readonly timeoutMs: number },
    caCert?: CACertInput,
    caCertFile?: string,
  ): Promise<JWKSTransportResponse> {
    const dispatcher = await this.ensureDispatcher(caCert, caCertFile);
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), opts.timeoutMs);
    try {
      const init: RequestInit & { dispatcher?: unknown } = { method: "GET", redirect: "manual", signal: controller.signal };
      if (dispatcher) init.dispatcher = dispatcher;
      const res = await fetch(url, init);
      const body = await readBoundedBody(res, MAX_JWKS_RESPONSE_BYTES, controller);
      return { status: res.status, body };
    } finally {
      clearTimeout(timer);
    }
  }

  private async ensureDispatcher(caCert?: CACertInput, caCertFile?: string): Promise<{ close(): Promise<void> } | undefined> {
    if (caCert === undefined && caCertFile === undefined) return undefined;
    const gen = this.closedGeneration;
    this.dispatcherPromise ??= (async () => {
      try {
        const ca: (string | Uint8Array)[] = [];
        if (caCert !== undefined) {
          if (Array.isArray(caCert)) ca.push(...(caCert as readonly (string | Uint8Array)[]));
          else ca.push(caCert as string | Uint8Array);
        }
        if (caCertFile !== undefined) {
          const fsModule = "node:fs/promises";
          const fs = (await import(/* @vite-ignore */ fsModule)) as { readFile(p: string, enc: "utf8"): Promise<string> };
          ca.push(await fs.readFile(caCertFile, "utf8"));
        }
        const undiciModule = "undici";
        const undici = await import(/* @vite-ignore */ undiciModule);
        const agent = new undici.Agent({ connect: { ca, rejectUnauthorized: true } });
        if (gen !== this.closedGeneration) {
          await agent.close().catch(() => undefined);
          return undefined;
        }
        this.dispatcher = agent;
        return agent;
      } catch (err) {
        this.dispatcherPromise = null;
        throw err;
      }
    })();
    return await this.dispatcherPromise;
  }

  private async keyForKid(kid: string): Promise<{ jwk: Record<string, unknown>; importedKey: ImportedVerifyKey } | null> {
    if (!isValidKid(kid)) throw new VerifyError("kid_grammar", "kid does not match the platform identifier grammar");
    const now = this.nowFn();
    const cached = this.keys.get(kid);
    if (cached) {
      if (now - cached.fetchedAt <= this.maxCacheAgeSeconds) return { jwk: cached.jwk, importedKey: cached.importedKey };
      this.keys.delete(kid);
    }
    const missedAt = this.misses.get(kid);
    if (missedAt !== undefined) {
      if (now - missedAt <= this.negativeTtlSeconds) return null;
      this.misses.delete(kid);
    }

    const existing = this.inflight.get(kid);
    if (existing) return await existing;

    const flight = this.fetchKey(kid).finally(() => {
      if (this.inflight.get(kid) === flight) this.inflight.delete(kid);
    });
    this.inflight.set(kid, flight);
    return await flight;
  }

  private async acquireSlot(): Promise<boolean> {
    if (this.activeFetches < this.maxConcurrent) {
      this.activeFetches += 1;
      return true;
    }
    const generation = this.closedGeneration;
    return await new Promise<boolean>((resolve) => {
      let settled = false;
      const waiter: SlotWaiter = {
        grant: () => {
          if (settled) {
            this.releaseSlot();
            return;
          }
          settled = true;
          clearTimeout(timer);
          if (generation !== this.closedGeneration) {
            this.releaseSlot();
            resolve(false);
            return;
          }
          resolve(true);
        },
        cancel: () => {
          if (settled) return;
          settled = true;
          clearTimeout(timer);
          resolve(false);
        },
      };
      const timer = setTimeout(() => {
        if (settled) return;
        settled = true;
        const idx = this.waiters.indexOf(waiter);
        if (idx !== -1) this.waiters.splice(idx, 1);
        resolve(false);
      }, this.fetchTimeoutMs);
      this.waiters.push(waiter);
    });
  }

  private releaseSlot(): void {
    const next = this.waiters.shift();
    if (next) next.grant();
    else this.activeFetches -= 1;
  }

  private async fetchKey(kid: string): Promise<{ jwk: Record<string, unknown>; importedKey: ImportedVerifyKey } | null> {
    const generation = this.closedGeneration;
    if (!(await this.acquireSlot())) {
      throw new JWKSFetchError(
        generation !== this.closedGeneration
          ? "JWKS client closed while waiting for fetch slot"
          : "JWKS fetch concurrency budget exhausted",
      );
    }
    if (generation !== this.closedGeneration) {
      this.releaseSlot();
      throw new JWKSFetchError("JWKS client closed while waiting for fetch slot");
    }
    let response: JWKSTransportResponse;
    try {
      const base = this.config.jwksBase.replace(/\/+$/, "");
      response = await this.transport(`${base}/jwks/${kid}`, { timeoutMs: this.fetchTimeoutMs });
    } catch (cause) {
      this.totalFetches += 1;
      if (cause instanceof JWKSFetchError) throw cause;
      throw new JWKSFetchError(`JWKS fetch failed: ${cause instanceof Error ? cause.message : String(cause)}`, { cause });
    } finally {
      this.releaseSlot();
    }

    const now = this.nowFn();
    this.totalFetches += 1;
    if (response.status === 200) {
      const parsed = await this.parseJwks(response.body, kid);
      this.keys.set(kid, { jwk: parsed.jwk, importedKey: parsed.importedKey, fetchedAt: now });
      this.misses.delete(kid);
      return parsed;
    }
    if (response.status === 404) {
      this.misses.set(kid, now);
      this.keys.delete(kid);
      return null;
    }
    throw new JWKSFetchError(`JWKS fetch returned HTTP ${response.status}`);
  }

  private async parseJwks(body: Uint8Array, kid: string): Promise<{ jwk: Record<string, unknown>; importedKey: ImportedVerifyKey }> {
    let payload: unknown;
    try {
      payload = JSON.parse(new TextDecoder().decode(body));
    } catch (cause) {
      throw new JWKSFetchError("JWKS response is not JSON", { cause });
    }
    const keys = typeof payload === "object" && payload !== null ? (payload as { keys?: unknown }).keys : undefined;
    if (!Array.isArray(keys)) throw new JWKSFetchError("JWKS response must be an RFC 7517 object with a 'keys' list");
    const matches = keys.filter(
      (e): e is Record<string, unknown> => typeof e === "object" && e !== null && !Array.isArray(e) && (e as Record<string, unknown>).kid === kid,
    );
    if (matches.length !== 1) throw new JWKSFetchError(`JWKS response must contain exactly one key matching kid ${JSON.stringify(kid)}`);
    const entry = matches[0]!;
    if ("d" in entry || entry.kty !== "EC" || entry.crv !== "P-521") {
      throw new JWKSFetchError("JWKS entry is not a public EC P-521 JWK");
    }
    let importedKey: ImportedVerifyKey;
    try {
      importedKey = await importJWK(entry as unknown as JWK, typeof entry.alg === "string" ? entry.alg : "ES512");
    } catch (cause) {
      throw new JWKSFetchError("JWKS entry is not a valid EC P-521 JWK", { cause });
    }
    return { jwk: entry, importedKey };
  }
}

async function readBoundedBody(
  res: Response,
  maxBytes: number,
  controller: AbortController,
): Promise<Uint8Array> {
  if (!res.body) {
    const body = new Uint8Array(await res.arrayBuffer());
    if (body.byteLength > maxBytes) {
      throw new JWKSFetchError("JWKS response exceeded maximum allowed size");
    }
    return body;
  }
  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value) {
        total += value.byteLength;
        if (total > maxBytes) {
          controller.abort();
          await reader.cancel().catch(() => undefined);
          throw new JWKSFetchError("JWKS response exceeded maximum allowed size");
        }
        chunks.push(value);
      }
    }
  } finally {
    reader.releaseLock();
  }
  const combined = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    combined.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return combined;
}

export interface CredentialVaultCallerAuthOptions {
  readonly jwksBase: string;
  readonly expectedAud?: string;
  readonly expectedAudience?: string;
  readonly expectedIssuer?: string;
  readonly allowedPools?: Iterable<string> | null;
  readonly allowedAlgs?: Iterable<string>;
  readonly caCert?: CACertInput;
  readonly caCertFile?: string;
  readonly transport?: JWKSTransport;
  readonly now?: () => number;
  readonly maxCacheAgeSeconds?: number;
  readonly negativeTtlSeconds?: number;
  readonly fetchTimeoutSeconds?: number;
  readonly cacheCap?: number;
  readonly maxConcurrentFetches?: number;
}

/** Primary resolver entry point for verifying OpenSandbox-Egress-Credential ES512 JWTs (OSEP-0025). */
export class CredentialVaultCallerAuth {
  private readonly normalizedConfig: NormalizedVerifierConfig;
  private readonly client: JWKSClient;

  constructor(options: CredentialVaultCallerAuthOptions) {
    if (options.expectedAud !== undefined && options.expectedAudience !== undefined && options.expectedAud !== options.expectedAudience) {
      throw new Error("Pass either expectedAud or expectedAudience, not two different values");
    }
    const resolvedAud = options.expectedAud ?? options.expectedAudience ?? "";
    if (!resolvedAud) throw new Error("expectedAud (or expectedAudience) is required");

    const rawConfig: VerifierConfig = {
      jwksBase: options.jwksBase,
      expectedIssuer: options.expectedIssuer ?? DEFAULT_ISSUER,
      expectedAudience: resolvedAud,
      allowedPools: options.allowedPools ?? null,
      allowedAlgs: options.allowedAlgs ?? DEFAULT_ALLOWED_ALGS,
    };
    this.normalizedConfig = normalizeConfig(rawConfig);
    this.client = new JWKSClient({
      config: rawConfig,
      transport: options.transport,
      caCert: options.caCert,
      caCertFile: options.caCertFile,
      now: options.now,
      maxCacheAgeSeconds: options.maxCacheAgeSeconds,
      negativeTtlSeconds: options.negativeTtlSeconds,
      fetchTimeoutSeconds: options.fetchTimeoutSeconds,
      cacheCap: options.cacheCap,
      maxConcurrentFetches: options.maxConcurrentFetches,
    });
  }

  get config(): NormalizedVerifierConfig {
    return this.normalizedConfig;
  }

  get jwksFetchCount(): number {
    return this.client.fetchCount;
  }

  async close(): Promise<void> {
    await this.client.close();
  }

  async verifyCaller(credential: string, options: { readonly documentSubject: string; readonly now?: number }): Promise<string> {
    return await this.client.verify(credential, options);
  }
}
