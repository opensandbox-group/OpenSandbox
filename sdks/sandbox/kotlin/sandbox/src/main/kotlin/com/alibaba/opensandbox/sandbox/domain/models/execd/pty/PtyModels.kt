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

package com.alibaba.opensandbox.sandbox.domain.models.execd.pty

import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import java.time.Duration

/** WebSocket subprotocol negotiated by `GET /pty/{sessionId}/ws`. */
const val PTY_WEBSOCKET_PROTOCOL = "opensandbox-pty"

/** Browser subprotocol credential prefix accepted by `execd` when HTTP headers cannot be set. */
const val PTY_WEBSOCKET_TOKEN_PREFIX = "base64url.bearer.execd.opensandbox."

/** WebSocket close code sent to an active holder when another holder connects with `takeover=true`. */
const val WS_CLOSE_TAKEN_OVER = 4001

/** Binary WebSocket frame prefix for raw stdin bytes (`client -> server`, holder only). */
const val PTY_FRAME_STDIN: Byte = 0x00

/** Binary WebSocket frame prefix for raw stdout bytes (`server -> client`, holder). */
const val PTY_FRAME_STDOUT: Byte = 0x01

/** Binary WebSocket frame prefix for raw stderr bytes (`server -> client`, holder in pipe mode). */
const val PTY_FRAME_STDERR: Byte = 0x02

/** Binary WebSocket frame prefix for 8-byte big-endian signed int64 offset + replay payload. */
const val PTY_FRAME_REPLAY: Byte = 0x03

/**
 * Request parameters for creating an interactive PTY or pipe shell session (`POST /pty`).
 *
 * @property cwd Optional initial working directory for the shell process.
 * @property command Optional command passed via `-c` instead of starting an interactive shell.
 */
class CreatePtySessionRequest private constructor(
    val cwd: String?,
    val command: String?,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()

        @JvmStatic
        fun defaults(): CreatePtySessionRequest = Builder().build()
    }

    class Builder {
        private var cwd: String? = null
        private var command: String? = null

        fun cwd(cwd: String?): Builder {
            this.cwd = cwd
            return this
        }

        fun command(command: String?): Builder {
            this.command = command
            return this
        }

        fun build(): CreatePtySessionRequest =
            CreatePtySessionRequest(
                cwd = cwd,
                command = command,
            )
    }

    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is CreatePtySessionRequest) return false
        return cwd == other.cwd && command == other.command
    }

    override fun hashCode(): Int = 31 * (cwd?.hashCode() ?: 0) + (command?.hashCode() ?: 0)

    override fun toString(): String = "CreatePtySessionRequest(cwd=$cwd, command=$command)"
}

/**
 * Created PTY session descriptor returned by `POST /pty`.
 */
data class PtySession(
    val sessionId: String,
)

/**
 * Current runtime status and next replay byte offset of a PTY session (`GET /pty/{sessionId}`).
 */
data class PtySessionStatus(
    val sessionId: String,
    val running: Boolean,
    val outputOffset: Long,
)

/**
 * Role negotiated when attaching to `GET /pty/{sessionId}/ws`.
 */
enum class PtySessionRole(val wireValue: String) {
    HOLDER("holder"),
    VIEWER("viewer"),
}

/**
 * Output stream channel carried by a binary [PtyOutputFrame].
 */
enum class PtyOutputChannel(val wireValue: String) {
    STDOUT("stdout"),
    STDERR("stderr"),
    REPLAY("replay"),
}

/**
 * Options for connecting to `GET /pty/{sessionId}/ws`.
 */
class PtyConnectOptions private constructor(
    val pty: Boolean,
    val since: Long?,
    val takeover: Boolean,
    val mode: PtySessionRole,
    val handshakeTimeout: Duration?,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()

        @JvmStatic
        fun defaults(): PtyConnectOptions = Builder().build()
    }

    class Builder {
        private var pty: Boolean = true
        private var since: Long? = null
        private var takeover: Boolean = false
        private var mode: PtySessionRole = PtySessionRole.HOLDER
        private var handshakeTimeout: Duration? = null

        fun pty(pty: Boolean): Builder {
            this.pty = pty
            return this
        }

        fun since(since: Long?): Builder {
            if (since != null && since < 0L) {
                throw InvalidArgumentException("since must be >= 0, got $since")
            }
            this.since = since
            return this
        }

        fun takeover(takeover: Boolean): Builder {
            this.takeover = takeover
            return this
        }

        fun mode(mode: PtySessionRole): Builder {
            this.mode = mode
            return this
        }

        fun handshakeTimeout(handshakeTimeout: Duration?): Builder {
            if (handshakeTimeout != null && (handshakeTimeout.isZero || handshakeTimeout.isNegative)) {
                throw InvalidArgumentException("handshakeTimeout must be > 0")
            }
            this.handshakeTimeout = handshakeTimeout
            return this
        }

        fun build(): PtyConnectOptions =
            PtyConnectOptions(
                pty = pty,
                since = since,
                takeover = takeover,
                mode = mode,
                handshakeTimeout = handshakeTimeout,
            )
    }
}

/**
 * Typed server-to-client frame received over a PTY WebSocket stream.
 */
sealed class PtyFrame {
    /** Initial handshake acknowledgment frame (`{"type":"connected",...}`). */
    data class Connected(
        val sessionId: String,
        val mode: String,
        val role: String,
    ) : PtyFrame()

    /** Binary stdout (`0x01`), stderr (`0x02`), or offset-tagged replay (`0x03`) frame. */
    class Output(
        val channel: PtyOutputChannel,
        data: ByteArray,
        val offset: Long? = null,
    ) : PtyFrame() {
        private val rawBytes: ByteArray = data.copyOf()

        val data: ByteArray
            get() = rawBytes.copyOf()

        fun text(): String = rawBytes.toString(Charsets.UTF_8)

        override fun equals(other: Any?): Boolean {
            if (this === other) return true
            if (other !is Output) return false
            return channel == other.channel && offset == other.offset && rawBytes.contentEquals(other.rawBytes)
        }

        override fun hashCode(): Int {
            var result = channel.hashCode()
            result = 31 * result + rawBytes.contentHashCode()
            result = 31 * result + (offset?.hashCode() ?: 0)
            return result
        }

        override fun toString(): String = "PtyFrame.Output(channel=$channel, size=${rawBytes.size}, offset=$offset)"
    }

    /** Shell process exit notification frame (`{"type":"exit","exit_code":...}`). */
    data class Exit(
        val exitCode: Int,
    ) : PtyFrame()

    /** Structured server error frame (`{"type":"error","code":...,"error":...}`). */
    data class Error(
        val code: String,
        val error: String,
    ) : PtyFrame()

    /** Heartbeat reply frame (`{"type":"pong","timestamp":...}`). */
    data class Pong(
        val timestamp: Long? = null,
    ) : PtyFrame()
}
