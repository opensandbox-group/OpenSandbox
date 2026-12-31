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
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import com.alibaba.opensandbox.sandbox.isAuthRejection
import com.alibaba.opensandbox.sandbox.transport.RequestDeadline
import okhttp3.Interceptor
import okhttp3.Response
import org.slf4j.LoggerFactory
import java.time.Duration
import java.util.concurrent.TimeUnit

/**
 * Implementation of [Health] that adapts OpenAPI-generated [HealthApi].
 */
internal class HealthAdapter(
    private val httpClientProvider: HttpClientProvider,
    private val execdEndpoint: SandboxEndpoint,
    internal val pingTimeout: Duration = HEALTH_PING_TIMEOUT,
) : Health {
    private val logger = LoggerFactory.getLogger(HealthAdapter::class.java)
    private val execdBaseUrl = httpClientProvider.config.resolveEndpointBaseUrl(execdEndpoint.endpoint)
    private val client =
        (
            if (httpClientProvider.config.singleAttemptHealthChecks) {
                httpClientProvider.singleAttemptClient
            } else {
                httpClientProvider.httpClient
            }
        ).newBuilder().addInterceptor { chain ->
            val builder = chain.request().newBuilder()
            execdEndpoint.headers.forEach { (key, value) -> builder.header(key, value) }
            chain.proceed(builder.build())
        }.addInterceptor(TimeoutCapInterceptor(pingTimeout)).build()
    private val defaultHealthApi = HealthApi(execdBaseUrl, client)

    override fun ping(sandboxId: String): Boolean {
        logger.debug("Checking health for sandbox: {}", sandboxId)

        return try {
            RequestDeadline.execute(client) { boundedClient ->
                val api = if (boundedClient === client) defaultHealthApi else HealthApi(execdBaseUrl, boundedClient)
                api.ping()
            }
            logger.debug("Health check successful for sandbox {}", sandboxId)
            true
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
            throw e
        } catch (e: Exception) {
            logger.debug("Health check failed for sandbox: {}", sandboxId, e)
            val error = e.toSandboxException()
            if (error.isAuthRejection()) throw error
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
 * Caps the connect, read and write timeouts of each attempt at [cap], keeping any that are
 * already shorter. Added after the client's own interceptors, it runs inside the retry
 * interceptor, so a longer per-attempt timeout from the retry policy is capped as well.
 */
private class TimeoutCapInterceptor(cap: Duration) : Interceptor {
    // OkHttp reads a zero timeout as "no timeout", so a cap that rounds down to zero is rejected.
    private val capMillis =
        Math.toIntExact(cap.toMillis()).also { require(it > 0) { "Timeout cap must be at least 1ms, got $cap" } }

    override fun intercept(chain: Interceptor.Chain): Response =
        chain
            .withConnectTimeout(minOf(chain.connectTimeoutMillis(), capMillis), TimeUnit.MILLISECONDS)
            .withReadTimeout(minOf(chain.readTimeoutMillis(), capMillis), TimeUnit.MILLISECONDS)
            .withWriteTimeout(minOf(chain.writeTimeoutMillis(), capMillis), TimeUnit.MILLISECONDS)
            .proceed(chain.request())
}
