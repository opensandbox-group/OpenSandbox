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
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import java.time.Duration

class HttpClientProviderTest {
    @Test
    fun `SSE client disables generic retries while preserving wake-timeout retry when enabled`() {
        val wakeEnabledPolicies =
            listOf(
                RetryPolicy(),
                RetryPolicy(maxRetries = 3, retryableStatusCodesNonIdempotent = setOf(503), overallDeadline = Duration.ofSeconds(5)),
            )

        wakeEnabledPolicies.forEach { policy ->
            HttpClientProvider(
                ConnectionConfig.builder()
                    .retryPolicy(policy)
                    .build(),
            ).use { provider ->
                assertFalse(provider.sseClient.retryOnConnectionFailure)
                assertTrue(provider.sseClient.interceptors.any { it is RetryInterceptor })
            }
        }

        HttpClientProvider(
            ConnectionConfig.builder()
                .retryPolicy(RetryPolicy.disabled())
                .build(),
        ).use { provider ->
            assertFalse(provider.sseClient.retryOnConnectionFailure)
            assertFalse(provider.sseClient.interceptors.any { it is RetryInterceptor })
        }

        HttpClientProvider(
            ConnectionConfig.builder()
                .retryPolicy(RetryPolicy())
                .build()
                .copyForSingleAttempt(),
        ).use { provider ->
            assertFalse(provider.sseClient.retryOnConnectionFailure)
            assertFalse(provider.sseClient.interceptors.any { it is RetryInterceptor })
        }
    }

    @Test
    fun `SSE client retries marked wake 503 during stream bootstrap but never retries bare 503`() {
        MockWebServer().use { server ->
            server.enqueue(
                MockResponse()
                    .setResponseCode(503)
                    .setHeader("OpenSandbox-Wake", "expired")
                    .setHeader("Retry-After", "1"),
            )
            server.enqueue(
                MockResponse()
                    .setResponseCode(200)
                    .setHeader("Content-Type", "text/event-stream")
                    .setBody("data: {\"type\":\"execution_complete\"}\n\n"),
            )
            server.enqueue(MockResponse().setResponseCode(503))

            val config =
                ConnectionConfig.builder()
                    .domain("${server.hostName}:${server.port}")
                    .retryPolicy(
                        RetryPolicy(
                            maxRetries = 3,
                            retryableStatusCodesIdempotent = setOf(503),
                            retryableStatusCodesNonIdempotent = setOf(503),
                        ),
                    )
                    .build()

            HttpClientProvider(config).use { provider ->
                val postReq =
                    Request.Builder()
                        .url(server.url("/command"))
                        .post("{\"command\":\"echo hi\"}".toRequestBody())
                        .build()
                provider.sseClient.newCall(postReq).execute().use { resp ->
                    assertEquals(200, resp.code)
                }
                assertEquals(2, server.requestCount)

                provider.sseClient.newCall(postReq).execute().use { resp ->
                    assertEquals(503, resp.code)
                }
                assertEquals(3, server.requestCount)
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

    @ParameterizedTest
    @ValueSource(strings = ["GET", "HEAD", "PROPFIND"])
    fun `methods OkHttp preserves still follow redirects`(method: String) {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setResponseCode(303).setHeader("Location", "/final"))
            server.enqueue(MockResponse().setResponseCode(200))

            HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                val request = Request.Builder().url(server.url("/initial")).method(method, null).build()
                provider.httpClient.newCall(request).execute().use { assertEquals(200, it.code) }
            }
            assertEquals(2, server.requestCount)
            repeat(2) { assertEquals(method, server.takeRequest().method) }
        }
    }

    @ParameterizedTest
    @ValueSource(ints = [300, 301, 302, 303])
    fun `writes never follow a redirect as GET`(status: Int) {
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                HttpClientProvider(ConnectionConfig.builder().build()).use { provider ->
                    for (method in listOf("POST", "PUT", "PATCH", "DELETE")) {
                        source.enqueue(MockResponse().setResponseCode(status).setHeader("Location", target.url("/final")))
                        target.enqueue(MockResponse().setResponseCode(200))
                        val body = if (method == "DELETE") null else "payload".toRequestBody()
                        val request = Request.Builder().url(source.url("/write")).method(method, body).build()

                        provider.httpClient.newCall(request).execute().use { response ->
                            assertEquals(status, response.code, method)
                        }
                        assertEquals(0, target.requestCount, method)
                    }
                }
            }
        }
    }

    @ParameterizedTest
    @ValueSource(ints = [307, 308])
    fun `a cross-origin redirect preserves the write but a later downgrade is refused`(status: Int) {
        MockWebServer().use { target ->
            MockWebServer().use { source ->
                source.enqueue(MockResponse().setResponseCode(status).setHeader("Location", target.url("/hop")))
                target.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/final"))
                target.enqueue(MockResponse().setResponseCode(200))

                HttpClientProvider(ConnectionConfig.builder().apiKey("tenant-key").build()).use { provider ->
                    val request = Request.Builder().url(source.url("/write")).post("payload".toRequestBody()).build()
                    provider.authenticatedClient.newCall(request).execute().use { response ->
                        assertEquals(302, response.code)
                    }
                }

                assertEquals("tenant-key", source.takeRequest().getHeader("OPEN-SANDBOX-API-KEY"))
                assertEquals(1, target.requestCount)
                val hop = target.takeRequest()
                assertEquals("POST", hop.method)
                assertEquals("payload", hop.body.readUtf8())
                assertNull(hop.getHeader("OPEN-SANDBOX-API-KEY"))
            }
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
    fun `every provider client keeps the execd access token off later foreign hops`() {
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
                        target.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/final"))
                        target.enqueue(MockResponse().setBody("ok"))
                        source.enqueue(
                            MockResponse()
                                .setResponseCode(302)
                                .setHeader("Location", target.url("/hop")),
                        )

                        // Isolated-session and transfer adapters set endpoint headers on the
                        // request itself rather than through an interceptor.
                        val request =
                            Request.Builder()
                                .url(source.url("/ping"))
                                .header(EXECD_ACCESS_TOKEN_HEADER, "endpoint-secret")
                                .build()
                        client.newCall(request).execute().use { response ->
                            assertEquals(200, response.code, label)
                        }

                        assertEquals("endpoint-secret", source.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER), label)
                        assertNull(target.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER), "$label /hop")
                        assertNull(target.takeRequest().getHeader(EXECD_ACCESS_TOKEN_HEADER), "$label /final")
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
