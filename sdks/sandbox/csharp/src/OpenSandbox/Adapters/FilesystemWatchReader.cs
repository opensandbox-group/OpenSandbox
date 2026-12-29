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
using System.Text.Json;
using OpenSandbox.Core;
using OpenSandbox.Models;

namespace OpenSandbox.Adapters;

/// <summary>
/// Reads the events of a <c>/files/watch</c> stream and decides how it ended.
/// </summary>
internal static class FilesystemWatchReader
{
    private const string PingType = "ping";

    /// <summary>
    /// Yields each event except pings. Ends quietly after the watched directory
    /// itself is removed or moved away; throws for an <c>error</c> event after
    /// yielding it, and for a stream that stops any other way.
    /// </summary>
    public static async IAsyncEnumerable<FilesystemEvent> ReadEventsAsync(
        HttpResponseMessage response,
        [EnumeratorCancellation] CancellationToken cancellationToken = default)
    {
        // Older targets cannot cancel a pending line read, so cancellation
        // disposes the response to unblock it.
        using var registration = cancellationToken.Register(response.Dispose);
        var payloads = SseParser.ReadPayloadsAsync(response, cancellationToken).GetAsyncEnumerator();
        string? root = null;
        var rootGone = false;
        try
        {
            while (await NextEventAsync(payloads, rootGone, cancellationToken).ConfigureAwait(false) is { } ev)
            {
                if (ev.Type == PingType)
                    continue;
                if (ev.Type == FilesystemEventTypes.Init)
                    root = ev.Path;
                else if ((ev.Type == FilesystemEventTypes.Remove || ev.Type == FilesystemEventTypes.Rename) && root != null && ev.Path == root)
                    rootGone = true;

                yield return ev;

                if (ev.Type == FilesystemEventTypes.Error)
                {
                    var reason = string.IsNullOrWhiteSpace(ev.Error) ? "no reason given" : ev.Error;
                    throw WatchError(SandboxErrorCodes.FilesystemWatchFailed, $"Filesystem watch ended: {reason}", null);
                }
            }
        }
        finally
        {
            await payloads.DisposeAsync().ConfigureAwait(false);
        }

        if (!rootGone)
            throw WatchInterrupted(null);
    }

    /// <summary>
    /// The next event, or null at the end of the stream. A stream that breaks after
    /// the watched directory went loses nothing, so it ends quietly too.
    /// </summary>
    private static async Task<FilesystemEvent?> NextEventAsync(
        IAsyncEnumerator<string> payloads,
        bool rootGone,
        CancellationToken cancellationToken)
    {
        string payload;
        try
        {
            if (!await payloads.MoveNextAsync().ConfigureAwait(false))
                return null;
            payload = payloads.Current;
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (Exception e) when (cancellationToken.IsCancellationRequested)
        {
            throw new OperationCanceledException("Filesystem watch was cancelled", e, cancellationToken);
        }
        catch (Exception) when (rootGone)
        {
            return null;
        }
        catch (Exception e)
        {
            throw WatchInterrupted(e);
        }

        try
        {
            // A payload that does not decode was cut short, so the stream broke.
            return JsonSerializer.Deserialize<FilesystemEvent>(payload)
                ?? throw new JsonException("Filesystem watch event is null");
        }
        catch (JsonException) when (rootGone)
        {
            return null;
        }
        catch (JsonException e)
        {
            throw WatchInterrupted(e);
        }
    }

    private static SandboxException WatchInterrupted(Exception? cause) =>
        WatchError(SandboxErrorCodes.FilesystemWatchInterrupted, "Filesystem watch was interrupted before it ended", cause);

    private static SandboxException WatchError(string code, string message, Exception? cause) =>
        new(message, cause, new SandboxError(code, message));
}
