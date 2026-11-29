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
 * Caps each ping so a health connection that is accepted but never answered
 * cannot use up the whole readiness budget. The request timeout still applies,
 * so the shorter of the two ends a stalled ping.
 */
const HEALTH_PING_TIMEOUT_MS = 5_000;

export class HealthAdapter implements ExecdHealth {
  constructor(
    private readonly client: ExecdClient,
    private readonly pingTimeoutMs = HEALTH_PING_TIMEOUT_MS,
  ) {}

  async ping(signal?: AbortSignal): Promise<boolean> {
    const deadline = new AbortController();
    const timer = setTimeout(
      () => deadline.abort(new Error(`Execd ping timed out after ${this.pingTimeoutMs}ms`)),
      this.pingTimeoutMs,
    );
    try {
      const { error, response } = await this.client.GET("/ping", {
        parseAs: "text",
        signal: signal ? AbortSignal.any([signal, deadline.signal]) : deadline.signal,
      });
      throwOnOpenApiFetchError({ error, response }, "Execd ping failed");
      return true;
    } finally {
      clearTimeout(timer);
    }
  }
}
