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

using System.Diagnostics;
using System.Net.Sockets;
using Microsoft.Extensions.Logging;
using OpenSandbox.Config;
using OpenSandbox.Core;

namespace OpenSandbox.Internal;

internal sealed class RetryHandler(
    HttpMessageHandler inner, RetryOptions policy, ILogger logger,
    bool transfersOnly = false, TimeSpan? requestTimeout = null)
    : DelegatingHandler(inner)
{
    private const string BufferedDownload = "OpenSandbox.BufferedDownload";
    private static readonly Random Random = new();

    internal static HttpRequestMessage MarkBufferedDownload(HttpRequestMessage request)
    {
#if NET5_0_OR_GREATER
        request.Options.Set(new HttpRequestOptionsKey<bool>(BufferedDownload), true);
#else
        request.Properties[BufferedDownload] = true;
#endif
        return request;
    }

    private bool CanHandle(HttpRequestMessage request)
    {
        if (!transfersOnly) return true;
#if NET5_0_OR_GREATER
        return request.Options.TryGetValue(new HttpRequestOptionsKey<bool>(BufferedDownload), out var buffered) && buffered;
#else
        return request.Properties.ContainsKey(BufferedDownload);
#endif
    }

    protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken) =>
        CanHandle(request) ? ExecuteAsync(request, true, cancellationToken) : base.SendAsync(request, cancellationToken);

#if NET5_0_OR_GREATER
    protected override HttpResponseMessage Send(HttpRequestMessage request, CancellationToken cancellationToken) =>
        CanHandle(request) ? ExecuteAsync(request, false, cancellationToken).GetAwaiter().GetResult() : base.Send(request, cancellationToken);
#endif

    private Task<HttpResponseMessage> SendAttemptAsync(HttpRequestMessage request, bool useAsync, CancellationToken token)
    {
#if NET5_0_OR_GREATER
        if (!useAsync) return Task.FromResult(base.Send(request, token));
#endif
        return base.SendAsync(request, token);
    }

    private async Task<HttpResponseMessage> ExecuteAsync(HttpRequestMessage request, bool useAsync, CancellationToken caller)
    {
        // Never assume arbitrary HttpContent can serialize itself twice.
        var replayable = request.Content == null || request.Content.GetType() == typeof(StringContent) ||
                         request.Content.GetType() == typeof(ByteArrayContent) ||
                         request.Content.GetType() == typeof(FormUrlEncodedContent);
        var method = request.Method.Method;
        var idempotent = method is "GET" or "HEAD" or "PUT" or "DELETE" or "OPTIONS";
        var statuses = idempotent ? policy.RetryableStatusCodesIdempotent : policy.RetryableStatusCodesNonIdempotent;

        var attemptTimeout = policy.PerAttemptTimeout ?? requestTimeout;
        var overallElapsed = policy.OverallDeadline != null ? Stopwatch.StartNew() : null;
        using var deadline = CreateTimer(caller, policy.OverallDeadline);
        var token = deadline?.Token ?? caller;
        var previous = policy.InitialBackoff.TotalMilliseconds;
        try
        {
            for (var used = 0; ; used++)
            {
                token.ThrowIfCancellationRequested();
                HttpResponseMessage? response = null;
                Exception? failure = null;
                string cause;
                bool retry;
                var attemptElapsed = requestTimeout != null ? Stopwatch.StartNew() : null;
                using (var attempt = CreateTimer(token, attemptTimeout))
                {
                    try
                    {
                        response = await SendAttemptAsync(request, useAsync, attempt?.Token ?? token).ConfigureAwait(false);
                        if (token.IsCancellationRequested || attempt?.IsCancellationRequested == true)
                        {
                            response.Dispose();
                            (attempt?.Token ?? token).ThrowIfCancellationRequested();
                        }
                        var status = (int)response.StatusCode;
                        retry = !response.IsSuccessStatusCode && !HttpClientWrapper.IsWakeTimeoutResponse(response) && statuses.Contains(status);
                        cause = $"STATUS_{status}";
                    }
                    catch (OperationCanceledException ex) when (!token.IsCancellationRequested && attempt?.IsCancellationRequested == true)
                    {
                        failure = new SandboxTimeoutException("The HTTP attempt timed out.", ex);
                        retry = idempotent;
                        cause = "READ_TIMEOUT";
                    }
                    catch (HttpRequestException ex)
                    {
                        token.ThrowIfCancellationRequested();
                        var preSend = IsPreSend(ex);
                        failure = new SandboxConnectionException(ex.Message, preSend, ex);
                        retry = preSend || idempotent;
                        cause = preSend ? "PRE_SEND" : "OPAQUE_TRANSPORT";
                    }
                }

                if (!replayable || !retry || used >= policy.MaxRetries)
                {
                    if (failure != null) throw failure;
                    // HttpClient buffers ordinary responses after the handler returns. Carry the
                    // remaining budgets into buffering without forcing ResponseHeadersRead callers
                    // (or the file-transfer client) to buffer a stream.
                    if (attemptElapsed != null && attemptTimeout is { } duration)
                    {
                        response!.Content = new RetryResponseContent(
                            response.Content, attemptElapsed, duration, overallElapsed, policy.OverallDeadline, caller);
                    }
                    return response!;
                }

                var statusCode = response == null ? (int?)null : (int)response.StatusCode;
                var requestId = response?.Headers.TryGetValues(Constants.RequestIdHeader, out var ids) == true ? ids.FirstOrDefault() : null;
                previous = ComputeBackoff(used, previous);
                var wait = (response == null ? null : HttpClientWrapper.ParseRetryAfter(response)) ?? TimeSpan.FromMilliseconds(previous);
                response?.Dispose();
                token.ThrowIfCancellationRequested();
                logger.LogWarning("Retrying HTTP request: attempt={Attempt}, method={Method}, cause={Cause}, backoff={Backoff}, requestId={RequestId}",
                    used + 2, method, cause, wait, requestId);
                try
                {
                    policy.OnRetry?.Invoke(new RetryEvent(used + 2, used, method, request.RequestUri, cause, statusCode, wait, requestId, failure));
                }
                catch (Exception ex)
                {
                    logger.LogWarning(ex, "HTTP retry callback failed");
                }
                await Task.Delay(wait, token).ConfigureAwait(false);
            }
        }
        catch (OperationCanceledException ex) when (!caller.IsCancellationRequested && deadline?.IsCancellationRequested == true)
        {
            throw new SandboxTimeoutException("The HTTP retry deadline expired.", ex);
        }
    }

    private static CancellationTokenSource? CreateTimer(CancellationToken token, TimeSpan? timeout)
    {
        if (timeout is not { } duration) return null;
        var source = CancellationTokenSource.CreateLinkedTokenSource(token);
        source.CancelAfter(duration);
        return source;
    }

    private double ComputeBackoff(int used, double previous)
    {
        var initial = policy.InitialBackoff.TotalMilliseconds;
        var max = policy.MaxBackoff.TotalMilliseconds;
        var exponential = initial == 0 ? 0 : Math.Min(max, initial * Math.Pow(policy.BackoffMultiplier, used));
        if (policy.Jitter == RetryJitter.None || initial == 0) return exponential;
        double unit;
        lock (Random) unit = Random.NextDouble();
        if (policy.Jitter == RetryJitter.Full) return unit * exponential;
        return used == 0 ? initial : Math.Min(max, initial + unit * (previous * policy.BackoffMultiplier - initial));
    }

    private static bool IsPreSend(HttpRequestException exception)
    {
#if NET8_0_OR_GREATER
        if (exception.HttpRequestError is HttpRequestError.NameResolutionError or HttpRequestError.SecureConnectionError)
            return true;
#endif
        for (var cause = exception.InnerException; cause != null; cause = cause.InnerException)
        {
            if (cause is SocketException { SocketErrorCode: SocketError.ConnectionRefused or SocketError.HostNotFound or SocketError.TryAgain or SocketError.NoData } ||
                cause is System.Security.Authentication.AuthenticationException)
                return true;
        }
        // A reset, EOF or socket timeout alone does not prove that nothing was sent.
        return false;
    }
}
