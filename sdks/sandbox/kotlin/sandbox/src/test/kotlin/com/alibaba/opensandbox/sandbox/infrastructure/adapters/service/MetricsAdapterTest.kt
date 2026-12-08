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
import com.alibaba.opensandbox.sandbox.api.models.execd.Metrics
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import java.io.BufferedReader
import java.io.InputStreamReader
import java.net.InetAddress
import java.net.ServerSocket
import java.nio.charset.StandardCharsets
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import kotlinx.serialization.json.Json
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okio.Buffer
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTimeoutPreemptively
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.assertThrows

class MetricsAdapterTest {
    private lateinit var mockWebServer: MockWebServer
    private lateinit var httpClientProvider: HttpClientProvider
    private lateinit var metricsAdapter: MetricsAdapter

    @BeforeEach
    fun setUp() {
        mockWebServer = MockWebServer()
        mockWebServer.start()

        val host = mockWebServer.hostName
        val port = mockWebServer.port
        val endpoint =
            SandboxEndpoint(
                "$host:$port",
                mapOf("X-EXECD-ACCESS-TOKEN" to "tok-kotlin"),
            )
        val config =
            ConnectionConfig.builder()
                .domain("$host:$port")
                .protocol("http")
                .build()

        httpClientProvider = HttpClientProvider(config)
        metricsAdapter = MetricsAdapter(httpClientProvider, endpoint)
    }

    @AfterEach
    fun tearDown() {
        mockWebServer.shutdown()
        httpClientProvider.close()
    }

    @Test
    fun `watchMetrics parses SSE, NDJSON, UTF-8 splits, transient errors, and unknown fields`() {
        val bodyText =
            "\uFEFF: keepalive\r\n" +
                "event: metric\n" +
                "id: 1\n" +
                "retry: 1000\n" +
                "data: {\"cpu_count\":2.0,\"cpu_used_pct\":12.5,\"mem_total_mib\":1024.0," +
                "\"mem_used_mib\":256.0,\"timestamp\":1000,\"note\":\"状态正常🚀\",\"future_field\":{\"nested\":true}}\n\n" +
                "{\"error\":\"transient sampler failure\"}\n" +
                "{\"cpu_count\":4.0,\"cpu_used_pct\":50.0,\"mem_total_mib\":2048.0," +
                "\"mem_used_mib\":512.0,\"timestamp\":2000,\"extra\":42}\n" +
                "data: {\n" +
                "data: \"cpu_count\": 8.0, \"cpu_used_pct\": 75.0,\n" +
                "data: \"mem_total_mib\": 4096.0, \"mem_used_mib\": 1024.0, \"timestamp\": 3000\n" +
                "data: }\n\n"

        val bytes = bodyText.toByteArray(StandardCharsets.UTF_8)
        val buffer = Buffer().write(bytes)

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setHeader("Content-Type", "text/event-stream")
                .setChunkedBody(buffer, 17),
        )

        val snapshots = mutableListOf<SandboxMetrics>()
        metricsAdapter.watchMetrics("sbx-1").use { stream ->
            for (m in stream) {
                snapshots.add(m)
            }
        }

        val recorded = mockWebServer.takeRequest(5, TimeUnit.SECONDS)!!
        assertEquals("/metrics/watch", recorded.path)
        assertEquals("GET", recorded.method)
        assertEquals("text/event-stream", recorded.getHeader("Accept"))
        assertEquals("tok-kotlin", recorded.getHeader("X-EXECD-ACCESS-TOKEN"))

        assertEquals(3, snapshots.size)
        assertEquals(2.0f, snapshots[0].cpuCount)
        assertEquals(12.5f, snapshots[0].cpuUsedPercentage)
        assertEquals(1024.0f, snapshots[0].memoryTotalInMiB)
        assertEquals(256.0f, snapshots[0].memoryUsedInMiB)
        assertEquals(1000L, snapshots[0].timestamp)

        assertEquals(4.0f, snapshots[1].cpuCount)
        assertEquals(2000L, snapshots[1].timestamp)

        assertEquals(8.0f, snapshots[2].cpuCount)
        assertEquals(3000L, snapshots[2].timestamp)
    }

    @Test
    fun `watchMetrics closes underlying HTTP connection immediately on early break and cross-thread close`() {
        assertTimeoutPreemptively(Duration.ofSeconds(10)) {
            ServerSocket(0, 8, InetAddress.getByName("127.0.0.1")).use { serverSocket ->
                val port = serverSocket.localPort
                val firstDisconnect = CountDownLatch(1)
                val secondFirstSampleRead = CountDownLatch(1)
                val secondDisconnect = CountDownLatch(1)

                val serverThread =
                    thread(start = true, isDaemon = true) {
                        repeat(2) { idx ->
                            serverSocket.accept().use { sock ->
                                val reqReader = BufferedReader(InputStreamReader(sock.getInputStream(), StandardCharsets.UTF_8))
                                while (true) {
                                    val line = reqReader.readLine()
                                    if (line.isNullOrEmpty()) break
                                }
                                val out = sock.getOutputStream()
                                out.write(
                                    (
                                        "HTTP/1.1 200 OK\r\n" +
                                            "Content-Type: text/event-stream\r\n" +
                                            "Transfer-Encoding: chunked\r\n\r\n"
                                    ).toByteArray(StandardCharsets.US_ASCII),
                                )
                                val frame =
                                    "{\"cpu_count\":2,\"cpu_used_pct\":10,\"mem_total_mib\":512," +
                                        "\"mem_used_mib\":64,\"timestamp\":${idx + 1}}\n"
                                val chunkBytes = frame.toByteArray(StandardCharsets.UTF_8)
                                out.write("${chunkBytes.size.toString(16)}\r\n".toByteArray(StandardCharsets.US_ASCII))
                                out.write(chunkBytes)
                                out.write("\r\n".toByteArray(StandardCharsets.US_ASCII))
                                out.flush()

                                // Wait until client closes the socket
                                try {
                                    while (sock.getInputStream().read() != -1) {
                                        // drain until EOF
                                    }
                                } catch (_: Exception) {
                                    // client reset
                                } finally {
                                    if (idx == 0) {
                                        firstDisconnect.countDown()
                                    } else {
                                        secondDisconnect.countDown()
                                    }
                                }
                            }
                        }
                    }

                val cfg =
                    ConnectionConfig.builder()
                        .domain("127.0.0.1:$port")
                        .protocol("http")
                        .build()
                HttpClientProvider(cfg).use { provider ->
                    val adapter = MetricsAdapter(provider, SandboxEndpoint("127.0.0.1:$port"))

                    // 1) Callback handler stops after first sample -> closes connection immediately
                    val seen = mutableListOf<Long>()
                    adapter.watchMetrics("sbx-early") { m ->
                        seen.add(m.timestamp)
                        false
                    }
                    assertEquals(listOf(1L), seen)
                    assertTrue(firstDisconnect.await(3, TimeUnit.SECONDS))

                    // 2) Cross-thread stream.close() while blocked waiting for next tick
                    val stream = adapter.watchMetrics("sbx-cancel")
                    val canceller =
                        thread(start = true, isDaemon = true) {
                            secondFirstSampleRead.await(3, TimeUnit.SECONDS)
                            Thread.sleep(50)
                            stream.close()
                        }

                    val seenSecond = mutableListOf<Long>()
                    stream.use { s ->
                        for (m in s) {
                            seenSecond.add(m.timestamp)
                            secondFirstSampleRead.countDown()
                        }
                    }
                    canceller.join(3000)
                    assertEquals(listOf(2L), seenSecond)
                    assertTrue(secondDisconnect.await(3, TimeUnit.SECONDS))
                }

                serverThread.join(3000)
            }
        }
    }

    @Test
    fun `watchMetrics throws SandboxApiException on HTTP 401 and 500`() {
        for (statusCode in listOf(401, 500)) {
            mockWebServer.enqueue(
                MockResponse()
                    .setResponseCode(statusCode)
                    .setHeader("Content-Type", "application/json")
                    .setBody("{\"code\":\"RUNTIME_ERROR\",\"message\":\"metrics unavailable\"}"),
            )

            val ex =
                assertThrows<SandboxApiException> {
                    metricsAdapter.watchMetrics("sbx-err").close()
                }
            assertEquals(statusCode, ex.statusCode)
            assertTrue(ex.message!!.contains("metrics unavailable"))
        }
    }

    @Test
    fun `watchMetrics forwards OPEN-SANDBOX-API-KEY in server proxy mode and omits it in direct mode`() {
        val hostPort = "${mockWebServer.hostName}:${mockWebServer.port}"
        val endpoint = SandboxEndpoint(hostPort, mapOf("X-EXECD-ACCESS-TOKEN" to "tok-proxy"))

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setHeader("Content-Type", "text/event-stream")
                .setBody("{\"cpu_count\":2,\"cpu_used_pct\":5,\"mem_total_mib\":512,\"mem_used_mib\":64,\"timestamp\":1}\n"),
        )
        @Suppress("DEPRECATION")
        val proxyConfig =
            ConnectionConfig.builder()
                .domain(hostPort)
                .protocol("http")
                .apiKey("proxy-api-key")
                .useServerProxy(true)
                .build()

        HttpClientProvider(proxyConfig).use { proxyProvider ->
            val proxyAdapter = MetricsAdapter(proxyProvider, endpoint)
            proxyAdapter.watchMetrics("sbx-proxy").use { stream ->
                assertEquals(1, stream.toList().size)
            }
        }
        val proxyRequest = mockWebServer.takeRequest(5, TimeUnit.SECONDS)!!
        assertEquals(listOf("proxy-api-key"), proxyRequest.headers.values("OPEN-SANDBOX-API-KEY"))
        assertEquals("tok-proxy", proxyRequest.getHeader("X-EXECD-ACCESS-TOKEN"))

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setHeader("Content-Type", "text/event-stream")
                .setBody("{\"cpu_count\":2,\"cpu_used_pct\":5,\"mem_total_mib\":512,\"mem_used_mib\":64,\"timestamp\":2}\n"),
        )
        @Suppress("DEPRECATION")
        val directConfig =
            ConnectionConfig.builder()
                .domain(hostPort)
                .protocol("http")
                .apiKey("direct-secret-key")
                .useServerProxy(false)
                .build()

        HttpClientProvider(directConfig).use { directProvider ->
            val directAdapter = MetricsAdapter(directProvider, endpoint)
            directAdapter.watchMetrics("sbx-direct").use { stream ->
                assertEquals(1, stream.toList().size)
            }
        }
        val directRequest = mockWebServer.takeRequest(5, TimeUnit.SECONDS)!!
        assertNull(directRequest.getHeader("OPEN-SANDBOX-API-KEY"))
    }

    @Test
    fun `watchMetrics buffers multiline SSE data lines and ignores interleaved unknown SSE fields`() {
        val bodyText =
            "data: {\n" +
                "custom: proxy-metadata\n" +
                "x-trace: {\"hop\": 1}\n" +
                ": mid-event comment\n" +
                "unknown_flag\n" +
                "data:   \"cpu_used_pct\": 12.5, \"mem_total_mib\": 1024.0, \"mem_used_mib\": 256.0,\n" +
                "data:   \"timestamp\": 4000, \"cpu_count\":\n" +
                "event: metric\n" +
                "data:   0.5\n" +
                "data: }\n\n"

        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setHeader("Content-Type", "text/event-stream")
                .setBody(bodyText),
        )

        val snapshots = metricsAdapter.watchMetrics("sbx-multiline").use { it.toList() }

        assertEquals(1, snapshots.size)
        assertEquals(0.5f, snapshots[0].cpuCount)
        assertEquals(12.5f, snapshots[0].cpuUsedPercentage)
        assertEquals(1024.0f, snapshots[0].memoryTotalInMiB)
        assertEquals(256.0f, snapshots[0].memoryUsedInMiB)
        assertEquals(4000L, snapshots[0].timestamp)
    }

    @Test
    fun `getMetrics and watchMetrics strip proxy API key and execd token on cross-origin redirect`() {
        val body = "{\"cpu_count\":2.0,\"cpu_used_pct\":15.0,\"mem_total_mib\":512.0,\"mem_used_mib\":64.0,\"timestamp\":777}\n"
        MockWebServer().use { target ->
            target.enqueue(MockResponse().setResponseCode(200).setHeader("Content-Type", "application/json").setBody(body))
            target.enqueue(MockResponse().setResponseCode(200).setHeader("Content-Type", "text/event-stream").setBody(body))

            mockWebServer.enqueue(MockResponse().setResponseCode(302).setHeader("Location", target.url("/metrics")))
            mockWebServer.enqueue(MockResponse().setResponseCode(302).setHeader("Location", target.url("/metrics/watch")))

            val hostPort = "${mockWebServer.hostName}:${mockWebServer.port}"
            val endpoint = SandboxEndpoint(hostPort, mapOf("X-EXECD-ACCESS-TOKEN" to "tok-proxy"))

            @Suppress("DEPRECATION")
            val proxyConfig =
                ConnectionConfig.builder()
                    .domain(hostPort)
                    .protocol("http")
                    .apiKey("proxy-api-key")
                    .useServerProxy(true)
                    .build()

            HttpClientProvider(proxyConfig).use { provider ->
                val adapter = MetricsAdapter(provider, endpoint)
                val point = adapter.getMetrics("sbx-redir")
                assertEquals(777L, point.timestamp)

                val streamed = adapter.watchMetrics("sbx-redir").use { it.toList() }
                assertEquals(1, streamed.size)
                assertEquals(777L, streamed[0].timestamp)
            }

            repeat(2) {
                val originReq = mockWebServer.takeRequest(5, TimeUnit.SECONDS)!!
                assertEquals("proxy-api-key", originReq.getHeader("OPEN-SANDBOX-API-KEY"))
                assertEquals("tok-proxy", originReq.getHeader("X-EXECD-ACCESS-TOKEN"))

                val redirectedReq = target.takeRequest(5, TimeUnit.SECONDS)!!
                assertNull(redirectedReq.getHeader("OPEN-SANDBOX-API-KEY"))
                assertNull(redirectedReq.getHeader("X-EXECD-ACCESS-TOKEN"))
            }
        }
    }

    @Test
    fun `getMetrics preserves absent and measured throttling counters`() {
        MockWebServer().use { server ->
            server.start()
            val address = "${server.hostName}:${server.port}"
            val config = ConnectionConfig.builder().domain(address).protocol("http").build()
            val provider = HttpClientProvider(config)
            try {
                val adapter = MetricsAdapter(provider, SandboxEndpoint(address))
                val payload = """{"cpu_count":2,"cpu_used_pct":12.5,"mem_total_mib":1024,"mem_used_mib":300,"timestamp":100"""
                for (expected in listOf(listOf(null, null, null, null), listOf(0L, 0L, 0L, 0L), listOf(4L, 2096L, 8L, 16000L))) {
                    val suffix =
                        if (expected[0] == null) {
                            ""
                        } else {
                            """
                            ,
                            "cpu_nr_throttled":${expected[0]},
                            "cpu_throttled_usec":${expected[1]},
                            "workload_cpu_nr_throttled":${expected[2]},
                            "workload_cpu_throttled_usec":${expected[3]}
                            """.trimIndent()
                        }
                    server.enqueue(
                        MockResponse().setHeader("Content-Type", "application/json").setBody("$payload$suffix}"),
                    )

                    val metrics = adapter.getMetrics("sb-1")

                    assertEquals("/metrics", server.takeRequest().path)
                    assertEquals(12.5f, metrics.cpuUsedPercentage)
                    assertEquals(
                        expected,
                        listOf(
                            metrics.cpuNrThrottled,
                            metrics.cpuThrottledUsec,
                            metrics.workloadCpuNrThrottled,
                            metrics.workloadCpuThrottledUsec,
                        ),
                    )
                }
            } finally {
                provider.close()
            }
        }
    }

    @Test
    fun `legacy JVM constructor defaults throttling counters to absent`() {
        val constructor =
            SandboxMetrics::class.java.getConstructor(
                Float::class.javaPrimitiveType,
                Float::class.javaPrimitiveType,
                Float::class.javaPrimitiveType,
                Float::class.javaPrimitiveType,
                Long::class.javaPrimitiveType,
            )
        val metrics = constructor.newInstance(2f, 12.5f, 1024f, 300f, 100L)
        assertNull(metrics.cpuNrThrottled)
        assertNull(metrics.cpuThrottledUsec)
        assertNull(metrics.workloadCpuNrThrottled)
        assertNull(metrics.workloadCpuThrottledUsec)
    }

    @Test
    fun `generated Metrics preserves legacy JVM constructor and copy signatures`() {
        val type = Metrics::class.java
        val parameters =
            arrayOf(
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Long.TYPE,
            )
        val args = arrayOf(2f, 12.5f, 1024f, 300f, 100L)
        val legacy = type.getConstructor(*parameters).newInstance(*args)
        assertNull(legacy.cpuNrThrottled)

        val payload =
            """
            {
                "cpu_count": 2.0,
                "cpu_used_pct": 12.5,
                "mem_total_mib": 1024.0,
                "mem_used_mib": 300.0,
                "timestamp": 100,
                "cpu_nr_throttled": 0,
                "workload_cpu_throttled_usec": 80
            }
            """.trimIndent()
        val measured = Json.decodeFromString(Metrics.serializer(), payload)
        assertEquals(Json.parseToJsonElement(payload), Json.encodeToJsonElement(Metrics.serializer(), measured))
        val copied = type.getMethod("copy", *parameters).invoke(measured, *args)
        assertEquals(measured, copied)

        val copyDefault =
            type.getMethod("copy\$default", type, *parameters, java.lang.Integer.TYPE, Any::class.java)
        assertEquals(measured.copy(timestamp = 200L), copyDefault.invoke(null, measured, 0f, 0f, 0f, 0f, 200L, 15, null))
    }

    @Test
    fun `generated Metrics callable references keep their original arity`() {
        val factory = ::Metrics
        val duplicate = Metrics::copy
        val metrics = factory(2f, 12.5f, 1024f, 300f, 100L)
        assertEquals(200L, duplicate(metrics, 2f, 12.5f, 1024f, 300f, 200L).timestamp)
    }
}
