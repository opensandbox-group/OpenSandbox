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

package com.alibaba.opensandbox.sandbox

import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.models.execd.EXECD_ACCESS_TOKEN_HEADER
import com.alibaba.opensandbox.sandbox.domain.models.execd.SECURE_ACCESS_HEADER
import com.alibaba.opensandbox.sandbox.transport.RetryInterceptor
import io.opentelemetry.api.GlobalOpenTelemetry
import io.opentelemetry.context.Context
import io.opentelemetry.context.propagation.TextMapPropagator
import io.opentelemetry.context.propagation.TextMapSetter
import okhttp3.ConnectionPool
import okhttp3.Headers
import okhttp3.Interceptor
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.logging.HttpLoggingInterceptor
import org.slf4j.LoggerFactory
import java.time.Duration
import java.util.concurrent.TimeUnit

/**
 * Provider that manages HTTP client instances with proper configuration.
 */
class HttpClientProvider(
    val config: ConnectionConfig,
) : AutoCloseable {
    private val logger = LoggerFactory.getLogger(HttpClientProvider::class.java)

    private val defaultMaxIdleConnections = 32
    private val defaultKeepAliveDurationSeconds = 30L
    private val sseReadTimeoutFloor = Duration.ofSeconds(30)

    private val connectionPool =
        config.connectionPool ?: ConnectionPool(defaultMaxIdleConnections, defaultKeepAliveDurationSeconds, TimeUnit.SECONDS)

    private val connectionPoolOwnedBySdk: Boolean = config.connectionPool == null

    private val baseBuilder: OkHttpClient.Builder
        get() {
            val builder =
                OkHttpClient.Builder()
                    .connectionPool(connectionPool)
                    .addInterceptor(UserAgentInterceptor(config.userAgent))
                    .addInterceptor(ExtraHeadersInterceptor(config.headers))
                    .addInterceptor(ClientIpInterceptor { ClientIpDetector.clientIp() })
                    .addNetworkInterceptor(ProtectedHeadersRedirectInterceptor())
            if (config.enableTracing) {
                // Propagate the active trace context (W3C traceparent) so the
                // lifecycle server can join the same trace. No-op when there
                // is no active span in the current context.
                try {
                    builder.addInterceptor(
                        TraceContextInterceptor(GlobalOpenTelemetry.getPropagators().textMapPropagator),
                    )
                } catch (_: Throwable) {
                    // OpenTelemetry is best-effort; keep the original request path operational.
                }
            }
            return builder
        }

    // Single root client so derived variants share one OkHttp Dispatcher and TLS context.
    private val rootClientLazy =
        lazy {
            baseBuilder.build()
        }

    private val httpClientLazy =
        lazy {
            rootClientLazy.value.newBuilder()
                .addDataPlaneApiKeyInterceptor()
                .applyStandardTimeouts()
                .addRetryInterceptor()
                .addLoggingInterceptor()
                .build()
        }

    val httpClient: OkHttpClient by httpClientLazy

    // Transfers retain connect/read/write timeouts but use overallDeadline, not requestTimeout, as the total cap.
    private val transferClientLazy =
        lazy {
            // OkHttp rejects a call timeout above Int.MAX_VALUE millis, and a
            // positive deadline that truncates to 0 would silently disable the
            // cap, so the conversion is clamped instead of passed through.
            val transferDeadlineMillis =
                config.retryPolicy.overallDeadline
                    ?.toMillis()
                    ?.coerceIn(1L, Int.MAX_VALUE.toLong())
                    ?: 0L
            httpClient.newBuilder()
                .callTimeout(transferDeadlineMillis, TimeUnit.MILLISECONDS)
                .build()
        }

    val transferClient: OkHttpClient by transferClientLazy

    // Uploads fail on a redirect that drops the body. OkHttp follows a 300-303
    // answer to the upload POST as a GET without the body, so the target's
    // answer would read as a successful upload. Removing Location from such an
    // answer leaves OkHttp nothing to follow, and the redirect is returned as it
    // is. 307 and 308 keep the method and resend a replayable body.
    private val uploadClientLazy =
        lazy {
            transferClient.newBuilder()
                .addNetworkInterceptor { chain ->
                    val response = chain.proceed(chain.request())
                    if (response.code in 300..303) {
                        response.newBuilder().removeHeader("Location").build()
                    } else {
                        response
                    }
                }
                .build()
        }

    internal val uploadClient: OkHttpClient by uploadClientLazy

    // Staged warmup owns health retries through its DelayQueue; disable both HTTP retry layers.
    private val singleAttemptClientLazy =
        lazy {
            httpClient.newBuilder()
                .apply {
                    interceptors().removeAll { it is RetryInterceptor }
                }
                .retryOnConnectionFailure(false)
                .build()
        }

    internal val singleAttemptClient: OkHttpClient by singleAttemptClientLazy

    private val authenticatedClientLazy =
        lazy {
            rootClientLazy.value.newBuilder()
                .applyStandardTimeouts()
                .addRetryInterceptor()
                .addInterceptor(AuthenticationInterceptor(config.getApiKey())) // Add auth before logging
                .addLoggingInterceptor()
                .build()
        }

    val authenticatedClient: OkHttpClient by authenticatedClientLazy

    // Generic status/transport retries stay disabled so streamed POSTs are never
    // executed twice; only the OSEP-0024 wake marker (503 + OpenSandbox-Wake: expired)
    // is retried during stream establishment because the gateway never forwarded it.
    // No total deadline; read timeout bounds gaps between SSE bytes.
    private val sseClientLazy =
        lazy {
            rootClientLazy.value.newBuilder()
                .connectTimeout(config.requestTimeout.toMillis(), TimeUnit.MILLISECONDS)
                .readTimeout(
                    maxOf(config.requestTimeout, sseReadTimeoutFloor).toMillis(),
                    TimeUnit.MILLISECONDS,
                )
                .writeTimeout(config.requestTimeout.toMillis(), TimeUnit.MILLISECONDS)
                .callTimeout(0, TimeUnit.MILLISECONDS)
                .addInterceptor(ExtraHeadersInterceptor(getSseHeaders()))
                .addDataPlaneApiKeyInterceptor()
                .addStreamingRetryInterceptor()
                .addLoggingInterceptor()
                .build()
        }

    val sseClient: OkHttpClient by sseClientLazy

    /**
     * Puts [DataPlaneApiKeyInterceptor] ahead of [ProtectedHeadersRedirectInterceptor] on a
     * client that talks to a sandbox.
     *
     * Both are network interceptors, so OkHttp runs them on every redirect hop. The key
     * interceptor has to go first: each hop is rebuilt from the application-level request,
     * so it sees the key again on a later hop, and the guard must get the last word on a
     * hop that leaves the origin. The other way round, server-proxy mode would attach the
     * key after the guard has run.
     *
     * Both are removed before they are added again, so a repeated call on a builder that
     * already carries them leaves exactly one of each.
     */
    private fun OkHttpClient.Builder.addDataPlaneApiKeyInterceptor(): OkHttpClient.Builder {
        networkInterceptors().removeAll { it is DataPlaneApiKeyInterceptor || it is ProtectedHeadersRedirectInterceptor }
        addNetworkInterceptor(DataPlaneApiKeyInterceptor(config.useServerProxy, config.getApiKey()))
        addNetworkInterceptor(ProtectedHeadersRedirectInterceptor())
        return this
    }

    /**
     * Installs [RetryInterceptor] and disables OkHttp's built-in connection
     * recovery, so the SDK is the single owner of retry behaviour (matching
     * the Python transport wrapper single-owner model).
     *
     * When the policy does not require the interceptor (wrapsTransport() is
     * false), this is a no-op — the caller relies on OkHttp defaults.
     */
    private fun OkHttpClient.Builder.addRetryInterceptor(): OkHttpClient.Builder {
        if (!config.retryOnConnectionFailure) {
            retryOnConnectionFailure(false)
            return this
        }
        if (config.retryPolicy.wrapsTransport()) {
            retryOnConnectionFailure(false)
            addInterceptor(RetryInterceptor(config.retryPolicy))
        }
        return this
    }

    private fun OkHttpClient.Builder.addStreamingRetryInterceptor(): OkHttpClient.Builder {
        retryOnConnectionFailure(false)
        if (!config.retryOnConnectionFailure) {
            return this
        }
        val streamingPolicy = config.retryPolicy.forStreaming()
        if (streamingPolicy.wrapsTransport()) {
            addInterceptor(RetryInterceptor(streamingPolicy))
        }
        return this
    }

    private fun OkHttpClient.Builder.applyStandardTimeouts(): OkHttpClient.Builder {
        val timeout = config.requestTimeout.toMillis()
        return this.connectTimeout(timeout, TimeUnit.MILLISECONDS)
            .readTimeout(timeout, TimeUnit.MILLISECONDS)
            .writeTimeout(timeout, TimeUnit.MILLISECONDS)
            .callTimeout(timeout, TimeUnit.MILLISECONDS)
    }

    private fun OkHttpClient.Builder.addLoggingInterceptor(): OkHttpClient.Builder {
        if (config.debug) {
            val loggingInterceptor =
                HttpLoggingInterceptor { message ->
                    logger.debug(message)
                }.apply {
                    level = HttpLoggingInterceptor.Level.HEADERS
                    redactHeader("OPEN-SANDBOX-API-KEY")
                    redactHeader("Authorization")
                    redactHeader(SECURE_ACCESS_HEADER)
                    redactHeader(EXECD_ACCESS_TOKEN_HEADER)
                }
            addInterceptor(loggingInterceptor)
        }
        return this
    }

    private fun getSseHeaders(): Map<String, String> {
        return mapOf(
            "Accept" to "text/event-stream",
            "Cache-Control" to "no-cache",
        )
    }

    private class UserAgentInterceptor(private val userAgent: String) : Interceptor {
        override fun intercept(chain: Interceptor.Chain): Response {
            return chain.proceed(
                chain.request().newBuilder()
                    .header("User-Agent", userAgent)
                    .build(),
            )
        }
    }

    private class AuthenticationInterceptor(private val apiKey: String) : Interceptor {
        override fun intercept(chain: Interceptor.Chain): Response {
            val request = chain.request()
            // An explicit header from ConnectionConfig.headers (matched
            // case-insensitively by OkHttp) wins over the configured API key.
            if (apiKey.isBlank() || request.header("OPEN-SANDBOX-API-KEY") != null) {
                return chain.proceed(request)
            }
            return chain.proceed(
                request.newBuilder()
                    .header("OPEN-SANDBOX-API-KEY", apiKey)
                    .build(),
            )
        }
    }

    /**
     * A network interceptor, so it sees the headers every application interceptor has settled
     * on, including the endpoint headers that adapters add to cloned clients.
     *
     * Only for a client whose every call goes to a sandbox. It must not be installed on a
     * client that also makes control-plane calls: in direct mode it would strip the key that
     * [AuthenticationInterceptor] attached to them.
     */
    private class DataPlaneApiKeyInterceptor(
        private val useServerProxy: Boolean,
        private val apiKey: String,
    ) : Interceptor {
        override fun intercept(chain: Interceptor.Chain): Response {
            val request = chain.request()
            if (!useServerProxy) {
                // Direct requests terminate inside the sandbox, which performs no auth:
                // the tenant key must not travel there, whoever supplied it.
                return chain.proceed(withoutApiKey(request))
            }
            // An endpoint-scoped or explicit key wins, whatever its casing.
            if (request.header("OPEN-SANDBOX-API-KEY") != null || apiKey.isBlank()) {
                return chain.proceed(request)
            }
            return chain.proceed(
                request.newBuilder()
                    .header("OPEN-SANDBOX-API-KEY", apiKey)
                    .build(),
            )
        }

        private fun withoutApiKey(request: Request): Request {
            val names = request.headers.names().filter { it.equals("OPEN-SANDBOX-API-KEY", ignoreCase = true) }
            if (names.isEmpty()) {
                return request
            }
            val builder = request.newBuilder()
            names.forEach { builder.removeHeader(it) }
            return builder.build()
        }
    }

    // Runs after ExtraHeadersInterceptor so a caller-supplied IP header takes precedence.
    private class ClientIpInterceptor(private val ipSupplier: () -> String) : Interceptor {
        override fun intercept(chain: Interceptor.Chain): Response {
            val request = chain.request()
            if (request.header(ClientIpDetector.CLIENT_IP_HEADER) != null) {
                return chain.proceed(request)
            }
            val ip = ipSupplier()
            if (ip.isEmpty()) {
                return chain.proceed(request)
            }
            return chain.proceed(
                request.newBuilder()
                    .header(ClientIpDetector.CLIENT_IP_HEADER, ip)
                    .build(),
            )
        }
    }

    private class ExtraHeadersInterceptor(private val headers: Map<String, String>) : Interceptor {
        override fun intercept(chain: Interceptor.Chain): Response {
            if (headers.isEmpty()) return chain.proceed(chain.request())

            val builder = chain.request().newBuilder()
            headers.forEach { (name, value) ->
                builder.addHeader(name, value)
            }
            return chain.proceed(builder.build())
        }
    }

    /**
     * Injects the W3C `traceparent` / `tracestate` headers of the current
     * OpenTelemetry context into every request. When no span is active the
     * propagator injects nothing and the request passes through unchanged.
     */
    private class TraceContextInterceptor(
        private val propagators: TextMapPropagator,
    ) : Interceptor {
        private val setter =
            TextMapSetter<Headers.Builder> { carrier: Headers.Builder?, key, value ->
                carrier?.set(key, value)
            }

        override fun intercept(chain: Interceptor.Chain): Response {
            val request = chain.request()
            val headers = request.headers.newBuilder()
            val tracedRequest =
                try {
                    propagators.inject(Context.current(), headers, setter)
                    request.newBuilder().headers(headers.build()).build()
                } catch (_: Throwable) {
                    // Trace propagation is best-effort and must never fail an HTTP request.
                    request
                }
            return chain.proceed(tracedRequest)
        }
    }

    /**
     * Closes the underlying HTTP client and releases resources.
     */
    override fun close() {
        shutdownClientQuietly(rootClientLazy, "root http client")
        shutdownClientQuietly(httpClientLazy, "http client")
        shutdownClientQuietly(authenticatedClientLazy, "authenticated client")
        shutdownClientQuietly(sseClientLazy, "sse client")

        if (connectionPoolOwnedBySdk && !config.connectionPoolManagedByUser) {
            try {
                connectionPool.evictAll()
            } catch (e: Exception) {
                logger.warn("Error evicting connection pool", e)
            }
        }
    }

    private fun shutdownClientQuietly(
        lazyClient: Lazy<OkHttpClient>,
        name: String,
    ) {
        if (lazyClient.isInitialized()) {
            try {
                val client = lazyClient.value
                client.dispatcher.cancelAll()
                client.dispatcher.executorService.shutdownNow()
            } catch (e: Exception) {
                logger.warn("Error closing $name", e)
            }
        }
    }
}
