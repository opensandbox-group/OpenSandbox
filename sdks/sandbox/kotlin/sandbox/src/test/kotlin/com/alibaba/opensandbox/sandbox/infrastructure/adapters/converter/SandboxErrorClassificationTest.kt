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

package com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter

import com.alibaba.opensandbox.sandbox.api.execd.infrastructure.ClientError
import com.alibaba.opensandbox.sandbox.api.models.ImageSpec
import com.alibaba.opensandbox.sandbox.api.models.ImageSpecAuth
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxBackendUnreachableException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxCapacityExceededException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxNotFoundException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxRateLimitException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toImageSpec
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Protocol
import okhttp3.Request
import okhttp3.Response
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertInstanceOf
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import com.alibaba.opensandbox.sandbox.api.egress.infrastructure.ClientError as EgressClientError
import com.alibaba.opensandbox.sandbox.api.egress.infrastructure.ClientException as EgressClientException
import com.alibaba.opensandbox.sandbox.api.egress.infrastructure.ServerError as EgressServerError
import com.alibaba.opensandbox.sandbox.api.egress.infrastructure.ServerException as EgressServerException

class SandboxErrorClassificationTest {
    private fun errorResponse(
        code: Int,
        body: String?,
    ): Response =
        Response.Builder()
            .request(Request.Builder().url("https://sandbox.local/v1/sandboxes/sb-1").build())
            .protocol(Protocol.HTTP_1_1)
            .code(code)
            .message("status")
            .apply {
                if (body != null) {
                    body(body.toResponseBody("application/json".toMediaType()))
                }
            }
            .build()

    @Test
    fun `507 response should surface a capacity exceeded exception`() {
        val ex = errorResponse(507, null).toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxCapacityExceededException::class.java, ex)
        assertEquals(SandboxError.STORAGE_CAPACITY_EXCEEDED, ex.error.code)
        assertEquals(507, ex.statusCode)
        assertEquals("status=507 body=null", ex.error.message)
    }

    @Test
    fun `507 response with an unparseable body should keep the raw payload as the error message`() {
        val ex =
            errorResponse(507, "not a structured error body")
                .toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxCapacityExceededException::class.java, ex)
        assertEquals(SandboxError.STORAGE_CAPACITY_EXCEEDED, ex.error.code)
        assertEquals("not a structured error body", ex.error.message)
    }

    @Test
    fun `507 response should preserve a structured server code when present`() {
        val ex =
            errorResponse(507, """{"code":"QUOTA::WORKSPACE_FULL","message":"workspace is full"}""")
                .toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxCapacityExceededException::class.java, ex)
        assertEquals("QUOTA::WORKSPACE_FULL", ex.error.code)
    }

    @Test
    fun `sandbox not found code should surface a sandbox not found exception`() {
        val ex =
            errorResponse(404, """{"code":"SANDBOX_NOT_FOUND","message":"no such sandbox"}""")
                .toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxNotFoundException::class.java, ex)
        assertEquals(SandboxError.SANDBOX_NOT_FOUND, ex.error.code)
        assertTrue(ex.isSandboxNotFound())
    }

    @Test
    fun `backend-prefixed sandbox not found codes should surface a sandbox not found exception`() {
        for (code in listOf("DOCKER::SANDBOX_NOT_FOUND", "KUBERNETES::SANDBOX_NOT_FOUND")) {
            val ex =
                errorResponse(404, """{"code":"$code","message":"no such sandbox"}""")
                    .toSandboxApiException { status, body -> "status=$status body=$body" }

            assertInstanceOf(SandboxNotFoundException::class.java, ex)
            assertEquals(code, ex.error.code)
            assertTrue(ex.isSandboxNotFound())
        }
    }

    @Test
    fun `bare 404 without a sandbox-not-found code must not be classified as sandbox not found`() {
        val ex =
            errorResponse(404, "not a structured error body")
                .toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxApiException::class.java, ex)
        assertEquals(SandboxError.UNEXPECTED_RESPONSE, ex.error.code)
        assertFalse(ex.isSandboxNotFound())
    }

    @Test
    fun `isSandboxNotFound should only match explicit sandbox-not-found codes`() {
        assertTrue(
            SandboxApiException(
                message = "missing",
                statusCode = 404,
                error = SandboxError(SandboxError.SANDBOX_NOT_FOUND),
            ).isSandboxNotFound(),
        )
        for (code in listOf("FILE_NOT_FOUND", SandboxError.UNEXPECTED_RESPONSE, "RATE_LIMIT")) {
            assertFalse(
                SandboxApiException(
                    message = "other",
                    statusCode = 404,
                    error = SandboxError(code),
                ).isSandboxNotFound(),
            )
        }
        assertFalse(IllegalStateException("boom").isSandboxNotFound())
    }

    @Test
    fun `new exceptions should remain catchable as the existing api exception types`() {
        val notFound = SandboxNotFoundException("gone")
        val capacity = SandboxCapacityExceededException("full")
        val backend = SandboxBackendUnreachableException("unreachable")

        assertInstanceOf(SandboxApiException::class.java, notFound)
        assertInstanceOf(SandboxApiException::class.java, capacity)
        assertInstanceOf(SandboxApiException::class.java, backend)
        assertEquals(SandboxError.SANDBOX_NOT_FOUND, notFound.error.code)
        assertEquals(SandboxError.STORAGE_CAPACITY_EXCEEDED, capacity.error.code)
        assertEquals(SandboxError.BACKEND_CONNECTION_FAILED, backend.error.code)
        assertEquals(404, notFound.statusCode)
        assertEquals(507, capacity.statusCode)
        assertEquals(502, backend.statusCode)
    }

    @Test
    fun `execd generated-client errors should be classified through the same choke point`() {
        val notFound =
            ClientError<Unit>(
                message = "execd error",
                body = """{"code":"DOCKER::SANDBOX_NOT_FOUND","message":"no such sandbox"}""",
                statusCode = 404,
                headers = mapOf("X-Request-ID" to listOf("req-1")),
            ).toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxNotFoundException::class.java, notFound)
        assertEquals("DOCKER::SANDBOX_NOT_FOUND", notFound.error.code)
        assertEquals(404, notFound.statusCode)
        assertEquals("req-1", notFound.requestId)
        assertTrue(notFound.isSandboxNotFound())

        val capacity =
            ClientError<Unit>(
                message = "execd error",
                body = """{"code":"QUOTA::WORKSPACE_FULL","message":"workspace is full"}""",
                statusCode = 507,
            ).toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxCapacityExceededException::class.java, capacity)
        assertEquals("QUOTA::WORKSPACE_FULL", capacity.error.code)
        assertEquals(507, capacity.statusCode)
    }

    @Test
    fun `backend connection failed code should surface a backend unreachable exception`() {
        val ex =
            errorResponse(
                502,
                """{"code":"BACKEND_CONNECTION_FAILED","message":"Could not connect to the backend sandbox sb-1: connection refused"}""",
            ).toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxBackendUnreachableException::class.java, ex)
        assertEquals(SandboxError.BACKEND_CONNECTION_FAILED, ex.error.code)
        assertEquals(502, ex.statusCode)
    }

    @Test
    fun `bare 502 without the backend connection code must not be classified as backend unreachable`() {
        val ex =
            errorResponse(502, "not a structured error body")
                .toSandboxApiException { status, body -> "status=$status body=$body" }

        assertInstanceOf(SandboxApiException::class.java, ex)
        assertEquals(SandboxError.UNEXPECTED_RESPONSE, ex.error.code)
    }

    @Test
    fun `egress generated-client errors should map to SandboxApiException subtypes`() {
        val rateLimited =
            EgressClientException(
                "Too Many Requests",
                429,
                EgressClientError<Unit>(
                    message = "Too Many Requests",
                    body = """{"code":"RATE_LIMIT","message":"slow down"}""",
                    statusCode = 429,
                    headers = mapOf("X-Request-ID" to listOf("egress-429"), "Retry-After" to listOf("3")),
                ),
            ).toSandboxException()

        val rateLimitEx = assertInstanceOf(SandboxRateLimitException::class.java, rateLimited)
        assertEquals(429, rateLimitEx.statusCode)
        assertEquals("egress-429", rateLimitEx.requestId)
        assertEquals(3L, rateLimitEx.retryAfter?.seconds)

        val serverError =
            EgressServerException(
                "Service Unavailable",
                503,
                EgressServerError<Unit>(
                    message = "Service Unavailable",
                    body = """{"code":"UNAVAILABLE","message":"restarting"}""",
                    statusCode = 503,
                    headers = mapOf("X-Request-ID" to listOf("egress-503")),
                ),
            ).toSandboxException()

        val apiEx = assertInstanceOf(SandboxApiException::class.java, serverError)
        assertEquals(503, apiEx.statusCode)
        assertEquals("UNAVAILABLE", apiEx.error.code)
        assertTrue(apiEx.isRetryable)
    }

    @Test
    fun `sanitized vault api exception keeps raw body out of error message`() {
        val secretBody = "upstream gateway error echoing sk-live-secret-token"
        val ex =
            errorResponse(502, secretBody).toSanitizedSandboxApiException(secretBody) { statusCode, _ ->
                "Create credential vault failed. Status code: $statusCode"
            }

        assertEquals(502, ex.statusCode)
        assertEquals("Create credential vault failed. Status code: 502", ex.message)
        assertNull(ex.error.message)
        assertEquals(secretBody, ex.responseBody)
    }

    @Test
    fun `toImageSpec tolerates redacted registry password on read-back`() {
        val redacted = ImageSpec(uri = "registry.local/app:v1", auth = ImageSpecAuth(username = "puller", password = "")).toImageSpec()
        assertEquals("registry.local/app:v1", redacted.image)
        assertEquals("puller", redacted.auth?.username)
        assertEquals("", redacted.auth?.password)

        val emptyAuth = ImageSpec(uri = "registry.local/app:v1", auth = ImageSpecAuth(username = "", password = "")).toImageSpec()
        assertNull(emptyAuth.auth)
    }
}
