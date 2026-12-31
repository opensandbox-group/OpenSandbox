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
using System.Net.Sockets;
using System.Text;
using Microsoft.Extensions.Logging.Abstractions;
using OpenSandbox.Adapters;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using Xunit;

namespace OpenSandbox.Tests;

public class RedirectCredentialTests
{
    private static readonly string[] ProtectedHeaders =
    [
        Constants.ApiKeyHeader, "oPeN-sAnDbOx-DeFaUlT", "oPeNsAnDbOx-DeFaUlT",
        "X-API-Key", "x-ExEcD-aCcEsS-ToKeN", "OpenSandbox-Secure-Access", "oPeN-sAnDbOx-ReQuEsT", "oPeNsAnDbOx-ReQuEsT"
    ];

    [Theory]
    [InlineData(false, false, false)]
    [InlineData(true, false, false)]
    [InlineData(false, true, false)]
    [InlineData(true, true, false)]
    [InlineData(false, false, true)]
    [InlineData(true, false, true)]
    [InlineData(false, true, true)]
    [InlineData(true, true, true)]
    public async Task Redirect_StripsProtectedHeadersOnlyWhenOriginChanges(bool sse, bool crossOrigin, bool sync)
    {
        await using var target = new LoopbackServer(_ => Ok);
        await using var source = new LoopbackServer(request => request.Path == "/start"
            ? Redirect(crossOrigin ? target.Url + "/final" : "/final") : Ok, crossOrigin ? 1 : 2);
        var config = Config(source.Url);
        using var client = sse ? config.CreateSseHttpClient() : config.CreateHttpClient();
        using var request = Request(source.Url + "/start");
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(5));

        using var response = sync ? client.Send(request, timeout.Token) : await client.SendAsync(request, timeout.Token);

        Assert.Equal(HttpStatusCode.OK, response.StatusCode);
        var sent = await source.Captured;
        var received = crossOrigin ? Assert.Single(await target.Captured) : sent[1];
        AssertProtectedHeaders(sent[0], present: true);
        AssertProtectedHeaders(received, present: !crossOrigin);
        Assert.Equal("trace-test", received.Headers["X-Request-ID"]);
        // Preserve HttpClient's existing handling of these standard headers.
        Assert.False(received.Headers.ContainsKey("Authorization"));
        Assert.Equal("explicit=test", received.Headers["Cookie"]);
        Assert.Equal("tenant-test", Assert.Single(client.DefaultRequestHeaders.GetValues(Constants.ApiKeyHeader)));
        Assert.Equal(sse ? Timeout.InfiniteTimeSpan : TimeSpan.FromSeconds(7), client.Timeout);
    }

    [Theory]
    [InlineData(false, false)]
    [InlineData(true, false)]
    [InlineData(false, true)]
    [InlineData(true, true)]
    public async Task Redirect_LeavingAndReturningToOrigin_DoesNotRestoreCredentials(bool sse, bool sync)
    {
        string? sourceUrl = null;
        await using var target = new LoopbackServer(_ => Redirect(sourceUrl + "/returned"));
        await using var source = new LoopbackServer(request => request.Path == "/start"
            ? Redirect(target.Url + "/away") : Ok, 2);
        sourceUrl = source.Url;
        var config = Config(source.Url);
        using var client = sse ? config.CreateSseHttpClient() : config.CreateHttpClient();
        using var request = Request(source.Url + "/start");
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(5));

        using var response = sync ? client.Send(request, timeout.Token) : await client.SendAsync(request, timeout.Token);

        Assert.Equal(HttpStatusCode.OK, response.StatusCode);
        var sent = await source.Captured;
        AssertProtectedHeaders(sent[0], present: true);
        AssertProtectedHeaders(Assert.Single(await target.Captured), present: false);
        AssertProtectedHeaders(sent[1], present: false);
        Assert.Equal("trace-test", sent[1].Headers["X-Request-ID"]);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task LifecycleMetrics_Redirect_ProtectsCredentialsAndPreservesPost(bool crossOrigin)
    {
        await using var target = new LoopbackServer(_ => Ok);
        await using var source = new LoopbackServer(request => request.Path == "/v1/metrics/events"
            ? Redirect(crossOrigin ? target.Url + "/final" : "/final") : Ok, crossOrigin ? 1 : 2);
        var config = Config(source.Url);
        // Metrics uses its own client and copies all configured headers onto the request.
        var headers = new Dictionary<string, string>(config.Headers)
        {
            ["x-ExEcD-aCcEsS-ToKeN"] = "endpoint-test",
            ["oPeN-sAnDbOx-ReQuEsT"] = "request-test",
            ["oPeNsAnDbOx-ReQuEsT"] = "request-test"
        };
        config = new ConnectionConfig(new ConnectionConfigOptions
        {
            Domain = source.Url,
            ApiKey = "tenant-test",
            Headers = headers
        });

        LifecycleMetricsReporter.ReportSandboxCreate(config, "sandbox-test", "image-test", 12, true);

        var sent = await source.Captured;
        var received = crossOrigin ? Assert.Single(await target.Captured) : sent[1];
        AssertProtectedHeaders(sent[0], present: true);
        AssertProtectedHeaders(received, present: !crossOrigin);
        Assert.Equal("POST", received.Method);
        Assert.Equal(sent[0].Body, received.Body);
        Assert.Contains("sandbox.create", received.Body);
        Assert.Equal("trace-test", received.Headers["X-Request-ID"]);
    }

    [Fact]
    public async Task Redirect_AlsoStripsProtectedContentHeadersWithoutDroppingBody()
    {
        await using var target = new LoopbackServer(_ => Ok);
        await using var source = new LoopbackServer(_ => Redirect(target.Url + "/final"));
        using var client = Config(source.Url).CreateHttpClient();
        using var body = new StringContent("synthetic upload");
        body.Headers.TryAddWithoutValidation("X-EXECD-ACCESS-TOKEN", "content-token");
        body.Headers.TryAddWithoutValidation("OPEN-SANDBOX-Content", "content-token");
        body.Headers.TryAddWithoutValidation("Content-Language", "en");
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(5));
        using var response = await client.PostAsync(source.Url, body, timeout.Token);

        var original = Assert.Single(await source.Captured);
        var redirected = Assert.Single(await target.Captured);
        Assert.Equal("content-token", original.Headers["X-EXECD-ACCESS-TOKEN"]);
        Assert.False(redirected.Headers.ContainsKey("X-EXECD-ACCESS-TOKEN"));
        Assert.False(redirected.Headers.ContainsKey("OPEN-SANDBOX-Content"));
        Assert.Equal(original.Body, redirected.Body);
        Assert.Equal("en", redirected.Headers["Content-Language"]);
    }

    [Theory]
    [InlineData(301, false)]
    [InlineData(301, true)]
    [InlineData(302, false)]
    [InlineData(302, true)]
    [InlineData(303, false)]
    [InlineData(303, true)]
    public async Task LifecycleCreateSandbox_RedirectDowngrade_FailsAndNeverReachesTarget(int status, bool crossOrigin)
    {
        var targetHits = 0;
        await using var target = new LoopbackServer(_ =>
        {
            Interlocked.Increment(ref targetHits);
            return OkJson;
        });
        var sourceHits = 0;
        await using var source = new LoopbackServer(request =>
        {
            Interlocked.Increment(ref sourceHits);
            return request.Path == "/v1/sandboxes"
                ? RedirectWithStatus(status, crossOrigin ? target.Url + "/final" : "/final")
                : OkJson;
        });
        var config = Config(source.Url);
        using var client = config.CreateHttpClient();
        var adapter = new SandboxesAdapter(new HttpClientWrapper(client, config.GetBaseUrl()));

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.CreateSandboxAsync(
            new CreateSandboxRequest
            {
                Image = new ImageSpec { Uri = "python:3.11" },
                Entrypoint = new[] { "tail", "-f", "/dev/null" }
            }));

        Assert.Equal(status, ex.StatusCode);
        Assert.Equal(1, sourceHits);
        Assert.Equal(0, targetHits);
        var original = Assert.Single(await source.Captured);
        Assert.Equal("POST", original.Method);
        Assert.Contains("python:3.11", original.Body);
    }

    [Theory]
    [InlineData(302, false)]
    [InlineData(302, true)]
    [InlineData(303, false)]
    [InlineData(303, true)]
    public async Task LifecycleCreateSandbox_307ThenDowngradingRedirect_ReachesFirstHopButNeverSecond(
        int secondStatus, bool crossOriginSecondHop)
    {
        var finalHits = 0;
        await using var finalTarget = new LoopbackServer(_ =>
        {
            Interlocked.Increment(ref finalHits);
            return OkJson;
        });
        var hop1Hits = 0;
        await using var hop1 = new LoopbackServer(request =>
        {
            Interlocked.Increment(ref hop1Hits);
            return request.Path == "/hop1"
                ? RedirectWithStatus(secondStatus, crossOriginSecondHop ? finalTarget.Url + "/final" : "/final")
                : OkJson;
        });
        var sourceHits = 0;
        await using var source = new LoopbackServer(request =>
        {
            Interlocked.Increment(ref sourceHits);
            return request.Path == "/v1/sandboxes"
                ? Redirect(hop1.Url + "/hop1")
                : OkJson;
        });
        var config = Config(source.Url);
        using var client = config.CreateHttpClient();
        var adapter = new SandboxesAdapter(new HttpClientWrapper(client, config.GetBaseUrl()));

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.CreateSandboxAsync(
            new CreateSandboxRequest
            {
                Image = new ImageSpec { Uri = "python:3.11" },
                Entrypoint = new[] { "tail", "-f", "/dev/null" }
            }));

        Assert.Equal(secondStatus, ex.StatusCode);
        Assert.Equal(1, sourceHits);
        Assert.Equal(1, hop1Hits);
        Assert.Equal(0, finalHits);
        var first = Assert.Single(await source.Captured);
        var second = Assert.Single(await hop1.Captured);
        Assert.Equal("POST", first.Method);
        Assert.Equal("POST", second.Method);
        Assert.Equal(first.Body, second.Body);
        Assert.Contains("python:3.11", second.Body);
        Assert.DoesNotContain(second.Headers.Keys, name =>
            name.StartsWith("OPEN-SANDBOX-", StringComparison.OrdinalIgnoreCase) ||
            name.StartsWith("OPENSANDBOX-", StringComparison.OrdinalIgnoreCase) ||
            name.Equals("X-API-Key", StringComparison.OrdinalIgnoreCase));
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task LifecycleDeleteSandbox_303Redirect_FailsAndNeverReachesTarget(bool crossOrigin)
    {
        var targetHits = 0;
        await using var target = new LoopbackServer(_ =>
        {
            Interlocked.Increment(ref targetHits);
            return Ok;
        });
        var sourceHits = 0;
        await using var source = new LoopbackServer(request =>
        {
            Interlocked.Increment(ref sourceHits);
            return request.Path == "/v1/sandboxes/sbx-1"
                ? RedirectWithStatus(303, crossOrigin ? target.Url + "/final" : "/final")
                : Ok;
        });
        var config = Config(source.Url);
        using var client = config.CreateHttpClient();
        var adapter = new SandboxesAdapter(new HttpClientWrapper(client, config.GetBaseUrl()));

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => adapter.DeleteSandboxAsync("sbx-1"));

        Assert.Equal(303, ex.StatusCode);
        Assert.Equal(1, sourceHits);
        Assert.Equal(0, targetHits);
        var original = Assert.Single(await source.Captured);
        Assert.Equal("DELETE", original.Method);
    }

    [Fact]
    public async Task CommandRun_302Redirect_FailsAndNeverReachesTarget()
    {
        var targetHits = 0;
        await using var target = new LoopbackServer(_ =>
        {
            Interlocked.Increment(ref targetHits);
            return Ok;
        });
        await using var source = new LoopbackServer(_ => RedirectWithStatus(302, target.Url + "/final"));
        var config = Config(source.Url);
        using var client = config.CreateHttpClient();
        using var sseClient = config.CreateSseHttpClient();
        var commands = new CommandsAdapter(
            new HttpClientWrapper(client, source.Url),
            sseClient,
            source.Url,
            new Dictionary<string, string>(),
            NullLogger.Instance);

        var ex = await Assert.ThrowsAsync<SandboxApiException>(() => commands.RunAsync("echo hello"));

        Assert.Equal(302, ex.StatusCode);
        Assert.Equal(0, targetHits);
        var original = Assert.Single(await source.Captured);
        Assert.Equal("POST", original.Method);
    }

    [Fact]
    public async Task SyncPost_302Redirect_DeclinesWithoutContactingTarget()
    {
        var targetHits = 0;
        await using var target = new LoopbackServer(_ =>
        {
            Interlocked.Increment(ref targetHits);
            return Ok;
        });
        await using var source = new LoopbackServer(_ => RedirectWithStatus(302, target.Url + "/final"));
        using var client = Config(source.Url).CreateHttpClient();
        using var request = new HttpRequestMessage(HttpMethod.Post, source.Url + "/write")
        {
            Content = new StringContent("payload")
        };
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(5));

        using var response = client.Send(request, timeout.Token);

        Assert.Equal(HttpStatusCode.Found, response.StatusCode);
        Assert.Equal(0, targetHits);
        var original = Assert.Single(await source.Captured);
        Assert.Equal("POST", original.Method);
        Assert.Equal("payload", original.Body);
    }

    private static ConnectionConfig Config(string url) => new(new ConnectionConfigOptions
    {
        Domain = url,
        ApiKey = "tenant-test",
        RequestTimeoutSeconds = 7,
        Headers = new Dictionary<string, string>
        {
            ["oPeN-sAnDbOx-DeFaUlT"] = "default-test",
            ["oPeNsAnDbOx-DeFaUlT"] = "default-test",
            ["X-API-Key"] = "api-test",
            ["OpenSandbox-Secure-Access"] = "secure-access-test",
            ["X-Request-ID"] = "trace-test"
        }
    });

    private static HttpRequestMessage Request(string url)
    {
        var request = new HttpRequestMessage(HttpMethod.Get, url);
        request.Headers.TryAddWithoutValidation("x-ExEcD-aCcEsS-ToKeN", "endpoint-test");
        request.Headers.TryAddWithoutValidation("oPeN-sAnDbOx-ReQuEsT", "request-test");
        request.Headers.TryAddWithoutValidation("oPeNsAnDbOx-ReQuEsT", "request-test");
        request.Headers.TryAddWithoutValidation("Authorization", "Bearer synthetic-test");
        request.Headers.TryAddWithoutValidation("Cookie", "explicit=test");
        return request;
    }

    private static void AssertProtectedHeaders(CapturedRequest request, bool present)
    {
        foreach (var header in ProtectedHeaders)
        {
            Assert.Equal(present, request.Headers.ContainsKey(header));
        }
        if (!present)
        {
            Assert.DoesNotContain(request.Headers.Keys, name =>
                name.StartsWith("OPEN-SANDBOX-", StringComparison.OrdinalIgnoreCase) ||
                name.StartsWith("OPENSANDBOX-", StringComparison.OrdinalIgnoreCase));
        }
    }

    private const string Ok = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
    private const string OkJson = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}";

    private static string Redirect(string location) => RedirectWithStatus(307, location);

    private static string RedirectWithStatus(int status, string location) =>
        $"HTTP/1.1 {status} Redirect\r\nLocation: {location}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";

    private sealed record CapturedRequest(string Method, string Path, Dictionary<string, string> Headers, string Body);

    // Bounded, loopback-only HTTP/1.1 fixture. All test bodies are synthetic ASCII with Content-Length.
    private sealed class LoopbackServer : IAsyncDisposable
    {
        private readonly TcpListener _listener = new(IPAddress.Loopback, 0);
        private readonly CancellationTokenSource _stop = new(TimeSpan.FromSeconds(10));
        private readonly TaskCompletionSource<IReadOnlyList<CapturedRequest>> _captured =
            new(TaskCreationOptions.RunContinuationsAsynchronously);
        private readonly Task _serving;

        public string Url { get; }
        public Task<IReadOnlyList<CapturedRequest>> Captured => _captured.Task.WaitAsync(TimeSpan.FromSeconds(5));

        public LoopbackServer(Func<CapturedRequest, string> response, int count = 1)
        {
            _listener.Start();
            Url = $"http://127.0.0.1:{((IPEndPoint)_listener.LocalEndpoint).Port}";
            _serving = ServeAsync(response, count);
        }

        private async Task ServeAsync(Func<CapturedRequest, string> response, int count)
        {
            try
            {
                var requests = new List<CapturedRequest>();
                for (int i = 0; i < count; i++)
                {
                    using var client = await _listener.AcceptTcpClientAsync(_stop.Token);
                    using var stream = client.GetStream();
                    using var reader = new StreamReader(stream, Encoding.ASCII, false, 1024, leaveOpen: true);
                    var line = await reader.ReadLineAsync(_stop.Token) ?? throw new IOException("Missing request line");
                    var parts = line.Split(' ');
                    var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
                    while (!string.IsNullOrEmpty(line = await reader.ReadLineAsync(_stop.Token)))
                    {
                        var colon = line.IndexOf(':');
                        headers.Add(line[..colon], line[(colon + 1)..].Trim());
                    }
                    var length = headers.TryGetValue("Content-Length", out var value) ? int.Parse(value) : 0;
                    var body = new char[length];
                    int offset = 0;
                    while (offset < body.Length)
                    {
                        var read = await reader.ReadAsync(body.AsMemory(offset), _stop.Token);
                        if (read == 0)
                        {
                            throw new IOException("Incomplete request body");
                        }
                        offset += read;
                    }
                    var request = new CapturedRequest(parts[0], parts[1], headers, new string(body));
                    requests.Add(request);
                    await stream.WriteAsync(Encoding.ASCII.GetBytes(response(request)), _stop.Token);
                }
                _captured.TrySetResult(requests);
            }
            catch (Exception ex)
            {
                _captured.TrySetException(ex);
            }
        }

        public async ValueTask DisposeAsync()
        {
            _stop.Cancel();
            _listener.Stop();
            await _serving;
            // Observe cancellation when an optional target origin was unused.
            _ = _captured.Task.Exception;
            _stop.Dispose();
        }
    }
}
