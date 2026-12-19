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

package com.alibaba.opensandbox.sandbox.infrastructure.adapters.service

import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.OutputHandler
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.FilesystemEvent
import com.alibaba.opensandbox.sandbox.domain.services.FilesystemWatch
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.jsonParser
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import okhttp3.Call
import okhttp3.Response
import java.io.IOException
import java.util.concurrent.CountDownLatch
import kotlin.concurrent.thread

/**
 * A `/files/watch` stream. [start] reads up to the first event on the calling
 * thread, then a daemon thread hands the events to the handler.
 */
internal class FilesystemWatchStream(
    private val call: Call,
    private val handler: OutputHandler<FilesystemEvent>,
) : FilesystemWatch {
    private val ended = CountDownLatch(1)

    @Volatile
    private var closed = false

    @Volatile
    private var failure: Throwable? = null

    /** Opens the stream and returns once the first event has arrived. */
    fun start() {
        val response = call.execute()
        val events: Iterator<FilesystemEvent>
        try {
            if (!response.isSuccessful) {
                throw response.toSandboxApiException { statusCode, body ->
                    "Failed to watch directory. Status code: $statusCode, Body: $body"
                }
            }
            events = readEvents(response).iterator()
            val opened =
                try {
                    events.hasNext()
                } catch (e: IOException) {
                    throw watchInterrupted(e)
                }
            if (!opened) {
                throw watchInterrupted()
            }
        } catch (e: Throwable) {
            response.close()
            throw e
        }

        thread(name = "opensandbox-filesystem-watch", isDaemon = true) {
            try {
                deliver(events)
            } catch (e: Throwable) {
                failure = e
                // Drop the connection instead of draining what the server still sends.
                call.cancel()
            } finally {
                response.close()
                ended.countDown()
            }
        }
    }

    override fun await() {
        ended.await()
        failure?.let { throw it }
    }

    override fun close() {
        closed = true
        call.cancel()
    }

    private fun deliver(events: Iterator<FilesystemEvent>) {
        var root: String? = null
        var rootGone = false
        while (true) {
            val event = nextEvent(events, rootGone) ?: break
            if (closed) {
                return
            }
            when (event.type) {
                "init" -> root = event.path
                "remove", "rename" -> if (root != null && event.path == root) rootGone = true
            }
            handler.handle(event)
            if (event.type == "error") {
                val reason = event.error?.takeIf { it.isNotBlank() } ?: "no reason given"
                throw watchError(SandboxError.FILESYSTEM_WATCH_FAILED, "Filesystem watch ended: $reason")
            }
        }
        if (!rootGone && !closed) {
            throw watchInterrupted()
        }
    }

    /**
     * The next event, or null at the end of the stream. A stream that breaks after
     * the watched directory went or the watch was closed loses nothing, so it ends quietly too.
     */
    private fun nextEvent(
        events: Iterator<FilesystemEvent>,
        rootGone: Boolean,
    ): FilesystemEvent? =
        try {
            if (events.hasNext()) events.next() else null
        } catch (e: IOException) {
            if (closed || rootGone) null else throw watchInterrupted(e)
        } catch (e: SandboxException) {
            if (closed || rootGone) null else throw e
        }

    private fun readEvents(response: Response): Sequence<FilesystemEvent> {
        val reader = response.body?.byteStream()?.bufferedReader(Charsets.UTF_8) ?: return emptySequence()
        return ExecdEventSupport.eventLines(reader)
            .mapNotNull(ExecdEventSupport::eventPayload)
            .map(::decodeEvent)
            .filter { it.type != "ping" }
    }

    /** A payload that does not decode was cut short, so the stream broke. */
    private fun decodeEvent(payload: String): FilesystemEvent =
        try {
            jsonParser.decodeFromString(WireFilesystemEvent.serializer(), payload).toFilesystemEvent()
        } catch (e: Exception) {
            throw watchInterrupted(e)
        }

    private fun watchInterrupted(cause: Throwable? = null) =
        watchError(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, "Filesystem watch was interrupted before it ended", cause)

    private fun watchError(
        code: String,
        message: String,
        cause: Throwable? = null,
    ) = SandboxException(message = message, cause = cause, error = SandboxError(code, message))

    /** The wire form of an event; `type` stays a string so unknown types still decode. */
    @Serializable
    private class WireFilesystemEvent(
        val type: String,
        val path: String? = null,
        @SerialName("new_path") val newPath: String? = null,
        @SerialName("is_dir") val isDir: Boolean = false,
        val recursive: Boolean = false,
        val error: String? = null,
        val timestamp: Long = 0,
    ) {
        fun toFilesystemEvent() = FilesystemEvent(type, path, newPath, isDir, recursive, error, timestamp)
    }
}
