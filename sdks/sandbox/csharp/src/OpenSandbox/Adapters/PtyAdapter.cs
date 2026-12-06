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
#if !NET7_0_OR_GREATER
using System.Net.Security;
using System.Net.Sockets;
using System.Reflection;
using System.Runtime.ExceptionServices;
using System.Security.Cryptography;
using System.Text;
#endif
using System.Net.WebSockets;
using System.Text.RegularExpressions;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Abstractions;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;

namespace OpenSandbox.Adapters;

/// <summary>
/// Adapter implementing <see cref="IExecdPty"/> over execd REST and WebSocket endpoints.
/// </summary>
internal sealed class PtyAdapter : IExecdPty
{
    private const int MaxWebSocketRedirects = 20;

    private static readonly Regex HandshakeStatusCodePattern = new(
        @"status code '(\d{3})'",
        RegexOptions.Compiled | RegexOptions.CultureInvariant);

#if !NET7_0_OR_GREATER
    private const string Rfc6455Guid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

    private static readonly MethodInfo? ConnectWithInvokerMethod =
        typeof(ClientWebSocket).GetMethod(
            "ConnectAsync",
            new[] { typeof(Uri), typeof(HttpMessageInvoker), typeof(CancellationToken) });
#endif

    private readonly HttpClientWrapper _clientWrapper;
    private readonly HttpMessageInvoker _wsInvoker;
    private readonly string _baseUrl;
    private readonly IReadOnlyDictionary<string, string> _headers;
    private readonly string _userAgent;
    private readonly TimeSpan _defaultConnectTimeout;
    private readonly ILogger _logger;

    public PtyAdapter(
        HttpClientWrapper clientWrapper,
        string baseUrl,
        IReadOnlyDictionary<string, string> headers,
        string userAgent,
        TimeSpan defaultConnectTimeout,
        ILogger? logger = null)
    {
        _clientWrapper = clientWrapper ?? throw new ArgumentNullException(nameof(clientWrapper));
        _baseUrl = baseUrl?.TrimEnd('/') ?? throw new ArgumentNullException(nameof(baseUrl));
        _headers = headers ?? throw new ArgumentNullException(nameof(headers));
        _userAgent = string.IsNullOrWhiteSpace(userAgent) ? Constants.DefaultUserAgent : userAgent;
        _defaultConnectTimeout = defaultConnectTimeout;
        _logger = logger ?? NullLogger.Instance;
#if NET7_0_OR_GREATER
        _wsInvoker = new HttpMessageInvoker(
            new WebSocketProtectedRedirectHandler(new SocketsHttpHandler { AllowAutoRedirect = false }),
            disposeHandler: true);
#else
        _wsInvoker = new HttpMessageInvoker(
            new WebSocketProtectedRedirectHandler(new HttpClientHandler { AllowAutoRedirect = false }),
            disposeHandler: true);
#endif
    }

    public Task<PtySession> CreateAsync(
        CreatePtySessionOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        var body = options ?? new CreatePtySessionOptions();
        return _clientWrapper.PostAsync<PtySession>("/pty", body, cancellationToken);
    }

    public Task<PtySessionStatus> GetStatusAsync(
        string sessionId,
        CancellationToken cancellationToken = default)
    {
        ValidateSessionId(sessionId);
        return _clientWrapper.GetAsync<PtySessionStatus>(
            $"/pty/{Uri.EscapeDataString(sessionId)}",
            cancellationToken: cancellationToken);
    }

    public Task DeleteAsync(
        string sessionId,
        CancellationToken cancellationToken = default)
    {
        ValidateSessionId(sessionId);
        return _clientWrapper.DeleteAsync(
            $"/pty/{Uri.EscapeDataString(sessionId)}",
            cancellationToken: cancellationToken);
    }

    public async Task<PtyConnection> ConnectAsync(
        string sessionId,
        PtyConnectOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        var wsUri = BuildWebSocketUri(_baseUrl, sessionId, options);
        var timeout = options?.ConnectTimeout ?? _defaultConnectTimeout;
        CancellationTokenSource? timeoutCts = null;
        CancellationTokenSource? linkedCts = null;
        var effectiveToken = cancellationToken;
        if (timeout > TimeSpan.Zero)
        {
            timeoutCts = new CancellationTokenSource(timeout);
            linkedCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken, timeoutCts.Token);
            effectiveToken = linkedCts.Token;
        }

#if !NET7_0_OR_GREATER
        if (ConnectWithInvokerMethod is null)
        {
            try
            {
                _logger.LogDebug("Connecting PTY WebSocket (legacy guarded transport): {WsUri}", wsUri);
                var legacyWs = await ConnectLegacyGuardedAsync(wsUri, effectiveToken).ConfigureAwait(false);
                return new PtyConnection(legacyWs);
            }
            catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
            {
                throw;
            }
            catch (OperationCanceledException ex) when (timeoutCts is { IsCancellationRequested: true })
            {
                throw new SandboxInternalException($"PTY WebSocket handshake timed out after {timeout}.", ex);
            }
            catch (Exception ex) when (ex is not SandboxException)
            {
                throw new SandboxInternalException($"PTY WebSocket handshake failed: {ex.Message}", ex);
            }
            finally
            {
                linkedCts?.Dispose();
                timeoutCts?.Dispose();
            }
        }
#endif

        var ws = new ClientWebSocket();
        ws.Options.AddSubProtocol(PtyConstants.WebSocketProtocol);

#if NET7_0_OR_GREATER
        ws.Options.CollectHttpResponseDetails = true;
#endif

        var hasUserAgent = false;
        foreach (var kv in _headers)
        {
            if (string.Equals(kv.Key, "User-Agent", StringComparison.OrdinalIgnoreCase))
            {
                hasUserAgent = true;
            }

            ws.Options.SetRequestHeader(kv.Key, kv.Value);
        }

        if (!hasUserAgent)
        {
            ws.Options.SetRequestHeader("User-Agent", _userAgent);
        }

        try
        {
            _logger.LogDebug("Connecting PTY WebSocket: {WsUri}", wsUri);
#if NET7_0_OR_GREATER
            await ws.ConnectAsync(wsUri, _wsInvoker, effectiveToken).ConfigureAwait(false);
#else
            Task connectTask;
            try
            {
                connectTask = (Task)ConnectWithInvokerMethod!.Invoke(
                    ws,
                    new object[] { wsUri, _wsInvoker, effectiveToken })!;
            }
            catch (TargetInvocationException tie) when (tie.InnerException is not null)
            {
                ExceptionDispatchInfo.Capture(tie.InnerException).Throw();
                throw;
            }

            await connectTask.ConfigureAwait(false);
#endif
            return new PtyConnection(ws);
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            ws.Dispose();
            throw;
        }
        catch (OperationCanceledException ex) when (timeoutCts is { IsCancellationRequested: true })
        {
            ws.Dispose();
            throw new SandboxInternalException($"PTY WebSocket handshake timed out after {timeout}.", ex);
        }
        catch (WebSocketException ex)
        {
            var statusCode = ExtractHttpStatusCode(ws, ex);
            ws.Dispose();
            if (statusCode is >= 400)
            {
                throw new SandboxApiException(
                    message: $"PTY WebSocket handshake rejected with HTTP {statusCode}: {ex.Message}",
                    statusCode: statusCode.Value,
                    innerException: ex,
                    error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, ex.Message));
            }

            throw new SandboxInternalException($"PTY WebSocket handshake failed: {ex.Message}", ex);
        }
        catch (Exception ex) when (ex is not SandboxException)
        {
            ws.Dispose();
            throw new SandboxInternalException($"PTY WebSocket handshake failed: {ex.Message}", ex);
        }
        finally
        {
            linkedCts?.Dispose();
            timeoutCts?.Dispose();
        }
    }

#if !NET7_0_OR_GREATER
    private async Task<WebSocket> ConnectLegacyGuardedAsync(Uri initialUri, CancellationToken cancellationToken)
    {
        var originUri = initialUri;
        var currentUri = initialUri;
        var currentHeaders = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        foreach (var kv in _headers)
        {
            currentHeaders[kv.Key] = kv.Value;
        }

        if (!currentHeaders.ContainsKey("User-Agent"))
        {
            currentHeaders["User-Agent"] = _userAgent;
        }

        for (var hop = 0; hop < MaxWebSocketRedirects; hop++)
        {
            cancellationToken.ThrowIfCancellationRequested();
            var tcp = new TcpClient();
            Stream? stream = null;
            var cancelReg = cancellationToken.Register(() =>
            {
                try
                {
                    stream?.Dispose();
                }
                catch
                {
                    // Ignore disposal race on cancellation.
                }

                try
                {
                    tcp.Close();
                }
                catch
                {
                    // Ignore close race on cancellation.
                }
            });

            try
            {
                await tcp.ConnectAsync(currentUri.DnsSafeHost, EffectivePort(currentUri)).ConfigureAwait(false);
                stream = tcp.GetStream();
                if (IsSecureWsOrHttpScheme(currentUri.Scheme))
                {
                    var ssl = new SslStream(stream, leaveInnerStreamOpen: false);
                    stream = ssl;
                    await ssl.AuthenticateAsClientAsync(currentUri.DnsSafeHost).ConfigureAwait(false);
                }

                var keyBytes = new byte[16];
                using (var rng = RandomNumberGenerator.Create())
                {
                    rng.GetBytes(keyBytes);
                }

                var wsKey = Convert.ToBase64String(keyBytes);
                var defaultPort = IsSecureWsOrHttpScheme(currentUri.Scheme) ? 443 : 80;
                var port = EffectivePort(currentUri);
                var hostHeader = port == defaultPort
                    ? currentUri.Host
                    : $"{currentUri.Host}:{port.ToString(CultureInfo.InvariantCulture)}";

                var sb = new StringBuilder();
                sb.Append("GET ").Append(currentUri.PathAndQuery).Append(" HTTP/1.1\r\n");
                sb.Append("Host: ").Append(hostHeader).Append("\r\n");
                sb.Append("Upgrade: websocket\r\n");
                sb.Append("Connection: Upgrade\r\n");
                sb.Append("Sec-WebSocket-Key: ").Append(wsKey).Append("\r\n");
                sb.Append("Sec-WebSocket-Version: 13\r\n");
                sb.Append("Sec-WebSocket-Protocol: ").Append(PtyConstants.WebSocketProtocol).Append("\r\n");
                foreach (var kv in currentHeaders)
                {
                    sb.Append(kv.Key).Append(": ").Append(kv.Value).Append("\r\n");
                }

                sb.Append("\r\n");
                var reqBytes = Encoding.ASCII.GetBytes(sb.ToString());
                await stream.WriteAsync(reqBytes, 0, reqBytes.Length, cancellationToken).ConfigureAwait(false);
                await stream.FlushAsync(cancellationToken).ConfigureAwait(false);

                var (statusCode, respHeaders) = await ReadHttpResponseHeadersAsync(stream, cancellationToken).ConfigureAwait(false);
                if (statusCode is 300 or 301 or 302 or 303 or 307 or 308 &&
                    respHeaders.TryGetValue("Location", out var location) &&
                    TryResolveWebSocketRedirectUri(currentUri, location, out var nextUri))
                {
                    cancelReg.Dispose();
                    stream.Dispose();
                    tcp.Close();
                    if (!SameWebSocketOrigin(originUri, nextUri))
                    {
                        foreach (var k in currentHeaders.Keys.Where(IsProtectedHeader).ToArray())
                        {
                            currentHeaders.Remove(k);
                        }
                    }

                    currentUri = CoerceSchemeFamily(nextUri, useWsSchemes: true);
                    continue;
                }

                if (statusCode != 101)
                {
                    cancelReg.Dispose();
                    stream.Dispose();
                    tcp.Close();
                    if (statusCode >= 400)
                    {
                        throw new SandboxApiException(
                            message: $"PTY WebSocket handshake rejected with HTTP {statusCode}.",
                            statusCode: statusCode,
                            error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, $"HTTP {statusCode}"));
                    }

                    throw new SandboxInternalException($"Unexpected HTTP status {statusCode} during PTY WebSocket handshake.");
                }

                string expectedAccept;
                using (var sha1 = SHA1.Create())
                {
                    expectedAccept = Convert.ToBase64String(
                        sha1.ComputeHash(Encoding.ASCII.GetBytes(wsKey + Rfc6455Guid)));
                }

                if (!respHeaders.TryGetValue("Sec-WebSocket-Accept", out var actualAccept) ||
                    !string.Equals(actualAccept, expectedAccept, StringComparison.Ordinal))
                {
                    cancelReg.Dispose();
                    stream.Dispose();
                    tcp.Close();
                    throw new SandboxInternalException("Invalid Sec-WebSocket-Accept header in PTY WebSocket handshake.");
                }

                // Handshake completed; release handshake-scoped cancellation registration so post-connect
                // cancellation of ConnectAsync's timeout CTS does not close the established stream.
                cancelReg.Dispose();
                cancellationToken.ThrowIfCancellationRequested();

                return WebSocket.CreateClientWebSocket(
                    stream,
                    PtyConstants.WebSocketProtocol,
                    16 * 1024,
                    16 * 1024,
                    TimeSpan.FromSeconds(30),
                    useZeroMaskingKey: false,
                    WebSocket.CreateClientBuffer(16 * 1024, 16 * 1024));
            }
            catch (Exception ex)
            {
                cancelReg.Dispose();
                stream?.Dispose();
                tcp.Close();
                if (cancellationToken.IsCancellationRequested && ex is not OperationCanceledException)
                {
                    throw new OperationCanceledException(cancellationToken);
                }

                throw;
            }
        }

        throw new SandboxInternalException($"Exceeded maximum WebSocket redirects ({MaxWebSocketRedirects}).");
    }

    private static async Task<(int StatusCode, Dictionary<string, string> Headers)> ReadHttpResponseHeadersAsync(
        Stream stream,
        CancellationToken cancellationToken)
    {
        var bytes = new List<byte>(512);
        var one = new byte[1];
        while (bytes.Count < 65536)
        {
            var n = await stream.ReadAsync(one, 0, 1, cancellationToken).ConfigureAwait(false);
            if (n == 0)
            {
                break;
            }

            bytes.Add(one[0]);
            var count = bytes.Count;
            if (count >= 4 &&
                bytes[count - 4] == (byte)'\r' &&
                bytes[count - 3] == (byte)'\n' &&
                bytes[count - 2] == (byte)'\r' &&
                bytes[count - 1] == (byte)'\n')
            {
                break;
            }
        }

        var raw = Encoding.ASCII.GetString(bytes.ToArray());
        var lines = raw.Split(new[] { "\r\n" }, StringSplitOptions.RemoveEmptyEntries);
        if (lines.Length == 0)
        {
            throw new SandboxInternalException("Empty HTTP response during PTY WebSocket handshake.");
        }

        var statusParts = lines[0].Split(' ');
        if (statusParts.Length < 2 ||
            !int.TryParse(statusParts[1], NumberStyles.Integer, CultureInfo.InvariantCulture, out var statusCode))
        {
            throw new SandboxInternalException($"Malformed HTTP status line '{lines[0]}' during PTY WebSocket handshake.");
        }

        var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        for (var i = 1; i < lines.Length; i++)
        {
            var idx = lines[i].IndexOf(':');
            if (idx > 0)
            {
                headers[lines[i].Substring(0, idx).Trim()] = lines[i].Substring(idx + 1).Trim();
            }
        }

        return (statusCode, headers);
    }
#endif

    internal static Uri BuildWebSocketUri(
        string baseUrl,
        string sessionId,
        PtyConnectOptions? options)
    {
        ValidateSessionId(sessionId);
        if (options?.Since is < 0)
        {
            throw new InvalidArgumentException("Since must be non-negative.");
        }

        if (options?.ConnectTimeout is { } connectTimeout && connectTimeout <= TimeSpan.Zero)
        {
            throw new InvalidArgumentException("ConnectTimeout must be positive when specified.");
        }

        if (!Uri.TryCreate(baseUrl, UriKind.Absolute, out var baseUri))
        {
            throw new InvalidArgumentException($"Invalid execd base URL '{baseUrl}'.");
        }

        var builder = new UriBuilder(baseUri);
        builder.Scheme = builder.Scheme.ToLowerInvariant() switch
        {
            "http" => "ws",
            "https" => "wss",
            "ws" => "ws",
            "wss" => "wss",
            _ => throw new InvalidArgumentException($"Unsupported scheme '{builder.Scheme}' for PTY WebSocket.")
        };

        var basePath = builder.Path.TrimEnd('/');
        builder.Path = $"{basePath}/pty/{Uri.EscapeDataString(sessionId)}/ws";

        var queryParts = new List<string>();
        var existingQuery = builder.Query.TrimStart('?');
        if (!string.IsNullOrEmpty(existingQuery))
        {
            queryParts.Add(existingQuery);
        }

        if (options is not null)
        {
            if (!options.Pty)
            {
                queryParts.Add("pty=0");
            }

            if (options.Since.HasValue)
            {
                queryParts.Add("since=" + options.Since.Value.ToString(CultureInfo.InvariantCulture));
            }

            if (options.Takeover)
            {
                queryParts.Add("takeover=1");
            }

            if (options.Mode == PtySessionRole.Viewer)
            {
                queryParts.Add("mode=viewer");
            }
        }

        builder.Query = string.Join("&", queryParts);
        return builder.Uri;
    }

    private static void ValidateSessionId(string sessionId)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty.");
        }
    }

    private static int? ExtractHttpStatusCode(ClientWebSocket ws, WebSocketException ex)
    {
#if NET7_0_OR_GREATER
        var code = (int)ws.HttpStatusCode;
        if (code >= 400)
        {
            return code;
        }
#else
        _ = ws;
#endif
        var match = HandshakeStatusCodePattern.Match(ex.Message ?? string.Empty);
        if (match.Success && int.TryParse(match.Groups[1].Value, NumberStyles.Integer, CultureInfo.InvariantCulture, out var parsed))
        {
            return parsed;
        }

        return null;
    }

    private static bool IsProtectedHeader(string name) =>
        string.Equals(name, "Authorization", StringComparison.OrdinalIgnoreCase) ||
        name.StartsWith("OPEN-SANDBOX-", StringComparison.OrdinalIgnoreCase) ||
        name.StartsWith("OPENSANDBOX-", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(name, "X-EXECD-ACCESS-TOKEN", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(name, "X-API-Key", StringComparison.OrdinalIgnoreCase);

    private static bool IsWsScheme(string scheme) =>
        string.Equals(scheme, "ws", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(scheme, "wss", StringComparison.OrdinalIgnoreCase);

    private static bool IsSupportedWsOrHttpScheme(string scheme) =>
        IsWsScheme(scheme) ||
        string.Equals(scheme, "http", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(scheme, "https", StringComparison.OrdinalIgnoreCase);

    private static bool IsSecureWsOrHttpScheme(string scheme) =>
        string.Equals(scheme, "wss", StringComparison.OrdinalIgnoreCase) ||
        string.Equals(scheme, "https", StringComparison.OrdinalIgnoreCase);

    private static int EffectivePort(Uri uri)
    {
        if (uri.Port > 0)
        {
            return uri.Port;
        }

        return IsSecureWsOrHttpScheme(uri.Scheme) ? 443 : 80;
    }

    private static bool SameWebSocketOrigin(Uri source, Uri target) =>
        IsSecureWsOrHttpScheme(source.Scheme) == IsSecureWsOrHttpScheme(target.Scheme) &&
        string.Equals(source.IdnHost, target.IdnHost, StringComparison.OrdinalIgnoreCase) &&
        EffectivePort(source) == EffectivePort(target);

    private static Uri CoerceSchemeFamily(Uri uri, bool useWsSchemes)
    {
        var secure = IsSecureWsOrHttpScheme(uri.Scheme);
        var desired = useWsSchemes ? (secure ? "wss" : "ws") : (secure ? "https" : "http");
        if (string.Equals(uri.Scheme, desired, StringComparison.OrdinalIgnoreCase))
        {
            return uri;
        }

        var builder = new UriBuilder(uri) { Scheme = desired };
        if (uri.IsDefaultPort)
        {
            builder.Port = -1;
        }

        return builder.Uri;
    }

    private static bool TryResolveWebSocketRedirectUri(Uri currentUri, string? rawLocation, out Uri resolved)
    {
        resolved = null!;
        if (string.IsNullOrWhiteSpace(rawLocation))
        {
            return false;
        }

        var httpEquivBase = CoerceSchemeFamily(currentUri, useWsSchemes: false);
        if (!Uri.TryCreate(rawLocation, UriKind.RelativeOrAbsolute, out var candidate))
        {
            return false;
        }

        if (!candidate.IsAbsoluteUri && !Uri.TryCreate(httpEquivBase, candidate, out candidate))
        {
            return false;
        }

        if (!candidate.IsAbsoluteUri || !IsSupportedWsOrHttpScheme(candidate.Scheme))
        {
            return false;
        }

        // Reject Secure -> Insecure protocol downgrades (wss/https -> ws/http).
        if (IsSecureWsOrHttpScheme(currentUri.Scheme) && !IsSecureWsOrHttpScheme(candidate.Scheme))
        {
            return false;
        }

        resolved = candidate;
        return true;
    }

    private sealed class WebSocketProtectedRedirectHandler : DelegatingHandler
    {
        internal WebSocketProtectedRedirectHandler(HttpMessageHandler innerHandler)
            : base(innerHandler)
        {
        }

        protected override async Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
        {
            var initialUri = request.RequestUri!;
            var useWsSchemes = IsWsScheme(initialUri.Scheme);
            var response = await base.SendAsync(request, cancellationToken).ConfigureAwait(false);

            for (var redirects = 0; redirects < MaxWebSocketRedirects; redirects++)
            {
                var status = (int)response.StatusCode;
                if (status is not (300 or 301 or 302 or 303 or 307 or 308))
                {
                    break;
                }

                var rawLocation = response.Headers.Location?.OriginalString;
                if (!TryResolveWebSocketRedirectUri(request.RequestUri!, rawLocation, out var nextUri))
                {
                    break;
                }

                response.Dispose();
                if (!SameWebSocketOrigin(initialUri, nextUri))
                {
                    StripProtectedHeaders(request.Headers);
                    if (request.Content is not null)
                    {
                        StripProtectedHeaders(request.Content.Headers);
                    }
                }

                request.Headers.Authorization = null;
                request.RequestUri = CoerceSchemeFamily(nextUri, useWsSchemes);
                response = await base.SendAsync(request, cancellationToken).ConfigureAwait(false);
            }

            return response;
        }

        private static void StripProtectedHeaders(HttpHeaders headers)
        {
            foreach (var name in headers.Select(h => h.Key).Where(IsProtectedHeader).ToArray())
            {
                headers.Remove(name);
            }
        }
    }
}
