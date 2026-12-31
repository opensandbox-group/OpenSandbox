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
using OpenSandbox.Models;
using OpenSandbox.Services;

namespace OpenSandbox;

/// <summary>Optional operations on filesystem adapters.</summary>
public static class SandboxFilesExtensions
{
    /// <summary>Reads file bytes and HTTP response metadata.</summary>
    /// <exception cref="NotSupportedException">The adapter does not support download metadata.</exception>
    public static Task<ReadBytesResponse<byte[]>> ReadBytesDetailedAsync(
        this ISandboxFiles files,
        string path,
        ReadBytesOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        if (files is not IDownloadSandboxFiles downloads)
            throw new NotSupportedException("The selected filesystem adapter does not support download metadata.");
        return downloads.ReadBytesDetailedAsync(path, options, cancellationToken);
    }

    /// <summary>Opens a byte stream with HTTP response metadata; dispose the body after use.</summary>
    /// <exception cref="NotSupportedException">The adapter does not support download metadata.</exception>
    public static Task<ReadBytesResponse<IAsyncReadBytesStream>> ReadBytesStreamDetailedAsync(
        this ISandboxFiles files,
        string path,
        ReadBytesOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        if (files is not IDownloadSandboxFiles downloads)
            throw new NotSupportedException("The selected filesystem adapter does not support download metadata.");
        return downloads.ReadBytesStreamDetailedAsync(path, options, cancellationToken);
    }

    /// <summary>
    /// Watches a directory for changes, starting with an <c>init</c> event once the
    /// watch is live.
    /// </summary>
    /// <remarks>
    /// The sequence ends after the <c>remove</c> or <c>rename</c> of the watched
    /// directory itself. Otherwise it throws a <see cref="SandboxException"/>: with
    /// <see cref="SandboxErrorCodes.FilesystemWatchFailed"/> after an <c>error</c>
    /// event, which is yielded first, or with
    /// <see cref="SandboxErrorCodes.FilesystemWatchInterrupted"/> when the stream
    /// stops for any other reason. A failure to open the watch is thrown as other
    /// calls throw it. Cancelling <paramref name="cancellationToken"/> or leaving the
    /// loop closes the stream. A watch is never resumed, because events in the gap
    /// would be lost unseen: after it ends, rescan and watch again.
    /// </remarks>
    /// <exception cref="NotSupportedException">The adapter does not support watching.</exception>
    public static IAsyncEnumerable<FilesystemEvent> WatchAsync(
        this ISandboxFiles files,
        string path,
        WatchOptions? options = null,
        CancellationToken cancellationToken = default)
    {
        if (files is not IWatchSandboxFiles watcher)
            throw new NotSupportedException("The selected filesystem adapter does not support watching.");
        return watcher.WatchAsync(path, options, cancellationToken);
    }
}
