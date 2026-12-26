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
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxReadyTimeoutException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SnapshotFailedException
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContent
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContext
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CreateTemplateRequest
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSnapshotInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedTemplateInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotMode
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotState
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateInfo
import com.alibaba.opensandbox.sandbox.domain.services.Diagnostics
import com.alibaba.opensandbox.sandbox.domain.services.Sandboxes
import com.alibaba.opensandbox.sandbox.infrastructure.factory.AdapterFactory
import org.slf4j.LoggerFactory
import java.time.Duration
import java.time.OffsetDateTime
import java.util.concurrent.TimeUnit

/**
 * Sandbox management interface for administrative operations and monitoring sandbox instances.
 *
 * This class provides a centralized interface for managing sandbox instances,
 * enabling administrative operations and sandbox discovery.
 * It focuses on high-level management operations rather than individual sandbox interactions.
 *
 * ## Key Features
 *
 * - **Sandbox Discovery**: List and filter sandbox instances by various criteria
 * - **Administrative Operations**: Individual sandbox management operations
 * - **Connection Pool Management**: Efficient HTTP client reuse for multiple operations
 *
 * ## Usage Example
 *
 * ```kotlin
 * val manager = SandboxManager.builder()
 *     .connectionConfig(connectionConfig)
 *     .build()
 *
 * // List all running sandboxes
 * val runningSandboxes = manager.listSandboxInfos(
 *     SandboxFilter.builder().states(SandboxState.RUNNING).build()
 * )
 *
 * // Individual operations
 * val sandboxId = "sandbox-id"
 * manager.getSandboxInfo(sandboxId)
 * manager.pauseSandbox(sandboxId)
 * manager.resumeSandbox(sandboxId)
 * manager.killSandbox(sandboxId)
 *
 * // Cleanup
 * manager.close()
 * ```
 *
 * **Note**: This class is designed for administrative operations.
 * For individual sandbox interactions, use the [Sandbox] class directly.
 */
class SandboxManager internal constructor(
    private val sandboxService: Sandboxes,
    private val httpClientProvider: HttpClientProvider,
    private val diagnosticsService: Diagnostics,
) : AutoCloseable {
    private val logger = LoggerFactory.getLogger(SandboxManager::class.java)

    fun httpClientProvider() = httpClientProvider

    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()

        internal fun create(connectionConfig: ConnectionConfig): SandboxManager {
            val httpClientProvider = HttpClientProvider(connectionConfig)
            val factory = AdapterFactory(httpClientProvider)
            val sandboxService = factory.createSandboxes()
            val diagnosticsService = factory.createDiagnostics()
            return SandboxManager(sandboxService, httpClientProvider, diagnosticsService)
        }
    }

    fun listSandboxInfos(filter: SandboxFilter): PagedSandboxInfos {
        return sandboxService.listSandboxes(filter)
    }

    /** Gets backend routing context without connecting to execd. */
    fun getDiagnosticContext(sandboxId: String): DiagnosticContext {
        return diagnosticsService.getContext(sandboxId)
    }

    /**
     * Gets information for a single sandbox by its ID.
     *
     * @param sandboxId Sandbox ID to retrieve information for
     * @return SandboxInfo for the specified sandbox
     * @throws SandboxException if the operation fails
     */
    fun getSandboxInfo(sandboxId: String): SandboxInfo {
        logger.debug("Getting info for sandbox: {}", sandboxId)
        return sandboxService.getSandboxInfo(sandboxId)
    }

    /**
     * Gets diagnostic log content for a sandbox by ID.
     *
     * @param sandboxId Sandbox ID to retrieve diagnostics for
     * @param scope Required diagnostic scope such as "container", "lifecycle", or "all"
     * @return Diagnostic log content descriptor
     * @throws SandboxException if the operation fails
     */
    fun getDiagnosticLogs(
        sandboxId: String,
        scope: String,
    ): DiagnosticContent {
        return diagnosticsService.getLogs(sandboxId, scope)
    }

    /**
     * Gets diagnostic event content for a sandbox by ID.
     *
     * @param sandboxId Sandbox ID to retrieve diagnostics for
     * @param scope Required diagnostic scope such as "runtime", "lifecycle", or "all"
     * @return Diagnostic event content descriptor
     * @throws SandboxException if the operation fails
     */
    fun getDiagnosticEvents(
        sandboxId: String,
        scope: String,
    ): DiagnosticContent {
        return diagnosticsService.getEvents(sandboxId, scope)
    }

    /**
     * Patches metadata for a single sandbox.
     *
     * @param sandboxId Sandbox ID to patch
     * @param patch Metadata merge patch. Non-null values add or replace keys; null values delete keys
     * @return SandboxInfo for the patched sandbox
     * @throws SandboxException if the operation fails
     */
    fun patchSandboxMetadata(
        sandboxId: String,
        patch: Map<String, String?>,
    ): SandboxInfo {
        logger.info("Patching metadata for sandbox: {}", sandboxId)
        return sandboxService.patchSandboxMetadata(sandboxId, patch)
    }

    /**
     * Requests irreversible sandbox termination. Returns when deletion is accepted;
     * runtime cleanup may continue afterward.
     *
     * @param sandboxId Sandbox ID to terminate
     * @throws SandboxException if the operation fails
     */
    fun killSandbox(sandboxId: String) {
        logger.info("Terminating sandbox: {}", sandboxId)
        sandboxService.killSandbox(sandboxId)
        logger.info("Sandbox deletion accepted: {}", sandboxId)
    }

    /**
     * Renew expiration time for a single sandbox.
     *
     * The new expiration time will be set to the current time plus the provided duration.
     *
     * @param sandboxId Sandbox ID to renew
     * @param timeout Duration to add to the current time to set the new expiration
     * @throws SandboxException if the operation fails
     */
    fun renewSandbox(
        sandboxId: String,
        timeout: Duration,
    ): SandboxRenewResponse {
        logger.info("Renew expiration for sandbox {} to {}", sandboxId, OffsetDateTime.now().plus(timeout))
        return sandboxService.renewSandboxExpiration(sandboxId, OffsetDateTime.now().plus(timeout))
    }

    /**
     * Pauses a single sandbox while preserving its state.
     *
     * @param sandboxId Sandbox ID to pause
     * @throws SandboxException if the operation fails
     */
    fun pauseSandbox(sandboxId: String) {
        logger.info("Pausing sandbox: {}", sandboxId)
        sandboxService.pauseSandbox(sandboxId)
    }

    /**
     * Pauses a single sandbox with optional pre-pause memory reclamation (Fast Sandbox).
     *
     * @param sandboxId Sandbox ID to pause
     * @param optimize Request best-effort pre-pause memory reclamation (Fast Sandbox)
     * @throws SandboxException if the operation fails
     */
    fun pauseSandbox(
        sandboxId: String,
        optimize: Boolean,
    ) {
        logger.info("Pausing sandbox: {}", sandboxId)
        if (!optimize) {
            sandboxService.pauseSandbox(sandboxId)
        } else {
            sandboxService.pauseSandbox(sandboxId, true)
        }
    }

    /**
     * Resumes a previously paused sandbox.
     *
     * @param sandboxId Sandbox ID to resume
     * @throws SandboxException if the operation fails
     */
    fun resumeSandbox(sandboxId: String) {
        logger.info("Resuming sandbox: {}", sandboxId)
        sandboxService.resumeSandbox(sandboxId)
    }

    /** Resume a Fast Sandbox with a new lifetime in whole seconds. */
    fun resumeSandbox(
        sandboxId: String,
        timeout: Duration,
    ) {
        sandboxService.resumeSandbox(sandboxId, timeout)
    }

    /**
     * Creates a new fsb golden-image template.
     *
     * The build is asynchronous: the response starts at [TemplatePhase.PENDING];
     * poll [getTemplate] until the status reaches `Succeeded` or `Failed`. Only a
     * `Succeeded` template can create sandboxes.
     *
     * @param request Template build request
     * @return Current template information
     * @throws SandboxException if the operation fails
     */
    fun createTemplate(request: CreateTemplateRequest): TemplateInfo {
        logger.info("Creating template for image: {}", request.image)
        return sandboxService.createTemplate(request)
    }

    /**
     * Gets information for a single template by its ID.
     *
     * @param templateId Template ID to retrieve information for
     * @return TemplateInfo for the specified template
     * @throws SandboxException if the operation fails
     */
    fun getTemplate(templateId: String): TemplateInfo {
        logger.debug("Getting info for template: {}", templateId)
        return sandboxService.getTemplate(templateId)
    }

    /**
     * Lists templates with optional filtering.
     *
     * @param filter Filter criteria
     * @return List of template information matching the filter
     * @throws SandboxException if the operation fails
     */
    fun listTemplates(filter: TemplateFilter): PagedTemplateInfos {
        return sandboxService.listTemplates(filter)
    }

    /**
     * Deletes a single template by ID.
     *
     * Sandboxes already created from the template are unaffected.
     *
     * @param templateId Template ID to delete
     * @throws SandboxException if the operation fails
     */
    fun deleteTemplate(templateId: String) {
        logger.info("Deleting template: {}", templateId)
        sandboxService.deleteTemplate(templateId)
    }

    /** Creates a snapshot with an optional name. */
    @JvmOverloads
    fun createSnapshot(
        sandboxId: String,
        name: String? = null,
    ): SnapshotInfo = sandboxService.createSnapshot(sandboxId, name)

    /** Creates a snapshot with an explicit mode; see [SnapshotMode]. */
    fun createSnapshot(
        sandboxId: String,
        name: String?,
        mode: String?,
    ): SnapshotInfo = sandboxService.createSnapshot(sandboxId, name, mode)

    fun getSnapshot(snapshotId: String): SnapshotInfo = sandboxService.getSnapshot(snapshotId)

    fun listSnapshots(filter: SnapshotFilter): PagedSnapshotInfos = sandboxService.listSnapshots(filter)

    fun deleteSnapshot(snapshotId: String) = sandboxService.deleteSnapshot(snapshotId)

    /**
     * Waits for a snapshot to reach the [SnapshotState.READY] state, polling at a fixed interval.
     *
     * Snapshot creation is asynchronous: [createSnapshot] returns as soon as the snapshot record
     * exists (typically in the [SnapshotState.CREATING] state). This helper polls [getSnapshot]
     * until the snapshot becomes ready, fails, or the timeout elapses.
     *
     * @param snapshotId Unique identifier of the snapshot to wait for
     * @param timeout Maximum time to wait for the snapshot to become ready. Defaults to 900s to
     * cover the server's `snapshot_create_timeout_seconds` (Kubernetes deployments may take up to
     * the controller `commitJobTimeout`, 10m by default, before a snapshot is Ready or Failed)
     * @param pollingInterval Time between successive [getSnapshot] polls
     * @return The ready [SnapshotInfo]
     * @throws SnapshotFailedException if the snapshot reaches the [SnapshotState.FAILED] state
     * @throws SandboxReadyTimeoutException if the snapshot is not ready within [timeout]
     * @throws InvalidArgumentException if [pollingInterval] is not positive
     */
    @JvmOverloads
    fun waitForSnapshotReady(
        snapshotId: String,
        timeout: Duration = Duration.ofSeconds(900),
        pollingInterval: Duration = Duration.ofSeconds(2),
    ): SnapshotInfo {
        if (pollingInterval.isNegative || pollingInterval.isZero) {
            throw InvalidArgumentException("Polling interval must be positive, got: $pollingInterval")
        }
        logger.info("Waiting for snapshot {} to become ready (timeout: {}s)", snapshotId, timeout.seconds)

        val startNanos = System.nanoTime()
        val timeoutNanos = timeout.toNanos()
        var attempt = 0
        while (true) {
            // Enforce the deadline before each poll so a snapshot that only turns Ready after the
            // timeout is reported as a timeout rather than a late success.
            if (System.nanoTime() - startNanos >= timeoutNanos) {
                throw SandboxReadyTimeoutException(
                    "Snapshot $snapshotId did not become ready within ${timeout.seconds}s ($attempt attempts)",
                )
            }
            attempt++
            val snapshot = getSnapshot(snapshotId)
            when (snapshot.status.state) {
                SnapshotState.READY -> {
                    // getSnapshot itself may block past the deadline on a slow server; only accept
                    // READY if we are still within the timeout, otherwise surface a timeout.
                    if (System.nanoTime() - startNanos >= timeoutNanos) {
                        throw SandboxReadyTimeoutException(
                            "Snapshot $snapshotId did not become ready within ${timeout.seconds}s ($attempt attempts)",
                        )
                    }
                    logger.info("Snapshot {} is ready after {} attempts", snapshotId, attempt)
                    return snapshot
                }
                SnapshotState.FAILED -> {
                    val detail = snapshot.status.message ?: snapshot.status.reason ?: "no detail provided"
                    throw SnapshotFailedException("Snapshot $snapshotId failed: $detail")
                }
                else ->
                    logger.debug(
                        "Snapshot {} not ready yet (state: {}, attempt #{})",
                        snapshotId,
                        snapshot.status.state,
                        attempt,
                    )
            }

            // Sleep for at most the remaining window so we keep polling until the real deadline
            // instead of giving up a full interval early, and never sleep past it.
            val remainingNanos = timeoutNanos - (System.nanoTime() - startNanos)
            if (remainingNanos > 0) {
                TimeUnit.NANOSECONDS.sleep(minOf(pollingInterval.toNanos(), remainingNanos))
            }
        }
    }

    /**
     * Closes this resource, relinquishing any underlying resources.
     *
     * This method closes the local HTTP client resources associated with this sandbox manager instance.
     */
    override fun close() {
        try {
            httpClientProvider.close()
        } catch (e: Exception) {
            logger.warn("Error closing resources", e)
        }
    }

    class Builder internal constructor() {
        /**
         * Connection config
         */
        private var connectionConfig: ConnectionConfig? = null

        fun connectionConfig(connectionConfig: ConnectionConfig): Builder {
            this.connectionConfig = connectionConfig
            return this
        }

        /**
         * Creates the sandbox manager with the configured parameters.
         *
         * @return Fully configured SandboxManager instance
         * @throws InvalidArgumentException if required configuration is missing or invalid
         * @throws SandboxException if manager creation fails
         */
        fun build(): SandboxManager {
            return SandboxManager.create(
                connectionConfig = connectionConfig ?: ConnectionConfig.builder().build(),
            )
        }
    }
}
