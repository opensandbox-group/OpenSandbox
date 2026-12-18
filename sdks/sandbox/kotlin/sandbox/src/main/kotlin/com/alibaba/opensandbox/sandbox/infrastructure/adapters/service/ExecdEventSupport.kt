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
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.jsonParser
import java.io.BufferedReader

/**
 * Shared execd SSE-line decoding, terminal-event checks and foreground
 * exit-code inference for every execd streaming consumer. Not part of the
 * stable public API.
 */
public object ExecdEventSupport {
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
     * The JSON payload of one SSE/NDJSON line: the text after `data:`, or the
     * whole line for NDJSON. Returns null for blank, comment and other framing
     * lines.
     */
    public fun eventPayload(line: String): String? {
        val payload =
            when {
                line.startsWith(":") -> return null
                line.startsWith("event:") -> return null
                line.startsWith("id:") -> return null
                line.startsWith("retry:") -> return null
                line.startsWith("data:") -> line.drop(5).removePrefix(" ")
                else -> line
            }
        return payload.ifBlank { null }
    }

    /**
     * Decode one SSE/NDJSON line into an [EventNode], skipping framing lines
     * and unwrapping the `data:` prefix. Returns null for non-payload lines.
     *
     * [onError] is invoked with the raw line for payloads that fail to parse;
     * callers must pass it so malformed SSE lines are never dropped silently.
     * A [LinkageError] is reported and rethrown instead of skipped, because
     * skipping every event would turn the failure into a silent stream death.
     */
    public fun decodeEventLine(
        line: String,
        decodePayload: (String) -> EventNode = { jsonParser.decodeFromString(EventNode.serializer(), it) },
        onError: (String, Throwable) -> Unit,
    ): EventNode? {
        val payload = eventPayload(line) ?: return null
        return try {
            decodePayload(payload)
        } catch (e: Exception) {
            onError(line, e)
            null
        } catch (e: LinkageError) {
            onError(line, e)
            throw e
        }
    }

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

    /**
     * Throws when a foreground stream ended without `execution_complete` or
     * `error`, so a cut-off stream is not mistaken for a successful run.
     */
    public fun requireTerminalEvent(execution: Execution) {
        if (execution.complete == null && execution.error == null) {
            throw SandboxException(
                message = "Foreground command stream ended without a terminal event",
                error = SandboxError(SandboxError.COMMAND_STREAM_INCOMPLETE),
            )
        }
    }
}
