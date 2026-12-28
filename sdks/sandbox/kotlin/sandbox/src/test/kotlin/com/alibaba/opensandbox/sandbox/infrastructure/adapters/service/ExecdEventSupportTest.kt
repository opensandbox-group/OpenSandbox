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

import com.alibaba.opensandbox.sandbox.api.models.execd.EventNode
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.ExecutionComplete
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.ExecutionError
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNotNull
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.assertThrows

class ExecdEventSupportTest {
    private val reported = mutableListOf<Pair<String, Throwable>>()

    private fun payloads(body: String): List<String> = ExecdEventSupport.eventPayloads(body.reader().buffered()).toList()

    private fun decode(payload: String): EventNode? =
        ExecdEventSupport.decodeEvent(payload) { failing, error -> reported.add(failing to error) }

    @Test
    fun `payloads are bare NDJSON lines`() {
        assertEquals(
            listOf("""{"type":"stdout","text":"a"}""", """{"type":"stdout","text":"b"}"""),
            payloads("{\"type\":\"stdout\",\"text\":\"a\"}\n\n{\"type\":\"stdout\",\"text\":\"b\"}\n"),
        )
    }

    @Test
    fun `payloads are the same with CRLF line endings`() {
        assertEquals(listOf("{\"n\":1}", "{\"n\":2}"), payloads("{\"n\":1}\r\n\r\n{\"n\":2}\r\n"))
    }

    @Test
    fun `data fields drop the prefix and only one space`() {
        assertEquals(
            listOf("{\"n\":1}", "{\"n\":2}", " {\"n\":3}"),
            payloads("data:{\"n\":1}\n\ndata: {\"n\":2}\n\ndata:  {\"n\":3}\n\n"),
        )
    }

    @Test
    fun `skips SSE framing and blank lines`() {
        assertEquals(emptyList<String>(), payloads(": keep-alive\nevent: stdout\nid: 42\nretry: 3000\n\n   \n"))
    }

    @Test
    fun `joins a data field split over several lines at the blank line`() {
        val body = "data: {\"type\":\"stdout\",\ndata: \"text\":\"hi\",\"timestamp\":2}\n\n"

        val payload = payloads(body).single()
        val node = decode(payload)

        assertEquals("{\"type\":\"stdout\",\n\"text\":\"hi\",\"timestamp\":2}", payload)
        assertEquals("hi", node!!.text)
        assertTrue(reported.isEmpty())
    }

    @Test
    fun `delivers complete data objects that have no blank line between them`() {
        assertEquals(listOf("{\"n\":1}", "{\"n\":2}"), payloads("data: {\"n\":1}\ndata: {\"n\":2}\n"))
    }

    @Test
    fun `delivers a malformed but closed data object on its own`() {
        assertEquals(
            listOf("{\"type\":]}", "{\"n\":2}"),
            payloads("data: {\"type\":]}\ndata: {\"n\":2}\n"),
        )
    }

    @Test
    fun `braces inside strings do not keep a data object open`() {
        val unbalancedText = """{"text":"{ \" {"}"""
        assertEquals(listOf(unbalancedText, "{\"n\":2}"), payloads("data: $unbalancedText\ndata: {\"n\":2}\n"))
    }

    @Test
    fun `delivers a split data field cut off by the end of the stream`() {
        assertEquals(listOf("{\"n\":\n1}"), payloads("data: {\"n\":\ndata: 1}"))
    }

    @Test
    fun `drops only one BOM at the start of the stream`() {
        assertEquals(listOf("\uFEFFfirst", "\uFEFFsecond"), payloads("\uFEFF\uFEFFfirst\n\uFEFFsecond\n"))
    }

    @Test
    @Suppress("DEPRECATION")
    fun `line-at-a-time helpers keep working for released callers`() {
        val node = ExecdEventSupport.decodeEventLine("""data: {"type":"stdout","timestamp":1,"text":"hi"}""") { _, _ -> }
        assertEquals("hi", node!!.text)
        assertNull(ExecdEventSupport.eventPayload(": keep-alive"))
        assertNull(ExecdEventSupport.eventPayload("data: "))
    }

    @Test
    fun `decodes a payload`() {
        val node = decode("""{"type":"stdout","timestamp":1,"text":"hi"}""")
        assertNotNull(node)
        assertEquals("stdout", node!!.type)
        assertEquals("hi", node.text)
        assertTrue(reported.isEmpty())
    }

    @Test
    fun `reports malformed payloads through onError and returns null`() {
        val node = decode("{not json")
        assertNull(node)
        assertEquals(1, reported.size)
        assertEquals("{not json", reported[0].first)
        assertTrue(reported[0].second is Exception)
    }

    @Test
    fun `reports linkage errors through onError and rethrows them`() {
        val boom = AbstractMethodError("missing typeParametersSerializers()")
        val linkageReported = mutableListOf<Pair<String, Throwable>>()
        val payload = """{"type":"error","timestamp":1}"""

        val thrown =
            assertThrows<AbstractMethodError> {
                ExecdEventSupport.decodeEvent(
                    payload,
                    decodePayload = { throw boom },
                ) { failing, error -> linkageReported.add(failing to error) }
            }

        assertEquals(boom, thrown)
        assertEquals(1, linkageReported.size)
        assertEquals(payload, linkageReported[0].first)
        assertEquals(boom, linkageReported[0].second)
    }

    @Test
    fun `foreground exit code is zero only on completion without error`() {
        val complete = Execution().apply { complete = ExecutionComplete(timestamp = 1, executionTimeInMillis = 1) }
        assertEquals(0, ExecdEventSupport.inferForegroundExitCode(complete))

        val unfinished = Execution()
        assertNull(ExecdEventSupport.inferForegroundExitCode(unfinished))

        val failed =
            Execution().apply {
                error = ExecutionError(name = "SystemExit", value = "3", timestamp = 1)
            }
        assertEquals(3, ExecdEventSupport.inferForegroundExitCode(failed))

        val nonNumeric =
            Execution().apply {
                error = ExecutionError(name = "ValueError", value = "division by zero", timestamp = 1)
            }
        assertNull(ExecdEventSupport.inferForegroundExitCode(nonNumeric))
    }

    @Test
    fun `foreground exit code prefers authoritative error exitCode over evalue`() {
        val mismatched =
            Execution().apply {
                error =
                    ExecutionError(
                        name = "CommandExecError",
                        value = "99",
                        timestamp = 1,
                        exitCode = 3,
                    )
            }
        assertEquals(3, ExecdEventSupport.inferForegroundExitCode(mismatched))

        val signalKill =
            Execution().apply {
                error =
                    ExecutionError(
                        name = "CommandExecError",
                        value = "-1",
                        timestamp = 1,
                        exitCode = -1,
                    )
            }
        assertEquals(-1, ExecdEventSupport.inferForegroundExitCode(signalKill))

        val startFailure =
            Execution().apply {
                error =
                    ExecutionError(
                        name = "CommandExecError",
                        value = "fork/exec /bin/sh: argument list too long",
                        timestamp = 1,
                    )
            }
        assertNull(ExecdEventSupport.inferForegroundExitCode(startFailure))
    }

    @Test
    fun `foreground exit code prefers wire complete exitCode when present`() {
        val withWire =
            Execution().apply {
                complete = ExecutionComplete(timestamp = 1, executionTimeInMillis = 1, exitCode = 0)
            }
        assertEquals(0, ExecdEventSupport.inferForegroundExitCode(withWire))
    }

    @Test
    fun `decodes execution_complete and error exit_code wire fields`() {
        val complete =
            decode(
                """{"type":"execution_complete","timestamp":10,"execution_time":5,"exit_code":0}""",
            )
        assertNotNull(complete)
        assertEquals("execution_complete", complete!!.type)
        assertEquals(0L, complete.exitCode)

        val error =
            decode(
                """{"type":"error","timestamp":11,"error":{"ename":"CommandExecError","evalue":"3",""" +
                    """"traceback":["exit status 3"],"exit_code":3}}""",
            )
        assertNotNull(error)
        assertEquals("error", error!!.type)
        assertNotNull(error.error)
        assertEquals(3L, error.error!!.exitCode)
        assertTrue(reported.isEmpty())
    }
}
