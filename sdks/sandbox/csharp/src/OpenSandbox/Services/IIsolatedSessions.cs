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

namespace OpenSandbox.Services;

public interface IIsolationSession
{
    string SessionId { get; }
    IsolatedSessionInfo Info { get; }
    ISandboxFiles Files { get; }

    Task<Execution> RunAsync(
        string code,
        IsolatedRunOpts? opts = null,
        ExecutionHandlers? handlers = null,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Starts <paramref name="code"/> detached inside the session and returns a run handle.
    /// The run's combined stdout/stderr and exit code are captured by execd; poll them
    /// with <see cref="GetRunStatusAsync"/> and <see cref="GetRunLogsAsync"/>. The run is
    /// not time-limited and idle GC is suspended while it is active. Background runs
    /// require a writable log location, so sessions with a read-only (ro) workspace
    /// reject them.
    /// </summary>
    Task<IsolatedBackgroundRun> RunBackgroundAsync(
        string code,
        IsolatedRunOpts? opts = null,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Returns the lifecycle state of a background run started with
    /// <see cref="RunBackgroundAsync"/>.
    /// </summary>
    Task<IsolatedRunStatus> GetRunStatusAsync(
        string runId,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Returns the background run's combined output from <paramref name="cursor"/>
    /// plus the next byte cursor. Each call returns at most 16 MiB; pass the returned
    /// <see cref="RunLogs.Cursor"/> to fetch the remainder. Per-run log retention is
    /// capped at 16 MiB (output beyond it is discarded when the run finishes), so drain
    /// incrementally while the run is active if more than one page is needed.
    /// </summary>
    Task<RunLogs> GetRunLogsAsync(
        string runId,
        long cursor = 0,
        CancellationToken cancellationToken = default);

    Task<IsolatedSessionState> GetAsync(
        CancellationToken cancellationToken = default);

    Task DeleteAsync(
        CancellationToken cancellationToken = default);
}

public interface IIsolatedSessions
{
    Task<IIsolationSession> CreateAsync(
        CreateIsolatedSessionRequest request,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Rebuild a session handle for an existing isolated session from just its
    /// session ID. Useful for stateless callers that need to reattach to a
    /// session after a restart (e.g. serverless workers). Issues a GET on
    /// /v1/isolated/session/{id} and populates <see cref="IsolatedSessionInfo"/>
    /// with any creation-parameter fields echoed by execd. Older execd builds
    /// may omit those fields; the returned handle still works for run/get/delete.
    /// A missing session surfaces as a <see cref="Core.SandboxApiException"/> with status 404.
    /// </summary>
    Task<IIsolationSession> AttachAsync(
        string sessionId,
        CancellationToken cancellationToken = default);

    Task<IsolatedCapabilities> CapabilitiesAsync(
        CancellationToken cancellationToken = default);

    Task<IReadOnlyList<IsolatedSessionSummary>> ListAsync(
        CancellationToken cancellationToken = default);
}

/// <summary>
/// Additive overlay artifact recovery capability (<c>diff</c> and <c>commit</c>) for
/// <see cref="IIsolationSession"/> handles, keeping <see cref="IIsolationSession"/> source-compatible.
/// </summary>
public interface IIsolationSessionArtifacts : IIsolationSession
{
    Task<byte[]> DiffAsync(
        string? path = null,
        CancellationToken cancellationToken = default);

    Task<Stream> OpenDiffStreamAsync(
        string? path = null,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Merges persisted overlay upper changes into lower mounts in shallow-to-deep mount order
    /// (per-entry atomic staged replacement; upper directories remain intact on mid-merge I/O error
    /// for idempotent retry).
    /// </summary>
    Task<IsolatedCommitResult> CommitAsync(
        IsolatedCommitRequest? request = null,
        CancellationToken cancellationToken = default);
}

/// <summary>
/// Additive overlay artifact recovery capability (<c>diff</c> and <c>commit</c>) for
/// <see cref="IIsolatedSessions"/> implementations, keeping <see cref="IIsolatedSessions"/>
/// source-compatible for custom <c>IAdapterFactory</c> implementations.
/// </summary>
public interface IIsolatedSessionsArtifacts : IIsolatedSessions
{
    Task<byte[]> DiffAsync(
        string sessionId,
        string? path = null,
        CancellationToken cancellationToken = default);

    Task<Stream> OpenDiffStreamAsync(
        string sessionId,
        string? path = null,
        CancellationToken cancellationToken = default);

    /// <summary>
    /// Merges persisted overlay upper changes of <paramref name="sessionId"/> into lower mounts
    /// (per-entry atomic staged replacement; upper directories remain intact on mid-merge I/O error
    /// for idempotent retry).
    /// </summary>
    Task<IsolatedCommitResult> CommitAsync(
        string sessionId,
        IsolatedCommitRequest? request = null,
        CancellationToken cancellationToken = default);
}

/// <summary>
/// Extension methods exposing <c>DiffAsync</c>, <c>OpenDiffStreamAsync</c>, and <c>CommitAsync</c>
/// on <see cref="IIsolationSession"/> and <see cref="IIsolatedSessions"/> across all target frameworks.
/// </summary>
public static class IsolatedSessionsArtifactsExtensions
{
    public static Task<byte[]> DiffAsync(
        this IIsolationSession session,
        string? path = null,
        CancellationToken cancellationToken = default)
    {
        if (session is null)
        {
            throw new ArgumentNullException(nameof(session));
        }
        if (session is IIsolationSessionArtifacts artifacts)
        {
            return artifacts.DiffAsync(path, cancellationToken);
        }
        throw new NotSupportedException("The configured isolation session handle does not support overlay diff.");
    }

    public static Task<Stream> OpenDiffStreamAsync(
        this IIsolationSession session,
        string? path = null,
        CancellationToken cancellationToken = default)
    {
        if (session is null)
        {
            throw new ArgumentNullException(nameof(session));
        }
        if (session is IIsolationSessionArtifacts artifacts)
        {
            return artifacts.OpenDiffStreamAsync(path, cancellationToken);
        }
        throw new NotSupportedException("The configured isolation session handle does not support overlay diff streaming.");
    }

    public static Task<IsolatedCommitResult> CommitAsync(
        this IIsolationSession session,
        IsolatedCommitRequest? request = null,
        CancellationToken cancellationToken = default)
    {
        if (session is null)
        {
            throw new ArgumentNullException(nameof(session));
        }
        if (session is IIsolationSessionArtifacts artifacts)
        {
            return artifacts.CommitAsync(request, cancellationToken);
        }
        throw new NotSupportedException("The configured isolation session handle does not support overlay commit.");
    }

    public static Task<byte[]> DiffAsync(
        this IIsolatedSessions service,
        string sessionId,
        string? path = null,
        CancellationToken cancellationToken = default)
    {
        if (service is null)
        {
            throw new ArgumentNullException(nameof(service));
        }
        if (service is IIsolatedSessionsArtifacts artifacts)
        {
            return artifacts.DiffAsync(sessionId, path, cancellationToken);
        }
        throw new NotSupportedException("The configured isolated sessions adapter does not support overlay diff.");
    }

    public static Task<Stream> OpenDiffStreamAsync(
        this IIsolatedSessions service,
        string sessionId,
        string? path = null,
        CancellationToken cancellationToken = default)
    {
        if (service is null)
        {
            throw new ArgumentNullException(nameof(service));
        }
        if (service is IIsolatedSessionsArtifacts artifacts)
        {
            return artifacts.OpenDiffStreamAsync(sessionId, path, cancellationToken);
        }
        throw new NotSupportedException("The configured isolated sessions adapter does not support overlay diff streaming.");
    }

    public static Task<IsolatedCommitResult> CommitAsync(
        this IIsolatedSessions service,
        string sessionId,
        IsolatedCommitRequest? request = null,
        CancellationToken cancellationToken = default)
    {
        if (service is null)
        {
            throw new ArgumentNullException(nameof(service));
        }
        if (service is IIsolatedSessionsArtifacts artifacts)
        {
            return artifacts.CommitAsync(sessionId, request, cancellationToken);
        }
        throw new NotSupportedException("The configured isolated sessions adapter does not support overlay commit.");
    }
}
