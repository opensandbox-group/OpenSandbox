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

using OpenSandbox.Models;
using OpenSandbox.Core;

namespace OpenSandbox.Services;

/// <summary>
/// Service interface for retrieving metrics from the execd service.
/// </summary>
public interface IExecdMetrics
{
    /// <summary>
    /// Gets the current resource metrics from the sandbox.
    /// </summary>
    /// <param name="cancellationToken">Cancellation token.</param>
    /// <returns>The sandbox metrics.</returns>
    /// <exception cref="SandboxException">Thrown when the execd service request fails.</exception>
    Task<SandboxMetrics> GetMetricsAsync(CancellationToken cancellationToken = default);
}

/// <summary>
/// Additive streaming capability for <see cref="IExecdMetrics"/> implementations that support
/// real-time metrics streaming (<c>GET /metrics/watch</c>).
/// </summary>
public interface IExecdStreamingMetrics : IExecdMetrics
{
    /// <summary>
    /// Streams real-time resource metrics from the sandbox via SSE/NDJSON.
    /// </summary>
    /// <param name="cancellationToken">Cancellation token used to stop streaming and close the connection.</param>
    /// <returns>An async enumerable of sandbox metrics snapshots.</returns>
    /// <exception cref="SandboxException">Thrown when establishing or reading the metrics stream fails.</exception>
    IAsyncEnumerable<SandboxMetrics> WatchMetricsAsync(CancellationToken cancellationToken = default);
}

/// <summary>
/// Extension methods for streaming metrics from <see cref="IExecdMetrics"/>.
/// </summary>
public static class ExecdMetricsExtensions
{
    /// <summary>
    /// Streams real-time resource metrics from the sandbox via SSE/NDJSON when supported by the underlying adapter.
    /// </summary>
    /// <param name="metrics">The metrics service instance.</param>
    /// <param name="cancellationToken">Cancellation token used to stop streaming and close the connection.</param>
    /// <returns>An async enumerable of sandbox metrics snapshots.</returns>
    /// <exception cref="ArgumentNullException">Thrown when <paramref name="metrics"/> is <c>null</c>.</exception>
    /// <exception cref="NotSupportedException">Thrown when <paramref name="metrics"/> does not implement <see cref="IExecdStreamingMetrics"/>.</exception>
    public static IAsyncEnumerable<SandboxMetrics> WatchMetricsAsync(
        this IExecdMetrics metrics,
        CancellationToken cancellationToken = default)
    {
        if (metrics is null)
        {
            throw new ArgumentNullException(nameof(metrics));
        }

        if (metrics is IExecdStreamingMetrics streaming)
        {
            return streaming.WatchMetricsAsync(cancellationToken);
        }

        throw new NotSupportedException("The configured metrics adapter does not support streaming metrics.");
    }
}
