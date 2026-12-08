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
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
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

    [Fact]
    public async Task WatchMetricsAsync_ParsesSseNdjsonUtf8ChunkSplitsTransientErrorsAndUnknownFields()
    {
        var utf8Note = Encoding.UTF8.GetBytes("状态正常🚀");
        var head = Encoding.UTF8.GetBytes(
            "\uFEFF: keepalive\r\n" +
            "event: metric\n" +
            "id: 1\n" +
            "retry: 1000\n" +
            "data: {\"cpu_count\":2.0,\"cpu_used_pct\":12.5,\"mem_total_mib\":1024.0,\"mem_used_mib\":256.0,\"timestamp\":1000,\"note\":\"");
        var tail = Encoding.UTF8.GetBytes(
            "\",\"future_field\":{\"nested\":true}}\n\n" +
            "{\"error\":\"transient sampler failure\"}\n" +
            "{\"cpu_count\":4,\"cpu_used_pct\":50.0,\"mem_total_mib\":2048.0,\"mem_used_mib\":512.0,\"timestamp\":2000,\"extra\":42,\"cpu_nr_throttled\":4,\"cpu_throttled_usec\":2096,\"workload_cpu_nr_throttled\":8,\"workload_cpu_throttled_usec\":16000}\n" +
            "data: {\n" +
            "data: \"cpu_count\": 8.0, \"cpu_used_pct\": 75.0,\n" +
            "data: \"mem_total_mib\": 4096.0, \"mem_used_mib\": 1024.0, \"timestamp\": 3000\n" +
            "data: }\n\n");

        var chunk1 = head.Concat(utf8Note.Take(5)).ToArray();
        var chunk2 = utf8Note.Skip(5).Concat(tail).ToArray();
        using var stream = new ChunkedTestStream(new[] { chunk1, chunk2 }, hangAfterChunks: false);

        HttpRequestMessage? capturedRequest = null;
        var handler = new StubHttpMessageHandler((req, _) =>
        {
            capturedRequest = req;
            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StreamContent(stream)
            });
        });

        IExecdMetrics adapter = CreateAdapter(handler);
        var got = new List<SandboxMetrics>();

        await foreach (var metric in adapter.WatchMetricsAsync())
        {
            got.Add(metric);
        }

        capturedRequest.Should().NotBeNull();
        capturedRequest!.Method.Should().Be(HttpMethod.Get);
        capturedRequest.RequestUri!.ToString().Should().Be("http://execd.local/metrics/watch");
        capturedRequest.Headers.Accept.Select(h => h.MediaType).Should().Contain("text/event-stream");
        capturedRequest.Headers.GetValues("X-EXECD-ACCESS-TOKEN").Should().ContainSingle().Which.Should().Be("tok-cs");

        stream.Disposed.Should().BeTrue();
        got.Should().HaveCount(3);
        got[0].CpuCount.Should().Be(2);
        got[0].CpuUsedPercentage.Should().Be(12.5);
        got[0].MemoryTotalMiB.Should().Be(1024.0);
        got[0].MemoryUsedMiB.Should().Be(256.0);
        got[0].Timestamp.Should().Be(1000L);

        got[1].CpuCount.Should().Be(4);
        got[1].Timestamp.Should().Be(2000L);
        got[1].CpuNrThrottled.Should().Be(4L);
        got[1].CpuThrottledUsec.Should().Be(2096L);
        got[1].WorkloadCpuNrThrottled.Should().Be(8L);
        got[1].WorkloadCpuThrottledUsec.Should().Be(16000L);
        got[0].CpuNrThrottled.Should().BeNull();

        got[2].CpuCount.Should().Be(8);
        got[2].Timestamp.Should().Be(3000L);
    }

    [Fact]
    public async Task WatchMetricsAsync_DisposesStreamImmediately_OnEarlyBreak()
    {
        var firstSample = Encoding.UTF8.GetBytes(
            "{\"cpu_count\":2,\"cpu_used_pct\":10.0,\"mem_total_mib\":1024.0,\"mem_used_mib\":128.0,\"timestamp\":1}\n");
        using var stream = new ChunkedTestStream(new[] { firstSample }, hangAfterChunks: true);

        var handler = new StubHttpMessageHandler((_, _) =>
            Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StreamContent(stream)
            }));

        var adapter = CreateAdapter(handler);
        var seen = new List<long>();

        await foreach (var metric in adapter.WatchMetricsAsync())
        {
            seen.Add(metric.Timestamp);
            break;
        }

        seen.Should().Equal(1L);
        stream.Disposed.Should().BeTrue();
    }

    [Fact]
    public async Task WatchMetricsAsync_DisposesStreamAndThrowsOperationCanceled_OnMidStreamCancel()
    {
        var firstSample = Encoding.UTF8.GetBytes(
            "{\"cpu_count\":2,\"cpu_used_pct\":10.0,\"mem_total_mib\":1024.0,\"mem_used_mib\":128.0,\"timestamp\":1}\n");
        using var stream = new ChunkedTestStream(new[] { firstSample }, hangAfterChunks: true);

        var handler = new StubHttpMessageHandler((_, _) =>
            Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StreamContent(stream)
            }));

        var adapter = CreateAdapter(handler);
        using var cts = new CancellationTokenSource();
        var seen = new List<long>();

        var act = async () =>
        {
            await foreach (var metric in adapter.WatchMetricsAsync(cts.Token))
            {
                seen.Add(metric.Timestamp);
                cts.CancelAfter(25);
            }
        };

        await act.Should().ThrowAsync<OperationCanceledException>();
        seen.Should().Equal(1L);
        stream.Disposed.Should().BeTrue();
    }

    [Theory]
    [InlineData(HttpStatusCode.Unauthorized)]
    [InlineData(HttpStatusCode.InternalServerError)]
    public async Task WatchMetricsAsync_ThrowsSandboxApiException_OnHttpError(HttpStatusCode statusCode)
    {
        var handler = new StubHttpMessageHandler((_, _) =>
        {
            var resp = new HttpResponseMessage(statusCode)
            {
                Content = new StringContent(
                    "{\"code\":\"RUNTIME_ERROR\",\"message\":\"metrics unavailable\"}",
                    Encoding.UTF8,
                    "application/json")
            };
            resp.Headers.TryAddWithoutValidation(Constants.RequestIdHeader, "req-cs-1");
            return Task.FromResult(resp);
        });

        var adapter = CreateAdapter(handler);

        var act = async () =>
        {
            await foreach (var _ in adapter.WatchMetricsAsync())
            {
            }
        };

        var ex = await act.Should().ThrowAsync<SandboxApiException>();
        ex.Which.StatusCode.Should().Be((int)statusCode);
        ex.Which.RequestId.Should().Be("req-cs-1");
        ex.Which.Error.Code.Should().Be("RUNTIME_ERROR");
        ex.Which.Message.Should().Be("metrics unavailable");
    }

    [Fact]
    public async Task LegacyMetricsAdapter_ImplementingOnlyGetMetricsAsync_RemainsSourceCompatible()
    {
        IExecdMetrics legacy = new LegacyMetricsAdapter();

        var snapshot = await legacy.GetMetricsAsync();
        int legacyCount = snapshot.CpuCount;
        legacyCount.Should().Be(2);
        snapshot.CpuCores.Should().Be(2.0);

        Action act = () => legacy.WatchMetricsAsync();
        act.Should().Throw<NotSupportedException>();
    }

    [Fact]
    public async Task GetMetricsAsync_PreservesFractionalCpuCoresAndIntegralCpuCount()
    {
        var handler = new StubHttpMessageHandler((_, _) =>
            Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(
                    "{\"cpu_count\":0.5,\"cpu_used_pct\":25.0,\"mem_total_mib\":512.0,\"mem_used_mib\":128.0,\"timestamp\":900}",
                    Encoding.UTF8,
                    "application/json")
            }));

        var snapshot = await CreateAdapter(handler).GetMetricsAsync();
        int legacyCount = snapshot.CpuCount;
        legacyCount.Should().Be(0);
        snapshot.CpuCores.Should().Be(0.5);
        snapshot.CpuUsedPercentage.Should().Be(25.0);
        snapshot.Timestamp.Should().Be(900L);
    }

    [Fact]
    public async Task WatchMetricsAsync_BuffersMultilineSseWithUnknownFieldsAndFractionalCpuCores()
    {
        var payload = Encoding.UTF8.GetBytes(
            "data: {\n" +
            "custom: proxy-metadata\n" +
            "x-trace: {\"hop\": 1}\n" +
            ": mid-event comment\n" +
            "unknown_flag\n" +
            "data:   \"cpu_used_pct\": 12.5, \"mem_total_mib\": 1024.0, \"mem_used_mib\": 256.0,\n" +
            "data:   \"timestamp\": 4000, \"cpu_count\":\n" +
            "event: metric\n" +
            "data:   0.5\n" +
            "data: }\n\n" +
            "data: {\n" +
            "data:   \"cpu_count\": 1.5, \"cpu_used_pct\": 50.0, \"mem_total_mib\": 2048.0,\n" +
            "data:   \"mem_used_mib\": 512.0, \"timestamp\": 5000, \"future_field\":\n" +
            "data:   {\"nested\": true}\n" +
            "data: }");
        using var stream = new ChunkedTestStream(new[] { payload }, hangAfterChunks: false);
        var handler = new StubHttpMessageHandler((_, _) =>
            Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK) { Content = new StreamContent(stream) }));

        IExecdMetrics adapter = CreateAdapter(handler);
        var got = new List<SandboxMetrics>();
        await foreach (var metric in adapter.WatchMetricsAsync())
        {
            got.Add(metric);
        }

        got.Should().HaveCount(2);
        int firstIntCount = got[0].CpuCount;
        firstIntCount.Should().Be(0);
        got[0].CpuCores.Should().Be(0.5);
        got[0].CpuUsedPercentage.Should().Be(12.5);
        got[0].MemoryTotalMiB.Should().Be(1024.0);
        got[0].MemoryUsedMiB.Should().Be(256.0);
        got[0].Timestamp.Should().Be(4000L);

        int secondIntCount = got[1].CpuCount;
        secondIntCount.Should().Be(1);
        got[1].CpuCores.Should().Be(1.5);
        got[1].CpuUsedPercentage.Should().Be(50.0);
        got[1].MemoryTotalMiB.Should().Be(2048.0);
        got[1].MemoryUsedMiB.Should().Be(512.0);
        got[1].Timestamp.Should().Be(5000L);
    }

    private sealed class LegacyMetricsAdapter : IExecdMetrics
    {
        public Task<SandboxMetrics> GetMetricsAsync(CancellationToken cancellationToken = default) =>
            Task.FromResult(new SandboxMetrics { CpuCount = 2, Timestamp = 123L });
    }

    private static MetricsAdapter CreateAdapter(HttpMessageHandler httpHandler)
    {
        const string baseUrl = "http://execd.local";
        var headers = new Dictionary<string, string> { ["X-EXECD-ACCESS-TOKEN"] = "tok-cs" };
        var client = new HttpClientWrapper(new HttpClient(httpHandler), baseUrl, headers);
        var sseHttpClient = new HttpClient(httpHandler);
        var logger = NullLoggerFactory.Instance.CreateLogger("MetricsAdapterTests");
        return new MetricsAdapter(client, sseHttpClient, baseUrl, headers, logger);
    }

    private sealed class StubHttpMessageHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> _handler;

        public StubHttpMessageHandler(Func<HttpRequestMessage, CancellationToken, Task<HttpResponseMessage>> handler)
        {
            _handler = handler;
        }

        protected override Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken) => _handler(request, cancellationToken);
    }

    private sealed class ChunkedTestStream : Stream
    {
        private readonly Queue<byte[]> _chunks;
        private readonly bool _hangAfterChunks;
        private readonly TaskCompletionSource<int> _disposedTcs = new(TaskCreationOptions.RunContinuationsAsynchronously);
        private byte[]? _current;
        private int _offset;

        public ChunkedTestStream(IEnumerable<byte[]> chunks, bool hangAfterChunks)
        {
            _chunks = new Queue<byte[]>(chunks);
            _hangAfterChunks = hangAfterChunks;
        }

        public bool Disposed { get; private set; }

        public override bool CanRead => true;
        public override bool CanSeek => false;
        public override bool CanWrite => false;
        public override long Length => throw new NotSupportedException();
        public override long Position
        {
            get => throw new NotSupportedException();
            set => throw new NotSupportedException();
        }

        public override async Task<int> ReadAsync(byte[] buffer, int offset, int count, CancellationToken cancellationToken)
        {
            if (Disposed)
            {
                throw new ObjectDisposedException(nameof(ChunkedTestStream));
            }

            cancellationToken.ThrowIfCancellationRequested();

            while (_current == null || _offset >= _current.Length)
            {
                if (_chunks.Count == 0)
                {
                    if (!_hangAfterChunks)
                    {
                        return 0;
                    }

                    using var reg = cancellationToken.Register(() => _disposedTcs.TrySetCanceled(cancellationToken));
                    await _disposedTcs.Task.ConfigureAwait(false);
                    throw new ObjectDisposedException(nameof(ChunkedTestStream));
                }

                _current = _chunks.Dequeue();
                _offset = 0;
            }

            var toCopy = Math.Min(count, _current.Length - _offset);
            Buffer.BlockCopy(_current, _offset, buffer, offset, toCopy);
            _offset += toCopy;
            return toCopy;
        }

        public override int Read(byte[] buffer, int offset, int count) =>
            ReadAsync(buffer, offset, count, CancellationToken.None).GetAwaiter().GetResult();

        public override void Flush()
        {
        }

        public override long Seek(long offset, SeekOrigin origin) => throw new NotSupportedException();
        public override void SetLength(long value) => throw new NotSupportedException();
        public override void Write(byte[] buffer, int offset, int count) => throw new NotSupportedException();

        protected override void Dispose(bool disposing)
        {
            if (!Disposed)
            {
                Disposed = true;
                _disposedTcs.TrySetResult(0);
            }

            base.Dispose(disposing);
        }
    }
}
