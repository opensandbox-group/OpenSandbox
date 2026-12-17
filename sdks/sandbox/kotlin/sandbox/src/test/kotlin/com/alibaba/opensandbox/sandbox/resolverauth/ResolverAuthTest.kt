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

import com.nimbusds.jose.JOSEObjectType
import com.nimbusds.jose.JWSAlgorithm
import com.nimbusds.jose.JWSHeader
import com.nimbusds.jose.JWSObject
import com.nimbusds.jose.Payload
import com.nimbusds.jose.crypto.ECDSASigner
import com.nimbusds.jose.jwk.Curve
import com.nimbusds.jose.jwk.ECKey
import com.nimbusds.jose.jwk.KeyUse
import com.nimbusds.jose.jwk.gen.ECKeyGenerator
import com.nimbusds.jose.util.JSONObjectUtils
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.tls.HandshakeCertificates
import okhttp3.tls.HeldCertificate
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.net.InetAddress
import java.nio.charset.StandardCharsets
import java.nio.file.Files
import java.nio.file.Paths
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference

class ResolverAuthTest {
    private fun loadVectors(): Map<String, Any?> {
        val p =
            listOf(
                Paths.get("../../../../components/egress/pkg/credentialvault/testdata/resolver_auth_vectors.json"),
                Paths.get("../../../components/egress/pkg/credentialvault/testdata/resolver_auth_vectors.json"),
            ).map { it.toAbsolutePath().normalize() }.first { Files.exists(it) }
        return JSONObjectUtils.parse(String(Files.readAllBytes(p), StandardCharsets.UTF_8))
    }

    private fun generateP521Key(kid: String): ECKey =
        ECKeyGenerator(Curve.P_521).keyID(kid).algorithm(JWSAlgorithm.ES512).keyUse(KeyUse.SIGNATURE).generate()

    private fun mintEs512(
        key: ECKey,
        kid: String,
        aud: String,
        ts: Long,
    ): String {
        val header = JWSHeader.Builder(JWSAlgorithm.ES512).keyID(kid).type(JOSEObjectType.JWT).build()
        val claims =
            mapOf(
                "iss" to ResolverAuthVerifier.DEFAULT_ISSUER,
                "aud" to aud,
                "sub" to "sbx-1",
                "iat" to (ts - 10L),
                "exp" to (ts + 890L),
                "jti" to "n1",
            )
        return JWSObject(header, Payload(JSONObjectUtils.toJSONString(claims))).apply { sign(ECDSASigner(key)) }.serialize()
    }

    @Test
    @Suppress("UNCHECKED_CAST")
    fun `shared cross-language ES512 test vectors and precheck zero-HTTP`() {
        val v = loadVectors()
        val c = v["contract"] as Map<String, Any?>
        assertEquals(c["header"], ResolverAuthVerifier.CREDENTIAL_HEADER)
        assertEquals(c["issuer"], ResolverAuthVerifier.DEFAULT_ISSUER)
        assertEquals((c["ttl_max_seconds"] as Number).toLong(), ResolverAuthVerifier.TTL_MAX_SECONDS)
        assertEquals((c["leeway_seconds"] as Number).toLong(), ResolverAuthVerifier.LEEWAY_SECONDS)
        assertEquals((c["max_pool_name_length"] as Number).toInt(), ResolverAuthVerifier.MAX_POOL_NAME_LEN)
        assertEquals(900L, JWKSClient.DEFAULT_MAX_CACHE_AGE.seconds)

        for (tc in v["audience_cases"] as List<Map<String, Any?>>) {
            assertEquals(tc["expected"], ResolverAuthVerifier.canonicalResolverAudience(tc["endpoint"] as String))
        }
        for (bad in v["invalid_audience_cases"] as List<String>) {
            assertThrows(IllegalArgumentException::class.java) { ResolverAuthVerifier.canonicalResolverAudience(bad) }
        }
        val kidCases = v["kid_cases"] as Map<String, List<String>>
        kidCases["valid"]!!.forEach { assertTrue(ResolverAuthVerifier.isValidKid(it), it) }
        kidCases["invalid"]!!.forEach { assertFalse(ResolverAuthVerifier.isValidKid(it), it) }

        val keys = v["keys"] as Map<String, Map<String, Any?>>
        for (pv in v["positive_vectors"] as List<Map<String, Any?>>) {
            val cfg =
                VerifierConfig(
                    jwksBase = "https://s/v1/credential-vault",
                    expectedIssuer = pv["expected_issuer"] as String,
                    expectedAudience = pv["expected_aud"] as String,
                    allowedPools = (pv["allowed_pools"] as? List<String>)?.toSet(),
                )
            val sub =
                ResolverAuthVerifier.verifyCredential(
                    pv["credential"] as String,
                    keys[pv["kid"] as String],
                    pv["document_subject"] as String,
                    cfg,
                    (pv["now"] as Number).toLong(),
                )
            assertEquals(pv["document_subject"], sub, pv["name"] as String)
        }

        for (nv in v["negative_vectors"] as List<Map<String, Any?>>) {
            val cfg =
                VerifierConfig(
                    jwksBase = "https://s/v1/credential-vault",
                    expectedIssuer = nv["expected_issuer"] as String,
                    expectedAudience = nv["expected_aud"] as String,
                    allowedPools = (nv["allowed_pools"] as? List<String>)?.toSet(),
                )
            val jwk = (nv["override_jwk"] as? Map<String, Any?>) ?: keys[nv["kid"] as? String]
            val exc =
                assertThrows(VerifyException::class.java, {
                    ResolverAuthVerifier.verifyCredential(
                        nv["credential"] as String,
                        jwk,
                        nv["document_subject"] as String,
                        cfg,
                        (nv["now"] as Number).toLong(),
                    )
                }, nv["name"] as String)
            assertEquals(nv["expected_error"], exc.code, nv["name"] as String)

            if (nv["precheck"] == true) {
                CredentialVaultCallerAuth.builder()
                    .jwksBase(cfg.jwksBase)
                    .expectedIssuer(cfg.expectedIssuer)
                    .expectedAudience(cfg.expectedAudience)
                    .allowedPools(cfg.allowedPools)
                    .transport { _, _ -> throw AssertionError("precheck ${nv["name"]} triggered HTTP fetch") }
                    .build()
                    .use { auth ->
                        val pe =
                            assertThrows(VerifyException::class.java) {
                                auth.verifyCaller(
                                    nv["credential"] as String,
                                    nv["document_subject"] as String,
                                    (nv["now"] as Number).toLong(),
                                )
                            }
                        assertEquals(nv["expected_error"], pe.code)
                    }
            }
        }
    }

    @Test
    fun `jwks client lifecycle 15m refresh 404 503 singleflight and concurrency cap`() {
        val kid = "sbx.default.sbx-1.a1b2c3d4e5f6"
        val key = generateP521Key(kid)
        val aud = ResolverAuthVerifier.canonicalResolverAudience("https://resolver.internal:443/")
        val nowSec = AtomicLong(1790000100L)
        val mode = AtomicReference("ok")

        CredentialVaultCallerAuth.builder()
            .jwksBase("https://server.internal/v1/credential-vault")
            .expectedAudience(aud)
            .nowMillis { nowSec.get() * 1000L }
            .transport { _, _ ->
                when (mode.get()) {
                    "ok" -> JWKSTransportResponse(200, """{"keys":[${key.toPublicJWK().toJSONString()}]}""".toByteArray())
                    "404" -> JWKSTransportResponse(404, "{}".toByteArray())
                    else -> JWKSTransportResponse(503, "{}".toByteArray())
                }
            }
            .build()
            .use { auth ->
                assertEquals("sbx-1", auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1"))
                assertEquals(1, auth.jwksFetchCount)

                mode.set("503")
                nowSec.addAndGet(899L)
                assertEquals("sbx-1", auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1"))
                assertEquals(1, auth.jwksFetchCount)

                nowSec.addAndGet(2L)
                val err503 =
                    assertThrows(VerifyException::class.java) {
                        auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1")
                    }
                assertEquals(ResolverAuthVerifier.ERR_UNKNOWN_KID, err503.code)
                mode.set("ok")
                assertEquals("sbx-1", auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1"))
                assertEquals(3, auth.jwksFetchCount)

                mode.set("404")
                nowSec.addAndGet(901L)
                assertThrows(VerifyException::class.java) {
                    auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1")
                }
                assertThrows(VerifyException::class.java) {
                    auth.verifyCaller(mintEs512(key, kid, aud, nowSec.get()), "sbx-1")
                }
                assertEquals(4, auth.jwksFetchCount)
            }

        // Singleflight + concurrency cap.
        val keysByKid = listOf("pool.p1.v1", "pool.p2.v1", "pool.p3.v1").associateWith { generateP521Key(it) }
        val active = AtomicInteger(0)
        val maxObserved = AtomicInteger(0)
        val gate = CountDownLatch(1)
        CredentialVaultCallerAuth.builder()
            .jwksBase("https://server.internal/v1/credential-vault")
            .expectedAudience(aud)
            .maxConcurrentFetches(2)
            .nowMillis { nowSec.get() * 1000L }
            .transport { url, _ ->
                maxObserved.accumulateAndGet(active.incrementAndGet(), Math::max)
                gate.await(5, TimeUnit.SECONDS)
                active.decrementAndGet()
                val k = url.substringAfterLast('/')
                val pub = keysByKid.getValue(k).toPublicJWK().toJSONString()
                JWKSTransportResponse(200, """{"keys":[$pub]}""".toByteArray())
            }
            .build()
            .use { conc ->
                val kids = listOf("pool.p1.v1", "pool.p1.v1", "pool.p1.v1", "pool.p2.v1", "pool.p3.v1")
                val pool = Executors.newFixedThreadPool(kids.size)
                try {
                    val futures =
                        kids.map { k ->
                            val tok = mintEs512(keysByKid.getValue(k), k, aud, nowSec.get())
                            pool.submit<String> { conc.verifyCaller(tok, "sbx-1") }
                        }
                    Thread.sleep(80)
                    gate.countDown()
                    assertEquals(List(kids.size) { "sbx-1" }, futures.map { it.get(5, TimeUnit.SECONDS) })
                    assertTrue(maxObserved.get() <= 2)
                    assertEquals(3, conc.jwksFetchCount)
                } finally {
                    pool.shutdownNow()
                }
            }

        // Singleflight shares transient 5xx failure across concurrent waiters without serial retries.
        val errGate = CountDownLatch(1)
        val errKey = generateP521Key("pool.err.v1")
        CredentialVaultCallerAuth.builder()
            .jwksBase("https://server.internal/v1/credential-vault")
            .expectedAudience(aud)
            .nowMillis { nowSec.get() * 1000L }
            .transport { _, _ ->
                errGate.await(5, TimeUnit.SECONDS)
                JWKSTransportResponse(503, "{}".toByteArray())
            }
            .build()
            .use { errAuth ->
                val tok = mintEs512(errKey, "pool.err.v1", aud, nowSec.get())
                val pool = Executors.newFixedThreadPool(4)
                try {
                    val futures =
                        List(4) {
                            pool.submit {
                                assertThrows(VerifyException::class.java) { errAuth.verifyCaller(tok, "sbx-1") }
                            }
                        }
                    Thread.sleep(60)
                    errGate.countDown()
                    futures.forEach { it.get(5, TimeUnit.SECONDS) }
                    assertEquals(1, errAuth.jwksFetchCount)
                } finally {
                    pool.shutdownNow()
                }
            }
    }

    @Test
    fun `jwks client real https with okhttp-tls ca pinning and no redirects`() {
        assertThrows(IllegalArgumentException::class.java) {
            CredentialVaultCallerAuth.builder().jwksBase("http://s").expectedAudience("credential-resolver@https://r").build()
        }
        assertThrows(IllegalArgumentException::class.java) {
            CredentialVaultCallerAuth.builder()
                .jwksBase("https://s")
                .expectedAudience("credential-resolver@https://r")
                .caCertPem("not-a-pem-cert")
                .build()
        }
        val localhost = InetAddress.getByName("127.0.0.1").canonicalHostName
        val serverCert =
            HeldCertificate.Builder()
                .addSubjectAlternativeName("localhost")
                .addSubjectAlternativeName(localhost)
                .build()
        val serverHandshakes = HandshakeCertificates.Builder().heldCertificate(serverCert).build()

        val kid = "pool.team.a.v1"
        val key = generateP521Key(kid)
        val aud = ResolverAuthVerifier.canonicalResolverAudience("https://resolver.internal")
        val nowSec = 1790000100L
        val jwksBody = """{"keys":[${key.toPublicJWK().toJSONString()}]}"""

        val server = MockWebServer()
        server.useHttps(serverHandshakes.sslSocketFactory(), false)
        server.dispatcher =
            object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse =
                    when (request.path) {
                        "/v1/credential-vault/jwks/$kid" -> MockResponse().setResponseCode(200).setBody(jwksBody)
                        "/v1/credential-vault/jwks/pool.redir.v1" ->
                            MockResponse()
                                .setResponseCode(302)
                                .addHeader("Location", "/v1/credential-vault/jwks/$kid")
                        else -> MockResponse().setResponseCode(404).setBody("{}")
                    }
            }
        server.start()
        try {
            val base = "https://localhost:${server.port}/v1/credential-vault"
            val tok = mintEs512(key, kid, aud, nowSec)

            CredentialVaultCallerAuth.builder()
                .jwksBase(base)
                .expectedAudience(aud)
                .nowMillis { nowSec * 1000L }
                .build()
                .use { untrusted ->
                    assertThrows(VerifyException::class.java) { untrusted.verifyCaller(tok, "sbx-1") }
                }
            CredentialVaultCallerAuth.builder()
                .jwksBase(base)
                .expectedAudience(aud)
                .caCertPem(serverCert.certificatePem())
                .nowMillis { nowSec * 1000L }
                .build()
                .use { pinned ->
                    assertEquals("sbx-1", pinned.verifyCaller(tok, "sbx-1"))
                    assertThrows(VerifyException::class.java) {
                        pinned.verifyCaller(mintEs512(key, "pool.redir.v1", aud, nowSec), "sbx-1")
                    }
                }
        } finally {
            server.shutdown()
        }
    }
}
