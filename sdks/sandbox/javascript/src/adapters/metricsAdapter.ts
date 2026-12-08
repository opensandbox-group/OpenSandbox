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

import { SandboxApiException, SandboxError } from "../core/exceptions.js";
import type { ExecdClient } from "../openapi/execdClient.js";
import { throwOnOpenApiFetchError } from "./openapiError.js";
import type { paths as ExecdPaths } from "../api/execd.js";
import type { SandboxMetrics } from "../models/execd.js";
import type {
  ExecdStreamingMetrics,
  WatchMetricsOptions,
} from "../services/execdMetrics.js";

type ApiMetricsOk =
  ExecdPaths["/metrics"]["get"]["responses"][200]["content"]["application/json"];

function joinUrl(baseUrl: string, pathname: string): string {
  const base = baseUrl.endsWith("/") ? baseUrl.slice(0, -1) : baseUrl;
  const path = pathname.startsWith("/") ? pathname : `/${pathname}`;
  return `${base}${path}`;
}

function tryParseJson(line: string): unknown | undefined {
  try {
    return JSON.parse(line);
  } catch {
    return undefined;
  }
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

function normalizeMetrics(m: ApiMetricsOk): SandboxMetrics {
  const cpuCount = m.cpu_count ?? 0;
  const cpuUsedPercentage = m.cpu_used_pct ?? 0;
  const memoryTotalMiB = m.mem_total_mib ?? 0;
  const memoryUsedMiB = m.mem_used_mib ?? 0;
  const timestamp = m.timestamp ?? 0;
  const metrics: SandboxMetrics = {
    cpuCount: Number(cpuCount),
    cpuUsedPercentage: Number(cpuUsedPercentage),
    memoryTotalMiB: Number(memoryTotalMiB),
    memoryUsedMiB: Number(memoryUsedMiB),
    timestamp: Number(timestamp),
  };
  if (m.cpu_nr_throttled != null) {
    metrics.cpuNrThrottled = Number(m.cpu_nr_throttled);
  }
  if (m.cpu_throttled_usec != null) {
    metrics.cpuThrottledUsec = Number(m.cpu_throttled_usec);
  }
  if (m.workload_cpu_nr_throttled != null) {
    metrics.workloadCpuNrThrottled = Number(m.workload_cpu_nr_throttled);
  }
  if (m.workload_cpu_throttled_usec != null) {
    metrics.workloadCpuThrottledUsec = Number(m.workload_cpu_throttled_usec);
  }
  return metrics;
}

function tryNormalizeStreamMetrics(raw: unknown): SandboxMetrics | undefined {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    return undefined;
  }
  const obj = raw as Record<string, unknown>;
  if (obj.error) {
    return undefined;
  }
  if (
    !isFiniteNumber(obj.cpu_count) ||
    !isFiniteNumber(obj.cpu_used_pct) ||
    !isFiniteNumber(obj.mem_total_mib) ||
    !isFiniteNumber(obj.mem_used_mib) ||
    !isFiniteNumber(obj.timestamp)
  ) {
    return undefined;
  }
  return normalizeMetrics(obj as unknown as ApiMetricsOk);
}

function abortReasonError(signal: AbortSignal): unknown {
  return signal.reason ?? new DOMException("The operation was aborted.", "AbortError");
}

async function throwMetricsStreamHttpError(res: Response): Promise<never> {
  const text = await res.text().catch(() => "");
  const parsed = tryParseJson(text);
  const err =
    parsed && typeof parsed === "object" && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : undefined;
  const requestId = res.headers.get("x-request-id") ?? undefined;
  const errMessage = typeof err?.message === "string" ? err.message : undefined;
  const message = errMessage ?? `Watch execd metrics failed (status=${res.status})`;
  const code = err?.code ? String(err.code) : SandboxError.UNEXPECTED_RESPONSE;
  throw new SandboxApiException({
    message,
    statusCode: res.status,
    requestId,
    error: new SandboxError(code, errMessage ?? message),
    rawBody: parsed ?? text,
  });
}

export interface MetricsAdapterOptions {
  /**
   * Must match the baseUrl used by the ExecdClient when streaming metrics.
   */
  baseUrl?: string;
  fetch?: typeof fetch;
  headers?: Record<string, string>;
}

export class MetricsAdapter implements ExecdStreamingMetrics {
  private readonly fetch: typeof fetch;

  constructor(
    private readonly client: ExecdClient,
    private readonly opts: MetricsAdapterOptions = {},
  ) {
    this.fetch = opts.fetch ?? fetch;
  }

  async getMetrics(): Promise<SandboxMetrics> {
    const { data, error, response } = await this.client.GET("/metrics");
    throwOnOpenApiFetchError({ error, response }, "Get execd metrics failed");
    const ok = data as ApiMetricsOk | undefined;
    if (!ok || typeof ok !== "object") {
      throw new Error("Get execd metrics failed: unexpected response shape");
    }
    return normalizeMetrics(ok);
  }

  async *watchMetrics(opts?: WatchMetricsOptions): AsyncIterable<SandboxMetrics> {
    const signal = opts?.signal;
    if (signal?.aborted) {
      throw abortReasonError(signal);
    }
    if (!this.opts.baseUrl) {
      throw new Error("Watch execd metrics failed: baseUrl is required for streaming");
    }

    const url = joinUrl(this.opts.baseUrl, "/metrics/watch");
    const res = await this.fetch(url, {
      method: "GET",
      headers: {
        accept: "text/event-stream",
        "cache-control": "no-cache",
        ...(this.opts.headers ?? {}),
      },
      signal,
    });

    if (!res.ok) {
      await throwMetricsStreamHttpError(res);
    }
    if (!res.body) {
      return;
    }

    const reader = res.body.getReader();
    const onAbort = () => {
      void reader.cancel(signal?.reason).catch(() => undefined);
    };
    signal?.addEventListener("abort", onAbort, { once: true });

    const decoder = new TextDecoder("utf-8");
    let buf = "";
    let pendingCr = false;
    let firstLine = true;
    let dataLines: string[] = [];

    const consumeLine = (rawLine: string): SandboxMetrics | undefined => {
      const normalized = (firstLine ? rawLine.replace(/^\uFEFF/, "") : rawLine).replace(
        /[\r\n]+$/,
        "",
      );
      firstLine = false;
      if (!normalized) {
        if (!dataLines.length) return undefined;
        const joined = dataLines.join("\n").trim();
        dataLines = [];
        const parsed = joined ? tryParseJson(joined) : undefined;
        return tryNormalizeStreamMetrics(parsed);
      }

      if (normalized.startsWith(":")) {
        return undefined;
      }

      const trimmed = normalized.trim();
      if (dataLines.length === 0 && trimmed.startsWith("{")) {
        return tryNormalizeStreamMetrics(tryParseJson(trimmed));
      }

      const colon = normalized.indexOf(":");
      const field = colon >= 0 ? normalized.slice(0, colon) : normalized;
      let value = colon >= 0 ? normalized.slice(colon + 1) : "";
      if (value.startsWith(" ")) {
        value = value.slice(1);
      }
      if (field === "data") {
        dataLines.push(value);
      }
      return undefined;
    };

    try {
      while (true) {
        if (signal?.aborted) {
          throw abortReasonError(signal);
        }
        const { value, done } = await reader.read();
        if (signal?.aborted) {
          throw abortReasonError(signal);
        }
        if (done) break;

        let decoded = decoder.decode(value, { stream: true });
        if (pendingCr && decoded.length > 0) {
          pendingCr = false;
          if (decoded.startsWith("\n")) {
            decoded = decoded.slice(1);
          }
        }
        buf += decoded;

        let idx: number;
        while ((idx = buf.search(/[\r\n]/)) >= 0) {
          const rawLine = buf.slice(0, idx);
          if (buf[idx] === "\r") {
            if (idx + 1 < buf.length) {
              buf = buf.slice(buf[idx + 1] === "\n" ? idx + 2 : idx + 1);
            } else {
              buf = "";
              pendingCr = true;
            }
          } else {
            buf = buf.slice(idx + 1);
          }
          const metric = consumeLine(rawLine);
          if (metric) {
            yield metric;
          }
        }
      }

      let flushed = decoder.decode();
      if (pendingCr && flushed.length > 0) {
        pendingCr = false;
        if (flushed.startsWith("\n")) {
          flushed = flushed.slice(1);
        }
      }
      buf += flushed;

      if (buf.trim()) {
        const trailingLineMetric = consumeLine(buf);
        if (trailingLineMetric) {
          yield trailingLineMetric;
        }
      }
      if (dataLines.length > 0) {
        const trailingBlockMetric = consumeLine("");
        if (trailingBlockMetric) {
          yield trailingBlockMetric;
        }
      }
    } finally {
      signal?.removeEventListener("abort", onAbort);
      await reader.cancel().catch(() => undefined);
      reader.releaseLock();
    }
  }
}
