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

package com.alibaba.opensandbox.sandbox.domain.models.execd.filesystem

import java.time.OffsetDateTime

/** Parsed Content-Range response header. */
data class ByteRange(
    val start: Long,
    val end: Long,
    val total: Long,
    val raw: String,
)

/** Downloaded body and its HTTP response metadata. */
data class ReadBytesResponse<T>(
    val body: T,
    val statusCode: Int,
    val contentType: String?,
    val contentDisposition: String?,
    val contentLength: Long,
    val totalSize: Long,
    val contentRange: ByteRange?,
) {
    /** Whether the server returned 206 Partial Content. */
    val isPartial: Boolean
        get() = statusCode == 206
}

/**
 * Metadata information for a file or directory entry.
 *
 * Contains complete filesystem metadata including path, permissions, ownership,
 * size, and timestamp information for files and directories in the sandbox.
 *
 * @property path Absolute path of the file or directory
 * @property mode Unix file mode/permissions as integer (e.g., 644 for rw-r--r--)
 * @property owner Owner name or decimal UID string if unmapped on ordinary Unix routes
 * @property group Group name or decimal GID string if unmapped on ordinary Unix routes
 * @property size Size of the file in bytes (0 for directories)
 * @property modifiedAt Timestamp when the entry was last modified
 * @property createdAt Timestamp when the entry was created
 */
class EntryInfo(
    val path: String,
    val mode: Int,
    val owner: String,
    val group: String,
    val size: Long,
    val modifiedAt: OffsetDateTime,
    val createdAt: OffsetDateTime,
    val type: String? = null,
)

/**
 * Request to write content to a file.
 *
 * Creates or overwrites a file with the specified content, permissions, and ownership.
 * Supports both text and binary data through flexible data parameter.
 * Isolated-session writes use session ownership.
 *
 * @property path Destination file path where content will be written
 * @property data Content to write - can be String or ByteArray
 * @property mode Unix file permissions as octal digits in a decimal integer,
 *   for example 644 or 755 (default: 755). An explicitly set mode is applied
 *   after the write; when omitted, upload metadata leaves the field out so a
 *   new file uses 0666 masked by umask and an existing file keeps its mode.
 * @property owner Owner name or decimal UID string on ordinary Unix routes (null to omit)
 * @property group Group name or decimal GID string on ordinary Unix routes (null to omit)
 * @property encoding Character encoding for String data (default: UTF-8)
 */
class WriteEntry private constructor(
    val path: String,
    val data: Any?,
    val mode: Int,
    internal val modeExplicit: Boolean,
    val owner: String?,
    val group: String?,
    val encoding: String,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var path: String? = null
        private var data: Any? = null
        private var mode: Int = 755
        private var modeExplicit: Boolean = false
        private var owner: String? = null
        private var group: String? = null
        private var encoding: String = "UTF-8"

        fun path(path: String): Builder {
            require(path.isNotBlank()) { "Path cannot be blank" }
            this.path = path
            return this
        }

        fun data(data: Any): Builder {
            this.data = data
            return this
        }

        fun mode(mode: Int): Builder {
            require(mode >= 0) { "Mode must be non-negative" }
            this.mode = mode
            this.modeExplicit = true
            return this
        }

        fun owner(owner: String?): Builder {
            this.owner = owner
            return this
        }

        fun group(group: String?): Builder {
            this.group = group
            return this
        }

        fun encoding(encoding: String): Builder {
            require(encoding.isNotBlank()) { "Encoding cannot be blank" }
            this.encoding = encoding
            return this
        }

        fun build(): WriteEntry {
            return WriteEntry(
                path = path ?: throw IllegalArgumentException("Path must be specified"),
                data = data,
                mode = mode,
                modeExplicit = modeExplicit,
                owner = owner,
                group = group,
                encoding = encoding,
            )
        }
    }
}

/**
 * Request to move/rename a file or directory.
 *
 * Moves a file or directory from one location to another within the sandbox filesystem.
 * Can be used for both renaming (same directory) and moving (different directory).
 *
 * @property src Source path of the file or directory to move
 * @property dest Destination path where the file or directory should be moved
 */
class MoveEntry private constructor(
    val src: String,
    val dest: String,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var src: String? = null
        private var dest: String? = null

        fun src(src: String): Builder {
            require(src.isNotBlank()) { "Source path cannot be blank" }
            this.src = src
            return this
        }

        fun dest(dest: String): Builder {
            require(dest.isNotBlank()) { "Destination path cannot be blank" }
            this.dest = dest
            return this
        }

        fun build(): MoveEntry {
            val srcValue = src ?: throw IllegalArgumentException("Source path must be specified")
            val destValue = dest ?: throw IllegalArgumentException("Destination path must be specified")
            return MoveEntry(
                src = srcValue,
                dest = destValue,
            )
        }
    }
}

/**
 * Request to set permissions/ownership of a file or directory.
 *
 * Updates the permissions and/or ownership of an existing file or directory
 * without modifying its content. Only specified properties will be changed.
 * Isolated-session permission updates ignore ownership fields.
 *
 * @property path Target path of the file or directory to modify
 * @property owner Owner name or decimal UID string on ordinary Unix routes (null to keep current owner)
 * @property group Group name or decimal GID string on ordinary Unix routes (null to keep current group)
 * @property mode New Unix file permissions as integer (default: 755)
 */
class SetPermissionEntry private constructor(
    val path: String,
    val owner: String?,
    val group: String?,
    val mode: Int,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var path: String? = null
        private var owner: String? = null
        private var group: String? = null
        private var mode: Int = 755

        fun path(path: String): Builder {
            require(path.isNotBlank()) { "Path cannot be blank" }
            this.path = path
            return this
        }

        fun owner(owner: String?): Builder {
            this.owner = owner
            return this
        }

        fun group(group: String?): Builder {
            this.group = group
            return this
        }

        fun mode(mode: Int): Builder {
            require(mode >= 0) { "Mode must be non-negative" }
            this.mode = mode
            return this
        }

        fun build(): SetPermissionEntry {
            val pathValue = path ?: throw IllegalArgumentException("Path must be specified")
            return SetPermissionEntry(
                path = pathValue,
                owner = owner,
                group = group,
                mode = mode,
            )
        }
    }
}

/**
 * Request to replace content within a file.
 *
 * Performs string replacement within a file by finding exact matches of the old content
 * and replacing them with new content. Only affects string matches, preserving the rest.
 *
 * @property path Target file path containing content to replace
 * @property oldContent Exact string content to find and replace
 * @property newContent Replacement string content to substitute
 */
class ContentReplaceEntry private constructor(
    val path: String,
    val oldContent: String,
    val newContent: String,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var path: String? = null
        private var oldContent: String? = null
        private var newContent: String? = null

        fun path(path: String): Builder {
            require(path.isNotBlank()) { "Path cannot be blank" }
            this.path = path
            return this
        }

        fun oldContent(oldContent: String): Builder {
            this.oldContent = oldContent
            return this
        }

        fun newContent(newContent: String): Builder {
            this.newContent = newContent
            return this
        }

        fun build(): ContentReplaceEntry {
            val pathValue = path ?: throw IllegalArgumentException("Path must be specified")
            val oldContentValue = oldContent ?: throw IllegalArgumentException("Old content must be specified")
            val newContentValue = newContent ?: throw IllegalArgumentException("New content must be specified")
            return ContentReplaceEntry(
                path = pathValue,
                oldContent = oldContentValue,
                newContent = newContentValue,
            )
        }
    }
}

/**
 * Result of a content replacement operation on a single file.
 *
 * @property path File path where replacement was performed
 * @property replacedCount Number of occurrences replaced. 0 means old content was not found.
 */
data class ContentReplaceResult(
    val path: String,
    val replacedCount: Int,
)

/**
 * Request to search for files matching a pattern.
 *
 * Searches the filesystem starting from the specified path to find files
 * that match the given pattern. Used for file discovery and filtering.
 *
 * @property path Starting directory path for the search
 * @property pattern Search pattern (supports glob patterns like *.kt, *.txt)
 */
class SearchEntry private constructor(
    val path: String,
    val pattern: String,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var path: String? = null
        private var pattern: String? = null

        fun path(path: String): Builder {
            require(path.isNotBlank()) { "Path cannot be blank" }
            this.path = path
            return this
        }

        fun pattern(pattern: String): Builder {
            require(pattern.isNotBlank()) { "Pattern cannot be blank" }
            this.pattern = pattern
            return this
        }

        fun build(): SearchEntry {
            val pathValue = path ?: throw IllegalArgumentException("Path must be specified")
            val patternValue = pattern ?: throw IllegalArgumentException("Pattern must be specified")
            return SearchEntry(
                path = pathValue,
                pattern = patternValue,
            )
        }
    }
}

/**
 * One event of a filesystem watch.
 *
 * @property type `init`, `create`, `write`, `remove`, `rename`, `chmod`, `overflow` or
 *   `error`. Newer servers may send other types, which callers should ignore.
 *   `overflow` means events were lost: rescan what you care about.
 * @property path The entry that changed, or the watched directory on `init`
 * @property newPath Destination of a `rename` within the watched tree; null for a
 *   move out of it. A move into the tree is reported as `create`.
 * @property isDir Whether the entry is a directory, on change events
 * @property recursive Whether subdirectories are watched, on `init`
 * @property error Why the stream ended, on `error`
 * @property timestamp When execd read the event, in Unix milliseconds
 */
data class FilesystemEvent(
    val type: String,
    val path: String? = null,
    val newPath: String? = null,
    val isDir: Boolean = false,
    val recursive: Boolean = false,
    val error: String? = null,
    val timestamp: Long,
)

/** A kind of change a filesystem watch can be limited to. */
enum class FilesystemChangeType(val value: String) {
    CREATE("create"),
    WRITE("write"),
    REMOVE("remove"),
    RENAME("rename"),
    CHMOD("chmod"),
}

/**
 * Options for a filesystem watch.
 *
 * @property recursive Also watch subdirectories, including ones created later
 * @property events Kinds of change to deliver; empty means all. `init`, `overflow`,
 *   `error` and the event that ends the stream are always delivered.
 */
class WatchOptions private constructor(
    val recursive: Boolean,
    val events: Set<FilesystemChangeType>,
) {
    companion object {
        @JvmStatic
        fun builder(): Builder = Builder()
    }

    class Builder {
        private var recursive = false
        private var events: Set<FilesystemChangeType> = emptySet()

        fun recursive(recursive: Boolean): Builder {
            this.recursive = recursive
            return this
        }

        fun events(vararg events: FilesystemChangeType): Builder {
            this.events = events.toSet()
            return this
        }

        fun build(): WatchOptions = WatchOptions(recursive = recursive, events = events)
    }
}
