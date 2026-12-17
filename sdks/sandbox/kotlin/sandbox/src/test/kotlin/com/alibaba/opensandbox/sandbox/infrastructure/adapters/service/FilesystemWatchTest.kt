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
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.FilesystemChangeType
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.FilesystemEvent
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WatchOptions
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.FilesystemWatch
import com.alibaba.opensandbox.sandbox.transport.RetryPolicy
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.SocketPolicy
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertNotNull
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.Timeout
import org.junit.jupiter.api.assertThrows
import java.io.IOException
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

@Timeout(10, unit = TimeUnit.SECONDS)
class FilesystemWatchTest {
    private lateinit var server: MockWebServer
    private lateinit var adapter: FilesystemAdapter
    private val received = CopyOnWriteArrayList<FilesystemEvent>()

    @BeforeEach
    fun setUp() {
        server = MockWebServer()
        server.start()
        val address = "${server.hostName}:${server.port}"
        val config = ConnectionConfig.builder().domain(address).protocol("http").build()
        adapter = FilesystemAdapter(HttpClientProvider(config), SandboxEndpoint(address))
    }

    @AfterEach
    fun tearDown() {
        server.shutdown()
    }

    @Test
    fun `delivers events until the watched directory is removed`() {
        enqueueStream(
            """{"type":"init","path":"/w","recursive":true,"timestamp":1}""",
            """{"type":"ping","text":"pong","timestamp":2}""",
            """{"type":"create","path":"/w/a.txt","is_dir":false,"timestamp":3}""",
            """{"type":"rename","path":"/w/a.txt","new_path":"/w/b.txt","timestamp":4}""",
            """{"type":"future","timestamp":5}""",
            """{"type":"remove","path":"/w","is_dir":true,"timestamp":6}""",
        )

        val options =
            WatchOptions.builder()
                .recursive(true)
                .events(FilesystemChangeType.CREATE, FilesystemChangeType.RENAME)
                .build()
        adapter.watch("/w", options) { received += it }.await()

        assertEquals(
            listOf(
                FilesystemEvent(type = "init", path = "/w", recursive = true, timestamp = 1),
                FilesystemEvent(type = "create", path = "/w/a.txt", timestamp = 3),
                FilesystemEvent(type = "rename", path = "/w/a.txt", newPath = "/w/b.txt", timestamp = 4),
                FilesystemEvent(type = "future", timestamp = 5),
                FilesystemEvent(type = "remove", path = "/w", isDir = true, timestamp = 6),
            ),
            received,
        )
        val url = server.takeRequest().requestUrl!!
        assertEquals("/files/watch", url.encodedPath)
        assertEquals("/w", url.queryParameter("path"))
        assertEquals("true", url.queryParameter("recursive"))
        assertEquals("create,rename", url.queryParameter("events"))
    }

    @Test
    fun `sends only the path by default`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"rename","path":"/w","timestamp":2}""",
        )

        adapter.watch("/w") { received += it }.await()

        val url = server.takeRequest().requestUrl!!
        assertEquals(setOf("path"), url.queryParameterNames)
    }

    @Test
    fun `remembers that the watched directory went away`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"rename","path":"/w","timestamp":2}""",
            """{"type":"overflow","timestamp":3}""",
        )

        adapter.watch("/w") { received += it }.await()

        assertEquals(listOf("init", "rename", "overflow"), received.map { it.type })
    }

    @Test
    fun `reports an error event as a failed watch after delivering it`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"error","error":"watch: limit reached","timestamp":2}""",
        )

        val watch = adapter.watch("/w") { received += it }
        val error = assertThrows<SandboxException> { watch.await() }

        assertEquals(SandboxError.FILESYSTEM_WATCH_FAILED, error.error.code)
        assertEquals("Filesystem watch ended: watch: limit reached", error.error.message)
        assertEquals(error.message, error.error.message)
        assertEquals(listOf("init", "error"), received.map { it.type })
    }

    @Test
    fun `names a missing reason in a failed watch`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"error","error":"","timestamp":2}""",
        )

        val error = assertThrows<SandboxException> { adapter.watch("/w") {}.await() }

        assertEquals("Filesystem watch ended: no reason given", error.error.message)
    }

    @Test
    fun `reports a stream that ends while the directory remains as interrupted`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w/a.txt","timestamp":2}""",
        )

        val watch = adapter.watch("/w") { received += it }
        val error = assertThrows<SandboxException> { watch.await() }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
        assertEquals(error.message, error.error.message)
        assertEquals(listOf("init", "remove"), received.map { it.type })
    }

    @Test
    fun `does not take a removal without a path for the watched directory`() {
        enqueueStream(
            """{"type":"init","timestamp":1}""",
            """{"type":"remove","timestamp":2}""",
        )

        val error = assertThrows<SandboxException> { adapter.watch("/w") {}.await() }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
    }

    @Test
    fun `ends normally when the connection drops after the watched directory went`() {
        server.enqueue(
            streamResponse(
                """{"type":"init","path":"/w","timestamp":1}""",
                """{"type":"remove","path":"/w","timestamp":2}""",
                // The connection drops halfway through this one.
                """{"type":"remove","path":"/w/${"a".repeat(4096)}","timestamp":3}""",
            ).setSocketPolicy(SocketPolicy.DISCONNECT_DURING_RESPONSE_BODY),
        )

        adapter.watch("/w") { received += it }.await()

        assertEquals(listOf("init", "remove"), received.map { it.type })
    }

    @Test
    fun `ends normally when a truncated event follows the watched directory going`() {
        server.enqueue(
            MockResponse()
                .setHeader("Content-Type", "text/event-stream")
                .setBody(
                    "data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\n" +
                        "data: {\"type\":\"remove\",\"path\":\"/w\",\"timestamp\":2}\n\n" +
                        "data: {\"type\":\"cre\n\n",
                ),
        )

        adapter.watch("/w") { received += it }.await()

        assertEquals(listOf("init", "remove"), received.map { it.type })
    }

    @Test
    fun `reports a truncated event as interrupted`() {
        server.enqueue(
            MockResponse()
                .setHeader("Content-Type", "text/event-stream")
                .setBody("data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\ndata: {\"type\":\"cre"),
        )

        val watch = adapter.watch("/w") { received += it }
        val error = assertThrows<SandboxException> { watch.await() }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
        assertNotNull(error.cause)
        assertEquals(listOf("init"), received.map { it.type })
    }

    @Test
    fun `reports a broken connection as interrupted`() {
        server.enqueue(
            streamResponse(
                """{"type":"init","path":"/w","timestamp":1}""",
                """{"type":"create","path":"/w/${"a".repeat(4096)}","timestamp":2}""",
            ).setSocketPolicy(SocketPolicy.DISCONNECT_DURING_RESPONSE_BODY),
        )

        val error = assertThrows<SandboxException> { adapter.watch("/w") { received += it }.await() }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
        assertNotNull(error.cause)
    }

    @Test
    fun `fails to start when the stream ends before the first event`() {
        enqueueStream()

        val error = assertThrows<SandboxException> { adapter.watch("/w") { received += it } }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
        assertTrue(received.isEmpty())
    }

    @Test
    fun `fails to start as interrupted when the connection drops before the first event`() {
        server.enqueue(
            streamResponse(
                """{"type":"init","path":"/w/${"a".repeat(4096)}","timestamp":1}""",
            ).setSocketPolicy(SocketPolicy.DISCONNECT_DURING_RESPONSE_BODY),
        )

        val error = assertThrows<SandboxException> { adapter.watch("/w") { received += it } }

        assertEquals(SandboxError.FILESYSTEM_WATCH_INTERRUPTED, error.error.code)
        assertTrue(error.cause is IOException, "cause: ${error.cause}")
        assertTrue(received.isEmpty())
    }

    @Test
    fun `fails to start with the server error when the watch is refused`() {
        server.enqueue(
            MockResponse()
                .setResponseCode(404)
                .setHeader("Content-Type", "application/json")
                .setBody("""{"code":"FILE_NOT_FOUND","message":"no such directory"}"""),
        )

        val error = assertThrows<SandboxApiException> { adapter.watch("/missing") { received += it } }

        assertEquals(404, error.statusCode)
        assertEquals(SandboxError.FILE_NOT_FOUND, error.error.code)
    }

    @Test
    fun `rethrows what the handler throws and stops the watch`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"create","path":"/w/a.txt","timestamp":2}""",
            """{"type":"remove","path":"/w","timestamp":3}""",
        )
        val failure = IllegalStateException("handler failed")

        val watch =
            adapter.watch("/w") {
                received += it
                if (it.type == "create") throw failure
            }

        assertSame(failure, assertThrows<IllegalStateException> { watch.await() })
        assertEquals(listOf("init", "create"), received.map { it.type })
    }

    @Test
    fun `close stops a watch that is still running`() {
        val padding = ": ${"x".repeat(1024)}\n".repeat(64)
        server.enqueue(
            MockResponse()
                .setHeader("Content-Type", "text/event-stream")
                .setBody("data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\n$padding")
                .throttleBody(1024, 1, TimeUnit.SECONDS),
        )

        val delivered = CountDownLatch(1)

        val watch =
            adapter.watch("/w") {
                received += it
                delivered.countDown()
            }
        assertTrue(delivered.await(5, TimeUnit.SECONDS))
        watch.close()

        watch.await()
        assertEquals(listOf("init"), received.map { it.type })
    }

    @Test
    fun `close from the handler ignores a broken frame already received`() {
        server.enqueue(
            MockResponse()
                .setHeader("Content-Type", "text/event-stream")
                .setBody("data: {\"type\":\"init\",\"path\":\"/w\",\"timestamp\":1}\n\ndata: {\"type\":\"cre\n\n"),
        )
        lateinit var watch: FilesystemWatch
        val started = CountDownLatch(1)

        watch =
            adapter.watch("/w") {
                started.await()
                watch.close()
            }
        started.countDown()

        watch.await()
    }

    @Test
    fun `await declares that it can be interrupted`() {
        val method = FilesystemWatch::class.java.getMethod("await")

        assertTrue(InterruptedException::class.java in method.exceptionTypes)
    }

    @Test
    fun `retries the open while the gateway wakes the sandbox`() {
        server.enqueue(
            MockResponse()
                .setResponseCode(503)
                .setHeader("OpenSandbox-Wake", "expired")
                // Not 0: OkHttp itself retries a 503 once when Retry-After is 0.
                .setHeader("Retry-After", "1"),
        )
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w","timestamp":2}""",
        )

        adapter.watch("/w") { received += it }.await()

        assertEquals(listOf("init", "remove"), received.map { it.type })
        assertEquals(2, server.requestCount)
    }

    @Test
    fun `a request deadline does not cut the stream short`() {
        val address = "${server.hostName}:${server.port}"
        val config =
            ConnectionConfig.builder()
                .domain(address)
                .protocol("http")
                .retryPolicy(RetryPolicy(overallDeadline = Duration.ofMillis(300)))
                .build()
        val deadlineAdapter = FilesystemAdapter(HttpClientProvider(config), SandboxEndpoint(address))
        server.enqueue(
            streamResponse(
                """{"type":"init","path":"/w","timestamp":1}""",
                """{"type":"remove","path":"/w","timestamp":2}""",
            ).throttleBody(48, 400, TimeUnit.MILLISECONDS),
        )

        deadlineAdapter.watch("/w") { received += it }.await()

        assertEquals(listOf("init", "remove"), received.map { it.type })
    }

    @Test
    fun `identity clients watch through the identity route`() {
        enqueueStream(
            """{"type":"init","path":"/w","timestamp":1}""",
            """{"type":"remove","path":"/w","timestamp":2}""",
        )

        adapter.withIdentity(1001, 2000).watch("/w") { received += it }.await()

        assertEquals("/v1/filesystem/1001/2000/files/watch", server.takeRequest().requestUrl!!.encodedPath)
    }

    private fun enqueueStream(vararg events: String) {
        server.enqueue(streamResponse(*events))
    }

    private fun streamResponse(vararg events: String): MockResponse =
        MockResponse()
            .setHeader("Content-Type", "text/event-stream")
            .setBody(events.joinToString("") { "data: $it\n\n" })
}
