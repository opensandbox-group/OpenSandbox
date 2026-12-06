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

package com.alibaba.opensandbox.sandbox.domain.services

import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.CreatePtySessionRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyConnectOptions
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyFrame
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySession
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySessionStatus
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.WS_CLOSE_TAKEN_OVER
import java.time.Duration

/**
 * Interactive PTY and pipe shell session lifecycle and WebSocket streaming service.
 */
interface Pty {
    /**
     * Allocates a new interactive PTY session with default settings (`POST /pty`).
     */
    fun create(): PtySession = create(CreatePtySessionRequest.defaults())

    /**
     * Allocates a new interactive PTY session (`POST /pty`).
     */
    fun create(request: CreatePtySessionRequest): PtySession

    /**
     * Queries whether the session's shell is running and its current replay `outputOffset` (`GET /pty/{sessionId}`).
     */
    fun getStatus(sessionId: String): PtySessionStatus

    /**
     * Terminates the session's process group and deletes its state (`DELETE /pty/{sessionId}`).
     */
    fun delete(sessionId: String)

    /**
     * Opens an interactive WebSocket stream (`GET /pty/{sessionId}/ws`) with default holder PTY options.
     */
    fun connect(sessionId: String): PtyConnection = connect(sessionId, PtyConnectOptions.defaults())

    /**
     * Opens an interactive WebSocket stream (`GET /pty/{sessionId}/ws`) with explicit options.
     */
    fun connect(
        sessionId: String,
        options: PtyConnectOptions,
    ): PtyConnection
}

/**
 * Active WebSocket connection to an interactive PTY or pipe session.
 */
interface PtyConnection : AutoCloseable, Iterable<PtyFrame> {
    /** WebSocket close code received from the server or sent locally, or `null` while open. */
    val closeCode: Int?

    /** WebSocket close reason received from the server or sent locally, or `null` while open. */
    val closeReason: String?

    /** `true` when closed with WebSocket code `4001` (`TAKEN_OVER`) because another holder took over. */
    val isTakenOver: Boolean
        get() = closeCode == WS_CLOSE_TAKEN_OVER

    /** Sends raw stdin bytes (`0x00` binary frame, holder connections only). */
    fun sendStdin(data: ByteArray)

    /** Sends UTF-8 stdin text (`0x00` binary frame, holder connections only). */
    fun sendStdin(text: String) = sendStdin(text.toByteArray(Charsets.UTF_8))

    /** Sends a terminal window resize control frame (`{"type":"resize","cols":...,"rows":...}`). */
    fun resize(
        cols: Int,
        rows: Int,
    )

    /** Sends a POSIX signal control frame (`SIGINT`, `SIGTERM`, `SIGKILL`, `SIGQUIT`, `SIGHUP`). */
    fun sendSignal(signal: String)

    /** Sends an application-level `{"type":"ping"}` control frame. */
    fun ping()

    /**
     * Reads the next decoded [PtyFrame], blocking until one arrives or returning `null` when the
     * WebSocket closes cleanly (including `4001 TAKEN_OVER`).
     */
    fun readFrame(): PtyFrame?

    /**
     * Reads the next decoded [PtyFrame] within [timeout], returning `null` on clean close or
     * throwing `SandboxTimeoutException` if [timeout] elapses first.
     */
    fun readFrame(timeout: Duration): PtyFrame?

    /** Closes the WebSocket connection cleanly. */
    override fun close()
}

/**
 * Fallback [Pty] implementation used when a `Sandbox` is constructed without an explicit PTY service.
 */
internal object UnavailablePtyService : Pty {
    private fun unavailable(): Nothing = throw SandboxInternalException("PTY service is not configured on this Sandbox instance")

    override fun create(request: CreatePtySessionRequest): PtySession = unavailable()

    override fun getStatus(sessionId: String): PtySessionStatus = unavailable()

    override fun delete(sessionId: String): Unit = unavailable()

    override fun connect(
        sessionId: String,
        options: PtyConnectOptions,
    ): PtyConnection = unavailable()
}
