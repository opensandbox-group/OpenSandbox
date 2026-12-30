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
using System.Text.Json;
using System.Linq;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter for the sandbox lifecycle service.
/// </summary>
internal sealed class SandboxesAdapter : ISandboxes, IResumeSandboxWithTimeout, IPauseSandboxWithOptions
{
    private readonly HttpClientWrapper _client;
    private readonly EndpointCache? _endpointCache;

    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase,
        PropertyNameCaseInsensitive = true,
        DefaultIgnoreCondition = System.Text.Json.Serialization.JsonIgnoreCondition.WhenWritingNull
    };

    public SandboxesAdapter(HttpClientWrapper client, EndpointCache? endpointCache = null)
    {
        _client = client ?? throw new ArgumentNullException(nameof(client));
        _endpointCache = endpointCache;
    }

    /// <summary>
    /// Percent-encodes a metadata filter for the <c>metadata</c> query parameter.
    ///
    /// The HTTP layer percent-encodes the value once more and the server decodes
    /// its layer before splitting with <c>parse_qsl</c>, so encoding each key and
    /// value here round-trips keys and values containing <c>&amp;</c>, <c>=</c> or <c>%</c>.
    /// </summary>
    internal static string EncodeMetadataFilter(IReadOnlyDictionary<string, string> metadata)
    {
        return string.Join("&", metadata.Select(kv => $"{Uri.EscapeDataString(kv.Key)}={Uri.EscapeDataString(kv.Value)}"));
    }

    /// <summary>
    /// Appends the 1-based list pagination parameters, leaving out unset values so
    /// the server defaults apply. Non-positive values are rejected before any request
    /// is sent; the server still enforces its own page size limit.
    /// </summary>
    private static void AddPagination(List<string> queryParts, int? page, int? pageSize)
    {
        AddPositiveQueryParam(queryParts, "page", page);
        AddPositiveQueryParam(queryParts, "pageSize", pageSize);
    }

    private static void AddPositiveQueryParam(List<string> queryParts, string name, int? value)
    {
        if (value is null)
        {
            return;
        }

        if (value <= 0)
        {
            throw new InvalidArgumentException($"{name} must be a positive integer, got {value}");
        }

        queryParts.Add($"{name}={value}");
    }

    private static bool IsPoolOnlyWithoutEntrypoint(CreateSandboxRequest request)
    {
        return request.Image == null
            && string.IsNullOrWhiteSpace(request.SnapshotId)
            && string.IsNullOrWhiteSpace(request.TemplateId)
            && request.Entrypoint == null
            && request.Extensions != null
            && request.Extensions.TryGetValue("poolRef", out var poolRef)
            && !string.IsNullOrWhiteSpace(poolRef?.ToString());
    }

    private static void RequireNonBlank(string? value, string paramName)
    {
        if (string.IsNullOrWhiteSpace(value))
        {
            throw new InvalidArgumentException($"{paramName} cannot be empty");
        }
    }

    public async Task<CreateSandboxResponse> CreateSandboxAsync(
        CreateSandboxRequest request,
        CancellationToken cancellationToken = default)
    {
        var response = await _client.PostAsync<JsonElement>("/sandboxes", request, cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseCreateSandboxResponse(response, allowMissingEntrypoint: IsPoolOnlyWithoutEntrypoint(request)));
    }

    public async Task<SandboxInfo> GetSandboxAsync(
        string sandboxId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        var response = await _client.GetAsync<JsonElement>($"/sandboxes/{Uri.EscapeDataString(sandboxId)}", cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseSandboxInfo(response));
    }

    public async Task<ListSandboxesResponse> ListSandboxesAsync(
        ListSandboxesParams? @params = null,
        CancellationToken cancellationToken = default)
    {
        var queryParts = new List<string>();

        if (@params?.States != null && @params.States.Count > 0)
        {
            // The API expects repeated query params: ?state=Running&state=Paused
            queryParts.AddRange(@params.States.Select(state => $"state={Uri.EscapeDataString(state)}"));
        }

        if (@params?.Metadata != null && @params.Metadata.Count > 0)
        {
            queryParts.Add($"metadata={Uri.EscapeDataString(EncodeMetadataFilter(@params.Metadata))}");
        }

        AddPagination(queryParts, @params?.Page, @params?.PageSize);

        var path = queryParts.Count > 0
            ? $"/sandboxes?{string.Join("&", queryParts)}"
            : "/sandboxes";

        var response = await _client.GetAsync<JsonElement>(path, cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseListSandboxesResponse(response));
    }

    public async Task<SandboxInfo> PatchSandboxMetadataAsync(
        string sandboxId,
        IReadOnlyDictionary<string, string?> patch,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        var response = await _client.PatchAsync<JsonElement>(
            $"/sandboxes/{Uri.EscapeDataString(sandboxId)}/metadata",
            patch,
            cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseSandboxInfo(response));
    }

    public async Task DeleteSandboxAsync(
        string sandboxId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        await _client.DeleteAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}", cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task PauseSandboxAsync(
        string sandboxId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        await _client.PostAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}/pause", cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task PauseSandboxWithOptionsAsync(
        string sandboxId,
        bool optimize,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        if (!optimize)
        {
            await _client.PostAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}/pause", cancellationToken: cancellationToken).ConfigureAwait(false);
            return;
        }
        await _client.PostAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}/pause",
            new { optimize = true }, cancellationToken).ConfigureAwait(false);
    }

    public async Task ResumeSandboxAsync(
        string sandboxId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        await _client.PostAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}/resume", cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task ResumeSandboxWithTimeoutAsync(
        string sandboxId,
        int timeoutSeconds,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        if (timeoutSeconds <= 0)
            throw new InvalidArgumentException("Resume lifetime must be positive.");
        await _client.PostAsync($"/sandboxes/{Uri.EscapeDataString(sandboxId)}/resume",
            new { timeout = timeoutSeconds }, cancellationToken).ConfigureAwait(false);
    }

    public async Task<RenewSandboxExpirationResponse> RenewSandboxExpirationAsync(
        string sandboxId,
        RenewSandboxExpirationRequest request,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        var response = await _client.PostAsync<JsonElement>(
            $"/sandboxes/{Uri.EscapeDataString(sandboxId)}/renew-expiration",
            request,
            cancellationToken).ConfigureAwait(false);

        return ParseWithApiErrorGuard(() => ParseRenewSandboxExpirationResponse(response));
    }

    public async Task<SnapshotInfo> CreateSnapshotAsync(
        string sandboxId,
        CreateSnapshotRequest? request = null,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        var response = await _client.PostAsync<JsonElement>(
            $"/sandboxes/{Uri.EscapeDataString(sandboxId)}/snapshots",
            request ?? new CreateSnapshotRequest(),
            cancellationToken).ConfigureAwait(false);

        return ParseWithApiErrorGuard(() => ParseSnapshotInfo(response));
    }

    public async Task<SnapshotInfo> GetSnapshotAsync(
        string snapshotId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(snapshotId, nameof(snapshotId));
        var response = await _client.GetAsync<JsonElement>(
            $"/snapshots/{Uri.EscapeDataString(snapshotId)}",
            cancellationToken: cancellationToken).ConfigureAwait(false);

        return ParseWithApiErrorGuard(() => ParseSnapshotInfo(response));
    }

    public async Task<ListSnapshotsResponse> ListSnapshotsAsync(
        ListSnapshotsParams? @params = null,
        CancellationToken cancellationToken = default)
    {
        var queryParts = new List<string>();

        var sandboxId = @params?.SandboxId;
        if (!string.IsNullOrWhiteSpace(sandboxId))
        {
            queryParts.Add($"sandboxId={Uri.EscapeDataString(sandboxId)}");
        }

        var name = @params?.Name;
        if (name != null)
        {
            queryParts.Add($"name={Uri.EscapeDataString(name)}");
        }

        if (@params?.States != null && @params.States.Count > 0)
        {
            queryParts.AddRange(@params.States.Select(state => $"state={Uri.EscapeDataString(state)}"));
        }

        AddPagination(queryParts, @params?.Page, @params?.PageSize);

        var path = queryParts.Count > 0
            ? $"/snapshots?{string.Join("&", queryParts)}"
            : "/snapshots";

        var response = await _client.GetAsync<JsonElement>(path, cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseListSnapshotsResponse(response));
    }

    public async Task DeleteSnapshotAsync(
        string snapshotId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(snapshotId, nameof(snapshotId));
        await _client.DeleteAsync($"/snapshots/{Uri.EscapeDataString(snapshotId)}", cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task<TemplateInfo> CreateTemplateAsync(
        CreateTemplateRequest request,
        CancellationToken cancellationToken = default)
    {
        var response = await _client.PostAsync<JsonElement>("/templates", request, cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseTemplateInfo(response));
    }

    public async Task<TemplateInfo> GetTemplateAsync(
        string templateId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(templateId, nameof(templateId));
        var response = await _client.GetAsync<JsonElement>($"/templates/{Uri.EscapeDataString(templateId)}", cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseTemplateInfo(response));
    }

    public async Task<ListTemplatesResponse> ListTemplatesAsync(
        ListTemplatesParams? @params = null,
        CancellationToken cancellationToken = default)
    {
        var queryParts = new List<string>();

        if (@params?.Metadata != null && @params.Metadata.Count > 0)
        {
            queryParts.Add($"metadata={Uri.EscapeDataString(EncodeMetadataFilter(@params.Metadata))}");
        }

        AddPagination(queryParts, @params?.Page, @params?.PageSize);

        var path = queryParts.Count > 0
            ? $"/templates?{string.Join("&", queryParts)}"
            : "/templates";

        var response = await _client.GetAsync<JsonElement>(path, cancellationToken: cancellationToken).ConfigureAwait(false);
        return ParseWithApiErrorGuard(() => ParseListTemplatesResponse(response));
    }

    public async Task DeleteTemplateAsync(
        string templateId,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(templateId, nameof(templateId));
        await _client.DeleteAsync($"/templates/{Uri.EscapeDataString(templateId)}", cancellationToken: cancellationToken).ConfigureAwait(false);
    }

    public async Task<Endpoint> GetSandboxEndpointAsync(
        string sandboxId,
        int port,
        bool useServerProxy = false,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        if (_endpointCache != null)
        {
            var key = new EndpointCacheKey(sandboxId, port, useServerProxy);
            // Shared fetch uses CancellationToken.None so one caller's cancellation
            // doesn't kill the request for all waiters. Per-caller cancellation is
            // handled in GetOrFetchAsync via Task.WhenAny.
            return await _endpointCache.GetOrFetchAsync(key,
                () => FetchSandboxEndpointAsync(sandboxId, port, useServerProxy, CancellationToken.None),
                cancellationToken).ConfigureAwait(false);
        }

        return await FetchSandboxEndpointAsync(sandboxId, port, useServerProxy, cancellationToken).ConfigureAwait(false);
    }

    private async Task<Endpoint> FetchSandboxEndpointAsync(
        string sandboxId,
        int port,
        bool useServerProxy,
        CancellationToken cancellationToken)
    {
        var queryParams = new Dictionary<string, string?>
        {
            ["use_server_proxy"] = useServerProxy ? "true" : "false"
        };

        var (response, headers) = await _client.GetWithHeadersAsync<JsonElement>(
            $"/sandboxes/{Uri.EscapeDataString(sandboxId)}/endpoints/{port}",
            queryParams,
            cancellationToken).ConfigureAwait(false);

        return ParseWithApiErrorGuard(() => ParseEndpointResponse(response, headers));
    }

    public void InvalidateEndpointCache(string sandboxId)
    {
        _endpointCache?.Invalidate(sandboxId);
    }

    public async Task<Endpoint> GetSignedSandboxEndpointAsync(
        string sandboxId,
        int port,
        long expires,
        bool useServerProxy = false,
        CancellationToken cancellationToken = default)
    {
        RequireNonBlank(sandboxId, nameof(sandboxId));
        var queryParams = new Dictionary<string, string?>
        {
            ["use_server_proxy"] = useServerProxy ? "true" : "false",
            ["expires"] = expires.ToString()
        };

        var (response, headers) = await _client.GetWithHeadersAsync<JsonElement>(
            $"/sandboxes/{Uri.EscapeDataString(sandboxId)}/endpoints/{port}",
            queryParams,
            cancellationToken).ConfigureAwait(false);

        return ParseWithApiErrorGuard(() => ParseEndpointResponse(response, headers));
    }

    private static T ParseWithApiErrorGuard<T>(Func<T> parse)
    {
        try
        {
            return parse();
        }
        catch (SandboxException)
        {
            throw;
        }
        catch (Exception ex) when (ex is KeyNotFoundException or InvalidOperationException or FormatException or JsonException)
        {
            throw new SandboxApiException(
                message: $"Unexpected lifecycle response payload: {ex.Message}",
                error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, ex.Message),
                innerException: ex);
        }
    }

    private static Endpoint ParseEndpointResponse(JsonElement response, IReadOnlyDictionary<string, string>? headers = null)
    {
        string? origin = null;
        if (headers != null && headers.TryGetValue(Constants.SandboxOriginHeader, out var originValue) && !string.IsNullOrEmpty(originValue))
        {
            origin = originValue;
        }

        return new Endpoint
        {
            EndpointAddress = response.GetProperty("endpoint").GetString() ?? throw new SandboxApiException("Missing endpoint in response"),
            Headers = response.TryGetProperty("headers", out var headersElement) && headersElement.ValueKind == JsonValueKind.Object
                ? headersElement.EnumerateObject().ToDictionary(p => p.Name, p => p.Value.GetString() ?? string.Empty)
                : new Dictionary<string, string>(),
            Origin = origin
        };
    }

    private static DateTime ParseIsoDate(string fieldName, JsonElement element)
    {
        if (element.ValueKind != JsonValueKind.String)
        {
            throw new SandboxApiException($"Invalid {fieldName}: expected ISO string, got {element.ValueKind}");
        }

        var value = element.GetString();
        if (string.IsNullOrEmpty(value))
        {
            throw new SandboxApiException($"Invalid {fieldName}: expected ISO string, got null or empty");
        }

        if (!DateTimeOffset.TryParse(
                value,
                CultureInfo.InvariantCulture,
                DateTimeStyles.AssumeUniversal | DateTimeStyles.AdjustToUniversal,
                out var dto))
        {
            throw new SandboxApiException($"Invalid {fieldName}: {value}");
        }

        return dto.UtcDateTime;
    }

    private static DateTime? ParseOptionalIsoDate(string fieldName, JsonElement element)
    {
        return element.ValueKind == JsonValueKind.Null ? null : ParseIsoDate(fieldName, element);
    }

    private static IReadOnlyDictionary<string, string>? ParseStringMap(JsonElement element, string propertyName)
    {
        return element.TryGetProperty(propertyName, out var property) && property.ValueKind == JsonValueKind.Object
            ? property.EnumerateObject().ToDictionary(p => p.Name, p => p.Value.GetString() ?? string.Empty)
            : null;
    }

    private static SandboxInfo ParseSandboxInfo(JsonElement element)
    {
        var status = element.GetProperty("status");

        return new SandboxInfo
        {
            Id = element.GetProperty("id").GetString() ?? throw new SandboxApiException("Missing id in response"),
            Image = element.TryGetProperty("image", out var image) && image.ValueKind == JsonValueKind.Object
                ? new ImageSpec
                {
                    Uri = image.GetProperty("uri").GetString() ?? throw new SandboxApiException("Missing image.uri in response"),
                    Auth = image.TryGetProperty("auth", out var auth) && auth.ValueKind != JsonValueKind.Null
                        ? auth.Deserialize<ImageAuth>(JsonOptions)
                        : null
                }
                : null,
            SnapshotId = element.TryGetProperty("snapshotId", out var snapshotId) && snapshotId.ValueKind != JsonValueKind.Null
                ? snapshotId.GetString()
                : null,
            Platform = element.TryGetProperty("platform", out var platform) && platform.ValueKind == JsonValueKind.Object
                ? platform.Deserialize<PlatformSpec>(JsonOptions)
                : null,
            Allocation = element.TryGetProperty("allocation", out var allocation) && allocation.ValueKind == JsonValueKind.Object
                ? new AllocationSummary
                {
                    Mode = allocation.GetProperty("mode").GetString() ?? throw new SandboxApiException("Missing allocation.mode in response"),
                    PoolRef = allocation.GetProperty("poolRef").GetString() ?? throw new SandboxApiException("Missing allocation.poolRef in response"),
                    State = allocation.GetProperty("state").GetString() ?? throw new SandboxApiException("Missing allocation.state in response")
                }
                : null,
            Entrypoint = element.GetProperty("entrypoint").EnumerateArray().Select(e => e.GetString() ?? string.Empty).ToList(),
            Metadata = ParseStringMap(element, "metadata"),
            Extensions = ParseStringMap(element, "extensions"),
            Status = new SandboxStatus
            {
                State = status.GetProperty("state").GetString() ?? throw new SandboxApiException("Missing status.state in response"),
                Reason = status.TryGetProperty("reason", out var reason) && reason.ValueKind != JsonValueKind.Null ? reason.GetString() : null,
                Message = status.TryGetProperty("message", out var message) && message.ValueKind != JsonValueKind.Null ? message.GetString() : null,
                LastTransitionAt = status.TryGetProperty("lastTransitionAt", out var lastTransitionAt) && lastTransitionAt.ValueKind != JsonValueKind.Null
                    ? ParseIsoDate("lastTransitionAt", lastTransitionAt)
                    : null
            },
            CreatedAt = ParseIsoDate("createdAt", element.GetProperty("createdAt")),
            ExpiresAt = element.TryGetProperty("expiresAt", out var expiresAtElement)
                ? ParseOptionalIsoDate("expiresAt", expiresAtElement)
                : null
        };
    }

    private static CreateSandboxResponse ParseCreateSandboxResponse(JsonElement element, bool allowMissingEntrypoint = false)
    {
        var status = element.GetProperty("status");
        IReadOnlyList<string> entrypoint = allowMissingEntrypoint
            && (!element.TryGetProperty("entrypoint", out var entrypointElement) || entrypointElement.ValueKind == JsonValueKind.Null)
            ? (IReadOnlyList<string>)Array.Empty<string>()
            : element.GetProperty("entrypoint").EnumerateArray().Select(e => e.GetString() ?? string.Empty).ToList();

        return new CreateSandboxResponse
        {
            Id = element.GetProperty("id").GetString() ?? throw new SandboxApiException("Missing id in response"),
            Status = new SandboxStatus
            {
                State = status.GetProperty("state").GetString() ?? throw new SandboxApiException("Missing status.state in response"),
                Reason = status.TryGetProperty("reason", out var reason) && reason.ValueKind != JsonValueKind.Null ? reason.GetString() : null,
                Message = status.TryGetProperty("message", out var message) && message.ValueKind != JsonValueKind.Null ? message.GetString() : null,
                LastTransitionAt = status.TryGetProperty("lastTransitionAt", out var lastTransitionAt) && lastTransitionAt.ValueKind != JsonValueKind.Null
                    ? ParseIsoDate("lastTransitionAt", lastTransitionAt)
                    : null
            },
            Platform = element.TryGetProperty("platform", out var platform) && platform.ValueKind == JsonValueKind.Object
                ? platform.Deserialize<PlatformSpec>(JsonOptions)
                : null,
            Metadata = ParseStringMap(element, "metadata"),
            Extensions = ParseStringMap(element, "extensions"),
            CreatedAt = ParseIsoDate("createdAt", element.GetProperty("createdAt")),
            ExpiresAt = element.TryGetProperty("expiresAt", out var expiresAtElement)
                ? ParseOptionalIsoDate("expiresAt", expiresAtElement)
                : null,
            Entrypoint = entrypoint
        };
    }

    private static ListSandboxesResponse ParseListSandboxesResponse(JsonElement element)
    {
        var items = element.GetProperty("items").EnumerateArray().Select(ParseSandboxInfo).ToList();

        PaginationInfo? pagination = null;
        if (element.TryGetProperty("pagination", out var paginationElement) && paginationElement.ValueKind == JsonValueKind.Object)
        {
            pagination = new PaginationInfo
            {
                Page = paginationElement.TryGetProperty("page", out var page) ? page.GetInt32() : 0,
                PageSize = paginationElement.TryGetProperty("pageSize", out var pageSize) ? pageSize.GetInt32() : 0,
                TotalItems = paginationElement.TryGetProperty("totalItems", out var totalItems) ? totalItems.GetInt32() : 0,
                TotalPages = paginationElement.TryGetProperty("totalPages", out var totalPages) ? totalPages.GetInt32() : 0,
                HasNextPage = paginationElement.TryGetProperty("hasNextPage", out var hasNextPage) && hasNextPage.GetBoolean()
            };
        }

        return new ListSandboxesResponse
        {
            Items = items,
            Pagination = pagination
        };
    }

    private static SnapshotInfo ParseSnapshotInfo(JsonElement element)
    {
        var status = element.GetProperty("status");
        return new SnapshotInfo
        {
            Id = element.GetProperty("id").GetString() ?? throw new SandboxApiException("Missing id in response"),
            SandboxId = element.GetProperty("sandboxId").GetString() ?? throw new SandboxApiException("Missing sandboxId in response"),
            Name = element.TryGetProperty("name", out var name) && name.ValueKind != JsonValueKind.Null
                ? name.GetString()
                : null,
            // Responses that predate the mode field read back as "full".
            Mode = element.TryGetProperty("mode", out var mode) && mode.ValueKind == JsonValueKind.String
                ? mode.GetString() ?? SnapshotModes.Full
                : SnapshotModes.Full,
            Status = new SnapshotStatus
            {
                State = status.GetProperty("state").GetString() ?? throw new SandboxApiException("Missing status.state in response"),
                Reason = status.TryGetProperty("reason", out var reason) ? reason.GetString() : null,
                Message = status.TryGetProperty("message", out var message) ? message.GetString() : null,
                LastTransitionAt = status.TryGetProperty("lastTransitionAt", out var lastTransitionAt) && lastTransitionAt.ValueKind != JsonValueKind.Null
                    ? ParseIsoDate("lastTransitionAt", lastTransitionAt)
                    : null
            },
            CreatedAt = ParseIsoDate("createdAt", element.GetProperty("createdAt"))
        };
    }

    private static ListSnapshotsResponse ParseListSnapshotsResponse(JsonElement element)
    {
        var items = element.GetProperty("items").EnumerateArray().Select(ParseSnapshotInfo).ToList();

        PaginationInfo? pagination = null;
        if (element.TryGetProperty("pagination", out var paginationElement) && paginationElement.ValueKind == JsonValueKind.Object)
        {
            pagination = new PaginationInfo
            {
                Page = paginationElement.TryGetProperty("page", out var page) ? page.GetInt32() : 0,
                PageSize = paginationElement.TryGetProperty("pageSize", out var pageSize) ? pageSize.GetInt32() : 0,
                TotalItems = paginationElement.TryGetProperty("totalItems", out var totalItems) ? totalItems.GetInt32() : 0,
                TotalPages = paginationElement.TryGetProperty("totalPages", out var totalPages) ? totalPages.GetInt32() : 0,
                HasNextPage = paginationElement.TryGetProperty("hasNextPage", out var hasNextPage) && hasNextPage.GetBoolean()
            };
        }

        return new ListSnapshotsResponse
        {
            Items = items,
            Pagination = pagination
        };
    }

    private static RenewSandboxExpirationResponse ParseRenewSandboxExpirationResponse(JsonElement element)
    {
        DateTime? expiresAt = null;
        if (element.TryGetProperty("expiresAt", out var expiresAtElement) && expiresAtElement.ValueKind == JsonValueKind.String)
        {
            expiresAt = ParseIsoDate("expiresAt", expiresAtElement);
        }

        return new RenewSandboxExpirationResponse
        {
            ExpiresAt = expiresAt
        };
    }

    private static TemplateInfo ParseTemplateInfo(JsonElement element)
    {
        var status = element.GetProperty("status");

        return new TemplateInfo
        {
            TemplateId = element.GetProperty("templateId").GetString() ?? throw new SandboxApiException("Missing templateId in response"),
            Image = element.GetProperty("image").GetString() ?? throw new SandboxApiException("Missing image in response"),
            Publish = element.GetProperty("publish").GetString() ?? throw new SandboxApiException("Missing publish in response"),
            Format = element.GetProperty("format").GetString() ?? throw new SandboxApiException("Missing format in response"),
            Status = new TemplateStatus
            {
                Phase = status.GetProperty("phase").GetString() ?? throw new SandboxApiException("Missing status.phase in response"),
                ManifestRef = status.TryGetProperty("manifestRef", out var manifestRef) && manifestRef.ValueKind != JsonValueKind.Null
                    ? manifestRef.GetString()
                    : null,
                Message = status.TryGetProperty("message", out var message) && message.ValueKind != JsonValueKind.Null
                    ? message.GetString()
                    : null
            },
            CreatedAt = ParseIsoDate("createdAt", element.GetProperty("createdAt")),
            UpdatedAt = ParseIsoDate("updatedAt", element.GetProperty("updatedAt")),
            ResourceLimits = ParseStringMap(element, "resourceLimits"),
            Entrypoint = element.TryGetProperty("entrypoint", out var entrypoint) && entrypoint.ValueKind == JsonValueKind.Array
                ? entrypoint.EnumerateArray().Select(e => e.GetString() ?? string.Empty).ToList()
                : null,
            Env = ParseStringMap(element, "env"),
            Metadata = ParseStringMap(element, "metadata"),
            Readiness = element.TryGetProperty("readiness", out var readiness) && readiness.ValueKind == JsonValueKind.Object
                ? new TemplateReadiness
                {
                    Probe = readiness.TryGetProperty("probe", out var probe) && probe.ValueKind != JsonValueKind.Null
                        ? probe.GetString()
                        : null,
                    WarmupSeconds = readiness.TryGetProperty("warmupSeconds", out var warmupSeconds) && warmupSeconds.ValueKind == JsonValueKind.Number
                        ? warmupSeconds.GetInt32()
                        : null
                }
                : null
        };
    }

    private static ListTemplatesResponse ParseListTemplatesResponse(JsonElement element)
    {
        var items = element.GetProperty("items").EnumerateArray().Select(ParseTemplateInfo).ToList();

        PaginationInfo? pagination = null;
        if (element.TryGetProperty("pagination", out var paginationElement) && paginationElement.ValueKind == JsonValueKind.Object)
        {
            pagination = new PaginationInfo
            {
                Page = paginationElement.TryGetProperty("page", out var page) ? page.GetInt32() : 0,
                PageSize = paginationElement.TryGetProperty("pageSize", out var pageSize) ? pageSize.GetInt32() : 0,
                TotalItems = paginationElement.TryGetProperty("totalItems", out var totalItems) ? totalItems.GetInt32() : 0,
                TotalPages = paginationElement.TryGetProperty("totalPages", out var totalPages) ? totalPages.GetInt32() : 0,
                HasNextPage = paginationElement.TryGetProperty("hasNextPage", out var hasNextPage) && hasNextPage.GetBoolean()
            };
        }

        return new ListTemplatesResponse
        {
            Items = items,
            Pagination = pagination
        };
    }
}
