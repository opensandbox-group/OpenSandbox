/*
 * Copyright 2025 The OpenSandbox Authors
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

package com.alibaba.opensandbox.codeinterpreter.infrastructure.adapters.service

import com.alibaba.opensandbox.codeinterpreter.domain.models.execd.executions.RunCodeRequest
import com.alibaba.opensandbox.sandbox.HttpClientProvider
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxRateLimitException
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.ExecutionHandlers
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.ExecutionResult
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class CodesAdapterTest {
    private lateinit var mockWebServer: MockWebServer
    private lateinit var codesAdapter: CodesAdapter
    private lateinit var httpClientProvider: HttpClientProvider

    @BeforeEach
    fun setUp() {
        mockWebServer = MockWebServer()
        mockWebServer.start()

        val host = mockWebServer.hostName
        val port = mockWebServer.port
        val config =
            ConnectionConfig.builder()
                .domain("$host:$port")
                .protocol("http")
                .build()

        val endpoint = SandboxEndpoint("$host:$port")
        httpClientProvider = HttpClientProvider(config)
        codesAdapter = CodesAdapter(endpoint, httpClientProvider)
    }

    @AfterEach
    fun tearDown() {
        mockWebServer.shutdown()
        httpClientProvider.close()
    }

    @Test
    fun `ping should rethrow auth rejection`() {
        listOf(401, 403).forEach { status ->
            mockWebServer.enqueue(MockResponse().setResponseCode(status))

            val error =
                assertThrows(SandboxApiException::class.java) {
                    codesAdapter.ping()
                }

            assertEquals(status, error.statusCode)
        }
    }

    @Test
    fun `ping should report non-auth failures as false`() {
        mockWebServer.enqueue(MockResponse().setResponseCode(503))

        assertFalse(codesAdapter.ping())
    }

    @Test
    fun `createContext should send correct request`() {
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody("""{"id":"ctx-123", "language":"python"}"""),
        )

        val context = codesAdapter.createContext("python")

        assertEquals("ctx-123", context.id)
        assertEquals("python", context.language)

        val request = mockWebServer.takeRequest()
        assertEquals("POST", request.method)
        assertEquals("/code/context", request.path)
    }

    @Test
    fun `createContext should include endpoint headers`() {
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody("""{"id":"ctx-123", "language":"python"}"""),
        )

        val host = mockWebServer.hostName
        val port = mockWebServer.port
        val config =
            ConnectionConfig.builder()
                .domain("$host:$port")
                .protocol("http")
                .build()
        val endpoint = SandboxEndpoint("$host:$port", mapOf("X-Endpoint" to "endpoint"))

        HttpClientProvider(config).use { provider ->
            val adapter = CodesAdapter(endpoint, provider)
            adapter.createContext("python")
        }

        val request = mockWebServer.takeRequest()
        assertEquals("endpoint", request.getHeader("X-Endpoint"))
    }

    @Test
    fun `run should stream events correctly`() {
        // SSE format
        val event1 = """{"type":"stdout","text":"Hello World","timestamp":1672531200000}"""
        val event2 = """{"type":"execution_complete","execution_time":100,"timestamp":1672531201000}"""

        val responseBody = "$event1\n$event2\n"

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody(responseBody),
        )

        val receivedOutput = StringBuilder()
        val latch = CountDownLatch(1)
        var executionTime = -1L

        val handlers =
            ExecutionHandlers.builder()
                .onStdout { msg -> receivedOutput.append(msg.text) }
                .onExecutionComplete { complete ->
                    executionTime = complete.executionTimeInMillis
                    latch.countDown()
                }
                .build()

        val request =
            RunCodeRequest.builder()
                .code("print('Hello World')")
                .handlers(handlers)
                .build()

        val execution = codesAdapter.run(request)

        assertTrue(latch.await(2, TimeUnit.SECONDS), "Timed out waiting for completion")
        assertEquals("Hello World", receivedOutput.toString())
        assertEquals(100L, executionTime)
        assertEquals(100L, execution.complete?.executionTimeInMillis)
        // A completion event implies success (aligned with the commands
        // adapter and the Codes.run KDoc, which promises an exit code).
        assertEquals(0, execution.exitCode)

        val recordedRequest = mockWebServer.takeRequest()
        assertEquals("/code", recordedRequest.path)
        assertEquals("POST", recordedRequest.method)
    }

    @Test
    fun `run should preserve MIME representations in extraProperties`() {
        val rich =
            """{"type":"result","timestamp":1,"results":{"text":"<Image>","text/plain":"alternate",""" +
                """"text/html":"<b>chart</b>","image/png":"iVBORw0KGgo=","application/json":{"weekly":[2,null]},""" +
                """"application/vnd.count+json":2,"application/vnd.none+json":null}}"""
        val imageOnly = """{"type":"result","timestamp":2,"results":{"image/png":"AAAA"}}"""
        val empty = """{"type":"result","timestamp":3}"""
        val complete = """{"type":"execution_complete","execution_time":1,"timestamp":4}"""
        mockWebServer.enqueue(MockResponse().setBody("$rich\n$imageOnly\n$empty\n$complete\n"))

        val received = mutableListOf<ExecutionResult>()
        val handlers = ExecutionHandlers.builder().onResult { received.add(it) }.build()

        val execution = codesAdapter.run("Image('chart.png')", "python", handlers)

        assertEquals(listOf("<Image>", "", ""), execution.result.map { it.text })
        assertEquals(
            listOf(
                mapOf(
                    "text/plain" to "alternate",
                    "text/html" to "<b>chart</b>",
                    "image/png" to "iVBORw0KGgo=",
                    "application/json" to """{"weekly":[2,null]}""",
                    "application/vnd.count+json" to "2",
                    "application/vnd.none+json" to "null",
                ),
                mapOf("image/png" to "AAAA"),
                emptyMap(),
            ),
            execution.result.map { it.extraProperties },
        )
        assertEquals(execution.result.size, received.size)
        execution.result.zip(received).forEach { (stored, handled) -> assertSame(stored, handled) }
    }

    @Test
    fun `run should surface a handler failure`() {
        val error = """data: {"type":"error","error":{"ename":"ValueError","evalue":"bad value"},"timestamp":1}"""
        val stdout = """data: {"type":"stdout","text":"late","timestamp":2}"""
        mockWebServer.enqueue(MockResponse().setBody("$error\n\n$stdout\n\n"))

        val failure = IllegalStateException("error handler failed")
        val receivedOutput = mutableListOf<String>()
        val handlers =
            ExecutionHandlers.builder()
                .onError { throw failure }
                .onStdout { receivedOutput.add(it.text) }
                .build()

        val exception =
            assertThrows(SandboxInternalException::class.java) {
                codesAdapter.run("raise ValueError('bad value')", "python", handlers)
            }

        assertSame(failure, exception.cause)
        assertTrue(receivedOutput.isEmpty())
    }

    @Test
    fun `run should include endpoint headers`() {
        val event1 = """{"type":"stdout","text":"Hello World","timestamp":1672531200000}"""
        val event2 = """{"type":"execution_complete","execution_time":100,"timestamp":1672531201000}"""

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody("$event1\n$event2\n"),
        )

        val host = mockWebServer.hostName
        val port = mockWebServer.port
        val config =
            ConnectionConfig.builder()
                .domain("$host:$port")
                .protocol("http")
                .build()
        val endpoint = SandboxEndpoint("$host:$port", mapOf("X-Endpoint" to "endpoint"))

        HttpClientProvider(config).use { provider ->
            val adapter = CodesAdapter(endpoint, provider)
            val request =
                RunCodeRequest.builder()
                    .code("print('Hello World')")
                    .handlers(ExecutionHandlers.builder().build())
                    .build()

            adapter.run(request)
        }

        val recordedRequest = mockWebServer.takeRequest()
        assertEquals("endpoint", recordedRequest.getHeader("X-Endpoint"))
    }

    @Test
    fun `interrupt should send correct request`() {
        mockWebServer.enqueue(MockResponse().setResponseCode(204))

        codesAdapter.interrupt("exec-123")

        val request = mockWebServer.takeRequest()
        assertEquals("DELETE", request.method)
        assertEquals("/code", request.requestUrl?.encodedPath)
        assertEquals("exec-123", request.requestUrl?.queryParameter("id"))
    }

    @Test
    fun `deleteContexts should send language query`() {
        mockWebServer.enqueue(MockResponse().setResponseCode(204))

        codesAdapter.deleteContexts("python")

        val request = mockWebServer.takeRequest()
        assertEquals("DELETE", request.method)
        assertEquals("/code/contexts", request.requestUrl?.encodedPath)
        assertEquals("python", request.requestUrl?.queryParameter("language"))
    }

    @Test
    fun `run should expose request id on api exception`() {
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(500)
                .addHeader("X-Request-ID", "req-kotlin-code-123")
                .setBody("""{"code":"INTERNAL_ERROR","message":"boom"}"""),
        )

        val request = RunCodeRequest.builder().code("print('boom')").build()
        val ex = assertThrows(SandboxApiException::class.java) { codesAdapter.run(request) }

        assertEquals(500, ex.statusCode)
        assertEquals("req-kotlin-code-123", ex.requestId)
    }

    @Test
    fun `run should map unstructured rate limit response metadata`() {
        val responseBody = "slow down"
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(429)
                .addHeader("X-Request-ID", "req-kotlin-code-rate-limit")
                .addHeader("Retry-After", "2")
                .setBody(responseBody),
        )

        val request = RunCodeRequest.builder().code("print('slow')").build()
        val ex = assertThrows(SandboxRateLimitException::class.java) { codesAdapter.run(request) }

        assertEquals(429, ex.statusCode)
        assertEquals("RATE_LIMIT", ex.error.code)
        assertEquals("req-kotlin-code-rate-limit", ex.requestId)
        assertEquals(Duration.ofSeconds(2), ex.retryAfter)
        assertEquals(responseBody, ex.responseBody)
        assertTrue(ex.isRetryable)
    }

    @Test
    fun `run parses SSE data-framed lines and comments, not just raw JSON`() {
        // Regression: run() used to treat every non-blank line as a whole JSON
        // event, so any SSE-framing hop (data:/event: fields) silently dropped
        // every event.
        val body =
            """
            data: {"type":"stdout","text":"framed","timestamp":1}

            event: message
            data: {"type":"stderr","text":"oops","timestamp":2}

            : keepalive
            data: {"type":"execution_complete","execution_time":7,"timestamp":3}

            """.trimIndent() + "\n"

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody(body),
        )

        val execution = codesAdapter.run(RunCodeRequest.builder().code("1+1").build())

        assertEquals("framed", execution.logs.stdout.firstOrNull()?.text)
        assertEquals("oops", execution.logs.stderr.firstOrNull()?.text)
        assertEquals(0, execution.exitCode)
    }

    @Test
    fun `run rejects foreground stream ending without terminal event`() {
        val cutOffCases =
            listOf(
                "" to emptyList(),
                ("""data: {"type":"init","text":"exec-cut","timestamp":1}""" + "\n\n") to emptyList(),
                (
                    """data: {"type":"init","text":"exec-cut","timestamp":1}""" +
                        "\n\n" +
                        """data: {"type":"stdout","text":"step 1\n","timestamp":2}""" +
                        "\n\n"
                ) to listOf("step 1\n"),
            )

        for ((body, expectedStdout) in cutOffCases) {
            mockWebServer.enqueue(MockResponse().setResponseCode(200).setBody(body))
            val seenStdout = mutableListOf<String>()
            val handlers =
                ExecutionHandlers.builder()
                    .onStdout { msg -> seenStdout.add(msg.text) }
                    .build()

            val ex =
                assertThrows(SandboxException::class.java) {
                    codesAdapter.run(
                        RunCodeRequest.builder()
                            .code("long_job()")
                            .handlers(handlers)
                            .build(),
                    )
                }
            assertEquals(SandboxError.COMMAND_STREAM_INCOMPLETE, ex.error.code)
            assertEquals(expectedStdout, seenStdout)
        }
    }
}
