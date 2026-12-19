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

package com.alibaba.opensandbox.sandbox.transport

import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxWakeTimeoutException
import okhttp3.MediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okio.BufferedSink
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import java.time.Duration
import java.util.Random

class WakeRetryInterceptorTest {
    private lateinit var server: MockWebServer

    @BeforeEach
    fun setUp() {
        server = MockWebServer()
        server.start()
    }

    @AfterEach
    fun tearDown() {
        server.shutdown()
    }

    private fun wakePolicy(
        enabled: Boolean = true,
        maxAttempts: Int = 5,
        deadline: Duration? = Duration.ofSeconds(60),
    ): RetryPolicy =
        RetryPolicy(
            maxRetries = 0,
            wakeRetryEnabled = enabled,
            wakeMaxAttempts = maxAttempts,
            wakeOverallDeadline = deadline,
        )

    private fun client(policy: RetryPolicy): OkHttpClient =
        OkHttpClient.Builder()
            .retryOnConnectionFailure(false)
            .addInterceptor(RetryInterceptor(policy, rng = Random(0), sleeper = {}))
            .build()

    private fun marked(vararg headers: Pair<String, String>): MockResponse {
        val response = MockResponse().setResponseCode(503)
        response.setHeader("OpenSandbox-Wake", "expired")
        // OkHttp's built-in follow-up interceptor silently retries a 503
        // carrying `Retry-After: 0`, consuming the queued mock response; use the
        // gateway's real default of 1s. The test client's sleeper is a no-op.
        response.setHeader("Retry-After", "1")
        headers.forEach { (name, value) -> response.setHeader(name, value) }
        return response
    }

    private fun post(
        client: OkHttpClient,
        body: RequestBody,
    ): okhttp3.Response {
        val req = Request.Builder().url(server.url("/")).post(body).build()
        return client.newCall(req).execute()
    }

    @Test
    fun `marked 503 on POST is retried and succeeds`() {
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))
        val code = post(client(wakePolicy()), "x".toRequestBody()).use { it.code }
        assertEquals(200, code)
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `exhaustion throws SandboxWakeTimeoutException with attempts and waited`() {
        repeat(3) { server.enqueue(marked()) }
        val exception =
            assertThrows(SandboxWakeTimeoutException::class.java) {
                post(client(wakePolicy(maxAttempts = 3)), "x".toRequestBody()).use { it.code }
            }
        assertEquals(3, exception.attempts)
        assertTrue(!exception.waited.isNegative)
        assertEquals(503, exception.statusCode)
        assertEquals(SandboxError.WAKE_TIMEOUT, exception.error.code)
        assertFalse(exception.isRetryable)
        assertEquals(3, server.requestCount)
    }

    @Test
    fun `disabled wake policy returns the marked 503 untouched`() {
        server.enqueue(marked())
        val code = post(client(wakePolicy(enabled = false)), "x".toRequestBody()).use { it.code }
        assertEquals(503, code)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `bare 503 is not retried for POST`() {
        server.enqueue(MockResponse().setResponseCode(503))
        val code = post(client(wakePolicy()), "x".toRequestBody()).use { it.code }
        assertEquals(503, code)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `forged marker value does not trigger retry`() {
        server.enqueue(
            MockResponse()
                .setResponseCode(503)
                .setHeader("OpenSandbox-Wake", "bogus"),
        )
        val code = post(client(wakePolicy()), "x".toRequestBody()).use { it.code }
        assertEquals(503, code)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `non-replayable body is never retried`() {
        server.enqueue(marked())
        val streamingBody =
            object : RequestBody() {
                override fun contentType(): MediaType? = null

                override fun contentLength(): Long = -1L

                override fun writeTo(sink: BufferedSink) {
                    sink.writeUtf8("chunk")
                }
            }
        val code = post(client(wakePolicy()), streamingBody).use { it.code }
        assertEquals(503, code)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `retry-after exceeding the remaining wake budget ends the retry`() {
        server.enqueue(marked("Retry-After" to "30"))
        val exception =
            assertThrows(SandboxWakeTimeoutException::class.java) {
                post(client(wakePolicy(deadline = Duration.ofSeconds(10))), "x".toRequestBody()).use { it.code }
            }
        assertEquals(1, exception.attempts)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `wake retry does not consume the idempotent retry budget`() {
        // maxRetries = 0 (no status retries) and wake enabled by default: the
        // marked 503 is still retried by the wake contract alone.
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))
        val code = post(client(RetryPolicy(maxRetries = 0)), "x".toRequestBody()).use { it.code }
        assertEquals(200, code)
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `wake timeout exception carries request id and body`() {
        server.enqueue(marked("X-Request-ID" to "req-42"))
        val exception =
            assertThrows(SandboxWakeTimeoutException::class.java) {
                post(client(wakePolicy(maxAttempts = 1)), "x".toRequestBody()).use { it.code }
            }
        assertEquals("req-42", exception.requestId)
    }

    @Test
    fun `retry policy validation`() {
        assertThrows(IllegalArgumentException::class.java) {
            RetryPolicy(wakeMaxAttempts = 0)
        }
        assertThrows(IllegalArgumentException::class.java) {
            RetryPolicy(wakeOverallDeadline = Duration.ZERO)
        }
        assertThrows(IllegalArgumentException::class.java) {
            RetryPolicy(wakeOverallDeadline = Duration.ofSeconds(-1))
        }
        val disabled = RetryPolicy.disabled()
        assertFalse(disabled.wakeRetryEnabled)
        // A wake-only policy still requires the interceptor.
        assertTrue(RetryPolicy(maxRetries = 0).wrapsTransport())
    }

    @Test
    fun `wake retry logs and fires onRetry with WAKE_TIMEOUT cause`() {
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))

        val events = mutableListOf<RetryEvent>()
        val policy =
            RetryPolicy(
                maxRetries = 0,
                wakeRetryEnabled = true,
                wakeMaxAttempts = 5,
                wakeOverallDeadline = Duration.ofSeconds(60),
                onRetry = { events.add(it) },
            )
        val code = post(client(policy), "x".toRequestBody()).use { it.code }

        assertEquals(200, code)
        assertEquals(1, events.size)
        val event = events.single()
        assertEquals(RetryCause.WAKE_TIMEOUT, event.cause)
        assertEquals(503, event.statusCode)
        assertEquals(2, event.attempt)
        assertEquals(1, event.retriesUsed)
    }

    @Test
    fun `wake events keep attempt numbering monotonic across a bare 503`() {
        // A bare 503 retried on the generic path (GET is idempotent), then a
        // marked 503 on the wake path: attempt numbers must not repeat.
        server.enqueue(MockResponse().setResponseCode(503))
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))

        val events = mutableListOf<RetryEvent>()
        val policy =
            RetryPolicy(
                maxRetries = 1,
                wakeRetryEnabled = true,
                wakeMaxAttempts = 5,
                wakeOverallDeadline = Duration.ofSeconds(60),
                onRetry = { events.add(it) },
            )
        val req = Request.Builder().url(server.url("/")).get().build()
        val code =
            OkHttpClient.Builder()
                .retryOnConnectionFailure(false)
                .addInterceptor(RetryInterceptor(policy, rng = Random(0), sleeper = {}))
                .build()
                .newCall(req)
                .execute()
                .use { it.code }

        assertEquals(200, code)
        assertEquals(2, events.size)
        assertEquals(RetryCause.STATUS_503, events[0].cause)
        assertEquals(2, events[0].attempt)
        assertEquals(RetryCause.WAKE_TIMEOUT, events[1].cause)
        assertEquals(3, events[1].attempt)
    }

    @Test
    fun `wake sleep is clamped to the remaining overall deadline`() {
        // Generic overallDeadline 200ms, wake Retry-After 30s (capped 60s):
        // the sleep must be clamped instead of parking 30s and dying with a
        // generic deadline error afterwards.
        server.enqueue(marked("Retry-After" to "30"))
        server.enqueue(MockResponse().setResponseCode(200))

        val policy =
            RetryPolicy(
                maxRetries = 0,
                wakeRetryEnabled = true,
                wakeMaxAttempts = 5,
                wakeOverallDeadline = Duration.ofSeconds(60),
                overallDeadline = Duration.ofMillis(200),
            )
        var slept: Duration? = null
        val started = System.nanoTime()
        val code =
            OkHttpClient.Builder()
                .retryOnConnectionFailure(false)
                .addInterceptor(
                    RetryInterceptor(
                        policy,
                        rng = Random(0),
                        sleeper = { slept = it },
                    ),
                )
                .build()
        val req =
            Request.Builder()
                .url(server.url("/"))
                .post("x".toRequestBody())
                .build()
        try {
            code.newCall(req).execute().close()
        } catch (_: RetryDeadlineExceededException) {
            // If wall-clock scheduling after Attempt 1 consumed the 200ms budget,
            // Attempt 2 aborts immediately after recording the clamped sleep.
        }
        // The interceptor clamped the sleep; verify via the recorded sleep and
        // that the call did not take anywhere near 30s.
        val elapsed = Duration.ofNanos(System.nanoTime() - started)
        assertTrue(elapsed < Duration.ofSeconds(5), "elapsed=$elapsed")
        assertTrue(slept != null && slept!! <= Duration.ofMillis(200), "slept=$slept")
    }

    @Test
    fun `ordinary Retry-After cannot consume the remaining wake budget`() {
        val events = mutableListOf<RetryEvent>()
        val policy = RetryPolicy(wakeOverallDeadline = Duration.ofSeconds(5), onRetry = { events.add(it) })
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(502).setHeader("Retry-After", "6").setBody("upstream error"))
        server.enqueue(MockResponse().setResponseCode(200))

        val request = Request.Builder().url(server.url("/")).build()
        client(policy).newCall(request).execute().use {
            assertEquals(502, it.code)
            assertEquals("upstream error", it.body!!.string())
        }
        assertEquals(2, server.requestCount)
        assertEquals(listOf(RetryCause.WAKE_TIMEOUT), events.map { it.cause })
    }

    @Test
    fun `backoff beyond the active wake deadline preserves the transport failure`() {
        val failure = java.net.ConnectException("upstream unavailable")
        val policy =
            RetryPolicy(
                wakeOverallDeadline = Duration.ofSeconds(5),
                initialBackoff = Duration.ofSeconds(6),
                jitter = JitterMode.NONE,
            )
        var calls = 0
        val client =
            client(policy).newBuilder()
                .addInterceptor { chain ->
                    calls++
                    if (calls == 2) throw failure
                    chain.proceed(chain.request())
                }.build()
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))
        val request = Request.Builder().url(server.url("/")).build()

        val thrown = assertThrows(java.net.ConnectException::class.java) { client.newCall(request).execute().close() }
        assertEquals(failure, thrown)
        assertEquals(2, calls)
    }

    @Test
    fun `without a wake marker the ordinary retry has its own budget`() {
        server.enqueue(MockResponse().setResponseCode(429).setHeader("Retry-After", "6"))
        server.enqueue(MockResponse().setResponseCode(200))
        val request = Request.Builder().url(server.url("/")).build()
        val policy = RetryPolicy(wakeOverallDeadline = Duration.ofSeconds(5))

        client(policy).newCall(request).execute().use { assertEquals(200, it.code) }
        assertEquals(2, server.requestCount)
    }

    private fun timedClient(
        deadline: Duration?,
        overallDeadline: Duration? = null,
        advance: (Duration) -> Duration = { it },
    ): OkHttpClient {
        var now = 0L
        val policy = RetryPolicy(wakeOverallDeadline = deadline, overallDeadline = overallDeadline)
        val retry = RetryInterceptor(policy, sleeper = { now += advance(it).toNanos() })
        return OkHttpClient.Builder()
            .retryOnConnectionFailure(false)
            .addInterceptor { chain -> retry.intercept(chain) { now } }
            .build()
    }

    @Test
    fun `ordinary wait must leave time to dispatch after a wake`() {
        val request = Request.Builder().url(server.url("/")).build()
        for (deadline in listOf(Duration.ofSeconds(2), Duration.ofMillis(2001), null)) {
            server.enqueue(marked())
            server.enqueue(MockResponse().setResponseCode(429).setHeader("Retry-After", "1"))
            val fits = deadline != Duration.ofSeconds(2)
            if (fits) server.enqueue(MockResponse().setResponseCode(200))
            timedClient(deadline).newCall(request).execute().use {
                assertEquals(if (fits) 200 else 429, it.code)
            }
        }
        assertEquals(8, server.requestCount)
    }

    @Test
    fun `late scheduler after ordinary backoff does not dispatch or claim a wake timeout`() {
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(502).setHeader("Retry-After", "2"))
        server.enqueue(MockResponse().setResponseCode(200))
        val client = timedClient(Duration.ofSeconds(4)) { if (it.seconds == 2L) it.plusSeconds(2) else it }
        val request = Request.Builder().url(server.url("/")).build()

        assertThrows(RetryDeadlineExceededException::class.java) { client.newCall(request).execute().close() }
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `a marked wait can use the last second but cannot dispatch at the wake deadline`() {
        server.enqueue(marked("X-Request-ID" to "wake-id"))
        server.enqueue(MockResponse().setResponseCode(200))
        val deadline = Duration.ofSeconds(1)
        val client = timedClient(deadline)

        val failure =
            assertThrows(SandboxWakeTimeoutException::class.java) {
                post(client, "x".toRequestBody()).close()
            }
        assertEquals(deadline, failure.waited)
        assertEquals("wake-id", failure.requestId)
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `overall deadline takes precedence when both deadlines expire during a wake wait`() {
        server.enqueue(marked())
        server.enqueue(MockResponse().setResponseCode(200))
        val deadline = Duration.ofSeconds(1)
        val client = timedClient(deadline, overallDeadline = deadline)

        assertThrows(RetryDeadlineExceededException::class.java) {
            post(client, "x".toRequestBody()).close()
        }
        assertEquals(1, server.requestCount)
    }

    @Test
    fun `late scheduler after a marked response retains wake diagnostics`() {
        server.enqueue(marked("X-Request-ID" to "wake-id"))
        server.enqueue(MockResponse().setResponseCode(200))
        val client = timedClient(Duration.ofSeconds(2)) { Duration.ofSeconds(3) }

        val failure =
            assertThrows(SandboxWakeTimeoutException::class.java) {
                post(client, "x".toRequestBody()).close()
            }
        assertEquals(1, server.requestCount)
        assertEquals(1, failure.attempts)
        assertEquals(Duration.ofSeconds(3), failure.waited)
        assertEquals("wake-id", failure.requestId)
    }
}
