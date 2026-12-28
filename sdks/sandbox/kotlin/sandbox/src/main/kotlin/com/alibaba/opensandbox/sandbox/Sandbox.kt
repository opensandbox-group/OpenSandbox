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
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxInternalException
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxReadyTimeoutException
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContent
import com.alibaba.opensandbox.sandbox.domain.models.diagnostics.DiagnosticContext
import com.alibaba.opensandbox.sandbox.domain.models.execd.DEFAULT_EGRESS_PORT
import com.alibaba.opensandbox.sandbox.domain.models.execd.DEFAULT_EXECD_PORT
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PlatformSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxImageSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxLifecycle
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxOrigin
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotMode
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import com.alibaba.opensandbox.sandbox.domain.services.Commands
import com.alibaba.opensandbox.sandbox.domain.services.CredentialVault
import com.alibaba.opensandbox.sandbox.domain.services.Diagnostics
import com.alibaba.opensandbox.sandbox.domain.services.Egress
import com.alibaba.opensandbox.sandbox.domain.services.Filesystem
import com.alibaba.opensandbox.sandbox.domain.services.Health
import com.alibaba.opensandbox.sandbox.domain.services.IdentityFilesystem
import com.alibaba.opensandbox.sandbox.domain.services.IsolationService
import com.alibaba.opensandbox.sandbox.domain.services.Metrics
import com.alibaba.opensandbox.sandbox.domain.services.Sandboxes
import com.alibaba.opensandbox.sandbox.infrastructure.factory.AdapterFactory
import com.alibaba.opensandbox.sandbox.internal.LifecycleMetricsReporter
import com.alibaba.opensandbox.sandbox.internal.isCausedByInterruption
import org.slf4j.LoggerFactory
import java.time.Duration
import java.time.OffsetDateTime

/**
 * Sandbox lifecycle, filesystem, command execution, and monitoring.
 *
 * ## Usage Example
 *
 * ```kotlin
 * // Create and configure a sandbox
 * val sandbox = Sandbox.builder()
 *     .image("python:3.11")
 *     .resource(mapOf("cpu" to "1", "memory" to "500Mi"))
 *     .timeout(Duration.ofMinutes(30))
 *     .build()
 *
 * // Use the sandbox
 * sandbox.files().writeFile("script.py", "print('Hello World')")
 * val result = sandbox.commands().run("python script.py")
 * println(result.logs.stdout.firstOrNull()?.text) // Output: Hello World
 *
 * // Always clean up resources
 * sandbox.kill()
 * sandbox.close()
 * ```
 *
 */
class Sandbox internal constructor(
    val id: String,
    private val sandboxService: Sandboxes,
    private val fileSystemService: Filesystem,
    private val commandService: Commands,
    private val healthService: Health,
    private val metricsService: Metrics,
    private val egressService: Egress,
    private val credentialVaultService: CredentialVault,
    private val isolatedService: IsolationService,
    private val customHealthCheck: ((sandbox: Sandbox) -> Boolean)? = null,
    private val httpClientProvider: HttpClientProvider,
    private val diagnosticsService: Diagnostics,
    val origin: String = SandboxOrigin.UNKNOWN,
) : AutoCloseable {
    private val logger = LoggerFactory.getLogger(Sandbox::class.java)

    fun files() = fileSystemService

    /**
     * Returns an independent filesystem client using explicit Linux credentials.
     * Unsupported servers fail without falling back to the default identity.
     *
     * @throws UnsupportedOperationException if the configured filesystem does not support identity scoping
     * @throws IllegalArgumentException if uid or gid is outside 0..4294967294
     */
    fun filesWithIdentity(
        uid: Long,
        gid: Long,
    ): Filesystem {
        val adapter =
            fileSystemService as? IdentityFilesystem
                ?: throw UnsupportedOperationException(
                    "The selected filesystem adapter does not support execution identity",
                )
        return adapter.withIdentity(uid, gid)
    }

    fun commands() = commandService

    fun metrics() = metricsService

    /**
     * Provides access to sandbox-scoped Credential Vault operations.
     *
     * Direct sidecar sandboxes write straight to the sandbox egress sidecar and
     * preserve endpoint routing/auth headers resolved for this sandbox.
     * Template-backed sandboxes route through the lifecycle control plane
     * (OSEP-0022): the server relays vault revisions to the egress-held vault
     * over the FastPath handler relay, so the ack is synchronous and values
     * never appear on any read. A 412 patch failure means another writer won
     * the revision — re-read and retry with the fresh `expectedRevision`.
     */
    fun credentialVault(): CredentialVault = credentialVaultService

    fun diagnostics() = diagnosticsService

    fun isolation() = isolatedService

    fun httpClientProvider() = httpClientProvider

    companion object {
        private val logger = LoggerFactory.getLogger(Sandbox::class.java)

        /**
         * Creates a new [Builder] for fluent sandbox configuration.
         *
         * @return A new Builder instance
         */
        @JvmStatic
        fun builder(): Builder = Builder()

        /**
         * Creates a new [Connector] for fluent sandbox configuration.
         *
         * @return A new Connector instance
         */
        @JvmStatic
        fun connector(): Connector = Connector()

        @JvmStatic
        fun resumer(): Resumer = Resumer()

        /**
         * Creates a new [TemplateLauncher] for creating a sandbox from a fsb
         * golden-image template.
         *
         * @return A new TemplateLauncher instance
         */
        @JvmStatic
        fun fromTemplate(): TemplateLauncher = TemplateLauncher()

        /**
         * Initialization result indicating the type of sandbox being initialized.
         */
        private sealed class InitializationResult {
            abstract val id: String

            data class NewSandbox(override val id: String) : InitializationResult()

            data class ExistingSandbox(override val id: String) : InitializationResult()
        }

        /**
         * Common initialization logic for create, connect, and resume operations.
         *
         * @param operationName Operation name for logging
         * @param connectionConfig Connection configuration
         * @param initializationConnectionConfig Optional configuration used only by [initAction]
         * @param healthCheck Custom health check function
         * @param timeout Timeout for readiness check
         * @param healthCheckPollingInterval Polling interval for health check
         * @param origin Known sandbox origin before endpoint lookup (e.g. template-based creation);
         * the server-reported `OPEN-SANDBOX-ORIGIN` header takes precedence when present
         * @param initAction Initialization action that returns the sandbox ID and type
         * @return Fully initialized Sandbox instance
         * @throws SandboxException if initialization fails
         */
        private fun initializeSandbox(
            operationName: String,
            connectionConfig: ConnectionConfig,
            initializationConnectionConfig: ConnectionConfig? = null,
            healthCheck: ((Sandbox) -> Boolean)?,
            timeout: Duration,
            healthCheckPollingInterval: Duration,
            skipHealthCheck: Boolean,
            execdPort: Int = DEFAULT_EXECD_PORT,
            origin: String = SandboxOrigin.UNKNOWN,
            onCreateRollback: ((String, Throwable?) -> Unit)? = null,
            initAction: (Sandboxes) -> InitializationResult,
        ): Sandbox {
            logger.info("Starting {} operation", operationName)

            val httpClientProvider = HttpClientProvider(connectionConfig)
            val factory = AdapterFactory(httpClientProvider)
            val initializationProvider = initializationConnectionConfig?.let(::HttpClientProvider)
            val initializationFactory = initializationProvider?.let(::AdapterFactory) ?: factory
            var initResult: InitializationResult? = null
            var sandboxService: Sandboxes? = null
            var initializationSandboxService: Sandboxes? = null

            try {
                initializationSandboxService = initializationFactory.createSandboxes()
                initResult = initAction(initializationSandboxService)
                sandboxService =
                    if (initializationProvider == null) {
                        initializationSandboxService
                    } else {
                        factory.createSandboxes()
                    }

                val sandboxId = initResult.id

                val budget =
                    if (initResult is InitializationResult.ExistingSandbox) {
                        ReadinessBudget(
                            timeout,
                            healthCheckPollingInterval,
                        )
                    } else {
                        null
                    }
                val endpointService = sandboxService

                fun resolveEndpoint(port: Int): SandboxEndpoint {
                    val action = { endpointService.getSandboxEndpoint(sandboxId, port, connectionConfig.useServerProxy) }
                    return budget?.endpoint(action) ?: action()
                }
                val execdEndpoint = resolveEndpoint(execdPort)
                // The server-reported origin is authoritative: template-backed sandboxes
                // (fsb golden images, including snapshot restores) have no egress sidecar,
                // so their egress policy is routed through the lifecycle control plane.
                val sandboxOrigin = execdEndpoint.origin ?: origin
                val egressStack =
                    if (sandboxOrigin == SandboxOrigin.TEMPLATE) {
                        logger.info(
                            "Sandbox {} is template-backed; routing egress policy through the lifecycle control plane",
                            sandboxId,
                        )
                        factory.createNetworkPolicyStack(sandboxId)
                    } else {
                        factory.createEgressStack(resolveEndpoint(DEFAULT_EGRESS_PORT))
                    }
                val fileSystemService = factory.createFilesystem(execdEndpoint)
                val commandService = factory.createCommands(execdEndpoint)
                val metricsService = factory.createMetrics(execdEndpoint)
                val healthService = factory.createHealth(execdEndpoint)
                val diagnosticsService = factory.createDiagnostics()
                val isolatedService = factory.createIsolatedSessions(execdEndpoint)

                val sandbox =
                    Sandbox(
                        id = sandboxId,
                        sandboxService = sandboxService,
                        fileSystemService = fileSystemService,
                        commandService = commandService,
                        metricsService = metricsService,
                        healthService = healthService,
                        egressService = egressStack.egress,
                        credentialVaultService = egressStack.credentialVault,
                        isolatedService = isolatedService,
                        customHealthCheck = healthCheck,
                        httpClientProvider = httpClientProvider,
                        diagnosticsService = diagnosticsService,
                        origin = sandboxOrigin,
                    )

                if (!skipHealthCheck) {
                    sandbox.checkReady(budget ?: ReadinessBudget(timeout, healthCheckPollingInterval))
                    logger.info("{} operation completed for sandbox {}", operationName, sandboxId)
                } else {
                    logger.info(
                        "{} operation completed for sandbox {} (skipHealthCheck=true, sandbox may not be ready yet)",
                        operationName,
                        sandboxId,
                    )
                }

                return sandbox
            } catch (failure: Throwable) {
                // InterruptedException clears the thread flag when thrown. Keep cleanup RPCs
                // usable by restoring the flag only after remote/local resources are released.
                val restoreInterrupt = Thread.interrupted() || failure.isCausedByInterruption()
                try {
                    val cleanupSandboxService = sandboxService ?: initializationSandboxService
                    if (initResult is InitializationResult.NewSandbox && cleanupSandboxService != null) {
                        var killFailure: Throwable? = null
                        try {
                            logger.warn(
                                "Sandbox creation failed during initialization. Attempting to terminate zombie sandbox: {}",
                                initResult.id,
                            )
                            cleanupSandboxService.killSandbox(initResult.id)
                        } catch (cleanupFailure: Throwable) {
                            killFailure = cleanupFailure
                            logger.error(
                                "Failed to clean up sandbox {} after creation failure",
                                initResult.id,
                                cleanupFailure,
                            )
                            failure.addSuppressed(cleanupFailure)
                        } finally {
                            onCreateRollback?.invoke(initResult.id, killFailure)
                        }
                    }

                    try {
                        httpClientProvider.close()
                    } catch (cleanupFailure: Throwable) {
                        failure.addSuppressed(cleanupFailure)
                    }
                } finally {
                    if (restoreInterrupt) {
                        Thread.currentThread().interrupt()
                    }
                }

                when (failure) {
                    is InterruptedException -> throw failure
                    is Error -> throw failure
                    is SandboxException -> throw failure
                    else -> {
                        logger.error("Unexpected exception during {}", operationName, failure)
                        throw SandboxInternalException(
                            message = "Failed to $operationName: ${failure.message}",
                            cause = failure,
                        )
                    }
                }
            } finally {
                try {
                    initializationProvider?.close()
                } catch (cleanupFailure: Throwable) {
                    logger.warn("Failed to close initialization HTTP client", cleanupFailure)
                }
            }
        }

        /**
         * Creates a sandbox instance with the provided configuration.
         *
         * @param imageSpec Container image specification
         * @param entrypoint Sandbox entrypoint command
         * @param env Environment variables (optional)
         * @param metadata Metadata for the sandbox (optional)
         * @param timeout Sandbox timeout (automatic termination time)
         * @param readyTimeout Timeout for waiting for sandbox readiness
         * @param resource Resource limits (optional)
         * @param networkPolicy Optional outbound network policy (egress)
         * @param credentialProxy Optional Credential Vault proxy startup settings
         * @param secureAccess Whether to enable secured access for sandbox endpoints
         * @param connectionConfig Connection configuration
         * @param healthCheck Custom health check function (optional)
         * @param healthCheckPollingInterval Polling interval for readiness/health check
         * @param extensions Optional extension parameters for server-side customized behaviors
         * @param volumes Optional list of volume mounts for persistent storage
         * @param lifecycle Optional pre-start and periodic lifecycle hooks
         * @return Fully configured and ready Sandbox instance
         * @throws SandboxException if sandbox creation or initialization fails
         */
        private fun create(
            imageSpec: SandboxImageSpec?,
            entrypoint: List<String>?,
            snapshotId: String?,
            env: Map<String, String>,
            metadata: Map<String, String>,
            timeout: Duration?,
            readyTimeout: Duration,
            resource: Map<String, String>,
            platform: PlatformSpec?,
            networkPolicy: NetworkPolicy?,
            credentialProxy: CredentialProxyConfig?,
            secureAccess: Boolean,
            connectionConfig: ConnectionConfig,
            initializationConnectionConfig: ConnectionConfig? = null,
            healthCheck: ((Sandbox) -> Boolean)? = null,
            healthCheckPollingInterval: Duration,
            extensions: Map<String, String>,
            skipHealthCheck: Boolean,
            volumes: List<Volume>?,
            resourceRequests: Map<String, String>? = null,
            lifecycle: SandboxLifecycle? = null,
            onCreateRollback: ((String, Throwable?) -> Unit)? = null,
        ): Sandbox {
            val timeoutLabel = if (timeout != null) "${timeout.seconds}s" else "manual-cleanup"
            val startupSource = imageSpec?.image ?: snapshotId
            val started = System.nanoTime()
            var createdSandboxId: String? = null
            try {
                val sandbox =
                    initializeSandbox(
                        operationName = "create sandbox with startup source $startupSource (timeout: $timeoutLabel)",
                        connectionConfig = connectionConfig,
                        initializationConnectionConfig = initializationConnectionConfig,
                        onCreateRollback = onCreateRollback,
                        healthCheck = healthCheck,
                        timeout = readyTimeout,
                        healthCheckPollingInterval = healthCheckPollingInterval,
                        skipHealthCheck = skipHealthCheck,
                    ) { sandboxService ->
                        val response =
                            sandboxService.createSandbox(
                                spec = imageSpec,
                                entrypoint = entrypoint,
                                env = env,
                                metadata = metadata,
                                timeout = timeout,
                                resource = resource,
                                networkPolicy = networkPolicy,
                                credentialProxy = credentialProxy,
                                extensions = extensions,
                                volumes = volumes,
                                platform = platform,
                                secureAccess = secureAccess,
                                snapshotId = snapshotId,
                                resourceRequests = resourceRequests,
                                lifecycle = lifecycle,
                            )
                        createdSandboxId = response.id
                        InitializationResult.NewSandbox(response.id)
                    }
                LifecycleMetricsReporter.reportSandboxCreate(
                    connectionConfig = connectionConfig,
                    sandboxId = sandbox.id,
                    image = startupSource,
                    createDurationMs = elapsedMillis(started),
                    success = true,
                )
                return sandbox
            } catch (e: Throwable) {
                LifecycleMetricsReporter.reportSandboxCreate(
                    connectionConfig = connectionConfig,
                    sandboxId = createdSandboxId,
                    image = startupSource,
                    createDurationMs = elapsedMillis(started),
                    success = false,
                )
                throw e
            }
        }

        private fun elapsedMillis(startNanos: Long): Long {
            val elapsed = (System.nanoTime() - startNanos) / 1_000_000L
            return if (elapsed < 0L) 0L else elapsed
        }

        /**
         * Creates a sandbox instance from a fsb golden-image template.
         *
         * Template mode fixes the workload shape on the server: only metadata,
         * network policy and extensions may accompany the template id, and the
         * timeout is required.
         *
         * @param templateId Unique identifier of a `Succeeded` template owned by the requester
         * @param timeout Sandbox lifetime. Required in template mode.
         * @param readyTimeout Timeout for waiting for sandbox readiness
         * @param metadata Metadata for the sandbox
         * @param networkPolicy Optional outbound network policy (egress)
         * @param extensions Optional extension parameters for server-side customized behaviors
         * @param idlePolicy Optional idle behavior (OSEP-0024, fast-sandbox only)
         * @param env Runtime environment overrides for new commands/sessions
         * @param secureAccess Whether to enable secured access for sandbox endpoints
         * @param connectionConfig Connection configuration
         * @param healthCheck Custom health check function (optional)
         * @param healthCheckPollingInterval Polling interval for readiness/health check
         * @param skipHealthCheck When true, do NOT wait for sandbox readiness
         * @return Fully configured and ready Sandbox instance
         * @throws SandboxException if sandbox creation or initialization fails
         */
        private fun createFromTemplate(
            templateId: String,
            timeout: Duration,
            readyTimeout: Duration,
            metadata: Map<String, String>,
            networkPolicy: NetworkPolicy?,
            extensions: Map<String, String>,
            idlePolicy: IdlePolicy?,
            env: Map<String, String>,
            secureAccess: Boolean,
            connectionConfig: ConnectionConfig,
            healthCheck: ((Sandbox) -> Boolean)?,
            healthCheckPollingInterval: Duration,
            skipHealthCheck: Boolean,
        ): Sandbox {
            val started = System.nanoTime()
            var createdSandboxId: String? = null
            try {
                val sandbox =
                    initializeSandbox(
                        operationName = "create sandbox from template $templateId (timeout: ${timeout.seconds}s)",
                        connectionConfig = connectionConfig,
                        healthCheck = healthCheck,
                        timeout = readyTimeout,
                        healthCheckPollingInterval = healthCheckPollingInterval,
                        skipHealthCheck = skipHealthCheck,
                        origin = SandboxOrigin.TEMPLATE,
                    ) { sandboxService ->
                        val response =
                            sandboxService.createSandboxFromTemplate(
                                templateId = templateId,
                                timeout = timeout,
                                metadata = metadata,
                                networkPolicy = networkPolicy,
                                extensions = extensions,
                                idlePolicy = idlePolicy,
                                env = env,
                                secureAccess = secureAccess,
                            )
                        createdSandboxId = response.id
                        InitializationResult.NewSandbox(response.id)
                    }
                LifecycleMetricsReporter.reportSandboxCreate(
                    connectionConfig = connectionConfig,
                    sandboxId = sandbox.id,
                    image = "template:$templateId",
                    createDurationMs = elapsedMillis(started),
                    success = true,
                )
                return sandbox
            } catch (e: Throwable) {
                LifecycleMetricsReporter.reportSandboxCreate(
                    connectionConfig = connectionConfig,
                    sandboxId = createdSandboxId,
                    image = "template:$templateId",
                    createDurationMs = elapsedMillis(started),
                    success = false,
                )
                throw e
            }
        }

        /**
         * Connects to an existing sandbox instance by ID.
         *
         * This method allows you to reconnect to a previously created sandbox that
         * is still running, enabling you to resume work or share sandbox access.
         *
         * @param sandboxId Unique identifier of the existing sandbox
         * @return Connected Sandbox instance
         * @throws SandboxException if connection fails
         */
        private fun connect(
            sandboxId: String,
            connectionConfig: ConnectionConfig,
            healthCheck: ((Sandbox) -> Boolean)? = null,
            connectTimeout: Duration,
            healthCheckPollingInterval: Duration,
            skipHealthCheck: Boolean,
            execdPort: Int = DEFAULT_EXECD_PORT,
        ): Sandbox {
            return initializeSandbox(
                operationName = "connect to sandbox $sandboxId",
                connectionConfig = connectionConfig,
                healthCheck = healthCheck,
                timeout = connectTimeout,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
                execdPort = execdPort,
            ) { _ ->
                InitializationResult.ExistingSandbox(sandboxId)
            }
        }

        /**
         * Resumes a paused sandbox and waits until it becomes healthy.
         *
         * This method performs the following steps:
         * 1. Calls the server-side resume operation to transition the sandbox back to RUNNING.
         * 2. Re-resolves the execd endpoint (it may change across pause/resume on some backends).
         * 3. Rebuilds service adapters bound to the endpoint.
         * 4. Waits for readiness/health with polling until [resumeTimeout] elapses.
         *
         * @param sandboxId Sandbox ID to resume
         * @param connectionConfig Connection configuration
         * @param healthCheck Optional custom health check; falls back to [Sandbox.ping]
         * @param resumeTimeout Max time to wait for the sandbox to become ready after resuming
         * @param healthCheckPollingInterval Polling interval for readiness/health check
         * @return Resumed Sandbox instance
         * @throws SandboxException if resume or readiness check fails
         */
        private fun resume(
            sandboxId: String,
            connectionConfig: ConnectionConfig,
            healthCheck: ((Sandbox) -> Boolean)? = null,
            resumeTimeout: Duration,
            timeout: Duration?,
            healthCheckPollingInterval: Duration,
            skipHealthCheck: Boolean,
        ): Sandbox {
            return initializeSandbox(
                operationName = "resume sandbox $sandboxId",
                connectionConfig = connectionConfig,
                healthCheck = healthCheck,
                timeout = resumeTimeout,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
            ) { sandboxService ->
                if (timeout == null) {
                    sandboxService.resumeSandbox(sandboxId)
                } else {
                    sandboxService.resumeSandbox(sandboxId, timeout)
                }
                InitializationResult.ExistingSandbox(sandboxId)
            }
        }
    }

    /**
     * Gets the current status of this sandbox.
     *
     * @return Current sandbox status including state and metadata
     * @throws SandboxException if status cannot be retrieved
     */
    fun getInfo(): SandboxInfo {
        return sandboxService.getSandboxInfo(id)
    }

    /**
     * Gets the public endpoint for a sandbox service port.
     *
     * @param port The port number to get the endpoint for
     * @return Endpoint address and request headers for the service
     * @throws SandboxException if the endpoint cannot be resolved
     */
    fun getEndpoint(port: Int): SandboxEndpoint {
        return sandboxService.getSandboxEndpoint(id, port, httpClientProvider.config.useServerProxy)
    }

    /**
     * Gets a signed endpoint for a service port with an OSEP-0011 route token.
     *
     * @param port The port number to get the endpoint for
     * @param expires Unix epoch seconds for the signed route token expiry
     * @return Signed endpoint information
     */
    fun getSignedEndpoint(
        port: Int,
        expires: Long,
    ): SandboxEndpoint {
        return sandboxService.getSignedSandboxEndpoint(id, port, expires, httpClientProvider.config.useServerProxy)
    }

    /**
     * Gets current resource metrics (CPU/memory) for this sandbox.
     *
     * @return Latest reported metrics snapshot
     */
    fun getMetrics(): SandboxMetrics {
        return metricsService.getMetrics(id)
    }

    /** Gets the sandbox's runtime backend and diagnostic identifiers. */
    fun getDiagnosticContext(): DiagnosticContext {
        return diagnosticsService.getContext(id)
    }

    /**
     * Gets diagnostic log content for this sandbox.
     *
     * @param scope Required diagnostic scope such as "container", "lifecycle", or "all"
     * @return Diagnostic log content descriptor
     * @throws SandboxException if the operation fails
     */
    fun getDiagnosticLogs(scope: String): DiagnosticContent {
        return diagnosticsService.getLogs(id, scope)
    }

    /**
     * Gets diagnostic event content for this sandbox.
     *
     * @param scope Required diagnostic scope such as "runtime", "lifecycle", or "all"
     * @return Diagnostic event content descriptor
     * @throws SandboxException if the operation fails
     */
    fun getDiagnosticEvents(scope: String): DiagnosticContent {
        return diagnosticsService.getEvents(id, scope)
    }

    /**
     * Set the sandbox expiration time.
     *
     * The new expiration time will be set to the current time plus the provided duration.
     * This may shorten or extend the remaining lifetime. The creation-time
     * server timeout limit does not apply.
     *
     * @param timeout Duration to add to the current time to set the new expiration
     * @throws SandboxException if the operation fails
     */
    fun renew(timeout: Duration): SandboxRenewResponse {
        logger.info("Renew sandbox {} timeout, estimated expiration to {}", id, OffsetDateTime.now().plus(timeout))
        return sandboxService.renewSandboxExpiration(id, OffsetDateTime.now().plus(timeout))
    }

    /**
     * Patches sandbox metadata.
     *
     * Non-null values add or replace keys. Null values delete keys.
     */
    fun patchMetadata(patch: Map<String, String?>): SandboxInfo {
        return sandboxService.patchSandboxMetadata(id, patch)
    }

    /**
     * Creates a snapshot from this sandbox.
     *
     * @param name Optional human-readable snapshot name
     */
    @JvmOverloads
    fun createSnapshot(name: String? = null): SnapshotInfo = sandboxService.createSnapshot(id, name)

    /**
     * Creates a snapshot with an explicit mode.
     *
     * @param name Optional human-readable snapshot name
     * @param mode What the snapshot persists: [SnapshotMode.FULL] (the server
     * default when null) or [SnapshotMode.ROOTFS_ONLY] (writable filesystem
     * only, fast-sandbox backend). Restoring a
     * rootfs-only snapshot cold-boots a fresh sandbox and re-runs the entrypoint.
     */
    fun createSnapshot(
        name: String?,
        mode: String?,
    ): SnapshotInfo = sandboxService.createSnapshot(id, name, mode)

    /**
     * Gets current egress policy for this sandbox.
     *
     * @throws SandboxException if operation fails
     */
    fun getEgressPolicy(): NetworkPolicy {
        return egressService.getPolicy()
    }

    /**
     * Replaces matching (case-insensitive target, sorted ports) scopes; first patch rule wins, defaultAction stays.
     *
     * @throws SandboxException if operation fails
     */
    fun patchEgressRules(rules: List<NetworkRule>) {
        egressService.patchRules(rules)
    }

    /**
     * Deletes by target (domain, wildcard, IP, CIDR, or empty for port-only rules); misses and defaultAction are unchanged.
     *
     * @throws SandboxException if operation fails
     */
    fun deleteEgressRules(targets: List<String>) {
        egressService.deleteRules(targets)
    }

    /**
     * Pauses the sandbox while preserving its state.
     *
     * The sandbox will transition to PAUSED state and can be resumed later.
     * All running processes will be suspended.
     *
     * @throws SandboxException if pause operation fails
     */
    fun pause() {
        logger.info("Pausing sandbox: {}", id)
        sandboxService.invalidateEndpointCache(id)
        sandboxService.pauseSandbox(id)
    }

    /**
     * Request irreversible termination of the remote sandbox. Returns when deletion is accepted;
     * runtime cleanup may continue afterward.
     *
     * Note: This method does NOT close the local `Sandbox` object resources (like connection pools).
     * You should call `close()` or use a try-with-resources block to clean up local resources.
     *
     * @throws SandboxException if termination fails
     */
    fun kill() {
        sandboxService.invalidateEndpointCache(id)
        sandboxService.killSandbox(id)
    }

    /**
     * Closes this resource, relinquishing any underlying resources.
     *
     * This method closes the local HTTP client resources associated with this sandbox instance.
     * It does **NOT** terminate the remote sandbox instance. If you wish to terminate the remote
     * sandbox, call [kill] before closing.
     *
     * If this sandbox was created with a user-managed (shared) connection pool, the pool will NOT be closed.
     * If it was created with a default (dedicated) pool, the pool will be evicted and destroyed.
     */
    override fun close() {
        try {
            httpClientProvider.close()
        } catch (e: Exception) {
            logger.warn("Error closing resources", e)
        }
    }

    /**
     * Waits for the sandbox to pass a custom health check with polling.
     * Custom checks run on the calling thread and cannot be interrupted by this timeout.
     *
     * @param timeout Maximum time to wait for health check to pass
     * @param pollingInterval Time between health check attempts
     * @throws InvalidArgumentException if pollingInterval is negative or zero
     * @throws SandboxReadyTimeoutException if health check doesn't pass within timeout
     * @throws SandboxApiException if the built-in ping is answered with 401 or 403
     * @throws SandboxException if health check fails
     */
    fun checkReady(
        timeout: Duration,
        pollingInterval: Duration,
    ) {
        if (pollingInterval.isNegative || pollingInterval.isZero) {
            throw InvalidArgumentException(
                message = "Ready polling interval must be positive, got: $pollingInterval",
            )
        }
        checkReady(ReadinessBudget(timeout, pollingInterval))
    }

    private fun checkReady(budget: ReadinessBudget) {
        val healthCheck = customHealthCheck
        budget.health(
            context = "domain=${httpClientProvider.config.getDomain()}, useServerProxy=${httpClientProvider.config.useServerProxy}",
            failOnAuthRejection = healthCheck == null,
        ) {
            healthCheck?.invoke(this) ?: healthService.ping(id)
        }
    }

    /**
     * Checks if the sandbox is healthy and responsive.
     *
     * @return true if sandbox is healthy, false otherwise
     */
    fun isHealthy(): Boolean {
        return customHealthCheck?.invoke(this) ?: ping()
    }

    /**
     * Ping execd
     *
     * @return `true` if execd is reachable and healthy.
     */
    fun ping(): Boolean {
        return try {
            healthService.ping(id)
        } catch (e: SandboxApiException) {
            logger.debug("Health check rejected for sandbox {}", id, e)
            false
        }
    }

    /** Connects to an existing sandbox. */
    class Connector internal constructor() {
        /**
         * Sandbox ID to connect to
         */
        private var sandboxId: String? = null

        /**
         * Connection config
         */
        private var connectionConfig: ConnectionConfig? = null

        /**
         * Health check logic
         */
        private var healthCheck: ((Sandbox) -> Boolean)? = null

        /**
         * Max time to wait for the sandbox to become ready after connecting
         */
        private var connectTimeout: Duration = Duration.ofSeconds(30)

        /**
         * Polling interval for readiness/health check while waiting for resume
         */
        private var healthCheckPollingInterval: Duration = Duration.ofMillis(200)

        /**
         * When true, do NOT wait for sandbox readiness/health during [connect].
         *
         * Default is false (wait until ready).
         */
        private var skipHealthCheck: Boolean = false

        /**
         * Custom execd port. Defaults to [DEFAULT_EXECD_PORT] (44772) when not set.
         */
        private var execdPort: Int = DEFAULT_EXECD_PORT

        /**
         * Sets the sandbox ID to connect to.
         *
         * @param sandboxId ID of the existing sandbox
         */
        fun sandboxId(sandboxId: String): Connector {
            this.sandboxId = sandboxId
            return this
        }

        fun healthCheck(healthCheck: (Sandbox) -> Boolean): Connector {
            this.healthCheck = healthCheck
            return this
        }

        fun connectionConfig(connectionConfig: ConnectionConfig): Connector {
            this.connectionConfig = connectionConfig
            return this
        }

        /**
         * Total budget for endpoint publication and health checks.
         * See [Sandbox.checkReady] for custom health-check timeout limits.
         */
        fun connectTimeout(timeout: Duration): Connector {
            if (timeout.isNegative || timeout.isZero) {
                throw InvalidArgumentException(
                    message = "Connect timeout must be positive, got: $timeout",
                )
            }
            this.connectTimeout = timeout
            return this
        }

        /**
         * Sets the polling interval used while waiting for readiness after connecting.
         */
        fun healthCheckPollingInterval(pollingInterval: Duration): Connector {
            if (pollingInterval.isNegative || pollingInterval.isZero) {
                throw InvalidArgumentException(
                    message = "Ready polling interval must be positive, got: $pollingInterval",
                )
            }
            this.healthCheckPollingInterval = pollingInterval
            return this
        }

        /**
         * Skip health checks; required endpoints are still resolved.
         */
        @JvmOverloads
        fun skipHealthCheck(skip: Boolean = true): Connector {
            this.skipHealthCheck = skip
            return this
        }

        /**
         * Sets the execd port used to communicate with the sandbox.
         *
         * Defaults to [DEFAULT_EXECD_PORT] (44772) when not set.
         */
        fun execdPort(port: Int): Connector {
            this.execdPort = port
            return this
        }

        /**
         * Connects to the existing sandbox with the configured parameters.
         *
         * @return Connected Sandbox instance
         * @throws InvalidArgumentException if required configuration is missing or invalid
         * @throws SandboxException if sandbox connection fails
         */
        fun connect(): Sandbox {
            val id =
                sandboxId ?: throw InvalidArgumentException(
                    message = "Sandbox ID must be specified",
                )
            return connect(
                sandboxId = id,
                connectionConfig = connectionConfig ?: ConnectionConfig.builder().build(),
                healthCheck = healthCheck,
                connectTimeout = connectTimeout,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
                execdPort = execdPort,
            )
        }
    }

    /**
     * Fluent builder for creating and configuring sandbox instances.
     *
     * This class provides a type-safe, fluent interface for configuring all aspects
     * of sandbox creation, from sandbox images and resource limits to environment
     * variables and lifecycle settings.
     *
     * ## Basic Usage
     *
     * ```kotlin
     * val sandbox = Sandbox.builder()
     *     .image("python:3.11")
     *     .build()
     * ```
     *
     * ## Advanced Configuration
     *
     * ```kotlin
     * val sandbox = Sandbox.builder()
     *     .image("myregistry.com/app:latest")
     *     .imageAuth("username", "password")
     *     .entrypoint("python", "-u", "app.py")
     *     .resource {
     *         put("cpu", "1000m")
     *         put("memory", "2Gi")
     *     }
     *     .env {
     *         put("LOG_LEVEL", "info")
     *     }
     *     .metadata {
     *         put("project", "my-project")
     *         put("team", "backend")
     *     }
     *     .timeout(Duration.ofMinutes(30))
     *     .readyTimeout(Duration.ofSeconds(120))
     *     .build()
     * ```
     */
    class Builder internal constructor() {
        internal var onCreateRollback: ((String, Throwable?) -> Unit)? = null

        /**
         * Image config
         */
        private var imageSpec: SandboxImageSpec? = null
        private var snapshotId: String? = null

        /**
         * Sandbox entrypoint
         */
        private var entrypoint: List<String>? = null

        /**
         * Resource limits with image/snapshot defaults (`cpu=1`, `memory=2Gi`), evaluated at call time.
         */
        private val resource = mutableMapOf("cpu" to "1", "memory" to "2Gi")

        /**
         * Explicitly configured resource limits for pool-only allocation, evaluated at call time.
         */
        private val poolResource = mutableMapOf<String, String>()

        /**
         * Resource requests (guaranteed minimums) for Burstable QoS.
         */
        private var resourceRequests: MutableMap<String, String>? = null

        /**
         * Env
         */
        private val env = mutableMapOf<String, String>()

        /**
         * Metadata
         */
        private val metadata = mutableMapOf<String, String>()

        /**
         * Optional extension parameters for server-side custom behaviors.
         *
         * This map is treated as opaque and is sent to the server as-is.
         * Prefer namespaced keys (e.g. `storage.id`) to avoid collisions.
         */
        private val extensions = mutableMapOf<String, String>()

        /**
         * Optional outbound network policy (egress).
         */
        private var networkPolicy: NetworkPolicy? = null

        /**
         * Optional Credential Vault proxy startup settings.
         */
        private var credentialProxy: CredentialProxyConfig? = null

        /**
         * Enables secured access for sandbox endpoints.
         */
        private var secureAccess: Boolean = false

        /**
         * Optional runtime platform constraint used for sandbox provisioning.
         */
        private var platform: PlatformSpec? = null

        /** Optional pre-start and periodic lifecycle hooks. */
        private var lifecycle: SandboxLifecycle? = null

        /**
         * Optional list of volume mounts for persistent storage.
         */
        private val volumes = mutableListOf<Volume>()

        /**
         * Lifecycle config
         */
        private var timeout: Duration? = Duration.ofSeconds(600)
        private var readyTimeout: Duration = Duration.ofSeconds(30)
        private var healthCheckPollingInterval: Duration = Duration.ofMillis(200)
        private var healthCheck: ((Sandbox) -> Boolean)? = null

        /**
         * When true, do NOT wait for sandbox readiness/health during [build].
         *
         * Default is false (wait until ready).
         */
        private var skipHealthCheck: Boolean = false

        /**
         * Connection config
         */
        private var connectionConfig: ConnectionConfig? = null
        private var initializationConnectionConfig: ConnectionConfig? = null

        /**
         * Sets the sandbox image for the sandbox.
         *
         * @param image Sandbox image reference (e.g., "ubuntu:22.04", "python:3.11")
         * @throws InvalidArgumentException if image is blank
         */
        fun image(image: String): Builder {
            if (image.isBlank()) {
                throw InvalidArgumentException(
                    message = "Image cannot be blank",
                )
            }
            this.imageSpec =
                SandboxImageSpec.builder()
                    .image(image)
                    .build()
            this.snapshotId = null
            return this
        }

        /**
         * Sets the sandbox image specification.
         *
         * @param imageSpec Complete image specification including image and optional auth
         */
        fun imageSpec(imageSpec: SandboxImageSpec): Builder {
            this.imageSpec = imageSpec
            this.snapshotId = null
            return this
        }

        @JvmOverloads
        fun rootfsSnapshot(
            snapshotId: String,
            limits: Map<String, String> = emptyMap(),
        ): Builder = snapshotId(snapshotId).resource(limits)

        fun snapshotId(snapshotId: String): Builder {
            if (snapshotId.isBlank()) {
                throw InvalidArgumentException(message = "Snapshot ID cannot be blank")
            }
            this.snapshotId = snapshotId
            this.imageSpec = null
            return this
        }

        /**
         * Sets the entrypoint command for the sandbox.
         *
         * @param entrypoint List of command and arguments to use as entrypoint
         */
        fun entrypoint(entrypoint: List<String>): Builder {
            this.entrypoint = entrypoint
            return this
        }

        /**
         * Sets the entrypoint command for the sandbox.
         *
         * @param entrypoint Vararg command and arguments to use as entrypoint
         */
        fun entrypoint(vararg entrypoint: String): Builder {
            this.entrypoint = entrypoint.toList()
            return this
        }

        /**
         * Sets resource limits for the sandbox using a fluent configuration block.
         *
         * @param configure Configuration block for resource limits
         */
        fun resource(configure: MutableMap<String, String>.() -> Unit): Builder {
            val defaultMap = this.resource
            val poolMap = this.poolResource
            val before = defaultMap.toMap()
            val recorder =
                object : MutableMap<String, String> by defaultMap {
                    override fun put(
                        key: String,
                        value: String,
                    ): String? {
                        poolMap[key] = value
                        return defaultMap.put(key, value)
                    }

                    override fun putAll(from: Map<out String, String>) {
                        poolMap.putAll(from)
                        defaultMap.putAll(from)
                    }

                    override fun remove(key: String): String? {
                        poolMap.remove(key)
                        return defaultMap.remove(key)
                    }

                    override fun clear() {
                        poolMap.clear()
                        defaultMap.clear()
                    }
                }
            recorder.configure()
            for ((key, value) in defaultMap) {
                if (before[key] != value) {
                    poolMap[key] = value
                }
            }
            poolMap.keys.retainAll(defaultMap.keys)
            return this
        }

        /**
         * Sets resource limits for the sandbox.
         *
         * @param resource Resource limits map
         */
        fun resource(resource: Map<String, String>): Builder {
            val snapshot = resource.toMap()
            this.resource.clear()
            this.resource.putAll(snapshot)
            this.poolResource.clear()
            this.poolResource.putAll(snapshot)
            return this
        }

        /**
         * Sets resource requests (guaranteed minimums) for Burstable QoS.
         *
         * @param resourceRequests Resource requests map
         */
        fun resourceRequests(resourceRequests: Map<String, String>): Builder {
            this.resourceRequests = resourceRequests.toMutableMap()
            return this
        }

        /**
         * Sets resource requests using a fluent configuration block.
         *
         * @param configure Configuration block for resource requests
         */
        fun resourceRequests(configure: MutableMap<String, String>.() -> Unit): Builder {
            val requests = this.resourceRequests ?: mutableMapOf()
            requests.configure()
            this.resourceRequests = requests
            return this
        }

        /**
         * Adds a single environment variable.
         *
         * @param key Environment variable name
         * @param value Environment variable value
         */
        fun env(
            key: String,
            value: String,
        ): Builder {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Environment variable key cannot be blank",
                )
            }
            env[key] = value
            return this
        }

        /**
         * Adds multiple environment variables.
         *
         * @param env Map of environment variables to add
         */
        fun env(env: Map<String, String>): Builder {
            this.env.putAll(env)
            return this
        }

        /**
         * Configures environment variables using a fluent configuration block.
         *
         * @param configure Configuration block that receives a mutable map
         */
        fun env(configure: MutableMap<String, String>.() -> Unit): Builder {
            env.configure()
            return this
        }

        /**
         * Adds a single metadata entry.
         *
         * @param key Metadata key
         * @param value Metadata value
         */
        fun metadata(
            key: String,
            value: String,
        ): Builder {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Metadata key cannot be blank",
                )
            }
            metadata[key] = value
            return this
        }

        /**
         * Adds multiple metadata entries.
         *
         * @param metadata Map of metadata to add
         */
        fun metadata(metadata: Map<String, String>): Builder {
            this.metadata.putAll(metadata)
            return this
        }

        /**
         * Configures metadata using a fluent configuration block.
         *
         * @param configure Configuration block that receives a mutable map
         */
        fun metadata(configure: MutableMap<String, String>.() -> Unit): Builder {
            metadata.configure()
            return this
        }

        /**
         * Sets a sandbox outbound network policy (egress).
         */
        fun networkPolicy(networkPolicy: NetworkPolicy): Builder {
            this.networkPolicy = networkPolicy
            return this
        }

        /**
         * Configures a sandbox outbound network policy (egress).
         */
        fun networkPolicy(configure: NetworkPolicy.Builder.() -> Unit): Builder {
            val builder = NetworkPolicy.builder()
            builder.configure()
            this.networkPolicy = builder.build()
            return this
        }

        /**
         * Sets Credential Vault proxy startup settings for this sandbox.
         */
        fun credentialProxy(credentialProxy: CredentialProxyConfig): Builder {
            this.credentialProxy = credentialProxy
            return this
        }

        /**
         * Enables or disables transparent Credential Vault proxying.
         */
        @JvmOverloads
        fun credentialProxyEnabled(enabled: Boolean = true): Builder {
            this.credentialProxy = CredentialProxyConfig.builder().enabled(enabled).build()
            return this
        }

        /**
         * Configures Credential Vault proxy startup settings.
         */
        fun credentialProxy(configure: CredentialProxyConfig.Builder.() -> Unit): Builder {
            val builder = CredentialProxyConfig.builder()
            builder.configure()
            this.credentialProxy = builder.build()
            return this
        }

        /**
         * Enables or disables secured access for sandbox endpoints.
         *
         * Default is false for backward compatibility. When true, the server may
         * return required endpoint headers that SDK calls must include.
         */
        @JvmOverloads
        fun secureAccess(enabled: Boolean = true): Builder {
            this.secureAccess = enabled
            return this
        }

        /**
         * Sets an explicit runtime platform constraint.
         */
        fun platform(platform: PlatformSpec): Builder {
            this.platform = platform
            return this
        }

        /**
         * Configures runtime platform constraint for sandbox provisioning.
         */
        fun platform(configure: PlatformSpec.Builder.() -> Unit): Builder {
            val builder = PlatformSpec.builder()
            builder.configure()
            this.platform = builder.build()
            return this
        }

        /** Sets lifecycle hooks applied when this sandbox starts. */
        fun lifecycle(lifecycle: SandboxLifecycle): Builder {
            this.lifecycle = lifecycle
            return this
        }

        /** Configures lifecycle hooks applied when this sandbox starts. */
        fun lifecycle(configure: SandboxLifecycle.Builder.() -> Unit): Builder {
            val builder = SandboxLifecycle.builder()
            builder.configure()
            this.lifecycle = builder.build()
            return this
        }

        /**
         * Adds a single volume mount.
         *
         * @param volume Volume configuration
         */
        fun volume(volume: Volume): Builder {
            this.volumes.add(volume)
            return this
        }

        /**
         * Adds multiple volume mounts.
         *
         * @param volumes List of volume configurations to add
         */
        fun volumes(volumes: List<Volume>): Builder {
            this.volumes.addAll(volumes)
            return this
        }

        /**
         * Configures a volume mount using a fluent configuration block.
         *
         * @param configure Configuration block for Volume.Builder
         */
        fun volume(configure: Volume.Builder.() -> Unit): Builder {
            val builder = Volume.builder()
            builder.configure()
            this.volumes.add(builder.build())
            return this
        }

        /**
         * Adds a single extension parameter.
         *
         * Extensions are opaque client-side and are passed through to the server.
         * Prefer stable, namespaced keys (e.g. `storage.id`).
         *
         * @throws InvalidArgumentException if [key] is blank
         */
        fun extension(
            key: String,
            value: String,
        ): Builder {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Extension key cannot be blank",
                )
            }
            extensions[key] = value
            return this
        }

        /**
         * Adds multiple extension parameters.
         *
         * Extensions are opaque client-side and are passed through to the server.
         */
        fun extensions(extensions: Map<String, String>): Builder {
            this.extensions.putAll(extensions)
            return this
        }

        /**
         * Configures extension parameters using a fluent configuration block.
         *
         * Extensions are opaque client-side and are passed through to the server.
         */
        fun extensions(configure: MutableMap<String, String>.() -> Unit): Builder {
            extensions.configure()
            return this
        }

        /**
         * Sets the sandbox timeout (automatic termination time).
         *
         * @param timeout Maximum sandbox lifetime. Pass null to require explicit cleanup.
         * @throws InvalidArgumentException if timeout is negative or zero
         */
        fun timeout(timeout: Duration?): Builder {
            if (timeout != null && (timeout.isNegative || timeout.isZero)) {
                throw InvalidArgumentException(
                    message = "Timeout must be positive, got: $timeout",
                )
            }
            this.timeout = timeout
            return this
        }

        /**
         * Disables automatic expiration and requires explicit cleanup.
         *
         * This provides a stable Java interop entrypoint for non-expiring sandboxes.
         */
        fun manualCleanup(): Builder {
            this.timeout = null
            return this
        }

        /**
         * Sets the timeout for waiting for sandbox readiness.
         *
         * @param readyTimeout Maximum time to wait for sandbox to become ready
         * @throws InvalidArgumentException if timeout is negative or zero
         */
        fun readyTimeout(readyTimeout: Duration): Builder {
            if (readyTimeout.isNegative || readyTimeout.isZero) {
                throw InvalidArgumentException(
                    message = "Ready timeout must be positive, got: $readyTimeout",
                )
            }
            this.readyTimeout = readyTimeout
            return this
        }

        /**
         * Sets the interval between readiness polling attempts.
         *
         * @param pollingInterval Time between readiness checks
         * @throws InvalidArgumentException if interval is negative or zero
         */
        fun healthCheckPollingInterval(pollingInterval: Duration): Builder {
            if (pollingInterval.isNegative || pollingInterval.isZero) {
                throw InvalidArgumentException(
                    message = "Ready polling interval must be positive, got: $pollingInterval",
                )
            }
            this.healthCheckPollingInterval = pollingInterval
            return this
        }

        fun healthCheck(healthCheck: (Sandbox) -> Boolean): Builder {
            this.healthCheck = healthCheck
            return this
        }

        /**
         * Skip readiness/health check during [build]. The returned sandbox may not be ready yet.
         */
        @JvmOverloads
        fun skipHealthCheck(skip: Boolean = true): Builder {
            this.skipHealthCheck = skip
            return this
        }

        fun connectionConfig(connectionConfig: ConnectionConfig): Builder {
            this.connectionConfig = connectionConfig
            return this
        }

        /**
         * Uses a separate transport only for the lifecycle create request.
         *
         * The returned [Sandbox] retains [connectionConfig] configured through
         * [connectionConfig]. This is primarily intended for pooled custom creators that use
         * [com.alibaba.opensandbox.sandbox.domain.pool.PooledSandboxCreateContext.createConnectionConfig]
         * to disable create retries without changing subsequent sandbox operations.
         */
        fun initializationConnectionConfig(connectionConfig: ConnectionConfig): Builder {
            this.initializationConnectionConfig = connectionConfig
            return this
        }

        /**
         * Creates and starts the sandbox with the configured parameters.
         *
         * @return Fully configured and ready Sandbox instance
         * @throws InvalidArgumentException if required configuration is missing or invalid
         * @throws SandboxException if sandbox creation or initialization fails
         */
        fun build(): Sandbox {
            val spec =
                imageSpec
            val hasPoolRef = !extensions["poolRef"].isNullOrBlank()
            val effectiveSnapshotId =
                if (hasPoolRef) {
                    if (!snapshotId.isNullOrBlank()) {
                        throw InvalidArgumentException(
                            message = "snapshotId cannot be used together with extensions.poolRef",
                        )
                    }
                    null
                } else {
                    if ((spec == null) == (snapshotId == null)) {
                        throw InvalidArgumentException(
                            message = "Specify exactly one of sandbox image or snapshotId, or use extensions.poolRef for a pool allocation",
                        )
                    }
                    snapshotId
                }
            if (spec != null && spec.image.isBlank()) {
                throw InvalidArgumentException("Sandbox image cannot be blank")
            }
            val effectiveResource =
                if (spec != null || effectiveSnapshotId != null) {
                    resource.toMap()
                } else {
                    poolResource.toMap()
                }

            return create(
                imageSpec = spec,
                snapshotId = effectiveSnapshotId,
                entrypoint = entrypoint ?: spec?.let { listOf("tail", "-f", "/dev/null") },
                env = env,
                metadata = metadata,
                timeout = timeout,
                readyTimeout = readyTimeout,
                resource = effectiveResource,
                platform = platform,
                networkPolicy = networkPolicy,
                credentialProxy = credentialProxy,
                secureAccess = secureAccess,
                extensions = extensions,
                connectionConfig = connectionConfig ?: ConnectionConfig.builder().build(),
                initializationConnectionConfig = initializationConnectionConfig,
                onCreateRollback = onCreateRollback,
                healthCheckPollingInterval = healthCheckPollingInterval,
                healthCheck = healthCheck,
                skipHealthCheck = skipHealthCheck,
                volumes = if (volumes.isEmpty()) null else volumes.toList(),
                resourceRequests = resourceRequests,
                lifecycle = lifecycle,
            )
        }
    }

    /**
     * Fluent resumer for resuming paused sandbox instances.
     *
     * This class provides a type-safe, fluent interface for configuring connection parameters
     * and readiness behavior when resuming an existing sandbox.
     *
     * ## Basic Usage
     *
     * ```kotlin
     * val sandbox = Sandbox.resumer()
     *     .sandboxId(existingSandboxId)
     *     .resume()
     * ```
     *
     * ## Advanced Configuration
     *
     * ```kotlin
     * val sandbox = Sandbox.resumer()
     *     .sandboxId(existingSandboxId)
     *     .connectionConfig(ConnectionConfig.builder().apiKey("...").build())
     *     .resumeTimeout(Duration.ofSeconds(60))
     *     .healthCheckPollingInterval(Duration.ofMillis(200))
     *     .healthCheck { it.isHealthy() }
     *     .resume()
     * ```
     */
    class Resumer internal constructor() {
        /**
         * Sandbox ID to resume
         */
        private var sandboxId: String? = null

        /**
         * Connection config
         */
        private var connectionConfig: ConnectionConfig? = null

        /**
         * Health check logic
         */
        private var healthCheck: ((Sandbox) -> Boolean)? = null

        /**
         * Max time to wait for the sandbox to become ready after resuming
         */
        private var resumeTimeout: Duration = Duration.ofSeconds(30)
        private var timeout: Duration? = null

        /**
         * Polling interval for readiness/health check while waiting for resume
         */
        private var healthCheckPollingInterval: Duration = Duration.ofMillis(200)

        /**
         * When true, do NOT wait for sandbox readiness/health during [resume].
         *
         * Default is false (wait until ready).
         */
        private var skipHealthCheck: Boolean = false

        /**
         * Sets the sandbox ID to resume.
         *
         * @param sandboxId ID of the paused sandbox
         */
        fun sandboxId(sandboxId: String): Resumer {
            this.sandboxId = sandboxId
            return this
        }

        /**
         * Sets a custom health check used by [Sandbox.checkReady] after resuming.
         *
         * If not set, [Sandbox.ping] will be used.
         */
        fun healthCheck(healthCheck: (Sandbox) -> Boolean): Resumer {
            this.healthCheck = healthCheck
            return this
        }

        /**
         * Sets the connection configuration used to talk to the Open Sandbox API.
         */
        fun connectionConfig(connectionConfig: ConnectionConfig): Resumer {
            this.connectionConfig = connectionConfig
            return this
        }

        /** Set the new Fast Sandbox lifetime, separate from [resumeTimeout]. */
        fun timeout(timeout: Duration): Resumer {
            this.timeout = timeout
            return this
        }

        /**
         * Total budget for endpoint publication and health checks after resuming.
         * See [Sandbox.checkReady] for custom health-check timeout limits.
         */
        fun resumeTimeout(timeout: Duration): Resumer {
            if (timeout.isNegative || timeout.isZero) {
                throw InvalidArgumentException(
                    message = "Resume timeout must be positive, got: $timeout",
                )
            }
            this.resumeTimeout = timeout
            return this
        }

        /**
         * Sets the polling interval used while waiting for readiness after resuming.
         */
        fun healthCheckPollingInterval(pollingInterval: Duration): Resumer {
            if (pollingInterval.isNegative || pollingInterval.isZero) {
                throw InvalidArgumentException(
                    message = "Ready polling interval must be positive, got: $pollingInterval",
                )
            }
            this.healthCheckPollingInterval = pollingInterval
            return this
        }

        /**
         * Skip health checks; required endpoints are still resolved.
         */
        @JvmOverloads
        fun skipHealthCheck(skip: Boolean = true): Resumer {
            this.skipHealthCheck = skip
            return this
        }

        /**
         * Resumes the sandbox with the configured parameters.
         *
         * @return Resumed Sandbox instance
         * @throws InvalidArgumentException if sandboxId is missing
         * @throws SandboxException if resume or readiness check fails
         */
        fun resume(): Sandbox {
            val id =
                sandboxId ?: throw InvalidArgumentException(
                    message = "Sandbox ID must be specified",
                )

            return resume(
                sandboxId = id,
                connectionConfig = connectionConfig ?: ConnectionConfig.builder().build(),
                healthCheck = healthCheck,
                resumeTimeout = resumeTimeout,
                timeout = timeout,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
            )
        }
    }

    /**
     * Fluent launcher for creating sandbox instances from fsb golden-image templates.
     *
     * Template mode fixes the workload shape on the server. Metadata, network policy,
     * extensions, idle policy and env may accompany the template id. Without env or
     * `extensions["bootstrap.execd.runtime-init"] = "enable"`, template creates remain
     * compatible with legacy pools. Passing env requires that opt-in extension on a
     * runtime-init-capable pool. Env applies only to new standard commands and bash/PTY
     * sessions; it does not restart the entrypoint or change running processes.
     * Workload-shaping options (image, entrypoint, resources, volumes, platform,
     * lifecycle hooks, credential proxy) are not available, and [timeout] is required.
     *
     * ## Basic Usage
     *
     * ```kotlin
     * val sandbox = Sandbox.fromTemplate()
     *     .templateId("tpl_123")
     *     .timeout(Duration.ofMinutes(30))
     *     .create()
     * ```
     */
    class TemplateLauncher internal constructor() {
        /**
         * Template ID to create the sandbox from
         */
        private var templateId: String? = null

        private val env = mutableMapOf<String, String>()

        /**
         * Metadata
         */
        private val metadata = mutableMapOf<String, String>()

        /**
         * Optional outbound network policy (egress).
         */
        private var networkPolicy: NetworkPolicy? = null
        private var idlePolicy: IdlePolicy? = null
        private var secureAccess: Boolean = false

        /**
         * Optional extension parameters for server-side custom behaviors.
         */
        private val extensions = mutableMapOf<String, String>()

        /**
         * Sandbox timeout (automatic termination time). Required.
         */
        private var timeout: Duration? = null

        /**
         * Max time to wait for the sandbox to become ready after creation
         */
        private var readyTimeout: Duration = Duration.ofSeconds(30)

        /**
         * Polling interval for readiness/health check
         */
        private var healthCheckPollingInterval: Duration = Duration.ofMillis(200)

        /**
         * Health check logic
         */
        private var healthCheck: ((Sandbox) -> Boolean)? = null

        /**
         * When true, do NOT wait for sandbox readiness/health during [create].
         *
         * Default is false (wait until ready).
         */
        private var skipHealthCheck: Boolean = false

        /**
         * Connection config
         */
        private var connectionConfig: ConnectionConfig? = null

        /**
         * Sets the fsb golden-image template to create the sandbox from.
         *
         * @param templateId Unique identifier of a `Succeeded` template owned by the requester
         * @throws InvalidArgumentException if templateId is blank
         */
        fun templateId(templateId: String): TemplateLauncher {
            if (templateId.isBlank()) {
                throw InvalidArgumentException(
                    message = "Template ID cannot be blank",
                )
            }
            this.templateId = templateId
            return this
        }

        /** Env affects only new commands/sessions without restarting the entrypoint. */
        fun env(
            key: String,
            value: String,
        ): TemplateLauncher {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Environment variable key cannot be blank",
                )
            }
            env[key] = value
            return this
        }

        /** Adds environment variables with the same runtime-init semantics as [env]. */
        fun env(env: Map<String, String>): TemplateLauncher {
            this.env.putAll(env)
            return this
        }

        /** Configures environment variables with the same runtime-init semantics as [env]. */
        fun env(configure: MutableMap<String, String>.() -> Unit): TemplateLauncher {
            env.configure()
            return this
        }

        /**
         * Adds a single metadata entry.
         *
         * @param key Metadata key
         * @param value Metadata value
         */
        fun metadata(
            key: String,
            value: String,
        ): TemplateLauncher {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Metadata key cannot be blank",
                )
            }
            metadata[key] = value
            return this
        }

        /**
         * Adds multiple metadata entries.
         */
        fun metadata(metadata: Map<String, String>): TemplateLauncher {
            this.metadata.putAll(metadata)
            return this
        }

        /**
         * Configures metadata using a fluent configuration block.
         */
        fun metadata(configure: MutableMap<String, String>.() -> Unit): TemplateLauncher {
            metadata.configure()
            return this
        }

        /**
         * Sets a sandbox outbound network policy (egress).
         */
        fun networkPolicy(networkPolicy: NetworkPolicy): TemplateLauncher {
            this.networkPolicy = networkPolicy
            return this
        }

        /**
         * Sets the OSEP-0024 idle policy (fast-sandbox only). Control-plane
         * state, not workload shape, so template mode accepts it.
         */
        fun idlePolicy(idlePolicy: IdlePolicy): TemplateLauncher {
            this.idlePolicy = idlePolicy
            return this
        }

        /**
         * Configures the OSEP-0024 idle policy using a fluent configuration block.
         */
        fun idlePolicy(configure: IdlePolicy.Builder.() -> Unit): TemplateLauncher {
            val builder = IdlePolicy.builder()
            builder.configure()
            this.idlePolicy = builder.build()
            return this
        }

        /**
         * Configures a sandbox outbound network policy (egress).
         */
        fun networkPolicy(configure: NetworkPolicy.Builder.() -> Unit): TemplateLauncher {
            val builder = NetworkPolicy.builder()
            builder.configure()
            this.networkPolicy = builder.build()
            return this
        }

        /**
         * Enables secured access for sandbox endpoints.
         */
        @JvmOverloads
        fun secureAccess(enabled: Boolean = true): TemplateLauncher {
            this.secureAccess = enabled
            return this
        }

        /**
         * Adds a single extension parameter.
         *
         * Extensions are opaque client-side and are passed through to the server.
         * Prefer stable, namespaced keys (e.g. `storage.id`).
         *
         * @throws InvalidArgumentException if [key] is blank
         */
        fun extension(
            key: String,
            value: String,
        ): TemplateLauncher {
            if (key.isBlank()) {
                throw InvalidArgumentException(
                    message = "Extension key cannot be blank",
                )
            }
            extensions[key] = value
            return this
        }

        /**
         * Adds multiple extension parameters.
         */
        fun extensions(extensions: Map<String, String>): TemplateLauncher {
            this.extensions.putAll(extensions)
            return this
        }

        /**
         * Configures extension parameters using a fluent configuration block.
         */
        fun extensions(configure: MutableMap<String, String>.() -> Unit): TemplateLauncher {
            extensions.configure()
            return this
        }

        /**
         * Sets the sandbox timeout (automatic termination time). Required in
         * template mode.
         *
         * @param timeout Maximum sandbox lifetime
         * @throws InvalidArgumentException if timeout is negative or zero
         */
        fun timeout(timeout: Duration): TemplateLauncher {
            if (timeout.isNegative || timeout.isZero) {
                throw InvalidArgumentException(
                    message = "Timeout must be positive, got: $timeout",
                )
            }
            this.timeout = timeout
            return this
        }

        /**
         * Sets the timeout for waiting for sandbox readiness.
         */
        fun readyTimeout(readyTimeout: Duration): TemplateLauncher {
            if (readyTimeout.isNegative || readyTimeout.isZero) {
                throw InvalidArgumentException(
                    message = "Ready timeout must be positive, got: $readyTimeout",
                )
            }
            this.readyTimeout = readyTimeout
            return this
        }

        /**
         * Sets the interval between readiness polling attempts.
         */
        fun healthCheckPollingInterval(pollingInterval: Duration): TemplateLauncher {
            if (pollingInterval.isNegative || pollingInterval.isZero) {
                throw InvalidArgumentException(
                    message = "Ready polling interval must be positive, got: $pollingInterval",
                )
            }
            this.healthCheckPollingInterval = pollingInterval
            return this
        }

        fun healthCheck(healthCheck: (Sandbox) -> Boolean): TemplateLauncher {
            this.healthCheck = healthCheck
            return this
        }

        /**
         * Skip readiness/health check during [create]. The returned sandbox may not be ready yet.
         */
        @JvmOverloads
        fun skipHealthCheck(skip: Boolean = true): TemplateLauncher {
            this.skipHealthCheck = skip
            return this
        }

        fun connectionConfig(connectionConfig: ConnectionConfig): TemplateLauncher {
            this.connectionConfig = connectionConfig
            return this
        }

        /**
         * Creates and starts the sandbox from the configured template.
         *
         * @return Fully configured and ready Sandbox instance with [Sandbox.origin]
         * set to [SandboxOrigin.TEMPLATE]
         * @throws InvalidArgumentException if required configuration is missing or invalid
         * @throws SandboxException if sandbox creation or initialization fails
         */
        fun create(): Sandbox {
            val id =
                templateId ?: throw InvalidArgumentException(
                    message = "Template ID must be specified",
                )
            val sandboxTimeout =
                timeout ?: throw InvalidArgumentException(
                    message = "Timeout must be specified: template mode requires an explicit sandbox lifetime",
                )

            return createFromTemplate(
                templateId = id,
                timeout = sandboxTimeout,
                readyTimeout = readyTimeout,
                metadata = metadata,
                networkPolicy = networkPolicy,
                extensions = extensions,
                idlePolicy = idlePolicy,
                env = env,
                secureAccess = secureAccess,
                connectionConfig = connectionConfig ?: ConnectionConfig.builder().build(),
                healthCheck = healthCheck,
                healthCheckPollingInterval = healthCheckPollingInterval,
                skipHealthCheck = skipHealthCheck,
            )
        }
    }
}
