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

    [Theory]
    [InlineData(System.Net.HttpStatusCode.Unauthorized, 401)]
    [InlineData(System.Net.HttpStatusCode.Forbidden, 403)]
    public async Task PingAsync_RethrowsReadinessAuthErrors(System.Net.HttpStatusCode statusCode, int expectedStatus)
    {
        using var client = new HttpClient(new StatusHandler(
            statusCode,
            """{"code":"UNAUTHORIZED","message":"invalid execd token"}""",
            "req-ping-auth"));
        var adapter = new HealthAdapter(new HttpClientWrapper(client, "http://execd.test"));

        var ex = await Assert.ThrowsAsync<OpenSandbox.Core.SandboxApiException>(() => adapter.PingAsync());

        ex.StatusCode.Should().Be(expectedStatus);
        ex.RequestId.Should().Be("req-ping-auth");
        ex.Error.Code.Should().Be("UNAUTHORIZED");
    }

    [Theory]
    [InlineData(System.Net.HttpStatusCode.NotFound)]
    [InlineData(System.Net.HttpStatusCode.InternalServerError)]
    [InlineData(System.Net.HttpStatusCode.ServiceUnavailable)]
    public async Task PingAsync_ReturnsFalseOnNonAuthHttpErrors(System.Net.HttpStatusCode statusCode)
    {
        using var client = new HttpClient(new StatusHandler(statusCode, """{"message":"starting"}"""));
        var adapter = new HealthAdapter(new HttpClientWrapper(client, "http://execd.test"));

        var healthy = await adapter.PingAsync();

        healthy.Should().BeFalse();
    }

    // Behaves like a health connection that is accepted but never answered.
    private sealed class StalledHandler : HttpMessageHandler
    {
        protected override async Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
        {
            await Task.Delay(Timeout.Infinite, cancellationToken);
            throw new UnreachableException();
        }
    }

    private sealed class StatusHandler : HttpMessageHandler
    {
        private readonly System.Net.HttpStatusCode _statusCode;
        private readonly string _body;
        private readonly string? _requestId;

        public StatusHandler(System.Net.HttpStatusCode statusCode, string body, string? requestId = null)
        {
            _statusCode = statusCode;
            _body = body;
            _requestId = requestId;
        }

        protected override Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
        {
            var response = new HttpResponseMessage(_statusCode)
            {
                Content = new StringContent(_body, System.Text.Encoding.UTF8, "application/json")
            };
            if (_requestId != null)
            {
                response.Headers.Add(OpenSandbox.Core.Constants.RequestIdHeader, _requestId);
            }
            return Task.FromResult(response);
        }
    }
}
