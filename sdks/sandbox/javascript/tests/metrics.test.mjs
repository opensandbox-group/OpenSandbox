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

import assert from "node:assert/strict";
import { test } from "node:test";
import { MetricsAdapter, createExecdClient } from "../dist/internal.js";

const wire = {
  cpu_count: 4,
  cpu_used_pct: 12.5,
  mem_total_mib: 1024,
  mem_used_mib: 300,
  timestamp: 1700000000000,
};

const expected = {
  cpuCount: 4,
  cpuUsedPercentage: 12.5,
  memoryTotalMiB: 1024,
  memoryUsedMiB: 300,
  timestamp: 1700000000000,
};

for (const [name, counters, pressure] of [
  ["old responses", undefined],
  ["measured zero and partial pressure", [0, 0, 0, 0], [0, undefined, 7.25]],
  ["both quota levels and recovered pressure", [4, 2096, 8, 16000], [12.5, 2.25, 9.75]],
]) {
  test(`getMetrics preserves ${name}`, async () => {
    const payload = { ...wire };
    const want = { ...expected };
    if (counters !== undefined) {
      payload.cpu_nr_throttled = counters[0];
      want.cpuNrThrottled = counters[0];
      payload.cpu_throttled_usec = counters[1];
      want.cpuThrottledUsec = counters[1];
      payload.workload_cpu_nr_throttled = counters[2];
      want.workloadCpuNrThrottled = counters[2];
      payload.workload_cpu_throttled_usec = counters[3];
      want.workloadCpuThrottledUsec = counters[3];
    }
    if (pressure !== undefined) {
      payload.cpu_some_pressure_avg10 = pressure[0];
      want.cpuSomePressureAvg10 = pressure[0];
      if (pressure[1] !== undefined) {
        payload.mem_full_pressure_avg10 = pressure[1];
        want.memFullPressureAvg10 = pressure[1];
      }
      payload.io_full_pressure_avg10 = pressure[2];
      want.ioFullPressureAvg10 = pressure[2];
    }
    const client = createExecdClient({
      baseUrl: "http://execd.test",
      fetch: async (request) => {
        assert.equal(request.method, "GET");
        assert.equal(new URL(request.url).pathname, "/metrics");
        return Response.json(payload);
      },
    });

    assert.deepEqual(await new MetricsAdapter(client).getMetrics(), want);
  });
}
