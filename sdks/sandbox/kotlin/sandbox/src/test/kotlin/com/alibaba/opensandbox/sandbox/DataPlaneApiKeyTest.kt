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

package com.alibaba.opensandbox.sandbox

import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.service.HealthAdapter
import okhttp3.Request
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import java.util.concurrent.TimeUnit

/**
 * Execd-plane requests follow the same tenant API key contract as the Python, JavaScript, Go
 * and C# SDKs. A request routed through the server proxy passes the server's auth gate and
 * carries the key. A request made directly to the sandbox terminates inside it, which performs
 * no auth, so no key may travel there.
 */
@Suppress("DEPRECATION")
class DataPlaneApiKeyTest {
    private lateinit var server: MockWebServer
    private lateinit var otherOrigin: MockWebServer

    @BeforeEach
    fun setUp() {
        server = MockWebServer()
        server.start()
        otherOrigin = MockWebServer()
        otherOrigin.start()
    }

    @AfterEach
    fun tearDown() {
        server.shutdown()
        otherOrigin.shutdown()
    }

    private fun ping(
        builder: ConnectionConfig.Builder,
        endpointHeaders: Map<String, String> = emptyMap(),
    ) {
        HttpClientProvider(builder.build()).use { provider ->
            val endpoint = SandboxEndpoint(endpoint = "${server.hostName}:${server.port}", headers = endpointHeaders)
            // HealthAdapter.ping reports a failed request as false instead of throwing, so a
            // broken interceptor would otherwise be indistinguishable from a dropped key.
            assertTrue(HealthAdapter(provider, endpoint).ping("sandbox-id"), "the health request did not succeed")
        }
    }

    private fun recordedKeys(webServer: MockWebServer = server): List<String> {
        // No request means no evidence: an absent key counts only once a request has arrived.
        val recorded = requireNotNull(webServer.takeRequest(5, TimeUnit.SECONDS)) { "no request reached the server" }
        return recorded.headers.values("OPEN-SANDBOX-API-KEY")
    }

    private fun proxy(builder: ConnectionConfig.Builder): ConnectionConfig.Builder = builder.useServerProxy(true)

    @Test
    fun `server-proxy request carries the configured api key`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(proxy(ConnectionConfig.builder().apiKey("configured-key")))

        assertEquals(listOf("configured-key"), recordedKeys())
    }

    @Test
    fun `server-proxy stream carries the configured api key`() {
        server.enqueue(MockResponse().setResponseCode(200))

        HttpClientProvider(proxy(ConnectionConfig.builder()).apiKey("configured-key").build()).use { provider ->
            val request = Request.Builder().url(server.url("/command")).build()
            provider.sseClient.newCall(request).execute().use { it.body?.close() }
        }

        assertEquals(listOf("configured-key"), recordedKeys())
    }

    @Test
    fun `server-proxy request keeps an explicit api key header`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(
            proxy(ConnectionConfig.builder())
                .apiKey("configured-key")
                .addHeader("open-sandbox-api-key", "explicit-key"),
        )

        assertEquals(listOf("explicit-key"), recordedKeys())
    }

    @Test
    fun `server-proxy request keeps an endpoint api key`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(
            proxy(ConnectionConfig.builder()).apiKey("configured-key"),
            endpointHeaders = mapOf("OPEN-SANDBOX-API-KEY" to "endpoint-key"),
        )

        assertEquals(listOf("endpoint-key"), recordedKeys())
    }

    @Test
    fun `server-proxy request omits the header when no key is configured`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(proxy(ConnectionConfig.builder()))

        assertEquals(emptyList<String>(), recordedKeys())
    }

    @Test
    fun `server-proxy redirect to another origin drops the api key`() {
        server.enqueue(
            MockResponse()
                .setResponseCode(302)
                .setHeader("Location", otherOrigin.url("/final")),
        )
        otherOrigin.enqueue(MockResponse().setResponseCode(200))

        ping(proxy(ConnectionConfig.builder()).apiKey("configured-key"))

        assertEquals(listOf("configured-key"), recordedKeys())
        assertEquals(emptyList<String>(), recordedKeys(otherOrigin))
    }

    @Test
    fun `direct request drops an explicit api key header`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(
            ConnectionConfig.builder()
                .apiKey("configured-key")
                .addHeader("OPEN-SANDBOX-API-KEY", "explicit-key"),
        )

        assertEquals(emptyList<String>(), recordedKeys())
    }

    @Test
    fun `direct request drops a lowercase explicit api key header`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(
            ConnectionConfig.builder()
                .apiKey("configured-key")
                .addHeader("open-sandbox-api-key", "explicit-key"),
        )

        assertEquals(emptyList<String>(), recordedKeys())
    }

    @Test
    fun `direct request drops an endpoint api key`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(
            ConnectionConfig.builder().apiKey("configured-key"),
            endpointHeaders = mapOf("OPEN-SANDBOX-API-KEY" to "endpoint-key"),
        )

        assertEquals(emptyList<String>(), recordedKeys())
    }

    @Test
    fun `direct request never carries the configured api key`() {
        server.enqueue(MockResponse().setResponseCode(200))

        ping(ConnectionConfig.builder().apiKey("configured-key"))

        assertEquals(emptyList<String>(), recordedKeys())
    }

    @Test
    fun `direct config still authenticates lifecycle requests`() {
        server.enqueue(MockResponse().setResponseCode(200))

        HttpClientProvider(ConnectionConfig.builder().apiKey("configured-key").build()).use { provider ->
            val request = Request.Builder().url(server.url("/sandboxes")).build()
            provider.authenticatedClient.newCall(request).execute().use { it.body?.close() }
        }

        assertEquals(listOf("configured-key"), recordedKeys())
    }
}
