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

import type { SandboxMetrics } from "../models/execd.js";

export interface WatchMetricsOptions {
  signal?: AbortSignal;
}

export interface ExecdMetrics {
  getMetrics(): Promise<SandboxMetrics>;
  watchMetrics?(opts?: WatchMetricsOptions): AsyncIterable<SandboxMetrics>;
}

export interface ExecdStreamingMetrics extends ExecdMetrics {
  watchMetrics(opts?: WatchMetricsOptions): AsyncIterable<SandboxMetrics>;
}
