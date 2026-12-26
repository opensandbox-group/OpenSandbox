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
using System.Text.Json;
using FluentAssertions;
using OpenSandbox.Adapters;
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Xunit;

namespace OpenSandbox.Tests;

public class FilesystemWatchTests
{
    private const string BaseUrl = "http://localhost:8080/proxy";

    [Fact]
    public async Task WatchAsync_ShouldYieldEventsUntilTheDirectoryIsRemoved()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","recursive":true,"timestamp":1}""",
            """{"type":"ping","text":"pong","timestamp":2}""",
            """{"type":"create","path":"/w/a.txt","is_dir":false,"timestamp":3}""",
            """{"type":"rename","path":"/w/a.txt","new_path":"/w/b.txt","timestamp":4}""",
            """{"type":"future","timestamp":5}""",
            """{"type":"remove","path":"/w","is_dir":true,"timestamp":6}"""));
        var options = new WatchOptions
        {
            Recursive = true,
            Events = new[] { FilesystemChangeType.Create, FilesystemChangeType.Rename }
        };

        var events = await CollectAsync(CreateFiles(handler).WatchAsync("/w", options));

        events.Select(e => (e.Type, e.Path, e.NewPath, e.IsDir, e.Recursive, e.Timestamp)).Should().Equal(
            ("init", "/w", null, false, true, 1L),
            ("create", "/w/a.txt", null, false, false, 3L),
            ("rename", "/w/a.txt", "/w/b.txt", false, false, 4L),
            ("future", null, null, false, false, 5L),
            ("remove", "/w", null, true, false, 6L));
        handler.Request!.RequestUri!.AbsolutePath.Should().Be("/proxy/files/watch");
        handler.Request.RequestUri.Query.Should().Be("?path=%2Fw&recursive=true&events=create%2Crename");
        handler.Request.Headers.Accept.Should().ContainSingle(h => h.MediaType == "text/event-stream");
        handler.Request.Headers.GetValues("X-EXECD-ACCESS-TOKEN").Should().Equal("secret");
    }

    [Fact]
    public async Task WatchAsync_ShouldSendOnlyThePathByDefault()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"rename","path":"/w","timestamp":2}"""));

        await CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        handler.Request!.RequestUri!.Query.Should().Be("?path=%2Fw");
    }

    [Fact]
    public async Task WatchAsync_ShouldRememberThatTheDirectoryWentAway()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"rename","path":"/w","timestamp":2}""",
            """{"type":"overflow","timestamp":3}"""));

        var events = await CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        events.Select(e => e.Type).Should().Equal("init", "rename", "overflow");
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowFailedAfterYieldingAnErrorEvent()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"error","error":"watch: limit reached","timestamp":2}"""));
        var events = new List<FilesystemEvent>();

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"), events);

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchFailed);
        error.Message.Should().Be("Filesystem watch ended: watch: limit reached");
        error.Error.Message.Should().Be(error.Message);
        events.Select(e => e.Type).Should().Equal("init", "error");
    }

    [Fact]
    public async Task WatchAsync_ShouldNameAMissingReasonInAFailedWatch()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"error","error":"","timestamp":2}"""));

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Message.Should().Be("Filesystem watch ended: no reason given");
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowInterruptedWhenTheStreamEndsWhileTheDirectoryRemains()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w/a.txt","timestamp":2}"""));
        var events = new List<FilesystemEvent>();

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"), events);

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
        error.Error.Message.Should().Be(error.Message);
        events.Select(e => e.Type).Should().Equal("init", "remove");
    }

    [Fact]
    public async Task WatchAsync_ShouldNotTakeARemovalWithoutAPathForTheWatchedDirectory()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","timestamp":1}""",
            """{"type":"remove","timestamp":2}"""));

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task WatchAsync_ShouldEndNormallyWhenTheStreamBreaksAfterTheDirectoryWent(bool truncated)
    {
        var events = Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w","timestamp":2}""");
        var handler = truncated
            ? new StreamHandler(events + "data: {\"type\":\"cre")
            : new StreamHandler(new StreamContent(new BrokenStream(Encoding.UTF8.GetBytes(events))));

        var got = await CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        got.Select(e => e.Type).Should().Equal("init", "remove");
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowInterruptedForATruncatedEvent()
    {
        var handler = new StreamHandler(
            Sse("""{"type":"init","path":"/w","timestamp":1}""") + "data: {\"type\":\"cre");

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
        error.InnerException.Should().BeAssignableTo<JsonException>();
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowInterruptedForABrokenConnection()
    {
        var body = new BrokenStream(Encoding.UTF8.GetBytes(Sse("""{"type":"init","path":"/w","timestamp":1}""")));
        var handler = new StreamHandler(new StreamContent(body));

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
        error.InnerException.Should().BeOfType<IOException>();
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowTheServerErrorWhenTheWatchIsRefused()
    {
        var handler = new StreamHandler(
            new StringContent("""{"code":"FILE_NOT_FOUND","message":"no such directory"}""", Encoding.UTF8, "application/json"),
            HttpStatusCode.NotFound);

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/missing"));

        var error = (await act.Should().ThrowAsync<SandboxApiException>()).Which;
        error.StatusCode.Should().Be(404);
        error.Error.Code.Should().Be("FILE_NOT_FOUND");
    }

    [Fact]
    public async Task WatchAsync_ShouldStopWithCancellationWhileARefusalIsRead()
    {
        var body = new HangingStream([]);
        var handler = new StreamHandler(new StreamContent(body), HttpStatusCode.TooManyRequests);
        using var cts = new CancellationTokenSource(TimeSpan.FromMilliseconds(50));

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w", cancellationToken: cts.Token));

        await act.Should().ThrowAsync<OperationCanceledException>().WaitAsync(TimeSpan.FromSeconds(5));
    }

    [Fact]
    public async Task WatchAsync_ShouldStopWithCancellationWhileAReadIsPending()
    {
        var body = new HangingStream(Encoding.UTF8.GetBytes(Sse("""{"type":"init","path":"/w","timestamp":1}""")));
        var handler = new StreamHandler(new StreamContent(body));
        using var cts = new CancellationTokenSource();
        var events = new List<FilesystemEvent>();

        var act = async () =>
        {
            await foreach (var ev in CreateFiles(handler).WatchAsync("/w", cancellationToken: cts.Token))
            {
                events.Add(ev);
                cts.CancelAfter(TimeSpan.FromMilliseconds(50));
            }
        };

        await act.Should().ThrowAsync<OperationCanceledException>().WaitAsync(TimeSpan.FromSeconds(5));
        events.Select(e => e.Type).Should().Equal("init");
        body.Disposed.Should().BeTrue();
    }

    [Fact]
    public async Task WatchAsync_ShouldReleaseTheStreamWhenTheLoopIsLeft()
    {
        var body = new HangingStream(Encoding.UTF8.GetBytes(Sse("""{"type":"init","path":"/w","timestamp":1}""")));
        var handler = new StreamHandler(new StreamContent(body));

        await foreach (var _ in CreateFiles(handler).WatchAsync("/w"))
        {
            break;
        }

        body.Disposed.Should().BeTrue();
    }

    [Fact]
    public async Task WatchAsync_ShouldUseTheIdentityRoute()
    {
        var handler = new StreamHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w","timestamp":2}"""));
        var files = (IIdentitySandboxFiles)CreateFiles(handler);

        await CollectAsync(files.WithIdentity(1001, 2000).WatchAsync("/w"));

        handler.Request!.RequestUri!.AbsolutePath.Should().Be("/proxy/v1/filesystem/1001/2000/files/watch");
    }

    [Fact]
    public void WatchAsync_ShouldRefuseAtOnceWithoutAStreamClient()
    {
        using var client = new HttpClient(new StreamHandler(Sse()));
        ISandboxFiles files = new FilesystemAdapter(new HttpClientWrapper(client, BaseUrl), BaseUrl, new Dictionary<string, string>());

        var act = () => files.WatchAsync("/w");

        act.Should().Throw<NotSupportedException>();
    }

    [Fact]
    public async Task WatchAsync_ShouldRetryTheOpenWhileTheSandboxWakes()
    {
        var handler = new WakingHandler(Sse(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w","timestamp":2}"""));
        var client = new HttpClient(handler);
        var headers = new Dictionary<string, string>();
        var wrapper = new HttpClientWrapper(client, BaseUrl, headers, wakeRetry: new WakeRetryOptions(true, 3, TimeSpan.FromMinutes(1)));
        ISandboxFiles files = new FilesystemAdapter(wrapper, BaseUrl, headers, sseHttpClient: client);

        var events = await CollectAsync(files.WatchAsync("/w"));

        events.Select(e => e.Type).Should().Equal("init", "remove");
        handler.Requests.Should().Be(2);
    }

    [Fact]
    public async Task WatchAsync_ShouldJoinMultilineDataEvents()
    {
        var body =
            "data: {\"type\":\"init\",\n" +
            ": keep-alive\n" +
            "data: \"path\":\"/w\",\"timestamp\":1}\n\n" +
            "data: {\"path\":\"/w/contains } and ] and \\\"}\\\"\",\n" +
            "data: \"type\":\"create\",\"is_dir\":false,\"timestamp\":2}\n\n" +
            "data: {\"type\":\"remove\",\n" +
            "data: \"path\":\"/w\",\"timestamp\":3}\n\n";
        var handler = new StreamHandler(body);

        var events = await CollectAsync(CreateFiles(handler).WatchAsync("/w"));

        events.Select(e => (e.Type, e.Path, e.Timestamp)).Should().Equal(
            ("init", "/w", 1L),
            ("create", "/w/contains } and ] and \"}\"", 2L),
            ("remove", "/w", 3L));
    }

    [Fact]
    public async Task WatchAsync_ShouldThrowInterruptedImmediatelyForMalformedClosedEventWithoutBlankLine()
    {
        var wire =
            "data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\n" +
            "data: {\"type\":]}\n";
        var body = new HangingStream(Encoding.UTF8.GetBytes(wire));
        var handler = new StreamHandler(new StreamContent(body));
        var events = new List<FilesystemEvent>();

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"), events);

        var error = (await act.Should().ThrowAsync<SandboxException>().WaitAsync(TimeSpan.FromSeconds(2))).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
        error.InnerException.Should().BeAssignableTo<JsonException>();
        events.Select(e => e.Type).Should().Equal("init");
        body.Disposed.Should().BeTrue();
    }

    [Fact]
    public async Task WatchAsync_ShouldRemainStrictForUnclosedMalformedLineFollowedByValidEvent()
    {
        var body =
            "data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\n" +
            "data: {\"type\":\n" +
            "data: {\"type\":\"remove\",\"path\":\"/w\",\"timestamp\":2}\n\n";
        var handler = new StreamHandler(body);
        var events = new List<FilesystemEvent>();

        var act = () => CollectAsync(CreateFiles(handler).WatchAsync("/w"), events);

        var error = (await act.Should().ThrowAsync<SandboxException>()).Which;
        error.Error.Code.Should().Be(SandboxErrorCodes.FilesystemWatchInterrupted);
        error.InnerException.Should().BeAssignableTo<JsonException>();
        events.Select(e => e.Type).Should().Equal("init");
    }

    private static ISandboxFiles CreateFiles(StreamHandler handler)
    {
        var client = new HttpClient(handler);
        var headers = new Dictionary<string, string> { ["X-EXECD-ACCESS-TOKEN"] = "secret" };
        return new FilesystemAdapter(new HttpClientWrapper(client, BaseUrl, headers), BaseUrl, headers, sseHttpClient: client);
    }

    private static string Sse(params string[] events) =>
        string.Concat(events.Select(e => $"data: {e}\n\n"));

    private static async Task<List<FilesystemEvent>> CollectAsync(
        IAsyncEnumerable<FilesystemEvent> source,
        List<FilesystemEvent>? into = null)
    {
        var events = into ?? new List<FilesystemEvent>();
        await foreach (var ev in source)
        {
            events.Add(ev);
        }

        return events;
    }

    private sealed class StreamHandler(HttpContent content, HttpStatusCode status = HttpStatusCode.OK) : HttpMessageHandler
    {
        public StreamHandler(string body)
            : this(new StringContent(body, Encoding.UTF8, "text/event-stream"))
        {
        }

        public HttpRequestMessage? Request { get; private set; }

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            Request = request;
            return Task.FromResult(new HttpResponseMessage(status) { Content = content });
        }
    }

    /// <summary>Answers the first request as a gateway still waking the sandbox, then streams the body.</summary>
    private sealed class WakingHandler(string body) : HttpMessageHandler
    {
        public int Requests { get; private set; }

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            if (++Requests == 1)
            {
                var waking = new HttpResponseMessage(HttpStatusCode.ServiceUnavailable);
                waking.Headers.TryAddWithoutValidation("OpenSandbox-Wake", "expired");
                waking.Headers.TryAddWithoutValidation("Retry-After", "0");
                return Task.FromResult(waking);
            }

            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(body, Encoding.UTF8, "text/event-stream")
            });
        }
    }

    /// <summary>Returns its bytes, then fails as a reset connection does.</summary>
    private sealed class BrokenStream(byte[] data) : MemoryStream(data)
    {
        public override int Read(byte[] buffer, int offset, int count)
        {
            var read = base.Read(buffer, offset, count);
            return read > 0 ? read : throw new IOException("connection reset");
        }

        public override async ValueTask<int> ReadAsync(Memory<byte> buffer, CancellationToken cancellationToken = default)
        {
            var read = await base.ReadAsync(buffer, cancellationToken);
            return read > 0 ? read : throw new IOException("connection reset");
        }
    }

    /// <summary>Returns its bytes, then blocks until cancelled or disposed, as an idle stream does.</summary>
    private sealed class HangingStream(byte[] data) : MemoryStream(data)
    {
        private readonly TaskCompletionSource<int> _closed = new(TaskCreationOptions.RunContinuationsAsynchronously);

        public bool Disposed { get; private set; }

        public override async ValueTask<int> ReadAsync(Memory<byte> buffer, CancellationToken cancellationToken = default)
        {
            var read = await base.ReadAsync(buffer, cancellationToken);
            return read > 0 ? read : await _closed.Task.WaitAsync(cancellationToken);
        }

        public override Task<int> ReadAsync(byte[] buffer, int offset, int count, CancellationToken cancellationToken) =>
            ReadAsync(buffer.AsMemory(offset, count), cancellationToken).AsTask();

        protected override void Dispose(bool disposing)
        {
            Disposed = true;
            _closed.TrySetException(new ObjectDisposedException(nameof(HangingStream)));
            base.Dispose(disposing);
        }
    }
}
