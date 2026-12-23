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

package com.alibaba.opensandbox.sandbox.infrastructure.adapters.service

import com.alibaba.opensandbox.sandbox.HttpClientProvider
import com.alibaba.opensandbox.sandbox.api.SandboxesApi
import com.alibaba.opensandbox.sandbox.api.SnapshotsApi
import com.alibaba.opensandbox.sandbox.api.TemplatesApi
import com.alibaba.opensandbox.sandbox.api.infrastructure.ApiResponse
import com.alibaba.opensandbox.sandbox.api.infrastructure.ClientError
import com.alibaba.opensandbox.sandbox.api.infrastructure.ClientException
import com.alibaba.opensandbox.sandbox.api.infrastructure.ResponseType
import com.alibaba.opensandbox.sandbox.api.infrastructure.Serializer
import com.alibaba.opensandbox.sandbox.api.infrastructure.ServerError
import com.alibaba.opensandbox.sandbox.api.infrastructure.ServerException
import com.alibaba.opensandbox.sandbox.api.infrastructure.Success
import com.alibaba.opensandbox.sandbox.api.models.CreateSandboxRequest
import com.alibaba.opensandbox.sandbox.api.models.CreateSandboxResponse
import com.alibaba.opensandbox.sandbox.api.models.Endpoint
import com.alibaba.opensandbox.sandbox.api.models.PauseSandboxRequest
import com.alibaba.opensandbox.sandbox.api.models.ResumeSandboxRequest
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
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxOrigin
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxRenewResponse
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SnapshotInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateFilter
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.TemplateInfo
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Volume
import com.alibaba.opensandbox.sandbox.domain.services.Sandboxes
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toApiRenewRequest
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toPagedSandboxInfos
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toPagedSnapshotInfos
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSandboxCreateResponse
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSandboxEndpoint
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSandboxInfo
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSandboxRenewResponse
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.SandboxModelConverter.toSnapshotInfo
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.TemplateModelConverter.toApiCreateTemplateRequest
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.TemplateModelConverter.toApiCreateTemplateSandboxRequest
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.TemplateModelConverter.toPagedTemplateInfos
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.TemplateModelConverter.toTemplateInfo
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.decodeResponseBody
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.responseDecodeFailure
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import com.alibaba.opensandbox.sandbox.transport.RequestDeadline
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import org.slf4j.LoggerFactory
import java.net.URLEncoder
import java.nio.charset.StandardCharsets
import java.time.Duration
import java.time.OffsetDateTime
import com.alibaba.opensandbox.sandbox.api.models.Sandbox as ApiSandbox

/**
 * Implementation of [Sandboxes] that adapts OpenAPI-generated [SandboxesApi].
 *
 * This adapter provides a clean abstraction layer between business logic and
 * the auto-generated API client, handling all model conversions and error mapping.
 */
internal class SandboxesAdapter(
    private val provider: HttpClientProvider,
) : Sandboxes {
    private val logger = LoggerFactory.getLogger(SandboxesAdapter::class.java)

    private val api = SandboxesApi(provider.config.getBaseUrl(), provider.authenticatedClient)
    private val snapshotApi = SnapshotsApi(provider.config.getBaseUrl(), provider.authenticatedClient)
    private val templateApi = TemplatesApi(provider.config.getBaseUrl(), provider.authenticatedClient)

    private val endpointCache: com.alibaba.opensandbox.sandbox.infrastructure.cache.EndpointCache? =
        if (!provider.config.endpointCacheDisabled) {
            com.alibaba.opensandbox.sandbox.infrastructure.cache.EndpointCache(
                maxSize = provider.config.endpointCacheSize,
                ttl = provider.config.endpointCacheTtl,
            )
        } else {
            null
        }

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
    ): SandboxCreateResponse =
        createSandbox(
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
            credentialProxy = null,
            resourceRequests = resourceRequests,
        )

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
        credentialProxy: CredentialProxyConfig?,
        resourceRequests: Map<String, String>?,
    ): SandboxCreateResponse =
        createSandbox(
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
            lifecycle = null,
        )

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
        credentialProxy: CredentialProxyConfig?,
        resourceRequests: Map<String, String>?,
        lifecycle: SandboxLifecycle?,
    ): SandboxCreateResponse {
        logger.info("Creating sandbox with startup source: {}", spec?.image ?: snapshotId)

        return try {
            val createRequest =
                SandboxModelConverter.toApiCreateSandboxRequest(
                    spec = spec,
                    entrypoint = entrypoint,
                    env = env,
                    metadata = metadata,
                    timeout = timeout,
                    resource = resource,
                    platform = platform,
                    networkPolicy = networkPolicy,
                    credentialProxy = credentialProxy,
                    secureAccess = secureAccess,
                    extensions = extensions,
                    volumes = volumes,
                    snapshotId = snapshotId,
                    resourceRequests = resourceRequests,
                    lifecycle = lifecycle,
                )
            val isPoolOnly = spec == null && snapshotId.isNullOrBlank() && !extensions["poolRef"].isNullOrBlank()
            val apiResponse =
                if (isPoolOnly || (snapshotId != null && (entrypoint == null || createRequest.resourceLimits == null))) {
                    postCreateSandbox(
                        createRequest = createRequest,
                        omitNullWorkloadFields = isPoolOnly,
                        tolerateMissingEntrypoint = isPoolOnly && entrypoint == null,
                    )
                } else {
                    api.sandboxesPost(createRequest)
                }
            val response = apiResponse.toSandboxCreateResponse()

            logger.info("Successfully created sandbox: {}", response.id)
            response
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    private fun postCreateSandbox(
        createRequest: CreateSandboxRequest,
        omitNullWorkloadFields: Boolean,
        tolerateMissingEntrypoint: Boolean,
    ): CreateSandboxResponse {
        // The generated client encodes optional defaults as JSON null. Preserve all
        // other fields (including a null timeout for manual cleanup).
        val json = Serializer.kotlinxSerializationJson
        val encoded = json.encodeToJsonElement(CreateSandboxRequest.serializer(), createRequest).jsonObject.toMutableMap()
        if (createRequest.entrypoint == null) {
            encoded.remove("entrypoint")
        }
        if (createRequest.resourceLimits == null) {
            encoded.remove("resourceLimits")
        }
        if (omitNullWorkloadFields) {
            for (key in listOf("image", "snapshotId", "templateId", "resourceLimits")) {
                if (encoded[key] is JsonNull) {
                    encoded.remove(key)
                }
            }
        }
        val body = JsonObject(encoded).toString().toRequestBody("application/json".toMediaType())
        val url = provider.config.getBaseUrl().toHttpUrl().newBuilder().addPathSegment("sandboxes").build()
        val request = Request.Builder().url(url).post(body).header("Accept", "application/json").build()
        provider.authenticatedClient.newCall(request).execute().use { response ->
            val responseBody = response.body?.string().orEmpty()
            if (response.isSuccessful) {
                if (!tolerateMissingEntrypoint) {
                    val operation = if (omitNullWorkloadFields) "create sandbox" else "restore sandbox"
                    return json.decodeResponseBody(CreateSandboxResponse.serializer(), responseBody, operation)
                }
                return try {
                    val element = json.parseToJsonElement(responseBody).jsonObject.toMutableMap()
                    val existingEntrypoint = element["entrypoint"]
                    if (existingEntrypoint == null || existingEntrypoint is JsonNull) {
                        element["entrypoint"] = JsonArray(emptyList())
                    }
                    json.decodeFromJsonElement(CreateSandboxResponse.serializer(), JsonObject(element))
                } catch (e: Exception) {
                    throw responseDecodeFailure("create sandbox", responseBody, e)
                } catch (e: LinkageError) {
                    throw responseDecodeFailure("create sandbox", responseBody, e)
                }
            }
            throw response.toSandboxApiException(responseBody) { statusCode, message ->
                "Failed to create sandbox. Status code: $statusCode, Body: $message"
            }
        }
    }

    override fun getSandboxInfo(sandboxId: String): SandboxInfo {
        logger.debug("Retrieving sandbox information: {}", sandboxId)

        return try {
            api.sandboxesSandboxIdGet(sandboxId).toSandboxInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun listSandboxes(filter: SandboxFilter): PagedSandboxInfos {
        logger.debug("Listing sandboxes with filter: {}", filter)
        val metadataQuery = filter.metadata?.takeUnless { it.isEmpty() }?.let(::encodeMetadataFilter)
        return try {
            api.sandboxesGet(filter.states, metadataQuery, filter.page, filter.pageSize).toPagedSandboxInfos()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun patchSandboxMetadata(
        sandboxId: String,
        patch: Map<String, String?>,
    ): SandboxInfo {
        return try {
            patchSandboxMetadataRaw(sandboxId, patch).toSandboxInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    private fun patchSandboxMetadataRaw(
        sandboxId: String,
        patch: Map<String, String?>,
    ): ApiSandbox {
        // The generated Kotlin client currently maps the merge-patch body to
        // Map<String, String>, which drops the null value used to delete keys.
        val url =
            provider.config.getBaseUrl().toHttpUrl().newBuilder()
                .addPathSegment("sandboxes")
                .addPathSegment(sandboxId)
                .addPathSegment("metadata")
                .build()
        val body =
            Serializer.kotlinxSerializationJson
                .encodeToString<Map<String, String?>>(patch)
                .toRequestBody("application/json".toMediaType())
        val request =
            Request.Builder()
                .url(url)
                .patch(body)
                .header("Accept", "application/json")
                .build()

        provider.authenticatedClient.newCall(request).execute().use { response ->
            val responseBody = response.body?.string().orEmpty()
            if (response.isSuccessful) {
                return Serializer.kotlinxSerializationJson.decodeResponseBody(
                    ApiSandbox.serializer(),
                    responseBody,
                    "patch sandbox metadata",
                )
            }
            throw response.toSandboxApiException(responseBody) { statusCode, body ->
                "Failed to patch sandbox metadata. Status code: $statusCode, Body: $body"
            }
        }
    }

    override fun createSnapshot(
        sandboxId: String,
        name: String?,
    ): SnapshotInfo = createSnapshot(sandboxId, name, null)

    override fun createSnapshot(
        sandboxId: String,
        name: String?,
        mode: String?,
    ): SnapshotInfo {
        val body = createSnapshotRequestBody(name, mode)
        return try {
            snapshotApi.sandboxesSandboxIdSnapshotsPost(sandboxId, body)
                .toSnapshotInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    /**
     * Builds the create-snapshot request body, or null when there is nothing to send.
     *
     * An unset mode passes an explicit null so the generated enum default (`full`)
     * never reaches the wire: servers that predate the mode field must not see it.
     */
    private fun createSnapshotRequestBody(
        name: String?,
        mode: String?,
    ): com.alibaba.opensandbox.sandbox.api.models.CreateSnapshotRequest? =
        when {
            name == null && mode == null -> null
            mode == null -> com.alibaba.opensandbox.sandbox.api.models.CreateSnapshotRequest(name = name, mode = null)
            else ->
                com.alibaba.opensandbox.sandbox.api.models.CreateSnapshotRequest(
                    name = name,
                    mode =
                        com.alibaba.opensandbox.sandbox.api.models.CreateSnapshotRequest.Mode.entries
                            .firstOrNull { candidate -> candidate.value == mode }
                            ?: throw InvalidArgumentException(
                                "Unknown snapshot mode: $mode. " +
                                    "Use SnapshotMode.FULL or SnapshotMode.ROOTFS_ONLY.",
                            ),
                )
        }

    override fun getSnapshot(snapshotId: String): SnapshotInfo {
        return try {
            snapshotApi.snapshotsSnapshotIdGet(snapshotId).toSnapshotInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun listSnapshots(filter: SnapshotFilter): PagedSnapshotInfos {
        return try {
            snapshotApi.snapshotsGet(filter.sandboxId, filter.name, filter.states, filter.page, filter.pageSize).toPagedSnapshotInfos()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun deleteSnapshot(snapshotId: String) {
        try {
            snapshotApi.snapshotsSnapshotIdDelete(snapshotId)
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    /**
     * Delegates the previous template signature to the idle-policy overload,
     * preserving behavior for five-argument call sites.
     */
    override fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
    ): SandboxCreateResponse =
        createSandboxFromTemplate(
            templateId = templateId,
            timeout = timeout,
            metadata = metadata,
            networkPolicy = networkPolicy,
            extensions = extensions,
            idlePolicy = null,
        )

    override fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        idlePolicy: IdlePolicy?,
    ): SandboxCreateResponse =
        createSandboxFromTemplate(
            templateId = templateId,
            timeout = timeout,
            metadata = metadata,
            networkPolicy = networkPolicy,
            extensions = extensions,
            idlePolicy = idlePolicy,
            env = emptyMap(),
        )

    override fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        idlePolicy: IdlePolicy?,
        env: Map<String, String>,
    ): SandboxCreateResponse =
        createSandboxFromTemplate(
            templateId = templateId,
            timeout = timeout,
            metadata = metadata,
            networkPolicy = networkPolicy,
            extensions = extensions,
            idlePolicy = idlePolicy,
            env = env,
            secureAccess = false,
        )

    override fun createSandboxFromTemplate(
        templateId: String,
        timeout: Duration,
        metadata: Map<String, String>,
        networkPolicy: NetworkPolicy?,
        extensions: Map<String, String>,
        idlePolicy: IdlePolicy?,
        env: Map<String, String>,
        secureAccess: Boolean,
    ): SandboxCreateResponse {
        logger.info("Creating sandbox from template: {}", templateId)

        return try {
            val createRequest =
                toApiCreateTemplateSandboxRequest(
                    templateId = templateId,
                    timeout = timeout,
                    metadata = metadata,
                    networkPolicy = networkPolicy,
                    extensions = extensions,
                    idlePolicy = idlePolicy,
                    env = env,
                    secureAccess = secureAccess,
                )
            val response = api.sandboxesPost(createRequest).toSandboxCreateResponse()

            logger.info("Successfully created sandbox {} from template {}", response.id, templateId)
            response
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun createTemplate(request: CreateTemplateRequest): TemplateInfo {
        logger.info("Creating template for image: {}", request.image)

        return try {
            templateApi.createTemplate(request.toApiCreateTemplateRequest()).toTemplateInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun getTemplate(templateId: String): TemplateInfo {
        logger.debug("Retrieving template information: {}", templateId)

        return try {
            templateApi.getTemplate(templateId).toTemplateInfo()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun listTemplates(filter: TemplateFilter): PagedTemplateInfos {
        logger.debug("Listing templates with filter: {}", filter)
        val metadataQuery = filter.metadata?.takeUnless { it.isEmpty() }?.let(::encodeMetadataFilter)
        return try {
            templateApi.listTemplates(metadataQuery, filter.page, filter.pageSize).toPagedTemplateInfos()
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun deleteTemplate(templateId: String) {
        logger.info("Deleting template: {}", templateId)

        try {
            templateApi.deleteTemplate(templateId)
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun getSandboxEndpoint(
        sandboxId: String,
        port: Int,
    ): SandboxEndpoint {
        return getSandboxEndpoint(sandboxId, port, false)
    }

    override fun getSandboxEndpoint(
        sandboxId: String,
        port: Int,
        useServerProxy: Boolean,
    ): SandboxEndpoint {
        val cache = endpointCache ?: return fetchSandboxEndpoint(sandboxId, port, useServerProxy)
        val key = com.alibaba.opensandbox.sandbox.infrastructure.cache.EndpointCacheKey(sandboxId, port, useServerProxy)
        return cache.getOrFetch(key) { fetchSandboxEndpoint(sandboxId, port, useServerProxy) }
    }

    private fun fetchSandboxEndpoint(
        sandboxId: String,
        port: Int,
        useServerProxy: Boolean,
    ): SandboxEndpoint {
        logger.debug("Retrieving sandbox endpoint: {}, port {}", sandboxId, port)
        return try {
            RequestDeadline.execute(provider.authenticatedClient) { client ->
                val effectiveApi = if (client === provider.authenticatedClient) api else SandboxesApi(provider.config.getBaseUrl(), client)
                effectiveApi
                    .sandboxesSandboxIdEndpointsPortGetWithHttpInfo(sandboxId, port, useServerProxy, null)
                    .toSandboxEndpointWithOrigin()
            }
        } catch (e: InterruptedException) {
            Thread.currentThread().interrupt()
            throw e
        } catch (e: Exception) {
            logger.error("Failed to retrieve sandbox endpoint for sandbox {}", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    override fun invalidateEndpointCache(sandboxId: String) {
        endpointCache?.invalidate(sandboxId)
    }

    override fun getSignedSandboxEndpoint(
        sandboxId: String,
        port: Int,
        expires: Long,
        useServerProxy: Boolean,
    ): SandboxEndpoint {
        logger.debug("Retrieving signed sandbox endpoint: {}, port {}", sandboxId, port)
        return try {
            api.sandboxesSandboxIdEndpointsPortGetWithHttpInfo(sandboxId, port, useServerProxy, expires.toString())
                .toSandboxEndpointWithOrigin()
        } catch (e: Exception) {
            logger.error("Failed to retrieve signed sandbox endpoint for sandbox {}", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    override fun pauseSandbox(sandboxId: String) = sendPause(sandboxId, null)

    override fun pauseSandbox(
        sandboxId: String,
        optimize: Boolean,
    ) = sendPause(sandboxId, if (optimize) PauseSandboxRequest(optimize = true) else null)

    private fun sendPause(
        sandboxId: String,
        request: PauseSandboxRequest?,
    ) {
        logger.info("Pausing sandbox: {}", sandboxId)

        try {
            api.sandboxesSandboxIdPausePost(sandboxId, request)
            logger.info("Initiated pause for sandbox: {}", sandboxId)
        } catch (e: Exception) {
            logger.error("Failed to initiate pause sandbox: {}", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    override fun resumeSandbox(sandboxId: String) = sendResume(sandboxId, null)

    override fun resumeSandbox(
        sandboxId: String,
        timeout: Duration,
    ) {
        if (timeout.seconds <= 0 || timeout.nano != 0) {
            throw InvalidArgumentException(message = "Resume lifetime must be a positive whole number of seconds")
        }
        sendResume(sandboxId, ResumeSandboxRequest(timeout = timeout.seconds))
    }

    private fun sendResume(
        sandboxId: String,
        request: ResumeSandboxRequest?,
    ) {
        logger.info("Resuming sandbox: {}", sandboxId)

        try {
            api.sandboxesSandboxIdResumePost(sandboxId, request)
            logger.info("Initiated resume for sandbox: {}", sandboxId)
        } catch (e: Exception) {
            logger.error("Failed initiate resume sandbox: {}", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    override fun renewSandboxExpiration(
        sandboxId: String,
        newExpirationTime: OffsetDateTime,
    ): SandboxRenewResponse {
        logger.info("Renew sandbox {} expiration to {}", sandboxId, newExpirationTime)

        return try {
            val response =
                api.sandboxesSandboxIdRenewExpirationPost(
                    sandboxId,
                    newExpirationTime.toApiRenewRequest(),
                ).toSandboxRenewResponse()

            logger.info("Successfully renewed sandbox {} expiration", sandboxId)

            response
        } catch (e: Exception) {
            logger.error("Failed to renew sandbox {} expiration", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    override fun killSandbox(sandboxId: String) {
        logger.info("Terminating sandbox: {}", sandboxId)

        return try {
            api.sandboxesSandboxIdDelete(sandboxId)
            logger.info("Sandbox deletion accepted: {}", sandboxId)
        } catch (e: Exception) {
            logger.error("Failed to terminate sandbox: {}", sandboxId, e)
            throw e.toSandboxException()
        }
    }

    /**
     * Encodes a metadata filter for the `metadata` query parameter.
     *
     * Keys and values are percent-encoded exactly once before joining. The HTTP
     * client percent-encodes the query value once more and the server decodes its
     * layer before splitting with parse_qsl, so keys and values containing `&`,
     * `=` or `%` round-trip losslessly.
     */
    private fun encodeMetadataFilter(metadata: Map<String, String>): String =
        metadata.entries.joinToString("&") { (key, value) ->
            "${encodeMetadataFilterToken(key)}=${encodeMetadataFilterToken(value)}"
        }

    private fun encodeMetadataFilterToken(token: String): String = URLEncoder.encode(token, StandardCharsets.UTF_8.name())

    /**
     * Unwraps a successful endpoint lookup and carries the server-reported sandbox
     * origin (`OPEN-SANDBOX-ORIGIN` response header) into the domain endpoint.
     *
     * Non-success responses are rethrown as the generated client exceptions so the
     * standard error mapping keeps applying, mirroring the generated plain-method
     * unwrapping.
     */
    private fun ApiResponse<Endpoint?>.toSandboxEndpointWithOrigin(): SandboxEndpoint =
        when (responseType) {
            ResponseType.Success -> {
                val success = this as Success<Endpoint?>
                val body =
                    success.data
                        ?: throw IllegalStateException("Sandbox endpoint response did not contain body")
                body.toSandboxEndpoint(success.headers.extractSandboxOrigin())
            }
            ResponseType.Informational, ResponseType.Redirection ->
                throw UnsupportedOperationException("Client does not support informational/redirection responses.")
            ResponseType.ClientError -> {
                val error = this as ClientError<*>
                throw ClientException("Client error : ${error.statusCode} ${error.message.orEmpty()} ${error.body}", error.statusCode, this)
            }
            ResponseType.ServerError -> {
                val error = this as ServerError<*>
                throw ServerException("Server error : ${error.statusCode} ${error.message.orEmpty()} ${error.body}", error.statusCode, this)
            }
        }

    private fun Map<String, List<String>>.extractSandboxOrigin(): String? =
        entries.firstOrNull { (key, _) -> key.equals(SandboxOrigin.HEADER_NAME, ignoreCase = true) }
            ?.value?.firstOrNull()?.takeIf { it.isNotBlank() }
}
