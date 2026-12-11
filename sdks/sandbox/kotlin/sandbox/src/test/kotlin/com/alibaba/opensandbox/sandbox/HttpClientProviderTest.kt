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
import com.alibaba.opensandbox.sandbox.domain.models.execd.EXECD_ACCESS_TOKEN_HEADER
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.infrastructure.factory.AdapterFactory
import com.alibaba.opensandbox.sandbox.transport.RetryInterceptor
import com.alibaba.opensandbox.sandbox.transport.RetryPolicy
import okhttp3.Request
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.time.Duration

class HttpClientProviderTest {
    @Test
    fun `SSE client disables all automatic retries for every retry policy`() {
        val policies =
            listOf(
                RetryPolicy(),
                RetryPolicy.disabled(),
                RetryPolicy(maxRetries = 0, overallDeadline = Duration.ofSeconds(5)),
            )

        policies.forEach { policy ->
            HttpClientProvider(
                ConnectionConfig.builder()
                    .retryPolicy(policy)
                    .build(),
            ).use { provider ->
                assertFalse(provider.sseClient.retryOnConnectionFailure)
                assertFalse(provider.sseClient.interceptors.any { it is RetryInterceptor })
            }
        }
    }

    @Test
    fun `SSE client bounds the gap between stream bytes but not the whole stream`() {
        mapOf(
            Duration.ofSeconds(5) to 30_000,
            Duration.ofSeconds(120) to 120_000,
        ).forEach { (requestTimeout, readTimeoutMillis) ->
            HttpClientProvider(
                ConnectionConfig.builder()
                    .requestTimeout(requestTimeout)
                    .build(),
            ).use { provider ->
                assertEquals(readTimeoutMillis, provider.sseClient.readTimeoutMillis)
                assertEquals(0, provider.sseClient.callTimeoutMillis)
            }
        }
    }

    @Test
    fun `staged warmup health client is single attempt and shares transport resources`() {
        HttpClientProvider(ConnectionConfig.builder().build().copyForStagedWarmup()).use { provider ->
            assertTrue(provider.httpClient.interceptors.any { it is RetryInterceptor })
            assertFalse(provider.singleAttemptClient.retryOnConnectionFailure)
            assertFalse(provider.singleAttemptClient.interceptors.any { it is RetryInterceptor })
            assertSame(provider.httpClient.dispatcher, provider.singleAttemptClient.dispatcher)
            assertSame(provider.httpClient.connectionPool, provider.singleAttemptClient.connectionPool)
        }
    }

    @Test
    fun `single attempt config disables policy retry and OkHttp recovery without changing public disabled policy`() {
        val retrying =
            ConnectionConfig.builder()
                .retryPolicy(RetryPolicy(retryableStatusCodesNonIdempotent = setOf(429)))
                .build()
        HttpClientProvider(retrying).use { provider ->
            assertFalse(provider.authenticatedClient.retryOnConnectionFailure)
            assertTrue(provider.authenticatedClient.interceptors.any { it is RetryInterceptor })
        }
        HttpClientProvider(retrying.copyForSingleAttempt()).use { provider ->
            assertFalse(provider.authenticatedClient.retryOnConnectionFailure)
            assertFalse(provider.authenticatedClient.interceptors.any { it is RetryInterceptor })
        }

        val publicDisabled =
            ConnectionConfig.builder()
                .retryPolicy(RetryPolicy.disabled())
                .build()

        HttpClientProvider(publicDisabled).use { provider ->
            assertTrue(provider.authenticatedClient.retryOnConnectionFailure)
            assertFalse(provider.authenticatedClient.interceptors.any { it is RetryInterceptor })
        }
        HttpClientProvider(publicDisabled.copyForSingleAttempt()).use { provider ->
            assertFalse(provider.authenticatedClient.retryOnConnectionFailure)
            assertFalse(provider.authenticatedClient.interceptors.any { it is RetryInterceptor })
        }
    }

    @Test
    fun `debug logging interceptor redacts X-EXECD-ACCESS-TOKEN header`() {
        HttpClientProvider(
            ConnectionConfig.builder()
                .debug(true)
                .build(),
        ).use { provider ->
            val loggingInterceptor =
                provider.httpClient.interceptors
                    .filterIsInstance<okhttp3.logging.HttpLoggingInterceptor>()
                    .single()
            val field = okhttp3.logging.HttpLoggingInterceptor::class.java.getDeclaredField("headersToRedact")
            field.isAccessible = true
            @Suppress("UNCHECKED_CAST")
            val redacted = field.get(loggingInterceptor) as Set<String>
            assertTrue(
                redacted.any { it.equals("X-EXECD-ACCESS-TOKEN", ignoreCase = true) },
                "Expected X-EXECD-ACCESS-TOKEN to be in headersToRedact, got: $redacted",
            )
        }
    }

    @Test
    fun `cross-origin redirect strips the endpoint execd access token`() {
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                target.enqueue(MockResponse().setBody("ok"))
                source.enqueue(
                    MockResponse()
                        .setResponseCode(302)
                        .setHeader("Location", target.url("/final")),
                )

                val endpoint =
                    SandboxEndpoint(
                        "${source.hostName}:${source.port}",
                        // Endpoint resolution and callers may spell the header any way they like.
                        headers = mapOf("x-execd-access-token" to "endpoint-secret"),
                    )

                HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                    assertTrue(AdapterFactory(provider).createHealth(endpoint).ping("sandbox-id"))
                }

                // The endpoint that issued the token still authenticates with it...
                assertEquals("endpoint-secret", source.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER))
                // ...but the redirect target never receives it.
                assertNull(target.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER))
            }
        }
    }

    @Test
    fun `same-origin redirect keeps the endpoint execd access token`() {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/final"))
            server.enqueue(MockResponse().setBody("ok"))
            val endpoint =
                SandboxEndpoint(
                    "${server.hostName}:${server.port}",
                    headers = mapOf(EXECD_ACCESS_TOKEN_HEADER to "endpoint-secret"),
                )

            HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                assertTrue(AdapterFactory(provider).createHealth(endpoint).ping("sandbox-id"))
            }

            repeat(2) {
                assertEquals("endpoint-secret", server.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER))
            }
        }
    }

    @Test
    fun `every provider client keeps credentials stripped after a cross-origin hop`() {
        // OkHttp rebuilds each redirect hop from the application-level request,
        // so the token reappears on every hop and must be stripped on each one.
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                    val clients =
                        mapOf(
                            "http" to provider.httpClient,
                            "transfer" to provider.transferClient,
                            "sse" to provider.sseClient,
                        )

                    for ((label, client) in clients) {
                        target.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/next"))
                        target.enqueue(
                            MockResponse()
                                .setResponseCode(302)
                                .setHeader("Location", source.url("/final")),
                        )
                        source.enqueue(
                            MockResponse()
                                .setResponseCode(302)
                                .setHeader("Location", target.url("/hop")),
                        )
                        source.enqueue(MockResponse().setBody("ok"))

                        // Isolated-session and transfer adapters set endpoint headers on the
                        // request itself rather than through an interceptor.
                        val request =
                            Request.Builder()
                                .url(source.url("/ping"))
                                .header(EXECD_ACCESS_TOKEN_HEADER, "endpoint-secret")
                                .header("OPEN-SANDBOX-API-KEY", "proxy-api-key")
                                .build()
                        client.newCall(request).execute().use { response ->
                            assertEquals(200, response.code, label)
                        }

                        val sourceReq = source.takeRequest()
                        assertEquals("endpoint-secret", sourceReq.getHeader(EXECD_ACCESS_TOKEN_HEADER), label)
                        assertEquals("proxy-api-key", sourceReq.getHeader("OPEN-SANDBOX-API-KEY"), label)
                        val hopReq = target.takeRequest()
                        assertNull(hopReq.getHeader(EXECD_ACCESS_TOKEN_HEADER), "$label /hop")
                        assertNull(hopReq.getHeader("OPEN-SANDBOX-API-KEY"), "$label /hop apiKey")
                        val nextReq = target.takeRequest()
                        assertNull(nextReq.getHeader(EXECD_ACCESS_TOKEN_HEADER), "$label /next")
                        assertNull(nextReq.getHeader("OPEN-SANDBOX-API-KEY"), "$label /next apiKey")
                        val finalReq = source.takeRequest()
                        assertNull(finalReq.getHeader(EXECD_ACCESS_TOKEN_HEADER), "$label /final")
                        assertNull(finalReq.getHeader("OPEN-SANDBOX-API-KEY"), "$label /final apiKey")
                    }
                }
            }
        }
    }

    @Test
    fun `cross-origin redirect strips every protected OpenSandbox header`() {
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                target.enqueue(MockResponse().setBody("ok"))
                source.enqueue(
                    MockResponse()
                        .setResponseCode(302)
                        .setHeader("Location", target.url("/final")),
                )

                HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                    val request =
                        Request.Builder()
                            .url(source.url("/ping"))
                            .header("OPEN-SANDBOX-API-KEY", "tenant-key")
                            .header("OpenSandbox-Secure-Access", "secure-token")
                            .header(EXECD_ACCESS_TOKEN_HEADER, "endpoint-secret")
                            .build()
                    provider.httpClient.newCall(request).execute().use { response ->
                        assertEquals(200, response.code)
                    }
                }

                // The origin that received the credentials still authenticates with them.
                val first = source.takeRequest()
                assertEquals("tenant-key", first.getHeader("OPEN-SANDBOX-API-KEY"))
                assertEquals("secure-token", first.getHeader("OpenSandbox-Secure-Access"))
                assertEquals("endpoint-secret", first.getHeader(EXECD_ACCESS_TOKEN_HEADER))
                // The redirect target never receives any protected header.
                val redirected = target.takeRequest()
                assertNull(redirected.getHeader("OPEN-SANDBOX-API-KEY"))
                assertNull(redirected.getHeader("OpenSandbox-Secure-Access"))
                assertNull(redirected.getHeader(EXECD_ACCESS_TOKEN_HEADER))
            }
        }
    }

    @Test
    fun `same-origin redirect keeps every protected OpenSandbox header`() {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/final"))
            server.enqueue(MockResponse().setBody("ok"))

            HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                val request =
                    Request.Builder()
                        .url(server.url("/ping"))
                        .header("OPEN-SANDBOX-API-KEY", "tenant-key")
                        .header("OpenSandbox-Secure-Access", "secure-token")
                        .header(EXECD_ACCESS_TOKEN_HEADER, "endpoint-secret")
                        .build()
                provider.httpClient.newCall(request).execute().use { response ->
                    assertEquals(200, response.code)
                }
            }

            repeat(2) {
                val recorded = server.takeRequest()
                assertEquals("tenant-key", recorded.getHeader("OPEN-SANDBOX-API-KEY"))
                assertEquals("secure-token", recorded.getHeader("OpenSandbox-Secure-Access"))
                assertEquals("endpoint-secret", recorded.getHeader(EXECD_ACCESS_TOKEN_HEADER))
            }
        }
    }

    @Test
    fun `cross-origin redirect keeps unrelated custom headers`() {
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                target.enqueue(MockResponse().setBody("ok"))
                source.enqueue(
                    MockResponse()
                        .setResponseCode(302)
                        .setHeader("Location", target.url("/final")),
                )

                HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                    val request =
                        Request.Builder()
                            .url(source.url("/ping"))
                            .header("X-Custom", "keep-me")
                            .build()
                    provider.httpClient.newCall(request).execute().use { response ->
                        assertEquals(200, response.code)
                    }
                }

                source.takeRequest()
                assertEquals("keep-me", target.takeRequest().getHeader("X-Custom"))
            }
        }
    }
}
