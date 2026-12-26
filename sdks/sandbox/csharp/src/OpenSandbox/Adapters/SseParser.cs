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

        await foreach (var payload in ReadPayloadsAsync(response, cancellationToken).ConfigureAwait(false))
        {
            var parsed = TryParseJson<T>(payload);
            if (parsed != null)
            {
                yield return parsed;
                continue;
            }

            // Permissive recovery for non-blank-delimited streams where an unclosed malformed
            // `data:` line buffered valid single-line JSON events behind it until the next
            // blank line or EOF. FilesystemWatchReader consumes ReadPayloadsAsync directly
            // and keeps strict decoding.
            if (payload.IndexOf('\n') >= 0)
            {
                foreach (var candidate in payload.Split('\n'))
                {
                    if (string.IsNullOrWhiteSpace(candidate))
                    {
                        continue;
                    }
                    var recovered = TryParseJson<T>(candidate);
                    if (recovered != null)
                    {
                        yield return recovered;
                    }
                }
            }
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
    /// Reads one JSON event payload per SSE or NDJSON event. Complete single-line
    /// <c>data:</c> objects and bare NDJSON lines are yielded immediately; a
    /// <c>data:</c> line that opens an unclosed JSON object buffers subsequent
    /// <c>data:</c> lines and yields them joined with <c>\n</c> at the next blank
    /// line, bare line, or EOF. Comments and other SSE fields are skipped without
    /// terminating an in-progress multi-line event.
    /// </summary>
    public static async IAsyncEnumerable<string> ReadPayloadsAsync(
        HttpResponseMessage response,
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        var dataLines = new List<string>();

        await foreach (var line in ReadLinesAsync(response, cancellationToken).ConfigureAwait(false))
        {
            var trimmedLine = line.Trim();

            if (string.IsNullOrEmpty(trimmedLine))
            {
                var flushed = FlushDataPayload(dataLines);
                if (flushed != null)
                    yield return flushed;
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
                if (dataLines.Count > 0 || OpensUnclosedObject(dataValue))
                {
                    dataLines.Add(dataValue);
                    continue;
                }

                if (!string.IsNullOrWhiteSpace(dataValue))
                    yield return dataValue;
                continue;
            }

            var pending = FlushDataPayload(dataLines);
            if (pending != null)
                yield return pending;

            yield return trimmedLine;
        }

        var trailing = FlushDataPayload(dataLines);
        if (trailing != null)
            yield return trailing;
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

    /// <summary>
    /// Whether a <c>data:</c> value opens a JSON object and leaves its brackets open,
    /// so its event continues on later <c>data:</c> lines. Brackets inside strings are
    /// ignored, and returning to depth 0 stops early so malformed closed objects such as
    /// <c>{"type":]}</c> or <c>{"a":1} {</c> are not buffered across later events.
    /// </summary>
    internal static bool OpensUnclosedObject(string data)
    {
        var start = 0;
        while (start < data.Length && char.IsWhiteSpace(data[start]))
        {
            start++;
        }

        if (start >= data.Length || data[start] != '{')
        {
            return false;
        }

        var depth = 0;
        var inString = false;
        var escaped = false;
        for (var i = start; i < data.Length; i++)
        {
            var ch = data[i];
            if (escaped)
            {
                escaped = false;
            }
            else if (inString)
            {
                if (ch == '\\')
                {
                    escaped = true;
                }
                else if (ch == '"')
                {
                    inString = false;
                }
            }
            else if (ch == '"')
            {
                inString = true;
            }
            else if (ch is '{' or '[')
            {
                depth++;
            }
            else if (ch is '}' or ']')
            {
                depth--;
                if (depth <= 0)
                {
                    return false;
                }
            }
        }

        return depth > 0;
    }

    private static string? FlushDataPayload(List<string> dataLines)
    {
        if (dataLines.Count == 0)
        {
            return null;
        }

        var joined = string.Join("\n", dataLines);
        dataLines.Clear();
        return string.IsNullOrWhiteSpace(joined) ? null : joined;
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
