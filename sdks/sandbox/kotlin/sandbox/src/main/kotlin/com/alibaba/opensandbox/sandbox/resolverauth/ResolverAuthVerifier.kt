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

import com.nimbusds.jose.JWSAlgorithm
import com.nimbusds.jose.crypto.ECDSAVerifier
import com.nimbusds.jose.jwk.Curve
import com.nimbusds.jose.jwk.ECKey
import com.nimbusds.jose.util.JSONObjectUtils
import com.nimbusds.jwt.SignedJWT
import java.net.URI
import java.util.Collections
import java.util.Locale

/** Caller credential verification failure; map every [VerifyException] to HTTP 401. */
class VerifyException
    @JvmOverloads
    constructor(
        val code: String,
        val detail: String = "",
        cause: Throwable? = null,
    ) : RuntimeException(if (detail.isNotEmpty()) "$code: $detail" else code, cause)

sealed class ParsedKid {
    abstract val raw: String
}

data class ParsedSidecarKid(
    override val raw: String,
    val scope: String,
    val sandboxId: String,
    val incarnation: String,
) : ParsedKid()

data class ParsedPoolKid(
    override val raw: String,
    val pool: String,
    val version: String,
) : ParsedKid()

data class PrecheckResult(
    val alg: String,
    val parsedKid: ParsedKid,
)

data class VerifierConfig
    @JvmOverloads
    constructor(
        val jwksBase: String,
        val expectedIssuer: String = ResolverAuthVerifier.DEFAULT_ISSUER,
        val expectedAudience: String = "",
        val allowedPools: Set<String>? = null,
        val allowedAlgs: Set<String> = ResolverAuthVerifier.DEFAULT_ALLOWED_ALGS,
    ) {
        init {
            require(allowedAlgs.isNotEmpty() && ResolverAuthVerifier.SUPPORTED_ALGS.containsAll(allowedAlgs)) {
                "allowedAlgs must be a non-empty subset of ${ResolverAuthVerifier.SUPPORTED_ALGS.sorted()}"
            }
        }
    }

/**
 * Offline ES512 verification of OpenSandbox egress caller credentials (OSEP-0025),
 * delegating JWS/JWT/JWK parsing and RFC 7518 132-byte P1363 verification to Nimbus JOSE+JWT.
 */
object ResolverAuthVerifier {
    const val CREDENTIAL_HEADER: String = "OpenSandbox-Egress-Credential"
    const val DEFAULT_ISSUER: String = "opensandbox"
    const val TYP: String = "JWT"
    const val LEEWAY_SECONDS: Long = 30L
    const val TTL_MAX_SECONDS: Long = 900L
    const val MAX_POOL_NAME_LEN: Int = 253

    const val ERR_ALG_PINNED: String = "alg_pinned"
    const val ERR_TYP_INVALID: String = "typ_invalid"
    const val ERR_KID_MISSING: String = "kid_missing"
    const val ERR_KID_GRAMMAR: String = "kid_grammar"
    const val ERR_HEADER_PARAMETER: String = "header_parameter"
    const val ERR_AUDIENCE: String = "audience"
    const val ERR_KID_SCOPE_MISMATCH: String = "kid_scope_mismatch"
    const val ERR_POOL_NOT_ALLOWED: String = "pool_not_allowed"
    const val ERR_UNKNOWN_KID: String = "unknown_kid"
    const val ERR_ISSUER: String = "issuer"
    const val ERR_SIGNATURE: String = "signature"
    const val ERR_WINDOW: String = "window"
    const val ERR_EXPIRED: String = "expired"
    const val ERR_IAT_FUTURE: String = "iat_future"
    const val ERR_JTI_MISSING: String = "jti_missing"
    const val ERR_SUBJECT_MISMATCH: String = "subject_mismatch"

    @JvmField
    val SUPPORTED_ALGS: Set<String> = Collections.unmodifiableSet(setOf("ES512"))

    @JvmField
    val DEFAULT_ALLOWED_ALGS: Set<String> = Collections.unmodifiableSet(setOf("ES512"))

    private val ALLOWED_HEADER_PARAMS: Set<String> = setOf("alg", "kid", "typ")
    private val LOOPBACK_HOSTS: Set<String> = setOf("localhost", "127.0.0.1", "::1")
    private val SIDECAR_KID_RE = Regex("^sbx\\.([a-z0-9-]+)\\.([a-z0-9-]+)\\.([a-z0-9]{8,16})$")
    private val POOL_KID_RE =
        Regex("^pool\\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\\.v([1-9][0-9]*)$")

    @JvmStatic
    fun parseKid(kid: String?): ParsedKid? {
        if (kid == null) return null
        if (kid.startsWith("sbx.")) {
            SIDECAR_KID_RE.matchEntire(kid)?.let { m ->
                return ParsedSidecarKid(kid, m.groupValues[1], m.groupValues[2], m.groupValues[3])
            }
            return null
        }
        if (kid.startsWith("pool.")) {
            // Bound <pool> length before running Java's recursive regex to prevent StackOverflowError.
            val vIdx = kid.lastIndexOf(".v")
            if (vIdx <= 5 || vIdx - 5 > MAX_POOL_NAME_LEN) return null
            POOL_KID_RE.matchEntire(kid)?.let { m ->
                val pool = m.groupValues[1]
                if (pool.length <= MAX_POOL_NAME_LEN) {
                    return ParsedPoolKid(kid, pool, "v${m.groupValues[2]}")
                }
            }
        }
        return null
    }

    @JvmStatic
    fun isValidKid(kid: String?): Boolean = parseKid(kid) != null

    @JvmStatic
    fun canonicalResolverAudience(endpoint: String): String {
        val trimmed = endpoint.trim()
        if (trimmed.contains('?') || trimmed.contains('#')) {
            throw IllegalArgumentException("Resolver endpoint must not carry query or fragment")
        }
        val schemeSep = trimmed.indexOf("://")
        if (schemeSep <= 0) throw IllegalArgumentException("Unsupported resolver endpoint: $endpoint")
        val scheme = trimmed.substring(0, schemeSep).lowercase(Locale.ROOT)
        if (scheme != "https" && scheme != "http") {
            throw IllegalArgumentException("Unsupported resolver endpoint scheme: $scheme")
        }
        val afterScheme = trimmed.substring(schemeSep + 3)
        val slashIdx = afterScheme.indexOf('/')
        if ((if (slashIdx == -1) afterScheme else afterScheme.substring(0, slashIdx)).contains('@')) {
            throw IllegalArgumentException("Resolver endpoint must not carry userinfo")
        }

        val uri =
            try {
                URI(trimmed)
            } catch (exc: Exception) {
                throw IllegalArgumentException("Invalid resolver endpoint: $endpoint", exc)
            }
        if (uri.rawUserInfo != null || uri.rawQuery != null || uri.rawFragment != null) {
            throw IllegalArgumentException("Resolver endpoint must not carry userinfo, query, or fragment")
        }
        val rawHost = uri.host?.lowercase(Locale.ROOT)
        if (rawHost.isNullOrEmpty()) throw IllegalArgumentException("Resolver endpoint missing host: $endpoint")
        val bareHost = rawHost.removeSurrounding("[", "]")
        if (scheme == "http" && bareHost !in LOOPBACK_HOSTS) {
            throw IllegalArgumentException("Plaintext http:// resolver endpoint must target loopback: $endpoint")
        }
        val port = uri.port
        val omitPort = port == -1 || (scheme == "https" && port == 443) || (scheme == "http" && port == 80)
        val hostDisplay = if (bareHost.contains(':')) "[$bareHost]" else bareHost
        val authority = if (omitPort) hostDisplay else "$hostDisplay:$port"
        // URI.toASCIIString() percent-encodes non-ASCII path segments per RFC 3986.
        val asciiPath = URI(uri.toASCIIString()).rawPath.orEmpty().trimEnd('/')
        return "credential-resolver@$scheme://$authority$asciiPath"
    }

    /** Validate unverified JWS header and kid scope locally before any JWKS fetch. */
    @JvmStatic
    fun precheckCredentialHeader(
        credential: String,
        documentSubject: String,
        config: VerifierConfig,
    ): PrecheckResult {
        val signedJwt = parseUnverifiedJwt(credential)
        val headerJson =
            try {
                JSONObjectUtils.parse(signedJwt.header.toBase64URL().decodeToString())
            } catch (exc: Exception) {
                throw VerifyException(ERR_SIGNATURE, "credential header is not decodable", exc)
            }

        val alg = headerJson["alg"] as? String
        if (alg == null || alg !in config.allowedAlgs) {
            throw VerifyException(ERR_ALG_PINNED, "alg '$alg' is not allowed")
        }
        val typ = headerJson["typ"]
        if (typ != null && typ != TYP) {
            throw VerifyException(ERR_TYP_INVALID, "typ '$typ' is not $TYP")
        }
        val kid = headerJson["kid"] as? String
        if (kid.isNullOrEmpty()) throw VerifyException(ERR_KID_MISSING, "header carries no kid")
        val parsedKid =
            parseKid(kid)
                ?: throw VerifyException(ERR_KID_GRAMMAR, "kid does not match the platform identifier grammar")
        val unexpected = headerJson.keys.filter { it !in ALLOWED_HEADER_PARAMS }.sorted()
        if (unexpected.isNotEmpty()) {
            throw VerifyException(ERR_HEADER_PARAMETER, "unexpected header parameters: $unexpected")
        }
        if (config.expectedAudience.isEmpty()) {
            throw VerifyException(ERR_AUDIENCE, "expectedAudience is not configured")
        }
        assertKidScope(parsedKid, documentSubject, config.allowedPools)
        return PrecheckResult(alg, parsedKid)
    }

    private fun parseUnverifiedJwt(credential: String): SignedJWT =
        try {
            SignedJWT.parse(credential)
        } catch (exc: Exception) {
            // Preserve alg_pinned for alg="none" (Nimbus rejects PlainObject in SignedJWT.parse).
            val parts = credential.split('.')
            if (parts.size == 3 && parts[0].isNotEmpty()) {
                val decoded = com.nimbusds.jose.util.Base64URL.from(parts[0]).decodeToString()
                val hdr = runCatching { JSONObjectUtils.parse(decoded) }.getOrNull()
                val alg = hdr?.get("alg") as? String
                if (alg != null && alg !in SUPPORTED_ALGS) {
                    throw VerifyException(ERR_ALG_PINNED, "alg '$alg' is not allowed", exc)
                }
            }
            throw VerifyException(ERR_SIGNATURE, "credential is not a valid compact JWS", exc)
        }

    private fun assertKidScope(
        parsedKid: ParsedKid,
        subject: String,
        allowedPools: Set<String>?,
    ) {
        when (parsedKid) {
            is ParsedSidecarKid ->
                if (parsedKid.sandboxId != subject) {
                    throw VerifyException(ERR_KID_SCOPE_MISMATCH, "sidecar kid sandboxId != subject")
                }
            is ParsedPoolKid ->
                if (allowedPools != null && parsedKid.pool !in allowedPools) {
                    throw VerifyException(ERR_POOL_NOT_ALLOWED, "pool '${parsedKid.pool}' is not in allowedPools")
                }
        }
    }

    internal fun loadPublicECKey(
        jwk: Map<String, Any?>,
        expectedKid: String,
        expectedAlg: String,
    ): ECKey {
        if (jwk.containsKey("d") ||
            jwk["kty"] != "EC" ||
            jwk["crv"] != "P-521" ||
            jwk["use"] != "sig" ||
            jwk["alg"] != expectedAlg ||
            jwk["kid"] != expectedKid
        ) {
            throw VerifyException(ERR_UNKNOWN_KID, "JWK does not match public EC/P-521/sig and header alg/kid")
        }
        val ecKey =
            try {
                @Suppress("UNCHECKED_CAST")
                ECKey.parse(jwk as Map<String, Any>)
            } catch (exc: Exception) {
                throw VerifyException(ERR_UNKNOWN_KID, "JWK is not a valid EC P-521 public key", exc)
            }
        if (ecKey.isPrivate || ecKey.curve != Curve.P_521) {
            throw VerifyException(ERR_UNKNOWN_KID, "JWK key is not a public EC P-521 key")
        }
        return ecKey
    }

    /** Verify one OpenSandbox-Egress-Credential ES512 JWT via Nimbus JOSE+JWT. */
    @JvmStatic
    fun verifyCredential(
        credential: String,
        jwk: Map<String, Any?>?,
        documentSubject: String,
        config: VerifierConfig,
        nowEpochSeconds: Long,
    ): String {
        val precheck = precheckCredentialHeader(credential, documentSubject, config)
        val kid = precheck.parsedKid.raw
        if (jwk == null) throw VerifyException(ERR_UNKNOWN_KID, "kid '$kid' absent from JWKS")
        val ecKey = loadPublicECKey(jwk, expectedKid = kid, expectedAlg = precheck.alg)
        val signedJwt = parseUnverifiedJwt(credential)

        if (signedJwt.header.algorithm != JWSAlgorithm.ES512) {
            throw VerifyException(ERR_ALG_PINNED, "unexpected JWS algorithm")
        }
        val verified =
            try {
                signedJwt.verify(ECDSAVerifier(ecKey))
            } catch (exc: Exception) {
                throw VerifyException(ERR_SIGNATURE, exc.message ?: "signature verification failed", exc)
            }
        if (!verified) throw VerifyException(ERR_SIGNATURE, "ES512 signature verification failed")

        val claims =
            try {
                JSONObjectUtils.parse(signedJwt.payload.toString())
            } catch (exc: Exception) {
                throw VerifyException(ERR_SIGNATURE, "credential payload is not a JSON object", exc)
            }
        if (claims["iss"] != config.expectedIssuer) throw VerifyException(ERR_ISSUER, "iss mismatch")
        if (claims["aud"] as? String != config.expectedAudience) throw VerifyException(ERR_AUDIENCE, "aud mismatch")

        val iat = (claims["iat"] as? Long) ?: (claims["iat"] as? Int)?.toLong()
        val exp = (claims["exp"] as? Long) ?: (claims["exp"] as? Int)?.toLong()
        if (iat == null || exp == null || exp - iat <= 0L || exp - iat > TTL_MAX_SECONDS) {
            throw VerifyException(ERR_WINDOW, "iat/exp must be integer seconds with exp-iat in (0, $TTL_MAX_SECONDS]")
        }
        if (nowEpochSeconds > exp + LEEWAY_SECONDS) throw VerifyException(ERR_EXPIRED, "credential expired")
        if (iat > nowEpochSeconds + LEEWAY_SECONDS) throw VerifyException(ERR_IAT_FUTURE, "iat too far in future")

        val jti = claims["jti"] as? String
        if (jti.isNullOrEmpty()) throw VerifyException(ERR_JTI_MISSING, "jti claim must be a non-empty string")

        val sub = claims["sub"] as? String
        if (sub.isNullOrEmpty() || sub != documentSubject) {
            throw VerifyException(ERR_SUBJECT_MISMATCH, "JWT sub does not equal the resolve document subject")
        }
        assertKidScope(precheck.parsedKid, sub, config.allowedPools)
        return sub
    }
}
