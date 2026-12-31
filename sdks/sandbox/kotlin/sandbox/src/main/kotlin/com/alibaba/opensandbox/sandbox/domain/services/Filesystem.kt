/*
 * Copyright 2025 The OpenSandbox Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package com.alibaba.opensandbox.sandbox.domain.services

import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxError
import com.alibaba.opensandbox.sandbox.domain.exceptions.SandboxException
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
import java.io.InputStream
import java.util.Collections

/**
 * Filesystem operations for sandbox environments.
 *
 * This service provides comprehensive file system management capabilities
 * within sandbox environments, including file operations, directory management,
 * and metadata handling with proper security controls.
 */
interface Filesystem {
    /**
     * Reads the content of a file as a string with specified encoding.
     *
     * @param path The absolute or relative path to the file to read
     * @param encoding Character encoding for the file content (default: UTF-8)
     * @param range HTTP byte range to read (e.g., "bytes=0-1023"). Mutually exclusive with offset/limit.
     * @param offset Starting line number (1-based) for line-based reading. Mutually exclusive with range.
     * @param limit Number of lines to return for line-based reading. Mutually exclusive with range.
     * @return The file content as a string
     * @throws SandboxException if the operation fails
     */
    fun readFile(
        path: String,
        encoding: String = "UTF-8",
        range: String? = null,
        offset: Int? = null,
        limit: Int? = null,
    ): String

    /**
     * Backward-compatible overload for Java callers using positional args.
     */
    fun readFile(
        path: String,
        encoding: String,
        range: String?,
    ): String {
        return readFile(path, encoding, range, null, null)
    }

    /**
     * Convenience overload for reading a file as a string using UTF-8.
     *
     * Equivalent to: `readFile(path, "UTF-8", null)`
     *
     * @param path The absolute or relative path to the file to read
     * @return The file content as a UTF-8 string
     */
    fun readFile(path: String): String {
        return readFile(path, "UTF-8", null)
    }

    /**
     * Reads the content of a file as a byte array.
     *
     * @param path The absolute or relative path to the file to read
     * @param range HTTP byte range to read (e.g., "bytes=0-1023"). Mutually exclusive with offset/limit.
     * @param offset Starting line number (1-based) for line-based reading. Mutually exclusive with range.
     * @param limit Number of lines to return for line-based reading. Mutually exclusive with range.
     * @return The file content as a byte array
     * @throws SandboxException if the operation fails
     */
    fun readByteArray(
        path: String,
        range: String? = null,
        offset: Int? = null,
        limit: Int? = null,
    ): ByteArray

    /**
     * Backward-compatible overload for Java callers using positional args.
     */
    fun readByteArray(
        path: String,
        range: String?,
    ): ByteArray {
        return readByteArray(path, range, null, null)
    }

    /**
     * Convenience overload for reading a file as a byte array.
     *
     * Equivalent to: `readByteArray(path, null)`
     *
     * @param path The absolute or relative path to the file to read
     * @return The full file content as a byte array
     */
    fun readByteArray(path: String): ByteArray {
        return readByteArray(path, null)
    }

    /**
     * Reads a file as a byte array together with HTTP response metadata.
     */
    fun readByteArrayDetailed(
        path: String,
        range: String? = null,
        offset: Int? = null,
        limit: Int? = null,
    ): ReadBytesResponse<ByteArray> {
        throw UnsupportedOperationException("The filesystem adapter does not support download metadata")
    }

    /**
     * Opens a file for reading as an InputStream.
     *
     * @param path The absolute or relative path to the file to read
     * @param range HTTP byte range to read (e.g., "bytes=0-1023"). Mutually exclusive with offset/limit.
     * @param offset Starting line number (1-based) for line-based reading. Mutually exclusive with range.
     * @param limit Number of lines to return for line-based reading. Mutually exclusive with range.
     * @return An InputStream for reading the file content
     * @throws SandboxException if the operation fails
     */
    fun readStream(
        path: String,
        range: String? = null,
        offset: Int? = null,
        limit: Int? = null,
    ): InputStream

    /**
     * Backward-compatible overload for Java callers using positional args.
     */
    fun readStream(
        path: String,
        range: String?,
    ): InputStream {
        return readStream(path, range, null, null)
    }

    /**
     * Convenience overload for opening a file stream.
     *
     * Equivalent to: `readStream(path, null)`
     *
     * @param path The absolute or relative path to the file to read
     * @return An InputStream for reading the file content
     */
    fun readStream(path: String): InputStream {
        return readStream(path, null)
    }

    /**
     * Opens a file stream together with HTTP response metadata.
     */
    fun readStreamDetailed(
        path: String,
        range: String? = null,
        offset: Int? = null,
        limit: Int? = null,
    ): ReadBytesResponse<InputStream> {
        throw UnsupportedOperationException("The filesystem adapter does not support download metadata")
    }

    /**
     * Writes content to files based on the provided write entries.
     *
     * @param entries List of WriteEntry objects specifying files to write and their content
     * @throws SandboxException if the operation fails
     */
    fun write(entries: List<WriteEntry>)

    /**
     * Writes a single file based on the provided [WriteEntry].
     */
    fun writeFile(entry: WriteEntry) {
        write(Collections.singletonList(entry))
    }

    /**
     * Convenience overload for writing a single text file with custom options.
     */
    fun writeFile(
        path: String,
        data: Any,
    ) {
        writeFile(
            WriteEntry
                .builder()
                .path(path)
                .data(data)
                .build(),
        )
    }

    /**
     * Creates directories based on the provided entries.
     *
     * @param entries List of WriteEntry objects specifying directories to create
     * @throws SandboxException if the operation fails
     */
    fun createDirectories(entries: List<WriteEntry>)

    /**
     * Deletes the specified files.
     *
     * @param paths List of file paths to delete
     * @throws SandboxException if the operation fails
     */
    fun deleteFiles(paths: List<String>)

    /**
     * Deletes the specified directories.
     *
     * @param paths List of directory paths to delete
     * @throws SandboxException if the operation fails
     */
    fun deleteDirectories(paths: List<String>)

    /**
     * Lists directory contents with optional depth control.
     *
     * @param path Directory path to list
     * @param depth Optional maximum child depth to include. `null` lets the
     *   server apply its default (currently 1 — immediate children only).
     *   `0` returns an empty list. Larger values include descendants up to
     *   that many levels below `path`.
     * @return List of EntryInfo objects containing metadata for directory entries
     * @throws SandboxException if the operation fails
     */
    fun listDirectory(
        path: String,
        depth: Int?,
    ): List<EntryInfo>

    /**
     * Java-friendly overload of [listDirectory] that uses the server-side
     * default depth (currently 1). Equivalent to `listDirectory(path, null)`.
     */
    fun listDirectory(path: String): List<EntryInfo> = listDirectory(path, null)

    /**
     * Moves files from source to destination paths.
     *
     * @param entries List of MoveEntry objects specifying source and destination paths
     * @throws SandboxException if the operation fails
     */
    fun moveFiles(entries: List<MoveEntry>)

    /**
     * Sets file system permissions for the specified entries.
     *
     * @param entries List of SetPermissionEntry objects specifying files and their new permissions
     * @throws SandboxException if the operation fails
     */
    fun setPermissions(entries: List<SetPermissionEntry>)

    /**
     * Replaces content in files based on search and replace patterns.
     *
     * @param entries List of ContentReplaceEntry objects specifying replacement operations
     * @throws SandboxException if the operation fails
     */
    fun replaceContents(entries: List<ContentReplaceEntry>)

    /**
     * Replaces content in files and returns per-file replacement counts.
     *
     * @param entries List of ContentReplaceEntry objects specifying replacement operations
     * @return List of ContentReplaceResult with replacement counts per file
     * @throws SandboxException if the operation fails
     */
    fun replaceContentsDetailed(entries: List<ContentReplaceEntry>): List<ContentReplaceResult>

    /**
     * Searches for files and directories based on the specified criteria.
     *
     * @param entry SearchEntry object containing search parameters and criteria
     * @return List of EntryInfo objects containing metadata for matching files/directories
     * @throws SandboxException if the operation fails
     */
    fun search(entry: SearchEntry): List<EntryInfo>

    /**
     * Retrieves file information for the specified paths.
     *
     * @param paths List of file/directory paths to get information for
     * @return Map where keys are file paths and values are EntryInfo objects containing file metadata
     * @throws SandboxException if the operation fails
     */
    fun readFileInfo(paths: List<String>): Map<String, EntryInfo>

    /**
     * Watches a directory for changes.
     *
     * Returns once the watch is live. [handler] then receives every event, starting
     * with `init`, on a background thread, one at a time. The watch ends when the
     * directory itself is removed or moved away, when execd sends an `error` event,
     * when the stream breaks, when [handler] throws, or on [FilesystemWatch.close].
     * It is never resumed, because events in the gap would be lost unseen: after it
     * ends, rescan and watch again.
     *
     * @param path Directory to watch
     * @param options Whether to watch subdirectories and which changes to deliver
     * @param handler Receives each event
     * @return A handle to wait for the end of the watch or to stop it
     * @throws SandboxException if the watch cannot be started
     * @throws UnsupportedOperationException if this filesystem cannot watch, as in isolated sessions
     */
    fun watch(
        path: String,
        options: WatchOptions,
        handler: OutputHandler<FilesystemEvent>,
    ): FilesystemWatch {
        throw UnsupportedOperationException("The filesystem adapter does not support watching")
    }

    /**
     * Watches [path] without its subdirectories, delivering every kind of change.
     *
     * Equivalent to: `watch(path, WatchOptions.builder().build(), handler)`
     */
    fun watch(
        path: String,
        handler: OutputHandler<FilesystemEvent>,
    ): FilesystemWatch {
        return watch(path, WatchOptions.builder().build(), handler)
    }
}

/** A running filesystem watch, returned by [Filesystem.watch]. */
interface FilesystemWatch : AutoCloseable {
    /**
     * Blocks until the watch ends.
     *
     * Returns normally when the watched directory was removed or moved away, or after
     * [close]. Otherwise throws a [SandboxException] with
     * [SandboxError.FILESYSTEM_WATCH_FAILED] when execd ended the watch with an
     * `error` event, or [SandboxError.FILESYSTEM_WATCH_INTERRUPTED] when the stream
     * ended for any other reason. An exception thrown by the handler is rethrown as is,
     * also after [close].
     *
     * @throws InterruptedException if the waiting thread is interrupted; the watch keeps running
     */
    @Throws(InterruptedException::class)
    fun await()

    /**
     * Stops the watch. The handler may still be running, or about to be called with the
     * event it was handed, when this returns; no later event is delivered.
     */
    override fun close()
}

/** Filesystem capability for requests scoped to an explicit Linux identity. */
interface IdentityFilesystem : Filesystem {
    companion object {
        const val MAX_IDENTITY_ID: Long = 4294967294L
    }

    /**
     * Returns an independent filesystem client bound to explicit Linux credentials.
     * Implementations must validate both IDs before issuing requests and must never
     * fall back to the default identity when an identity operation is unsupported.
     *
     * @param uid User ID in 0..[MAX_IDENTITY_ID], inclusive
     * @param gid Group ID in 0..[MAX_IDENTITY_ID], inclusive
     * @throws IllegalArgumentException if either ID is outside the valid range
     */
    fun withIdentity(
        uid: Long,
        gid: Long,
    ): Filesystem
}
