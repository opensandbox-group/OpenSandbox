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

using System.Net;
using System.Text;
using OpenSandbox.Adapters;
using OpenSandbox.Internal;
using Xunit;

namespace OpenSandbox.Tests;

public class MetricsAdapterTests
{
    [Theory]
    [InlineData(null, null, null, null)]
    [InlineData(0L, 0L, 0L, 0L)]
    [InlineData(4L, 2096L, 8L, 16000L)]
    public async Task GetMetricsPreservesOptionalCounters(long? basePeriods, long? baseTime, long? workloadPeriods, long? workloadTime)
    {
        const string required = """{"cpu_count":2,"cpu_used_pct":12.5,"mem_total_mib":1024,"mem_used_mib":300,"timestamp":100""";
        var optional = basePeriods is null ? "" :
            $""", "cpu_nr_throttled":{basePeriods}, "cpu_throttled_usec":{baseTime}, "workload_cpu_nr_throttled":{workloadPeriods}, "workload_cpu_throttled_usec":{workloadTime}""";
        using var http = new HttpClient(new MetricsHandler(required + optional + "}"));
        var adapter = new MetricsAdapter(new HttpClientWrapper(http, "http://localhost"));

        var metrics = await adapter.GetMetricsAsync();

        Assert.Equal(12.5, metrics.CpuUsedPercentage);
        Assert.Equal(basePeriods, metrics.CpuNrThrottled);
        Assert.Equal(baseTime, metrics.CpuThrottledUsec);
        Assert.Equal(workloadPeriods, metrics.WorkloadCpuNrThrottled);
        Assert.Equal(workloadTime, metrics.WorkloadCpuThrottledUsec);
    }

    [Theory]
    [InlineData("", null, null, null)]
    [InlineData(", \"cpu_some_pressure_avg10\":0, \"io_full_pressure_avg10\":7.25", 0.0, null, 7.25)]
    [InlineData(", \"cpu_some_pressure_avg10\":12.5, \"mem_full_pressure_avg10\":2.25, \"io_full_pressure_avg10\":7.25", 12.5, 2.25, 7.25)]
    public async Task GetMetricsPreservesOptionalPressure(string fields, double? cpu, double? memory, double? io)
    {
        const string required = """{"cpu_count":2,"cpu_used_pct":12.5,"mem_total_mib":1024,"mem_used_mib":300,"timestamp":100""";
        using var http = new HttpClient(new MetricsHandler(required + fields + "}"));
        var adapter = new MetricsAdapter(new HttpClientWrapper(http, "http://localhost"));

        var metrics = await adapter.GetMetricsAsync();

        Assert.Equal(cpu, metrics.CpuSomePressureAvg10);
        Assert.Equal(memory, metrics.MemFullPressureAvg10);
        Assert.Equal(io, metrics.IoFullPressureAvg10);
    }

    private sealed class MetricsHandler(string json) : HttpMessageHandler
    {
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            Assert.Equal(HttpMethod.Get, request.Method);
            Assert.Equal("/metrics", request.RequestUri!.AbsolutePath);
            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(json, Encoding.UTF8, "application/json")
            });
        }
    }
}
