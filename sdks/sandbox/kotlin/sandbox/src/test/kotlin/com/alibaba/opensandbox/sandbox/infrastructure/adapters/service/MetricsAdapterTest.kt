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
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import kotlinx.serialization.json.Json
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Test

class MetricsAdapterTest {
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
                            "workload_cpu_throttled_usec":${expected[3]},
                            "cpu_some_pressure_avg10":0,
                            "io_full_pressure_avg10":7.25
                            """.trimIndent()
                        }
                    server.enqueue(
                        MockResponse().setHeader("Content-Type", "application/json").setBody("$payload$suffix}"),
                    )
                    val metrics = adapter.getMetrics("sb-1")

                    assertEquals("/metrics", server.takeRequest().path)
                    assertEquals(12.5f, metrics.cpuUsedPercentage)
                    assertEquals(if (suffix.isEmpty()) null else 0.0, metrics.cpuSomePressureAvg10)
                    assertNull(metrics.memFullPressureAvg10)
                    assertEquals(if (suffix.isEmpty()) null else 7.25, metrics.ioFullPressureAvg10)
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
        assertNull(metrics.cpuSomePressureAvg10)
        assertNull(metrics.memFullPressureAvg10)
        assertNull(metrics.ioFullPressureAvg10)
    }

    @Test
    fun `SandboxMetrics callable reference keeps its original arity`() {
        val factory = ::SandboxMetrics
        val metrics = factory(2f, 12.5f, 1024f, 300f, 100L, 4L, 2096L, 8L, 16000L)

        assertEquals(100L, metrics.timestamp)
        assertEquals(4L, metrics.cpuNrThrottled)
        assertEquals(16000L, metrics.workloadCpuThrottledUsec)
        assertNull(metrics.cpuSomePressureAvg10)
        assertNull(metrics.memFullPressureAvg10)
        assertNull(metrics.ioFullPressureAvg10)
    }

    @Test
    fun `SandboxMetrics retains the JVM constructor with throttling counters`() {
        val constructor =
            SandboxMetrics::class.java.getConstructor(
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Float.TYPE,
                java.lang.Long.TYPE,
                Long::class.javaObjectType,
                Long::class.javaObjectType,
                Long::class.javaObjectType,
                Long::class.javaObjectType,
            )
        val metrics = constructor.newInstance(2f, 12.5f, 1024f, 300f, 100L, 4L, null, 8L, 16000L)

        assertEquals(4L, metrics.cpuNrThrottled)
        assertNull(metrics.cpuThrottledUsec)
        assertEquals(8L, metrics.workloadCpuNrThrottled)
        assertEquals(16000L, metrics.workloadCpuThrottledUsec)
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
                "workload_cpu_throttled_usec": 80,
                "cpu_some_pressure_avg10": 0.0,
                "mem_full_pressure_avg10": 3.125,
                "io_full_pressure_avg10": 7.25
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
