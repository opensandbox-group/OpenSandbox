#
# Copyright 2025 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
"""
Filesystem service interface.

Protocol for sandbox filesystem operations.
"""
from collections.abc import AsyncGenerator
from io import IOBase
from typing import Protocol, runtime_checkable

from opensandbox.models.filesystem import (
    AsyncFilesystemWatch,
    AsyncReadBytesStream,
    ContentReplaceEntry,
    ContentReplaceResult,
    DirectoryListEntry,
    EntryInfo,
    MoveEntry,
    ReadBytesResponse,
    SearchEntry,
    SetPermissionEntry,
    WriteEntry,
)


class Filesystem(Protocol):
    """
    Filesystem operations service for sandbox environments.

    This service provides comprehensive file system management capabilities
    within sandbox environments, including file operations, directory management,
    and metadata handling with proper security controls.
    """

    async def read_file(
        self,
        path: str,
        *,
        encoding: str = "utf-8",
        range_header: str | None = None,
        offset: int | None = None,
        limit: int | None = None,
    ) -> str:
        """
        Read the content of a file as a string with specified encoding.

        Args:
            path: The absolute or relative path to the file to read
            encoding: Character encoding for the file content (default: UTF-8)
            range_header: HTTP byte range to read (e.g., "bytes=0-1023").
                Mutually exclusive with offset/limit.
            offset: Starting line number (1-based) for line-based reading.
                Mutually exclusive with range_header.
            limit: Number of lines to return for line-based reading.
                Mutually exclusive with range_header.

        Returns:
            The file content as a string

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def read_bytes(
        self,
        path: str,
        *,
        range_header: str | None = None,
        offset: int | None = None,
        limit: int | None = None,
    ) -> bytes:
        """
        Read the content of a file as bytes.

        Args:
            path: The absolute or relative path to the file to read
            range_header: HTTP byte range to read (e.g., "bytes=0-1023").
                Mutually exclusive with offset/limit.
            offset: Starting line number (1-based) for line-based reading.
                Mutually exclusive with range_header.
            limit: Number of lines to return for line-based reading.
                Mutually exclusive with range_header.

        Returns:
            The file content as bytes

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def read_bytes_stream(
        self,
        path: str,
        *,
        chunk_size: int = 64 * 1024,
        range_header: str | None = None,
        offset: int | None = None,
        limit: int | None = None,
    ) -> AsyncGenerator[bytes, None]:
        """
        Stream file content as bytes chunks; close the started generator on early exit.
        """
        ...

    async def write_files(self, entries: list[WriteEntry]) -> None:
        """
        Write content to files based on the provided write entries.

        Args:
            entries: List of WriteEntry objects specifying files to write and their content

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def write_file(
        self,
        path: str,
        data: str | bytes | IOBase,
        *,
        encoding: str = "utf-8",
        mode: int = ...,
        owner: str | None = None,
        group: str | None = None,
    ) -> None:
        """
        Write content to a single file (convenience method).

        Isolated-session writes use session ownership.

        Args:
            path: Destination file path
            data: Content to write
            encoding: Character encoding
            mode: Octal permission digits, for example 755 for an executable.
                Omit to preserve an existing file's mode or create a new file
                with 0666 masked by the sandbox umask.
            owner: Owner name or decimal UID string on ordinary Unix routes
            group: Group name or decimal GID string on ordinary Unix routes

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def create_directories(self, entries: list[WriteEntry]) -> None:
        """
        Create directories based on the provided entries.

        Args:
            entries: List of WriteEntry objects specifying directories to create

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def delete_files(self, paths: list[str]) -> None:
        """
        Delete the specified files.

        Args:
            paths: List of file paths to delete

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def delete_directories(self, paths: list[str]) -> None:
        """
        Delete the specified directories.

        Args:
            paths: List of directory paths to delete

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def move_files(self, entries: list[MoveEntry]) -> None:
        """
        Move files from source to destination paths.

        Args:
            entries: List of MoveEntry objects specifying source and destination paths

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def set_permissions(self, entries: list[SetPermissionEntry]) -> None:
        """
        Set file system permissions for the specified entries.

        Args:
            entries: List of SetPermissionEntry objects specifying files and their new permissions

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def replace_contents(self, entries: list[ContentReplaceEntry]) -> None:
        """
        Replace content in files based on search and replace patterns.

        Args:
            entries: List of ContentReplaceEntry objects specifying replacement operations

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def replace_contents_detailed(self, entries: list[ContentReplaceEntry]) -> list[ContentReplaceResult]:
        """
        Replace content in files and return per-file replacement counts.

        Args:
            entries: List of ContentReplaceEntry objects specifying replacement operations

        Returns:
            List of ContentReplaceResult with replacement counts per file

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def search(self, entry: SearchEntry) -> list[EntryInfo]:
        """
        Search for files and directories based on the specified criteria.

        Args:
            entry: SearchEntry object containing search parameters and criteria

        Returns:
            List of EntryInfo objects containing metadata for matching files/directories

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def list_directory(self, entry: DirectoryListEntry) -> list[EntryInfo]:
        """
        List directory contents with optional depth control.

        Args:
            entry: DirectoryListEntry object containing path and optional depth

        Returns:
            List of EntryInfo objects containing metadata for directory entries

        Raises:
            SandboxException: if the operation fails
        """
        ...

    async def get_file_info(self, paths: list[str]) -> dict[str, EntryInfo]:
        """
        Retrieve file information for the specified paths.

        Args:
            paths: List of file/directory paths to get information for

        Returns:
            Map where keys are file paths and values are EntryInfo objects containing file metadata

        Raises:
            SandboxException: if the operation fails
        """
        ...


@runtime_checkable
class DownloadFilesystem(Filesystem, Protocol):
    """Optional filesystem capability for HTTP download response metadata."""

    async def read_bytes_detailed(
        self,
        path: str,
        *,
        range_header: str | None = None,
        offset: int | None = None,
        limit: int | None = None,
    ) -> ReadBytesResponse[bytes]: ...

    async def read_bytes_stream_detailed(
        self,
        path: str,
        *,
        chunk_size: int = 64 * 1024,
        range_header: str | None = None,
        offset: int | None = None,
        limit: int | None = None,
    ) -> ReadBytesResponse[AsyncReadBytesStream]: ...


@runtime_checkable
class WatchFilesystem(Filesystem, Protocol):
    """Optional filesystem capability for watching a directory."""

    def watch(
        self,
        path: str,
        *,
        recursive: bool = False,
        events: list[str] | None = None,
    ) -> AsyncFilesystemWatch:
        """
        Watch a directory for changes.

        The request starts when the first event is read; the first event is
        ``init``, once the watch is live. Leave its context (or ``aclose()``
        it) from the task that reads it; to stop a read in progress from
        elsewhere, cancel that task. An ``error`` event is delivered, and
        reading on raises SandboxException with code FILESYSTEM_WATCH_FAILED.
        After the watched directory is removed or moved, iteration ends. A
        stream that stops in any other way, such as a lost connection, raises
        SandboxException with code FILESYSTEM_WATCH_INTERRUPTED. The watch is
        never resumed: events in a gap would be lost unseen, so rescan and
        watch again.

        Args:
            path: Directory to watch
            recursive: Also watch subdirectories, including ones created later
            events: Deliver only these change types (``create``, ``write``,
                ``remove``, ``rename``, ``chmod``); None or empty for all. ``init``,
                ``overflow``, ``error`` and the event that ends the stream are
                always delivered.
        """
        ...
