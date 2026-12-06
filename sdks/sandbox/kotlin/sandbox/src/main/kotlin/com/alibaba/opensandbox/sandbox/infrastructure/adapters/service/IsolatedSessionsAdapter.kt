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

import com.alibaba.opensandbox.sandbox.HttpClientProvider
import com.alibaba.opensandbox.sandbox.api.models.execd.EventNode
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.BindMount
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.CreateIsolatedSessionRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.EnvPassthroughSpec
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.HardeningLayerState
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.HardeningStatus
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedBackgroundRun
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedCapabilities
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedCommitRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedCommitResult
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedOverlaySpec
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunLogs
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunOpts
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunRequest
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedRunStatus
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedSessionInfo
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedSessionState
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedSessionSummary
import com.alibaba.opensandbox.sandbox.domain.models.execd.isolated.IsolatedWorkspaceSpec
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.Filesystem
import com.alibaba.opensandbox.sandbox.domain.services.IsolationService
import com.alibaba.opensandbox.sandbox.domain.services.IsolationSession
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.ExecutionEventDispatcher
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.decodeResponseBody
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import okhttp3.Headers
import okhttp3.Headers.Companion.toHeaders
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.Interceptor
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import org.slf4j.LoggerFactory
import java.io.FilterInputStream
import java.io.InputStream
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.util.concurrent.atomic.AtomicBoolean

@Serializable
private data class IsolatedCreateBody(
    val workspace: IsolatedWorkspaceBody? = null,
    val overlays: List<IsolatedOverlayBody>? = null,
    val profile: String? = null,
    val extra_writable: List<String>? = null,
    val binds: List<BindMountBody>? = null,
    val share_net: Boolean? = null,
    val env_passthrough: EnvPassthroughBody? = null,
    val uid: Long? = null,
    val gid: Long? = null,
    val uid_mode: String? = null,
    val idle_timeout_seconds: Int? = null,
)

@Serializable
private data class IsolatedWorkspaceBody(val path: String, val mode: String? = null)

@Serializable
private data class IsolatedOverlayBody(
    val path: String,
    val mode: String? = null,
    val persist: Boolean? = null,
)

@Serializable
private data class BindMountBody(
    val source: String,
    val dest: String? = null,
    val readonly: Boolean? = null,
)

@Serializable
private data class EnvPassthroughBody(val mode: String? = null, val keys: List<String>? = null)

@Serializable
private data class IsolatedRunBody(
    val code: String,
    val envs: Map<String, String>? = null,
    val timeout_seconds: Int? = null,
    val background: Boolean? = null,
)

@Serializable
private data class IsolatedBackgroundRunResponse(
    val session_id: String,
    val run_id: String,
    val started_at: String? = null,
)

@Serializable
private data class IsolatedRunStatusResponse(
    val session_id: String,
    val run_id: String,
    val running: Boolean = false,
    val exit_code: Int? = null,
    val error: String? = null,
    val started_at: String? = null,
    val finished_at: String? = null,
)

@Serializable
private data class IsolatedSessionInfoResponse(
    val session_id: String,
    val created_at: String? = null,
)

@Serializable
private data class IsolatedSessionStateResponse(
    val status: String,
    val created_at: String? = null,
    val last_run_at: String? = null,
    val idle_remaining_seconds: Int? = null,
    // Creation-parameter echo fields. Older execd builds omit them.
    val profile: String? = null,
    val workspace: IsolatedWorkspaceBody? = null,
    val overlays: List<IsolatedOverlayBody>? = null,
    val extra_writable: List<String>? = null,
    val binds: List<BindMountBody>? = null,
    val share_net: Boolean? = null,
    val env_passthrough: EnvPassthroughBody? = null,
    val uid: Long? = null,
    val gid: Long? = null,
    val uid_mode: String? = null,
    val idle_timeout_seconds: Int? = null,
)

private fun IsolatedOverlayBody.toDomain(): IsolatedOverlaySpec = IsolatedOverlaySpec(path = path, mode = mode, persist = persist)

@Serializable
private data class IsolatedSessionSummaryResponse(
    val session_id: String,
    val status: String,
    val created_at: String? = null,
    val last_run_at: String? = null,
    val idle_remaining_seconds: Int? = null,
)

@Serializable
private data class ListIsolatedSessionsResponse(
    val sessions: List<IsolatedSessionSummaryResponse> = emptyList(),
)

@Serializable
private data class IsolatedCapabilitiesResponse(
    val available: Boolean = false,
    val isolator: String? = null,
    val version: String? = null,
    val message: String? = null,
    val setpriv_available: Boolean = false,
    val userns_available: Boolean = false,
    val commit_supported: Boolean = false,
    val diff_supported: Boolean = false,
    val hardening: HardeningStatusResponse? = null,
)

@Serializable
private data class HardeningStatusResponse(
    val init_mode: String? = null,
    val signal_shield: Boolean = false,
    val cap_drop: HardeningLayerStateResponse? = null,
    val seccomp: HardeningLayerStateResponse? = null,
    val landlock: HardeningLayerStateResponse? = null,
    val ebpf: HardeningLayerStateResponse? = null,
    val cgroup_qos: HardeningLayerStateResponse? = null,
)

@Serializable
private data class HardeningLayerStateResponse(
    val state: String? = null,
    val message: String? = null,
)

@Serializable
private data class IsolatedCommitBody(
    val paths: List<String>? = null,
    val reset_upper_after: Boolean = false,
)

@Serializable
private data class IsolatedCommitWireResponse(
    val committed_paths: List<String> = emptyList(),
    val files_written: Int = 0,
    val entries_deleted: Int = 0,
    val upper_reset: Boolean = false,
)

private const val SERVER_PROXY_API_KEY_HEADER = "OPEN-SANDBOX-API-KEY"

private class ResponseOwnedInputStream(
    delegate: InputStream,
    private val response: Response,
) : FilterInputStream(delegate) {
    private val closed = AtomicBoolean(false)

    override fun close() {
        if (closed.compareAndSet(false, true)) {
            try {
                super.close()
            } finally {
                response.close()
            }
        }
    }
}

private class ServerProxyApiKeyRedirectInterceptor : Interceptor {
    override fun intercept(chain: Interceptor.Chain): Response {
        val request = chain.request()
        if (request.header(SERVER_PROXY_API_KEY_HEADER) == null) {
            return chain.proceed(request)
        }
        val origin = chain.call().request().url
        val sameOrigin =
            origin.scheme == request.url.scheme &&
                origin.host == request.url.host &&
                origin.port == request.url.port
        if (sameOrigin) {
            return chain.proceed(request)
        }
        return chain.proceed(request.newBuilder().removeHeader(SERVER_PROXY_API_KEY_HEADER).build())
    }
}

private fun HardeningLayerStateResponse.toDomain(): HardeningLayerState = HardeningLayerState(state = state, message = message)

private val json = Json { ignoreUnknownKeys = true }

private const val TAIL_CURSOR_HEADER = "EXECD-ISOLATED-TAIL-CURSOR"

private class IsolationSessionHandle(
    override val info: IsolatedSessionInfo,
    private val adapter: IsolatedSessionsAdapter,
) : IsolationSession {
    override val sessionId: String get() = info.sessionId

    override val files: Filesystem by lazy {
        IsolatedFilesystemAdapter(adapter.httpClientProvider, adapter.execdEndpoint, info.sessionId)
    }

    override fun run(request: IsolatedRunRequest): Execution = adapter.runInternal(info.sessionId, request)

    override fun runBackground(
        code: String,
        opts: IsolatedRunOpts?,
    ): IsolatedBackgroundRun = adapter.runBackgroundInternal(info.sessionId, code, opts)

    override fun getRunStatus(runId: String): IsolatedRunStatus = adapter.getRunStatusInternal(info.sessionId, runId)

    override fun getRunLogs(
        runId: String,
        cursor: Long,
    ): IsolatedRunLogs = adapter.getRunLogsInternal(info.sessionId, runId, cursor)

    override fun get(): IsolatedSessionState = adapter.getInternal(info.sessionId)

    override fun diff(path: String?): ByteArray = adapter.diff(info.sessionId, path)

    override fun openDiffStream(path: String?): InputStream = adapter.openDiffStream(info.sessionId, path)

    override fun commit(request: IsolatedCommitRequest): IsolatedCommitResult = adapter.commit(info.sessionId, request)

    override fun delete() = adapter.deleteInternal(info.sessionId)
}

internal class IsolatedSessionsAdapter(
    internal val httpClientProvider: HttpClientProvider,
    internal val execdEndpoint: SandboxEndpoint,
) : IsolationService {
    private val logger = LoggerFactory.getLogger(IsolatedSessionsAdapter::class.java)
    private val execdBaseUrl =
        "${httpClientProvider.config.protocol}://${execdEndpoint.endpoint}"
    private val jsonHttpClient: OkHttpClient by lazy {
        httpClientProvider.httpClient.newBuilder()
            .addNetworkInterceptor(ServerProxyApiKeyRedirectInterceptor())
            .build()
    }
    private val diffTransferClient: OkHttpClient by lazy {
        httpClientProvider.transferClient.newBuilder()
            .addNetworkInterceptor(ServerProxyApiKeyRedirectInterceptor())
            .build()
    }
    private val sseHttpClient: OkHttpClient by lazy {
        httpClientProvider.sseClient.newBuilder()
            .addNetworkInterceptor(ServerProxyApiKeyRedirectInterceptor())
            .build()
    }

    private fun buildExecdHeaders(): Headers {
        val builder = execdEndpoint.headers.toHeaders().newBuilder()
        if (httpClientProvider.config.useServerProxy) {
            val apiKey = httpClientProvider.config.getApiKey()
            val hasExplicitKey =
                builder[SERVER_PROXY_API_KEY_HEADER] != null ||
                    httpClientProvider.config.headers.keys.any {
                        it.equals(SERVER_PROXY_API_KEY_HEADER, ignoreCase = true)
                    }
            if (apiKey.isNotBlank() && !hasExplicitKey) {
                builder.set(SERVER_PROXY_API_KEY_HEADER, apiKey)
            }
        }
        return builder.build()
    }

    override fun create(request: CreateIsolatedSessionRequest): IsolationSession {
        require(request.workspace != null || !request.overlays.isNullOrEmpty()) {
            "workspace or overlays is required"
        }
        try {
            val body =
                IsolatedCreateBody(
                    // The legacy workspace field is prepended to overlays,
                    // mirroring the request-level sugar semantics.
                    workspace =
                        request.workspace?.let {
                            IsolatedWorkspaceBody(it.path, it.mode)
                        },
                    overlays =
                        request.overlays?.map {
                            IsolatedOverlayBody(it.path, it.mode, it.persist)
                        },
                    profile = request.profile,
                    extra_writable = request.extraWritable,
                    binds =
                        request.binds?.map { BindMountBody(it.source, it.dest, it.readonly) },
                    share_net = request.shareNet,
                    env_passthrough =
                        request.envPassthrough?.let { EnvPassthroughBody(it.mode, it.keys) },
                    uid = request.uid,
                    gid = request.gid,
                    uid_mode = request.uidMode,
                    idle_timeout_seconds = request.idleTimeoutSeconds,
                )
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session")
                    .post(
                        json
                            .encodeToString(IsolatedCreateBody.serializer(), body)
                            .toRequestBody("application/json".toMediaType()),
                    )
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "create isolated session")
                val resp =
                    json.decodeResponseBody(
                        IsolatedSessionInfoResponse.serializer(),
                        response.body!!.string(),
                        "create isolated session",
                    )
                val info =
                    IsolatedSessionInfo(
                        sessionId = resp.session_id,
                        createdAt = resp.created_at?.let { parseDateTime(it) },
                    )
                return IsolationSessionHandle(info, this)
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun attach(sessionId: String): IsolationSession {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId")
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "attach isolated session")
                val resp =
                    json.decodeResponseBody(
                        IsolatedSessionStateResponse.serializer(),
                        response.body!!.string(),
                        "attach isolated session",
                    )
                val info =
                    IsolatedSessionInfo(
                        sessionId = sessionId,
                        createdAt = resp.created_at?.let { parseDateTime(it) },
                        profile = resp.profile,
                        workspace =
                            resp.workspace?.let {
                                IsolatedWorkspaceSpec(path = it.path, mode = it.mode)
                            },
                        overlays = resp.overlays?.map { it.toDomain() },
                        extraWritable = resp.extra_writable,
                        binds =
                            resp.binds?.map { BindMount(it.source, it.dest, it.readonly) },
                        shareNet = resp.share_net,
                        envPassthrough =
                            resp.env_passthrough?.let {
                                EnvPassthroughSpec(
                                    mode = it.mode ?: "deny",
                                    keys = it.keys ?: emptyList(),
                                )
                            },
                        uid = resp.uid,
                        gid = resp.gid,
                        uidMode = resp.uid_mode,
                        idleTimeoutSeconds = resp.idle_timeout_seconds,
                    )
                return IsolationSessionHandle(info, this)
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun getInternal(sessionId: String): IsolatedSessionState {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId")
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "get isolated session")
                val resp =
                    json.decodeResponseBody(
                        IsolatedSessionStateResponse.serializer(),
                        response.body!!.string(),
                        "get isolated session",
                    )
                return IsolatedSessionState(
                    status = resp.status,
                    createdAt = resp.created_at?.let { parseDateTime(it) },
                    lastRunAt = resp.last_run_at?.let { parseDateTime(it) },
                    idleRemainingSeconds = resp.idle_remaining_seconds,
                    profile = resp.profile,
                    workspace =
                        resp.workspace?.let {
                            IsolatedWorkspaceSpec(path = it.path, mode = it.mode)
                        },
                    overlays = resp.overlays?.map { it.toDomain() },
                    extraWritable = resp.extra_writable,
                    binds =
                        resp.binds?.map { BindMount(it.source, it.dest, it.readonly) },
                    shareNet = resp.share_net,
                    envPassthrough =
                        resp.env_passthrough?.let {
                            EnvPassthroughSpec(
                                mode = it.mode ?: "deny",
                                keys = it.keys ?: emptyList(),
                            )
                        },
                    uid = resp.uid,
                    gid = resp.gid,
                    uidMode = resp.uid_mode,
                    idleTimeoutSeconds = resp.idle_timeout_seconds,
                )
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun runInternal(
        sessionId: String,
        request: IsolatedRunRequest,
    ): Execution {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        require(request.code.isNotBlank()) { "code cannot be empty" }
        try {
            val body =
                IsolatedRunBody(
                    code = request.code,
                    envs = request.envs,
                    timeout_seconds = request.timeoutSeconds,
                )
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId/run")
                    .post(
                        json
                            .encodeToString(IsolatedRunBody.serializer(), body)
                            .toRequestBody("application/json".toMediaType()),
                    )
                    .headers(buildExecdHeaders())
                    .build()

            val execution = Execution()

            sseHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "run in isolated session")
                response.body?.byteStream()?.bufferedReader(Charsets.UTF_8)?.use { reader ->
                    val dispatcher = ExecutionEventDispatcher(execution, null)
                    ExecdEventSupport.eventLines(reader).forEach { line ->
                        decodeEventLine(line)?.let(dispatcher::dispatch)
                    }
                }
            }

            execution.exitCode = inferExitCode(execution)
            return execution
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun runBackgroundInternal(
        sessionId: String,
        code: String,
        opts: IsolatedRunOpts? = null,
    ): IsolatedBackgroundRun {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        require(code.isNotBlank()) { "code cannot be empty" }
        try {
            val body =
                IsolatedRunBody(
                    code = code,
                    envs = opts?.envs,
                    // timeout_seconds is foreground-only and deliberately not sent.
                    timeout_seconds = null,
                    background = true,
                )
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId/run")
                    .post(
                        json
                            .encodeToString(IsolatedRunBody.serializer(), body)
                            .toRequestBody("application/json".toMediaType()),
                    )
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                if (response.code != 202) {
                    throw response.toSandboxApiException { statusCode, body ->
                        "run background in isolated session failed. Status: $statusCode, Body: $body"
                    }
                }
                val resp =
                    json.decodeResponseBody(
                        IsolatedBackgroundRunResponse.serializer(),
                        response.body!!.string(),
                        "run background in isolated session",
                    )
                return IsolatedBackgroundRun(
                    sessionId = resp.session_id,
                    runId = resp.run_id,
                    startedAt = resp.started_at?.let { parseDateTime(it) },
                )
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun getRunStatusInternal(
        sessionId: String,
        runId: String,
    ): IsolatedRunStatus {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        require(runId.isNotBlank()) { "runId cannot be empty" }
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId/runs/$runId")
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "get isolated run status")
                val resp =
                    json.decodeResponseBody(
                        IsolatedRunStatusResponse.serializer(),
                        response.body!!.string(),
                        "get isolated run status",
                    )
                return IsolatedRunStatus(
                    sessionId = resp.session_id,
                    runId = resp.run_id,
                    running = resp.running,
                    exitCode = resp.exit_code,
                    error = resp.error,
                    startedAt = resp.started_at?.let { parseDateTime(it) },
                    finishedAt = resp.finished_at?.let { parseDateTime(it) },
                )
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun getRunLogsInternal(
        sessionId: String,
        runId: String,
        cursor: Long = 0,
    ): IsolatedRunLogs {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        require(runId.isNotBlank()) { "runId cannot be empty" }
        require(cursor >= 0) { "cursor cannot be negative" }
        try {
            val urlBuilder =
                "$execdBaseUrl/v1/isolated/session/$sessionId/runs/$runId/logs".toHttpUrl().newBuilder()
            if (cursor > 0) {
                urlBuilder.addQueryParameter("cursor", cursor.toString())
            }
            val httpRequest =
                Request.Builder()
                    .url(urlBuilder.build())
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "get isolated run logs")
                val bytes = response.body!!.bytes()
                val text = bytes.toString(Charsets.UTF_8)
                val nextCursor =
                    response.header(TAIL_CURSOR_HEADER)?.toLongOrNull()
                        ?: (cursor + bytes.size)
                return IsolatedRunLogs(text = text, cursor = nextCursor)
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    internal fun deleteInternal(sessionId: String) {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/session/$sessionId")
                    .delete()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "delete isolated session")
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun capabilities(): IsolatedCapabilities {
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/capabilities")
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "get isolated capabilities")
                val resp =
                    json.decodeResponseBody(
                        IsolatedCapabilitiesResponse.serializer(),
                        response.body!!.string(),
                        "get isolated capabilities",
                    )
                return IsolatedCapabilities(
                    available = resp.available,
                    isolator = resp.isolator,
                    version = resp.version,
                    message = resp.message,
                    setprivAvailable = resp.setpriv_available,
                    usernsAvailable = resp.userns_available,
                    commitSupported = resp.commit_supported,
                    diffSupported = resp.diff_supported,
                    hardening =
                        resp.hardening?.let {
                            HardeningStatus(
                                initMode = it.init_mode,
                                signalShield = it.signal_shield,
                                capDrop = it.cap_drop?.toDomain(),
                                seccomp = it.seccomp?.toDomain(),
                                landlock = it.landlock?.toDomain(),
                                ebpf = it.ebpf?.toDomain(),
                                cgroupQos = it.cgroup_qos?.toDomain(),
                            )
                        },
                )
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun list(): List<IsolatedSessionSummary> {
        try {
            val httpRequest =
                Request.Builder()
                    .url("$execdBaseUrl/v1/isolated/sessions")
                    .get()
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "list isolated sessions")
                val resp =
                    json.decodeResponseBody(
                        ListIsolatedSessionsResponse.serializer(),
                        response.body!!.string(),
                        "list isolated sessions",
                    )
                return resp.sessions.map { summary ->
                    return@map IsolatedSessionSummary(
                        sessionId = summary.session_id,
                        status = summary.status,
                        createdAt = summary.created_at?.let { parseDateTime(it) },
                        lastRunAt = summary.last_run_at?.let { parseDateTime(it) },
                        idleRemainingSeconds = summary.idle_remaining_seconds,
                    )
                }
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun openDiffStream(
        sessionId: String,
        path: String?,
    ): InputStream {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        try {
            val urlBuilder =
                "$execdBaseUrl/v1/isolated/session".toHttpUrl().newBuilder()
                    .addPathSegment(sessionId)
                    .addPathSegment("diff")
            if (!path.isNullOrEmpty()) {
                urlBuilder.addQueryParameter("path", path)
            }
            val httpRequest =
                Request.Builder()
                    .url(urlBuilder.build())
                    .get()
                    .headers(buildExecdHeaders())
                    .header("Accept", "application/gzip")
                    .build()

            val response = diffTransferClient.newCall(httpRequest).execute()
            if (!response.isSuccessful) {
                try {
                    throw response.toSandboxApiException { statusCode, body ->
                        "diff isolated session failed. Status: $statusCode, Body: $body"
                    }
                } catch (e: Exception) {
                    response.close()
                    throw e
                }
            }
            val responseBody =
                response.body ?: run {
                    response.close()
                    throw IllegalStateException("diff isolated session returned null body")
                }
            return ResponseOwnedInputStream(responseBody.byteStream(), response)
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    override fun diff(
        sessionId: String,
        path: String?,
    ): ByteArray {
        openDiffStream(sessionId, path).use { stream ->
            return stream.readBytes()
        }
    }

    override fun commit(
        sessionId: String,
        request: IsolatedCommitRequest,
    ): IsolatedCommitResult {
        require(sessionId.isNotBlank()) { "sessionId cannot be empty" }
        try {
            val url =
                "$execdBaseUrl/v1/isolated/session".toHttpUrl().newBuilder()
                    .addPathSegment(sessionId)
                    .addPathSegment("commit")
                    .build()
            val body =
                IsolatedCommitBody(
                    paths = request.paths,
                    reset_upper_after = request.resetUpperAfter,
                )
            val httpRequest =
                Request.Builder()
                    .url(url)
                    .post(
                        json
                            .encodeToString(IsolatedCommitBody.serializer(), body)
                            .toRequestBody("application/json".toMediaType()),
                    )
                    .headers(buildExecdHeaders())
                    .build()

            jsonHttpClient.newCall(httpRequest).execute().use { response ->
                ensureSuccess(response, "commit isolated session")
                val resp =
                    json.decodeResponseBody(
                        IsolatedCommitWireResponse.serializer(),
                        response.body!!.string(),
                        "commit isolated session",
                    )
                return IsolatedCommitResult(
                    committedPaths = resp.committed_paths,
                    filesWritten = resp.files_written,
                    entriesDeleted = resp.entries_deleted,
                    upperReset = resp.upper_reset,
                )
            }
        } catch (e: Exception) {
            throw e.toSandboxException()
        }
    }

    private fun ensureSuccess(
        response: Response,
        operation: String,
    ) {
        if (response.isSuccessful) return
        throw response.toSandboxApiException { statusCode, body ->
            "$operation failed. Status: $statusCode, Body: $body"
        }
    }

    // Delegates to the shared helpers so all execd consumers parse SSE lines
    // and infer exit codes identically.
    private fun decodeEventLine(line: String): EventNode? =
        ExecdEventSupport.decodeEventLine(line) { failingLine, error ->
            logger.error("Failed to parse SSE line: {}", failingLine, error)
        }

    private fun inferExitCode(execution: Execution): Int? = ExecdEventSupport.inferForegroundExitCode(execution)

    private fun parseDateTime(value: String): OffsetDateTime? {
        return try {
            OffsetDateTime.parse(value, DateTimeFormatter.ISO_OFFSET_DATE_TIME)
        } catch (_: Exception) {
            null
        }
    }
}
