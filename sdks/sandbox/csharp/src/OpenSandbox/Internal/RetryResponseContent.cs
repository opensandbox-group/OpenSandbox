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
using System.Net;
using OpenSandbox.Core;

namespace OpenSandbox.Internal;

/// <summary>Preserves response buffering deadlines without changing explicit stream reads.</summary>
internal sealed class RetryResponseContent : HttpContent
{
    private readonly HttpContent _inner;
    private readonly Stopwatch _attemptElapsed;
    private readonly TimeSpan _attemptTimeout;
    private readonly Stopwatch? _overallElapsed;
    private readonly TimeSpan? _overallDeadline;
    private readonly CancellationToken _caller;

    internal RetryResponseContent(HttpContent inner, Stopwatch attemptElapsed, TimeSpan attemptTimeout,
        Stopwatch? overallElapsed, TimeSpan? overallDeadline, CancellationToken caller)
    {
        _inner = inner;
        _attemptElapsed = attemptElapsed;
        _attemptTimeout = attemptTimeout;
        _overallElapsed = overallElapsed;
        _overallDeadline = overallDeadline;
        _caller = caller;
        foreach (var header in inner.Headers)
            Headers.TryAddWithoutValidation(header.Key, header.Value);
    }

    protected override Task SerializeToStreamAsync(Stream stream, TransportContext? context) =>
        CopyWithDeadlineAsync(stream, context, true, CancellationToken.None);

    protected override Task<Stream> CreateContentReadStreamAsync() => _inner.ReadAsStreamAsync();

#if NET5_0_OR_GREATER
    protected override Task SerializeToStreamAsync(Stream stream, TransportContext? context, CancellationToken cancellationToken) =>
        CopyWithDeadlineAsync(stream, context, true, cancellationToken);

    protected override void SerializeToStream(Stream stream, TransportContext? context, CancellationToken cancellationToken) =>
        CopyWithDeadlineAsync(stream, context, false, cancellationToken).GetAwaiter().GetResult();

    protected override Task<Stream> CreateContentReadStreamAsync(CancellationToken cancellationToken) =>
        _inner.ReadAsStreamAsync(cancellationToken);

    protected override Stream CreateContentReadStream(CancellationToken cancellationToken) =>
        _inner.ReadAsStream(cancellationToken);
#endif

    protected override bool TryComputeLength(out long length)
    {
        length = _inner.Headers.ContentLength.GetValueOrDefault();
        return _inner.Headers.ContentLength.HasValue;
    }

    private async Task CopyWithDeadlineAsync(Stream stream, TransportContext? context, bool useAsync,
        CancellationToken cancellationToken)
    {
        var remaining = _attemptTimeout - _attemptElapsed.Elapsed;
        var overall = _overallDeadline - _overallElapsed?.Elapsed;
        var overallFirst = overall is { } limit && limit <= remaining;
        if (overallFirst)
            remaining = overall!.Value;

        using var deadline = CancellationTokenSource.CreateLinkedTokenSource(_caller, cancellationToken);
        if (remaining <= TimeSpan.Zero)
            deadline.Cancel();
        else
            deadline.CancelAfter(remaining);
        // Older targets cannot pass a token to HttpContent.CopyToAsync; closing the wire
        // content interrupts its pending read, as in the existing transfer path.
        using var abort = deadline.Token.Register(_inner.Dispose);
        try
        {
            deadline.Token.ThrowIfCancellationRequested();
#if NET5_0_OR_GREATER
            if (!useAsync)
                _inner.CopyTo(stream, context, deadline.Token);
            else
                await _inner.CopyToAsync(stream, context, deadline.Token).ConfigureAwait(false);
#else
            await _inner.CopyToAsync(stream, context).ConfigureAwait(false);
#endif
            deadline.Token.ThrowIfCancellationRequested();
        }
        catch (Exception ex) when (deadline.IsCancellationRequested)
        {
            cancellationToken.ThrowIfCancellationRequested();
            _caller.ThrowIfCancellationRequested();
            throw new SandboxTimeoutException(
                overallFirst ? "The HTTP retry deadline expired." : "The HTTP attempt timed out.", ex);
        }
    }

    protected override void Dispose(bool disposing)
    {
        if (disposing)
            _inner.Dispose();
        base.Dispose(disposing);
    }
}
