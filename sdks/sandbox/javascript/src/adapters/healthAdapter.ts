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

import type { components } from "../api/execd.js";
import type { LifecycleHookStatus, LifecycleStatus } from "../models/execd.js";
import type { ExecdClient } from "../openapi/execdClient.js";
import { throwOnOpenApiFetchError } from "./openapiError.js";
import { parseOptionalDate } from "./parseOptionalDate.js";
import type { ExecdHealth } from "../services/execdHealth.js";

function normalizeHook(hook: components["schemas"]["LifecycleHookStatus"]): LifecycleHookStatus {
  const result: LifecycleHookStatus = { consecutiveFailures: hook.consecutiveFailures };
  if (hook.lastExitCode != null) result.lastExitCode = hook.lastExitCode;
  if (hook.lastRunAt != null) result.lastRunAt = parseOptionalDate(hook.lastRunAt, "lastRunAt");
  return result;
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

  async getLifecycleStatus(): Promise<LifecycleStatus> {
    const { data, error, response } = await this.client.GET("/v1/lifecycle/status");
    throwOnOpenApiFetchError({ error, response }, "Get lifecycle status failed");
    if (!data?.startup?.state) {
      throw new Error("Get lifecycle status failed: missing startup state");
    }
    const status: LifecycleStatus = { startup: { state: data.startup.state } };
    if (data.preStart) status.preStart = normalizeHook(data.preStart);
    if (data.periodic) {
      status.periodic = data.periodic.map((hook) => ({
        name: hook.name,
        ...normalizeHook(hook),
        ...(hook.nextRunAt != null && { nextRunAt: parseOptionalDate(hook.nextRunAt, "nextRunAt") }),
      }));
    }
    return status;
  }
}
