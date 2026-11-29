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
import com.alibaba.opensandbox.sandbox.api.execd.HealthApi
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.Health
import com.alibaba.opensandbox.sandbox.transport.RequestDeadline
import okhttp3.OkHttpClient
import org.slf4j.LoggerFactory
import java.time.Duration
import java.util.concurrent.TimeUnit

/**
 * Implementation of [Health] that adapts OpenAPI-generated [HealthApi].
 */
internal class HealthAdapter(
    private val httpClientProvider: HttpClientProvider,
    private val execdEndpoint: SandboxEndpoint,
    pingTimeout: Duration = HEALTH_PING_TIMEOUT,
) : Health {
    private val logger = LoggerFactory.getLogger(HealthAdapter::class.java)
    internal val client =
        (
            if (httpClientProvider.config.singleAttemptHealthChecks) {
                httpClientProvider.singleAttemptClient
            } else {
                httpClientProvider.httpClient
            }
        ).newBuilderWithTimeoutCap(pingTimeout).addInterceptor { chain ->
            val builder = chain.request().newBuilder()
            execdEndpoint.headers.forEach { (key, value) -> builder.header(key, value) }
            chain.proceed(builder.build())
        }.build()

    override fun ping(sandboxId: String): Boolean {
        logger.debug("Checking health for sandbox: {}", sandboxId)

        return try {
            RequestDeadline.execute(client) { boundedClient ->
                HealthApi("${httpClientProvider.config.protocol}://${execdEndpoint.endpoint}", boundedClient).ping()
            }
            logger.debug("Health check successful for sandbox {}", sandboxId)
            true
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
            throw e
        } catch (e: Exception) {
            logger.debug("Health check failed for sandbox: {}", sandboxId, e)
            false
        }
    }

    internal companion object {
        /**
         * Caps each ping so a health connection that is accepted but never answered cannot use
         * up the whole readiness budget. The request timeout still applies, so the shorter of
         * the two ends a stalled ping.
         */
        val HEALTH_PING_TIMEOUT: Duration = Duration.ofSeconds(5)
    }
}

/**
 * Returns a builder whose connect, read and write timeouts are at most [cap], keeping any that
 * are already shorter. The call timeout and interceptors are left as they are.
 */
private fun OkHttpClient.newBuilderWithTimeoutCap(cap: Duration): OkHttpClient.Builder {
    fun capped(timeoutMillis: Int): Long = minOf(timeoutMillis.toLong(), cap.toMillis())

    return newBuilder()
        .connectTimeout(capped(connectTimeoutMillis), TimeUnit.MILLISECONDS)
        .readTimeout(capped(readTimeoutMillis), TimeUnit.MILLISECONDS)
        .writeTimeout(capped(writeTimeoutMillis), TimeUnit.MILLISECONDS)
}
