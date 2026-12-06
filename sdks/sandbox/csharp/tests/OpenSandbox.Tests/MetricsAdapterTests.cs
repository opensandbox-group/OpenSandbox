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
