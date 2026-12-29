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
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.EgressRouting
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OnIdleAction
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxOrigin
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.ValueSource
import java.time.Duration

class SandboxTemplateLaunchTest {
    @Test
    fun `create only sends a default entrypoint for an image`() {
        fun assertRequest(
            builder: Sandbox.Builder,
            expected: List<String>?,
        ) {
            MockWebServer().use { server ->
                server.start()
                server.enqueue(
                    MockResponse().setResponseCode(202)
                        .setBody("""{"id":"sbx","status":{"state":"Running"},"createdAt":"2026-09-17T10:00:00Z","entrypoint":[]}"""),
                )
                server.enqueue(
                    MockResponse().setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                        .setBody("""{"endpoint":"localhost:${server.port}"}"""),
                )
                val config = ConnectionConfig.builder().domain(server.url("/").toString()).disableMetrics().build()
                builder.connectionConfig(config).skipHealthCheck().build().use {
                    val request = server.takeRequest()
                    assertEquals("/v1/sandboxes", request.path)
                    val body = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
                    assertEquals(expected, body["entrypoint"]?.jsonArray?.map { arg -> arg.jsonPrimitive.content })
                }
            }
        }

        assertRequest(Sandbox.builder().image("python:3.12"), listOf("tail", "-f", "/dev/null"))
        assertRequest(Sandbox.builder().snapshotId("snap"), null)
        assertRequest(Sandbox.builder().snapshotId("snap").entrypoint(emptyList()), emptyList())
        val command = listOf("python", "app.py")
        assertRequest(Sandbox.builder().entrypoint(command).snapshotId("snap"), command)
    }

    @ParameterizedTest
    @ValueSource(strings = ["omitted", "empty", "non-empty"])
    fun `create from template forwards env and routes egress through the lifecycle control plane`(envMode: String) {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setBody("""{"id":"fsb-001","status":{"state":"Pending"},"createdAt":"2026-09-17T10:00:00Z","entrypoint":[]}""")
                    .setResponseCode(201),
            )
            server.enqueue(
                MockResponse()
                    .setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"status":"ok","mode":"deny_all","policy":{"defaultAction":"deny","egress":[]}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()
            val sandbox =
                Sandbox
                    .fromTemplate()
                    .templateId("tpl_1")
                    .timeout(Duration.ofMinutes(5))
                    .idlePolicy(IdlePolicy.builder().idleTimeoutSeconds(300).onIdle(OnIdleAction.PAUSE).build())
                    .apply {
                        when (envMode) {
                            "empty" -> env(emptyMap())
                            "non-empty" -> {
                                env("GREETING", "first")
                                env(mapOf("GREETING" to "你好\nworld", "EMPTY" to ""))
                                env { put("SESSION", "new") }
                            }
                        }
                    }
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .create()

            assertEquals(SandboxOrigin.TEMPLATE, sandbox.origin)

            val createRequest = server.takeRequest()
            assertEquals("POST", createRequest.method)
            assertEquals("/v1/sandboxes", createRequest.path)
            val payload = Json.parseToJsonElement(createRequest.body.readUtf8()).jsonObject
            assertEquals("tpl_1", payload["templateId"]!!.jsonPrimitive.content)
            assertEquals("300", payload["lifecycle"]!!.jsonObject["idlePolicy"]!!.jsonObject["idleTimeoutSeconds"]!!.jsonPrimitive.content)
            if (envMode == "non-empty") {
                assertEquals(
                    mapOf("GREETING" to "你好\nworld", "EMPTY" to "", "SESSION" to "new"),
                    payload["env"]!!.jsonObject.mapValues { it.value.jsonPrimitive.content },
                )
            } else {
                assertNull(payload["env"]?.jsonPrimitive?.contentOrNull)
            }

            val endpointRequest = server.takeRequest()
            assertTrue(endpointRequest.path!!.contains("/endpoints/44772"))

            val policy = sandbox.getEgressPolicy()
            assertEquals(NetworkPolicy.DefaultAction.DENY, policy.defaultAction)
            val policyRequest = server.takeRequest()
            assertEquals("/v1/sandboxes/fsb-001/networkpolicy", policyRequest.path)

            // Template-backed sandboxes never resolve the egress sidecar endpoint.
            assertEquals(3, server.requestCount)

            sandbox.close()
        }
    }

    @Test
    fun `template env rejects a blank key and exposes Java callable overloads`() {
        assertThrows(InvalidArgumentException::class.java) {
            Sandbox.fromTemplate().env(" ", "value")
        }
        assertEquals(
            Sandbox.TemplateLauncher::class.java,
            Sandbox.TemplateLauncher::class.java.getMethod("env", String::class.java, String::class.java).returnType,
        )
        assertEquals(
            Sandbox.TemplateLauncher::class.java,
            Sandbox.TemplateLauncher::class.java.getMethod("env", Map::class.java).returnType,
        )
        assertEquals(
            Sandbox.TemplateLauncher::class.java,
            Sandbox.TemplateLauncher::class.java.getMethod("secureAccess", Boolean::class.javaPrimitiveType).returnType,
        )
    }

    @Test
    fun `fromTemplate forwards secureAccess`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setBody("""{"id":"fsb-sec","status":{"state":"Pending"},"createdAt":"2026-09-17T10:00:00Z","entrypoint":[]}""")
                    .setResponseCode(201),
            )
            server.enqueue(
                MockResponse()
                    .setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()
            val sandbox =
                Sandbox
                    .fromTemplate()
                    .templateId("tpl_1")
                    .timeout(Duration.ofMinutes(5))
                    .secureAccess()
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .create()

            val createRequest = server.takeRequest()
            val payload = Json.parseToJsonElement(createRequest.body.readUtf8()).jsonObject
            assertEquals("tpl_1", payload["templateId"]!!.jsonPrimitive.content)
            assertEquals("true", payload["secureAccess"]!!.jsonPrimitive.content)
            sandbox.close()
        }
    }

    @Test
    fun `connect auto-detects template origin and skips the egress sidecar endpoint`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"status":"ok","mode":"deny_all","policy":{"defaultAction":"deny","egress":[]}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()
            val sandbox =
                Sandbox
                    .connector()
                    .sandboxId("fsb-001")
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .connect()

            assertEquals(SandboxOrigin.TEMPLATE, sandbox.origin)
            assertTrue(server.takeRequest().path!!.contains("/endpoints/44772"))
            assertEquals(1, server.requestCount)

            sandbox.patchEgressRules(
                listOf(NetworkRule.builder().action(NetworkRule.Action.ALLOW).target("pypi.org").build()),
            )
            val patchRequest = server.takeRequest()
            assertEquals("PATCH", patchRequest.method)
            assertEquals("/v1/sandboxes/fsb-001/networkpolicy", patchRequest.path)

            sandbox.close()
        }
    }

    @Test
    fun `endpoint origin survives endpoint cache fetch and hit`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse()
                    .setHeader(SandboxOrigin.HEADER_NAME, SandboxOrigin.TEMPLATE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()
            val sandbox =
                Sandbox
                    .connector()
                    .sandboxId("fsb-001")
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .connect()

            // Fresh fetch of a not-yet-cached port carries the server-reported origin.
            assertEquals(SandboxOrigin.TEMPLATE, sandbox.getEndpoint(8080).origin)
            // Cache hits keep it: the execd endpoint was resolved (and cached) during
            // connect, and the second lookup reuses the 8080 entry.
            assertEquals(SandboxOrigin.TEMPLATE, sandbox.getEndpoint(44772).origin)
            assertEquals(SandboxOrigin.TEMPLATE, sandbox.getEndpoint(8080).origin)
            assertEquals(2, server.requestCount)

            sandbox.close()
        }
    }

    @Test
    fun `image-based create keeps resolving the egress sidecar endpoint`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setBody("""{"id":"sb-001","status":{"state":"Pending"},"createdAt":"2026-09-17T10:00:00Z","entrypoint":[]}""")
                    .setResponseCode(201),
            )
            server.enqueue(
                MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()
            val sandbox =
                Sandbox
                    .builder()
                    .image("ubuntu:22.04")
                    .timeout(Duration.ofMinutes(5))
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .build()

            assertEquals(SandboxOrigin.UNKNOWN, sandbox.origin)
            assertTrue(server.takeRequest().path!!.contains("/v1/sandboxes"))
            assertTrue(server.takeRequest().path!!.contains("/endpoints/44772"))
            assertTrue(server.takeRequest().path!!.contains("/endpoints/18080"))
            assertEquals(3, server.requestCount)

            sandbox.close()
        }
    }

    @Test
    fun `control-plane egress routing header routes egress without setting template origin or probing port 18080`() {
        MockWebServer().use { server ->
            server.start()
            server.enqueue(
                MockResponse()
                    .setBody("""{"id":"sb-cp-001","status":{"state":"Pending"},"createdAt":"2026-09-17T10:00:00Z","entrypoint":[]}""")
                    .setResponseCode(201),
            )
            server.enqueue(
                MockResponse()
                    .setHeader(EgressRouting.HEADER_NAME, EgressRouting.CONTROL_PLANE)
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"status":"ok","mode":"deny_all","policy":{"defaultAction":"deny","egress":[]}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"status":"ok","mode":"allow","policy":{"defaultAction":"deny","egress":[]}}"""),
            )
            server.enqueue(
                MockResponse()
                    .setHeader("open-sandbox-egress-routing", "control-plane")
                    .setBody("""{"endpoint":"localhost:${server.port}","headers":{}}"""),
            )
            server.enqueue(
                MockResponse().setBody("""{"status":"ok","mode":"deny_all","policy":{"defaultAction":"deny","egress":[]}}"""),
            )

            val config =
                ConnectionConfig
                    .builder()
                    .domain(server.url("/").toString())
                    .disableMetrics()
                    .build()

            val created =
                Sandbox
                    .builder()
                    .image("ubuntu:22.04")
                    .timeout(Duration.ofMinutes(5))
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .build()
            assertEquals(SandboxOrigin.UNKNOWN, created.origin)
            assertEquals(EgressRouting.CONTROL_PLANE, created.getEndpoint(44772).egressRouting)
            assertEquals(NetworkPolicy.DefaultAction.DENY, created.getEgressPolicy().defaultAction)
            created.patchEgressRules(
                listOf(NetworkRule.builder().action(NetworkRule.Action.ALLOW).target("pypi.org").build()),
            )

            assertEquals("/v1/sandboxes", server.takeRequest().path)
            assertTrue(server.takeRequest().path!!.contains("/endpoints/44772"))
            assertEquals("/v1/sandboxes/sb-cp-001/networkpolicy", server.takeRequest().path)
            assertEquals("/v1/sandboxes/sb-cp-001/networkpolicy", server.takeRequest().path)
            assertEquals(4, server.requestCount)
            created.close()

            val connected =
                Sandbox
                    .connector()
                    .sandboxId("sb-cp-001")
                    .connectionConfig(config)
                    .skipHealthCheck()
                    .connect()
            assertEquals(SandboxOrigin.UNKNOWN, connected.origin)
            assertEquals(EgressRouting.CONTROL_PLANE, connected.getEndpoint(44772).egressRouting)
            assertEquals(NetworkPolicy.DefaultAction.DENY, connected.getEgressPolicy().defaultAction)
            assertTrue(server.takeRequest().path!!.contains("/endpoints/44772"))
            assertEquals("/v1/sandboxes/sb-cp-001/networkpolicy", server.takeRequest().path)
            assertEquals(6, server.requestCount)
            connected.close()
        }
    }
}
