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

package com.alibaba.opensandbox.sandbox.infrastructure.adapters.service

import com.alibaba.opensandbox.sandbox.HttpClientProvider
import com.alibaba.opensandbox.sandbox.api.SandboxesApi
import com.alibaba.opensandbox.sandbox.api.infrastructure.ClientException
import com.alibaba.opensandbox.sandbox.api.models.ResumeSandboxRequest
import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.ActivityProbe
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.LifecycleHook
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OSSFS
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OnIdleAction
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PeriodicLifecycleHook
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PlatformSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxImageSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxLifecycle
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxState
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotMode
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNotNull
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import java.time.Duration

class SandboxesAdapterTest {
    private lateinit var mockWebServer: MockWebServer
    private lateinit var sandboxesAdapter: SandboxesAdapter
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

        httpClientProvider = HttpClientProvider(config)
        sandboxesAdapter = SandboxesAdapter(httpClientProvider)
    }

    @AfterEach
    fun tearDown() {
        mockWebServer.shutdown()
        httpClientProvider.close()
    }

    @Test
    fun `killSandbox rejects a redirect even if the target would return success`() {
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(302)
                .setHeader("Location", "/elsewhere")
                .setHeader("X-Request-ID", "redirect-1"),
        )
        mockWebServer.enqueue(MockResponse().setResponseCode(200))

        val error = assertThrows(SandboxApiException::class.java) { sandboxesAdapter.killSandbox("sandbox-1") }

        assertEquals(302, error.statusCode)
        assertEquals("redirect-1", error.requestId)
        assertFalse(error.isRetryable)
        assertTrue(error.message.orEmpty().contains("DELETE"))
        assertEquals(1, mockWebServer.requestCount)
        assertEquals("DELETE", mockWebServer.takeRequest().method)
    }

    @Test
    fun `standalone generated client also refuses a write downgrade`() {
        mockWebServer.enqueue(MockResponse().setResponseCode(301).setHeader("Location", "/elsewhere"))
        mockWebServer.enqueue(MockResponse().setResponseCode(200))
        val api = SandboxesApi(mockWebServer.url("/v1").toString())

        val error = assertThrows(ClientException::class.java) { api.sandboxesSandboxIdPausePost("sandbox-1") }

        assertEquals(301, error.statusCode)
        assertEquals(1, mockWebServer.requestCount)
        assertEquals("POST", mockWebServer.takeRequest().method)
    }

    @Test
    fun `generated client respects an explicit no-follow policy`() {
        repeat(2) { mockWebServer.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/elsewhere")) }
        val client = OkHttpClient.Builder().followRedirects(false).build()
        val api = SandboxesApi(mockWebServer.url("/v1").toString(), client)

        val response = api.sandboxesSandboxIdDeleteWithHttpInfo("sandbox-1")

        assertEquals(302, response.statusCode)
        assertEquals(listOf("/elsewhere"), response.headers["location"])
        assertThrows(UnsupportedOperationException::class.java) { api.sandboxesSandboxIdDelete("sandbox-1") }
        assertEquals(2, mockWebServer.requestCount)
    }

    @Test
    fun `generated client preserves custom call factory overrides`() {
        mockWebServer.enqueue(MockResponse().setResponseCode(204))
        val client =
            object : OkHttpClient() {
                override fun newCall(request: Request) = super.newCall(request.newBuilder().header("X-Custom", "caller").build())
            }
        val api = SandboxesApi(mockWebServer.url("/v1").toString(), client)

        api.sandboxesSandboxIdDelete("sandbox-1")

        assertEquals("caller", mockWebServer.takeRequest().getHeader("X-Custom"))
    }

    @Test
    fun `resume keeps the default body empty and maps an explicit lifetime to seconds`() {
        repeat(2) { mockWebServer.enqueue(MockResponse().setResponseCode(202)) }
        sandboxesAdapter.resumeSandbox("sandbox-1")
        sandboxesAdapter.resumeSandbox("sandbox-1", Duration.ofHours(1))
        assertEquals("", mockWebServer.takeRequest().body.readUtf8())
        assertEquals("""{"timeout":3600}""", mockWebServer.takeRequest().body.readUtf8())
        assertThrows(InvalidArgumentException::class.java) {
            sandboxesAdapter.resumeSandbox("sandbox-1", Duration.ofMillis(1500))
        }
    }

    @Test
    fun `generated resume client sends an optional timeout body`() {
        repeat(3) { mockWebServer.enqueue(MockResponse().setResponseCode(202)) }
        val api = SandboxesApi(mockWebServer.url("/v1").toString())

        api.sandboxesSandboxIdResumePost("sandbox-1")
        api.sandboxesSandboxIdResumePost("sandbox-1", ResumeSandboxRequest(timeout = 3600L))
        api.sandboxesSandboxIdResumePost("sandbox-1", ResumeSandboxRequest())

        for (expectedBody in listOf("", """{"timeout":3600}""", """{"timeout":null}""")) {
            val request = mockWebServer.takeRequest()
            assertEquals("POST", request.method)
            assertEquals("/v1/sandboxes/sandbox-1/resume", request.path)
            assertEquals(expectedBody, request.body.readUtf8())
        }
    }

    @Test
    fun `createSandbox should send correct request and parse response`() {
        val responseBody =
            """
            {
                "id": "550e8400-e29b-41d4-a716-446655440000",
                "status": { "state": "Running" },
                "platform": { "os": "linux", "arch": "amd64" },
                "expiresAt": "2023-01-01T11:00:00Z",
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val spec = SandboxImageSpec.builder().image("ubuntu:latest").build()
        val extensions = mapOf("storage.id" to "abc123", "debug" to "true")
        val networkPolicy =
            NetworkPolicy.builder()
                .defaultAction(NetworkPolicy.DefaultAction.DENY)
                .addEgress(
                    NetworkRule.builder()
                        .action(NetworkRule.Action.ALLOW)
                        .target("pypi.org")
                        .build(),
                )
                .build()
        val result =
            sandboxesAdapter.createSandbox(
                spec = spec,
                entrypoint = listOf("bash"),
                env = mapOf("KEY" to "VALUE"),
                metadata = mapOf("meta" to "data"),
                timeout = Duration.ofSeconds(600),
                resource = mapOf("cpu" to "1"),
                platform =
                    PlatformSpec.builder()
                        .os("linux")
                        .arch("arm64")
                        .build(),
                networkPolicy = networkPolicy,
                extensions = extensions,
                volumes = null,
                secureAccess = true,
                snapshotId = null,
                credentialProxy = CredentialProxyConfig.enabled(),
                lifecycle =
                    SandboxLifecycle.builder()
                        .preStart(
                            LifecycleHook.builder()
                                .command("/opt/hooks/restore.sh")
                                .timeoutSeconds(30)
                                .build(),
                        )
                        .periodic(
                            PeriodicLifecycleHook.builder()
                                .name("checkpoint")
                                .schedule("*/5 * * * *")
                                .command("/opt/hooks/checkpoint.sh")
                                .build(),
                        )
                        .build(),
            )

        val request = mockWebServer.takeRequest()
        assertEquals("POST", request.method)
        assertEquals("/v1/sandboxes", request.path)
        val requestBody = request.body.readUtf8()
        assertTrue(requestBody.isNotBlank(), "request body should not be blank")

        val payload = Json.parseToJsonElement(requestBody).jsonObject
        val gotExtensions = payload["extensions"]?.jsonObject
        assertNotNull(gotExtensions, "extensions should be present in createSandbox request")
        assertEquals("abc123", gotExtensions!!["storage.id"]!!.jsonPrimitive.content)
        assertEquals("true", gotExtensions["debug"]!!.jsonPrimitive.content)
        val gotNetworkPolicy = payload["networkPolicy"]?.jsonObject
        assertNotNull(gotNetworkPolicy, "networkPolicy should be present in createSandbox request")
        val gotDefaultAction = gotNetworkPolicy!!["defaultAction"]
        assertNotNull(gotDefaultAction, "defaultAction should be present in networkPolicy")
        assertEquals("deny", gotDefaultAction!!.jsonPrimitive.content)
        val gotLifecycle = payload["lifecycle"]!!.jsonObject
        assertEquals(
            "/opt/hooks/restore.sh",
            gotLifecycle["preStart"]!!.jsonObject["command"]!!.jsonArray[0].jsonPrimitive.content,
        )
        assertEquals(
            "checkpoint",
            gotLifecycle["periodic"]!!.jsonArray[0].jsonObject["name"]!!.jsonPrimitive.content,
        )
        val egressArray = gotNetworkPolicy["egress"]!!.jsonArray
        assertEquals(1, egressArray.size)
        val rule = egressArray[0].jsonObject
        assertEquals("allow", rule["action"]!!.jsonPrimitive.content)
        assertEquals("pypi.org", rule["target"]!!.jsonPrimitive.content)
        val gotPlatform = payload["platform"]?.jsonObject
        assertNotNull(gotPlatform, "platform should be present in createSandbox request")
        assertEquals("linux", gotPlatform!!["os"]!!.jsonPrimitive.content)
        assertEquals("arm64", gotPlatform["arch"]!!.jsonPrimitive.content)
        val gotCredentialProxy = payload["credentialProxy"]?.jsonObject
        assertNotNull(gotCredentialProxy, "credentialProxy should be present in createSandbox request")
        assertEquals("true", gotCredentialProxy!!["enabled"]!!.jsonPrimitive.content)
        assertEquals("true", payload["secureAccess"]!!.jsonPrimitive.content)

        assertEquals("550e8400-e29b-41d4-a716-446655440000", result.id)
        assertEquals("amd64", result.platform?.arch)
    }

    @Test
    fun `createSandbox should send an empty egress array when the policy carries no rules`() {
        // A policy with no rules is the natural shape when the platform enforces the
        // real rules itself and the caller only needs the sidecar injected. Serializing
        // the empty list as null made the server reject the request with 422.
        val responseBody =
            """
            {
                "id": "no-rule-policy-sandbox",
                "status": { "state": "Running" },
                "platform": { "os": "linux", "arch": "amd64" },
                "expiresAt": "2023-01-01T11:00:00Z",
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val networkPolicy =
            NetworkPolicy.builder()
                .defaultAction(NetworkPolicy.DefaultAction.ALLOW)
                .build()
        assertEquals(emptyList<NetworkRule>(), networkPolicy.egress)

        sandboxesAdapter.createSandbox(
            spec = SandboxImageSpec.builder().image("ubuntu:latest").build(),
            entrypoint = listOf("bash"),
            env = emptyMap(),
            metadata = emptyMap(),
            timeout = Duration.ofSeconds(600),
            resource = emptyMap(),
            platform = null,
            networkPolicy = networkPolicy,
            extensions = emptyMap(),
            volumes = null,
            secureAccess = false,
            credentialProxy = null,
        )

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        val gotNetworkPolicy = payload["networkPolicy"]!!.jsonObject
        assertEquals("allow", gotNetworkPolicy["defaultAction"]!!.jsonPrimitive.content)

        val gotEgress = gotNetworkPolicy["egress"]!!
        assertTrue(
            gotEgress !is JsonNull,
            "egress must not serialize to null: the server declares it a plain list and rejects null with 422",
        )
        assertEquals(0, gotEgress.jsonArray.size)
    }

    @Test
    fun `createSandbox should forward windows platform in request`() {
        val responseBody =
            """
            {
                "id": "windows-sandbox-id",
                "status": { "state": "Running" },
                "platform": { "os": "windows", "arch": "amd64" },
                "expiresAt": null,
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["cmd"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val spec = SandboxImageSpec.builder().image("dockurr/windows:latest").build()
        val result =
            sandboxesAdapter.createSandbox(
                spec = spec,
                entrypoint = listOf("cmd"),
                env = emptyMap(),
                metadata = emptyMap(),
                timeout = Duration.ofSeconds(600),
                resource = mapOf("cpu" to "2", "memory" to "4G"),
                platform =
                    PlatformSpec.builder()
                        .os("windows")
                        .arch("amd64")
                        .build(),
                networkPolicy = null,
                extensions = emptyMap(),
                volumes = null,
                secureAccess = false,
                credentialProxy = null,
            )

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        val gotPlatform = payload["platform"]?.jsonObject
        assertNotNull(gotPlatform, "platform should be present in createSandbox request")
        assertEquals("windows", gotPlatform!!["os"]!!.jsonPrimitive.content)
        assertEquals("amd64", gotPlatform["arch"]!!.jsonPrimitive.content)
        assertEquals("windows", result.platform?.os)
    }

    @Test
    fun `createSandbox should accept null expiresAt for manual cleanup response`() {
        val responseBody =
            """
            {
                "id": "manual-sbx",
                "status": { "state": "Running" },
                "expiresAt": null,
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val spec = SandboxImageSpec.builder().image("ubuntu:latest").build()
        val result =
            sandboxesAdapter.createSandbox(
                spec = spec,
                entrypoint = listOf("bash"),
                env = emptyMap(),
                metadata = emptyMap(),
                timeout = null,
                resource = mapOf("cpu" to "1"),
                platform = null,
                networkPolicy = null,
                extensions = emptyMap(),
                volumes = null,
                secureAccess = false,
                snapshotId = null,
                credentialProxy = null,
            )

        assertEquals("manual-sbx", result.id)

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("false", payload["secureAccess"]!!.jsonPrimitive.content)
    }

    @Test
    fun `createSandbox should support snapshot restore request`() {
        val responseBody =
            """
            {
                "id": "snapshot-sbx",
                "status": { "state": "Running" },
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        sandboxesAdapter.createSandbox(
            spec = null,
            entrypoint = null,
            env = emptyMap(),
            metadata = emptyMap(),
            timeout = null,
            resource = mapOf("cpu" to "1"),
            platform = null,
            networkPolicy = null,
            extensions = emptyMap(),
            volumes = null,
            secureAccess = false,
            snapshotId = "snap-123",
            credentialProxy = null,
        )

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("snap-123", payload["snapshotId"]!!.jsonPrimitive.content)
        assertEquals(JsonNull, payload["image"])
        assertFalse("entrypoint" in payload)
        assertEquals(JsonNull, payload["timeout"])
    }

    @Test
    fun `createSandbox should preserve explicit snapshot entrypoint`() {
        mockWebServer.enqueue(
            MockResponse()
                .setBody(
                    """
                    {
                      "id": "sbx-123",
                      "status": { "state": "Pending" },
                      "metadata": {},
                      "createdAt": "2025-01-01T00:00:00Z",
                      "entrypoint": ["python", "app.py"]
                    }
                    """.trimIndent(),
                ).setResponseCode(202),
        )

        sandboxesAdapter.createSandbox(
            spec = null,
            entrypoint = listOf("python", "app.py"),
            env = emptyMap(),
            metadata = emptyMap(),
            timeout = null,
            resource = mapOf("cpu" to "1"),
            platform = null,
            networkPolicy = null,
            extensions = emptyMap(),
            volumes = null,
            secureAccess = false,
            snapshotId = "snap-123",
            credentialProxy = null,
        )

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("snap-123", payload["snapshotId"]!!.jsonPrimitive.content)
        assertEquals(
            Json.parseToJsonElement("""["python","app.py"]"""),
            payload["entrypoint"],
        )
    }

    @Test
    fun `createSnapshot should send request to snapshots api and parse response`() {
        val sandboxId = "sandbox-123"
        val responseBody =
            """
            {
                "id": "snap-123",
                "sandboxId": "$sandboxId",
                "name": "baseline",
                "status": {
                    "state": "Ready",
                    "reason": "snapshot_ready",
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "createdAt": "2023-01-01T10:00:00Z"
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val result = sandboxesAdapter.createSnapshot(sandboxId, "baseline")

        assertEquals("snap-123", result.id)
        assertEquals(sandboxId, result.sandboxId)
        assertEquals("baseline", result.name)

        val request = mockWebServer.takeRequest()
        assertEquals("POST", request.method)
        assertEquals("/v1/sandboxes/$sandboxId/snapshots", request.path)
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("baseline", payload["name"]!!.jsonPrimitive.content)
    }

    @Test
    fun `createSnapshot should send the requested rootfsOnly mode and map it back`() {
        val sandboxId = "sandbox-123"
        val responseBody =
            """
            {
                "id": "snap-123",
                "sandboxId": "$sandboxId",
                "name": "workspace-state",
                "mode": "rootfsOnly",
                "status": {
                    "state": "Ready",
                    "reason": "snapshot_ready",
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "createdAt": "2023-01-01T10:00:00Z"
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val result = sandboxesAdapter.createSnapshot(sandboxId, "workspace-state", SnapshotMode.ROOTFS_ONLY)

        assertEquals(SnapshotMode.ROOTFS_ONLY, result.mode)

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("workspace-state", payload["name"]!!.jsonPrimitive.content)
        assertEquals("rootfsOnly", payload["mode"]!!.jsonPrimitive.content)
    }

    @Test
    fun `createSnapshot should keep an unset mode off the generated default and read legacy responses as full`() {
        val sandboxId = "sandbox-123"
        // The response body predates the mode field: it must read back as full.
        val responseBody =
            """
            {
                "id": "snap-123",
                "sandboxId": "$sandboxId",
                "name": "baseline",
                "status": {
                    "state": "Ready",
                    "reason": "snapshot_ready",
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "createdAt": "2023-01-01T10:00:00Z"
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val result = sandboxesAdapter.createSnapshot(sandboxId, "baseline")

        assertEquals(SnapshotMode.FULL, result.mode)

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("baseline", payload["name"]!!.jsonPrimitive.content)
        // The generated serializer (encodeDefaults = true, explicitNulls = true)
        // cannot omit the field entirely, so an unset mode serializes as an
        // explicit null. Every server tolerates that: Optional[Literal] on the
        // current server, pydantic's default extra=ignore on servers predating
        // the field. What must never reach the wire is the generated `full`
        // default, which would mislabel servers that forbid unknown fields.
        val mode = payload["mode"]
        assertTrue(
            mode is JsonNull,
            "unset mode must serialize as an explicit null, got: $payload",
        )
    }

    @Test
    fun `createSnapshot should reject an unknown mode before any request is sent`() {
        assertThrows(InvalidArgumentException::class.java) {
            sandboxesAdapter.createSnapshot("sandbox-123", "baseline", "diskOnly")
        }
        assertEquals(0, mockWebServer.requestCount)
    }

    @Test
    fun `getSnapshot should send request to snapshots api and parse response`() {
        val snapshotId = "snap-123"
        val responseBody =
            """
            {
                "id": "$snapshotId",
                "sandboxId": "sandbox-123",
                "name": "baseline",
                "status": {
                    "state": "Ready",
                    "reason": "snapshot_ready",
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "createdAt": "2023-01-01T10:00:00Z"
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(200))

        val result = sandboxesAdapter.getSnapshot(snapshotId)

        assertEquals(snapshotId, result.id)
        assertEquals("sandbox-123", result.sandboxId)

        val request = mockWebServer.takeRequest()
        assertEquals("GET", request.method)
        assertEquals("/v1/snapshots/$snapshotId", request.path)
    }

    @Test
    fun `listSnapshots should send request to snapshots api with filters`() {
        val responseBody =
            """
            {
                "items": [
                    {
                        "id": "snap-123",
                        "sandboxId": "sandbox-123",
                        "name": "baseline",
                        "status": {
                            "state": "Ready",
                            "reason": "snapshot_ready",
                            "message": null,
                            "lastTransitionAt": "2023-01-01T10:00:00Z"
                        },
                        "createdAt": "2023-01-01T10:00:00Z"
                    }
                ],
                "pagination": {
                    "page": 1,
                    "pageSize": 20,
                    "totalItems": 1,
                    "totalPages": 1,
                    "hasNextPage": false
                }
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(200))

        val filter =
            SnapshotFilter.builder()
                .sandboxId("sandbox-123")
                .name("toolchain:kotlin@rev-1")
                .states("ready", "pending")
                .page(1)
                .pageSize(20)
                .build()

        val result = sandboxesAdapter.listSnapshots(filter)

        assertEquals(1, result.snapshotInfos.size)
        assertEquals("snap-123", result.snapshotInfos.first().id)

        val request = mockWebServer.takeRequest()
        assertEquals("GET", request.method)
        val url = request.requestUrl
        assertNotNull(url)
        assertEquals("sandbox-123", url!!.queryParameter("sandboxId"))
        assertEquals("toolchain:kotlin@rev-1", url.queryParameter("name"))
        assertEquals(listOf("ready", "pending"), url.queryParameterValues("state"))
        assertEquals("1", url.queryParameter("page"))
        assertEquals("20", url.queryParameter("pageSize"))
    }

    @Test
    fun `deleteSnapshot should send request to snapshots api`() {
        val snapshotId = "snap-123"
        mockWebServer.enqueue(MockResponse().setResponseCode(204))

        sandboxesAdapter.deleteSnapshot(snapshotId)

        val request = mockWebServer.takeRequest()
        assertEquals("DELETE", request.method)
        assertEquals("/v1/snapshots/$snapshotId", request.path)
    }

    @Test
    fun `deleteSnapshot should convert conflict response into sandbox api exception`() {
        val snapshotId = "snap-123"
        mockWebServer.enqueue(
            MockResponse()
                .setResponseCode(409)
                .setBody("""{"code":"SNAPSHOT::IN_USE","message":"image is being used by running container"}"""),
        )

        val ex =
            assertThrows(SandboxApiException::class.java) {
                sandboxesAdapter.deleteSnapshot(snapshotId)
            }

        assertEquals(409, ex.statusCode)
        assertEquals("SNAPSHOT::IN_USE", ex.error.code)
        assertEquals("image is being used by running container", ex.error.message)

        val request = mockWebServer.takeRequest()
        assertEquals("DELETE", request.method)
        assertEquals("/v1/snapshots/$snapshotId", request.path)
    }

    @Test
    fun `createSandbox should serialize OSSFS volume`() {
        val responseBody =
            """
            {
                "id": "ossfs-sbx",
                "status": { "state": "Running" },
                "expiresAt": null,
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        val spec = SandboxImageSpec.builder().image("ubuntu:latest").build()
        val volumes =
            listOf(
                Volume.builder()
                    .name("oss-data")
                    .ossfs(
                        OSSFS.builder()
                            .bucket("bucket-a")
                            .endpoint("oss-cn-hangzhou.aliyuncs.com")
                            .accessKeyId("ak")
                            .accessKeySecret("sk")
                            .options("allow_other", "max_stat_cache_size=0")
                            .build(),
                    )
                    .mountPath("/mnt/oss")
                    .subPath("prefix")
                    .build(),
            )

        sandboxesAdapter.createSandbox(
            spec = spec,
            entrypoint = listOf("bash"),
            env = emptyMap(),
            metadata = emptyMap(),
            timeout = null,
            resource = mapOf("cpu" to "1"),
            platform = null,
            networkPolicy = null,
            extensions = emptyMap(),
            volumes = volumes,
            secureAccess = false,
            snapshotId = null,
            credentialProxy = null,
        )

        val request = mockWebServer.takeRequest()
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        val serializedVolume = payload["volumes"]!!.jsonArray[0].jsonObject
        val ossfs = serializedVolume["ossfs"]!!.jsonObject

        assertEquals("bucket-a", ossfs["bucket"]!!.jsonPrimitive.content)
        assertEquals("oss-cn-hangzhou.aliyuncs.com", ossfs["endpoint"]!!.jsonPrimitive.content)
        assertEquals("ak", ossfs["accessKeyId"]!!.jsonPrimitive.content)
        assertEquals("sk", ossfs["accessKeySecret"]!!.jsonPrimitive.content)
        assertEquals("2.0", ossfs["version"]!!.jsonPrimitive.content)
        assertEquals("prefix", serializedVolume["subPath"]!!.jsonPrimitive.content)
    }

    @Test
    fun `getSandboxInfo should parse response correctly`() {
        val sandboxId = "sandbox-id"
        val responseBody =
            """
            {
                "id": "$sandboxId",
                "status": {
                    "state": "Running",
                    "reason": null,
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "entrypoint": ["/bin/bash"],
                "expiresAt": "2023-01-01T11:00:00Z",
                "createdAt": "2023-01-01T10:00:00Z",
                "image": {
                    "uri": "ubuntu:latest"
                },
                "allocation": {
                    "mode": "pool",
                    "poolRef": "default/python",
                    "state": "allocated"
                },
                "metadata": {},
                "extensions": {
                    "opensandbox.extensions.custom-label": "中文数据"
                }
            }
            """.trimIndent()

        mockWebServer.enqueue(MockResponse().setBody(responseBody))

        val result = sandboxesAdapter.getSandboxInfo(sandboxId)

        assertEquals(sandboxId, result.id)
        assertEquals(SandboxState.RUNNING, result.status.state)
        assertEquals("ubuntu:latest", result.image!!.image)
        assertEquals("pool", result.allocation!!.mode)
        assertEquals("default/python", result.allocation!!.poolRef)
        assertEquals("allocated", result.allocation!!.state)
        assertEquals("中文数据", result.extensions!!["opensandbox.extensions.custom-label"])

        val request = mockWebServer.takeRequest()
        assertEquals("/v1/sandboxes/$sandboxId", request.path)
    }

    @Test
    fun `getSandboxInfo should parse null expiresAt for manual cleanup`() {
        val sandboxId = "manual-sandbox"
        val responseBody =
            """
            {
                "id": "$sandboxId",
                "status": {
                    "state": "Running",
                    "reason": null,
                    "message": null,
                    "lastTransitionAt": "2023-01-01T10:00:00Z"
                },
                "entrypoint": ["/bin/bash"],
                "expiresAt": null,
                "createdAt": "2023-01-01T10:00:00Z",
                "image": {
                    "uri": "ubuntu:latest"
                },
                "metadata": {}
            }
            """.trimIndent()

        mockWebServer.enqueue(MockResponse().setBody(responseBody))

        val result = sandboxesAdapter.getSandboxInfo(sandboxId)

        assertEquals(sandboxId, result.id)
        assertEquals(null, result.expiresAt)
        assertEquals(null, result.allocation)
    }

    @Test
    fun `patchSandboxMetadata should preserve null values for delete semantics`() {
        val sandboxId = "sandbox-id"
        val responseBody =
            """
            {
                "id": "$sandboxId",
                "status": { "state": "Running" },
                "entrypoint": ["/bin/bash"],
                "expiresAt": null,
                "createdAt": "2023-01-01T10:00:00Z",
                "metadata": {
                    "env": "production"
                }
            }
            """.trimIndent()

        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(200))

        val result =
            sandboxesAdapter.patchSandboxMetadata(
                sandboxId,
                mapOf("team" to null, "env" to "production"),
            )

        assertEquals(sandboxId, result.id)
        assertEquals("production", result.metadata?.get("env"))

        val request = mockWebServer.takeRequest()
        assertEquals("PATCH", request.method)
        assertEquals("/v1/sandboxes/$sandboxId/metadata", request.path)
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals(JsonNull, payload["team"])
        assertEquals("production", payload["env"]!!.jsonPrimitive.content)
    }

    @Test
    fun `listSandboxes sends and reads the Resuming state`() {
        val responseBody =
            """
            {
                "items": [{
                    "id": "restoring",
                    "status": { "state": "Resuming" },
                    "entrypoint": ["/bin/bash"],
                    "createdAt": "2023-01-01T10:00:00Z"
                }],
                "pagination": { "page": 1, "pageSize": 10, "totalItems": 1, "totalPages": 1, "hasNextPage": false }
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody))
        val filter = SandboxFilter.builder().states(SandboxState.PAUSED, SandboxState.RESUMING).build()

        val result = sandboxesAdapter.listSandboxes(filter)

        assertEquals(listOf("Paused", "Resuming"), mockWebServer.takeRequest().requestUrl!!.queryParameterValues("state"))
        assertEquals(SandboxState.RESUMING, result.sandboxInfos.single().status.state)
    }

    @Test
    fun `listSandboxes should construct query params correctly`() {
        val responseBody =
            """
            {
                "items": [
                    {
                        "id": "pooled-sandbox",
                        "status": { "state": "Running" },
                        "entrypoint": ["/bin/bash"],
                        "createdAt": "2023-01-01T10:00:00Z",
                        "allocation": {
                            "mode": "pool",
                            "poolRef": "default/python",
                            "state": "allocated"
                        }
                    }
                ],
                "pagination": {
                    "page": 0,
                    "pageSize": 10,
                    "totalItems": 1,
                    "totalPages": 1,
                    "hasNextPage": false
                }
            }
            """.trimIndent()

        mockWebServer.enqueue(MockResponse().setBody(responseBody))

        val filter =
            SandboxFilter.builder()
                .states("RUNNING", "PENDING")
                .metadata(mapOf("key" to "value"))
                .page(1)
                .pageSize(20)
                .build()

        val result = sandboxesAdapter.listSandboxes(filter)

        assertEquals("default/python", result.sandboxInfos.single().allocation!!.poolRef)

        val request = mockWebServer.takeRequest()
        val url = request.requestUrl
        assertNotNull(url)
        assertEquals("RUNNING", url!!.queryParameter("state"))
        assertEquals("PENDING", url.queryParameterValues("state")[1])
        assertEquals("key=value", url.queryParameter("metadata"))
        assertEquals("1", url.queryParameter("page"))
        assertEquals("20", url.queryParameter("pageSize"))
    }

    @Test
    fun `createSandbox forwards lifecycle idle policy on the wire`() {
        val responseBody =
            """
            {
                "id": "550e8400-e29b-41d4-a716-446655440000",
                "status": { "state": "Running" },
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        sandboxesAdapter.createSandbox(
            spec = SandboxImageSpec.builder().image("ubuntu:latest").build(),
            entrypoint = listOf("bash"),
            env = emptyMap(),
            metadata = emptyMap(),
            timeout = Duration.ofSeconds(600),
            resource = mapOf("cpu" to "1"),
            platform = null,
            networkPolicy = null,
            extensions = emptyMap(),
            volumes = null,
            secureAccess = false,
            snapshotId = null,
            credentialProxy = null,
            lifecycle =
                SandboxLifecycle.builder()
                    .idlePolicy(
                        IdlePolicy.builder()
                            .idleTimeoutSeconds(300)
                            .onIdle(OnIdleAction.PAUSE)
                            .wakeOnAccess(true)
                            .activeProbe(
                                ActivityProbe.builder().port(8080).path("/active").build(),
                            )
                            .build(),
                    )
                    .build(),
        )

        val requestBody = mockWebServer.takeRequest().body.readUtf8()
        val lifecycle = Json.parseToJsonElement(requestBody).jsonObject["lifecycle"]!!.jsonObject
        val idlePolicy = lifecycle["idlePolicy"]!!.jsonObject
        assertEquals(300, idlePolicy["idleTimeoutSeconds"]!!.jsonPrimitive.content.toInt())
        assertEquals("pause", idlePolicy["onIdle"]!!.jsonPrimitive.content)
        assertEquals("true", idlePolicy["wakeOnAccess"]!!.jsonPrimitive.content)
        val probe = idlePolicy["activeProbe"]!!.jsonObject
        assertEquals(8080, probe["port"]!!.jsonPrimitive.content.toInt())
        assertEquals("/active", probe["path"]!!.jsonPrimitive.content)
    }

    @Test
    fun `createSandboxFromTemplate forwards the idle policy as lifecycle idlePolicy`() {
        val responseBody =
            """
            {
                "id": "550e8400-e29b-41d4-a716-446655440000",
                "status": { "state": "Running" },
                "createdAt": "2023-01-01T10:00:00Z",
                "entrypoint": ["bash"]
            }
            """.trimIndent()
        mockWebServer.enqueue(MockResponse().setBody(responseBody).setResponseCode(201))

        sandboxesAdapter.createSandboxFromTemplate(
            templateId = "tpl_123",
            timeout = Duration.ofSeconds(600),
            metadata = emptyMap(),
            networkPolicy = null,
            extensions = emptyMap(),
            idlePolicy =
                IdlePolicy.builder()
                    .idleTimeoutSeconds(300)
                    .onIdle(OnIdleAction.PAUSE)
                    .build(),
        )

        val request = mockWebServer.takeRequest()
        assertEquals("/v1/sandboxes", request.path)
        val payload = Json.parseToJsonElement(request.body.readUtf8()).jsonObject
        assertEquals("tpl_123", payload["templateId"]!!.jsonPrimitive.content)
        assertEquals(
            "pause",
            payload["lifecycle"]!!
                .jsonObject["idlePolicy"]!!
                .jsonObject["onIdle"]!!
                .jsonPrimitive.content,
        )
    }
}
