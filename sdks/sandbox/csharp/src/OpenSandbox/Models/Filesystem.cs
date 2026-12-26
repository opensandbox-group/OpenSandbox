// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

using System.Text.Json.Serialization;

namespace OpenSandbox.Models;

/// <summary>
/// Parsed Content-Range response header.
/// </summary>
public sealed record ByteRange(long Start, long End, long Total, string Raw);

/// <summary>
/// Downloaded body and its HTTP response metadata.
/// </summary>
public sealed record ReadBytesResponse<T>(
    T Body,
    int StatusCode,
    string? ContentType,
    string? ContentDisposition,
    long ContentLength,
    long TotalSize,
    ByteRange? ContentRange)
{
    /// <summary>
    /// Gets whether the server returned 206 Partial Content.
    /// </summary>
    public bool IsPartial => StatusCode == 206;
}

/// <summary>
/// A single-use download body that can be disposed without consuming it.
/// </summary>
public interface IAsyncReadBytesStream : IAsyncEnumerable<byte[]>, IAsyncDisposable
{
}

/// <summary>
/// Information about a file in the sandbox.
/// </summary>
public class SandboxFileInfo
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    [JsonPropertyName("path")]
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the entry type.
    /// </summary>
    [JsonPropertyName("type")]
    public string? Type { get; set; }

    /// <summary>
    /// Gets or sets the file size in bytes.
    /// </summary>
    [JsonPropertyName("size")]
    public long? Size { get; set; }

    /// <summary>
    /// Gets or sets the last modification time.
    /// </summary>
    [JsonPropertyName("modified_at")]
    public DateTime? ModifiedAt { get; set; }

    /// <summary>
    /// Gets or sets the creation time.
    /// </summary>
    [JsonPropertyName("created_at")]
    public DateTime? CreatedAt { get; set; }

    /// <summary>
    /// Gets or sets the file mode (permissions).
    /// </summary>
    [JsonPropertyName("mode")]
    public int? Mode { get; set; }

    /// <summary>
    /// Gets or sets the file owner.
    /// </summary>
    [JsonPropertyName("owner")]
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the file group.
    /// </summary>
    [JsonPropertyName("group")]
    public string? Group { get; set; }
}

/// <summary>
/// File permission settings.
/// </summary>
public class Permission
{
    /// <summary>
    /// Gets or sets the file mode (permissions).
    /// </summary>
    [JsonPropertyName("mode")]
    public int Mode { get; set; }

    /// <summary>
    /// Gets or sets the file owner.
    /// </summary>
    [JsonPropertyName("owner")]
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the file group.
    /// </summary>
    [JsonPropertyName("group")]
    public string? Group { get; set; }
}

/// <summary>
/// File metadata for upload operations.
/// </summary>
public class FileMetadata
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    [JsonPropertyName("path")]
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the file mode (permissions).
    /// </summary>
    [JsonPropertyName("mode")]
    public int? Mode { get; set; }

    /// <summary>
    /// Gets or sets the file owner.
    /// </summary>
    [JsonPropertyName("owner")]
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the file group.
    /// </summary>
    [JsonPropertyName("group")]
    public string? Group { get; set; }
}

/// <summary>
/// Entry for writing a file.
/// </summary>
public class WriteEntry
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the file data.
    /// Supports: string, byte[], Stream.
    /// </summary>
    public object? Data { get; set; }

    /// <summary>
    /// Gets or sets the file mode (permissions).
    /// </summary>
    public int? Mode { get; set; }

    /// <summary>
    /// Gets or sets the file owner.
    /// </summary>
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the file group.
    /// </summary>
    public string? Group { get; set; }
}

/// <summary>
/// Entry for creating a directory.
/// </summary>
public class CreateDirectoryEntry
{
    /// <summary>
    /// Gets or sets the directory path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the directory mode (permissions).
    /// </summary>
    public int? Mode { get; set; }

    /// <summary>
    /// Gets or sets the directory owner.
    /// </summary>
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the directory group.
    /// </summary>
    public string? Group { get; set; }
}

/// <summary>
/// Entry for searching files.
/// </summary>
public class SearchEntry
{
    /// <summary>
    /// Gets or sets the search path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the search pattern (e.g., "*.txt").
    /// </summary>
    public string? Pattern { get; set; }
}

/// <summary>
/// Entry for moving/renaming a file.
/// </summary>
public class MoveEntry
{
    /// <summary>
    /// Gets or sets the source path.
    /// </summary>
    public required string Src { get; set; }

    /// <summary>
    /// Gets or sets the destination path.
    /// </summary>
    public required string Dest { get; set; }
}

/// <summary>
/// Entry for replacing content in a file.
/// </summary>
public class ContentReplaceEntry
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the old content to replace.
    /// </summary>
    public required string OldContent { get; set; }

    /// <summary>
    /// Gets or sets the new content.
    /// </summary>
    public required string NewContent { get; set; }
}

/// <summary>
/// Entry for setting file permissions.
/// </summary>
public class SetPermissionEntry
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the file mode (permissions).
    /// </summary>
    public required int Mode { get; set; }

    /// <summary>
    /// Gets or sets the file owner.
    /// </summary>
    public string? Owner { get; set; }

    /// <summary>
    /// Gets or sets the file group.
    /// </summary>
    public string? Group { get; set; }
}

/// <summary>
/// Options for reading a file as text.
/// </summary>
public class ReadFileOptions
{
    /// <summary>
    /// Gets or sets the text encoding (default: utf-8).
    /// </summary>
    public string? Encoding { get; set; }

    /// <summary>
    /// Gets or sets the byte range to read (e.g., "bytes=0-1023").
    /// Mutually exclusive with Offset/Limit.
    /// </summary>
    public string? Range { get; set; }

    /// <summary>
    /// Gets or sets the starting line number (1-based) for line-based reading.
    /// Mutually exclusive with Range.
    /// </summary>
    public int? Offset { get; set; }

    /// <summary>
    /// Gets or sets the number of lines to return for line-based reading.
    /// Mutually exclusive with Range.
    /// </summary>
    public int? Limit { get; set; }
}

/// <summary>
/// Options for reading a file as bytes.
/// </summary>
public class ReadBytesOptions
{
    /// <summary>
    /// Gets or sets the byte range to read (e.g., "bytes=0-1023").
    /// Mutually exclusive with Offset/Limit.
    /// </summary>
    public string? Range { get; set; }

    /// <summary>
    /// Gets or sets the starting line number (1-based) for line-based reading.
    /// Mutually exclusive with Range.
    /// </summary>
    public int? Offset { get; set; }

    /// <summary>
    /// Gets or sets the number of lines to return for line-based reading.
    /// Mutually exclusive with Range.
    /// </summary>
    public int? Limit { get; set; }

    /// <summary>
    /// Gets or sets a value indicating whether the path is treated exactly as
    /// written, skipping "$VAR"/"${VAR}" and "~" expansion.
    /// </summary>
    public bool? Literal { get; set; }
}

/// <summary>
/// Options for querying file information.
/// </summary>
public class GetFileInfoOptions
{
    /// <summary>
    /// Gets or sets a value indicating whether each path is treated exactly as
    /// written, skipping "$VAR"/"${VAR}" and "~" expansion.
    /// </summary>
    public bool? Literal { get; set; }

    /// <summary>
    /// Gets or sets a value indicating whether symlinks resolve to their
    /// targets the same way downloads open them: the target's metadata is
    /// reported and a dangling link reports as missing.
    /// </summary>
    public bool? Follow { get; set; }
}

/// <summary>
/// API request model for renaming files.
/// </summary>
public class RenameFileItem
{
    /// <summary>
    /// Gets or sets the source path.
    /// </summary>
    [JsonPropertyName("src")]
    public required string Src { get; set; }

    /// <summary>
    /// Gets or sets the destination path.
    /// </summary>
    [JsonPropertyName("dest")]
    public required string Dest { get; set; }
}

/// <summary>
/// API request model for replacing file content.
/// </summary>
public class ReplaceFileContentItem
{
    /// <summary>
    /// Gets or sets the old content to replace.
    /// </summary>
    [JsonPropertyName("old")]
    public required string Old { get; set; }

    /// <summary>
    /// Gets or sets the new content.
    /// </summary>
    [JsonPropertyName("new")]
    public required string New { get; set; }
}

/// <summary>
/// Result of a content replacement operation on a single file.
/// </summary>
public class ContentReplaceResult
{
    /// <summary>
    /// Gets or sets the file path.
    /// </summary>
    public required string Path { get; set; }

    /// <summary>
    /// Gets or sets the number of occurrences replaced. 0 means old content was not found.
    /// </summary>
    public int ReplacedCount { get; set; }
}

/// <summary>
/// API response model for replace file content result.
/// </summary>
public class ReplaceFileContentResult
{
    /// <summary>
    /// Gets or sets the number of occurrences replaced.
    /// </summary>
    [JsonPropertyName("replacedCount")]
    public int ReplacedCount { get; set; }
}

/// <summary>
/// One event of a filesystem watch.
/// </summary>
public class FilesystemEvent
{
    /// <summary>
    /// Gets or sets the event type. See <see cref="FilesystemEventTypes"/>; newer
    /// servers may send other types, which callers should ignore.
    /// </summary>
    [JsonPropertyName("type")]
    public required string Type { get; set; }

    /// <summary>
    /// Gets or sets the entry that changed, or the watched directory on <c>init</c>.
    /// </summary>
    [JsonPropertyName("path")]
    public string? Path { get; set; }

    /// <summary>
    /// Gets or sets the destination of a <c>rename</c> within the watched tree.
    /// It is null for a move out of the tree; a move into it is a <c>create</c>.
    /// </summary>
    [JsonPropertyName("new_path")]
    public string? NewPath { get; set; }

    /// <summary>
    /// Gets or sets whether the entry is a directory, on change events.
    /// </summary>
    [JsonPropertyName("is_dir")]
    public bool IsDir { get; set; }

    /// <summary>
    /// Gets or sets whether subdirectories are watched, on <c>init</c>.
    /// </summary>
    [JsonPropertyName("recursive")]
    public bool Recursive { get; set; }

    /// <summary>
    /// Gets or sets why the stream ended, on <c>error</c>.
    /// </summary>
    [JsonPropertyName("error")]
    public string? Error { get; set; }

    /// <summary>
    /// Gets or sets when execd read the event, in Unix milliseconds.
    /// </summary>
    [JsonPropertyName("timestamp")]
    public long Timestamp { get; set; }
}

/// <summary>
/// Known filesystem watch event types.
/// </summary>
public static class FilesystemEventTypes
{
    /// <summary>The first event: the watch is live.</summary>
    public const string Init = "init";

    /// <summary>An entry was created, or moved into the watched tree.</summary>
    public const string Create = "create";

    /// <summary>A file was written.</summary>
    public const string Write = "write";

    /// <summary>An entry was removed.</summary>
    public const string Remove = "remove";

    /// <summary>An entry was moved within the watched tree, or out of it.</summary>
    public const string Rename = "rename";

    /// <summary>The metadata of an entry changed.</summary>
    public const string Chmod = "chmod";

    /// <summary>Events were lost; rescan what you care about.</summary>
    public const string Overflow = "overflow";

    /// <summary>execd ended the watch; <see cref="FilesystemEvent.Error"/> says why.</summary>
    public const string Error = "error";
}

/// <summary>
/// A kind of change a filesystem watch can be limited to.
/// </summary>
public enum FilesystemChangeType
{
    /// <summary>See <see cref="FilesystemEventTypes.Create"/>.</summary>
    Create,

    /// <summary>See <see cref="FilesystemEventTypes.Write"/>.</summary>
    Write,

    /// <summary>See <see cref="FilesystemEventTypes.Remove"/>.</summary>
    Remove,

    /// <summary>See <see cref="FilesystemEventTypes.Rename"/>.</summary>
    Rename,

    /// <summary>See <see cref="FilesystemEventTypes.Chmod"/>.</summary>
    Chmod
}

/// <summary>
/// Options for a filesystem watch.
/// </summary>
public class WatchOptions
{
    /// <summary>
    /// Gets or sets whether to also watch subdirectories, including ones created later.
    /// </summary>
    public bool Recursive { get; set; }

    /// <summary>
    /// Gets or sets the kinds of change to deliver; null or empty means all.
    /// <c>init</c>, <c>overflow</c>, <c>error</c> and the event that ends the
    /// stream are always delivered.
    /// </summary>
    public IReadOnlyCollection<FilesystemChangeType>? Events { get; set; }
}
