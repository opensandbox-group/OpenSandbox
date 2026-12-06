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

using System.Text.Json.Serialization;

namespace OpenSandbox.Models;

public record IsolatedWorkspaceSpec(
    [property: JsonPropertyName("path")] string Path,
    [property: JsonPropertyName("mode")] string? Mode = null
);

/// <summary>
/// One overlay mount. Overlay mode mounts a copy-on-write view:
/// Persist=true (default) uses a host upper directory, Persist=false an
/// ephemeral tmpfs discarded with the session. rw and ro bind directly;
/// Persist must be left unset for them.
/// </summary>
public record IsolatedOverlaySpec(
    [property: JsonPropertyName("path")] string Path,
    [property: JsonPropertyName("mode")] string? Mode = null,
    [property: JsonPropertyName("persist")] bool? Persist = null
);

public record EnvPassthroughSpec(
    [property: JsonPropertyName("mode")] string? Mode = "deny",
    [property: JsonPropertyName("keys")] List<string>? Keys = null
);

public record BindMount(
    [property: JsonPropertyName("source")] string Source,
    [property: JsonPropertyName("dest")] string? Dest = null,
    [property: JsonPropertyName("readonly")] bool? ReadOnly = null
);

public record CreateIsolatedSessionRequest(
    // Legacy sugar; prepended to Overlays. At least one is required.
    // Overlays is appended last so positional call sites keep compiling.
    [property: JsonPropertyName("workspace")] IsolatedWorkspaceSpec? Workspace = null,
    [property: JsonPropertyName("profile")] string? Profile = null,
    [property: JsonPropertyName("extra_writable")] List<string>? ExtraWritable = null,
    [property: JsonPropertyName("binds")] List<BindMount>? Binds = null,
    [property: JsonPropertyName("share_net")] bool? ShareNet = null,
    [property: JsonPropertyName("env_passthrough")] EnvPassthroughSpec? EnvPassthrough = null,
    [property: JsonPropertyName("uid")] long? Uid = null,
    [property: JsonPropertyName("gid")] long? Gid = null,
    [property: JsonPropertyName("uid_mode")] string? UidMode = null,
    [property: JsonPropertyName("idle_timeout_seconds")] int? IdleTimeoutSeconds = null,
    [property: JsonPropertyName("overlays")] List<IsolatedOverlaySpec>? Overlays = null
);

public record IsolatedSessionInfo(
    [property: JsonPropertyName("session_id")] string SessionId,
    [property: JsonPropertyName("created_at")] DateTimeOffset? CreatedAt = null,
    // Creation-parameter fields echoed by execd (may be absent on older builds).
    [property: JsonPropertyName("profile")] string? Profile = null,
    [property: JsonPropertyName("workspace")] IsolatedWorkspaceSpec? Workspace = null,
    [property: JsonPropertyName("extra_writable")] List<string>? ExtraWritable = null,
    [property: JsonPropertyName("binds")] List<BindMount>? Binds = null,
    [property: JsonPropertyName("share_net")] bool? ShareNet = null,
    [property: JsonPropertyName("env_passthrough")] EnvPassthroughSpec? EnvPassthrough = null,
    [property: JsonPropertyName("uid")] long? Uid = null,
    [property: JsonPropertyName("gid")] long? Gid = null,
    [property: JsonPropertyName("uid_mode")] string? UidMode = null,
    [property: JsonPropertyName("idle_timeout_seconds")] int? IdleTimeoutSeconds = null,
    [property: JsonPropertyName("overlays")] List<IsolatedOverlaySpec>? Overlays = null
);

public record IsolatedSessionState(
    [property: JsonPropertyName("status")] string Status,
    [property: JsonPropertyName("created_at")] DateTimeOffset? CreatedAt = null,
    [property: JsonPropertyName("last_run_at")] DateTimeOffset? LastRunAt = null,
    [property: JsonPropertyName("idle_remaining_seconds")] int? IdleRemainingSeconds = null,
    // Creation-parameter fields echoed by execd (may be absent on older builds).
    [property: JsonPropertyName("profile")] string? Profile = null,
    [property: JsonPropertyName("workspace")] IsolatedWorkspaceSpec? Workspace = null,
    [property: JsonPropertyName("extra_writable")] List<string>? ExtraWritable = null,
    [property: JsonPropertyName("binds")] List<BindMount>? Binds = null,
    [property: JsonPropertyName("share_net")] bool? ShareNet = null,
    [property: JsonPropertyName("env_passthrough")] EnvPassthroughSpec? EnvPassthrough = null,
    [property: JsonPropertyName("uid")] long? Uid = null,
    [property: JsonPropertyName("gid")] long? Gid = null,
    [property: JsonPropertyName("uid_mode")] string? UidMode = null,
    [property: JsonPropertyName("idle_timeout_seconds")] int? IdleTimeoutSeconds = null,
    [property: JsonPropertyName("overlays")] List<IsolatedOverlaySpec>? Overlays = null
);

public record IsolatedSessionSummary(
    [property: JsonPropertyName("session_id")] string SessionId,
    [property: JsonPropertyName("status")] string Status,
    [property: JsonPropertyName("created_at")] DateTimeOffset? CreatedAt = null,
    [property: JsonPropertyName("last_run_at")] DateTimeOffset? LastRunAt = null,
    [property: JsonPropertyName("idle_remaining_seconds")] int? IdleRemainingSeconds = null
);

public record ListIsolatedSessionsResponse(
    [property: JsonPropertyName("sessions")] List<IsolatedSessionSummary>? Sessions = null
);

public record IsolatedRunOpts(
    [property: JsonPropertyName("envs")] Dictionary<string, string>? Envs = null,
    [property: JsonPropertyName("timeout_seconds")] int? TimeoutSeconds = null
);

public record IsolatedBackgroundRun(
    [property: JsonPropertyName("session_id")] string SessionId,
    [property: JsonPropertyName("run_id")] string RunId,
    [property: JsonPropertyName("started_at")] DateTimeOffset? StartedAt = null
);

public record IsolatedRunStatus(
    [property: JsonPropertyName("session_id")] string SessionId,
    [property: JsonPropertyName("run_id")] string RunId,
    [property: JsonPropertyName("running")] bool Running = false,
    [property: JsonPropertyName("exit_code")] int? ExitCode = null,
    [property: JsonPropertyName("error")] string? Error = null,
    [property: JsonPropertyName("started_at")] DateTimeOffset? StartedAt = null,
    [property: JsonPropertyName("finished_at")] DateTimeOffset? FinishedAt = null
);

public record RunLogs(
    string Text,
    long Cursor
);

public record IsolatedCapabilities(
    [property: JsonPropertyName("available")] bool Available = false,
    [property: JsonPropertyName("isolator")] string? Isolator = null,
    [property: JsonPropertyName("version")] string? Version = null,
    [property: JsonPropertyName("message")] string? Message = null,
    [property: JsonPropertyName("commit_supported")] bool CommitSupported = false,
    [property: JsonPropertyName("diff_supported")] bool DiffSupported = false,
    [property: JsonPropertyName("setpriv_available")] bool SetprivAvailable = false,
    [property: JsonPropertyName("userns_available")] bool UsernsAvailable = false,
    [property: JsonPropertyName("hardening")] HardeningStatus? Hardening = null
)
{
    public void Deconstruct(
        out bool available,
        out string? isolator,
        out string? version,
        out string? message,
        out bool commitSupported,
        out bool diffSupported)
    {
        available = Available;
        isolator = Isolator;
        version = Version;
        message = Message;
        commitSupported = CommitSupported;
        diffSupported = DiffSupported;
    }
}

/// <summary>execd init-mode and workload-hardening state (OSEP-0018).</summary>
public record HardeningStatus(
    [property: JsonPropertyName("init_mode")] string? InitMode = null, // "pid1" | "subreaper" | "none"
    [property: JsonPropertyName("signal_shield")] bool SignalShield = false,
    [property: JsonPropertyName("cap_drop")] HardeningLayerState? CapDrop = null,
    [property: JsonPropertyName("seccomp")] HardeningLayerState? Seccomp = null,
    [property: JsonPropertyName("landlock")] HardeningLayerState? Landlock = null,
    [property: JsonPropertyName("ebpf")] HardeningLayerState? Ebpf = null,
    [property: JsonPropertyName("cgroup_qos")] HardeningLayerState? CgroupQoS = null
);

/// <summary>Whether one hardening layer is actually enforced.</summary>
public record HardeningLayerState(
    [property: JsonPropertyName("state")] string? State = null, // active | disabled | degraded | unsupported
    [property: JsonPropertyName("message")] string? Message = null
);

/// <summary>
/// Request parameters for committing persisted overlay upper changes into lower mounts.
/// </summary>
public record IsolatedCommitRequest(
    [property: JsonPropertyName("paths")] IReadOnlyList<string>? Paths = null,
    [property: JsonPropertyName("reset_upper_after")] bool ResetUpperAfter = false
);

/// <summary>
/// Result returned after committing isolated session overlays.
/// </summary>
public record IsolatedCommitResult(
    [property: JsonPropertyName("committed_paths")] IReadOnlyList<string> CommittedPaths,
    [property: JsonPropertyName("files_written")] int FilesWritten = 0,
    [property: JsonPropertyName("entries_deleted")] int EntriesDeleted = 0,
    [property: JsonPropertyName("upper_reset")] bool UpperReset = false
);
