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
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WriteEntry
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.Filesystem
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.jsonObject
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test

class FilesystemWriteReplaceSymlinkTest {
    private lateinit var mockWebServer: MockWebServer
    private lateinit var httpClientProvider: HttpClientProvider

    @BeforeEach
    fun setUp() {
        mockWebServer = MockWebServer()
        mockWebServer.start()
        httpClientProvider =
            HttpClientProvider(
                ConnectionConfig.builder()
                    .domain("${mockWebServer.hostName}:${mockWebServer.port}")
                    .protocol("http")
                    .build(),
            )
    }

    @AfterEach
    fun tearDown() {
        mockWebServer.shutdown()
        httpClientProvider.close()
    }

    @Test
    fun `ordinary and isolated writes send replaceSymlink as replace_symlink`() {
        val endpoint = SandboxEndpoint("${mockWebServer.hostName}:${mockWebServer.port}")
        val sessionId = "0f7d1c1e-2a2c-4f0a-9b3e-3b6f3d8a1c2d"
        val adapters =
            mapOf(
                "ordinary" to FilesystemAdapter(httpClientProvider, endpoint),
                "isolated" to IsolatedFilesystemAdapter(httpClientProvider, endpoint, sessionId),
            )

        for ((name, filesystem) in adapters) {
            val metadata = writeAndCaptureMetadata(filesystem)

            assertEquals(2, metadata.size, name)
            assertEquals(JsonPrimitive(true), metadata[0]["replace_symlink"], name)
            assertFalse("replace_symlink" in metadata[1], "$name: replace_symlink must be left out by default")
        }
    }

    private fun writeAndCaptureMetadata(filesystem: Filesystem): List<JsonObject> {
        mockWebServer.enqueue(MockResponse().setResponseCode(200).setBody("{}"))
        filesystem.write(
            listOf(
                WriteEntry.builder().path("/workspace/link").data("a").replaceSymlink(true).build(),
                WriteEntry.builder().path("/workspace/b.txt").data("b").build(),
            ),
        )
        val body = mockWebServer.takeRequest().body.readUtf8()
        return body
            .lines()
            .map { it.trim() }
            .filter { it.startsWith("{\"path\"") }
            .map { Json.parseToJsonElement(it).jsonObject }
    }
}
