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
using FluentAssertions;
using Microsoft.Extensions.Logging.Abstractions;
using OpenSandbox.Adapters;
using OpenSandbox.Core;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Xunit;

namespace OpenSandbox.Tests;

public sealed class IsolatedSessionsAdapterDiffCommitTests
{
    private sealed class StubHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, HttpResponseMessage> _responder;

        public StubHandler(Func<HttpRequestMessage, HttpResponseMessage> responder)
        {
            _responder = responder;
        }

        protected override Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
            => Task.FromResult(_responder(request));
    }

    private sealed class TrackingStream : MemoryStream
    {
        public bool Disposed { get; private set; }

        public TrackingStream(byte[] bytes) : base(bytes) { }

        protected override void Dispose(bool disposing)
        {
            if (disposing) Disposed = true;
            base.Dispose(disposing);
        }
    }

    private sealed class CustomMinimalIsolatedSessions : IIsolatedSessions
    {
        public Task<IIsolationSession> CreateAsync(
            CreateIsolatedSessionRequest request, CancellationToken cancellationToken = default)
            => throw new NotImplementedException();

        public Task<IIsolationSession> AttachAsync(
            string sessionId, CancellationToken cancellationToken = default)
            => throw new NotImplementedException();

        public Task<IsolatedCapabilities> CapabilitiesAsync(CancellationToken cancellationToken = default)
            => Task.FromResult(new IsolatedCapabilities(Available: true));

        public Task<IReadOnlyList<IsolatedSessionSummary>> ListAsync(CancellationToken cancellationToken = default)
            => Task.FromResult<IReadOnlyList<IsolatedSessionSummary>>(Array.Empty<IsolatedSessionSummary>());
    }

    [Fact]
    public async Task DiffStreamCommitAndErrorMappingsWorkAcrossSessionAndService()
    {
        TrackingStream? lastStream = null;
        string? lastQuery = null;
        string? lastAuth = null;

        using var client = new HttpClient(new StubHandler(req =>
        {
            lastAuth = req.Headers.TryGetValues("OPEN-SANDBOX-API-KEY", out var vals)
                ? vals.FirstOrDefault()
                : null;
            var path = req.RequestUri!.AbsolutePath;
            lastQuery = req.RequestUri.Query;

            if (req.Method == HttpMethod.Post && path.EndsWith("/v1/isolated/session", StringComparison.Ordinal))
            {
                return new HttpResponseMessage(HttpStatusCode.Created)
                {
                    Content = new StringContent(
                        """{"session_id":"sess-cs-1","created_at":"2026-06-01T00:00:00Z"}""",
                        Encoding.UTF8,
                        "application/json")
                };
            }

            if (req.Method == HttpMethod.Get && path.EndsWith("/v1/isolated/session/sess-cs-1/diff", StringComparison.Ordinal))
            {
                if (lastQuery.Contains("oversize", StringComparison.Ordinal))
                {
                    return new HttpResponseMessage((HttpStatusCode)413)
                    {
                        Content = new StringContent(
                            """{"code":"PAYLOAD_TOO_LARGE","message":"diff exceeds limit"}""",
                            Encoding.UTF8,
                            "application/json")
                    };
                }

                lastStream = new TrackingStream(Encoding.UTF8.GetBytes("cs-tar-gz"));
                var resp = new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StreamContent(lastStream)
                };
                resp.Content.Headers.ContentType = new System.Net.Http.Headers.MediaTypeHeaderValue("application/gzip");
                return resp;
            }

            if (req.Method == HttpMethod.Post && path.EndsWith("/v1/isolated/session/sess-cs-1/commit", StringComparison.Ordinal))
            {
                var body = req.Content!.ReadAsStringAsync().GetAwaiter().GetResult();
                if (body.Contains("/busy", StringComparison.Ordinal))
                {
                    return new HttpResponseMessage(HttpStatusCode.Conflict)
                    {
                        Content = new StringContent(
                            """{"code":"SESSION_BUSY","message":"background run active"}""",
                            Encoding.UTF8,
                            "application/json")
                    };
                }

                return new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(
                        """{"committed_paths":["/workspace"],"files_written":5,"entries_deleted":2,"upper_reset":true}""",
                        Encoding.UTF8,
                        "application/json")
                };
            }

            return new HttpResponseMessage(HttpStatusCode.NotFound);
        }));

        IIsolatedSessions service = new IsolatedSessionsAdapter(
            client,
            client,
            "http://proxy.example.com/sandboxes/sbx-1/proxy/44772",
            new Dictionary<string, string>
            {
                ["OPEN-SANDBOX-API-KEY"] = "cs-proxy-key",
                ["X-EXECD-ACCESS-TOKEN"] = "cs-execd-tok"
            },
            NullLogger.Instance);

        var session = await service.CreateAsync(new CreateIsolatedSessionRequest(
            Workspace: new IsolatedWorkspaceSpec("/workspace", "overlay")));

        var diffBytes = await session.DiffAsync("/workspace");
        Encoding.UTF8.GetString(diffBytes).Should().Be("cs-tar-gz");
        lastQuery.Should().Be("?path=%2Fworkspace");
        lastAuth.Should().Be("cs-proxy-key");
        lastStream.Should().NotBeNull();
        lastStream!.Disposed.Should().BeTrue();

        await using (var rawStream = await session.OpenDiffStreamAsync())
        {
            var oneByte = new byte[2];
            var read = await rawStream.ReadAsync(oneByte, 0, 2);
            read.Should().Be(2);
        }
        lastStream.Disposed.Should().BeTrue();

        var commitRes = await session.CommitAsync(new IsolatedCommitRequest(
            Paths: new[] { "/workspace" },
            ResetUpperAfter: true));
        commitRes.CommittedPaths.Should().Equal("/workspace");
        commitRes.FilesWritten.Should().Be(5);
        commitRes.EntriesDeleted.Should().Be(2);
        commitRes.UpperReset.Should().BeTrue();

        var err413 = await Assert.ThrowsAsync<SandboxApiException>(
            () => service.DiffAsync("sess-cs-1", "/oversize"));
        err413.StatusCode.Should().Be(413);
        err413.Error?.Code.Should().Be("PAYLOAD_TOO_LARGE");

        var err409 = await Assert.ThrowsAsync<SandboxApiException>(
            () => service.CommitAsync("sess-cs-1", new IsolatedCommitRequest(Paths: new[] { "/busy" })));
        err409.StatusCode.Should().Be(409);
        err409.Error?.Code.Should().Be("SESSION_BUSY");

        // Custom IIsolatedSessions implementations stay source-compatible and throw NotSupportedException.
        IIsolatedSessions custom = new CustomMinimalIsolatedSessions();
        await Assert.ThrowsAsync<NotSupportedException>(() => custom.DiffAsync("sess-1"));
        await Assert.ThrowsAsync<NotSupportedException>(() => custom.CommitAsync("sess-1"));
    }
}
