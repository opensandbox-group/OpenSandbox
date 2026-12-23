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

package com.alibaba.opensandbox.sandbox.domain.services

import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CreateTemplateRequest
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.IdlePolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSandboxInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedSnapshotInfos
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.PagedTemplateInfos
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
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import java.time.Duration
import java.time.OffsetDateTime

/**
 * Core sandbox lifecycle management service.
 *
 * This service provides a clean abstraction over sandbox creation, management,
 * and termination operations, completely isolating business logic from API implementation details.
 */
interface Sandboxes {
    /**
     * Creates a new sandbox with the specified configuration.
     *
     * @param spec Container image specification for provisioning the sandbox
     * @param entrypoint The command to run as the sandbox's main process (e.g. `["python", "/app/main.py"]`)
     * @param env Environment variables injected into the sandbox runtime
     * @param metadata User-defined metadata used for management and filtering
     * @param timeout Sandbox lifetime. Pass null to require explicit cleanup.
     * @param resource Runtime resource limits (e.g. cpu/memory). Exact semantics are server-defined
     * @param platform Optional runtime platform constraint used for provisioning
     * @param networkPolicy Optional outbound network policy (egress)
     * @param secureAccess Whether to enable secured access for sandbox endpoints
     * @param extensions Opaque extension parameters passed through to the server as-is. Prefer namespaced keys
     * @param volumes Optional list of volume mounts for persistent storage
     * @param snapshotId Optional snapshot identifier used to restore a sandbox instead of booting from an image
     * @return Sandbox creation response containing the sandbox id
     */
    fun createSandbox(
        spec: SandboxImageSpec?,
        entrypoint: List<String>?,
        env: Map<String, String>,
        metadata: Map<String, String>,
        timeout: Duration?,
        resource: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        volumes: List<Volume>?,
        platform: PlatformSpec? = null,
        secureAccess: Boolean = false,
        snapshotId: String? = null,
        resourceRequests: Map<String, String>? = null,
    ): SandboxCreateResponse

    /**
     * Creates a sandbox with optional Credential Vault proxy startup settings.
     */
    fun createSandbox(
        spec: SandboxImageSpec?,
        entrypoint: List<String>?,
        env: Map<String, String>,
        metadata: Map<String, String>,
        timeout: Duration?,
        resource: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        volumes: List<Volume>?,
        platform: PlatformSpec? = null,
        secureAccess: Boolean = false,
        snapshotId: String? = null,
        credentialProxy: CredentialProxyConfig?,
        resourceRequests: Map<String, String>? = null,
    ): SandboxCreateResponse {
        if (credentialProxy == null) {
            return createSandbox(
                spec = spec,
                entrypoint = entrypoint,
                env = env,
                metadata = metadata,
                timeout = timeout,
                resource = resource,
                networkPolicy = networkPolicy,
                extensions = extensions,
                volumes = volumes,
                platform = platform,
                secureAccess = secureAccess,
                snapshotId = snapshotId,
                resourceRequests = resourceRequests,
            )
        }
        throw UnsupportedOperationException(
            "Credential Vault proxy is not supported by this Sandboxes implementation",
        )
    }

    /**
     * Creates a sandbox with optional Credential Vault proxy and lifecycle hooks.
     *
     * Existing implementations remain compatible when [lifecycle] is null or empty.
     *
     * @param lifecycle Optional hooks. A value without pre-start or periodic hooks is ignored.
     * @throws UnsupportedOperationException if non-empty hooks are requested from an
     * implementation that does not override this method.
     */
    fun createSandbox(
        spec: SandboxImageSpec?,
        entrypoint: List<String>?,
        env: Map<String, String>,
        metadata: Map<String, String>,
        timeout: Duration?,
        resource: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        volumes: List<Volume>?,
        platform: PlatformSpec? = null,
        secureAccess: Boolean = false,
        snapshotId: String? = null,
        credentialProxy: CredentialProxyConfig?,
        resourceRequests: Map<String, String>? = null,
        lifecycle: SandboxLifecycle?,
    ): SandboxCreateResponse {
        if (lifecycle == null || lifecycle.isEmpty) {
            return createSandbox(
                spec = spec,
                entrypoint = entrypoint,
                env = env,
                metadata = metadata,
                timeout = timeout,
                resource = resource,
                networkPolicy = networkPolicy,
                extensions = extensions,
                volumes = volumes,
                platform = platform,
                secureAccess = secureAccess,
                snapshotId = snapshotId,
                credentialProxy = credentialProxy,
                resourceRequests = resourceRequests,
            )
        }
        throw UnsupportedOperationException(
            "Sandbox lifecycle hooks are not supported by this Sandboxes implementation",
        )
    }

    /**
     * Creates a sandbox from a fsb golden-image template.
     *
     * Template mode fixes the workload shape on the server, and [timeout] is required.
     * Without env or `extensions["bootstrap.execd.runtime-init"] = "enable"`, template
     * creates remain compatible with legacy pools. Passing env requires that opt-in
     * extension on a runtime-init-capable pool; use the env overload for overrides
     * that affect only new standard commands and bash/PTY sessions without restarting
     * the entrypoint.
     *
     * @param templateId Unique identifier of a `Succeeded` template owned by the requester
     * @param timeout Sandbox lifetime. Required in template mode.
     * @param metadata User-defined metadata used for management and filtering
     * @param networkPolicy Optional outbound network policy (egress)
     * @param extensions Opaque extension parameters passed through to the server as-is. Prefer namespaced keys
     * @return Sandbox creation response containing the sandbox id
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String> = emptyMap(),
        networkPolicy: NetworkPolicy? = null,
        extensions: Map<String, String> = emptyMap(),
    ): SandboxCreateResponse =
        throw UnsupportedOperationException(
            "Template-based sandbox creation is not supported by this Sandboxes implementation",
        )

    /**
     * Creates a sandbox from a fsb golden-image template with an optional idle
     * policy.
     *
     * Overload kept source- and binary-compatible for implementers of this
     * type: it delegates to [createSandboxFromTemplate] when [idlePolicy] is
     * null, so overrides of the five-parameter method keep working. Only a
     * non-null [idlePolicy] requires an implementation.
     *
     * Template mode fixes the workload shape on the server, and [timeout] is required.
     * The idle policy is control-plane state (OSEP-0024), not workload shape.
     * Without env or `extensions["bootstrap.execd.runtime-init"] = "enable"`, template
     * creates remain compatible with legacy pools. Passing env requires that opt-in
     * extension on a runtime-init-capable pool; use the env overload for overrides
     * that affect only new standard commands and bash/PTY sessions without restarting
     * the entrypoint.
     *
     * @param templateId Unique identifier of a `Succeeded` template owned by the requester
     * @param timeout Sandbox lifetime. Required in template mode.
     * @param metadata User-defined metadata used for management and filtering
     * @param networkPolicy Optional outbound network policy (egress)
     * @param extensions Opaque extension parameters passed through to the server as-is. Prefer namespaced keys
     * @param idlePolicy Optional idle behavior (OSEP-0024, fast-sandbox only)
     * @return Sandbox creation response containing the sandbox id
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        idlePolicy: IdlePolicy?,
    ): SandboxCreateResponse {
        if (idlePolicy == null) {
            return createSandboxFromTemplate(
                templateId = templateId,
                timeout = timeout,
                metadata = metadata,
                networkPolicy = networkPolicy,
                extensions = extensions,
            )
        }
        throw UnsupportedOperationException(
            "Template-based sandbox creation is not supported by this Sandboxes implementation",
        )
    }

    /** Empty env delegates to the previous overload to preserve existing implementations. */
    fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String> = emptyMap(),
        networkPolicy: NetworkPolicy? = null,
        extensions: Map<String, String> = emptyMap(),
        idlePolicy: IdlePolicy? = null,
        env: Map<String, String> = emptyMap(),
    ): SandboxCreateResponse {
        if (env.isEmpty()) {
            return createSandboxFromTemplate(
                templateId = templateId,
                timeout = timeout,
                metadata = metadata,
                networkPolicy = networkPolicy,
                extensions = extensions,
                idlePolicy = idlePolicy,
            )
        }
        throw UnsupportedOperationException(
            "Template environment overrides are not supported by this Sandboxes implementation",
        )
    }

    /** False secureAccess delegates to the previous overload to preserve existing implementations. */
    fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String> = emptyMap(),
        networkPolicy: NetworkPolicy? = null,
        extensions: Map<String, String> = emptyMap(),
        idlePolicy: IdlePolicy? = null,
        env: Map<String, String> = emptyMap(),
        secureAccess: Boolean,
    ): SandboxCreateResponse {
        if (!secureAccess) {
            return createSandboxFromTemplate(
                templateId = templateId,
                timeout = timeout,
                metadata = metadata,
                networkPolicy = networkPolicy,
                extensions = extensions,
                idlePolicy = idlePolicy,
                env = env,
            )
        }
        throw UnsupportedOperationException(
            "Secure access for template-based sandbox creation is not supported by this Sandboxes implementation",
        )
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
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun createTemplate(request: CreateTemplateRequest): TemplateInfo =
        throw UnsupportedOperationException(
            "Template management is not supported by this Sandboxes implementation",
        )

    /**
     * Retrieves information about an existing template.
     *
     * @param templateId Unique identifier of the template
     * @return Current template information
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun getTemplate(templateId: String): TemplateInfo =
        throw UnsupportedOperationException(
            "Template management is not supported by this Sandboxes implementation",
        )

    /**
     * Lists templates with optional filtering.
     *
     * @param filter Optional filter criteria
     * @return List of template information matching the filter
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun listTemplates(filter: TemplateFilter): PagedTemplateInfos =
        throw UnsupportedOperationException(
            "Template management is not supported by this Sandboxes implementation",
        )

    /**
     * Deletes a template by id.
     *
     * Sandboxes already created from the template are unaffected.
     *
     * @param templateId Unique identifier of the template
     * @throws UnsupportedOperationException if requested from an implementation that does not override this method
     */
    fun deleteTemplate(templateId: String) {
        throw UnsupportedOperationException(
            "Template management is not supported by this Sandboxes implementation",
        )
    }

    /**
     * Retrieves information about an existing sandbox.
     *
     * @param sandboxId Unique identifier of the sandbox
     * @return Current sandbox information
     */
    fun getSandboxInfo(sandboxId: String): SandboxInfo

    /**
     * Lists sandboxes with optional filtering.
     *
     * @param filter Optional filter criteria
     * @return List of sandbox information matching the filter
     */
    fun listSandboxes(filter: SandboxFilter): PagedSandboxInfos

    /**
     * Patches sandbox metadata.
     *
     * @param sandboxId Unique identifier of the sandbox
     * @param patch Metadata merge patch. Non-null values add or replace keys; null values delete keys
     * @return Current sandbox information after applying the patch
     */
    fun patchSandboxMetadata(
        sandboxId: String,
        patch: Map<String, String?>,
    ): SandboxInfo

    fun createSnapshot(
        sandboxId: String,
        name: String? = null,
    ): SnapshotInfo

    /**
     * Creates a snapshot with an explicit mode.
     *
     * The default implementation preserves compatibility with implementations
     * that predate the mode field: it delegates when no mode is requested and
     * rejects mode requests such an implementation cannot express, instead of
     * silently producing a full snapshot.
     */
    fun createSnapshot(
        sandboxId: String,
        name: String?,
        mode: String?,
    ): SnapshotInfo =
        if (mode == null) {
            createSnapshot(sandboxId, name)
        } else {
            throw InvalidArgumentException(
                "createSnapshot(mode) is not supported by this Sandboxes implementation",
            )
        }

    fun getSnapshot(snapshotId: String): SnapshotInfo

    fun listSnapshots(filter: SnapshotFilter): PagedSnapshotInfos

    fun deleteSnapshot(snapshotId: String)

    /**
     * Get sandbox endpoint
     *
     * @param sandboxId sandbox id
     * @param port endpoint port number
     * @return Target sandbox endpoint
     */
    fun getSandboxEndpoint(
        sandboxId: String,
        port: Int,
    ): SandboxEndpoint

    /**
     * Get sandbox endpoint
     *
     * @param sandboxId sandbox id
     * @param port endpoint port number
     * @param useServerProxy whether to use server proxy for endpoint (default false)
     * @return Target sandbox endpoint
     */
    fun getSandboxEndpoint(
        sandboxId: String,
        port: Int,
        useServerProxy: Boolean,
    ): SandboxEndpoint

    /**
     * Get signed sandbox endpoint with an OSEP-0011 route token.
     *
     * @param sandboxId sandbox id
     * @param port endpoint port number
     * @param expires Unix epoch seconds for the signed route token expiry
     * @param useServerProxy whether to use server proxy for endpoint (default false)
     * @return Target sandbox endpoint
     */
    fun getSignedSandboxEndpoint(
        sandboxId: String,
        port: Int,
        expires: Long,
        useServerProxy: Boolean = false,
    ): SandboxEndpoint

    /**
     * Pauses a running sandbox, preserving its state.
     *
     * @param sandboxId Unique identifier of the sandbox
     */
    fun pauseSandbox(sandboxId: String)

    /**
     * Pauses a running sandbox with optional pre-pause memory reclamation (Fast Sandbox).
     *
     * @param sandboxId Unique identifier of the sandbox
     * @param optimize Whether to request best-effort pre-pause memory reclamation
     */
    fun pauseSandbox(
        sandboxId: String,
        optimize: Boolean,
    ) {
        if (!optimize) {
            pauseSandbox(sandboxId)
            return
        }
        throw UnsupportedOperationException("This adapter does not support pause optimization")
    }

    /**
     * Resumes a paused sandbox.
     *
     * @param sandboxId Unique identifier of the sandbox
     */
    fun resumeSandbox(sandboxId: String)

    /** Resume with an explicit Fast Sandbox lifetime, independent of readiness checks. */
    fun resumeSandbox(
        sandboxId: String,
        timeout: Duration,
    ) {
        throw UnsupportedOperationException("This adapter does not support a resume lifetime")
    }

    /**
     * Renew the expiration time of a sandbox.
     *
     * @param sandboxId Unique identifier of the sandbox
     * @param newExpirationTime New expiration timestamp
     *
     * @return Sandbox renew response with new expire info
     */
    fun renewSandboxExpiration(
        sandboxId: String,
        newExpirationTime: OffsetDateTime,
    ): SandboxRenewResponse

    /**
     * Requests irreversible sandbox termination. Returns when deletion is accepted;
     * runtime cleanup may continue afterward.
     *
     * @param sandboxId Unique identifier of the sandbox
     */
    fun killSandbox(sandboxId: String)

    /** Remove all cached endpoints for a sandbox. No-op if caching is disabled. */
    fun invalidateEndpointCache(sandboxId: String) {}
}
