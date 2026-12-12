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

import type { ExecdClient } from "../openapi/execdClient.js";
import { throwOnOpenApiFetchError } from "./openapiError.js";
import type { ExecdHealth } from "../services/execdHealth.js";

/**
 * Cap on each execd health ping during readiness, in seconds (#2945): a ping
 * whose connection is accepted but never answered fails after this cap and the
 * readiness loop retries while budget remains, instead of one stalled probe
 * holding the whole `readyTimeoutSeconds` budget. Mirrors the Python SDK's
 * `HEALTH_PING_TIMEOUT` (d8640951f).
 *
 * The cap is applied per HTTP attempt by the transport the factory builds for
 * the health client (`ConnectionConfig.fetchWithPerAttemptTimeoutCap`), inside
 * the wake-retry wrapper — so a ping is never bounded across its wake retries,
 * which keep their own retry policy and deadline.
 */
export const HEALTH_PING_TIMEOUT_SECONDS = 5;

/**
 * The per-attempt timeout for health pings: the shorter of the configured
 * request timeout and the cap. A non-positive or non-finite request timeout
 * means "no timeout" (`0` is the documented disabled value), so the cap
 * applies on its own.
 */
export function healthPingPerAttemptSeconds(requestTimeoutSeconds: number): number {
  return Number.isFinite(requestTimeoutSeconds) && requestTimeoutSeconds > 0
    ? Math.min(requestTimeoutSeconds, HEALTH_PING_TIMEOUT_SECONDS)
    : HEALTH_PING_TIMEOUT_SECONDS;
}

export class HealthAdapter implements ExecdHealth {
  constructor(private readonly client: ExecdClient) {}

  async ping(signal?: AbortSignal): Promise<boolean> {
    const { error, response } = await this.client.GET("/ping", {
      parseAs: "text",
      signal,
    });
    throwOnOpenApiFetchError({ error, response }, "Execd ping failed");
    return true;
  }
}
