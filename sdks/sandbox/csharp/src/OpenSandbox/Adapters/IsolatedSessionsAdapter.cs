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
using OpenSandbox.Config;
using OpenSandbox.Core;
using OpenSandbox.Internal;
using OpenSandbox.Models;
using OpenSandbox.Services;
using Microsoft.Extensions.Logging;

namespace OpenSandbox.Adapters;

internal sealed class IsolationSessionHandle : IIsolationSession
{
    private readonly IsolatedSessionsAdapter _adapter;
    private ISandboxFiles? _files;

    public IsolationSessionHandle(IsolatedSessionInfo info, IsolatedSessionsAdapter adapter)
    {
        Info = info;
        _adapter = adapter;
    }

    public string SessionId => Info.SessionId;
    public IsolatedSessionInfo Info { get; }

    public ISandboxFiles Files
    {
        get
        {
            _files ??= _adapter.CreateFilesForSession(Info.SessionId);
            return _files;
        }
    }

    public Task<Execution> RunAsync(
        string code, IsolatedRunOpts? opts = null, ExecutionHandlers? handlers = null,
        CancellationToken cancellationToken = default)
        => _adapter.RunInternalAsync(SessionId, code, opts, handlers, cancellationToken);

    public Task<IsolatedBackgroundRun> RunBackgroundAsync(
        string code, IsolatedRunOpts? opts = null, CancellationToken cancellationToken = default)
        => _adapter.RunBackgroundInternalAsync(SessionId, code, opts, cancellationToken);

    public Task<IsolatedRunStatus> GetRunStatusAsync(
        string runId, CancellationToken cancellationToken = default)
        => _adapter.RunStatusInternalAsync(SessionId, runId, cancellationToken);

    public Task<RunLogs> GetRunLogsAsync(
        string runId, long cursor = 0, CancellationToken cancellationToken = default)
        => _adapter.RunLogsInternalAsync(SessionId, runId, cursor, cancellationToken);

    public Task<IsolatedSessionState> GetAsync(CancellationToken cancellationToken = default)
        => _adapter.GetInternalAsync(SessionId, cancellationToken);

    public Task DeleteAsync(CancellationToken cancellationToken = default)
        => _adapter.DeleteInternalAsync(SessionId, cancellationToken);
}

internal sealed class IsolatedSessionsAdapter : IIsolatedSessions
{
    private const string TailCursorHeader = "EXECD-ISOLATED-TAIL-CURSOR";

    private readonly HttpClient _httpClient;
    private readonly HttpClient? _transferHttpClient;
    private readonly TimeSpan? _transferHeaderTimeout;
    private readonly HttpClient _sseHttpClient;
    internal readonly string _baseUrl;
    internal readonly IReadOnlyDictionary<string, string> _headers;
    private readonly ILogger _logger;

    private static readonly JsonSerializerOptions JsonOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        DefaultIgnoreCondition = System.Text.Json.Serialization.JsonIgnoreCondition.WhenWritingNull
    };

    /// <summary>
    /// Like <see cref="Internal.HttpClientWrapper"/>, raises a typed
    /// <see cref="SandboxApiException"/> on an empty or malformed body.
    /// </summary>
    private static T DeserializeBody<T>(string body, string operation) where T : class
    {
        if (string.IsNullOrEmpty(body))
        {
            throw new SandboxApiException(
                message: $"{operation} returned an unexpected empty response body",
                statusCode: 200,
                error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, "Unexpected empty response body"),
                rawBody: body);
        }
        try
        {
            return JsonSerializer.Deserialize<T>(body, JsonOptions)
                ?? throw new SandboxApiException(
                    message: $"{operation} returned an unexpected response body",
                    statusCode: 200,
                    error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, "Unexpected response body"),
                    rawBody: body);
        }
        catch (JsonException ex)
        {
            throw new SandboxApiException(
                message: $"{operation} returned a malformed response body: {ex.Message}",
                statusCode: 200,
                error: new SandboxError(SandboxErrorCodes.UnexpectedResponse, "Malformed response body"),
                rawBody: body,
                innerException: ex);
        }
    }

    private readonly WakeRetryOptions? _wakeRetry;
    private readonly HttpClientWrapper _client;

    public IsolatedSessionsAdapter(
        HttpClient httpClient,
        HttpClient sseHttpClient,
        string baseUrl,
        IReadOnlyDictionary<string, string> headers,
        ILogger logger,
        HttpClient? transferHttpClient = null,
        TimeSpan? transferHeaderTimeout = null,
        WakeRetryOptions? wakeRetry = null)
    {
        _httpClient = httpClient ?? throw new ArgumentNullException(nameof(httpClient));
        _transferHttpClient = transferHttpClient;
        _transferHeaderTimeout = transferHeaderTimeout;
        _sseHttpClient = sseHttpClient ?? throw new ArgumentNullException(nameof(sseHttpClient));
        _baseUrl = baseUrl?.TrimEnd('/') ?? throw new ArgumentNullException(nameof(baseUrl));
        _headers = headers ?? new Dictionary<string, string>();
        _logger = logger ?? throw new ArgumentNullException(nameof(logger));
        _wakeRetry = wakeRetry;
        _client = new HttpClientWrapper(
            _httpClient,
            _baseUrl,
            _headers,
            _logger,
            _transferHttpClient,
            _transferHeaderTimeout,
            _wakeRetry);
    }

    public async Task<IIsolationSession> CreateAsync(
        CreateIsolatedSessionRequest request,
        CancellationToken cancellationToken = default)
    {
        var url = $"{_baseUrl}/v1/isolated/session";
        var json = JsonSerializer.Serialize(request, JsonOptions);

        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Post, url)
                {
                    Content = new StringContent(json, Encoding.UTF8, "application/json")
                };
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "create isolated session", cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        var info = DeserializeBody<IsolatedSessionInfo>(body, "create isolated session");
        return new IsolationSessionHandle(info, this);
    }

    public async Task<IIsolationSession> AttachAsync(
        string sessionId,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new ArgumentException("sessionId cannot be empty", nameof(sessionId));
        }

        var state = await GetStateAsync(sessionId, "attach isolated session", cancellationToken)
            .ConfigureAwait(false);
        // Build an IsolatedSessionInfo from the SessionState response. The
        // creation-parameter echo fields are additive/optional; older execd
        // builds omit them. Missing fields remain null on the info so the
        // handle is still usable via sessionId for RunAsync/GetAsync/DeleteAsync.
        var info = new IsolatedSessionInfo(
            SessionId: sessionId,
            CreatedAt: state.CreatedAt,
            Profile: state.Profile,
            Workspace: state.Workspace,
            Overlays: state.Overlays,
            ExtraWritable: state.ExtraWritable,
            Binds: state.Binds,
            ShareNet: state.ShareNet,
            EnvPassthrough: state.EnvPassthrough,
            Uid: state.Uid,
            Gid: state.Gid,
            UidMode: state.UidMode,
            IdleTimeoutSeconds: state.IdleTimeoutSeconds);
        return new IsolationSessionHandle(info, this);
    }

    internal Task<IsolatedSessionState> GetInternalAsync(
        string sessionId, CancellationToken cancellationToken = default)
        => GetStateAsync(sessionId, "get isolated session", cancellationToken);

    private async Task<IsolatedSessionState> GetStateAsync(
        string sessionId, string operation, CancellationToken cancellationToken)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}";
        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Get, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, operation, cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        return DeserializeBody<IsolatedSessionState>(body, operation);
    }

    internal async Task<Execution> RunInternalAsync(
        string sessionId, string code, IsolatedRunOpts? opts = null,
        ExecutionHandlers? handlers = null, CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }
        if (string.IsNullOrWhiteSpace(code))
        {
            throw new InvalidArgumentException("code cannot be empty");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}/run";
        var bodyObj = new Dictionary<string, object> { ["code"] = code };
        if (opts?.Envs != null) bodyObj["envs"] = opts.Envs;
        if (opts?.TimeoutSeconds != null) bodyObj["timeout_seconds"] = opts.TimeoutSeconds;

        var json = JsonSerializer.Serialize(bodyObj, JsonOptions);
        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Post, url)
                {
                    Content = new StringContent(json, Encoding.UTF8, "application/json")
                };
                httpRequest.Headers.Accept.ParseAdd("text/event-stream");
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken,
            (req, ct) => _sseHttpClient.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, ct)).ConfigureAwait(false);

        var execution = new Execution();
        var dispatcher = new ExecutionEventDispatcher(execution, handlers);

        await foreach (var ev in SseParser.ParseJsonEventStreamAsync<ServerStreamEvent>(
            response, "run in isolated session failed", cancellationToken).ConfigureAwait(false))
        {
            await dispatcher.DispatchAsync(ev).ConfigureAwait(false);
        }

        if (execution.Complete == null && execution.Error == null)
        {
            throw new SandboxException(
                "Foreground command stream ended without a terminal event",
                error: new SandboxError(SandboxErrorCodes.CommandStreamIncomplete));
        }

        execution.ExitCode = InferExitCode(execution);
        return execution;
    }

    internal async Task<IsolatedBackgroundRun> RunBackgroundInternalAsync(
        string sessionId, string code, IsolatedRunOpts? opts = null,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }
        if (string.IsNullOrWhiteSpace(code))
        {
            throw new InvalidArgumentException("code cannot be empty");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}/run";
        var bodyObj = new Dictionary<string, object> { ["code"] = code, ["background"] = true };
        if (opts?.Envs != null) bodyObj["envs"] = opts.Envs;
        // timeout_seconds is foreground-only and deliberately not sent.

        var json = JsonSerializer.Serialize(bodyObj, JsonOptions);

        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Post, url)
                {
                    Content = new StringContent(json, Encoding.UTF8, "application/json")
                };
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        if (response.StatusCode != HttpStatusCode.Accepted)
        {
            var errorBody = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
            throw BuildOperationApiException(response, "run background in isolated session", errorBody);
        }
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        return DeserializeBody<IsolatedBackgroundRun>(body, "start isolated background run");
    }

    internal async Task<IsolatedRunStatus> RunStatusInternalAsync(
        string sessionId, string runId, CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }
        if (string.IsNullOrWhiteSpace(runId))
        {
            throw new InvalidArgumentException("runId cannot be empty");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}" +
                  $"/runs/{Uri.EscapeDataString(runId)}";

        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Get, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "get isolated run status", cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        return DeserializeBody<IsolatedRunStatus>(body, "get isolated run status");
    }

    internal async Task<RunLogs> RunLogsInternalAsync(
        string sessionId, string runId, long cursor = 0,
        CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }
        if (string.IsNullOrWhiteSpace(runId))
        {
            throw new InvalidArgumentException("runId cannot be empty");
        }
        if (cursor < 0)
        {
            throw new InvalidArgumentException("cursor cannot be negative");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}" +
                  $"/runs/{Uri.EscapeDataString(runId)}/logs";
        if (cursor > 0) url += $"?cursor={cursor}";

        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Get, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "get isolated run logs", cancellationToken).ConfigureAwait(false);
        var bytes = await HttpClientWrapper.ReadContentBytesAsync(response.Content, cancellationToken).ConfigureAwait(false);
        var text = Encoding.UTF8.GetString(bytes);

        var cursorHeader = response.Headers.TryGetValues(TailCursorHeader, out var values)
            ? values.FirstOrDefault()
            : null;
        var nextCursor = long.TryParse(cursorHeader, out var parsedCursor)
            ? parsedCursor
            : cursor + bytes.Length;

        return new RunLogs(text, nextCursor);
    }

    internal async Task DeleteInternalAsync(
        string sessionId, CancellationToken cancellationToken = default)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }

        var url = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}";
        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Delete, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "delete isolated session", cancellationToken).ConfigureAwait(false);
    }

    public async Task<IsolatedCapabilities> CapabilitiesAsync(
        CancellationToken cancellationToken = default)
    {
        var url = $"{_baseUrl}/v1/isolated/capabilities";
        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Get, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "get isolated capabilities", cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        return DeserializeBody<IsolatedCapabilities>(body, "get isolation capabilities");
    }

    public async Task<IReadOnlyList<IsolatedSessionSummary>> ListAsync(
        CancellationToken cancellationToken = default)
    {
        var url = $"{_baseUrl}/v1/isolated/sessions";
        using var response = await _client.SendWithWakeRetryAsync(
            () =>
            {
                var httpRequest = new HttpRequestMessage(HttpMethod.Get, url);
                ApplyHeaders(httpRequest);
                return httpRequest;
            },
            cancellationToken).ConfigureAwait(false);
        await EnsureSuccessAsync(response, "list isolated sessions", cancellationToken).ConfigureAwait(false);
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        var result = DeserializeBody<ListIsolatedSessionsResponse>(body, "list isolated sessions");
        return result.Sessions ?? new List<IsolatedSessionSummary>();
    }

    internal ISandboxFiles CreateFilesForSession(string sessionId)
    {
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            throw new InvalidArgumentException("sessionId cannot be empty");
        }

        var sessionBaseUrl = $"{_baseUrl}/v1/isolated/session/{Uri.EscapeDataString(sessionId)}";
        var clientWrapper = new HttpClientWrapper(
            _httpClient, sessionBaseUrl, _headers,
            _logger, _transferHttpClient, _transferHeaderTimeout, _wakeRetry);
        return new FilesystemAdapter(clientWrapper, sessionBaseUrl, _headers);
    }

    private void ApplyHeaders(HttpRequestMessage request)
    {
        foreach (var header in _headers)
        {
            request.Headers.TryAddWithoutValidation(header.Key, header.Value);
        }
    }

    private static async Task EnsureSuccessAsync(
        HttpResponseMessage response,
        string operation,
        CancellationToken cancellationToken)
    {
        if (response.IsSuccessStatusCode) return;
        var body = await HttpClientWrapper.ReadContentStringAsync(response.Content, cancellationToken).ConfigureAwait(false);
        throw BuildOperationApiException(response, operation, body);
    }

    private static SandboxApiException BuildOperationApiException(
        HttpResponseMessage response,
        string operation,
        string body)
    {
        var parsed = HttpClientWrapper.CreateApiException(response, body);
        var message = $"{operation} failed. Status: {(int)response.StatusCode}, Body: {body}";
        return new SandboxApiException(
            message: message,
            statusCode: (int)response.StatusCode,
            requestId: parsed.RequestId,
            rawBody: parsed.RawBody,
            error: new SandboxError(parsed.Error.Code, parsed.Error.Message));
    }

    private static int? InferExitCode(Execution execution)
    {
        if (execution.Error != null)
        {
            if (execution.Error.ExitCode.HasValue)
                return execution.Error.ExitCode.Value;
            if (int.TryParse(execution.Error.Value?.Trim(), out var code))
                return code;
            return null;
        }
        if (execution.Complete != null) return 0;
        return null;
    }
}
