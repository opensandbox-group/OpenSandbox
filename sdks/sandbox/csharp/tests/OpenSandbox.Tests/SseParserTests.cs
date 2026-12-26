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
using OpenSandbox.Adapters;
using OpenSandbox.Core;
using OpenSandbox.Models;
using Xunit;

namespace OpenSandbox.Tests;

public class SseParserTests
{
    [Fact]
    public async Task ParseJsonEventStreamAsync_WithSseFormat_ShouldParseEvents()
    {
        var sseContent = @"data: {""type"":""init"",""text"":""session-123""}

data: {""type"":""stdout"",""text"":""Hello World""}

data: {""type"":""execution_complete"",""execution_time"":100}

";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(3);
        events[0].Type.Should().Be("init");
        events[0].Text.Should().Be("session-123");
        events[1].Type.Should().Be("stdout");
        events[1].Text.Should().Be("Hello World");
        events[2].Type.Should().Be("execution_complete");
        events[2].ExecutionTime.Should().Be(100);
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithNdjsonFormat_ShouldParseEvents()
    {
        var ndjsonContent = @"{""type"":""init"",""text"":""session-456""}
{""type"":""stderr"",""text"":""Error message""}
{""type"":""execution_complete"",""execution_time"":50}
";
        var response = CreateMockResponse(HttpStatusCode.OK, ndjsonContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(3);
        events[0].Type.Should().Be("init");
        events[1].Type.Should().Be("stderr");
        events[1].Text.Should().Be("Error message");
        events[2].Type.Should().Be("execution_complete");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithSseComments_ShouldSkipComments()
    {
        var sseContent = @": this is a comment
data: {""type"":""stdout"",""text"":""output""}
: another comment
";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(1);
        events[0].Type.Should().Be("stdout");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithSseMetadata_ShouldSkipMetadata()
    {
        var sseContent = @"event: message
id: 123
retry: 5000
data: {""type"":""stdout"",""text"":""output""}
";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(1);
        events[0].Type.Should().Be("stdout");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithEmptyLines_ShouldSkipEmptyLines()
    {
        var sseContent = @"

data: {""type"":""stdout"",""text"":""output""}


";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(1);
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithInvalidJson_ShouldSkipInvalidLines()
    {
        var sseContent = @"data: {""type"":""stdout"",""text"":""valid""}
data: not valid json
data: {""type"":""stderr"",""text"":""also valid""}
";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(2);
        events[0].Type.Should().Be("stdout");
        events[1].Type.Should().Be("stderr");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithErrorResponse_ShouldThrowSandboxApiException()
    {
        var errorContent = @"{""message"":""Not found"",""code"":""NOT_FOUND""}";
        var response = CreateMockResponse(HttpStatusCode.NotFound, errorContent);

        var exception = await Assert.ThrowsAsync<SandboxApiException>(async () =>
        {
            await foreach (var _ in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
            {
                // Should not reach here
            }
        });

        exception.StatusCode.Should().Be(404);
        exception.Message.Should().Be("Not found");
        exception.Error.Code.Should().Be("NOT_FOUND");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithErrorResponseNoJson_ShouldUseFallbackMessage()
    {
        var response = CreateMockResponse(HttpStatusCode.InternalServerError, "Internal Server Error");

        var exception = await Assert.ThrowsAsync<SandboxApiException>(async () =>
        {
            await foreach (var _ in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response, "Custom fallback"))
            {
                // Should not reach here
            }
        });

        exception.StatusCode.Should().Be(500);
        // The raw body is spliced into the message so logs carry the server's reason.
        exception.Message.Should().Be("Custom fallback: Internal Server Error");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithUnstructuredJsonBody_ShouldSpliceBodyIntoMessage()
    {
        var errorContent = @"{""error"":""invalid parameter""}";
        var response = CreateMockResponse(HttpStatusCode.BadRequest, errorContent);

        var exception = await Assert.ThrowsAsync<SandboxApiException>(async () =>
        {
            await foreach (var _ in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response, "Run code failed"))
            {
                // Should not reach here
            }
        });

        exception.StatusCode.Should().Be(400);
        exception.Message.Should().Be(@"Run code failed: {""error"":""invalid parameter""}");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithCancellation_ShouldStopParsing()
    {
        var sseContent = @"data: {""type"":""stdout"",""text"":""line1""}
data: {""type"":""stdout"",""text"":""line2""}
data: {""type"":""stdout"",""text"":""line3""}
";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);
        var cts = new CancellationTokenSource();

        var events = new List<ServerStreamEvent>();
        await Assert.ThrowsAsync<OperationCanceledException>(async () =>
        {
            await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response, cancellationToken: cts.Token))
            {
                events.Add(ev);
                if (events.Count == 1)
                {
                    cts.Cancel();
                }
            }
        });

        events.Should().HaveCount(1);
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_WithMultiLineDataFrames_JoinsLinesWithNewline()
    {
        var sseContent = "event: stdout\n" +
                         "data: {\n" +
                         "data:   \"type\": \"stdout\",\n" +
                         ": mid-event comment\n" +
                         "data:   \"text\": \"multi-line\"\n" +
                         "data: }\n\n" +
                         "data: {\n" +
                         "data:   \"type\": \"execution_complete\",\n" +
                         "data:   \"execution_time\": 42\n" +
                         "data: }";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(2);
        events[0].Type.Should().Be("stdout");
        events[0].Text.Should().Be("multi-line");
        events[1].Type.Should().Be("execution_complete");
        events[1].ExecutionTime.Should().Be(42);
    }

    [Theory]
    [InlineData("data: {\"type\":]}")]
    [InlineData("data: {\"a\":1} {")]
    [InlineData("data: keepalive")]
    public async Task ParseJsonEventStreamAsync_MalformedOrNonObjectDataLineWithoutBlankLine_DeliversLaterEventsImmediately(
        string badLine)
    {
        var wire = $"{badLine}\ndata: {{\"type\":\"stdout\",\"text\":\"live\"}}\n";
        var stream = new OpenTailStream(Encoding.UTF8.GetBytes(wire));
        using var response = new HttpResponseMessage(HttpStatusCode.OK)
        {
            Content = new StreamContent(stream)
        };

        ServerStreamEvent? first = null;
        await using var enumerator = SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response).GetAsyncEnumerator();
        var moveNext = enumerator.MoveNextAsync().AsTask();
        var completed = await Task.WhenAny(moveNext, Task.Delay(TimeSpan.FromSeconds(1)));

        completed.Should().Be(moveNext, "later live events must not stay buffered behind a malformed closed data line");
        (await moveNext).Should().BeTrue();
        first = enumerator.Current;
        first.Type.Should().Be("stdout");
        first.Text.Should().Be("live");
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_MalformedClosedObject_DoesNotPoisonSubsequentMultilineEventWithStringBraces()
    {
        var sseContent =
            "data: {\"type\":]}\n" +
            "data: {\"text\":\"contains } and ] and \\\"}\\\" inside string\",\n" +
            "data: \"type\":\"stdout\"}\n\n" +
            "data: {\"type\":\"execution_complete\",\"execution_time\":7}\n";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(2);
        events[0].Type.Should().Be("stdout");
        events[0].Text.Should().Be("contains } and ] and \"}\" inside string");
        events[1].Type.Should().Be("execution_complete");
        events[1].ExecutionTime.Should().Be(7);
    }

    [Fact]
    public async Task ParseJsonEventStreamAsync_UnclosedMalformedDataLineWithoutBlankLine_RecoversSubsequentValidEventsOnFlush()
    {
        var sseContent =
            "data: {\"type\":\n" +
            "data: {\"type\":\"stdout\",\"text\":\"recovered\"}\n" +
            "data: {\"type\":\"execution_complete\",\"execution_time\":11}\n";
        var response = CreateMockResponse(HttpStatusCode.OK, sseContent);

        var events = new List<ServerStreamEvent>();
        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(response))
        {
            events.Add(ev);
        }

        events.Should().HaveCount(2);
        events[0].Type.Should().Be("stdout");
        events[0].Text.Should().Be("recovered");
        events[1].Type.Should().Be("execution_complete");
        events[1].ExecutionTime.Should().Be(11);
    }

    private static HttpResponseMessage CreateMockResponse(HttpStatusCode statusCode, string content)
    {
        return new HttpResponseMessage(statusCode)
        {
            Content = new StringContent(content, Encoding.UTF8, "text/event-stream")
        };
    }

    private sealed class OpenTailStream(byte[] initialData) : MemoryStream(initialData)
    {
        private readonly TaskCompletionSource<int> _never = new(TaskCreationOptions.RunContinuationsAsynchronously);

        public override async ValueTask<int> ReadAsync(Memory<byte> buffer, CancellationToken cancellationToken = default)
        {
            var read = await base.ReadAsync(buffer, cancellationToken);
            return read > 0 ? read : await _never.Task.WaitAsync(cancellationToken);
        }

        public override Task<int> ReadAsync(byte[] buffer, int offset, int count, CancellationToken cancellationToken) =>
            ReadAsync(buffer.AsMemory(offset, count), cancellationToken).AsTask();

        protected override void Dispose(bool disposing)
        {
            _never.TrySetCanceled();
            base.Dispose(disposing);
        }
    }
}
