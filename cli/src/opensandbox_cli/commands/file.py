# Copyright 2026 The OpenSandbox Authors.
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

"""File operation commands: cat, write, upload, download, rm, mv, mkdir, rmdir, search, info, chmod, replace."""

from __future__ import annotations

import codecs
import os
import stat
import sys
from collections.abc import Callable
from pathlib import Path
from tempfile import TemporaryDirectory

import click

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import handle_errors, output_option, prepare_output

_LINE_RANGE = click.IntRange(min=1, max=2**63 - 1)


def _parse_permission_mode(mode: str) -> int:
    """Keep the octal digits as an integer for the SDK (0644 becomes 644)."""
    digits = mode.lstrip("0")
    if not mode or len(digits) > 4 or any(d not in "01234567" for d in digits):
        raise click.BadParameter(
            f"Expected an octal permission mode from 0 to 7777, got {mode!r}."
        )
    return int(digits or "0")


def _mode_option(*, required: bool = False) -> Callable:
    return click.option(
        "--mode",
        type=_parse_permission_mode,
        metavar="MODE",
        required=required,
        help="Octal permission mode from 0 to 7777 (e.g. 0644 or 755).",
    )


@click.group("file", invoke_without_command=True)
@click.pass_context
def file_group(ctx: click.Context) -> None:
    """📁 File operations on a sandbox."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@file_group.command("cat")
@click.argument("sandbox_id")
@click.argument("path")
@click.option("--encoding", default="utf-8", help="File encoding.")
@click.option("--offset", type=_LINE_RANGE, help="Starting line number (1-based).")
@click.option("--limit", type=_LINE_RANGE, help="Maximum number of lines to read.")
@output_option("raw", help_text="Output format: raw.")
@click.pass_obj
@handle_errors
def file_cat(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    encoding: str,
    offset: int | None,
    limit: int | None,
    output_format: str | None,
) -> None:
    """Read a file from the sandbox."""
    prepare_output(obj, output_format, allowed=("raw",), fallback="raw")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        content = sandbox.files.read_file(path, encoding=encoding, offset=offset, limit=limit)
        click.echo(content, nl=False)
    finally:
        sandbox.close()


@file_group.command("write")
@click.argument("sandbox_id")
@click.argument("path")
@click.option("--content", "-c", default=None, help="Content to write. Reads from stdin if not provided.")
@click.option(
    "--encoding",
    default="utf-8",
    help="Encoding for --content or typed input. Piped input is written unchanged.",
)
@_mode_option()
@click.option("--owner", default=None, help="File owner.")
@click.option("--group", default=None, help="File group.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_write(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    content: str | None,
    encoding: str,
    mode: int | None,
    owner: str | None,
    group: str | None,
    output_format: str | None,
) -> None:
    """Write content to a file in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    file_content: str | bytes
    if content is not None:
        file_content = content
    elif sys.stdin.isatty():
        click.echo("Reading from stdin (Ctrl+D to finish):", err=True)
        file_content = sys.stdin.read()
    else:
        # Text mode would decode the pipe with the ANSI code page on Windows
        # and rewrite line endings, so keep the bytes.
        if codecs.lookup(encoding).name != "utf-8":
            obj.output.warning("--encoding does not convert piped input")
        file_content = click.get_binary_stream("stdin").read()

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        kwargs: dict = {"encoding": encoding}
        if mode is not None:
            kwargs["mode"] = mode
        if owner is not None:
            kwargs["owner"] = owner
        if group is not None:
            kwargs["group"] = group
        sandbox.files.write_file(path, file_content, **kwargs)
        obj.output.success(f"Written: {path}")
    finally:
        sandbox.close()


@file_group.command("upload")
@click.argument("sandbox_id")
@click.argument("local_path", type=click.Path(exists=True, dir_okay=False))
@click.argument("remote_path")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_upload(
    obj: ClientContext,
    sandbox_id: str,
    local_path: str,
    remote_path: str,
    output_format: str | None,
) -> None:
    """Upload a local file to the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        with Path(local_path).open("rb") as data:
            sandbox.files.write_file(remote_path, data)
        obj.output.success(f"Uploaded: {local_path} → {remote_path}")
    finally:
        sandbox.close()


@file_group.command("download")
@click.argument("sandbox_id")
@click.argument("remote_path")
@click.argument("local_path", type=click.Path(readable=False, dir_okay=False))
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_download(
    obj: ClientContext,
    sandbox_id: str,
    remote_path: str,
    local_path: str,
    output_format: str | None,
) -> None:
    """Download a file to the host; regular files are replaced only on success."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    destination = Path(local_path)
    try:
        destination_stat = destination.stat()
    except FileNotFoundError:
        destination_stat = None
    destination_mode = destination_stat.st_mode if destination_stat is not None else None
    if destination_mode is not None and stat.S_ISDIR(destination_mode):
        raise click.ClickException(
            f"Destination '{local_path}' is a directory; specify a file path."
        )
    try:
        destination_is_stdout = destination_stat is not None and os.path.samestat(
            destination_stat, os.fstat(sys.stdout.fileno())
        )
        if not destination_is_stdout and destination_stat is not None:
            # macOS reports different stat/fstat identities for /dev/fd entries.
            destination_is_stdout = destination.samefile(f"/dev/fd/{sys.stdout.fileno()}")
    except (OSError, ValueError):
        destination_is_stdout = False
    is_special_dest = destination_is_stdout or (
        destination_mode is not None and not stat.S_ISREG(destination_mode)
    )
    if not is_special_dest and destination_mode is not None:
        # Check write permission locally before opening a remote sandbox session.
        os.close(os.open(destination.resolve(), os.O_WRONLY))

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        destination.parent.mkdir(parents=True, exist_ok=True)
        if is_special_dest:
            # Special files stream directly and are never replaced; dup stdout
            # to preserve its offset/append mode.
            stream = (
                os.fdopen(os.dup(sys.stdout.fileno()), "wb")
                if destination_is_stdout
                else destination.open("wb")
            )
            with stream as out:
                for chunk in sandbox.files.read_bytes_stream(remote_path):
                    out.write(chunk)
        else:
            destination = destination.resolve()
            with TemporaryDirectory(prefix=".osb-download-", dir=destination.parent) as temp_dir:
                staged = Path(temp_dir) / "download"
                with staged.open("wb") as out:
                    for chunk in sandbox.files.read_bytes_stream(remote_path):
                        out.write(chunk)
                if destination_mode is not None:
                    staged.chmod(destination_mode & 0o777)
                staged.replace(destination)
        if not destination_is_stdout:
            obj.output.success(f"Downloaded: {remote_path} → {local_path}")
    finally:
        sandbox.close()


@file_group.command("rm")
@click.argument("sandbox_id")
@click.argument("paths", nargs=-1, required=True)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_rm(
    obj: ClientContext,
    sandbox_id: str,
    paths: tuple[str, ...],
    output_format: str | None,
) -> None:
    """Delete files from the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.files.delete_files(list(paths))
        obj.output.print_rows(
            [{"path": p, "status": "deleted"} for p in paths],
            columns=["path", "status"],
            title="Deleted Files",
        )
    finally:
        sandbox.close()


@file_group.command("mv")
@click.argument("sandbox_id")
@click.argument("source")
@click.argument("destination")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_mv(
    obj: ClientContext,
    sandbox_id: str,
    source: str,
    destination: str,
    output_format: str | None,
) -> None:
    """Move/rename a file in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import MoveEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.files.move_files([MoveEntry(source=source, destination=destination)])
        obj.output.success(f"Moved: {source} → {destination}")
    finally:
        sandbox.close()


@file_group.command("mkdir")
@click.argument("sandbox_id")
@click.argument("paths", nargs=-1, required=True)
@_mode_option()
@click.option("--owner", default=None, help="Directory owner.")
@click.option("--group", default=None, help="Directory group.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_mkdir(
    obj: ClientContext,
    sandbox_id: str,
    paths: tuple[str, ...],
    mode: int | None,
    owner: str | None,
    group: str | None,
    output_format: str | None,
) -> None:
    """Create directories in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import WriteEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        entries = []
        for p in paths:
            kwargs: dict = {"path": p}
            if mode is not None:
                kwargs["mode"] = mode
            if owner is not None:
                kwargs["owner"] = owner
            if group is not None:
                kwargs["group"] = group
            entries.append(WriteEntry(**kwargs))
        sandbox.files.create_directories(entries)
        obj.output.print_rows(
            [{"path": p, "status": "created"} for p in paths],
            columns=["path", "status"],
            title="Created Directories",
        )
    finally:
        sandbox.close()


@file_group.command("rmdir")
@click.argument("sandbox_id")
@click.argument("paths", nargs=-1, required=True)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_rmdir(
    obj: ClientContext,
    sandbox_id: str,
    paths: tuple[str, ...],
    output_format: str | None,
) -> None:
    """Delete directories from the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.files.delete_directories(list(paths))
        obj.output.print_rows(
            [{"path": p, "status": "removed"} for p in paths],
            columns=["path", "status"],
            title="Removed Directories",
        )
    finally:
        sandbox.close()


@file_group.command("search")
@click.argument("sandbox_id")
@click.argument("path")
@click.option("--pattern", "-p", required=True, help="Glob pattern to search for.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_search(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    pattern: str,
    output_format: str | None,
) -> None:
    """Search for files in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import SearchEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        results = sandbox.files.search(SearchEntry(path=path, pattern=pattern))
        if not results and obj.output.fmt == "table":
            obj.output.info("No files found.")
            return
        obj.output.print_models(
            results, columns=["path", "size", "owner"], title="Search Results"
        )
    finally:
        sandbox.close()


@file_group.command("info")
@click.argument("sandbox_id")
@click.argument("paths", nargs=-1, required=True)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_info(
    obj: ClientContext,
    sandbox_id: str,
    paths: tuple[str, ...],
    output_format: str | None,
) -> None:
    """Get file/directory info."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        info_map = sandbox.files.get_file_info(list(paths))
        rows = [{"path": path, **entry.model_dump(mode="json")} for path, entry in info_map.items()]
        obj.output.print_rows(
            rows,
            columns=["path", "size", "mode", "owner", "group", "created_at", "modified_at"],
            title="Path Info",
        )
    finally:
        sandbox.close()


@file_group.command("chmod")
@click.argument("sandbox_id")
@click.argument("path")
@_mode_option(required=True)
@click.option("--owner", default=None, help="File owner.")
@click.option("--group", default=None, help="File group.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_chmod(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    mode: int,
    owner: str | None,
    group: str | None,
    output_format: str | None,
) -> None:
    """Set file permissions."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import SetPermissionEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.files.set_permissions(
            [
                SetPermissionEntry(
                    path=path,
                    mode=mode,
                    owner=owner,
                    group=group,
                )
            ]
        )
        obj.output.success(f"Permissions set: {path}")
    finally:
        sandbox.close()


@file_group.command("replace")
@click.argument("sandbox_id")
@click.argument("path")
@click.option("--old", required=True, help="Text to search for.")
@click.option("--new", required=True, help="Replacement text.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_replace(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    old: str,
    new: str,
    output_format: str | None,
) -> None:
    """Replace every exact match of a text in a file and report the match count."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import ContentReplaceEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        results = sandbox.files.replace_contents_detailed(
            [ContentReplaceEntry(path=path, old_content=old, new_content=new)]
        )
        # Results are keyed by path. Older execd builds return an empty body, so
        # the count is unknown.
        count = next((r.replaced_count for r in results if r.path == path), None)
        if count == 0:
            message = f"No match found in: {path}"
        elif count is None:
            message = f"Replaced in: {path} (match count not reported)"
        else:
            message = f"Replaced in: {path} ({count} {'match' if count == 1 else 'matches'})"

        if obj.output.fmt != "table":
            # The request succeeded even with no match, so status stays "ok" for
            # existing scripts; replaced_count carries the outcome.
            obj.output.print_dict({"status": "ok", "message": message, "replaced_count": count})
        elif count == 0:
            obj.output.info(message)
        else:
            obj.output.success(message)
    finally:
        sandbox.close()
