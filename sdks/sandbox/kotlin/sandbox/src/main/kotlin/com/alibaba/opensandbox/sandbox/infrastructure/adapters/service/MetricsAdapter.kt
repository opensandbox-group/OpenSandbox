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
import com.alibaba.opensandbox.sandbox.api.execd.MetricApi
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import com.alibaba.opensandbox.sandbox.domain.services.Metrics
import com.alibaba.opensandbox.sandbox.domain.services.MetricsStream
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSandboxMetrics
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.jsonParser
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.Call
import okhttp3.Headers.Companion.toHeaders
import okhttp3.Request
import okhttp3.Response
import org.slf4j.Logger
import org.slf4j.LoggerFactory
import java.io.BufferedReader
import java.io.IOException
import java.util.NoSuchElementException
import java.util.concurrent.atomic.AtomicBoolean
import com.alibaba.opensandbox.sandbox.api.models.execd.Metrics as ApiMetrics

/**
 * Implementation of [Metrics] that adapts OpenAPI-generated [MetricApi]
 * and streams `/metrics/watch` snapshots over SSE/NDJSON.
 */
internal class MetricsAdapter(
    private val httpClientProvider: HttpClientProvider,
    private val execdEndpoint: SandboxEndpoint,
) : Metrics {
    companion object {
        private const val WATCH_METRICS_PATH = "/metrics/watch"
        private const val API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"
    }

    private val logger = LoggerFactory.getLogger(MetricsAdapter::class.java)
    private val execdBaseUrl = "${httpClientProvider.config.protocol}://${execdEndpoint.endpoint}"
    private val requestHeaders = buildExecdRequestHeaders()
    private val sseClient =
        httpClientProvider.sseClient.newBuilder()
            .addNetworkInterceptor { chain ->
                val request = chain.request()
                if (request.header(API_KEY_HEADER) == null) {
                    return@addNetworkInterceptor chain.proceed(request)
                }
                val origin = chain.call().request().url
                val sameOrigin =
                    origin.scheme == request.url.scheme &&
                        origin.host == request.url.host &&
                        origin.port == request.url.port
                if (sameOrigin) {
                    chain.proceed(request)
                } else {
                    chain.proceed(request.newBuilder().removeHeader(API_KEY_HEADER).build())
                }
            }
            .build()
    private val api =
        MetricApi(
            execdBaseUrl,
            httpClientProvider.httpClient.newBuilder()
                .addInterceptor { chain ->
                    val requestBuilder = chain.request().newBuilder()
                    requestHeaders.forEach { (key, value) ->
                        requestBuilder.header(key, value)
                    }
                    chain.proceed(requestBuilder.build())
                }
                .build(),
        )

    private fun buildExecdRequestHeaders(): Map<String, String> {
        val headers = LinkedHashMap<String, String>(execdEndpoint.headers)
        @Suppress("DEPRECATION")
        if (httpClientProvider.config.useServerProxy) {
            val apiKey = httpClientProvider.config.getApiKey()
            val hasExplicitApiKey =
                headers.keys.any { it.equals(API_KEY_HEADER, ignoreCase = true) } ||
                    httpClientProvider.config.headers.keys.any { it.equals(API_KEY_HEADER, ignoreCase = true) }
            if (apiKey.isNotBlank() && !hasExplicitApiKey) {
                headers[API_KEY_HEADER] = apiKey
            }
        }
        return headers
    }

    override fun getMetrics(sandboxId: String): SandboxMetrics {
        logger.debug("Retrieving sandbox metrics for {}", sandboxId)
        return try {
            api.getMetrics().toSandboxMetrics()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun watchMetrics(sandboxId: String): MetricsStream {
        logger.debug("Watching sandbox metrics for {}", sandboxId)
        val httpRequest =
            Request.Builder()
                .url("$execdBaseUrl$WATCH_METRICS_PATH")
                .get()
                .headers(requestHeaders.toHeaders())
                .build()

        val call = sseClient.newCall(httpRequest)
        val response =
            try {
                call.execute()
            } catch (e: Exception) {
                throw e.toSandboxException()
            }

        if (!response.isSuccessful) {
            try {
                throw response.toSandboxApiException { statusCode, errorBody ->
                    "Failed to watch metrics. Status code: $statusCode, Body: $errorBody"
                }
            } catch (e: Exception) {
                throw e.toSandboxException()
            } finally {
                response.close()
            }
        }

        return OkHttpMetricsStream(call, response, logger)
    }
}

private class OkHttpMetricsStream(
    private val call: Call,
    private val response: Response,
    private val logger: Logger,
) : MetricsStream {
    private val closed = AtomicBoolean(false)
    private val iteratorCreated = AtomicBoolean(false)
    private val reader: BufferedReader? = response.body?.byteStream()?.bufferedReader(Charsets.UTF_8)

    override fun iterator(): Iterator<SandboxMetrics> {
        check(iteratorCreated.compareAndSet(false, true)) {
            "MetricsStream can only be iterated once"
        }
        return object : Iterator<SandboxMetrics> {
            private var nextMetric: SandboxMetrics? = null
            private var finished = false
            private var firstLine = true
            private val dataLines = mutableListOf<String>()

            override fun hasNext(): Boolean {
                if (nextMetric != null) {
                    return true
                }
                if (finished || closed.get()) {
                    return false
                }
                nextMetric = readNextMetric()
                if (nextMetric == null) {
                    finished = true
                    close()
                    return false
                }
                return true
            }

            override fun next(): SandboxMetrics {
                if (!hasNext()) {
                    throw NoSuchElementException()
                }
                val item = nextMetric!!
                nextMetric = null
                return item
            }

            private fun readNextMetric(): SandboxMetrics? {
                val activeReader = reader ?: return null
                try {
                    while (!closed.get()) {
                        val rawLine = activeReader.readLine() ?: return flushDataLines()
                        val normalized =
                            if (firstLine) {
                                firstLine = false
                                rawLine.removePrefix("\uFEFF")
                            } else {
                                rawLine
                            }
                        val metric = consumeLine(normalized)
                        if (metric != null) {
                            return metric
                        }
                    }
                    return null
                } catch (e: IOException) {
                    if (closed.get()) {
                        return null
                    }
                    close()
                    throw e.toSandboxException()
                } catch (e: Exception) {
                    close()
                    throw e.toSandboxException()
                }
            }

            private fun consumeLine(line: String): SandboxMetrics? {
                val trimmed = line.trim()
                if (trimmed.isEmpty()) {
                    return flushDataLines()
                }
                if (
                    trimmed.startsWith(":") ||
                    trimmed.startsWith("event:") ||
                    trimmed.startsWith("id:") ||
                    trimmed.startsWith("retry:")
                ) {
                    return null
                }
                if (trimmed.startsWith("data:")) {
                    val dataPart = trimmed.drop(5).removePrefix(" ")
                    val dataTrimmed = dataPart.trim()
                    if (dataTrimmed.isEmpty()) {
                        return null
                    }
                    if (dataLines.isNotEmpty()) {
                        val combined = (dataLines + dataPart).joinToString("\n")
                        val combinedElement = tryParseJsonElement(combined)
                        if (combinedElement != null) {
                            dataLines.clear()
                            return decodeMetricsElement(combinedElement, combined)
                        }
                        val singleElement = tryParseJsonElement(dataTrimmed)
                        if (singleElement != null) {
                            dataLines.clear()
                            return decodeMetricsElement(singleElement, dataTrimmed)
                        }
                        dataLines.add(dataPart)
                        return null
                    }

                    val parsed = tryParseJsonElement(dataTrimmed)
                    if (parsed != null) {
                        return decodeMetricsElement(parsed, dataTrimmed)
                    }
                    if (dataTrimmed.startsWith("{")) {
                        dataLines.add(dataPart)
                    } else {
                        logger.warn("Skipping malformed JSON in metrics stream: {}", line)
                    }
                    return null
                }

                dataLines.clear()
                val parsed = tryParseJsonElement(trimmed)
                if (parsed == null) {
                    logger.warn("Skipping malformed JSON in metrics stream: {}", line)
                    return null
                }
                return decodeMetricsElement(parsed, trimmed)
            }

            private fun flushDataLines(): SandboxMetrics? {
                if (dataLines.isEmpty()) {
                    return null
                }
                val payload = dataLines.joinToString("\n").trim()
                dataLines.clear()
                if (payload.isEmpty()) {
                    return null
                }
                val parsed = tryParseJsonElement(payload)
                if (parsed == null) {
                    logger.warn("Skipping malformed multiline JSON in metrics stream: {}", payload)
                    return null
                }
                return decodeMetricsElement(parsed, payload)
            }

            private fun tryParseJsonElement(payload: String): JsonElement? =
                try {
                    jsonParser.parseToJsonElement(payload)
                } catch (_: Exception) {
                    null
                }

            private fun decodeMetricsElement(
                element: JsonElement,
                rawPayload: String,
            ): SandboxMetrics? {
                val obj = element as? JsonObject
                if (obj == null) {
                    logger.warn("Skipping non-object JSON payload in metrics stream: {}", rawPayload)
                    return null
                }
                val errField = obj["error"]
                if (errField is JsonPrimitive && errField.content.isNotEmpty() && errField.isString) {
                    logger.warn("Metrics stream reported transient error: {}", errField.content)
                    return null
                }
                return try {
                    val apiMetrics = jsonParser.decodeFromJsonElement(ApiMetrics.serializer(), obj)
                    if (
                        !apiMetrics.cpuCount.isFinite() ||
                        !apiMetrics.cpuUsedPct.isFinite() ||
                        !apiMetrics.memTotalMib.isFinite() ||
                        !apiMetrics.memUsedMib.isFinite()
                    ) {
                        logger.warn("Skipping non-finite metrics payload: {}", rawPayload)
                        null
                    } else {
                        apiMetrics.toSandboxMetrics()
                    }
                } catch (e: Exception) {
                    logger.warn("Skipping invalid metrics payload: {}", rawPayload, e)
                    null
                }
            }
        }
    }

    override fun close() {
        if (!closed.compareAndSet(false, true)) {
            return
        }
        call.cancel()
        try {
            reader?.close()
        } catch (_: IOException) {
            // Ignore close errors
        }
        response.close()
    }
}
