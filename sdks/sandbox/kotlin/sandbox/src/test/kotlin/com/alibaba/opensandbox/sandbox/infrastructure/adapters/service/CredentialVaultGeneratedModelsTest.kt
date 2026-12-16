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

import com.alibaba.opensandbox.sandbox.api.models.CredentialBindingMetadata as LifecycleCredentialBindingMetadata
import com.alibaba.opensandbox.sandbox.api.models.egress.CredentialBindingMetadata as EgressCredentialBindingMetadata
import kotlinx.serialization.json.Json
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Test

class CredentialVaultGeneratedModelsTest {
    private val sanitizedBinding =
        """{"name":"api","revision":3,"match":{"hosts":["api.example.com"],"requestHeaders":[{"name":"X-Tenant"}]},"auth":{"type":"bearer"}}"""

    @Test
    fun `generated lifecycle binding metadata decodes sanitized selector names`() {
        val decoded = Json.decodeFromString<LifecycleCredentialBindingMetadata>(sanitizedBinding)

        assertEquals("X-Tenant", decoded.match?.requestHeaders?.single()?.name)
    }

    @Test
    fun `generated egress binding metadata decodes sanitized selector names`() {
        val decoded = Json.decodeFromString<EgressCredentialBindingMetadata>(sanitizedBinding)

        assertEquals("X-Tenant", decoded.match?.requestHeaders?.single()?.name)
    }
}
