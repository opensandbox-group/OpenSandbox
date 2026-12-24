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

// API Models
import com.alibaba.opensandbox.sandbox.api.models.CreateSandboxRequest
import com.alibaba.opensandbox.sandbox.api.models.CreateSandboxResponse
import com.alibaba.opensandbox.sandbox.api.models.Endpoint
import com.alibaba.opensandbox.sandbox.api.models.ImageSpec
import com.alibaba.opensandbox.sandbox.api.models.ImageSpecAuth
import com.alibaba.opensandbox.sandbox.api.models.ListSandboxesResponse
import com.alibaba.opensandbox.sandbox.api.models.ListSnapshotsResponse
import com.alibaba.opensandbox.sandbox.api.models.RenewSandboxExpirationRequest
import com.alibaba.opensandbox.sandbox.api.models.RenewSandboxExpirationResponse
import com.alibaba.opensandbox.sandbox.api.models.Snapshot
import com.alibaba.opensandbox.sandbox.api.models.execd.Metrics
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.ActivityProbe
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Host
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OSSFS
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.OnIdleAction
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PVC
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSnapshotInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PaginationInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PlatformSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.RenewalPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxAllocation
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxCreateResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxImageAuth
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxImageSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxLifecycle
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxMetrics
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotMode
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotStatus
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TransitionLifecycleHook
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import java.time.Duration
import java.time.OffsetDateTime
import com.alibaba.opensandbox.sandbox.api.models.ActivityProbe as ApiActivityProbe
import com.alibaba.opensandbox.sandbox.api.models.CredentialProxyConfig as ApiCredentialProxyConfig
import com.alibaba.opensandbox.sandbox.api.models.Host as ApiHost
import com.alibaba.opensandbox.sandbox.api.models.IdlePolicy as ApiIdlePolicy
import com.alibaba.opensandbox.sandbox.api.models.LifecycleHook as ApiLifecycleHook
import com.alibaba.opensandbox.sandbox.api.models.NetworkPolicy as ApiNetworkPolicy
import com.alibaba.opensandbox.sandbox.api.models.NetworkRule as ApiNetworkRule
import com.alibaba.opensandbox.sandbox.api.models.OSSFS as ApiOSSFS
import com.alibaba.opensandbox.sandbox.api.models.PVC as ApiPVC
import com.alibaba.opensandbox.sandbox.api.models.PaginationInfo as ApiPaginationInfo
import com.alibaba.opensandbox.sandbox.api.models.PeriodicLifecycleHook as ApiPeriodicLifecycleHook
import com.alibaba.opensandbox.sandbox.api.models.PlatformSpec as ApiPlatformSpec
import com.alibaba.opensandbox.sandbox.api.models.RenewalPolicy as ApiRenewalPolicy
import com.alibaba.opensandbox.sandbox.api.models.Sandbox as ApiSandbox
import com.alibaba.opensandbox.sandbox.api.models.SandboxLifecycle as ApiSandboxLifecycle
import com.alibaba.opensandbox.sandbox.api.models.SandboxStatus as ApiSandboxStatus
import com.alibaba.opensandbox.sandbox.api.models.TransitionLifecycleHook as ApiTransitionLifecycleHook
import com.alibaba.opensandbox.sandbox.api.models.Volume as ApiVolume
import com.alibaba.opensandbox.sandbox.api.models.egress.NetworkPolicy as ApiEgressNetworkPolicy
import com.alibaba.opensandbox.sandbox.api.models.egress.NetworkRule as ApiEgressNetworkRule
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxStatus as DomainSandboxStatus

internal object SandboxModelConverter {
    /**
     * Converts Domain ImageSpec -> API ImageSpec
     */
    fun SandboxImageSpec.toApiImageSpec(): ImageSpec {
        return ImageSpec(
            uri = this.image,
            auth =
                this.auth?.let {
                    ImageSpecAuth(
                        username = it.username,
                        password = it.password,
                    )
                },
        )
    }

    /**
     * Converts Time -> API renew Request
     */
    fun OffsetDateTime.toApiRenewRequest(): RenewSandboxExpirationRequest {
        return RenewSandboxExpirationRequest(
            expiresAt = this,
        )
    }

    /**
     * Converts Domain NetworkPolicy -> API NetworkPolicy
     */
    fun NetworkPolicy.toApiNetworkPolicy(): ApiNetworkPolicy {
        val apiDefaultAction =
            defaultAction?.let { action ->
                when (action) {
                    NetworkPolicy.DefaultAction.ALLOW -> ApiNetworkPolicy.DefaultAction.allow
                    NetworkPolicy.DefaultAction.DENY -> ApiNetworkPolicy.DefaultAction.deny
                }
            }
        val apiEgress =
            egress?.map { rule ->
                ApiNetworkRule(
                    action =
                        when (rule.action) {
                            NetworkRule.Action.ALLOW -> ApiNetworkRule.Action.allow
                            NetworkRule.Action.DENY -> ApiNetworkRule.Action.deny
                        },
                    target = rule.target,
                    // The generated model maps the spec's uniqueItems array to Set;
                    // the domain model keeps List so declaration order survives.
                    ports = rule.ports?.toSet(),
                )
            }
        return ApiNetworkPolicy(
            defaultAction = apiDefaultAction,
            egress = apiEgress,
        )
    }

    fun NetworkRule.toApiNetworkRule(): ApiNetworkRule {
        val action =
            when (this.action) {
                NetworkRule.Action.ALLOW -> ApiNetworkRule.Action.allow
                NetworkRule.Action.DENY -> ApiNetworkRule.Action.deny
            }
        return ApiNetworkRule(action = action, target = this.target, ports = this.ports?.toSet())
    }

    fun NetworkRule.toApiEgressNetworkRule(): ApiEgressNetworkRule {
        val action =
            when (this.action) {
                NetworkRule.Action.ALLOW -> ApiEgressNetworkRule.Action.allow
                NetworkRule.Action.DENY -> ApiEgressNetworkRule.Action.deny
            }
        return ApiEgressNetworkRule(action = action, target = this.target, ports = this.ports?.toSet())
    }

    fun ApiNetworkRule.toDomainNetworkRule(): NetworkRule {
        val action =
            when (this.action) {
                ApiNetworkRule.Action.allow -> NetworkRule.Action.ALLOW
                ApiNetworkRule.Action.deny -> NetworkRule.Action.DENY
            }
        return toDomainRule(action, this.target, this.ports)
    }

    fun ApiNetworkPolicy.toDomainNetworkPolicy(): NetworkPolicy {
        val defaultAction =
            when (this.defaultAction) {
                ApiNetworkPolicy.DefaultAction.allow -> NetworkPolicy.DefaultAction.ALLOW
                ApiNetworkPolicy.DefaultAction.deny, null -> NetworkPolicy.DefaultAction.DENY
            }
        return NetworkPolicy
            .builder()
            .defaultAction(defaultAction)
            .egress(this.egress?.map { it.toDomainNetworkRule() } ?: emptyList())
            .build()
    }

    fun ApiEgressNetworkRule.toDomainEgressNetworkRule(): NetworkRule {
        val action =
            when (this.action) {
                ApiEgressNetworkRule.Action.allow -> NetworkRule.Action.ALLOW
                ApiEgressNetworkRule.Action.deny -> NetworkRule.Action.DENY
            }
        return toDomainRule(action, this.target, this.ports)
    }

    /**
     * Shared read-back normalization for both lifecycle and egress rules:
     * the sidecar emits "target": "" for port-only rules and an empty ports
     * list is contract-invalid, so both are treated as absent. Builds via
     * the lenient [NetworkRule.fromWire] — read-back must not run write-path
     * validation.
     */
    private fun toDomainRule(
        action: NetworkRule.Action,
        target: String?,
        ports: Set<Int>?,
    ): NetworkRule {
        return NetworkRule.fromWire(
            action,
            target?.takeIf { it.isNotBlank() },
            ports?.takeIf { it.isNotEmpty() }?.toList(),
        )
    }

    fun ApiEgressNetworkPolicy.toDomainEgressNetworkPolicy(): NetworkPolicy {
        val defaultAction =
            when (this.defaultAction) {
                ApiEgressNetworkPolicy.DefaultAction.allow -> NetworkPolicy.DefaultAction.ALLOW
                ApiEgressNetworkPolicy.DefaultAction.deny, null -> NetworkPolicy.DefaultAction.DENY
            }
        return NetworkPolicy
            .builder()
            .defaultAction(defaultAction)
            .egress(this.egress?.map { it.toDomainEgressNetworkRule() } ?: emptyList())
            .build()
    }

    fun CredentialProxyConfig.toApiCredentialProxyConfig(): ApiCredentialProxyConfig {
        return ApiCredentialProxyConfig(enabled = this.enabled)
    }

    /**
     * Converts Domain Host -> API Host
     */
    fun Host.toApiHost(): ApiHost {
        return ApiHost(path = this.path)
    }

    /**
     * Converts Domain PVC -> API PVC
     */
    fun PVC.toApiPVC(): ApiPVC {
        return ApiPVC(
            claimName = this.claimName,
            createIfNotExists = this.createIfNotExists,
            deleteOnSandboxTermination = this.deleteOnSandboxTermination,
            storageClass = this.storageClass,
            storage = this.storage,
            accessModes = this.accessModes,
        )
    }

    /**
     * Converts Domain OSSFS -> API OSSFS
     */
    fun OSSFS.toApiOSSFS(): ApiOSSFS {
        return ApiOSSFS(
            bucket = this.bucket,
            endpoint = this.endpoint,
            accessKeyId = this.accessKeyId,
            accessKeySecret = this.accessKeySecret,
            version =
                when (this.version) {
                    OSSFS.VERSION_1_0 -> ApiOSSFS.Version._1Period0
                    OSSFS.VERSION_2_0 -> ApiOSSFS.Version._2Period0
                    else -> throw IllegalArgumentException("Unsupported OSSFS version: ${this.version}")
                },
            options = this.options,
        )
    }

    /**
     * Converts Domain Volume -> API Volume
     */
    fun Volume.toApiVolume(): ApiVolume {
        return ApiVolume(
            name = this.name,
            mountPath = this.mountPath,
            readOnly = this.readOnly,
            host = this.host?.toApiHost(),
            pvc = this.pvc?.toApiPVC(),
            ossfs = this.ossfs?.toApiOSSFS(),
            subPath = this.subPath,
        )
    }

    fun toApiCreateSandboxRequest(
        spec: SandboxImageSpec?,
        entrypoint: List<String>?,
        env: Map<String, String>,
        metadata: Map<String, String>,
        timeout: Duration?,
        resource: Map<String, String>,
        platform: PlatformSpec?,
        networkPolicy: NetworkPolicy?,
        credentialProxy: CredentialProxyConfig?,
        secureAccess: Boolean,
        extensions: Map<String, String>,
        volumes: List<Volume>?,
        snapshotId: String?,
        resourceRequests: Map<String, String>? = null,
        lifecycle: SandboxLifecycle? = null,
    ): CreateSandboxRequest {
        return CreateSandboxRequest(
            image = spec?.toApiImageSpec(),
            snapshotId = snapshotId,
            entrypoint = entrypoint,
            timeout = timeout?.seconds?.toInt(),
            env = env,
            metadata = metadata,
            lifecycle = lifecycle?.takeUnless { it.isEmpty }?.toApiSandboxLifecycle(),
            resourceLimits =
                resource.takeUnless {
                    it.isEmpty() && (snapshotId != null || (spec == null && !extensions["poolRef"].isNullOrBlank()))
                },
            resourceRequests = resourceRequests,
            platform = platform?.toApiPlatformSpec(),
            networkPolicy = networkPolicy?.toApiNetworkPolicy(),
            credentialProxy = credentialProxy?.toApiCredentialProxyConfig(),
            secureAccess = secureAccess,
            extensions = extensions,
            volumes = volumes?.map { it.toApiVolume() },
        )
    }

    private fun SandboxLifecycle.toApiSandboxLifecycle(): ApiSandboxLifecycle {
        return ApiSandboxLifecycle(
            preStart =
                preStart?.let {
                    ApiLifecycleHook(
                        command = it.command,
                        timeoutSeconds = it.timeoutSeconds,
                    )
                },
            prePause = prePause?.toApiTransitionLifecycleHook(),
            postResume = postResume?.toApiTransitionLifecycleHook(),
            periodic =
                periodic?.map {
                    ApiPeriodicLifecycleHook(
                        name = it.name,
                        schedule = it.schedule,
                        command = it.command,
                        timeoutSeconds = it.timeoutSeconds,
                    )
                },
            idlePolicy = idlePolicy?.toApiIdlePolicy(),
            renewalPolicy = renewalPolicy?.toApiRenewalPolicy(),
        )
    }

    private fun TransitionLifecycleHook.toApiTransitionLifecycleHook(): ApiTransitionLifecycleHook =
        ApiTransitionLifecycleHook(
            command = command,
            timeoutSeconds = timeoutSeconds,
            failurePolicy =
                when (failurePolicy) {
                    TransitionLifecycleHook.FailurePolicy.ABORT -> ApiTransitionLifecycleHook.FailurePolicy.Abort
                    TransitionLifecycleHook.FailurePolicy.CONTINUE -> ApiTransitionLifecycleHook.FailurePolicy.Continue
                },
        )

    /** Converts Domain RenewalPolicy -> API RenewalPolicy (OSEP-0009). */
    internal fun RenewalPolicy.toApiRenewalPolicy(): ApiRenewalPolicy {
        return ApiRenewalPolicy(extendSeconds = extendSeconds)
    }

    /**
     * Converts Domain IdlePolicy -> API IdlePolicy (OSEP-0024).
     *
     * Validation happens in the domain model's builder; this mapping only
     * translates the values.
     */
    internal fun IdlePolicy.toApiIdlePolicy(): ApiIdlePolicy {
        return ApiIdlePolicy(
            idleTimeoutSeconds = idleTimeoutSeconds,
            onIdle =
                onIdle?.let {
                    when (it) {
                        OnIdleAction.PAUSE -> ApiIdlePolicy.OnIdle.pause
                    }
                },
            wakeOnAccess = wakeOnAccess,
            activeProbe = activeProbe?.toApiActivityProbe(),
        )
    }

    private fun ActivityProbe.toApiActivityProbe(): ApiActivityProbe {
        return ApiActivityProbe(
            port = port,
            path = path,
            timeoutSeconds = timeoutSeconds,
        )
    }

    private fun PlatformSpec.toApiPlatformSpec(): ApiPlatformSpec {
        val osValue =
            when (this.os.lowercase()) {
                "linux" -> ApiPlatformSpec.Os.linux
                "windows" -> ApiPlatformSpec.Os.windows
                else -> throw IllegalArgumentException("Unsupported platform os: ${this.os}")
            }
        val archValue =
            when (this.arch.lowercase()) {
                "amd64" -> ApiPlatformSpec.Arch.amd64
                "arm64" -> ApiPlatformSpec.Arch.arm64
                else -> throw IllegalArgumentException("Unsupported platform arch: ${this.arch}")
            }
        return ApiPlatformSpec(
            os = osValue,
            arch = archValue,
        )
    }

    private fun ApiPlatformSpec.toDomainPlatformSpec(): PlatformSpec {
        return PlatformSpec
            .builder()
            .os(this.os.toString())
            .arch(this.arch.toString())
            .build()
    }

    /**
     * API Sandbox -> Domain SandboxInfo
     */
    fun ApiSandbox.toSandboxInfo(): SandboxInfo {
        return SandboxInfo(
            id = this.id,
            entrypoint = this.entrypoint,
            expiresAt = this.expiresAt,
            createdAt = this.createdAt,
            image = this.image?.toImageSpec(),
            snapshotId = this.snapshotId,
            platform = this.platform?.toDomainPlatformSpec(),
            status = this.status.toSandboxStatus(),
            allocation =
                this.allocation?.let {
                    SandboxAllocation(
                        mode = it.mode.value,
                        poolRef = it.poolRef,
                        state = it.state.value,
                    )
                },
            metadata = metadata,
            extensions = extensions,
        )
    }

    /**
     * API ImageSpec -> Domain ImageSpec
     */
    fun ImageSpec.toImageSpec(): SandboxImageSpec {
        val builder =
            SandboxImageSpec.builder()
                .image(uri)

        auth?.let { authInfo ->
            SandboxImageAuth.fromWire(authInfo.username, authInfo.password)?.let(builder::auth)
        }

        return builder.build()
    }

    /**
     * API Status -> Domain Status
     */
    fun ApiSandboxStatus.toSandboxStatus(): DomainSandboxStatus {
        return DomainSandboxStatus(
            state = this.state,
            reason = this.reason,
            message = this.message,
            lastTransitionAt = this.lastTransitionAt,
        )
    }

    /**
     * API Endpoint -> Domain Endpoint
     */
    fun Endpoint.toSandboxEndpoint(origin: String? = null): SandboxEndpoint {
        return SandboxEndpoint(this.endpoint, this.headers ?: emptyMap(), origin)
    }

    /**
     * API Create Response -> Domain Create Response
     */
    fun CreateSandboxResponse.toSandboxCreateResponse(): SandboxCreateResponse {
        return SandboxCreateResponse(
            id = this.id,
            platform = this.platform?.toDomainPlatformSpec(),
            extensions = this.extensions,
        )
    }

    fun ApiPaginationInfo.toPaginationInfo(): PaginationInfo {
        return PaginationInfo(
            page = this.page,
            pageSize = this.pageSize,
            totalItems = this.totalItems,
            totalPages = this.totalPages,
            hasNextPage = this.hasNextPage,
        )
    }

    /**
     * API List Response -> Domain Paged Infos
     */
    fun ListSandboxesResponse.toPagedSandboxInfos(): PagedSandboxInfos {
        return PagedSandboxInfos(
            items.map { it.toSandboxInfo() },
            pagination.toPaginationInfo(),
        )
    }

    fun Snapshot.toSnapshotInfo(): SnapshotInfo {
        return SnapshotInfo(
            id = this.id,
            sandboxId = this.sandboxId,
            name = this.name,
            status =
                SnapshotStatus(
                    state = this.status.state,
                    reason = this.status.reason,
                    message = this.status.message,
                    lastTransitionAt = this.status.lastTransitionAt,
                ),
            createdAt = this.createdAt,
            // Responses that predate the mode field read back as full.
            mode = this.mode?.value ?: SnapshotMode.FULL,
        )
    }

    fun ListSnapshotsResponse.toPagedSnapshotInfos(): PagedSnapshotInfos {
        return PagedSnapshotInfos(
            items.map { it.toSnapshotInfo() },
            pagination.toPaginationInfo(),
        )
    }

    fun Metrics.toSandboxMetrics(): SandboxMetrics {
        return SandboxMetrics.fromWire(
            cpuCount = this.cpuCount,
            cpuUsedPercentage = cpuUsedPct,
            memoryTotalInMiB = memTotalMib,
            memoryUsedInMiB = memUsedMib,
            timestamp = this.timestamp,
            cpuNrThrottled = this.cpuNrThrottled,
            cpuThrottledUsec = this.cpuThrottledUsec,
            workloadCpuNrThrottled = this.workloadCpuNrThrottled,
            workloadCpuThrottledUsec = this.workloadCpuThrottledUsec,
            cpuSomePressureAvg10 = this.cpuSomePressureAvg10,
            memFullPressureAvg10 = this.memFullPressureAvg10,
            ioFullPressureAvg10 = this.ioFullPressureAvg10,
        )
    }

    fun RenewSandboxExpirationResponse.toSandboxRenewResponse(): SandboxRenewResponse {
        return SandboxRenewResponse(
            expiresAt = this.expiresAt,
        )
    }
}
