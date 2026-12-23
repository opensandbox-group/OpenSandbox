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

package com.alibaba.opensandbox.sandbox

import com.alibaba.opensandbox.sandbox.config.ConnectionConfig
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxApiException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxReadyTimeoutException
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContent
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContext
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxOrigin
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.services.Commands
import com.alibaba.opensandbox.sandbox.domain.services.CredentialVault
import com.alibaba.opensandbox.sandbox.domain.services.Diagnostics
import com.alibaba.opensandbox.sandbox.domain.services.Egress
import com.alibaba.opensandbox.sandbox.domain.services.Filesystem
import com.alibaba.opensandbox.sandbox.domain.services.Health
import com.alibaba.opensandbox.sandbox.domain.services.Metrics
import com.alibaba.opensandbox.sandbox.domain.services.Sandboxes
import io.mockk.Runs
import io.mockk.every
import io.mockk.impl.annotations.MockK
import io.mockk.junit5.MockKExtension
import io.mockk.just
import io.mockk.mockk
import io.mockk.verify
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertSame
import org.junit.jupiter.api.Assertions.assertThrows
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.extension.ExtendWith
import java.time.Duration

@ExtendWith(MockKExtension::class)
class SandboxTest {
    @MockK
    lateinit var sandboxService: Sandboxes

    @MockK
    lateinit var fileSystemService: Filesystem

    @MockK
    lateinit var commandService: Commands

    @MockK
    lateinit var healthService: Health

    @MockK
    lateinit var metricsService: Metrics

    @MockK
    lateinit var egressService: Egress

    @MockK
    lateinit var credentialVaultService: CredentialVault

    @MockK
    lateinit var diagnosticsService: Diagnostics

    @MockK
    lateinit var httpClientProvider: HttpClientProvider

    private lateinit var sandbox: Sandbox
    private val sandboxId = "sandbox-id"

    @BeforeEach
    fun setUp() {
        every {
            httpClientProvider.config
        } returns
            ConnectionConfig.builder()
                .domain("localhost:8080")
                .useServerProxy(false)
                .build()

        sandbox =
            Sandbox(
                id = sandboxId,
                sandboxService = sandboxService,
                fileSystemService = fileSystemService,
                commandService = commandService,
                healthService = healthService,
                metricsService = metricsService,
                egressService = egressService,
                credentialVaultService = credentialVaultService,
                isolatedService = mockk(),
                customHealthCheck = null,
                httpClientProvider = httpClientProvider,
                diagnosticsService = diagnosticsService,
            )
    }

    @Test
    fun `diagnostic context uses diagnostics service`() {
        val id = sandboxId
        val expected = mockk<DiagnosticContext>()
        every { diagnosticsService.getContext(id) } returns expected
        assertSame(expected, sandbox.getDiagnosticContext())
        verify { diagnosticsService.getContext(id) }
    }

    @Test
    fun `files should return filesystem service`() {
        assertSame(fileSystemService, sandbox.files())
    }

    @Test
    fun `filesWithIdentity rejects adapters without identity capability`() {
        assertThrows(UnsupportedOperationException::class.java) { sandbox.filesWithIdentity(1, 2) }
    }

    @Test
    fun `commands should return command service`() {
        assertSame(commandService, sandbox.commands())
    }

    @Test
    fun `metrics should return metrics service`() {
        assertSame(metricsService, sandbox.metrics())
    }

    @Test
    fun `credentialVault should return credential vault service`() {
        assertSame(credentialVaultService, sandbox.credentialVault())
    }

    @Test
    fun `diagnostics should return diagnostics service`() {
        assertSame(diagnosticsService, sandbox.diagnostics())
    }

    @Test
    fun `httpClientProvider should return http client provider`() {
        assertSame(httpClientProvider, sandbox.httpClientProvider())
    }

    @Test
    fun `getInfo should delegate to sandboxService`() {
        val expectedInfo = mockk<SandboxInfo>()
        every { sandboxService.getSandboxInfo(sandboxId) } returns expectedInfo

        val result = sandbox.getInfo()

        assertSame(expectedInfo, result)
        verify { sandboxService.getSandboxInfo(sandboxId) }
    }

    @Test
    fun `getEndpoint should delegate to sandboxService`() {
        val port = 8080
        val expectedEndpoint = mockk<SandboxEndpoint>()
        val connectionConfig = ConnectionConfig.builder().build()
        every { httpClientProvider.config } returns connectionConfig
        every { sandboxService.getSandboxEndpoint(sandboxId, port, false) } returns expectedEndpoint

        val result = sandbox.getEndpoint(port)

        assertSame(expectedEndpoint, result)
        verify { sandboxService.getSandboxEndpoint(sandboxId, port, false) }
    }

    @Test
    fun `getMetrics should delegate to metricsService`() {
        val expectedMetrics = mockk<SandboxMetrics>()
        every { metricsService.getMetrics(sandboxId) } returns expectedMetrics

        val result = sandbox.getMetrics()

        assertSame(expectedMetrics, result)
        verify { metricsService.getMetrics(sandboxId) }
    }

    @Test
    fun `getDiagnosticLogs should delegate to diagnosticsService`() {
        val expected = mockk<DiagnosticContent>()
        every { diagnosticsService.getLogs(sandboxId, "container") } returns expected

        val result = sandbox.getDiagnosticLogs("container")

        assertSame(expected, result)
        verify { diagnosticsService.getLogs(sandboxId, "container") }
    }

    @Test
    fun `getDiagnosticEvents should delegate to diagnosticsService`() {
        val expected = mockk<DiagnosticContent>()
        every { diagnosticsService.getEvents(sandboxId, "runtime") } returns expected

        val result = sandbox.getDiagnosticEvents("runtime")

        assertSame(expected, result)
        verify { diagnosticsService.getEvents(sandboxId, "runtime") }
    }

    @Test
    fun `renew should delegate to sandboxService`() {
        val timeout = Duration.ofMinutes(10)
        val expectedRenew = mockk<SandboxRenewResponse>()
        every { sandboxService.renewSandboxExpiration(sandboxId, any()) } returns expectedRenew

        val actualRenew = sandbox.renew(timeout)

        assertSame(expectedRenew, actualRenew)
    }

    @Test
    fun `getEgressPolicy should delegate to egressService`() {
        val expectedPolicy = mockk<NetworkPolicy>()
        every { egressService.getPolicy() } returns expectedPolicy

        val result = sandbox.getEgressPolicy()

        assertSame(expectedPolicy, result)
        verify { egressService.getPolicy() }
    }

    @Test
    fun `patchEgressRules should delegate to egressService`() {
        val rules = listOf(mockk<NetworkRule>())
        every { egressService.patchRules(rules) } just Runs

        sandbox.patchEgressRules(rules)

        verify { egressService.patchRules(rules) }
    }

    @Test
    fun `deleteEgressRules should delegate to egressService`() {
        val targets = listOf("bad.example.com", "*.blocked.org")
        every { egressService.deleteRules(targets) } just Runs

        sandbox.deleteEgressRules(targets)

        verify { egressService.deleteRules(targets) }
    }

    @Test
    fun `builder manualCleanup should clear timeout`() {
        val builder =
            Sandbox.builder()
                .image("python:3.12")
                .timeout(Duration.ofMinutes(5))
                .manualCleanup()

        val timeoutField = builder.javaClass.getDeclaredField("timeout")
        timeoutField.isAccessible = true

        assertNull(timeoutField.get(builder))
    }

    @Test
    fun `pause should delegate to sandboxService`() {
        every { sandboxService.invalidateEndpointCache(sandboxId) } just Runs
        every { sandboxService.pauseSandbox(sandboxId) } just Runs

        sandbox.pause()

        verify { sandboxService.invalidateEndpointCache(sandboxId) }
        verify { sandboxService.pauseSandbox(sandboxId) }
    }

    @Test
    fun `pause with optimize should delegate to sandboxService overload`() {
        every { sandboxService.invalidateEndpointCache(sandboxId) } just Runs
        every { sandboxService.pauseSandbox(sandboxId, true) } just Runs

        sandbox.pause(optimize = true)

        verify { sandboxService.invalidateEndpointCache(sandboxId) }
        verify { sandboxService.pauseSandbox(sandboxId, true) }
    }

    @Test
    fun `kill should delegate to sandboxService`() {
        every { sandboxService.invalidateEndpointCache(sandboxId) } just Runs
        every { sandboxService.killSandbox(sandboxId) } just Runs

        sandbox.kill()

        verify { sandboxService.invalidateEndpointCache(sandboxId) }
        verify { sandboxService.killSandbox(sandboxId) }
    }

    @Test
    fun `close should close httpClientProvider`() {
        every { httpClientProvider.close() } just Runs

        sandbox.close()

        verify { httpClientProvider.close() }
    }

    @Test
    fun `isHealthy should return true when healthService returns true`() {
        every { healthService.ping(sandboxId) } returns true

        assertTrue(sandbox.isHealthy())
        verify { healthService.ping(sandboxId) }
    }

    @Test
    fun `isHealthy should return false when healthService returns false`() {
        every { healthService.ping(sandboxId) } returns false

        assertFalse(sandbox.isHealthy())
        verify { healthService.ping(sandboxId) }
    }

    @Test
    fun `checkReady should return when healthy`() {
        every { healthService.ping(sandboxId) } returns true

        sandbox.checkReady(Duration.ofSeconds(1), Duration.ofMillis(10))

        verify { healthService.ping(sandboxId) }
    }

    @Test
    fun `checkReady should propagate wrapped interruption and restore interrupt status`() {
        val interrupted = InterruptedException("acquire cancelled")
        val wrapped = RuntimeException("health check interrupted", interrupted)
        val sandboxWithInterruptingHealthCheck =
            Sandbox(
                id = sandboxId,
                sandboxService = sandboxService,
                fileSystemService = fileSystemService,
                commandService = commandService,
                healthService = healthService,
                metricsService = metricsService,
                egressService = egressService,
                credentialVaultService = credentialVaultService,
                isolatedService = mockk(),
                customHealthCheck = { throw wrapped },
                httpClientProvider = httpClientProvider,
                diagnosticsService = diagnosticsService,
            )

        Thread.interrupted()
        try {
            val actual =
                assertThrows(RuntimeException::class.java) {
                    sandboxWithInterruptingHealthCheck.checkReady(
                        Duration.ofSeconds(1),
                        Duration.ofMillis(10),
                    )
                }

            assertSame(wrapped, actual)
            assertTrue(Thread.currentThread().isInterrupted)
        } finally {
            Thread.interrupted()
        }
    }

    @Test
    fun `checkReady stops at once when the built-in ping is rejected`() {
        val rejected = SandboxApiException("unauthorized", statusCode = 401)
        every { healthService.ping(sandboxId) } throws rejected

        val actual =
            assertThrows(SandboxApiException::class.java) {
                sandbox.checkReady(Duration.ofSeconds(5), Duration.ofMillis(10))
            }

        assertSame(rejected, actual)
        verify(exactly = 1) { healthService.ping(sandboxId) }
    }

    @Test
    fun `checkReady keeps polling a custom health check that is rejected`() {
        var attempts = 0
        val sandboxWithRejectedHealthCheck =
            Sandbox(
                id = sandboxId,
                sandboxService = sandboxService,
                fileSystemService = fileSystemService,
                commandService = commandService,
                healthService = healthService,
                metricsService = metricsService,
                egressService = egressService,
                credentialVaultService = credentialVaultService,
                isolatedService = mockk(),
                customHealthCheck = {
                    attempts++
                    throw SandboxApiException("forbidden", statusCode = 403)
                },
                httpClientProvider = httpClientProvider,
                diagnosticsService = diagnosticsService,
            )

        assertThrows(SandboxReadyTimeoutException::class.java) {
            sandboxWithRejectedHealthCheck.checkReady(Duration.ofMillis(100), Duration.ofMillis(10))
        }

        assertTrue(attempts > 1)
    }

    @Test
    fun `ping should return false when the built-in ping is rejected`() {
        every { healthService.ping(sandboxId) } throws SandboxApiException("forbidden", statusCode = 403)

        assertFalse(sandbox.ping())
        assertFalse(sandbox.isHealthy())
    }

    @Test
    fun `checkReady should throw exception when timeout`() {
        every { healthService.ping(sandboxId) } returns false

        assertThrows(SandboxReadyTimeoutException::class.java) {
            sandbox.checkReady(Duration.ofMillis(100), Duration.ofMillis(10))
        }
    }

    @Test
    fun `checkReady timeout should not overshoot by a polling interval`() {
        every { healthService.ping(sandboxId) } returns false

        val start = System.nanoTime()
        assertThrows(SandboxReadyTimeoutException::class.java) {
            sandbox.checkReady(Duration.ofMillis(20), Duration.ofSeconds(2))
        }
        val elapsed = Duration.ofNanos(System.nanoTime() - start)

        assertTrue(elapsed < Duration.ofMillis(500), "expected timeout in ~20ms, took ${elapsed.toMillis()}ms")
    }

    @Test
    fun `checkReady should reject non-positive polling interval before polling`() {
        assertThrows(InvalidArgumentException::class.java) {
            sandbox.checkReady(Duration.ofSeconds(1), Duration.ofMillis(-1))
        }
        assertThrows(InvalidArgumentException::class.java) {
            sandbox.checkReady(Duration.ofSeconds(1), Duration.ZERO)
        }

        verify(exactly = 0) { healthService.ping(any()) }
    }

    @Test
    fun `checkReady timeout should include diagnostics without network configuration hints`() {
        every { healthService.ping(sandboxId) } throws RuntimeException("connect ECONNREFUSED")

        val ex =
            assertThrows(SandboxReadyTimeoutException::class.java) {
                sandbox.checkReady(Duration.ofMillis(100), Duration.ofMillis(10))
            }

        assertTrue(ex.message!!.contains("Connection context: domain=localhost:8080, useServerProxy=false"))
        assertFalse(ex.message!!.contains("consider enabling useServerProxy=true", ignoreCase = true))
        assertFalse(ex.message!!.contains("Docker bridge", ignoreCase = true))
        assertFalse(ex.message!!.contains("remote-network", ignoreCase = true))
        assertFalse(ex.message!!.contains("[docker].host_ip"))
        assertTrue(ex.message!!.contains("Last error: connect ECONNREFUSED"))
    }

    @Test
    fun `origin should default to unknown`() {
        assertEquals(SandboxOrigin.UNKNOWN, sandbox.origin)
    }

    @Test
    fun `credentialVault should return the injected service for template-backed sandboxes`() {
        val templateSandbox =
            Sandbox(
                id = sandboxId,
                sandboxService = sandboxService,
                fileSystemService = fileSystemService,
                commandService = commandService,
                healthService = healthService,
                metricsService = metricsService,
                egressService = egressService,
                credentialVaultService = credentialVaultService,
                isolatedService = mockk(),
                customHealthCheck = null,
                httpClientProvider = httpClientProvider,
                diagnosticsService = diagnosticsService,
                origin = SandboxOrigin.TEMPLATE,
            )

        assertSame(credentialVaultService, templateSandbox.credentialVault())
    }

    @Test
    fun `templateLauncher should reject a blank template id`() {
        assertThrows(InvalidArgumentException::class.java) {
            Sandbox.fromTemplate().templateId(" ")
        }
    }

    @Test
    fun `templateLauncher should require a timeout`() {
        val exception =
            assertThrows(InvalidArgumentException::class.java) {
                Sandbox.fromTemplate().templateId("tpl_1").create()
            }
        assertTrue(exception.message!!.contains("Timeout must be specified"))
    }

    @Test
    fun `templateLauncher should reject a non-positive timeout`() {
        assertThrows(InvalidArgumentException::class.java) {
            Sandbox.fromTemplate().templateId("tpl_1").timeout(Duration.ZERO)
        }
        assertThrows(InvalidArgumentException::class.java) {
            Sandbox.fromTemplate().templateId("tpl_1").timeout(Duration.ofSeconds(-1))
        }
    }
}
