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
package com.alibaba.opensandbox.sandbox.infrastructure.adapters.service

import com.alibaba.opensandbox.sandbox.api.models.execd.EventNode
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.jsonParser
import kotlinx.serialization.SerializationException
import java.io.BufferedReader

/**
 * Shared execd SSE/NDJSON event decoding and foreground exit-code inference
 * for every execd streaming consumer. Not part of the stable public API.
 */
public object ExecdEventSupport {
    /** SSE comments and the fields other than `data`, which carry no payload. */
    private val ignoredLinePrefixes = listOf(":", "event:", "id:", "retry:")

    /**
     * Lines of an execd SSE/NDJSON response body. SSE allows one UTF-8 BOM at
     * the start of the stream; Java's UTF-8 decoder keeps it, which would make
     * the first line (usually the `init` event) unparseable. Drop it once.
     */
    public fun eventLines(reader: BufferedReader): Sequence<String> {
        var first = true
        return reader.lineSequence().map { line ->
            if (first) {
                first = false
                line.removePrefix("\uFEFF")
            } else {
                line
            }
        }
    }

    /**
     * The JSON payload of each event in an execd SSE/NDJSON response body.
     *
     * execd writes one bare JSON object per line. A `data:` field is also
     * accepted: one that holds a complete object is delivered at once, for
     * streams that leave out the blank line between events, and one whose
     * object continues on further `data:` lines is joined with `\n` and
     * delivered at the blank line that ends the event, or at the end of the
     * stream. Comments, other SSE fields and blank lines carry no payload.
     */
    public fun eventPayloads(reader: BufferedReader): Sequence<String> =
        sequence {
            val dataLines = mutableListOf<String>()
            for (line in eventLines(reader)) {
                when {
                    line.isEmpty() ->
                        if (dataLines.isNotEmpty()) {
                            yield(dataLines.joinToString("\n"))
                            dataLines.clear()
                        }
                    line.isBlank() -> Unit
                    line.startsWith("data:") -> {
                        val data = line.drop(5).removePrefix(" ")
                        if (dataLines.isNotEmpty() || startsUnfinishedObject(data)) {
                            dataLines.add(data)
                        } else if (data.isNotBlank()) {
                            yield(data)
                        }
                    }
                    ignoredLinePrefixes.any(line::startsWith) -> Unit
                    else -> {
                        dataLines.clear()
                        yield(line)
                    }
                }
            }
            if (dataLines.isNotEmpty()) {
                yield(dataLines.joinToString("\n"))
            }
        }

    /**
     * Decode one event payload into an [EventNode].
     *
     * [onError] is invoked with the payload when it fails to parse; callers
     * must pass it so malformed events are never dropped silently. A
     * [LinkageError] is reported and rethrown instead of skipped, because
     * skipping every event would turn the failure into a silent stream death.
     */
    public fun decodeEvent(
        payload: String,
        decodePayload: (String) -> EventNode = { jsonParser.decodeFromString(EventNode.serializer(), it) },
        onError: (String, Throwable) -> Unit,
    ): EventNode? =
        try {
            decodePayload(payload)
        } catch (e: Exception) {
            onError(payload, e)
            null
        } catch (e: LinkageError) {
            onError(payload, e)
            throw e
        }

    /** The payload of one line, read on its own. Kept for released callers. */
    @Deprecated(
        "Reads one line at a time, so a data field split over several lines is lost. " +
            "Use eventPayloads and decodeEvent.",
    )
    public fun eventPayload(line: String): String? {
        val payload =
            when {
                ignoredLinePrefixes.any(line::startsWith) -> return null
                line.startsWith("data:") -> line.drop(5).removePrefix(" ")
                else -> line
            }
        return payload.ifBlank { null }
    }

    /** Decodes one line read on its own. Kept for released callers. */
    @Deprecated(
        "Reads one line at a time, so a data field split over several lines is lost. " +
            "Use eventPayloads and decodeEvent.",
    )
    @Suppress("DEPRECATION")
    public fun decodeEventLine(
        line: String,
        decodePayload: (String) -> EventNode = { jsonParser.decodeFromString(EventNode.serializer(), it) },
        onError: (String, Throwable) -> Unit,
    ): EventNode? = eventPayload(line)?.let { decodeEvent(it, decodePayload, onError) }

    /**
     * Prefers the authoritative wire exit_code (error.exitCode /
     * complete.exitCode) and falls back to parsing error.value for older
     * servers. A completed execution without an error is 0 when the wire
     * field is absent; unfinished executions stay null.
     */
    public fun inferForegroundExitCode(execution: Execution): Int? {
        val error = execution.error
        if (error != null) {
            error.exitCode?.let { return it }
            return error.value.toIntOrNull()
        }
        val complete = execution.complete ?: return null
        return complete.exitCode ?: 0
    }

    /** A `data:` value that opens a JSON object without closing it. */
    private fun startsUnfinishedObject(data: String): Boolean {
        if (!data.trimStart().startsWith("{")) {
            return false
        }
        return try {
            jsonParser.parseToJsonElement(data)
            false
        } catch (e: SerializationException) {
            true
        }
    }
}
