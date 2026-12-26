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

package com.alibaba.opensandbox.sandbox.config

import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test

class ConnectionConfigUserAgentTest {
    @Test
    fun `blank environment domain falls back to localhost`() {
        assertEquals("localhost:8080", ConnectionConfig.resolveDomain(null, "   "))
        assertEquals("env.example.com", ConnectionConfig.resolveDomain(null, " env.example.com "))
        assertEquals("explicit.example.com", ConnectionConfig.resolveDomain(" explicit.example.com ", "env.example.com"))
    }

    // Regression: the default User-Agent version is hand-maintained and must be
    // bumped together with the package version. Update this expectation when releasing.
    @Test
    fun `default userAgent matches package version`() {
        val config = ConnectionConfig.builder().build()

        assertEquals("OpenSandbox-Kotlin-SDK/1.3.1", config.userAgent)
    }

    @Test
    fun `protocol defaults from domain scheme unless explicitly overridden`() {
        val inferred = ConnectionConfig.builder().domain("HTTPS://api.example.com:8443/").build()
        assertEquals("https", inferred.protocol)
        assertEquals("https://api.example.com:8443/v1", inferred.getBaseUrl())
        assertEquals("https://10.0.0.1:44772", inferred.resolveEndpointBaseUrl("10.0.0.1:44772"))
        assertEquals("https", inferred.copyWithoutConnectionPool().protocol)

        val overridden =
            ConnectionConfig.builder()
                .domain("https://api.example.com:8443")
                .protocol("http")
                .build()
        assertEquals("http", overridden.protocol)
        assertEquals("https://api.example.com:8443/v1", overridden.getBaseUrl())
        assertEquals("http://10.0.0.1:44772", overridden.resolveEndpointBaseUrl("10.0.0.1:44772"))

        val envDefault = ConnectionConfig.builder().build()
        assertEquals("https", envDefault.protocolForDomain("https://env.example.com"))
    }
}
