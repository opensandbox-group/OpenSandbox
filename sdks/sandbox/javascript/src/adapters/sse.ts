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

function tryParseJson(line: string): unknown | undefined {
  try {
    return JSON.parse(line);
  } catch {
    return undefined;
  }
}

function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim().length > 0 ? value : undefined;
}

function toErrorRecord(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : undefined;
}

function requireJsonObject(text: string, parsed: unknown): object {
  if (parsed !== null && typeof parsed === "object" && !Array.isArray(parsed)) return parsed;
  // Parse again for the SyntaxError, which says what is wrong with the text.
  JSON.parse(text);
  throw new SyntaxError(`Stream event is not a JSON object: ${text}`);
}

/**
 * Whether a `data:` value opens a JSON object and leaves its brackets open,
 * so its event continues on later `data:` lines. Brackets inside strings are
 * ignored, and returning to depth 0 stops early so malformed closed objects
 * such as `{"type":]}` or `{"a":1} {` are not buffered across later events.
 */
function opensUnclosedObject(data: string): boolean {
  const start = data.search(/\S/);
  if (start < 0 || data[start] !== "{") {
    return false;
  }
  let depth = 0;
  let inString = false;
  let escaped = false;
  for (let i = start; i < data.length; i += 1) {
    const ch = data[i];
    if (escaped) {
      escaped = false;
    } else if (inString) {
      if (ch === "\\") escaped = true;
      else if (ch === '"') inString = false;
    } else if (ch === '"') {
      inString = true;
    } else if (ch === "{" || ch === "[") {
      depth += 1;
    } else if (ch === "}" || ch === "]") {
      depth -= 1;
      if (depth <= 0) {
        return false;
      }
    }
  }
  return depth > 0;
}

/**
 * Parses an SSE-like stream that may be either:
 * - SSE frames with one or more `data:` lines per JSON object
 * - newline-delimited JSON (one JSON object per line)
 *
 * Events that are not JSON objects are skipped, or with `strict` throw a
 * `SyntaxError`.
 */
export async function* parseJsonEventStream<T>(
  res: Response,
  opts?: { fallbackErrorMessage?: string; strict?: boolean },
): AsyncIterable<T> {
  if (!res.ok) {
    let text = "";
    let readError: unknown;
    try {
      text = await res.text();
    } catch (err) {
      readError = err;
    }
    const parsed = tryParseJson(text);
    const err = toErrorRecord(parsed);
    const nested = toErrorRecord(err?.error);
    const requestId = res.headers.get("x-request-id") ?? undefined;
    const fallback = opts?.fallbackErrorMessage ?? `Stream request failed (status=${res.status})`;
    const message =
      nonEmptyString(err?.message) ??
      nonEmptyString(nested?.message) ??
      nonEmptyString(err?.error) ??
      (text.trim().length > 0 ? text : undefined) ??
      fallback;
    const rawCode = err?.code ?? nested?.code;
    const code =
      rawCode != null && String(rawCode).trim().length > 0
        ? String(rawCode)
        : SandboxError.UNEXPECTED_RESPONSE;
    throw new SandboxApiException({
      message,
      statusCode: res.status,
      requestId,
      cause: readError,
      error: new SandboxError(code, message),
      rawBody: parsed ?? text,
    });
  }

  if (!res.body) {
    return;
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder("utf-8");
  const dataLines: string[] = [];
  let buf = "";
  let scanOffset = 0;
  let afterCR = false;

  try {
    while (true) {
      const { value, done } = await reader.read();
      // A clean EOF also ends the last line and frame for unterminated responses.
      buf += done ? decoder.decode() + "\n\n" : decoder.decode(value, { stream: true });

      while (scanOffset < buf.length) {
        let idx = -1;
        for (let i = scanOffset; i < buf.length; i += 1) {
          const code = buf.charCodeAt(i);
          if (code === 10 || code === 13) {
            idx = i;
            break;
          }
        }
        if (idx < 0) {
          scanOffset = buf.length;
          break;
        }
        // Process CR immediately. Its optional LF can arrive in a later chunk
        // and must not turn into a blank line ending a multiline event.
        const skipLF = afterCR && idx === 0 && buf.charCodeAt(idx) === 10;
        afterCR = buf.charCodeAt(idx) === 13;
        const rawLine = buf.slice(0, idx);
        buf = buf.slice(idx + 1);
        scanOffset = 0;
        if (skipLF) continue;

        const trimmed = rawLine.trim();
        let text: string;
        let parsed: unknown;
        if (idx === 0) {
          if (!dataLines.length) continue;
          text = dataLines.join("\n");
          parsed = tryParseJson(text);
          dataLines.length = 0;
        } else if (trimmed.startsWith("data:")) {
          const colonIdx = rawLine.indexOf("data:");
          const afterColon = rawLine.slice(colonIdx + 5);
          const data = afterColon.startsWith(" ") ? afterColon.slice(1) : afterColon;
          if (dataLines.length) {
            dataLines.push(data);
            continue;
          }
          // Legacy streams send complete objects without blank separators.
          // Buffer only while an object's brackets stay open so a malformed
          // closed object such as {"type":]} does not swallow later events.
          parsed = tryParseJson(data);
          if (parsed === undefined && opensUnclosedObject(data)) {
            dataLines.push(data);
            continue;
          }
          text = data;
        } else if (trimmed.startsWith("{")) {
          // execd writes bare JSON objects. Deliver each one immediately.
          dataLines.length = 0;
          text = trimmed;
          parsed = tryParseJson(text);
        } else {
          continue;
        }
        if (opts?.strict) yield requireJsonObject(text, parsed) as T;
        else if (parsed) yield parsed as T;
      }
      if (done) break;
    }
  } finally {
    // Consumers (e.g. background commands) can stop iterating once
    // execution_complete arrives, without draining the rest of the
    // stream. Cancel the reader on any exit path — normal completion,
    // early break, or thrown error — so the fetch body is released
    // instead of staying locked and holding the transport connection
    // open (#1528, #1532).
    await reader.cancel().catch(() => undefined);
    reader.releaseLock();
  }
}
