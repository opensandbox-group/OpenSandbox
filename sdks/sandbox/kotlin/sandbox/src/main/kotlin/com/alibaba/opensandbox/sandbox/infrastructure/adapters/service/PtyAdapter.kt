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
import com.alibaba.opensandbox.sandbox.api.execd.PtyApi
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxTimeoutException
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
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySession
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySessionRole
import com.alibaba.opensandbox.sandbox.domain.models.execd.pty.PtySessionStatus
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.Pty
import com.alibaba.opensandbox.sandbox.domain.services.PtyConnection
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.jsonParser
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import com.alibaba.opensandbox.sandbox.transport.RetryInterceptor
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.intOrNull
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import kotlinx.serialization.json.put
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.Interceptor
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString
import java.net.ProtocolException
import java.nio.ByteBuffer
import java.nio.ByteOrder
import java.time.Duration
import java.util.concurrent.CountDownLatch
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import com.alibaba.opensandbox.sandbox.api.models.execd.CreatePtySessionRequest as CreatePtySessionRequestApi

private const val API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"
private const val NORMAL_CLOSURE_CODE = 1000
private const val PROTOCOL_ERROR_CODE = 1002
private const val MAX_WS_REDIRECTS = 20
private val REDIRECT_STATUS_CODES = setOf(300, 301, 302, 303, 307, 308)

private fun isProtectedRedirectHeader(name: String): Boolean =
    name.equals("Authorization", ignoreCase = true) ||
        name.equals(EXECD_ACCESS_TOKEN_HEADER, ignoreCase = true) ||
        name.equals(API_KEY_HEADER, ignoreCase = true) ||
        name.equals("X-API-Key", ignoreCase = true) ||
        name.startsWith("OPEN-SANDBOX-", ignoreCase = true) ||
        name.startsWith("OPENSANDBOX-", ignoreCase = true)

/**
 * Implementation of [Pty] backed by OpenAPI-generated [PtyApi] for session lifecycle REST calls
 * and OkHttp WebSockets (`opensandbox-pty`) for interactive streaming.
 */
internal class PtyAdapter(
    private val httpClientProvider: HttpClientProvider,
    private val execdEndpoint: SandboxEndpoint,
) : Pty {
    private val execdBaseUrl: String =
        resolveExecdHttpBaseUrl(
            protocol = httpClientProvider.config.protocol,
            endpoint = execdEndpoint.endpoint,
        )

    private val baseHttpUrl: HttpUrl =
        execdBaseUrl.toHttpUrlOrNull()
            ?: throw InvalidArgumentException("Invalid execd endpoint URL: $execdBaseUrl")

    private val dataPlaneClient: OkHttpClient = buildDataPlaneHttpClient()

    private val wsClientLazy =
        lazy {
            dataPlaneClient.newBuilder()
                .apply {
                    interceptors().removeAll { it is RetryInterceptor }
                }
                // OkHttp skips networkInterceptors on WebSocket calls (forWebSocket = true).
                // Disable built-in follow-up redirects and handle them explicitly in an
                // application interceptor so cross-origin hops always strip OpenSandbox credentials.
                .followRedirects(false)
                .followSslRedirects(false)
                .addInterceptor(buildWebSocketRedirectInterceptor())
                .retryOnConnectionFailure(false)
                .readTimeout(0, TimeUnit.MILLISECONDS)
                .callTimeout(0, TimeUnit.MILLISECONDS)
                .build()
        }

    private val ptyApi = PtyApi(execdBaseUrl, dataPlaneClient)

    override fun create(request: CreatePtySessionRequest): PtySession {
        return try {
            val apiRequest =
                if (request.cwd == null && request.command == null) {
                    null
                } else {
                    CreatePtySessionRequestApi(
                        cwd = request.cwd,
                        command = request.command,
                    )
                }
            val response = ptyApi.createPtySession(apiRequest)
            PtySession(sessionId = response.sessionId)
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun getStatus(sessionId: String): PtySessionStatus {
        validateSessionId(sessionId)
        return try {
            val response = ptyApi.getPtySessionStatus(sessionId)
            PtySessionStatus(
                sessionId = response.sessionId,
                running = response.running,
                outputOffset = response.outputOffset,
            )
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun delete(sessionId: String) {
        validateSessionId(sessionId)
        try {
            ptyApi.deletePtySession(sessionId)
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun connect(
        sessionId: String,
        options: PtyConnectOptions,
    ): PtyConnection {
        validateSessionId(sessionId)
        if (options.since != null && options.since < 0L) {
            throw InvalidArgumentException("since must be >= 0, got ${options.since}")
        }

        val wsUrl = buildWsHttpUrl(sessionId, options)
        val timeout = options.handshakeTimeout ?: httpClientProvider.config.requestTimeout
        val timeoutMillis = timeout.toMillis().coerceAtLeast(1L)

        val wsHttpClient =
            if (options.handshakeTimeout != null) {
                wsClientLazy.value.newBuilder()
                    .connectTimeout(timeoutMillis, TimeUnit.MILLISECONDS)
                    .writeTimeout(timeoutMillis, TimeUnit.MILLISECONDS)
                    .build()
            } else {
                wsClientLazy.value
            }

        val request =
            Request.Builder()
                .url(wsUrl)
                .header("Sec-WebSocket-Protocol", PTY_WEBSOCKET_PROTOCOL)
                .build()

        val connection = OkHttpPtyConnection()
        connection.attach(wsHttpClient, request, timeoutMillis)
        return connection
    }

    private fun validateSessionId(sessionId: String) {
        if (sessionId.isBlank()) {
            throw InvalidArgumentException("PTY sessionId cannot be blank")
        }
    }

    private fun buildWsHttpUrl(
        sessionId: String,
        options: PtyConnectOptions,
    ): HttpUrl {
        val builder =
            baseHttpUrl.newBuilder()
                .addPathSegment("pty")
                .addPathSegment(sessionId)
                .addPathSegment("ws")

        if (!options.pty) {
            builder.addQueryParameter("pty", "0")
        }
        if (options.since != null) {
            builder.addQueryParameter("since", options.since.toString())
        }
        if (options.takeover) {
            builder.addQueryParameter("takeover", "1")
        }
        if (options.mode == PtySessionRole.VIEWER) {
            builder.addQueryParameter("mode", PtySessionRole.VIEWER.wireValue)
        }
        return builder.build()
    }

    @Suppress("DEPRECATION")
    private fun buildDataPlaneHttpClient(): OkHttpClient {
        val config = httpClientProvider.config
        val useServerProxy = config.useServerProxy
        val apiKey = config.getApiKey()

        val dataPlaneInterceptor =
            Interceptor { chain ->
                val incoming = chain.request()
                val builder = incoming.newBuilder()

                // Direct non-proxy endpoints must never receive OPEN-SANDBOX-API-KEY, even if present in config.headers.
                if (!useServerProxy) {
                    builder.removeHeader(API_KEY_HEADER)
                }

                // Endpoint-scoped headers (e.g. X-EXECD-ACCESS-TOKEN) take case-insensitive precedence.
                execdEndpoint.headers.forEach { (key, value) ->
                    if (useServerProxy || !key.equals(API_KEY_HEADER, ignoreCase = true)) {
                        builder.header(key, value)
                    }
                }

                val merged = builder.build()
                if (useServerProxy && merged.header(API_KEY_HEADER) == null && apiKey.isNotBlank()) {
                    chain.proceed(
                        merged.newBuilder()
                            .header(API_KEY_HEADER, apiKey)
                            .build(),
                    )
                } else {
                    chain.proceed(merged)
                }
            }

        val crossOriginStripInterceptor =
            Interceptor { chain ->
                val request = chain.request()
                val origin = chain.call().request().url
                val sameOrigin =
                    origin.scheme == request.url.scheme &&
                        origin.host == request.url.host &&
                        origin.port == request.url.port
                if (sameOrigin) {
                    chain.proceed(request)
                } else {
                    val stripped = request.newBuilder()
                    request.headers.names().forEach { headerName ->
                        if (isProtectedRedirectHeader(headerName)) {
                            stripped.removeHeader(headerName)
                        }
                    }
                    chain.proceed(stripped.build())
                }
            }

        val clientBuilder = httpClientProvider.httpClient.newBuilder()
        val insertIndex =
            clientBuilder.interceptors().indexOfFirst { interceptor ->
                interceptor is RetryInterceptor ||
                    interceptor.javaClass.name.endsWith("HttpLoggingInterceptor")
            }
        if (insertIndex >= 0) {
            clientBuilder.interceptors().add(insertIndex, dataPlaneInterceptor)
        } else {
            clientBuilder.addInterceptor(dataPlaneInterceptor)
        }
        clientBuilder.addNetworkInterceptor(crossOriginStripInterceptor)
        return clientBuilder.build()
    }

    private fun buildWebSocketRedirectInterceptor(): Interceptor =
        Interceptor { chain ->
            val originUrl = chain.request().url
            var currentRequest = chain.request()
            for (hop in 0 until MAX_WS_REDIRECTS) {
                val response = chain.proceed(currentRequest)
                if (response.code !in REDIRECT_STATUS_CODES) {
                    return@Interceptor response
                }
                val location = response.header("Location")
                val targetUrl =
                    if (!location.isNullOrBlank()) {
                        currentRequest.url.resolve(location)
                    } else {
                        null
                    }
                if (targetUrl == null) {
                    return@Interceptor response
                }
                response.close()
                val sameOrigin =
                    originUrl.scheme == targetUrl.scheme &&
                        originUrl.host == targetUrl.host &&
                        originUrl.port == targetUrl.port
                val nextBuilder = currentRequest.newBuilder().url(targetUrl)
                if (!sameOrigin) {
                    currentRequest.headers.names().forEach { headerName ->
                        if (isProtectedRedirectHeader(headerName)) {
                            nextBuilder.removeHeader(headerName)
                        }
                    }
                }
                currentRequest = nextBuilder.build()
            }
            throw ProtocolException("Too many WebSocket redirects ($MAX_WS_REDIRECTS)")
        }

    companion object {
        internal fun resolveExecdHttpBaseUrl(
            protocol: String,
            endpoint: String,
        ): String {
            val trimmed = endpoint.trim()
            if (trimmed.isEmpty()) {
                throw InvalidArgumentException("Execd endpoint cannot be blank")
            }
            val normalized =
                when {
                    trimmed.startsWith("http://", ignoreCase = true) -> "http://" + trimmed.substring(7)
                    trimmed.startsWith("https://", ignoreCase = true) -> "https://" + trimmed.substring(8)
                    trimmed.startsWith("ws://", ignoreCase = true) -> "http://" + trimmed.substring(5)
                    trimmed.startsWith("wss://", ignoreCase = true) -> "https://" + trimmed.substring(6)
                    else -> {
                        val scheme =
                            when (protocol.trim().lowercase()) {
                                "https", "wss" -> "https"
                                "http", "ws" -> "http"
                                else -> protocol.trim().lowercase()
                            }
                        "$scheme://$trimmed"
                    }
                }
            return normalized.trimEnd('/')
        }
    }
}

@Serializable
private data class OutboundResizeControl(
    val type: String = "resize",
    val cols: Int,
    val rows: Int,
)

@Serializable
private data class OutboundSignalControl(
    val type: String = "signal",
    val signal: String,
)

@Serializable
private data class OutboundPingControl(
    val type: String = "ping",
)

private sealed interface QueueItem {
    data class Frame(val frame: PtyFrame) : QueueItem

    data class Failure(val error: SandboxException) : QueueItem

    data object End : QueueItem
}

private class OkHttpPtyConnection : WebSocketListener(), PtyConnection {
    private val openLatch = CountDownLatch(1)
    private val queue = LinkedBlockingQueue<QueueItem>()
    private val sendLock = Any()
    private val readLock = Any()
    private val closedLocally = AtomicBoolean(false)
    private val handshakeCompleted = AtomicBoolean(false)

    @Volatile
    private var webSocket: WebSocket? = null

    @Volatile
    private var handshakeError: SandboxException? = null

    @Volatile
    private var terminalState: QueueItem? = null

    @Volatile
    override var closeCode: Int? = null
        private set

    @Volatile
    override var closeReason: String? = null
        private set

    fun attach(
        client: OkHttpClient,
        request: Request,
        timeoutMillis: Long,
    ) {
        val ws = client.newWebSocket(request, this)
        this.webSocket = ws

        val awaited =
            try {
                openLatch.await(timeoutMillis, TimeUnit.MILLISECONDS)
            } catch (e: InterruptedException) {
                ws.cancel()
                Thread.currentThread().interrupt()
                throw SandboxInternalException("Interrupted while connecting to PTY WebSocket", e)
            }

        if (!awaited) {
            ws.cancel()
            throw SandboxTimeoutException(
                message = "Timed out waiting for PTY WebSocket handshake after ${timeoutMillis}ms",
                isRetryable = false,
            )
        }

        handshakeError?.let { err ->
            ws.cancel()
            throw err
        }
    }

    override fun onOpen(
        webSocket: WebSocket,
        response: Response,
    ) {
        val negotiated = response.header("Sec-WebSocket-Protocol")?.trim()
        if (!negotiated.isNullOrEmpty() && negotiated != PTY_WEBSOCKET_PROTOCOL) {
            val err =
                SandboxInternalException(
                    "Unexpected PTY WebSocket subprotocol '$negotiated' (expected '$PTY_WEBSOCKET_PROTOCOL')",
                )
            handshakeError = err
            webSocket.close(PROTOCOL_ERROR_CODE, "Invalid subprotocol")
            openLatch.countDown()
            return
        }
        handshakeCompleted.set(true)
        openLatch.countDown()
    }

    override fun onMessage(
        webSocket: WebSocket,
        bytes: ByteString,
    ) {
        val raw = bytes.toByteArray()
        if (raw.isEmpty()) {
            failProtocol(webSocket, "Received empty binary PTY WebSocket frame")
            return
        }
        when (raw[0]) {
            PTY_FRAME_STDOUT -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Output(
                            channel = PtyOutputChannel.STDOUT,
                            data = raw.copyOfRange(1, raw.size),
                        ),
                    ),
                )
            }
            PTY_FRAME_STDERR -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Output(
                            channel = PtyOutputChannel.STDERR,
                            data = raw.copyOfRange(1, raw.size),
                        ),
                    ),
                )
            }
            PTY_FRAME_REPLAY -> {
                if (raw.size < 9) {
                    failProtocol(webSocket, "Malformed 0x03 replay frame: expected >= 9 bytes, got ${raw.size}")
                    return
                }
                val offset = ByteBuffer.wrap(raw, 1, 8).order(ByteOrder.BIG_ENDIAN).long
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Output(
                            channel = PtyOutputChannel.REPLAY,
                            data = raw.copyOfRange(9, raw.size),
                            offset = offset,
                        ),
                    ),
                )
            }
            else -> {
                val hex = String.format("0x%02x", raw[0])
                failProtocol(webSocket, "Unknown binary PTY WebSocket frame prefix: $hex")
            }
        }
    }

    override fun onMessage(
        webSocket: WebSocket,
        text: String,
    ) {
        val obj: JsonObject =
            try {
                val element = jsonParser.parseToJsonElement(text)
                element as? JsonObject
                    ?: run {
                        failProtocol(webSocket, "PTY WebSocket text frame must be a JSON object")
                        return
                    }
            } catch (e: Exception) {
                failProtocol(webSocket, "Malformed JSON in PTY WebSocket text frame: ${e.message}", e)
                return
            }

        val frameType = obj["type"]?.jsonPrimitive?.content
        if (frameType.isNullOrBlank()) {
            failProtocol(webSocket, "Missing 'type' field in PTY WebSocket JSON frame")
            return
        }

        when (frameType) {
            "connected" -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Connected(
                            sessionId = obj["session_id"]?.jsonPrimitive?.content.orEmpty(),
                            mode = obj["mode"]?.jsonPrimitive?.content.orEmpty(),
                            role = obj["role"]?.jsonPrimitive?.content.orEmpty(),
                        ),
                    ),
                )
            }
            "pong" -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Pong(
                            timestamp = obj["timestamp"]?.jsonPrimitive?.longOrNull,
                        ),
                    ),
                )
            }
            "exit" -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Exit(
                            exitCode = obj["exit_code"]?.jsonPrimitive?.intOrNull ?: 0,
                        ),
                    ),
                )
            }
            "error" -> {
                queue.offer(
                    QueueItem.Frame(
                        PtyFrame.Error(
                            code = obj["code"]?.jsonPrimitive?.content.orEmpty(),
                            error = obj["error"]?.jsonPrimitive?.content.orEmpty(),
                        ),
                    ),
                )
            }
            else -> {
                // Ignore unknown future control frame types forward-compatibly.
            }
        }
    }

    override fun onClosing(
        webSocket: WebSocket,
        code: Int,
        reason: String,
    ) {
        recordClose(code, reason)
        runCatching { webSocket.close(code, reason) }
        queue.offer(QueueItem.End)
    }

    override fun onClosed(
        webSocket: WebSocket,
        code: Int,
        reason: String,
    ) {
        recordClose(code, reason)
        queue.offer(QueueItem.End)
    }

    override fun onFailure(
        webSocket: WebSocket,
        t: Throwable,
        response: Response?,
    ) {
        val sandboxException =
            if (response != null) {
                val rawBody = runCatching { response.body?.string() }.getOrNull()
                response.toSandboxApiException(rawBody) { statusCode, _ ->
                    "PTY WebSocket upgrade failed with HTTP $statusCode"
                }
            } else if (t is Exception) {
                t.toSandboxException()
            } else {
                SandboxInternalException("PTY WebSocket failure: ${t.message}", t)
            }

        if (!handshakeCompleted.get()) {
            handshakeError = sandboxException
            openLatch.countDown()
            queue.offer(QueueItem.Failure(sandboxException))
            return
        }

        if (closedLocally.get() || closeCode != null) {
            queue.offer(QueueItem.End)
        } else {
            queue.offer(QueueItem.Failure(sandboxException))
        }
    }

    override fun sendStdin(data: ByteArray) {
        synchronized(sendLock) {
            val ws = requireOpenWebSocket()
            if (data.isEmpty()) {
                return
            }
            val frame = ByteArray(1 + data.size)
            frame[0] = PTY_FRAME_STDIN
            System.arraycopy(data, 0, frame, 1, data.size)
            if (!ws.send(frame.toByteString())) {
                throw SandboxInternalException("PTY WebSocket connection is closed or send queue is full")
            }
        }
    }

    override fun resize(
        cols: Int,
        rows: Int,
    ) {
        if (cols <= 0 || rows <= 0) {
            throw InvalidArgumentException("cols and rows must be > 0, got cols=$cols, rows=$rows")
        }
        val payload =
            jsonParser.encodeToString(
                OutboundResizeControl.serializer(),
                OutboundResizeControl(cols = cols, rows = rows),
            )
        sendControlFrame(payload)
    }

    override fun sendSignal(signal: String) {
        if (signal.isBlank()) {
            throw InvalidArgumentException("signal cannot be blank")
        }
        val payload =
            jsonParser.encodeToString(
                OutboundSignalControl.serializer(),
                OutboundSignalControl(signal = signal),
            )
        sendControlFrame(payload)
    }

    override fun ping() {
        val payload =
            buildJsonObject {
                put("type", "ping")
            }.toString()
        sendControlFrame(payload)
    }

    override fun readFrame(): PtyFrame? = readFrameInternal(timeout = null)

    override fun readFrame(timeout: Duration): PtyFrame? {
        if (timeout.isNegative) {
            throw InvalidArgumentException("timeout cannot be negative")
        }
        return readFrameInternal(timeout = timeout)
    }

    private fun readFrameInternal(timeout: Duration?): PtyFrame? {
        synchronized(readLock) {
            when (val terminal = terminalState) {
                is QueueItem.End -> return null
                is QueueItem.Failure -> throw terminal.error
                else -> Unit
            }

            val item: QueueItem =
                try {
                    if (timeout == null) {
                        queue.take()
                    } else {
                        val nanos = timeout.toNanos()
                        queue.poll(nanos, TimeUnit.NANOSECONDS)
                            ?: throw SandboxTimeoutException(
                                message = "Timed out waiting for next PTY WebSocket frame after $timeout",
                                isRetryable = false,
                            )
                    }
                } catch (e: InterruptedException) {
                    Thread.currentThread().interrupt()
                    throw SandboxInternalException("Interrupted while reading PTY WebSocket frame", e)
                }

            return when (item) {
                is QueueItem.Frame -> item.frame
                is QueueItem.End -> {
                    terminalState = QueueItem.End
                    null
                }
                is QueueItem.Failure -> {
                    terminalState = item
                    throw item.error
                }
            }
        }
    }

    override fun iterator(): Iterator<PtyFrame> =
        object : Iterator<PtyFrame> {
            private var nextFrame: PtyFrame? = null
            private var finished = false

            override fun hasNext(): Boolean {
                if (finished) return false
                if (nextFrame != null) return true
                val read = readFrame()
                return if (read == null) {
                    finished = true
                    false
                } else {
                    nextFrame = read
                    true
                }
            }

            override fun next(): PtyFrame {
                if (!hasNext()) {
                    throw NoSuchElementException("PTY WebSocket stream has ended")
                }
                val frame = nextFrame!!
                nextFrame = null
                return frame
            }
        }

    override fun close() {
        synchronized(sendLock) {
            if (!closedLocally.compareAndSet(false, true)) {
                return
            }
            val ws = webSocket
            if (ws != null) {
                val closedGracefully = runCatching { ws.close(NORMAL_CLOSURE_CODE, "") }.getOrDefault(false)
                if (!closedGracefully) {
                    runCatching { ws.cancel() }
                }
            }
            recordClose(NORMAL_CLOSURE_CODE, "")
            queue.offer(QueueItem.End)
        }
    }

    private fun sendControlFrame(payload: String) {
        synchronized(sendLock) {
            val ws = requireOpenWebSocket()
            if (!ws.send(payload)) {
                throw SandboxInternalException("PTY WebSocket connection is closed or send queue is full")
            }
        }
    }

    private fun requireOpenWebSocket(): WebSocket {
        if (closedLocally.get() || closeCode != null) {
            throw SandboxInternalException("PTY WebSocket connection is already closed")
        }
        return webSocket ?: throw SandboxInternalException("PTY WebSocket connection is not initialized")
    }

    private fun recordClose(
        code: Int,
        reason: String,
    ) {
        if (closeCode == null) {
            closeCode = code
            closeReason = reason
        }
    }

    private fun failProtocol(
        webSocket: WebSocket,
        message: String,
        cause: Throwable? = null,
    ) {
        val err = SandboxInternalException(message, cause)
        runCatching { webSocket.close(PROTOCOL_ERROR_CODE, "Protocol error") }
        queue.offer(QueueItem.Failure(err))
    }
}
