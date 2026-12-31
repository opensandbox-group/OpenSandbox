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

package com.alibaba.opensandbox.sandbox.resolverauth

import com.github.benmanes.caffeine.cache.Cache
import com.github.benmanes.caffeine.cache.Caffeine
import com.github.benmanes.caffeine.cache.Ticker
import com.nimbusds.jose.jwk.Curve
import com.nimbusds.jose.jwk.ECKey
import com.nimbusds.jose.jwk.JWKSet
import com.nimbusds.jose.util.JSONObjectUtils
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.tls.HandshakeCertificates
import okhttp3.tls.decodeCertificatePem
import java.io.ByteArrayOutputStream
import java.nio.charset.StandardCharsets
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.util.concurrent.CompletableFuture
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.ExecutionException
import java.util.concurrent.Semaphore
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.function.LongSupplier
import javax.net.ssl.SSLContext
import javax.net.ssl.X509TrustManager

class JWKSTransportResponse(
    val status: Int,
    val body: ByteArray,
)

fun interface JWKSTransport {
    fun fetch(
        url: String,
        timeout: Duration,
    ): JWKSTransportResponse
}

class JWKSFetchException
    @JvmOverloads
    constructor(
        message: String,
        cause: Throwable? = null,
    ) : RuntimeException(message, cause)

/**
 * Bounded-caching RFC 7517 JWKS client backed by Caffeine, Nimbus JWKSet, and OkHttp TLS.
 */
class JWKSClient
    @JvmOverloads
    constructor(
        val config: VerifierConfig,
        transport: JWKSTransport? = null,
        caCertPem: String? = null,
        caCertFile: Path? = null,
        trustManager: X509TrustManager? = null,
        private val nowMillis: LongSupplier = LongSupplier { System.currentTimeMillis() },
        val maxCacheAge: Duration = DEFAULT_MAX_CACHE_AGE,
        val negativeTtl: Duration = DEFAULT_NEGATIVE_TTL,
        val fetchTimeout: Duration = DEFAULT_FETCH_TIMEOUT,
        val cacheCap: Int = DEFAULT_CACHE_CAP,
        maxConcurrentFetches: Int = DEFAULT_MAX_CONCURRENT_FETCHES,
    ) : AutoCloseable {
        private val ownedHttpClient: OkHttpClient?
        private val activeTransport: JWKSTransport
        private val keys: Cache<String, Map<String, Any?>>
        private val misses: Cache<String, Boolean>
        private val inflight = ConcurrentHashMap<String, CompletableFuture<Map<String, Any?>?>>()
        private val fetchSemaphore: Semaphore
        private val totalFetches = AtomicInteger(0)

        init {
            require(config.jwksBase.startsWith("https://")) {
                "jwksBase must be an https:// URL; TLS verification is never disabled"
            }
            require(cacheCap >= 1 && maxConcurrentFetches >= 1) { "cacheCap and maxConcurrentFetches must be >= 1" }
            require(!maxCacheAge.isNegative && !negativeTtl.isNegative && !fetchTimeout.isNegative && !fetchTimeout.isZero) {
                "invalid cache or timeout duration"
            }

            // Caffeine handles bounded eviction and TTL expiry using the injectable Ticker.
            val ticker = Ticker { TimeUnit.MILLISECONDS.toNanos(nowMillis.asLong) }
            keys =
                Caffeine.newBuilder()
                    .maximumSize(cacheCap.toLong())
                    .expireAfterWrite(maxCacheAge.toMillis(), TimeUnit.MILLISECONDS)
                    .ticker(ticker)
                    .build()
            misses =
                Caffeine.newBuilder()
                    .maximumSize(cacheCap.toLong())
                    .expireAfterWrite(negativeTtl.toMillis(), TimeUnit.MILLISECONDS)
                    .ticker(ticker)
                    .build()
            fetchSemaphore = Semaphore(maxConcurrentFetches)

            if (transport != null) {
                ownedHttpClient = null
                activeTransport = transport
            } else {
                ownedHttpClient = buildVerifiedOkHttpClient(caCertPem, caCertFile, trustManager, fetchTimeout)
                activeTransport = JWKSTransport { url, _ -> executeGet(ownedHttpClient, url) }
            }
        }

        val fetchCount: Int
            get() = totalFetches.get()

        override fun close() {
            ownedHttpClient?.let {
                it.dispatcher.executorService.shutdown()
                it.connectionPool.evictAll()
            }
        }

        @JvmOverloads
        fun verify(
            credential: String,
            documentSubject: String,
            nowEpochSeconds: Long? = null,
        ): String {
            val precheck = ResolverAuthVerifier.precheckCredentialHeader(credential, documentSubject, config)
            val jwk =
                try {
                    keyForKid(precheck.parsedKid.raw)
                } catch (exc: VerifyException) {
                    throw exc
                } catch (exc: JWKSFetchException) {
                    throw VerifyException(ResolverAuthVerifier.ERR_UNKNOWN_KID, exc.message ?: "JWKS fetch failed", exc)
                }
            val nowSec = nowEpochSeconds ?: (nowMillis.asLong / 1000L)
            return ResolverAuthVerifier.verifyCredential(credential, jwk, documentSubject, config, nowSec)
        }

        private fun keyForKid(kid: String): Map<String, Any?>? {
            if (!ResolverAuthVerifier.isValidKid(kid)) {
                throw VerifyException(ResolverAuthVerifier.ERR_KID_GRAMMAR, "kid does not match grammar")
            }
            keys.getIfPresent(kid)?.let { return it }
            if (misses.getIfPresent(kid) == true) return null

            val candidate = CompletableFuture<Map<String, Any?>?>()
            val existing = inflight.putIfAbsent(kid, candidate)
            if (existing != null) {
                return awaitFlight(existing)
            }

            // Singleflight leader: share both success and transient failure across concurrent waiters.
            try {
                keys.getIfPresent(kid)?.let { cached ->
                    inflight.remove(kid, candidate)
                    candidate.complete(cached)
                    return cached
                }
                if (misses.getIfPresent(kid) == true) {
                    inflight.remove(kid, candidate)
                    candidate.complete(null)
                    return null
                }

                val result = fetchKey(kid)
                inflight.remove(kid, candidate)
                candidate.complete(result)
                return result
            } catch (exc: Throwable) {
                inflight.remove(kid, candidate)
                candidate.completeExceptionally(exc)
                throw exc
            }
        }

        private fun awaitFlight(flight: CompletableFuture<Map<String, Any?>?>): Map<String, Any?>? =
            try {
                flight.get()
            } catch (exc: InterruptedException) {
                Thread.currentThread().interrupt()
                throw JWKSFetchException("JWKS fetch interrupted", exc)
            } catch (exc: ExecutionException) {
                when (val cause = exc.cause) {
                    is VerifyException -> throw cause
                    is JWKSFetchException -> throw cause
                    else -> throw JWKSFetchException("JWKS fetch failed: ${cause?.message}", cause)
                }
            }

        private fun fetchKey(kid: String): Map<String, Any?>? {
            val acquired =
                try {
                    fetchSemaphore.tryAcquire(fetchTimeout.toMillis(), TimeUnit.MILLISECONDS)
                } catch (exc: InterruptedException) {
                    Thread.currentThread().interrupt()
                    throw JWKSFetchException("JWKS fetch interrupted", exc)
                }
            if (!acquired) throw JWKSFetchException("JWKS fetch concurrency budget exhausted")

            val response =
                try {
                    activeTransport.fetch("${config.jwksBase.trimEnd('/')}/jwks/$kid", fetchTimeout)
                } catch (exc: JWKSFetchException) {
                    totalFetches.incrementAndGet()
                    throw exc
                } catch (exc: Exception) {
                    totalFetches.incrementAndGet()
                    throw JWKSFetchException("JWKS fetch failed: ${exc.message}", exc)
                } finally {
                    fetchSemaphore.release()
                }

            totalFetches.incrementAndGet()
            return when (response.status) {
                200 -> {
                    val jwk = parseJwks(response.body, kid)
                    keys.put(kid, jwk)
                    misses.invalidate(kid)
                    jwk
                }
                404 -> {
                    misses.put(kid, true)
                    keys.invalidate(kid)
                    null
                }
                else -> throw JWKSFetchException("JWKS fetch returned HTTP ${response.status}")
            }
        }

        private fun parseJwks(
            body: ByteArray,
            kid: String,
        ): Map<String, Any?> {
            val rawStr = String(body, StandardCharsets.UTF_8)
            val jwkSet =
                try {
                    JWKSet.parse(rawStr)
                } catch (exc: Exception) {
                    throw JWKSFetchException("JWKS response is not a valid RFC 7517 JWKSet", exc)
                }
            val matches = jwkSet.keys.filter { it.keyID == kid }
            if (matches.size != 1) {
                throw JWKSFetchException("JWKS response must contain exactly one key matching kid '$kid'")
            }
            val ecKey = matches[0] as? ECKey
            if (ecKey == null || ecKey.isPrivate || ecKey.curve != Curve.P_521) {
                throw JWKSFetchException("JWKS entry is not a public EC P-521 JWK")
            }
            val rawRoot = JSONObjectUtils.parse(rawStr)

            @Suppress("UNCHECKED_CAST")
            val rawEntry =
                (rawRoot["keys"] as List<Map<String, Any?>>).first { it["kid"] == kid }
            if (rawEntry.containsKey("d")) {
                throw JWKSFetchException("JWKS entry must not carry private coordinate d")
            }
            return rawEntry
        }

        companion object {
            @JvmField
            val DEFAULT_MAX_CACHE_AGE: Duration = Duration.ofMinutes(15)

            @JvmField
            val DEFAULT_NEGATIVE_TTL: Duration = Duration.ofMinutes(5)

            @JvmField
            val DEFAULT_FETCH_TIMEOUT: Duration = Duration.ofSeconds(5)

            const val DEFAULT_CACHE_CAP: Int = 4096
            const val DEFAULT_MAX_CONCURRENT_FETCHES: Int = 16
            private const val MAX_JWKS_RESPONSE_BYTES = 1024 * 1024

            private fun buildVerifiedOkHttpClient(
                caCertPem: String?,
                caCertFile: Path?,
                trustManager: X509TrustManager?,
                fetchTimeout: Duration,
            ): OkHttpClient {
                val builder =
                    OkHttpClient.Builder()
                        .followRedirects(false)
                        .followSslRedirects(false)
                        .callTimeout(fetchTimeout)
                        .connectTimeout(fetchTimeout)
                        .readTimeout(fetchTimeout)
                if (trustManager != null) {
                    val ssl = SSLContext.getInstance("TLS").apply { init(null, arrayOf(trustManager), null) }
                    builder.sslSocketFactory(ssl.socketFactory, trustManager)
                } else if (!caCertPem.isNullOrBlank() || caCertFile != null) {
                    val combinedPem =
                        buildString {
                            if (!caCertPem.isNullOrBlank()) append(caCertPem).append('\n')
                            if (caCertFile != null) append(String(Files.readAllBytes(caCertFile), StandardCharsets.UTF_8))
                        }
                    val hcBuilder = HandshakeCertificates.Builder()
                    val blocks =
                        Regex("-----BEGIN CERTIFICATE-----[\\s\\S]+?-----END CERTIFICATE-----")
                            .findAll(combinedPem)
                            .toList()
                    if (blocks.isEmpty()) {
                        throw IllegalArgumentException("No X.509 certificates found in supplied CA PEM")
                    }
                    blocks.forEach { hcBuilder.addTrustedCertificate(it.value.decodeCertificatePem()) }
                    val certs = hcBuilder.build()
                    builder.sslSocketFactory(certs.sslSocketFactory(), certs.trustManager)
                }
                return builder.build()
            }

            private fun executeGet(
                client: OkHttpClient,
                url: String,
            ): JWKSTransportResponse {
                client.newCall(Request.Builder().url(url).get().build()).execute().use { resp ->
                    val out = ByteArrayOutputStream()
                    resp.body?.byteStream()?.use { input ->
                        val buf = ByteArray(8192)
                        var total = 0
                        while (true) {
                            val n = input.read(buf)
                            if (n < 0) break
                            total += n
                            if (total > MAX_JWKS_RESPONSE_BYTES) {
                                throw JWKSFetchException("JWKS response exceeded maximum allowed size")
                            }
                            out.write(buf, 0, n)
                        }
                    }
                    return JWKSTransportResponse(resp.code, out.toByteArray())
                }
            }
        }
    }

/** Primary resolver entry point for verifying OpenSandbox-Egress-Credential ES512 JWTs (OSEP-0025). */
class CredentialVaultCallerAuth private constructor(
    val config: VerifierConfig,
    private val client: JWKSClient,
) : AutoCloseable {
    val jwksFetchCount: Int
        get() = client.fetchCount

    @JvmOverloads
    fun verifyCaller(
        credential: String,
        documentSubject: String,
        nowEpochSeconds: Long? = null,
    ): String = client.verify(credential, documentSubject, nowEpochSeconds)

    override fun close() = client.close()

    class Builder {
        private var jwksBase: String? = null
        private var expectedAudience: String? = null
        private var expectedIssuer: String = ResolverAuthVerifier.DEFAULT_ISSUER
        private var allowedPools: Set<String>? = null
        private var allowedAlgs: Set<String> = ResolverAuthVerifier.DEFAULT_ALLOWED_ALGS
        private var caCertPem: String? = null
        private var caCertFile: Path? = null
        private var trustManager: X509TrustManager? = null
        private var transport: JWKSTransport? = null
        private var nowMillis: LongSupplier = LongSupplier { System.currentTimeMillis() }
        private var maxCacheAge: Duration = JWKSClient.DEFAULT_MAX_CACHE_AGE
        private var negativeTtl: Duration = JWKSClient.DEFAULT_NEGATIVE_TTL
        private var fetchTimeout: Duration = JWKSClient.DEFAULT_FETCH_TIMEOUT
        private var cacheCap: Int = JWKSClient.DEFAULT_CACHE_CAP
        private var maxConcurrentFetches: Int = JWKSClient.DEFAULT_MAX_CONCURRENT_FETCHES

        fun jwksBase(v: String): Builder = apply { jwksBase = v }

        fun expectedAudience(v: String): Builder = apply { expectedAudience = v }

        fun expectedIssuer(v: String): Builder = apply { expectedIssuer = v }

        fun allowedPools(v: Collection<String>?): Builder = apply { allowedPools = v?.toSet() }

        fun allowedAlgs(v: Collection<String>): Builder = apply { allowedAlgs = v.toSet() }

        fun caCertPem(v: String?): Builder = apply { caCertPem = v }

        fun caCertFile(v: Path?): Builder = apply { caCertFile = v }

        fun trustManager(v: X509TrustManager?): Builder = apply { trustManager = v }

        fun transport(v: JWKSTransport?): Builder = apply { transport = v }

        fun nowMillis(v: LongSupplier): Builder = apply { nowMillis = v }

        fun maxCacheAge(v: Duration): Builder = apply { maxCacheAge = v }

        fun negativeTtl(v: Duration): Builder = apply { negativeTtl = v }

        fun fetchTimeout(v: Duration): Builder = apply { fetchTimeout = v }

        fun cacheCap(v: Int): Builder = apply { cacheCap = v }

        fun maxConcurrentFetches(v: Int): Builder = apply { maxConcurrentFetches = v }

        fun build(): CredentialVaultCallerAuth {
            val base = requireNotNull(jwksBase) { "jwksBase is required" }
            val aud = expectedAudience?.takeIf { it.isNotEmpty() } ?: throw IllegalArgumentException("expectedAudience is required")
            val cfg = VerifierConfig(base, expectedIssuer, aud, allowedPools, allowedAlgs)
            val jwks =
                JWKSClient(
                    config = cfg,
                    transport = transport,
                    caCertPem = caCertPem,
                    caCertFile = caCertFile,
                    trustManager = trustManager,
                    nowMillis = nowMillis,
                    maxCacheAge = maxCacheAge,
                    negativeTtl = negativeTtl,
                    fetchTimeout = fetchTimeout,
                    cacheCap = cacheCap,
                    maxConcurrentFetches = maxConcurrentFetches,
                )
            return CredentialVaultCallerAuth(cfg, jwks)
        }
    }

    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }
}
