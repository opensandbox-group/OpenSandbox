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

using System.Globalization;
using System.Net.Http.Headers;
using System.Runtime.CompilerServices;
using System.Text;
using System.Text.Json;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter for the execd filesystem service.
/// </summary>
internal sealed class FilesystemAdapter : IIdentitySandboxFiles, IDownloadSandboxFiles, IWatchSandboxFiles
{
    internal const uint MaxIdentityId = uint.MaxValue - 1;
    private readonly HttpClientWrapper _client;
    private readonly HttpClient? _sseHttpClient;
    private readonly string _baseUrl;
    private readonly string _identityBaseUrl;
    private readonly IReadOnlyDictionary<string, string> _headers;

    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase,
        PropertyNameCaseInsensitive = true,
        DefaultIgnoreCondition = System.Text.Json.Serialization.JsonIgnoreCondition.WhenWritingNull
    };

    public FilesystemAdapter(
        HttpClientWrapper client,
        string baseUrl,
        IReadOnlyDictionary<string, string> headers,
        string? identityBaseUrl = null,
        HttpClient? sseHttpClient = null)
    {
        _client = client ?? throw new ArgumentNullException(nameof(client));
        _sseHttpClient = sseHttpClient;
        _baseUrl = baseUrl?.TrimEnd('/') ?? throw new ArgumentNullException(nameof(baseUrl));
        _identityBaseUrl = identityBaseUrl?.TrimEnd('/') ?? _baseUrl;
        _headers = headers ?? new Dictionary<string, string>();
    }

    public ISandboxFiles WithIdentity(uint uid, uint gid)
    {
        if (uid > MaxIdentityId)
            throw new ArgumentOutOfRangeException(nameof(uid), $"UID must be between 0 and {MaxIdentityId}.");
        if (gid > MaxIdentityId)
            throw new ArgumentOutOfRangeException(nameof(gid), $"GID must be between 0 and {MaxIdentityId}.");
        var baseUrl = _identityBaseUrl + FormattableString.Invariant($"/v1/filesystem/{uid}/{gid}");
        return new FilesystemAdapter(_client.WithBaseUrl(baseUrl), baseUrl, _headers, _identityBaseUrl, _sseHttpClient);
    }

    public async Task<IReadOnlyDictionary<string, SandboxFileInfo>> GetFileInfoAsync(
        IEnumerable<string> paths,
        CancellationToken cancellationToken = default,
        GetFileInfoOptions? options = null)
    {
        var pathWithQuery = BuildRepeatedPathQuery("/files/info", "path", paths);
        var extraParams = new List<string>();
        if (options?.Literal == true)
        {
            extraParams.Add("literal=true");
        }
        if (options?.Follow == true)
        {
            extraParams.Add("follow=true");
        }
        if (extraParams.Count > 0)
        {
            pathWithQuery += pathWithQuery.Contains('?') ? "&" : "?";
            pathWithQuery += string.Join("&", extraParams);
        }
        var response = await _client.GetAsync<JsonElement>(pathWithQuery, cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseFilesInfoResponse(response);
    }

    public async Task<IReadOnlyList<SandboxFileInfo>> SearchAsync(
        SearchEntry entry,
        CancellationToken cancellationToken = default)
    {
        var queryParams = new Dictionary<string, string?>
        {
            ["path"] = entry.Path,
            ["pattern"] = entry.Pattern
        };

        var response = await _client.GetAsync<JsonElement>("/files/search", queryParams, cancellationToken).ConfigureAwait(false);
        return ParseSearchFilesResponse(response);
    }

    public async Task CreateDirectoriesAsync(
        IEnumerable<CreateDirectoryEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var body = entries.ToDictionary(
            e => e.Path,
            e => new Permission
            {
                Mode = e.Mode ?? 755,
                Owner = e.Owner,
                Group = e.Group
            });

        await _client.PostAsync("/directories", body, cancellationToken).ConfigureAwait(false);
    }

    public async Task DeleteDirectoriesAsync(
        IEnumerable<string> paths,
        CancellationToken cancellationToken = default)
    {
        var pathWithQuery = BuildRepeatedPathQuery("/directories", "path", paths);
        await _client.DeleteAsync(pathWithQuery, cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task<IReadOnlyList<SandboxFileInfo>> ListDirectoryAsync(
        string path,
        int? depth = null,
        CancellationToken cancellationToken = default)
    {
        var queryParams = new Dictionary<string, string?>
        {
            ["path"] = path
        };
        if (depth.HasValue)
        {
            queryParams["depth"] = depth.Value.ToString();
        }

        var response = await _client.GetAsync<JsonElement>("/directories/list", queryParams, cancellationToken).ConfigureAwait(false);
        return ParseSearchFilesResponse(response);
    }

    public async Task WriteFilesAsync(
        IEnumerable<WriteEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var entryList = entries.ToList();
        if (entryList.Count == 0)
        {
            return;
        }
        var url = $"{_baseUrl}/files/upload";

        using var form = new MultipartFormDataContent();
        foreach (var entry in entryList)
        {
            var fileName = GetFileName(entry.Path);
            var metadata = new FileMetadata
            {
                Path = entry.Path,
                Mode = entry.Mode,
                Owner = entry.Owner,
                Group = entry.Group
            };

            var metadataJson = JsonSerializer.Serialize(metadata, JsonOptions);
            var metadataContent = new StringContent(metadataJson, Encoding.UTF8, "application/json");
            form.Add(metadataContent, "metadata", "metadata");

            var fileContent = CreateFileContent(entry.Data, cancellationToken);
            form.Add(fileContent, "file", fileName);
        }

        using var request = new HttpRequestMessage(HttpMethod.Post, url)
        {
            Content = form
        };

        // A 301, 302 or 303 would resend the upload as a GET without the files, and the target's
        // answer would read as a successful upload.
        ProtectedRedirectHandler.RequireBodyOnRedirect(request);

        foreach (var header in _headers)
        {
            request.Headers.TryAddWithoutValidation(header.Key, header.Value);
        }

        using var response = await _client.SendTransferAsync(request, cancellationToken).ConfigureAwait(false);

        if (!response.IsSuccessStatusCode)
        {
            // The error body is streamed, not buffered: read it with the caller token so a
            // stalled body cannot block the caller past its cancellation.
            var content = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
            var requestId = response.Headers.TryGetValues(Constants.RequestIdHeader, out var values)
                ? values.FirstOrDefault()
                : null;

            throw new SandboxApiException(
                message: $"Upload failed (status={(int)response.StatusCode})",
                statusCode: (int)response.StatusCode,
                requestId: requestId,
                rawBody: content);
        }
    }

    public async Task<string> ReadFileAsync(
        string path,
        ReadFileOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        var bytes = await ReadBytesAsync(path, new ReadBytesOptions { Range = options?.Range, Offset = options?.Offset, Limit = options?.Limit }, cancellationToken).ConfigureAwait(false);
        var encoding = GetEncoding(options?.Encoding ?? "utf-8");
        return encoding.GetString(bytes);
    }

    public async Task<byte[]> ReadBytesAsync(
        string path,
        ReadBytesOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        var response = await ReadBytesDetailedAsync(path, options, cancellationToken).ConfigureAwait(false);
        return response.Body;
    }

    public async Task<ReadBytesResponse<byte[]>> ReadBytesDetailedAsync(
        string path,
        ReadBytesOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        using var response = await _client.SendWithWakeRetryAsync(
            () => BuildDownloadRequest(path, options), cancellationToken, _client.SendTransferAsync).ConfigureAwait(false);
        await _client.EnsureSuccessAsync(response, cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentBytesAsync(response.Content, cancellationToken).ConfigureAwait(false);
        return CreateReadBytesResponse(response, body, options);
    }

    public IAsyncEnumerable<FilesystemEvent> WatchAsync(
        string path,
        WatchOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        // Isolated sessions reuse this adapter without a stream client: they have no watch route.
        if (_sseHttpClient == null)
            throw new NotSupportedException("This filesystem does not support watching.");
        return WatchCoreAsync(_sseHttpClient, path, options, cancellationToken);
    }

    private async IAsyncEnumerable<FilesystemEvent> WatchCoreAsync(
        HttpClient sseHttpClient,
        string path,
        WatchOptions? options,
        [EnumeratorCancellation] CancellationToken cancellationToken)
    {
        var query = new Dictionary<string, string?> { ["path"] = path };
        if (options?.Recursive == true)
            query["recursive"] = "true";
        if (options?.Events is { Count: > 0 } events)
            query["events"] = string.Join(",", events.Select(e => e.ToString().ToLowerInvariant()));
        var url = _client.BuildUrl("/files/watch", query);

        // Nothing is delivered before init, so the open may be replayed while the sandbox wakes.
        using var response = await _client.SendWithWakeRetryAsync(
            () => BuildWatchRequest(url),
            cancellationToken,
            (request, token) => sseHttpClient.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, token)).ConfigureAwait(false);
        await SseParser.EnsureSuccessAsync(response, "Failed to watch directory", cancellationToken).ConfigureAwait(false);

        await foreach (var ev in FilesystemWatchReader.ReadEventsAsync(response, cancellationToken).ConfigureAwait(false))
        {
            yield return ev;
        }
    }

    private HttpRequestMessage BuildWatchRequest(string url)
    {
        var request = new HttpRequestMessage(HttpMethod.Get, url);
        request.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue("text/event-stream"));
        foreach (var header in _headers)
        {
            request.Headers.TryAddWithoutValidation(header.Key, header.Value);
        }

        return request;
    }

    public async IAsyncEnumerable<byte[]> ReadBytesStreamAsync(
        string path,
        ReadBytesOptions? options = null,
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        var response = await ReadBytesStreamDetailedAsync(path, options, cancellationToken).ConfigureAwait(false);
        await using var body = response.Body;
        await foreach (var chunk in body.WithCancellation(cancellationToken).ConfigureAwait(false))
        {
            yield return chunk;
        }
    }

    public async Task<ReadBytesResponse<IAsyncReadBytesStream>> ReadBytesStreamDetailedAsync(
        string path,
        ReadBytesOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        var response = await _client.SendWithWakeRetryAsync(
            () => BuildDownloadRequest(path, options),
            cancellationToken,
            _client.SendTransferAsync).ConfigureAwait(false);

        try
        {
            await _client.EnsureSuccessAsync(response, cancellationToken).ConfigureAwait(false);
        }
        catch
        {
            response.Dispose();
            throw;
        }

        IAsyncReadBytesStream body = new ResponseByteStream(response, cancellationToken);
        return CreateReadBytesResponse(response, body, options);
    }

    private HttpRequestMessage BuildDownloadRequest(string path, ReadBytesOptions? options)
    {
        var url = $"{_baseUrl}/files/download?path={Uri.EscapeDataString(path)}";
        if (options?.Offset != null)
        {
            url += $"&offset={options.Offset.Value}";
        }
        if (options?.Limit != null)
        {
            url += $"&limit={options.Limit.Value}";
        }
        if (options?.Literal == true)
        {
            url += "&literal=true";
        }

        var request = new HttpRequestMessage(HttpMethod.Get, url);
        var range = options?.Range;
        if (!string.IsNullOrEmpty(range))
        {
            request.Headers.TryAddWithoutValidation("Range", range);
        }
        return request;
    }

    private static ReadBytesResponse<T> CreateReadBytesResponse<T>(HttpResponseMessage response, T body, ReadBytesOptions? options)
    {
        var isPartial = (int)response.StatusCode == 206;
        var contentLength = response.Content.Headers.ContentLength ?? -1;
        var lineBased = options?.Offset != null || options?.Limit != null;
        var contentRange = isPartial ? ParseContentRange(GetContentHeader(response, "Content-Range")) : null;
        var encodings = response.Content.Headers.ContentEncoding;
        var encoded = encodings.Any(value => !string.Equals(value, "identity", StringComparison.OrdinalIgnoreCase));
        // HttpClientHandler removes both headers when it transparently decompresses a response.
        var encodingUnknown = isPartial && contentLength < 0 && !encodings.Any();
        return new ReadBytesResponse<T>(
            Body: body,
            StatusCode: (int)response.StatusCode,
            ContentType: GetContentHeader(response, "Content-Type"),
            ContentDisposition: GetContentHeader(response, "Content-Disposition"),
            ContentLength: contentLength,
            TotalSize: encoded || encodingUnknown ? -1 : isPartial ? contentRange?.Total ?? -1 : lineBased ? -1 : contentLength,
            ContentRange: contentRange);
    }

    private static ByteRange? ParseContentRange(string? raw)
    {
        if (string.IsNullOrEmpty(raw))
        {
            return null;
        }

        if (ContentRangeHeaderValue.TryParse(raw, out var range) &&
            string.Equals(range.Unit, "bytes", StringComparison.OrdinalIgnoreCase) && range.HasRange)
        {
            return new ByteRange(range.From!.Value, range.To!.Value, range.Length ?? -1, raw!);
        }
        return new ByteRange(-1, -1, -1, raw!);
    }

    private static string? GetContentHeader(HttpResponseMessage response, string name)
    {
        return response.Content.Headers.TryGetValues(name, out var values)
            ? values.FirstOrDefault()
            : null;
    }

    private sealed class ResponseByteStream : IAsyncReadBytesStream
    {
        private readonly HttpResponseMessage _response;
        private readonly CancellationToken _requestCancellationToken;
        private int _enumerated;
        private int _disposed;

        public ResponseByteStream(
            HttpResponseMessage response,
            CancellationToken requestCancellationToken)
        {
            _response = response;
            _requestCancellationToken = requestCancellationToken;
        }

        public IAsyncEnumerator<byte[]> GetAsyncEnumerator(CancellationToken cancellationToken = default)
        {
            if (Interlocked.Exchange(ref _enumerated, 1) != 0)
            {
                throw new InvalidOperationException("Download body can only be read once");
            }
            return ReadChunksAsync(cancellationToken).GetAsyncEnumerator();
        }

        public ValueTask DisposeAsync()
        {
            if (Interlocked.Exchange(ref _disposed, 1) == 0)
            {
                _response.Dispose();
            }
            return default;
        }

        private async IAsyncEnumerable<byte[]> ReadChunksAsync(
            [EnumeratorCancellation] CancellationToken cancellationToken)
        {
            using var linkedCancellation = CancellationTokenSource.CreateLinkedTokenSource(
                _requestCancellationToken,
                cancellationToken);
            try
            {
                using var stream = await _response.Content.ReadAsStreamAsync().ConfigureAwait(false);
                var buffer = new byte[8192];
                int bytesRead;

                while ((bytesRead = await stream.ReadAsync(
                    buffer,
                    0,
                    buffer.Length,
                    linkedCancellation.Token).ConfigureAwait(false)) > 0)
                {
                    var chunk = new byte[bytesRead];
                    Array.Copy(buffer, chunk, bytesRead);
                    yield return chunk;
                }
            }
            finally
            {
                await DisposeAsync().ConfigureAwait(false);
            }
        }
    }

    public async Task DeleteFilesAsync(
        IEnumerable<string> paths,
        CancellationToken cancellationToken = default)
    {
        var pathWithQuery = BuildRepeatedPathQuery("/files", "path", paths);
        await _client.DeleteAsync(pathWithQuery, cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task MoveFilesAsync(
        IEnumerable<MoveEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var body = entries.Select(e => new RenameFileItem
        {
            Src = e.Src,
            Dest = e.Dest
        }).ToList();

        await _client.PostAsync("/files/mv", body, cancellationToken).ConfigureAwait(false);
    }

    public async Task ReplaceContentsAsync(
        IEnumerable<ContentReplaceEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var body = entries.ToDictionary(
            e => e.Path,
            e => new ReplaceFileContentItem
            {
                Old = e.OldContent,
                New = e.NewContent
            });

        await _client.PostAsync("/files/replace", body, cancellationToken).ConfigureAwait(false);
    }

    public async Task<IReadOnlyList<ContentReplaceResult>> ReplaceContentsDetailedAsync(
        IEnumerable<ContentReplaceEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var body = entries.ToDictionary(
            e => e.Path,
            e => new ReplaceFileContentItem
            {
                Old = e.OldContent,
                New = e.NewContent
            });

        var response = await _client.PostAsync<Dictionary<string, ReplaceFileContentResult>>(
            "/files/replace?verbose=true", body, cancellationToken).ConfigureAwait(false);

        return response.Select(kv => new ContentReplaceResult
        {
            Path = kv.Key,
            ReplacedCount = kv.Value.ReplacedCount,
        }).ToList();
    }

    public async Task SetPermissionsAsync(
        IEnumerable<SetPermissionEntry> entries,
        CancellationToken cancellationToken = default)
    {
        var body = entries.ToDictionary(
            e => e.Path,
            e => new Permission
            {
                Mode = e.Mode,
                Owner = e.Owner,
                Group = e.Group
            });

        await _client.PostAsync("/files/permissions", body, cancellationToken).ConfigureAwait(false);
    }

    private static HttpContent CreateFileContent(object? data, CancellationToken cancellationToken)
    {
        return data switch
        {
            null => new ByteArrayContent(Array.Empty<byte>()),
            string str => new StringContent(str, Encoding.UTF8),
            byte[] bytes => new ByteArrayContent(bytes),
            // Unlike StreamContent, this part binds the caller token to the producer read, so
            // cancelling an upload interrupts a source stream that blocks mid-read on every TFM.
            Stream stream => new UploadFileContent(stream, cancellationToken),
            _ => throw new InvalidArgumentException($"Unsupported file data type: {data.GetType().FullName}")
        };
    }

    private static string GetFileName(string path)
    {
        var trimmed = path.TrimEnd('/', '\\');
        var parts = trimmed.Split('/', '\\');
        var fileName = parts.Length > 0 ? parts[^1] : string.Empty;
        return string.IsNullOrEmpty(fileName) ? "file" : fileName;
    }

    private static string BuildRepeatedPathQuery(string route, string key, IEnumerable<string> values)
    {
        var encodedValues = values
            .Where(v => !string.IsNullOrEmpty(v))
            .Select(v => $"{Uri.EscapeDataString(key)}={Uri.EscapeDataString(v)}")
            .ToList();

        if (encodedValues.Count == 0)
        {
            return route;
        }

        return $"{route}?{string.Join("&", encodedValues)}";
    }

    private static Encoding GetEncoding(string encodingName)
    {
        return encodingName.ToLowerInvariant() switch
        {
            "utf-8" or "utf8" => Encoding.UTF8,
            "ascii" => Encoding.ASCII,
            "utf-16" or "utf16" or "unicode" => Encoding.Unicode,
            "utf-32" or "utf32" => Encoding.UTF32,
            _ => Encoding.GetEncoding(encodingName)
        };
    }

    private static IReadOnlyDictionary<string, SandboxFileInfo> ParseFilesInfoResponse(JsonElement element)
    {
        var result = new Dictionary<string, SandboxFileInfo>();

        if (element.ValueKind != JsonValueKind.Object)
            return result;

        foreach (var property in element.EnumerateObject())
        {
            result[property.Name] = ParseFileInfo(property.Value);
        }

        return result;
    }

    private static IReadOnlyList<SandboxFileInfo> ParseSearchFilesResponse(JsonElement element)
    {
        if (element.ValueKind != JsonValueKind.Array)
            return Array.Empty<SandboxFileInfo>();

        return element.EnumerateArray().Select(ParseFileInfo).ToList();
    }

    private static SandboxFileInfo ParseFileInfo(JsonElement element)
    {
        if (!element.TryGetProperty("path", out var pathElement) || pathElement.ValueKind != JsonValueKind.String)
        {
            throw new SandboxApiException("Missing path in file info response");
        }

        return new SandboxFileInfo
        {
            Path = pathElement.GetString() ?? string.Empty,
            Type = element.TryGetProperty("type", out var type) && type.ValueKind == JsonValueKind.String ? type.GetString() : null,
            Size = element.TryGetProperty("size", out var size) && size.ValueKind == JsonValueKind.Number
                ? size.GetInt64()
                : null,
            ModifiedAt = element.TryGetProperty("modified_at", out var modifiedAt) && modifiedAt.ValueKind == JsonValueKind.String
                ? ParseOptionalUtcDateTime(modifiedAt.GetString())
                : null,
            CreatedAt = element.TryGetProperty("created_at", out var createdAt) && createdAt.ValueKind == JsonValueKind.String
                ? ParseOptionalUtcDateTime(createdAt.GetString())
                : null,
            Mode = element.TryGetProperty("mode", out var mode) && mode.ValueKind == JsonValueKind.Number
                ? mode.GetInt32()
                : null,
            Owner = element.TryGetProperty("owner", out var owner) && owner.ValueKind == JsonValueKind.String ? owner.GetString() : null,
            Group = element.TryGetProperty("group", out var group) && group.ValueKind == JsonValueKind.String ? group.GetString() : null
        };
    }

    private static DateTime? ParseOptionalUtcDateTime(string? value)
    {
        if (string.IsNullOrEmpty(value))
        {
            return null;
        }

        return DateTimeOffset.TryParse(
            value,
            CultureInfo.InvariantCulture,
            DateTimeStyles.AssumeUniversal | DateTimeStyles.AdjustToUniversal,
            out var dto)
            ? dto.UtcDateTime
            : null;
    }
}
