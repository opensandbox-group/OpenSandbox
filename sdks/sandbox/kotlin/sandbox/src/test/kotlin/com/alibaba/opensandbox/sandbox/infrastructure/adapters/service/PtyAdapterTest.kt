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
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import com.alibaba.opensandbox.sandbox.domain.models.execd.EXECD_ACCESS_TOKEN_HEADER
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.CreatePtySessionRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PTY_FRAME_REPLAY
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PTY_FRAME_STDERR
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PTY_FRAME_STDIN
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PTY_FRAME_STDOUT
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PTY_WEBSOCKET_PROTOCOL
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyConnectOptions
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyFrame
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtyOutputChannel
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySessionRole
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.WS_CLOSE_TAKEN_OVER
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.UnavailablePtyService
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.intOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okio.ByteString
import okio.ByteString.Companion.toByteString
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.assertThrows
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.time.Duration
import java.util.concurrent.CopyOnWriteArrayList

class PtyAdapterTest {
    private lateinit var server: MockWebServer
    private val providers = mutableListOf<HttpClientProvider>()

    @BeforeEach
    fun setUp() {
        server = MockWebServer()
        server.start()
    }

    @AfterEach
    fun tearDown() {
        providers.forEach { runCatching { it.close() } }
        providers.clear()
        server.shutdown()
    }

    @Suppress("DEPRECATION")
    private fun newAdapter(
        endpointPathPrefix: String = "",
        useServerProxy: Boolean = false,
        apiKey: String = "osb-proxy-secret",
        configHeaders: Map<String, String> = emptyMap(),
        endpointHeaders: Map<String, String> = mapOf(EXECD_ACCESS_TOKEN_HEADER to "execd-tok-1"),
    ): PtyAdapter {
        val hostPort = "${server.hostName}:${server.port}"
        val configBuilder =
            ConnectionConfig.builder()
                .domain(hostPort)
                .protocol("http")
                .apiKey(apiKey)
                .useServerProxy(useServerProxy)
                .requestTimeout(Duration.ofSeconds(5))
        if (configHeaders.isNotEmpty()) {
            configBuilder.headers(configHeaders)
        }
        val provider = HttpClientProvider(configBuilder.build())
        providers.add(provider)
        val endpoint = SandboxEndpoint("$hostPort$endpointPathPrefix", endpointHeaders)
        return PtyAdapter(provider, endpoint)
    }

    @Test
    fun `rest lifecycle proxy vs direct headers and error mapping`() {
        server.enqueue(
            MockResponse()
                .setResponseCode(201)
                .addHeader("Content-Type", "application/json")
                .setBody("""{"session_id":"pty-proxy-1"}"""),
        )
        server.enqueue(
            MockResponse()
                .setResponseCode(200)
                .addHeader("Content-Type", "application/json")
                .setBody("""{"session_id":"pty-proxy-1","running":true,"output_offset":512}"""),
        )
        server.enqueue(
            MockResponse()
                .setResponseCode(200)
                .setBody(""),
        )

        val proxyPty =
            newAdapter(
                endpointPathPrefix = "/sandboxes/sbx-1/proxy/44772",
                useServerProxy = true,
            )

        val created =
            proxyPty.create(
                CreatePtySessionRequest.builder()
                    .cwd("/workspace")
                    .command("bash -i")
                    .build(),
            )
        assertEquals("pty-proxy-1", created.sessionId)

        val status = proxyPty.getStatus("pty-proxy-1")
        assertEquals("pty-proxy-1", status.sessionId)
        assertTrue(status.running)
        assertEquals(512L, status.outputOffset)

        proxyPty.delete("pty-proxy-1")

        val createReq = server.takeRequest()
        assertEquals("POST", createReq.method)
        assertEquals("/sandboxes/sbx-1/proxy/44772/pty", createReq.path)
        assertEquals("osb-proxy-secret", createReq.getHeader("OPEN-SANDBOX-API-KEY"))
        assertEquals("execd-tok-1", createReq.getHeader(EXECD_ACCESS_TOKEN_HEADER))
        val createJson = Json.parseToJsonElement(createReq.body.readUtf8()).jsonObject
        assertEquals("/workspace", createJson["cwd"]?.jsonPrimitive?.content)
        assertEquals("bash -i", createJson["command"]?.jsonPrimitive?.content)

        val statusReq = server.takeRequest()
        assertEquals("GET", statusReq.method)
        assertEquals("/sandboxes/sbx-1/proxy/44772/pty/pty-proxy-1", statusReq.path)
        assertEquals("osb-proxy-secret", statusReq.getHeader("OPEN-SANDBOX-API-KEY"))

        val deleteReq = server.takeRequest()
        assertEquals("DELETE", deleteReq.method)
        assertEquals("/sandboxes/sbx-1/proxy/44772/pty/pty-proxy-1", deleteReq.path)

        // Direct mode must NOT forward OPEN-SANDBOX-API-KEY even when present in config.headers!
        server.enqueue(
            MockResponse()
                .setResponseCode(201)
                .addHeader("Content-Type", "application/json")
                .setBody("""{"session_id":"pty-direct-1"}"""),
        )
        server.enqueue(
            MockResponse()
                .setResponseCode(404)
                .addHeader("Content-Type", "application/json")
                .setBody("""{"code":"CONTEXT_NOT_FOUND","message":"session not found"}"""),
        )
        server.enqueue(
            MockResponse()
                .setResponseCode(501)
                .addHeader("Content-Type", "application/json")
                .setBody("""{"code":"NOT_SUPPORTED","message":"PTY sessions are not supported on Windows"}"""),
        )

        val directPty =
            newAdapter(
                useServerProxy = false,
                configHeaders = mapOf("open-sandbox-api-key" to "should-not-leak"),
                endpointHeaders = mapOf(EXECD_ACCESS_TOKEN_HEADER to "execd-direct-tok"),
            )

        val directCreated = directPty.create()
        assertEquals("pty-direct-1", directCreated.sessionId)
        val directReq = server.takeRequest()
        assertNull(directReq.getHeader("OPEN-SANDBOX-API-KEY"))
        assertEquals("execd-direct-tok", directReq.getHeader(EXECD_ACCESS_TOKEN_HEADER))

        val err404 = assertThrows<SandboxApiException> { directPty.getStatus("missing") }
        assertEquals(404, err404.statusCode)
        assertEquals("CONTEXT_NOT_FOUND", err404.error.code)

        val err501 = assertThrows<SandboxApiException> { directPty.create() }
        assertEquals(501, err501.statusCode)
        assertEquals("NOT_SUPPORTED", err501.error.code)
    }

    @Test
    fun `websocket frames replay control takeover and pre upgrade errors`() {
        val upgradeRequests = CopyOnWriteArrayList<RecordedRequest>()

        server.dispatcher =
            object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    upgradeRequests.add(request)
                    val path = request.path.orEmpty()

                    if (path.contains("/pty/conflict/ws")) {
                        return MockResponse()
                            .setResponseCode(409)
                            .addHeader("Content-Type", "application/json")
                            .setBody("""{"code":"ALREADY_CONNECTED","message":"session already has an active client"}""")
                    }

                    val requestedProtocols = request.getHeader("Sec-WebSocket-Protocol").orEmpty()
                    if (!requestedProtocols.contains(PTY_WEBSOCKET_PROTOCOL)) {
                        return MockResponse().setResponseCode(400)
                    }

                    val mode = if (path.contains("pty=0")) "pipe" else "pty"
                    val role = if (path.contains("mode=viewer")) "viewer" else "holder"
                    val closeTakenOver = path.contains("/pty/takeover-me/ws")

                    return MockResponse()
                        .addHeader("Sec-WebSocket-Protocol", PTY_WEBSOCKET_PROTOCOL)
                        .withWebSocketUpgrade(
                            object : WebSocketListener() {
                                override fun onOpen(
                                    webSocket: WebSocket,
                                    response: Response,
                                ) {
                                    if (closeTakenOver) {
                                        val msg = """{"type":"connected","session_id":"takeover-me","mode":"pty","role":"holder"}"""
                                        webSocket.send(msg)
                                        webSocket.close(WS_CLOSE_TAKEN_OVER, "TAKEN_OVER")
                                        return
                                    }

                                    val replayPayload = "replay-chunk\n".toByteArray(Charsets.UTF_8)
                                    val replayBuf =
                                        ByteBuffer.allocate(9 + replayPayload.size)
                                            .order(ByteOrder.BIG_ENDIAN)
                                            .put(PTY_FRAME_REPLAY)
                                            .putLong(128L)
                                            .put(replayPayload)
                                            .array()
                                    webSocket.send(replayBuf.toByteString())
                                    webSocket.send("""{"type":"connected","session_id":"s1","mode":"$mode","role":"$role"}""")
                                }

                                override fun onMessage(
                                    webSocket: WebSocket,
                                    bytes: ByteString,
                                ) {
                                    val raw = bytes.toByteArray()
                                    if (raw.isNotEmpty() && raw[0] == PTY_FRAME_STDIN) {
                                        val stdinPayload = raw.copyOfRange(1, raw.size)
                                        val stdoutFrame = ByteArray(1 + stdinPayload.size)
                                        stdoutFrame[0] = PTY_FRAME_STDOUT
                                        System.arraycopy(stdinPayload, 0, stdoutFrame, 1, stdinPayload.size)
                                        webSocket.send(stdoutFrame.toByteString())

                                        val stderrBytes = "err-line\n".toByteArray(Charsets.UTF_8)
                                        val stderrFrame = ByteArray(1 + stderrBytes.size)
                                        stderrFrame[0] = PTY_FRAME_STDERR
                                        System.arraycopy(stderrBytes, 0, stderrFrame, 1, stderrBytes.size)
                                        webSocket.send(stderrFrame.toByteString())
                                    }
                                }

                                override fun onMessage(
                                    webSocket: WebSocket,
                                    text: String,
                                ) {
                                    val obj = Json.parseToJsonElement(text).jsonObject
                                    when (obj["type"]?.jsonPrimitive?.content) {
                                        "ping" -> webSocket.send("""{"type":"pong","timestamp":123456}""")
                                        "resize" -> {
                                            val cols = obj["cols"]?.jsonPrimitive?.intOrNull ?: 0
                                            val rows = obj["rows"]?.jsonPrimitive?.intOrNull ?: 0
                                            val msg = "win:${cols}x$rows\n".toByteArray(Charsets.UTF_8)
                                            val out = ByteArray(1 + msg.size)
                                            out[0] = PTY_FRAME_STDOUT
                                            System.arraycopy(msg, 0, out, 1, msg.size)
                                            webSocket.send(out.toByteString())
                                        }
                                        "signal" -> {
                                            when (obj["signal"]?.jsonPrimitive?.content) {
                                                "SIGINT" -> {
                                                    val readOnlyErr =
                                                        """{"type":"error","code":"READ_ONLY",""" +
                                                            """"error":"viewer connections are read-only"}"""
                                                    webSocket.send(readOnlyErr)
                                                }
                                                "SIGTERM" -> {
                                                    webSocket.send("""{"type":"exit","exit_code":0}""")
                                                    webSocket.close(1000, "")
                                                }
                                            }
                                        }
                                    }
                                }
                            },
                        )
                }
            }

        val proxyPty =
            newAdapter(
                endpointPathPrefix = "/sandboxes/sbx-ws/proxy/44772",
                useServerProxy = true,
            )

        val options =
            PtyConnectOptions.builder()
                .pty(false)
                .since(128L)
                .takeover(true)
                .mode(PtySessionRole.VIEWER)
                .handshakeTimeout(Duration.ofSeconds(5))
                .build()

        proxyPty.connect("s1", options).use { conn ->
            val f1 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Output
            assertEquals(PtyOutputChannel.REPLAY, f1.channel)
            assertEquals(128L, f1.offset)
            assertEquals("replay-chunk\n", f1.text())

            val f2 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Connected
            assertEquals("s1", f2.sessionId)
            assertEquals("pipe", f2.mode)
            assertEquals("viewer", f2.role)

            conn.sendStdin("hello-kt\n")
            val f3 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Output
            assertEquals(PtyOutputChannel.STDOUT, f3.channel)
            assertEquals("hello-kt\n", f3.text())

            val f4 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Output
            assertEquals(PtyOutputChannel.STDERR, f4.channel)
            assertEquals("err-line\n", f4.text())

            conn.ping()
            val f5 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Pong
            assertEquals(123456L, f5.timestamp)

            conn.resize(132, 43)
            val f6 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Output
            assertEquals("win:132x43\n", f6.text())

            conn.sendSignal("SIGINT")
            val f7 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Error
            assertEquals("READ_ONLY", f7.code)

            conn.sendSignal("SIGTERM")
            val f8 = conn.readFrame(Duration.ofSeconds(3)) as PtyFrame.Exit
            assertEquals(0, f8.exitCode)

            assertNull(conn.readFrame(Duration.ofSeconds(3)))
            assertFalse(conn.isTakenOver)
        }

        val wsHandshake1 = upgradeRequests[0]
        assertTrue(wsHandshake1.path.orEmpty().startsWith("/sandboxes/sbx-ws/proxy/44772/pty/s1/ws?"))
        assertTrue(wsHandshake1.path.orEmpty().contains("pty=0"))
        assertTrue(wsHandshake1.path.orEmpty().contains("since=128"))
        assertTrue(wsHandshake1.path.orEmpty().contains("takeover=1"))
        assertTrue(wsHandshake1.path.orEmpty().contains("mode=viewer"))
        assertEquals("osb-proxy-secret", wsHandshake1.getHeader("OPEN-SANDBOX-API-KEY"))
        assertEquals("execd-tok-1", wsHandshake1.getHeader(EXECD_ACCESS_TOKEN_HEADER))

        // Direct connection + 4001 TAKEN_OVER close code
        val directPty =
            newAdapter(
                useServerProxy = false,
                configHeaders = mapOf("OPEN-SANDBOX-API-KEY" to "must-not-leak"),
                endpointHeaders = mapOf(EXECD_ACCESS_TOKEN_HEADER to "execd-tok-direct"),
            )

        directPty.connect("takeover-me").use { conn ->
            val frames = conn.toList()
            assertEquals(1, frames.size)
            assertTrue(frames[0] is PtyFrame.Connected)
            assertEquals(WS_CLOSE_TAKEN_OVER, conn.closeCode)
            assertEquals("TAKEN_OVER", conn.closeReason)
            assertTrue(conn.isTakenOver)
        }

        val wsHandshake2 = upgradeRequests[1]
        assertNull(wsHandshake2.getHeader("OPEN-SANDBOX-API-KEY"))
        assertEquals("execd-tok-direct", wsHandshake2.getHeader(EXECD_ACCESS_TOKEN_HEADER))

        // Pre-upgrade 409 Conflict maps to SandboxApiException
        val err409 = assertThrows<SandboxApiException> { directPty.connect("conflict") }
        assertEquals(409, err409.statusCode)
        assertEquals("ALREADY_CONNECTED", err409.error.code)
    }

    @Test
    fun `cross origin redirect strips sensitive headers and unavailable fallback throws`() {
        val redirectTarget = MockWebServer()
        redirectTarget.start()
        try {
            redirectTarget.enqueue(
                MockResponse()
                    .setResponseCode(200)
                    .addHeader("Content-Type", "application/json")
                    .setBody("""{"session_id":"s-redir","running":false,"output_offset":0}"""),
            )
            server.enqueue(
                MockResponse()
                    .setResponseCode(302)
                    .addHeader("Location", redirectTarget.url("/pty/s-redir").toString()),
            )

            val proxyPty = newAdapter(useServerProxy = true)
            val st = proxyPty.getStatus("s-redir")
            assertEquals("s-redir", st.sessionId)

            val firstHop = server.takeRequest()
            assertEquals("osb-proxy-secret", firstHop.getHeader("OPEN-SANDBOX-API-KEY"))
            assertEquals("execd-tok-1", firstHop.getHeader(EXECD_ACCESS_TOKEN_HEADER))

            val redirectedHop = redirectTarget.takeRequest()
            assertNull(redirectedHop.getHeader("OPEN-SANDBOX-API-KEY"))
            assertNull(redirectedHop.getHeader(EXECD_ACCESS_TOKEN_HEADER))

            // WebSocket cross-origin redirect must also strip OPEN-SANDBOX-API-KEY and X-EXECD-ACCESS-TOKEN!
            redirectTarget.enqueue(
                MockResponse()
                    .setResponseCode(403)
                    .addHeader("Content-Type", "application/json")
                    .setBody("""{"code":"FORBIDDEN","message":"unauthorized"}"""),
            )
            server.enqueue(
                MockResponse()
                    .setResponseCode(302)
                    .addHeader("Location", redirectTarget.url("/pty/ws-redir/ws").toString()),
            )

            val wsRedirErr = assertThrows<SandboxApiException> { proxyPty.connect("ws-redir") }
            assertEquals(403, wsRedirErr.statusCode)

            val wsFirstHop = server.takeRequest()
            assertEquals("osb-proxy-secret", wsFirstHop.getHeader("OPEN-SANDBOX-API-KEY"))
            assertEquals("execd-tok-1", wsFirstHop.getHeader(EXECD_ACCESS_TOKEN_HEADER))

            val wsRedirectedHop = redirectTarget.takeRequest()
            assertNull(wsRedirectedHop.getHeader("OPEN-SANDBOX-API-KEY"))
            assertNull(wsRedirectedHop.getHeader(EXECD_ACCESS_TOKEN_HEADER))
        } finally {
            redirectTarget.shutdown()
        }

        assertThrows<InvalidArgumentException> {
            PtyConnectOptions.builder().since(-1L).build()
        }
        assertThrows<SandboxInternalException> {
            UnavailablePtyService.create()
        }
    }
}
