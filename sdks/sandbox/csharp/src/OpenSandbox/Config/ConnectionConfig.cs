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

using OpenSandbox.Core;
using OpenSandbox.Internal;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Abstractions;

namespace OpenSandbox.Config;

/// <summary>
/// Connection protocol for the OpenSandbox API.
/// </summary>
public enum ConnectionProtocol
{
    /// <summary>
    /// HTTP protocol.
    /// </summary>
    Http,

    /// <summary>
    /// HTTPS protocol.
    /// </summary>
    Https
}

/// <summary>
/// Options for configuring a <see cref="ConnectionConfig"/>.
/// </summary>
public class ConnectionConfigOptions
{
    /// <summary>
    /// Gets or sets the API server domain (host[:port]) without scheme.
    /// Examples: "localhost:8080", "api.opensandbox.io"
    /// You may also pass a full URL (e.g. "http://localhost:8080" or "https://api.example.com").
    /// </summary>
    public string? Domain { get; set; }

    /// <summary>
    /// Gets or sets the connection protocol (http or https).
    /// </summary>
    public ConnectionProtocol? Protocol { get; set; }

    /// <summary>
    /// Gets or sets the API key for authentication.
    /// </summary>
    public string? ApiKey { get; set; }

    /// <summary>
    /// Gets or sets additional headers to include in requests.
    /// </summary>
    public Dictionary<string, string>? Headers { get; set; }

    /// <summary>
    /// Gets or sets the default timeout for each ordinary HTTP attempt, in seconds.
    /// Defaults to 30 seconds.
    /// </summary>
    public int? RequestTimeoutSeconds { get; set; }

    /// <summary>Gets or sets the transient HTTP retry policy.</summary>
    public RetryOptions? RetryOptions { get; set; }

    /// <summary>
    /// Gets or sets whether to use server-proxied endpoint URLs.
    /// </summary>
    [Obsolete(
        "The server-proxied data path is in maintenance mode (security and bug fixes only). "
            + "Route data-plane traffic through the ingress gateway instead."
    )]
    public bool? UseServerProxy { get; set; }

    /// <summary>
    /// Gets or sets the endpoint cache TTL in seconds. Default: 600 (10 minutes).
    /// </summary>
    public int? EndpointCacheTtlSeconds { get; set; }

    /// <summary>
    /// Gets or sets the maximum number of cached endpoint entries. Default: 1024.
    /// </summary>
    public int? EndpointCacheSize { get; set; }

    /// <summary>
    /// Gets or sets whether to disable endpoint caching entirely.
    /// </summary>
    public bool? EndpointCacheDisabled { get; set; }

    /// <summary>
    /// Gets or sets whether to disable best-effort SDK telemetry
    /// (sandbox.create latency reports). Also honored via
    /// OPENSANDBOX_DISABLE_METRICS=1 environment variable.
    /// </summary>
    public bool? DisableMetrics { get; set; }

    /// <summary>
    /// Gets or sets whether to auto-retry gateway wake-timeout responses
    /// (OSEP-0024): a 503 carrying the "OpenSandbox-Wake: expired" marker
    /// proves the request was never forwarded, so the original request is
    /// resent for any method after waiting per Retry-After. On by default;
    /// bare 503 responses are never affected.
    /// </summary>
    public bool? WakeRetryEnabled { get; set; }

    /// <summary>
    /// Gets or sets the maximum number of wake-timeout responses consumed
    /// before the wake retry gives up with a
    /// <see cref="SandboxWakeTimeoutException"/>. Default: 5.
    /// </summary>
    public int? WakeMaxAttempts { get; set; }

    /// <summary>
    /// Gets or sets the wall-clock cap in seconds spanning all wake cycles of
    /// one logical request (waits, retries, and request time). Set to 0 or a
    /// negative value to remove the time bound (the attempt count still
    /// applies). Default: 60.
    /// </summary>
    public int? WakeOverallDeadlineSeconds { get; set; }
}

/// <summary>
/// OSEP-0024 wake retry policy applied by the HTTP transport.
/// </summary>
public sealed class WakeRetryOptions
{
    /// <summary>
    /// Gets a value indicating whether marked wake-timeout responses
    /// (503 + "OpenSandbox-Wake: expired") are auto-retried. Bare 503
    /// responses are never affected.
    /// </summary>
    public bool Enabled { get; }

    /// <summary>
    /// Gets the maximum number of marked wake-timeout responses consumed
    /// before the wake retry gives up with a
    /// <see cref="SandboxWakeTimeoutException"/>.
    /// </summary>
    public int MaxAttempts { get; }

    /// <summary>
    /// Gets the wall-clock cap spanning all wake cycles of one logical
    /// request (waits, retries, and request time); <c>null</c> removes the
    /// time bound.
    /// </summary>
    public TimeSpan? OverallDeadline { get; }

    /// <summary>
    /// Initializes a new instance of the <see cref="WakeRetryOptions"/> class.
    /// </summary>
    /// <param name="enabled">Whether marked wake-timeout responses are retried.</param>
    /// <param name="maxAttempts">Maximum marked wake-timeout responses consumed.</param>
    /// <param name="overallDeadline">Wall-clock cap across wake cycles; null removes the bound.</param>
    public WakeRetryOptions(bool enabled, int maxAttempts, TimeSpan? overallDeadline)
    {
        Enabled = enabled;
        MaxAttempts = maxAttempts;
        OverallDeadline = overallDeadline;
    }
}

/// <summary>
/// Configuration for connecting to the OpenSandbox API.
/// </summary>
/// <remarks>
/// This type is thread-safe for concurrent reads and lazy <see cref="GetHttpClient"/> initialization.
/// The HttpClient returned by <see cref="GetHttpClient"/> is shared per <see cref="ConnectionConfig"/> instance.
/// </remarks>
public sealed class ConnectionConfig
{
    /// <summary>
    /// Gets the connection protocol.
    /// </summary>
    public ConnectionProtocol Protocol { get; }

    /// <summary>
    /// Gets the API server domain.
    /// </summary>
    public string Domain { get; }

    /// <summary>
    /// Gets the API key for authentication.
    /// </summary>
    public string? ApiKey { get; }

    /// <summary>
    /// Gets the additional headers to include in requests.
    /// </summary>
    public IReadOnlyDictionary<string, string> Headers { get; }

    /// <summary>
    /// Gets the default timeout for each ordinary HTTP attempt, in seconds.
    /// </summary>
    public int RequestTimeoutSeconds { get; }

    /// <summary>
    /// Gets whether server-proxied endpoint URLs should be requested.
    /// Deprecated: the server-proxied data path is in maintenance mode (security
    /// and bug fixes only); route data-plane traffic through the ingress gateway instead.
    /// </summary>
    public bool UseServerProxy { get; }

    /// <summary>
    /// Gets the endpoint cache TTL in seconds.
    /// </summary>
    public int EndpointCacheTtlSeconds { get; }

    /// <summary>
    /// Gets the maximum number of cached endpoint entries.
    /// </summary>
    public int EndpointCacheSize { get; }

    /// <summary>
    /// Gets whether endpoint caching is disabled.
    /// </summary>
    public bool EndpointCacheDisabled { get; }

    /// <summary>
    /// Gets whether best-effort SDK telemetry (sandbox.create latency reports)
    /// is disabled. Honors the OPENSANDBOX_DISABLE_METRICS=1 environment
    /// variable in addition to the explicit option.
    /// </summary>
    public bool DisableMetrics { get; }

    /// <summary>
    /// Gets the OSEP-0024 wake retry policy applied by the HTTP transport.
    /// </summary>
    public WakeRetryOptions WakeRetry { get; }

    /// <summary>Gets the transient HTTP retry policy.</summary>
    public RetryOptions RetryOptions { get; }

    /// <summary>
    /// Gets the user agent string.
    /// </summary>
    public string UserAgent { get; } = Constants.DefaultUserAgent;

    private HttpClient? _httpClient;
    private readonly object _httpClientLock = new();

    /// <summary>
    /// Initializes a new instance of the <see cref="ConnectionConfig"/> class.
    /// </summary>
    /// <param name="options">The configuration options.</param>
    public ConnectionConfig(ConnectionConfigOptions? options = null)
    {
        options ??= new ConnectionConfigOptions();

        var envDomain = Environment.GetEnvironmentVariable(Constants.EnvDomain);
        var envApiKey = Environment.GetEnvironmentVariable(Constants.EnvApiKey);

        var rawDomain = options.Domain ?? envDomain ?? "localhost:8080";
        var (protocol, domainBase) = NormalizeDomainBase(rawDomain);

        Protocol = protocol ?? options.Protocol ?? ConnectionProtocol.Http;
        Domain = domainBase;
        ApiKey = options.ApiKey ?? envApiKey;
        RequestTimeoutSeconds = options.RequestTimeoutSeconds ?? Constants.DefaultRequestTimeoutSeconds;
        RetryOptions = (options.RetryOptions ?? new RetryOptions()).Snapshot();
#pragma warning disable CS0618 // Reading the deprecated option here is intentional.
        UseServerProxy = options.UseServerProxy ?? false;
#pragma warning restore CS0618
        EndpointCacheTtlSeconds = options.EndpointCacheTtlSeconds ?? 600;
        EndpointCacheSize = options.EndpointCacheSize ?? 1024;
        EndpointCacheDisabled = options.EndpointCacheDisabled ?? false;

        var wakeMaxAttempts = options.WakeMaxAttempts ?? Constants.DefaultWakeMaxAttempts;
        if (wakeMaxAttempts < 1)
        {
            throw new ArgumentException("WakeMaxAttempts must be >= 1.", nameof(options.WakeMaxAttempts));
        }
        var wakeDeadlineSeconds = options.WakeOverallDeadlineSeconds ?? Constants.DefaultWakeOverallDeadlineSeconds;
        WakeRetry = new WakeRetryOptions(
            options.WakeRetryEnabled ?? true,
            wakeMaxAttempts,
            wakeDeadlineSeconds > 0 ? TimeSpan.FromSeconds(wakeDeadlineSeconds) : null);

        var envDisableMetrics = Environment.GetEnvironmentVariable(Constants.EnvDisableMetrics);
        var envDisableMetricsFlag = string.Equals(envDisableMetrics?.Trim(), "1", StringComparison.Ordinal);
        DisableMetrics = (options.DisableMetrics ?? false) || envDisableMetricsFlag;

        var headers = new Dictionary<string, string>(options.Headers ?? new Dictionary<string, string>());

        // Add API key header if not already present. HTTP header names are
        // case-insensitive, so any casing of the header set by the caller
        // suppresses the default; an explicit empty value is preserved.
        if (!string.IsNullOrEmpty(ApiKey) &&
            !headers.Keys.Any(k => string.Equals(k, Constants.ApiKeyHeader, StringComparison.OrdinalIgnoreCase)))
        {
            headers[Constants.ApiKeyHeader] = ApiKey;
        }

        Headers = headers;
    }

    /// <summary>
    /// Gets the base URL for API requests.
    /// </summary>
    /// <returns>The base URL including the /v1 prefix.</returns>
    public string GetBaseUrl()
    {
        if (Domain.StartsWith("http://", StringComparison.OrdinalIgnoreCase) ||
            Domain.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
        {
            return $"{StripV1Suffix(Domain)}/v1";
        }

        var scheme = Protocol == ConnectionProtocol.Https ? "https" : "http";
        return $"{scheme}://{StripV1Suffix(Domain)}/v1";
    }

    /// <summary>
    /// Gets or creates an HttpClient configured for this connection.
    /// </summary>
    /// <returns>A configured HttpClient instance.</returns>
    public HttpClient GetHttpClient()
    {
        if (_httpClient != null)
        {
            return _httpClient;
        }

        lock (_httpClientLock)
        {
            if (_httpClient != null)
            {
                return _httpClient;
            }

            _httpClient = CreateHttpClient();
            return _httpClient;
        }
    }

    /// <summary>
    /// Creates a new HttpClient configured for this connection.
    /// </summary>
    /// <returns>A new configured HttpClient instance.</returns>
    public HttpClient CreateHttpClient() => CreateHttpClient(NullLogger.Instance);

    internal HttpClient CreateHttpClient(ILogger logger)
    {
        var requestTimeout = TimeSpan.FromSeconds(RequestTimeoutSeconds);
        if (requestTimeout <= TimeSpan.Zero || requestTimeout.TotalMilliseconds > int.MaxValue)
            throw new ArgumentOutOfRangeException(nameof(RequestTimeoutSeconds));

        // HttpClient's own timeout covers the entire handler pipeline, including retry waits.
        // Keep it only for an untimed, disabled retry policy, preserving native fast-fail behavior.
        var useRetryTimeouts = RetryOptions.MaxRetries > 0 || RetryOptions.PerAttemptTimeout != null ||
                               RetryOptions.OverallDeadline != null;
        var client = new HttpClient(new ProtectedRedirectHandler(
            new RetryHandler(CreateTransport(), RetryOptions, logger, requestTimeout: useRetryTimeouts ? requestTimeout : null)))
        {
            Timeout = useRetryTimeouts ? Timeout.InfiniteTimeSpan : requestTimeout
        };

        client.DefaultRequestHeaders.UserAgent.ParseAdd(UserAgent);

        foreach (var header in Headers)
        {
            if (!client.DefaultRequestHeaders.TryAddWithoutValidation(header.Key, header.Value))
            {
                if (header.Key.Equals("Content-Type", StringComparison.OrdinalIgnoreCase))
                {
                    continue; // Content-Type is set per request
                }
            }
        }

        ApplyClientIpDefaultHeader(client);

        return client;
    }

    /// <summary>
    /// How long an SSE stream may go without data before it fails: the request timeout, but at
    /// least <see cref="Constants.SseReadTimeoutFloorSeconds"/>.
    /// </summary>
    internal TimeSpan SseReadTimeout =>
        TimeSpan.FromSeconds(Math.Max(RequestTimeoutSeconds, Constants.SseReadTimeoutFloorSeconds));

    /// <summary>
    /// Creates a new HttpClient configured for SSE (Server-Sent Events) streaming.
    /// This client has no whole-call timeout, so a long-running stream can stay open, but it
    /// fails when the response headers or the next bytes take longer than the SSE read timeout
    /// (the request timeout, at least 30 seconds).
    /// </summary>
    /// <returns>A new configured HttpClient instance for SSE.</returns>
    public HttpClient CreateSseHttpClient()
    {
        return CreateStreamingHttpClient(SseReadTimeout);
    }

    /// <summary>
    /// Creates a new HttpClient configured for file uploads and downloads.
    /// This client has no whole-call timeout, because a file transfer can legitimately take
    /// longer than <see cref="RequestTimeoutSeconds"/> (large files, slow links) and must not
    /// be aborted while it is still making progress. Callers can bound a transfer through the
    /// per-call CancellationToken; the SDK still bounds how long a transfer waits for
    /// response headers, and never bounds a body that keeps making progress.
    /// </summary>
    /// <returns>A new configured HttpClient instance for file transfers.</returns>
    public HttpClient CreateTransferHttpClient()
    {
        return CreateTransferHttpClient(NullLogger.Instance);
    }

    internal HttpClient CreateTransferHttpClient(ILogger logger) => CreateStreamingHttpClient(transferLogger: logger);

    private static HttpMessageHandler CreateTransport()
    {
        return
#if NET5_0_OR_GREATER
        new SocketsHttpHandler
        {
            PooledConnectionLifetime = TimeSpan.FromMinutes(5),
#else
        new HttpClientHandler
        {
#endif
            AllowAutoRedirect = false,
            AutomaticDecompression = System.Net.DecompressionMethods.GZip | System.Net.DecompressionMethods.Deflate
        };
    }

    private HttpClient CreateStreamingHttpClient(TimeSpan? readTimeout = null, ILogger? transferLogger = null)
    {
        var handler = CreateTransport();
        if (transferLogger != null)
        {
            handler = new RetryHandler(handler, RetryOptions, transferLogger, transfersOnly: true);
        }
        HttpMessageHandler pipeline = new ProtectedRedirectHandler(handler);
        if (readTimeout is { } timeout)
        {
            pipeline = new StreamReadTimeoutHandler(pipeline, timeout);
        }

        var client = new HttpClient(pipeline)
        {
            Timeout = Timeout.InfiniteTimeSpan
        };

        client.DefaultRequestHeaders.UserAgent.ParseAdd(UserAgent);

        foreach (var header in Headers)
        {
            client.DefaultRequestHeaders.TryAddWithoutValidation(header.Key, header.Value);
        }

        ApplyClientIpDefaultHeader(client);

        return client;
    }

    // Use a custom header because intermediaries can rewrite standard forwarded headers.
    private static void ApplyClientIpDefaultHeader(HttpClient client)
    {
        if (client.DefaultRequestHeaders.Contains(Constants.ClientIpHeader))
        {
            return;
        }

        var clientIp = ClientIpDetector.ClientIp();
        if (!string.IsNullOrEmpty(clientIp))
        {
            client.DefaultRequestHeaders.TryAddWithoutValidation(Constants.ClientIpHeader, clientIp);
        }
    }

    private static (ConnectionProtocol?, string) NormalizeDomainBase(string input)
    {
        // Accept a full URL and preserve its path prefix (if any)
        if (input.StartsWith("http://", StringComparison.OrdinalIgnoreCase) ||
            input.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
        {
            var uri = new Uri(input);
            var protocol = uri.Scheme.Equals("https", StringComparison.OrdinalIgnoreCase)
                ? ConnectionProtocol.Https
                : ConnectionProtocol.Http;

            var baseUrl = $"{uri.Scheme}://{uri.Authority}{uri.AbsolutePath}";
            return (protocol, StripV1Suffix(baseUrl.TrimEnd('/')));
        }

        // No scheme: treat as "host[:port]" or "host[:port]/prefix"
        return (null, StripV1Suffix(input.TrimEnd('/')));
    }

    private static string StripV1Suffix(string s)
    {
        var trimmed = s.TrimEnd('/');
        return trimmed.EndsWith("/v1", StringComparison.OrdinalIgnoreCase)
            ? trimmed[..^3]
            : trimmed;
    }
}
