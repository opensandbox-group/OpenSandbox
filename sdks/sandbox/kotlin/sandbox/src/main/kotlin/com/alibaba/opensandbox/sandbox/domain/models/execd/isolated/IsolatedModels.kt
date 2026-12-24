/*
 * Copyright 2026 The OpenSandbox Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package com.alibaba.opensandbox.sandbox.domain.models.execd.isolated

import java.time.OffsetDateTime

data class IsolatedWorkspaceSpec(
    val path: String,
    val mode: String? = null,
)

/**
 * One overlay mount. `mode = "overlay"` mounts a copy-on-write view:
 * `persist = true` (default) uses a host upper directory, `persist = false`
 * an ephemeral tmpfs discarded with the session. `rw` and `ro` bind
 * directly; `persist` must be left unset for them.
 */
data class IsolatedOverlaySpec(
    val path: String,
    val mode: String? = null,
    val persist: Boolean? = null,
)

data class EnvPassthroughSpec(
    val mode: String = "deny",
    val keys: List<String> = emptyList(),
)

data class BindMount(
    val source: String,
    val dest: String? = null,
    val readonly: Boolean? = null,
)

/**
 * Request to create an isolated bash session. [workspace] is legacy sugar:
 * at least one of [workspace]/[overlays] is required, and [workspace] is
 * prepended when both are set.
 */
data class CreateIsolatedSessionRequest(
    val workspace: IsolatedWorkspaceSpec? = null,
    val overlays: List<IsolatedOverlaySpec>? = null,
    val profile: String? = null,
    val extraWritable: List<String>? = null,
    val binds: List<BindMount>? = null,
    val shareNet: Boolean? = null,
    val envPassthrough: EnvPassthroughSpec? = null,
    val uid: Long? = null,
    val gid: Long? = null,
    val uidMode: String? = null,
    val idleTimeoutSeconds: Int? = null,
)

data class IsolatedSessionInfo(
    val sessionId: String,
    val createdAt: OffsetDateTime?,
    // Creation-parameter fields echoed by execd (may be absent on older builds).
    val profile: String? = null,
    val workspace: IsolatedWorkspaceSpec? = null,
    val overlays: List<IsolatedOverlaySpec>? = null,
    val extraWritable: List<String>? = null,
    val binds: List<BindMount>? = null,
    val shareNet: Boolean? = null,
    val envPassthrough: EnvPassthroughSpec? = null,
    val uid: Long? = null,
    val gid: Long? = null,
    val uidMode: String? = null,
    val idleTimeoutSeconds: Int? = null,
)

data class IsolatedSessionState(
    val status: String,
    val createdAt: OffsetDateTime? = null,
    val lastRunAt: OffsetDateTime? = null,
    val idleRemainingSeconds: Int? = null,
    // Creation-parameter fields echoed by execd (may be absent on older builds).
    val profile: String? = null,
    val workspace: IsolatedWorkspaceSpec? = null,
    val overlays: List<IsolatedOverlaySpec>? = null,
    val extraWritable: List<String>? = null,
    val binds: List<BindMount>? = null,
    val shareNet: Boolean? = null,
    val envPassthrough: EnvPassthroughSpec? = null,
    val uid: Long? = null,
    val gid: Long? = null,
    val uidMode: String? = null,
    val idleTimeoutSeconds: Int? = null,
)

data class IsolatedSessionSummary(
    val sessionId: String,
    val status: String,
    val createdAt: OffsetDateTime? = null,
    val lastRunAt: OffsetDateTime? = null,
    val idleRemainingSeconds: Int? = null,
)

data class IsolatedRunRequest(
    val code: String,
    val envs: Map<String, String>? = null,
    val timeoutSeconds: Int? = null,
)

/**
 * Options for running code in an isolated session.
 *
 * Background execution is only available through [IsolationSession.runBackground];
 * this opts type carries no background flag because [IsolationSession.run] is
 * foreground-only.
 */
data class IsolatedRunOpts(
    val envs: Map<String, String>? = null,
    /**
     * Foreground-only: applies to [IsolationSession.run]. Background runs are
     * deliberately not time-limited, so this value is ignored by
     * [IsolationSession.runBackground].
     */
    val timeoutSeconds: Int? = null,
)

/**
 * Handle returned when a run is started with `background: true`.
 */
data class IsolatedBackgroundRun(
    val sessionId: String,
    val runId: String,
    val startedAt: OffsetDateTime? = null,
)

/**
 * Lifecycle state of an isolated background run.
 */
data class IsolatedRunStatus(
    val sessionId: String,
    val runId: String,
    val running: Boolean,
    val exitCode: Int? = null,
    val error: String? = null,
    val startedAt: OffsetDateTime? = null,
    val finishedAt: OffsetDateTime? = null,
)

/**
 * Incremental log read of an isolated background run.
 *
 * Each call returns at most 16 MiB; pass the returned [cursor] to the next
 * [IsolationSession.getRunLogs] call to fetch the remainder.
 */
data class IsolatedRunLogs(
    val text: String,
    val cursor: Long,
)

data class IsolatedCapabilities(
    val available: Boolean = false,
    val isolator: String? = null,
    val version: String? = null,
    val message: String? = null,
    val setprivAvailable: Boolean = false,
    val usernsAvailable: Boolean = false,
    val hardening: HardeningStatus? = null,
    /**
     * Whether setpriv sessions can also create the private network namespace that
     * `shareNet = false` requires. False when the server does not report it.
     *
     * This property and [usernsNetAvailable] come after the pre-existing ones because
     * positional construction and destructuring in published callers depend on their positions.
     */
    val setprivNetAvailable: Boolean = false,
    /** Same as [setprivNetAvailable], for user-namespace sessions. */
    val usernsNetAvailable: Boolean = false,
) {
    /**
     * Retains the constructor published before the net-availability flags existed.
     * Java callers bind to it, since they cannot use default arguments.
     */
    constructor(
        available: Boolean,
        isolator: String?,
        version: String?,
        message: String?,
        setprivAvailable: Boolean,
        usernsAvailable: Boolean,
        hardening: HardeningStatus?,
    ) : this(
        available = available,
        isolator = isolator,
        version = version,
        message = message,
        setprivAvailable = setprivAvailable,
        usernsAvailable = usernsAvailable,
        hardening = hardening,
        setprivNetAvailable = false,
        usernsNetAvailable = false,
    )
}

/** execd init-mode and workload-hardening state (OSEP-0018). */
data class HardeningStatus(
    // "pid1" | "subreaper" | "none"
    val initMode: String? = null,
    val signalShield: Boolean = false,
    val capDrop: HardeningLayerState? = null,
    val seccomp: HardeningLayerState? = null,
    val landlock: HardeningLayerState? = null,
    val ebpf: HardeningLayerState? = null,
    val cgroupQos: HardeningLayerState? = null,
)

/** Whether one hardening layer is actually enforced. */
data class HardeningLayerState(
    // active | disabled | degraded | unsupported
    val state: String? = null,
    val message: String? = null,
)
