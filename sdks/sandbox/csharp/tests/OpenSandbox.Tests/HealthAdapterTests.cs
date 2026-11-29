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

using System.Diagnostics;
using FluentAssertions;
using OpenSandbox.Adapters;
using OpenSandbox.Internal;
using Xunit;

namespace OpenSandbox.Tests;

public class HealthAdapterTests
{
    [Fact]
    public void PingTimeout_DefaultsToFiveSeconds()
    {
        using var client = new HttpClient(new StalledHandler());

        new HealthAdapter(new HttpClientWrapper(client, "http://execd.test")).PingTimeout
            .Should().Be(TimeSpan.FromSeconds(5));
    }

    [Fact]
    public async Task PingAsync_StopsAStalledPingAtThePingTimeout()
    {
        using var client = new HttpClient(new StalledHandler()) { Timeout = TimeSpan.FromSeconds(30) };
        var adapter = new HealthAdapter(new HttpClientWrapper(client, "http://execd.test"), TimeSpan.FromMilliseconds(100));

        var stopwatch = Stopwatch.StartNew();
        var healthy = await adapter.PingAsync().WaitAsync(TimeSpan.FromSeconds(5));

        healthy.Should().BeFalse();
        stopwatch.Elapsed.Should().BeLessThan(TimeSpan.FromSeconds(2));
    }

    [Fact]
    public async Task PingAsync_KeepsARequestTimeoutShorterThanTheCap()
    {
        using var client = new HttpClient(new StalledHandler()) { Timeout = TimeSpan.FromMilliseconds(100) };
        var adapter = new HealthAdapter(new HttpClientWrapper(client, "http://execd.test"));

        var stopwatch = Stopwatch.StartNew();
        var healthy = await adapter.PingAsync().WaitAsync(TimeSpan.FromSeconds(5));

        healthy.Should().BeFalse();
        stopwatch.Elapsed.Should().BeLessThan(TimeSpan.FromSeconds(2));
    }

    [Fact]
    public async Task PingAsync_StillHonorsTheCallerToken()
    {
        using var client = new HttpClient(new StalledHandler()) { Timeout = TimeSpan.FromSeconds(30) };
        var adapter = new HealthAdapter(new HttpClientWrapper(client, "http://execd.test"));
        using var caller = new CancellationTokenSource(TimeSpan.FromMilliseconds(100));

        var stopwatch = Stopwatch.StartNew();
        var healthy = await adapter.PingAsync(caller.Token).WaitAsync(TimeSpan.FromSeconds(5));

        healthy.Should().BeFalse();
        stopwatch.Elapsed.Should().BeLessThan(TimeSpan.FromSeconds(2));
    }

    // Behaves like a health connection that is accepted but never answered.
    private sealed class StalledHandler : HttpMessageHandler
    {
        protected override async Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
        {
            await Task.Delay(Timeout.Infinite, cancellationToken);
            throw new OperationCanceledException(cancellationToken);
        }
    }
}
