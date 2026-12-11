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
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.time.Duration

class SandboxPoolRefCreateTest {
    @Test
    fun `pool-only create omits workload fields and tolerates legacy 202 response`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setResponseCode(202)
                    .setBody("""{"id":"allocated-id","status":{"state":"Running"},"createdAt":"2026-01-01T00:00:00Z"}"""),
            )
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            server.enqueue(MockResponse().setResponseCode(204))

            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
            val sandbox =
                Sandbox.builder()
                    .extension("poolRef", "python-pool")
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .build()
            try {
                assertEquals("allocated-id", sandbox.id)
                sandbox.kill()
            } finally {
                sandbox.close()
            }

            val createRequest = server.takeRequest()
            assertEquals("POST", createRequest.method)
            assertEquals("/v1/sandboxes", createRequest.path)
            val body = Json.parseToJsonElement(createRequest.body.readUtf8()).jsonObject
            assertEquals("python-pool", body["extensions"]!!.jsonObject["poolRef"]!!.jsonPrimitive.content)
            assertFalse("image" in body)
            assertFalse("snapshotId" in body)
            assertFalse("entrypoint" in body)
            assertFalse("resourceLimits" in body)

            assertTrue(server.takeRequest().path!!.contains("/endpoints/44772"))
            assertTrue(server.takeRequest().path!!.contains("/endpoints/18080"))
            val deleteRequest = server.takeRequest()
            assertEquals("DELETE", deleteRequest.method)
            assertEquals("/v1/sandboxes/allocated-id", deleteRequest.path)
        }
    }

    @Test
    fun `poolRef with explicit entrypoint and resource configure avoids image defaults`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setResponseCode(202)
                    .setBody(
                        """
                        {"id":"allocated-id","status":{"state":"Running"},
                        "createdAt":"2026-01-01T00:00:00Z","entrypoint":["sleep","30"]}
                        """.trimIndent().replace("\n", ""),
                    ),
            )
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))

            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
            Sandbox.builder()
                .extension("poolRef", "*")
                .entrypoint("sleep", "30")
                .resource { put("cpu", "2") }
                .connectionConfig(config)
                .skipHealthCheck()
                .build()
                .close()

            val body = Json.parseToJsonElement(server.takeRequest().body.readUtf8()).jsonObject
            assertEquals("*", body["extensions"]!!.jsonObject["poolRef"]!!.jsonPrimitive.content)
            assertEquals(listOf("sleep", "30"), body["entrypoint"]!!.jsonArray.map { it.jsonPrimitive.content })
            val limits = body["resourceLimits"]!!.jsonObject
            assertEquals("2", limits["cpu"]!!.jsonPrimitive.content)
            assertFalse("memory" in limits)
        }
    }

    @Test
    fun `image with poolRef keeps default entrypoint and resource limits`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setResponseCode(202)
                    .setBody(
                        """
                        {"id":"allocated-id","status":{"state":"Running"},
                        "createdAt":"2026-01-01T00:00:00Z","entrypoint":["tail","-f","/dev/null"]}
                        """.trimIndent().replace("\n", ""),
                    ),
            )
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))

            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
            Sandbox.builder()
                .image("python:3.11")
                .extension("poolRef", "python-pool")
                .connectionConfig(config)
                .skipHealthCheck()
                .build()
                .close()

            val body = Json.parseToJsonElement(server.takeRequest().body.readUtf8()).jsonObject
            assertEquals("python:3.11", body["image"]!!.jsonObject["uri"]!!.jsonPrimitive.content)
            assertEquals("python-pool", body["extensions"]!!.jsonObject["poolRef"]!!.jsonPrimitive.content)
            assertEquals(listOf("tail", "-f", "/dev/null"), body["entrypoint"]!!.jsonArray.map { it.jsonPrimitive.content })
            assertEquals("1", body["resourceLimits"]!!.jsonObject["cpu"]!!.jsonPrimitive.content)
            assertEquals("2Gi", body["resourceLimits"]!!.jsonObject["memory"]!!.jsonPrimitive.content)
        }
    }

    @Test
    fun `snapshot create serializes default inherit and partial override resource limits`() {
        val cases =
            listOf<Pair<(ConnectionConfig) -> Sandbox.Builder, Map<String, String>?>>(
                { config: ConnectionConfig -> Sandbox.builder().snapshotId("snap-123").connectionConfig(config) } to
                    mapOf("cpu" to "1", "memory" to "2Gi"),
                { config: ConnectionConfig -> Sandbox.builder().rootfsSnapshot("snap-123").connectionConfig(config) } to null,
                { config: ConnectionConfig ->
                    Sandbox.builder().rootfsSnapshot("snap-123").entrypoint("sleep", "10").connectionConfig(config)
                } to null,
                { config: ConnectionConfig ->
                    Sandbox.builder().rootfsSnapshot("snap-123", mapOf("memory" to "4Gi")).connectionConfig(config)
                } to mapOf("memory" to "4Gi"),
            )

        for ((makeBuilder, expectedLimits) in cases) {
            MockWebServer().use { server ->
                server.start()
                server.enqueue(
                    MockResponse()
                        .setResponseCode(202)
                        .setBody(
                            """
                            {"id":"allocated-id","status":{"state":"Running"},
                            "createdAt":"2026-01-01T00:00:00Z","entrypoint":[]}
                            """.trimIndent().replace("\n", ""),
                        ),
                )
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))

                val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
                makeBuilder(config).skipHealthCheck().build().close()

                val body = Json.parseToJsonElement(server.takeRequest().body.readUtf8()).jsonObject
                assertEquals("snap-123", body["snapshotId"]!!.jsonPrimitive.content)
                if (expectedLimits == null) {
                    assertFalse("resourceLimits" in body)
                } else {
                    val actual = body["resourceLimits"]!!.jsonObject.mapValues { it.value.jsonPrimitive.content }
                    assertEquals(expectedLimits, actual)
                }
            }
        }
    }

    @Test
    fun `invalid startup sources fail before HTTP`() {
        MockWebServer().use { server ->
            server.start()
            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()

            val invalidBuilders =
                listOf(
                    Sandbox.builder().connectionConfig(config),
                    Sandbox.builder().extension("poolRef", " ").connectionConfig(config),
                    Sandbox.builder().snapshotId("snap").extension("poolRef", "python-pool").connectionConfig(config),
                    Sandbox.builder().rootfsSnapshot("snap").extension("poolRef", "python-pool").connectionConfig(config),
                )

            for (builder in invalidBuilders) {
                assertThrows(InvalidArgumentException::class.java) {
                    builder.skipHealthCheck().build()
                }
            }
            assertEquals(0, server.requestCount)
        }
    }

    @Test
    fun `malformed 202 responses fail for missing required fields`() {
        fun assertMalformed(
            body: String,
            action: (ConnectionConfig) -> Sandbox,
        ) {
            MockWebServer().use { server ->
                server.start()
                server.enqueue(MockResponse().setResponseCode(202).setBody(body))
                val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
                assertThrows(SandboxInternalException::class.java) {
                    action(config)
                }
                assertEquals(1, server.requestCount)
            }
        }

        assertMalformed("""{"id":"sbx","status":{"state":"Running"},"createdAt":"2026-01-01T00:00:00Z"}""") { config ->
            Sandbox.builder().image("python:3.11").connectionConfig(config).skipHealthCheck().build()
        }
        assertMalformed("""{"id":"sbx","status":{"state":"Running"},"createdAt":"2026-01-01T00:00:00Z"}""") { config ->
            Sandbox.fromTemplate()
                .templateId("tpl")
                .timeout(Duration.ofMinutes(1))
                .extension("poolRef", "pool")
                .connectionConfig(config)
                .skipHealthCheck()
                .create()
        }
        assertMalformed("""{"status":{"state":"Running"},"createdAt":"2026-01-01T00:00:00Z","entrypoint":[]}""") { config ->
            Sandbox.builder().extension("poolRef", "pool").connectionConfig(config).skipHealthCheck().build()
        }
    }

    @Test
    fun `image builder evaluates resource block at call time and across reuse`() {
        MockWebServer().use { server ->
            server.start()
            repeat(2) { idx ->
                server.enqueue(
                    MockResponse()
                        .setResponseCode(202)
                        .setBody(
                            """
                            {"id":"allocated-$idx","status":{"state":"Running"},
                            "createdAt":"2026-01-01T00:00:00Z","entrypoint":["tail","-f","/dev/null"]}
                            """.trimIndent().replace("\n", ""),
                        ),
                )
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            }

            var cpu = "2"
            var invocations = 0
            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
            val builder =
                Sandbox.builder()
                    .image("python:3.11")
                    .resource {
                        invocations++
                        put("cpu", cpu)
                    }
                    .connectionConfig(config)
                    .skipHealthCheck()

            cpu = "8"
            assertEquals(1, invocations)

            builder.build().close()
            builder.build().close()
            assertEquals(1, invocations)

            repeat(2) {
                val body = Json.parseToJsonElement(server.takeRequest().body.readUtf8()).jsonObject
                val limits = body["resourceLimits"]!!.jsonObject
                assertEquals("2", limits["cpu"]!!.jsonPrimitive.content)
                assertEquals("2Gi", limits["memory"]!!.jsonPrimitive.content)
                assertTrue(server.takeRequest().path!!.contains("/endpoints/"))
                assertTrue(server.takeRequest().path!!.contains("/endpoints/"))
            }
        }
    }

    @Test
    fun `pool-only builder evaluates resource block at call time and preserves default-equal override`() {
        MockWebServer().use { server ->
            server.start()
            repeat(2) { idx ->
                server.enqueue(
                    MockResponse()
                        .setResponseCode(202)
                        .setBody("""{"id":"pool-$idx","status":{"state":"Running"},"createdAt":"2026-01-01T00:00:00Z"}"""),
                )
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
                server.enqueue(MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""))
            }

            var cpu = "1"
            var invocations = 0
            val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
            val builder =
                Sandbox.builder()
                    .resource {
                        invocations++
                        put("cpu", cpu)
                    }
                    .extension("poolRef", "*")
                    .connectionConfig(config)
                    .skipHealthCheck()

            cpu = "8"
            assertEquals(1, invocations)

            builder.build().close()
            builder.build().close()
            assertEquals(1, invocations)

            repeat(2) {
                val body = Json.parseToJsonElement(server.takeRequest().body.readUtf8()).jsonObject
                val limits = body["resourceLimits"]!!.jsonObject
                assertEquals("1", limits["cpu"]!!.jsonPrimitive.content)
                assertFalse("memory" in limits)
                assertTrue(server.takeRequest().path!!.contains("/endpoints/"))
                assertTrue(server.takeRequest().path!!.contains("/endpoints/"))
            }
        }
    }
}
