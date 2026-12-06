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

using System.Runtime.CompilerServices;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Abstractions;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter for the execd metrics service.
/// </summary>
internal sealed class MetricsAdapter : IExecdStreamingMetrics
{
    private static readonly JsonSerializerOptions StreamJsonOptions = new()
    {
        PropertyNameCaseInsensitive = true
    };

    private readonly HttpClientWrapper _client;
    private readonly HttpClient? _sseHttpClient;
    private readonly string _baseUrl;
    private readonly IReadOnlyDictionary<string, string> _headers;
    private readonly ILogger _logger;

    public MetricsAdapter(
        HttpClientWrapper client,
        HttpClient? sseHttpClient = null,
        string? baseUrl = null,
        IReadOnlyDictionary<string, string>? headers = null,
        ILogger? logger = null)
    {
        _client = client ?? throw new ArgumentNullException(nameof(client));
        _sseHttpClient = sseHttpClient;
        _baseUrl = (baseUrl ?? client.BaseUrl).TrimEnd('/');
        _headers = headers ?? new Dictionary<string, string>();
        _logger = logger ?? NullLogger.Instance;
    }

    public async Task<SandboxMetrics> GetMetricsAsync(CancellationToken cancellationToken = default)
    {
        var metrics = await _client.GetAsync<Metrics>("/metrics", cancellationToken: cancellationToken).ConfigureAwait(false);
        return NormalizeMetrics(metrics);
    }

    public async IAsyncEnumerable<SandboxMetrics> WatchMetricsAsync(
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        cancellationToken.ThrowIfCancellationRequested();

        using var request = new HttpRequestMessage(HttpMethod.Get, $"{_baseUrl}/metrics/watch");
        request.Headers.Accept.Add(new System.Net.Http.Headers.MediaTypeWithQualityHeaderValue("text/event-stream"));
        request.Headers.CacheControl = new System.Net.Http.Headers.CacheControlHeaderValue { NoCache = true };

        foreach (var header in _headers)
        {
            request.Headers.TryAddWithoutValidation(header.Key, header.Value);
        }

        using var response = _sseHttpClient != null
            ? await _sseHttpClient.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, cancellationToken).ConfigureAwait(false)
            : await _client.SendAsync(request, cancellationToken).ConfigureAwait(false);

        using var cancelRegistration = cancellationToken.Register(response.Dispose);

        if (!response.IsSuccessStatusCode)
        {
            var errorText = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
            throw CreateStreamApiException(response, errorText);
        }

        using var stream = await OpenResponseStreamAsync(response, cancellationToken).ConfigureAwait(false);
        using var reader = new StreamReader(stream, Encoding.UTF8, detectEncodingFromByteOrderMarks: true);

        var firstLine = true;
        var dataLines = new List<string>();

        while (true)
        {
            var rawLine = await ReadNextLineAsync(reader, cancellationToken).ConfigureAwait(false);
            if (rawLine == null)
            {
                var flushed = FlushDataLines(dataLines);
                if (flushed != null)
                {
                    yield return flushed;
                }
                break;
            }

            if (firstLine)
            {
                if (rawLine.Length > 0 && rawLine[0] == '\uFEFF')
                {
                    rawLine = rawLine.Substring(1);
                }
                firstLine = false;
            }

            var metric = ConsumeLine(rawLine, dataLines);
            if (metric != null)
            {
                yield return metric;
            }
        }
    }

    private static async Task<Stream> OpenResponseStreamAsync(
        HttpResponseMessage response,
        CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        try
        {
            return await response.Content.ReadAsStreamAsync().ConfigureAwait(false);
        }
        catch (Exception) when (cancellationToken.IsCancellationRequested)
        {
            throw new OperationCanceledException(cancellationToken);
        }
    }

    private static async Task<string?> ReadNextLineAsync(
        StreamReader reader,
        CancellationToken cancellationToken)
    {
        cancellationToken.ThrowIfCancellationRequested();
        try
        {
#if NET7_0_OR_GREATER
            return await reader.ReadLineAsync(cancellationToken).ConfigureAwait(false);
#else
            return await reader.ReadLineAsync().ConfigureAwait(false);
#endif
        }
        catch (Exception) when (cancellationToken.IsCancellationRequested)
        {
            throw new OperationCanceledException(cancellationToken);
        }
    }

    private SandboxMetrics? ConsumeLine(string rawLine, List<string> dataLines)
    {
        var trimmed = rawLine.Trim();
        if (trimmed.Length == 0)
        {
            return FlushDataLines(dataLines);
        }

        if (trimmed.StartsWith(":", StringComparison.Ordinal) ||
            trimmed.StartsWith("event:", StringComparison.OrdinalIgnoreCase) ||
            trimmed.StartsWith("id:", StringComparison.OrdinalIgnoreCase) ||
            trimmed.StartsWith("retry:", StringComparison.OrdinalIgnoreCase))
        {
            return null;
        }

        if (trimmed.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
        {
            var dataPart = trimmed.Substring(5);
            if (dataPart.StartsWith(" ", StringComparison.Ordinal))
            {
                dataPart = dataPart.Substring(1);
            }

            var dataTrimmed = dataPart.Trim();
            if (dataTrimmed.Length == 0)
            {
                return null;
            }

            if (dataLines.Count > 0)
            {
                var combined = string.Join("\n", dataLines) + "\n" + dataPart;
                if (TryDeserializeWirePayload(combined, out var combinedPayload))
                {
                    dataLines.Clear();
                    return ConvertWirePayload(combinedPayload!);
                }

                if (TryDeserializeWirePayload(dataTrimmed, out var singlePayload))
                {
                    dataLines.Clear();
                    return ConvertWirePayload(singlePayload!);
                }

                dataLines.Add(dataPart);
                return null;
            }

            if (TryDeserializeWirePayload(dataTrimmed, out var payload))
            {
                return ConvertWirePayload(payload!);
            }

            if (dataTrimmed.StartsWith("{", StringComparison.Ordinal))
            {
                dataLines.Add(dataPart);
            }
            else
            {
                _logger.LogWarning("Skipping malformed JSON in metrics stream");
            }

            return null;
        }

        dataLines.Clear();
        if (TryDeserializeWirePayload(trimmed, out var ndjsonPayload))
        {
            return ConvertWirePayload(ndjsonPayload!);
        }

        _logger.LogWarning("Skipping malformed JSON in metrics stream");
        return null;
    }

    private SandboxMetrics? FlushDataLines(List<string> dataLines)
    {
        if (dataLines.Count == 0)
        {
            return null;
        }

        var joined = string.Join("\n", dataLines).Trim();
        dataLines.Clear();
        if (joined.Length == 0)
        {
            return null;
        }

        if (TryDeserializeWirePayload(joined, out var payload))
        {
            return ConvertWirePayload(payload!);
        }

        _logger.LogWarning("Skipping malformed multiline JSON in metrics stream");
        return null;
    }

    private static bool TryDeserializeWirePayload(string json, out MetricsWirePayload? payload)
    {
        try
        {
            payload = JsonSerializer.Deserialize<MetricsWirePayload>(json, StreamJsonOptions);
            return payload != null;
        }
        catch
        {
            payload = null;
            return false;
        }
    }

    private SandboxMetrics? ConvertWirePayload(MetricsWirePayload payload)
    {
        if (!string.IsNullOrEmpty(payload.Error))
        {
            _logger.LogWarning("Metrics stream reported transient error: {Error}", payload.Error);
            return null;
        }

        if (!payload.CpuCount.HasValue || !IsFinite(payload.CpuCount.Value) ||
            !payload.CpuUsedPct.HasValue || !IsFinite(payload.CpuUsedPct.Value) ||
            !payload.MemTotalMib.HasValue || !IsFinite(payload.MemTotalMib.Value) ||
            !payload.MemUsedMib.HasValue || !IsFinite(payload.MemUsedMib.Value) ||
            !payload.Timestamp.HasValue)
        {
            _logger.LogWarning("Skipping incomplete or non-numeric metrics payload");
            return null;
        }

        return new SandboxMetrics
        {
            CpuCount = (int)payload.CpuCount.Value,
            CpuUsedPercentage = payload.CpuUsedPct.Value,
            MemoryTotalMiB = payload.MemTotalMib.Value,
            MemoryUsedMiB = payload.MemUsedMib.Value,
            Timestamp = payload.Timestamp.Value
        };
    }

    private static bool IsFinite(double value) => !double.IsNaN(value) && !double.IsInfinity(value);

    private static SandboxApiException CreateStreamApiException(HttpResponseMessage response, string text)
    {
        var requestId = response.Headers.TryGetValues(Constants.RequestIdHeader, out var values)
            ? values.FirstOrDefault()
            : null;

        object? parsed = null;
        string? errorMessage = null;
        string? errorCode = null;

        if (!string.IsNullOrEmpty(text))
        {
            try
            {
                var dict = JsonSerializer.Deserialize<Dictionary<string, JsonElement>>(text, StreamJsonOptions);
                if (dict != null)
                {
                    parsed = dict;
                    if (dict.TryGetValue("message", out var msg) && msg.ValueKind == JsonValueKind.String)
                    {
                        errorMessage = msg.GetString();
                    }

                    if (dict.TryGetValue("code", out var code) && code.ValueKind == JsonValueKind.String)
                    {
                        errorCode = code.GetString();
                    }
                }
            }
            catch
            {
                // Fallback to raw text
            }
        }

        var message = errorMessage ?? $"Watch execd metrics failed (status={(int)response.StatusCode})" +
            (string.IsNullOrEmpty(text) ? string.Empty : $": {text}");
        var sandboxErrorCode = errorCode ?? SandboxErrorCodes.UnexpectedResponse;

        return new SandboxApiException(
            message: message,
            statusCode: (int)response.StatusCode,
            requestId: requestId,
            rawBody: parsed ?? text,
            error: new SandboxError(sandboxErrorCode, errorMessage ?? message));
    }

    private static SandboxMetrics NormalizeMetrics(Metrics m)
    {
        return new SandboxMetrics
        {
            CpuCount = m.CpuCount ?? 0,
            CpuUsedPercentage = m.CpuUsedPct ?? 0,
            MemoryTotalMiB = m.MemTotalMib ?? 0,
            MemoryUsedMiB = m.MemUsedMib ?? 0,
            Timestamp = m.Timestamp ?? 0
        };
    }

    private sealed class MetricsWirePayload
    {
        [JsonPropertyName("cpu_count")]
        public double? CpuCount { get; set; }

        [JsonPropertyName("cpu_used_pct")]
        public double? CpuUsedPct { get; set; }

        [JsonPropertyName("mem_total_mib")]
        public double? MemTotalMib { get; set; }

        [JsonPropertyName("mem_used_mib")]
        public double? MemUsedMib { get; set; }

        [JsonPropertyName("timestamp")]
        public long? Timestamp { get; set; }

        [JsonPropertyName("error")]
        public string? Error { get; set; }
    }
}
