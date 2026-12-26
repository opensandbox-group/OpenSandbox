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
import com.alibaba.opensandbox.sandbox.api.execd.FilesystemApi
import com.alibaba.opensandbox.sandbox.domain.exceptions.InvalidArgumentException
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.OutputHandler
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.ContentReplaceEntry
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.ContentReplaceResult
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.EntryInfo
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.FilesystemEvent
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.MoveEntry
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.ReadBytesResponse
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.SearchEntry
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.SetPermissionEntry
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WatchOptions
import com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem.WriteEntry
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.SandboxEndpoint
import com.alibaba.opensandbox.sandbox.domain.services.Filesystem
import com.alibaba.opensandbox.sandbox.domain.services.FilesystemWatch
import com.alibaba.opensandbox.sandbox.domain.services.IdentityFilesystem
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.FilesystemConverter.toApiPermissionMap
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.FilesystemConverter.toApiRenameFileItems
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.FilesystemConverter.toApiReplaceFileContentMap
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.FilesystemConverter.toEntryInfo
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.FilesystemConverter.toEntryInfoMap
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.isFileNotFound
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxApiException
import com.alibaba.opensandbox.sandbox.infrastructure.adapters.converter.toSandboxException
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.put
import okhttp3.Headers.Companion.toHeaders
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.MultipartBody
import okhttp3.Request
import okhttp3.RequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import okio.BufferedSink
import okio.source
import org.slf4j.LoggerFactory
import java.io.InputStream
import java.nio.charset.Charset
import java.time.OffsetDateTime
import java.time.format.DateTimeFormatter
import java.time.format.DateTimeFormatterBuilder
import java.time.temporal.ChronoField

private val RFC3339_UPLOAD_TIMESTAMP =
    DateTimeFormatterBuilder()
        .append(DateTimeFormatter.ISO_LOCAL_DATE)
        .appendLiteral('T')
        .appendValue(ChronoField.HOUR_OF_DAY, 2)
        .appendLiteral(':')
        .appendValue(ChronoField.MINUTE_OF_HOUR, 2)
        .appendLiteral(':')
        .appendValue(ChronoField.SECOND_OF_MINUTE, 2)
        .optionalStart()
        .appendFraction(ChronoField.NANO_OF_SECOND, 0, 9, true)
        .optionalEnd()
        .appendOffsetId()
        .toFormatter()

/** Formats an upload timestamp with mandatory seconds, as RFC 3339 requires. */
internal fun formatUploadTimestamp(value: OffsetDateTime): String = value.format(RFC3339_UPLOAD_TIMESTAMP)

/**
 * Implementation of [Filesystem] that adapts OpenAPI-generated [FilesystemApi].
 *
 * This adapter provides comprehensive file system management capabilities for sandboxes,
 * handling all file operations through the translation layer with proper error handling
 * and validation.
 */
internal class FilesystemAdapter(
    private val httpClientProvider: HttpClientProvider,
    private val execdEndpoint: SandboxEndpoint,
) : IdentityFilesystem {
    companion object {
        private const val FILESYSTEM_UPLOAD_PATH = "/files/upload"
        private const val FILESYSTEM_DOWNLOAD_PATH = "/files/download"
        private const val FILESYSTEM_WATCH_PATH = "/files/watch"
    }

    private val logger = LoggerFactory.getLogger(FilesystemAdapter::class.java)
    private val execdBaseUrl = httpClientProvider.config.resolveEndpointBaseUrl(execdEndpoint.endpoint)
    private val unscopedEndpoint =
        execdEndpoint.endpoint
            .substringBefore("/v1/filesystem/")
            .trimEnd('/')
            .removeSuffix("/v1/filesystem")
    private val api =
        FilesystemApi(
            execdBaseUrl,
            httpClientProvider.httpClient.newBuilder()
                .addInterceptor { chain ->
                    val requestBuilder = chain.request().newBuilder()
                    execdEndpoint.headers.forEach { (key, value) ->
                        requestBuilder.header(key, value)
                    }
                    chain.proceed(requestBuilder.build())
                }
                .build(),
        )

    override fun withIdentity(
        uid: Long,
        gid: Long,
    ): Filesystem {
        require(uid in 0..IdentityFilesystem.MAX_IDENTITY_ID) {
            "uid must be between 0 and ${IdentityFilesystem.MAX_IDENTITY_ID}"
        }
        require(gid in 0..IdentityFilesystem.MAX_IDENTITY_ID) {
            "gid must be between 0 and ${IdentityFilesystem.MAX_IDENTITY_ID}"
        }
        return FilesystemAdapter(
            httpClientProvider,
            SandboxEndpoint(
                endpoint = unscopedEndpoint.trimEnd('/') + "/v1/filesystem/$uid/$gid",
                headers = execdEndpoint.headers,
                origin = execdEndpoint.origin,
            ),
        )
    }

    override fun readFile(
        path: String,
        encoding: String,
        range: String?,
        offset: Int?,
        limit: Int?,
    ): String {
        try {
            val request = buildDownloadRequest(path, range, offset, limit)
            httpClientProvider.transferClient.newCall(request).execute().use { response ->
                if (!response.isSuccessful) {
                    throw response.toSandboxApiException { statusCode, body ->
                        "Failed to read file. Status code: $statusCode, Body: $body"
                    }
                }

                val charset = getCharsetFromEncoding(encoding)
                return response.body?.source()?.readString(charset) ?: ""
            }
        } catch (e: Exception) {
            logReadFailure("Failed to read file with encoding $encoding: $path", e)
            throw e.toSandboxException()
        }
    }

    override fun readByteArray(
        path: String,
        range: String?,
        offset: Int?,
        limit: Int?,
    ): ByteArray = readByteArrayDetailed(path, range, offset, limit).body

    override fun readByteArrayDetailed(
        path: String,
        range: String?,
        offset: Int?,
        limit: Int?,
    ): ReadBytesResponse<ByteArray> {
        try {
            val request = buildDownloadRequest(path, range, offset, limit)
            httpClientProvider.transferClient.newCall(request).execute().use { response ->
                if (!response.isSuccessful) {
                    throw response.toSandboxApiException { statusCode, body ->
                        "Failed to read file. Status code: $statusCode, Body: $body"
                    }
                }
                val body = response.body?.bytes() ?: ByteArray(0)
                return response.toReadBytesResponse(body, offset != null || limit != null)
            }
        } catch (e: Exception) {
            logReadFailure("Failed to read file as byte array: $path", e)
            throw e.toSandboxException()
        }
    }

    override fun readStream(
        path: String,
        range: String?,
        offset: Int?,
        limit: Int?,
    ): InputStream = readStreamDetailed(path, range, offset, limit).body

    override fun readStreamDetailed(
        path: String,
        range: String?,
        offset: Int?,
        limit: Int?,
    ): ReadBytesResponse<InputStream> {
        try {
            val request = buildDownloadRequest(path, range, offset, limit)
            val response = httpClientProvider.transferClient.newCall(request).execute()

            if (!response.isSuccessful) {
                try {
                    throw response.toSandboxApiException { statusCode, body ->
                        "Failed to read file. Status code: $statusCode, Body: $body"
                    }
                } catch (e: Exception) {
                    response.close()
                    throw e
                }
            }

            val responseBody =
                response.body ?: run {
                    response.close()
                    throw IllegalStateException("Response body is null")
                }
            return response.toReadBytesResponse(responseBody.byteStream(), offset != null || limit != null)
        } catch (e: Exception) {
            logReadFailure("Failed to read file as stream: $path", e)
            throw e.toSandboxException()
        }
    }

    override fun write(entries: List<WriteEntry>) {
        if (entries.isEmpty()) {
            return
        }

        try {
            val builder = MultipartBody.Builder().setType(MultipartBody.FORM)
            entries.forEach { entry ->
                val path = entry.path
                val data = entry.data
                requireNotNull(path) { "File path cannot be null" }
                requireNotNull(data) { "File data cannot be null" }
                val metadataJsonObject =
                    buildJsonObject {
                        put("path", path)
                        put("owner", entry.owner)
                        put("group", entry.group)
                        put("mode", entry.mode)
                        entry.modifiedAt?.let { put("modified_at", formatUploadTimestamp(it)) }
                    }

                val metadataJson = metadataJsonObject.toString()

                builder.addFormDataPart(
                    "metadata",
                    "metadata",
                    metadataJson.toRequestBody("application/json".toMediaType()),
                )

                val fileBody =
                    when (data) {
                        is ByteArray -> data.toRequestBody("application/octet-stream".toMediaType())
                        is String -> {
                            val charset = getCharsetFromEncoding(entry.encoding)
                            data.toRequestBody("text/plain; charset=${charset.name()}".toMediaType())
                        }
                        is InputStream ->
                            object : RequestBody() {
                                override fun contentType() = "application/octet-stream".toMediaTypeOrNull()

                                override fun contentLength() = -1L

                                override fun isOneShot() = true

                                override fun writeTo(sink: BufferedSink) {
                                    data.source().use { source -> sink.writeAll(source) }
                                }
                            }
                        else -> throw IllegalArgumentException("Unsupported file data type: ${data::class.java}")
                    }

                builder.addFormDataPart("file", path, fileBody)
            }

            val request =
                Request.Builder()
                    .url("$execdBaseUrl$FILESYSTEM_UPLOAD_PATH")
                    .headers(execdEndpoint.headers.toHeaders())
                    .post(builder.build())
                    .build()

            httpClientProvider.uploadClient.newCall(request).execute().use { response ->
                if (!response.isSuccessful) {
                    throw response.toSandboxApiException { statusCode, body ->
                        "Failed to write files. Status code: $statusCode, Body: $body"
                    }
                }
            }
        } catch (e: Exception) {
            logger.error("Failed to write {} files", entries.size, e)
            throw e.toSandboxException()
        }
    }

    override fun createDirectories(entries: List<WriteEntry>) {
        return try {
            val permissionMap =
                entries.associate { entry ->
                    entry.path to
                        com.alibaba.opensandbox.sandbox.api.models.execd.Permission(
                            mode = entry.mode,
                            group = entry.group,
                            owner = entry.owner,
                        )
                }
            api.makeDirs(permissionMap)
        } catch (e: Exception) {
            logger.error("Failed to create directories", e)
            throw e.toSandboxException()
        }
    }

    override fun deleteFiles(paths: List<String>) {
        return try {
            api.removeFiles(paths)
        } catch (e: Exception) {
            logger.error("Failed to delete {} files", paths.size, e)
            throw e.toSandboxException()
        }
    }

    override fun deleteDirectories(paths: List<String>) {
        return try {
            api.removeDirs(paths)
        } catch (e: Exception) {
            logger.error("Failed to delete {} directories", paths.size, e)
            throw e.toSandboxException()
        }
    }

    override fun listDirectory(
        path: String,
        depth: Int?,
    ): List<EntryInfo> {
        return try {
            api.listDirectory(path, depth).map { it.toEntryInfo() }
        } catch (e: Exception) {
            logger.error("Failed to list directory {}", path, e)
            throw e.toSandboxException()
        }
    }

    override fun moveFiles(entries: List<MoveEntry>) {
        return try {
            val renameItems = entries.toApiRenameFileItems()
            api.renameFiles(renameItems)
        } catch (e: Exception) {
            logger.error("Failed to move files", e)
            throw e.toSandboxException()
        }
    }

    override fun setPermissions(entries: List<SetPermissionEntry>) {
        return try {
            val permissionMap = entries.toApiPermissionMap()
            api.chmodFiles(permissionMap)
        } catch (e: Exception) {
            logger.error("Failed to set permissions", e)
            throw e.toSandboxException()
        }
    }

    override fun replaceContents(entries: List<ContentReplaceEntry>) {
        try {
            val replaceMap = entries.toApiReplaceFileContentMap()
            try {
                api.replaceContent(replaceMap)
            } catch (_: NullPointerException) {
                // Older execd versions return an empty body for verbose=false,
                // which the generated client cannot deserialize. The replacement
                // itself succeeded if no HTTP error was thrown.
            }
        } catch (e: Exception) {
            logger.error("Failed to replace contents", e)
            throw e.toSandboxException()
        }
    }

    override fun replaceContentsDetailed(entries: List<ContentReplaceEntry>): List<ContentReplaceResult> {
        return try {
            val replaceMap = entries.toApiReplaceFileContentMap()
            val response = api.replaceContent(replaceMap, verbose = true)
            response.map { (path, result) ->
                ContentReplaceResult(
                    path = path,
                    replacedCount = result.replacedCount,
                )
            }
        } catch (e: Exception) {
            logger.error("Failed to replace contents", e)
            throw e.toSandboxException()
        }
    }

    override fun search(entry: SearchEntry): List<EntryInfo> {
        return try {
            val response = api.searchFiles(entry.path, entry.pattern)
            response.map { it -> it.toEntryInfo() }
        } catch (e: Exception) {
            logger.error("Failed to search files", e)
            throw e.toSandboxException()
        }
    }

    override fun readFileInfo(paths: List<String>): Map<String, EntryInfo> {
        return try {
            val response = api.getFilesInfo(paths)
            response.toEntryInfoMap()
        } catch (e: Exception) {
            logger.error("Failed to get file info for {} paths", paths.size, e)
            throw e.toSandboxException()
        }
    }

    override fun watch(
        path: String,
        options: WatchOptions,
        handler: OutputHandler<FilesystemEvent>,
    ): FilesystemWatch {
        return try {
            val urlBuilder =
                "${httpClientProvider.config.protocol}://${execdEndpoint.endpoint}$FILESYSTEM_WATCH_PATH".toHttpUrl()
                    .newBuilder()
                    .addQueryParameter("path", path)
            if (options.recursive) {
                urlBuilder.addQueryParameter("recursive", "true")
            }
            if (options.events.isNotEmpty()) {
                urlBuilder.addQueryParameter("events", options.events.joinToString(",") { it.value })
            }
            val request =
                Request.Builder()
                    .url(urlBuilder.build())
                    .headers(execdEndpoint.headers.toHeaders())
                    .get()
                    .build()
            FilesystemWatchStream(httpClientProvider.sseClient.newCall(request), handler).also { it.start() }
        } catch (e: Exception) {
            logger.error("Failed to watch directory: {}", path, e)
            throw e.toSandboxException()
        }
    }

    /**
     * Logs a failed read operation, distinguishing genuine failures from the expected
     * "file does not exist" case.
     *
     * A missing file is a normal control-flow outcome (e.g. polling for a not-yet-created
     * file), so it is logged at DEBUG level instead of ERROR to avoid flooding callers'
     * error logs and monitoring with stack traces for a non-error condition. The exception
     * is still propagated to the caller unchanged.
     */
    private fun logReadFailure(
        message: String,
        e: Exception,
    ) {
        if (e.isFileNotFound()) {
            logger.debug(message, e)
        } else {
            logger.error(message, e)
        }
    }

    private fun getCharsetFromEncoding(encoding: String): Charset {
        try {
            return charset(encoding)
        } catch (e: IllegalArgumentException) {
            logger.error("Invalid encoding {}", encoding, e)
            throw InvalidArgumentException("Invalid encoding $encoding", e)
        }
    }

    private fun buildDownloadRequest(
        path: String,
        range: String?,
        offset: Int? = null,
        limit: Int? = null,
    ): Request {
        val baseUrlString = "$execdBaseUrl$FILESYSTEM_DOWNLOAD_PATH"
        val urlBuilder =
            baseUrlString.toHttpUrl()
                .newBuilder()
                .addQueryParameter("path", path)

        if (offset != null) {
            urlBuilder.addQueryParameter("offset", offset.toString())
        }
        if (limit != null) {
            urlBuilder.addQueryParameter("limit", limit.toString())
        }

        val requestBuilder =
            Request.Builder()
                .url(urlBuilder.build())
                .headers(execdEndpoint.headers.toHeaders())
                .get()

        if (range != null) {
            requestBuilder.header("Range", range)
        }

        return requestBuilder.build()
    }
}
