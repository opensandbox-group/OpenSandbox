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

import com.alibaba.opensandbox.sandbox.HttpClientProvider
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.transport.RetryPolicy
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.SocketPolicy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.assertThrows
import org.junit.jupiter.api.assertTimeoutPreemptively
import java.time.Duration

class HealthAdapterTest {
    private lateinit var server: MockWebServer
    private lateinit var provider: HttpClientProvider

    @BeforeEach
    fun setUp() {
        server = MockWebServer()
        server.start()
    }

    @AfterEach
    fun tearDown() {
        provider.close()
        server.shutdown()
    }

    @Test
    fun `staged warmup ping performs one HTTP attempt when sandbox is not ready`() {
        provider = provider(stagedWarmup = true)
        val adapter = adapter(provider)
        server.enqueue(MockResponse().setResponseCode(503))
        server.enqueue(MockResponse().setResponseCode(200))

        assertFalse(adapter.ping("sandbox-id"))
        assertEquals(1, server.requestCount)

        assertTrue(adapter.ping("sandbox-id"))
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `regular ping retains configured retry behavior`() {
        provider = provider(stagedWarmup = false)
        val adapter = adapter(provider)
        server.enqueue(MockResponse().setResponseCode(503))
        server.enqueue(MockResponse().setResponseCode(200))

        assertTrue(adapter.ping("sandbox-id"))
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `ping timeout defaults to five seconds`() {
        provider = provider(stagedWarmup = false)

        val adapter = HealthAdapter(provider, SandboxEndpoint("${server.hostName}:${server.port}"))

        assertEquals(Duration.ofSeconds(5), adapter.pingTimeout)
    }

    @Test
    fun `ping timeout must be positive`() {
        provider = provider(stagedWarmup = false)

        listOf(Duration.ZERO, Duration.ofMillis(-1)).forEach { timeout ->
            assertThrows<IllegalArgumentException> { adapter(provider, pingTimeout = timeout) }
        }
    }

    @Test
    fun `stalled ping stops at the ping timeout`() {
        provider = provider(stagedWarmup = true)
        val adapter = adapter(provider, pingTimeout = Duration.ofMillis(200))
        server.enqueue(MockResponse().setSocketPolicy(SocketPolicy.NO_RESPONSE))

        val healthy = assertTimeoutPreemptively(Duration.ofSeconds(5)) { adapter.ping("sandbox-id") }

        assertFalse(healthy)
    }

    @Test
    fun `stalled ping stops at the ping timeout when the retry policy allows longer attempts`() {
        provider =
            provider(
                stagedWarmup = false,
                retryPolicy = RetryPolicy(maxRetries = 0, perAttemptTimeout = Duration.ofSeconds(30)),
            )
        val adapter = adapter(provider, pingTimeout = Duration.ofMillis(200))
        server.enqueue(MockResponse().setSocketPolicy(SocketPolicy.NO_RESPONSE))

        val healthy = assertTimeoutPreemptively(Duration.ofSeconds(5)) { adapter.ping("sandbox-id") }

        assertFalse(healthy)
    }

    @Test
    fun `stalled ping stops at a request timeout shorter than the cap`() {
        provider = provider(stagedWarmup = true, requestTimeout = Duration.ofMillis(200))
        val adapter = adapter(provider)
        server.enqueue(MockResponse().setSocketPolicy(SocketPolicy.NO_RESPONSE))

        val healthy = assertTimeoutPreemptively(Duration.ofSeconds(2)) { adapter.ping("sandbox-id") }

        assertFalse(healthy)
    }

    @Test
    fun `ping throws when execd rejects the credentials`() {
        provider = provider(stagedWarmup = true)
        val adapter = adapter(provider)

        listOf(401, 403).forEach { status ->
            server.enqueue(MockResponse().setResponseCode(status))

            val error = assertThrows<SandboxApiException> { adapter.ping("sandbox-id") }

            assertEquals(status, error.statusCode)
        }
    }

    @Test
    fun `ping reports other client errors as unhealthy`() {
        provider = provider(stagedWarmup = true)
        val adapter = adapter(provider)
        server.enqueue(MockResponse().setResponseCode(404))

        assertFalse(adapter.ping("sandbox-id"))
    }

    private fun provider(
        stagedWarmup: Boolean,
        requestTimeout: Duration? = null,
        retryPolicy: RetryPolicy? = null,
    ): HttpClientProvider {
        val config =
            ConnectionConfig.builder()
                .protocol("http")
                .apply { if (requestTimeout != null) requestTimeout(requestTimeout) }
                .apply { if (retryPolicy != null) retryPolicy(retryPolicy) }
                .build()
                .let { if (stagedWarmup) it.copyForStagedWarmup() else it }
        return HttpClientProvider(config)
    }

    private fun adapter(
        provider: HttpClientProvider,
        pingTimeout: Duration = HealthAdapter.HEALTH_PING_TIMEOUT,
    ): HealthAdapter =
        HealthAdapter(
            provider,
            SandboxEndpoint("${server.hostName}:${server.port}"),
            pingTimeout,
        )
}
