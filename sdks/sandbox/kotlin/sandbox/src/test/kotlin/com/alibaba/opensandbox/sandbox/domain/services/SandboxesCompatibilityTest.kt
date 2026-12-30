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

package com.alibaba.opensandbox.sandbox.domain.services

import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.LifecycleHook
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OnIdleAction
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSnapshotInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PlatformSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxCreateResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxImageSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxLifecycle
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotMode
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotState
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotStatus
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test
import java.time.Duration
import java.time.OffsetDateTime

class SandboxesCompatibilityTest {
    @Test
    fun `pauseSandbox overload delegates false and rejects true on legacy implementations`() {
        var pausedId: String? = null
        val sandboxes =
            object : LegacySandboxes() {
                override fun pauseSandbox(sandboxId: String) {
                    pausedId = sandboxId
                }
            }

        sandboxes.pauseSandbox("sbx-1", optimize = false)
        assertEquals("sbx-1", pausedId)

        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.pauseSandbox("sbx-1", optimize = true)
            }
        assertTrue(error.message!!.contains("pause optimization"))
    }

    @Test
    fun `custom implementation can implement previous createSandbox signature`() {
        val sandboxes = LegacySandboxes()

        val response =
            sandboxes.createSandbox(
                spec = null,
                entrypoint = null,
                env = emptyMap(),
                metadata = emptyMap(),
                timeout = null,
                resource = emptyMap(),
                networkPolicy = null,
                extensions = emptyMap(),
                volumes = null,
                credentialProxy = null,
            )

        assertEquals("legacy-sandbox", response.id)
    }

    @Test
    fun `idle policy overload delegates to an implementation of the previous template signature`() {
        val sandboxes = LegacyTemplateSandboxes()

        // A null idle policy must reach an implementation that only knows the
        // five-parameter method (source and binary compat).
        val response =
            sandboxes.createSandboxFromTemplate(
                templateId = "tpl-1",
                timeout = Duration.ofSeconds(60),
                metadata = emptyMap(),
                networkPolicy = null,
                extensions = emptyMap(),
                idlePolicy = null,
            )
        assertEquals("legacy-template-sandbox", response.id)

        // A non-null idle policy requires an implementation of the overload.
        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.createSandboxFromTemplate(
                    templateId = "tpl-1",
                    timeout = Duration.ofSeconds(60),
                    metadata = emptyMap(),
                    networkPolicy = null,
                    extensions = emptyMap(),
                    idlePolicy = IdlePolicy.builder().idleTimeoutSeconds(300).onIdle(OnIdleAction.PAUSE).build(),
                )
            }
        assertTrue(error.message!!.contains("Template-based sandbox creation is not supported"))
    }

    @Test
    fun `empty env delegates to an implementation of the previous template signature`() {
        val sandboxes = LegacyTemplateSandboxes()

        val response =
            sandboxes.createSandboxFromTemplate(
                templateId = "tpl-1",
                timeout = Duration.ofSeconds(60),
                env = emptyMap(),
            )
        assertEquals("legacy-template-sandbox", response.id)

        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.createSandboxFromTemplate(
                    templateId = "tpl-1",
                    timeout = Duration.ofSeconds(60),
                    env = mapOf("APP_MODE" to "test"),
                )
            }
        assertTrue(error.message!!.contains("Template environment overrides are not supported"))
    }

    @Test
    fun `false secureAccess delegates to an implementation of the previous template signature`() {
        val sandboxes = LegacyTemplateSandboxes()

        val response =
            sandboxes.createSandboxFromTemplate(
                templateId = "tpl-1",
                timeout = Duration.ofSeconds(60),
                secureAccess = false,
            )
        assertEquals("legacy-template-sandbox", response.id)

        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.createSandboxFromTemplate(
                    templateId = "tpl-1",
                    timeout = Duration.ofSeconds(60),
                    secureAccess = true,
                )
            }
        assertTrue(error.message!!.contains("Secure access for template-based sandbox creation is not supported"))
    }

    @Test
    fun `seven-parameter template default-argument bridge remains binary compatible`() {
        val sandboxes = LegacyTemplateSandboxes()
        val bridgeParamTypes =
            arrayOf(
                Sandboxes::class.java,
                String::class.java,
                Duration::class.java,
                Map::class.java,
                NetworkPolicy::class.java,
                Map::class.java,
                IdlePolicy::class.java,
                Map::class.java,
                Int::class.javaPrimitiveType,
                Any::class.java,
            )
        val bridgeOwner =
            try {
                Class.forName("${Sandboxes::class.java.name}\$DefaultImpls")
            } catch (_: ClassNotFoundException) {
                Sandboxes::class.java
            }
        val bridge =
            runCatching { bridgeOwner.getDeclaredMethod("createSandboxFromTemplate\$default", *bridgeParamTypes) }
                .getOrElse { Sandboxes::class.java.getDeclaredMethod("createSandboxFromTemplate\$default", *bridgeParamTypes) }

        // Bitmask 0b0111100 (60): default metadata, networkPolicy, extensions, idlePolicy; pass env explicitly.
        val response =
            bridge.invoke(
                null,
                sandboxes,
                "tpl-1",
                Duration.ofSeconds(60),
                null,
                null,
                null,
                null,
                emptyMap<String, String>(),
                60,
                null,
            ) as SandboxCreateResponse
        assertEquals("legacy-template-sandbox", response.id)
    }

    @Test
    fun `default credential proxy overload rejects unsupported non-null config`() {
        val sandboxes = LegacySandboxes()

        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.createSandbox(
                    spec = null,
                    entrypoint = null,
                    env = emptyMap(),
                    metadata = emptyMap(),
                    timeout = null,
                    resource = emptyMap(),
                    networkPolicy = null,
                    extensions = emptyMap(),
                    volumes = null,
                    credentialProxy = CredentialProxyConfig.enabled(),
                )
            }

        assertTrue(error.message!!.contains("Credential Vault proxy is not supported"))
    }

    @Test
    fun `default lifecycle overload rejects unsupported non-null config`() {
        val sandboxes = LegacySandboxes()

        val error =
            assertThrows(UnsupportedOperationException::class.java) {
                sandboxes.createSandbox(
                    spec = null,
                    entrypoint = null,
                    env = emptyMap(),
                    metadata = emptyMap(),
                    timeout = null,
                    resource = emptyMap(),
                    networkPolicy = null,
                    extensions = emptyMap(),
                    volumes = null,
                    credentialProxy = null,
                    lifecycle =
                        SandboxLifecycle.builder()
                            .preStart(LifecycleHook.builder().command("true").build())
                            .build(),
                )
            }

        assertTrue(error.message!!.contains("lifecycle hooks are not supported"))
    }

    @Test
    fun `empty lifecycle delegates to previous createSandbox signature`() {
        val sandboxes = LegacySandboxes()

        val response =
            sandboxes.createSandbox(
                spec = null,
                entrypoint = null,
                env = emptyMap(),
                metadata = emptyMap(),
                timeout = null,
                resource = emptyMap(),
                networkPolicy = null,
                extensions = emptyMap(),
                volumes = null,
                credentialProxy = null,
                lifecycle = SandboxLifecycle.builder().build(),
            )

        assertEquals("legacy-sandbox", response.id)
    }

    @Test
    fun `custom egress implementation can stay policy only`() {
        val egress: Egress = PolicyOnlyEgress()

        assertEquals(NetworkPolicy.DefaultAction.DENY, egress.getPolicy().defaultAction)
    }

    @Test
    fun `pre-mode implementations keep working for two-argument snapshot calls`() {
        val sandboxes: Sandboxes = LegacySandboxes()

        val snapshot = sandboxes.createSnapshot("sbx-1", "legacy-name")

        assertEquals("legacy-snapshot", snapshot.id)
        assertEquals(SnapshotMode.FULL, snapshot.mode)
    }

    @Test
    fun `unset mode on the mode-aware signature delegates to pre-mode implementations`() {
        val sandboxes: Sandboxes = LegacySandboxes()

        val snapshot = sandboxes.createSnapshot("sbx-1", "legacy-name", null)

        assertEquals("legacy-snapshot", snapshot.id)
        assertEquals(SnapshotMode.FULL, snapshot.mode)
    }

    @Test
    fun `mode requests on pre-mode implementations fail instead of silently producing a full snapshot`() {
        val sandboxes: Sandboxes = LegacySandboxes()

        val error =
            assertThrows(InvalidArgumentException::class.java) {
                sandboxes.createSnapshot("sbx-1", "legacy-name", SnapshotMode.ROOTFS_ONLY)
            }

        assertTrue(error.message!!.contains("not supported"))
    }

    private open class LegacySandboxes : Sandboxes {
        override fun createSandbox(
            spec: SandboxImageSpec?,
            entrypoint: List<String>?,
            env: Map<String, String>,
            metadata: Map<String, String>,
            timeout: Duration?,
            resource: Map<String, String>,
            networkPolicy: NetworkPolicy?,
            extensions: Map<String, String>,
            volumes: List<Volume>?,
            platform: PlatformSpec?,
            secureAccess: Boolean,
            snapshotId: String?,
            resourceRequests: Map<String, String>?,
        ): SandboxCreateResponse = SandboxCreateResponse("legacy-sandbox")

        override fun getSandboxInfo(sandboxId: String): SandboxInfo = unsupported()

        override fun listSandboxes(filter: SandboxFilter): PagedSandboxInfos = unsupported()

        override fun patchSandboxMetadata(
            sandboxId: String,
            patch: Map<String, String?>,
        ): SandboxInfo = unsupported()

        override fun renewSandboxExpiration(
            sandboxId: String,
            newExpirationTime: OffsetDateTime,
        ): SandboxRenewResponse = unsupported()

        /**
         * Shapes a pre-mode SDK implementation: it only knows the two-argument
         * snapshot signature and relies on the interface default method for the
         * mode-aware one.
         */
        override fun createSnapshot(
            sandboxId: String,
            name: String?,
        ): SnapshotInfo =
            SnapshotInfo(
                id = "legacy-snapshot",
                sandboxId = sandboxId,
                name = name,
                status =
                    SnapshotStatus(
                        state = SnapshotState.CREATING,
                        reason = null,
                        message = null,
                        lastTransitionAt = null,
                    ),
                createdAt = OffsetDateTime.now(),
            )

        override fun getSnapshot(snapshotId: String): SnapshotInfo = unsupported()

        override fun listSnapshots(filter: SnapshotFilter): PagedSnapshotInfos = unsupported()

        override fun deleteSnapshot(snapshotId: String) = unsupported()

        override fun getSandboxEndpoint(
            sandboxId: String,
            port: Int,
        ): SandboxEndpoint = unsupported()

        override fun getSandboxEndpoint(
            sandboxId: String,
            port: Int,
            useServerProxy: Boolean,
        ): SandboxEndpoint = unsupported()

        override fun getSignedSandboxEndpoint(
            sandboxId: String,
            port: Int,
            expires: Long,
            useServerProxy: Boolean,
        ): SandboxEndpoint = unsupported()

        override fun pauseSandbox(sandboxId: String) {
            unsupported()
        }

        override fun resumeSandbox(sandboxId: String) = unsupported()

        override fun killSandbox(sandboxId: String) = unsupported()

        private fun unsupported(): Nothing = throw UnsupportedOperationException("not used")
    }

    private class LegacyTemplateSandboxes : Sandboxes {
        override fun createSandboxFromTemplate(
            templateId: String,
            timeout: Duration,
            metadata: Map<String, String>,
            networkPolicy: NetworkPolicy?,
            extensions: Map<String, String>,
        ): SandboxCreateResponse = SandboxCreateResponse("legacy-template-sandbox")

        override fun createSandbox(
            spec: SandboxImageSpec?,
            entrypoint: List<String>?,
            env: Map<String, String>,
            metadata: Map<String, String>,
            timeout: Duration?,
            resource: Map<String, String>,
            networkPolicy: NetworkPolicy?,
            extensions: Map<String, String>,
            volumes: List<Volume>?,
            platform: PlatformSpec?,
            secureAccess: Boolean,
            snapshotId: String?,
            resourceRequests: Map<String, String>?,
        ): SandboxCreateResponse = unsupported()

        override fun getSandboxInfo(sandboxId: String): SandboxInfo = unsupported()

        override fun listSandboxes(filter: SandboxFilter): PagedSandboxInfos = unsupported()

        override fun patchSandboxMetadata(
            sandboxId: String,
            patch: Map<String, String?>,
        ): SandboxInfo = unsupported()

        override fun renewSandboxExpiration(
            sandboxId: String,
            newExpirationTime: OffsetDateTime,
        ): SandboxRenewResponse = unsupported()

        override fun createSnapshot(
            sandboxId: String,
            name: String?,
        ): SnapshotInfo = unsupported()

        override fun createSnapshot(
            sandboxId: String,
            name: String?,
            mode: String?,
        ): SnapshotInfo = unsupported()

        override fun getSnapshot(snapshotId: String): SnapshotInfo = unsupported()

        override fun listSnapshots(filter: SnapshotFilter): PagedSnapshotInfos = unsupported()

        override fun deleteSnapshot(snapshotId: String) = unsupported()

        override fun getSandboxEndpoint(
            sandboxId: String,
            port: Int,
        ): SandboxEndpoint = unsupported()

        override fun getSandboxEndpoint(
            sandboxId: String,
            port: Int,
            useServerProxy: Boolean,
        ): SandboxEndpoint = unsupported()

        override fun getSignedSandboxEndpoint(
            sandboxId: String,
            port: Int,
            expires: Long,
            useServerProxy: Boolean,
        ): SandboxEndpoint = unsupported()

        override fun pauseSandbox(sandboxId: String) {
            unsupported()
        }

        override fun resumeSandbox(sandboxId: String) = unsupported()

        override fun killSandbox(sandboxId: String) = unsupported()

        private fun unsupported(): Nothing = throw UnsupportedOperationException("not used")
    }

    private class PolicyOnlyEgress : Egress {
        override fun getPolicy(): NetworkPolicy = NetworkPolicy.builder().build()

        override fun patchRules(rules: List<NetworkRule>) {
        }

        override fun deleteRules(targets: List<String>) {
        }
    }
}
