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
using OpenSandbox.Core;
using OpenSandbox.Internal;

namespace OpenSandbox.Adapters;

/// <summary>
/// Parser for Server-Sent Events (SSE) streams.
/// Supports both standard SSE frames (data: {...}) and newline-delimited JSON.
/// </summary>
internal static class SseParser
{
    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        PropertyNameCaseInsensitive = true
    };

    /// <summary>
    /// Parses an SSE-like stream that may be either:
    /// - standard SSE frames (data: {...}\n\n)
    /// - newline-delimited JSON (one JSON object per line)
    /// </summary>
    /// <typeparam name="T">The type to deserialize each event to.</typeparam>
    /// <param name="response">The HTTP response to parse.</param>
    /// <param name="fallbackErrorMessage">Error message to use if parsing fails.</param>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>An async enumerable of parsed events.</returns>
    public static async IAsyncEnumerable<T> ParseJsonEventStreamAsync<T>(
        HttpResponseMessage response,
        string? fallbackErrorMessage = null,
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        await EnsureSuccessAsync(response, fallbackErrorMessage, cancellationToken).ConfigureAwait(false);

        var dataLines = new List<string>();

        await foreach (var line in ReadLinesAsync(response, cancellationToken).ConfigureAwait(false))
        {
            var trimmedLine = line.Trim();

            if (string.IsNullOrEmpty(trimmedLine))
            {
                foreach (var flushed in FlushDataLines<T>(dataLines))
                {
                    yield return flushed;
                }
                continue;
            }

            // Skip SSE comments without terminating an in-progress multi-line event.
            if (trimmedLine.StartsWith(":", StringComparison.Ordinal))
                continue;

            // Skip SSE metadata lines without terminating an in-progress multi-line event.
            if (IsSseMetadataField(trimmedLine))
                continue;

            if (TryExtractSseDataLine(line, trimmedLine, out var dataValue))
            {
                // Fast-path complete single-line JSON `data: {...}` frames so live streams
                // without trailing blank lines dispatch immediately while multi-line `data:`
                // fragments buffer until the event boundary (blank line or EOF).
                if (dataLines.Count == 0 && !string.IsNullOrWhiteSpace(dataValue))
                {
                    var immediate = TryParseJson<T>(dataValue);
                    if (immediate != null)
                    {
                        yield return immediate;
                        continue;
                    }
                }

                dataLines.Add(dataValue);
                continue;
            }

            foreach (var flushed in FlushDataLines<T>(dataLines))
            {
                yield return flushed;
            }

            var parsedEvent = TryParseJson<T>(trimmedLine);
            if (parsedEvent != null)
            {
                yield return parsedEvent;
            }
        }

        foreach (var flushed in FlushDataLines<T>(dataLines))
        {
            yield return flushed;
        }
    }

    /// <summary>
    /// Throws a <see cref="SandboxApiException"/> built from the error body when the
    /// stream request was refused. The body is read with the caller token: stream
    /// responses come back once their headers arrive, so a stalled error body must
    /// stay cancellable.
    /// </summary>
    public static async Task EnsureSuccessAsync(
        HttpResponseMessage response,
        string? fallbackErrorMessage,
        CancellationToken cancellationToken)
    {
        if (response.IsSuccessStatusCode)
            return;

        var text = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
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
                var dict = JsonSerializer.Deserialize<Dictionary<string, JsonElement>>(text, JsonOptions);
                if (dict != null)
                {
                    parsed = dict;
                    if (dict.TryGetValue("message", out var msg) && msg.ValueKind == JsonValueKind.String)
                        errorMessage = msg.GetString();
                    if (dict.TryGetValue("error", out var err) && err.ValueKind == JsonValueKind.Object)
                    {
                        if (err.TryGetProperty("message", out var errMsg) && errMsg.ValueKind == JsonValueKind.String)
                            errorMessage ??= errMsg.GetString();
                        if (err.TryGetProperty("code", out var errCode) && errCode.ValueKind == JsonValueKind.String)
                            errorCode = errCode.GetString();
                    }
                    if (dict.TryGetValue("code", out var code) && code.ValueKind == JsonValueKind.String)
                        errorCode ??= code.GetString();
                }
            }
            catch
            {
                // Ignore JSON parse errors
            }
        }

        var message = errorMessage ?? $"{fallbackErrorMessage ?? $"Stream request failed (status={(int)response.StatusCode})"}" +
            (string.IsNullOrEmpty(text) ? string.Empty : $": {text}");
        var sandboxErrorCode = errorCode ?? SandboxErrorCodes.UnexpectedResponse;

        throw new SandboxApiException(
            message: message,
            statusCode: (int)response.StatusCode,
            requestId: requestId,
            rawBody: parsed ?? text,
            error: new SandboxError(sandboxErrorCode, errorMessage ?? message));
    }

    /// <summary>
    /// Reads the JSON payload of each line: the text after <c>data:</c> in SSE
    /// frames, or the whole line in newline-delimited JSON. Comments, other SSE
    /// fields and blank lines are skipped.
    /// </summary>
    public static async IAsyncEnumerable<string> ReadPayloadsAsync(
        HttpResponseMessage response,
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        await foreach (var line in ReadLinesAsync(response, cancellationToken).ConfigureAwait(false))
        {
            var trimmedLine = line.Trim();
            if (string.IsNullOrEmpty(trimmedLine) ||
                trimmedLine.StartsWith(":", StringComparison.Ordinal) ||
                IsSseMetadataField(trimmedLine))
                continue;

            var payload = TryExtractSseDataLine(line, trimmedLine, out var dataValue)
                ? dataValue.Trim()
                : trimmedLine;
            if (payload.Length > 0)
                yield return payload;
        }
    }

    private static async IAsyncEnumerable<string> ReadLinesAsync(
        HttpResponseMessage response,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        using var stream = await response.Content.ReadAsStreamAsync().ConfigureAwait(false);
        using var reader = new StreamReader(stream, Encoding.UTF8);
#if !NET7_0_OR_GREATER
        using var registration = cancellationToken.Register(stream.Dispose);
#endif

        while (true)
        {
            cancellationToken.ThrowIfCancellationRequested();

            string? line;
#if NET7_0_OR_GREATER
            line = await reader.ReadLineAsync(cancellationToken).ConfigureAwait(false);
#else
            try
            {
                line = await reader.ReadLineAsync().ConfigureAwait(false);
            }
            catch (Exception) when (cancellationToken.IsCancellationRequested)
            {
                throw new OperationCanceledException(cancellationToken);
            }
#endif
            if (line == null)
                yield break;

            yield return line;
        }
    }

    private static bool IsSseMetadataField(string trimmedLine)
    {
        return trimmedLine.StartsWith("event:", StringComparison.OrdinalIgnoreCase) ||
               trimmedLine.StartsWith("id:", StringComparison.OrdinalIgnoreCase) ||
               trimmedLine.StartsWith("retry:", StringComparison.OrdinalIgnoreCase) ||
               trimmedLine.Equals("event", StringComparison.OrdinalIgnoreCase) ||
               trimmedLine.Equals("id", StringComparison.OrdinalIgnoreCase) ||
               trimmedLine.Equals("retry", StringComparison.OrdinalIgnoreCase);
    }

    private static bool TryExtractSseDataLine(string rawLine, string trimmedLine, out string value)
    {
        if (trimmedLine.Equals("data", StringComparison.OrdinalIgnoreCase))
        {
            value = string.Empty;
            return true;
        }

        var trimmedStart = rawLine.TrimStart();
        if (trimmedStart.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
        {
            var payload = trimmedStart.Substring(5);
            if (payload.Length > 0 && payload[0] == ' ')
            {
                payload = payload.Substring(1);
            }
            value = payload;
            return true;
        }

        value = string.Empty;
        return false;
    }

    private static IEnumerable<T> FlushDataLines<T>(List<string> dataLines)
    {
        if (dataLines.Count == 0)
        {
            yield break;
        }

        var joined = string.Join("\n", dataLines);
        if (!string.IsNullOrWhiteSpace(joined))
        {
            var parsedJoined = TryParseJson<T>(joined);
            if (parsedJoined != null)
            {
                dataLines.Clear();
                yield return parsedJoined;
                yield break;
            }
        }

        // Fallback for non-blank-delimited streams containing malformed lines followed by valid JSON lines.
        foreach (var candidate in dataLines)
        {
            if (string.IsNullOrWhiteSpace(candidate))
            {
                continue;
            }
            var parsedCandidate = TryParseJson<T>(candidate);
            if (parsedCandidate != null)
            {
                yield return parsedCandidate;
            }
        }

        dataLines.Clear();
    }

    private static T? TryParseJson<T>(string json)
    {
        try
        {
            return JsonSerializer.Deserialize<T>(json, JsonOptions);
        }
        catch
        {
            return default;
        }
    }
}
