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

"""File operation commands: cat, ls, write, upload, download, rm, mv, mkdir, rmdir, search, info, chmod, replace."""

from __future__ import annotations

import errno
import ntpath
import os
import posixpath
import re
import secrets
import stat
import sys
import unicodedata
from pathlib import Path, PurePosixPath, PureWindowsPath
from tempfile import TemporaryDirectory
from typing import IO, Any

import click

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import handle_errors, output_option, prepare_output

_WINDOWS_DRIVE_RE = re.compile(r"^[A-Za-z]:[\\/]")
# Matches execd's pathutil.envVarPattern (${VAR} or $VAR), which execd expands on file API routes.
_EXECD_ENV_VAR_RE = re.compile(r"\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*")
_SUPPORTS_DIR_FD = (
    os.name != "nt"
    and os.open in os.supports_dir_fd
    and os.stat in os.supports_dir_fd
    and os.mkdir in os.supports_dir_fd
    and os.rename in os.supports_dir_fd
    and os.unlink in os.supports_dir_fd
)


def _is_windows_remote_path(path: str) -> bool:
    return bool(_WINDOWS_DRIVE_RE.match(path) or path.startswith("\\\\"))


def _join_remote_child(parent_remote: str, child_name: str) -> str:
    if _is_windows_remote_path(parent_remote):
        if "/" in parent_remote and "\\" not in parent_remote:
            return posixpath.join(parent_remote, child_name)
        return ntpath.join(parent_remote, child_name)
    return posixpath.join(parent_remote, child_name)


def _normalize_remote_root(remote_path: str) -> str:
    if _is_windows_remote_path(remote_path):
        if re.fullmatch(r"[A-Za-z]:[\\/]+", remote_path):
            sep = "\\" if "\\" in remote_path else "/"
            return remote_path[:2] + sep
        return remote_path.rstrip("\\/")
    return remote_path.rstrip("/") or "/"


def _parse_permission_mode(mode: str) -> int:
    """Parse a permission mode string like 644 or 755."""
    try:
        return int(mode)
    except ValueError as exc:
        raise click.BadParameter(
            f"Invalid permission mode '{mode}'. Use a permission value like 644 or 755."
        ) from exc


def _stream_remote_file(sandbox: Any, remote_path: str, out: IO[bytes]) -> None:
    """Stream remote file bytes into ``out``, always closing the response stream."""
    stream = sandbox.files.read_bytes_stream(remote_path)
    close = getattr(stream, "close", None)
    try:
        for chunk in stream:
            out.write(chunk)
    finally:
        if callable(close):
            close()


def _is_remote_directory_error(exc: Exception) -> bool:
    """Return True when an SDK exception indicates the remote path is a directory."""
    return "is a directory" in str(exc).lower()


def _is_remote_not_found_error(exc: Exception) -> bool:
    status_code = getattr(exc, "status_code", None)
    if status_code == 404:
        return True
    msg = str(exc).lower()
    return "not found" in msg or "no such file" in msg


def _reject_execd_env_expansion(name_or_path: str, display_path: str) -> None:
    """Reject entry names/paths containing ``$VAR`` / ``${VAR}`` expanded by execd."""
    match = _EXECD_ENV_VAR_RE.search(name_or_path)
    if match is not None:
        raise click.ClickException(
            f"Cannot transfer '{display_path}' recursively: '{match.group(0)}' would undergo environment variable expansion on the sandbox file API."
        )


def _validate_upload_child_name(name: str, parent_display: str) -> None:
    """Validate a local entry name before constructing a remote child path."""
    if not name or name in (".", ".."):
        raise click.ClickException(
            f"Unsafe local entry name '{name}' in '{parent_display}'."
        )
    if "/" in name or "\\" in name or "\x00" in name:
        raise click.ClickException(
            f"Unsafe local entry name '{name}' in '{parent_display}': path separators are not allowed in recursive transfers."
        )
    win_part = PureWindowsPath(name)
    if win_part.drive or win_part.root or PurePosixPath(name).parts != (name,):
        raise click.ClickException(
            f"Unsafe local entry name '{name}' in '{parent_display}'."
        )
    _reject_execd_env_expansion(name, f"{parent_display}/{name}")


def _open_rel_dir_fd(
    root_dir_fd: int, rel_parts: tuple[str, ...], root_display: str
) -> int:
    """Walk ``rel_parts`` from ``root_dir_fd`` step-by-step with ``O_NOFOLLOW``."""
    cur_fd = os.dup(root_dir_fd)
    dir_flags = (
        os.O_RDONLY
        | getattr(os, "O_DIRECTORY", 0)
        | getattr(os, "O_NOFOLLOW", 0)
    )
    try:
        for part in rel_parts:
            next_fd = os.open(part, dir_flags, dir_fd=cur_fd)
            os.close(cur_fd)
            cur_fd = next_fd
            if not stat.S_ISDIR(os.fstat(cur_fd).st_mode):
                raise click.ClickException(
                    f"Expected directory along '{'/'.join(rel_parts)}' under '{root_display}'."
                )
        return cur_fd
    except click.ClickException:
        os.close(cur_fd)
        raise
    except OSError as exc:
        os.close(cur_fd)
        raise click.ClickException(
            f"Unsafe or inaccessible directory '{'/'.join(rel_parts)}' under '{root_display}': {exc}"
        ) from exc


def _open_rel_regular_file(
    root_dir_fd: int | None,
    resolved_root: Path,
    rel_parts: tuple[str, ...],
    root_display: str,
) -> IO[bytes]:
    """Open a regular file confined to ``root_dir_fd`` without ancestor symlink races."""
    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
        if not rel_parts:
            raise click.ClickException(f"Invalid empty relative file path under '{root_display}'.")
        parent_fd = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], root_display)
        file_flags = (
            os.O_RDONLY
            | getattr(os, "O_BINARY", 0)
            | getattr(os, "O_NOFOLLOW", 0)
        )
        try:
            fd = os.open(rel_parts[-1], file_flags, dir_fd=parent_fd)
        except OSError as exc:
            raise click.ClickException(
                f"Cannot open local file '{'/'.join(rel_parts)}' under '{root_display}': {exc}"
            ) from exc
        finally:
            os.close(parent_fd)

        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise click.ClickException(
                    f"Unsupported non-regular file '{'/'.join(rel_parts)}' under '{root_display}'."
                )
            return os.fdopen(fd, "rb")
        except BaseException:
            os.close(fd)
            raise

    # Fallback for platforms without dir_fd support (Windows).
    candidate = resolved_root.joinpath(*rel_parts)
    try:
        resolved_file = candidate.resolve(strict=True)
    except OSError as exc:
        raise click.ClickException(f"Cannot access local file '{candidate}': {exc}") from exc
    if resolved_file != resolved_root and not resolved_file.is_relative_to(resolved_root):
        raise click.ClickException(
            f"Refusing to upload '{candidate}': target resolves outside '{root_display}'."
        )
    flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(resolved_file, flags)
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise click.ClickException(
                f"Unsupported non-regular file '{candidate}'; only regular files can be uploaded."
            )
        return os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise


def _split_windows_remote_components(path: str) -> tuple[str, bool, list[str]]:
    """Split a remote path into ``(prefix, leading_sep, components)`` under Win32 rules."""
    norm = unicodedata.normalize("NFC", path).replace("/", "\\")
    if norm.startswith("\\\\"):
        parts = [p for p in norm.lstrip("\\").split("\\") if p]
        if len(parts) >= 2:
            return f"\\\\{parts[0]}\\{parts[1]}", True, parts[2:]
        return "\\\\" + "\\".join(parts), True, []
    if _WINDOWS_DRIVE_RE.match(norm):
        return norm[:2], True, [p for p in norm[2:].lstrip("\\").split("\\") if p]
    if re.match(r"^[A-Za-z]:", norm):
        return norm[:2], False, [p for p in norm[2:].split("\\") if p]
    if norm.startswith("\\"):
        return "", True, [p for p in norm.lstrip("\\").split("\\") if p]
    return "", False, [p for p in norm.split("\\") if p]


def _find_invalid_windows_component(path: str) -> str | None:
    """Return any non-dot path segment that Win32 trailing-dot/space stripping reduces to empty."""
    _, _, comps = _split_windows_remote_components(path)
    for comp in comps:
        if comp in (".", ".."):
            continue
        if comp.rstrip(". ") == "":
            return comp
    return None


def _canonicalize_windows_remote_path_key(path: str) -> str:
    """Canonicalize a remote path under Win32 component rules (case + trailing dots/spaces)."""
    prefix, leading_sep, raw_comps = _split_windows_remote_components(path)
    canon_comps: list[str] = []
    for comp in raw_comps:
        if comp in (".", ".."):
            canon_comps.append(comp)
        else:
            stripped = comp.rstrip(". ")
            canon_comps.append(stripped if stripped else comp)

    if leading_sep:
        if canon_comps:
            joined = f"{prefix}\\" + "\\".join(canon_comps)
        else:
            joined = prefix if prefix.startswith("\\\\") else f"{prefix}\\"
    elif prefix:
        joined = f"{prefix}" + "\\".join(canon_comps)
    else:
        joined = "\\".join(canon_comps) if canon_comps else "."

    return joined.casefold()


def _has_windows_upload_collision(
    planned_dirs: list[str], planned_files: list[str]
) -> bool:
    seen: set[str] = set()
    for path in (*planned_dirs, *planned_files):
        if _find_invalid_windows_component(path) is not None:
            return True
        key = _canonicalize_windows_remote_path_key(path)
        if key in seen:
            return True
        seen.add(key)
    return False


# Backwards-compatible alias for internal callers/tests.
_has_case_insensitive_collision = _has_windows_upload_collision


def _validate_no_upload_target_collisions(
    planned_dirs: list[str],
    planned_files: list[str],
    *,
    case_insensitive: bool,
    remote_display: str,
) -> None:
    """Reject duplicate or (on Windows) colliding/aliased remote upload paths before writes."""
    seen: dict[str, tuple[str, str]] = {}
    for kind, path in (
        *(("directory", d) for d in planned_dirs),
        *(("file", f) for f in planned_files),
    ):
        if case_insensitive:
            bad_comp = _find_invalid_windows_component(path)
            if bad_comp is not None:
                raise click.ClickException(
                    f"Invalid Windows remote upload destination '{path}' under '{remote_display}': "
                    f"component '{bad_comp}' consists only of dots or spaces which Win32 strips."
                )
            key = _canonicalize_windows_remote_path_key(path)
        else:
            key = path
        prev = seen.get(key)
        if prev is not None:
            prev_kind, prev_path = prev
            if case_insensitive:
                prev_fold = unicodedata.normalize(
                    "NFC", prev_path.replace("/", "\\")
                ).casefold()
                curr_fold = unicodedata.normalize(
                    "NFC", path.replace("/", "\\")
                ).casefold()
                if prev_fold == curr_fold:
                    raise click.ClickException(
                        f"Case-colliding remote upload destinations '{prev_path}' ({prev_kind}) and "
                        f"'{path}' ({kind}) cannot both be uploaded to case-insensitive destination '{remote_display}'."
                    )
                raise click.ClickException(
                    f"Colliding Windows remote upload destinations '{prev_path}' ({prev_kind}) and "
                    f"'{path}' ({kind}) alias to the same Win32 path under '{remote_display}'."
                )
            raise click.ClickException(
                f"Duplicate remote upload destination '{path}' under '{remote_display}'."
            )
        seen[key] = (kind, path)


def _probe_remote_is_windows(sandbox: Any) -> tuple[bool, bool]:
    """Probe ``get_file_info(['.'])`` to determine ``(is_windows, platform_known)``."""
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import EntryInfo

    try:
        cwd_map = sandbox.files.get_file_info(["."])
    except SandboxException:
        return False, False
    if not isinstance(cwd_map, dict) or not cwd_map:
        return False, False
    cwd_info = cwd_map.get(".") or next(iter(cwd_map.values()))
    if isinstance(cwd_info, EntryInfo) and cwd_info.path:
        return _is_windows_remote_path(cwd_info.path), True
    return False, False


def _build_remote_prefix_chain(
    remote_root: str, *, is_win_remote: bool, _allow_clean: bool = True
) -> list[str]:
    """Return ordered remote path prefixes from shallowest ancestor to ``remote_root``."""
    if remote_root in ("/", ".", "~") or (is_win_remote and remote_root == "\\"):
        return [remote_root]

    raw_prefixes: list[str] = []
    segments: list[str] = []

    if _WINDOWS_DRIVE_RE.match(remote_root):
        if re.fullmatch(r"[A-Za-z]:[\\/]+", remote_root):
            return [remote_root]
        sep = "/" if ("/" in remote_root and "\\" not in remote_root) else "\\"
        drive = remote_root[:2]
        segments = [s for s in re.split(r"[\\/]+", remote_root[2:]) if s]
        for i in range(1, len(segments)):
            raw_prefixes.append(f"{drive}{sep}" + sep.join(segments[:i]))
        raw_prefixes.append(remote_root)
    elif remote_root.startswith("\\\\"):
        parts = [s for s in re.split(r"[\\/]+", remote_root.lstrip("\\/")) if s]
        if len(parts) <= 2:
            return [remote_root]
        base = f"\\\\{parts[0]}\\{parts[1]}"
        segments = parts[2:]
        for i in range(1, len(segments)):
            raw_prefixes.append(base + "\\" + "\\".join(segments[:i]))
        raw_prefixes.append(remote_root)
    elif remote_root.startswith("/") or (
        is_win_remote and remote_root.startswith("\\")
    ):
        sep_re = r"[\\/]+" if is_win_remote else r"/+"
        stripped = remote_root.lstrip("\\/" if is_win_remote else "/")
        if not stripped:
            return [remote_root]
        lead = "\\" if (is_win_remote and remote_root.startswith("\\")) else "/"
        segments = [s for s in re.split(sep_re, stripped) if s]
        for i in range(1, len(segments)):
            raw_prefixes.append(lead + lead.join(segments[:i]))
        raw_prefixes.append(remote_root)
    else:
        sep_re = r"[\\/]+" if is_win_remote else r"/+"
        join_sep = (
            "\\"
            if (is_win_remote and "\\" in remote_root and "/" not in remote_root)
            else "/"
        )
        segments = [s for s in re.split(sep_re, remote_root) if s]
        if len(segments) <= 1:
            return [remote_root]
        for i in range(1, len(segments)):
            raw_prefixes.append(join_sep.join(segments[:i]))
        raw_prefixes.append(remote_root)

    if _allow_clean and ".." in segments:
        norm_fn = ntpath.normpath if is_win_remote else posixpath.normpath
        cleaned = norm_fn(remote_root)
        if is_win_remote and "/" in remote_root and "\\" not in remote_root:
            cleaned = cleaned.replace("\\", "/")
        if cleaned != remote_root:
            for cp in _build_remote_prefix_chain(
                cleaned, is_win_remote=is_win_remote, _allow_clean=False
            ):
                if cp not in raw_prefixes:
                    raw_prefixes.insert(-1, cp)

    deduped: list[str] = []
    seen: set[str] = set()
    for p in raw_prefixes:
        if p not in seen:
            seen.add(p)
            deduped.append(p)
    return deduped


def _same_trimmed_remote_path(a: str, b: str) -> bool:
    return (a.rstrip("\\/") or a[:1]) == (b.rstrip("\\/") or b[:1])


def _verify_remote_destination_no_symlinks(
    sandbox: Any,
    remote_root: str,
    planned_dirs: list[str],
    planned_files: list[str],
    *,
    remote_display: str,
) -> None:
    """Reject pre-existing remote symlinks (including ancestors) or collisions under ``remote_root``."""
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo

    is_win_remote = _is_windows_remote_path(remote_root)
    platform_known = is_win_remote

    if not platform_known and "\\" in remote_root:
        probed_win, probed_known = _probe_remote_is_windows(sandbox)
        if probed_known:
            platform_known = True
            is_win_remote = probed_win

    norm_fn = ntpath.normpath if is_win_remote else posixpath.normpath
    cleaned_root = norm_fn(remote_root)
    if is_win_remote and "/" in remote_root and "\\" not in remote_root:
        cleaned_root = cleaned_root.replace("\\", "/")
    root_aliases = {remote_root, cleaned_root}

    prefix_chain = _build_remote_prefix_chain(
        remote_root, is_win_remote=is_win_remote
    )
    queried_prefixes: set[str] = set()
    queue = list(prefix_chain)
    root_info: EntryInfo | None = None

    while queue:
        prefix = queue.pop(0)
        if prefix in queried_prefixes:
            continue
        queried_prefixes.add(prefix)

        try:
            info_map = sandbox.files.get_file_info([prefix])
        except SandboxException as exc:
            if _is_remote_not_found_error(exc):
                continue
            raise

        if not isinstance(info_map, dict) or not info_map:
            break

        for candidate_val in info_map.values():
            if isinstance(candidate_val, EntryInfo) and candidate_val.path:
                platform_known = True
                if _is_windows_remote_path(candidate_val.path):
                    is_win_remote = True

        prefix_info = info_map.get(prefix)
        if prefix_info is None and len(info_map) == 1:
            only_key, only_val = next(iter(info_map.items()))
            if not (only_key == "." and prefix != ".") and (
                prefix in root_aliases
                or not any(
                    _same_trimmed_remote_path(only_key, r) for r in root_aliases
                )
            ):
                prefix_info = only_val

        if not isinstance(prefix_info, EntryInfo):
            continue

        if prefix_info.entry_type == "symlink":
            if prefix in root_aliases:
                raise click.ClickException(
                    f"Remote destination '{remote_root}' is a symbolic link; refusing recursive upload."
                )
            raise click.ClickException(
                f"Remote destination '{remote_root}' has symbolic link ancestor '{prefix}'; refusing recursive upload."
            )
        if prefix_info.entry_type is not None and prefix_info.entry_type != "directory":
            if prefix in root_aliases:
                raise click.ClickException(
                    f"Remote destination '{remote_root}' exists and is not a directory."
                )
            raise click.ClickException(
                f"Remote destination '{remote_root}' has non-directory ancestor '{prefix}'."
            )

        # If a prefix contained $VAR / ${VAR} or ~, execd expanded it before Lstat
        # on the expanded leaf; inspect ancestors of the expanded path as well.
        if (
            (_EXECD_ENV_VAR_RE.search(prefix) is not None or prefix == "~")
            and prefix_info.path
            and prefix_info.path != prefix
        ):
            expanded_ancestors = _build_remote_prefix_chain(
                prefix_info.path,
                is_win_remote=is_win_remote or _is_windows_remote_path(prefix_info.path),
            )
            front = [
                ep for ep in expanded_ancestors if ep not in queried_prefixes
            ]
            if front:
                queue = front + queue

        if prefix in root_aliases:
            root_info = prefix_info

    if not platform_known and _has_windows_upload_collision(
        planned_dirs, planned_files
    ):
        probed_win, probed_known = _probe_remote_is_windows(sandbox)
        if probed_known:
            platform_known = True
            is_win_remote = is_win_remote or probed_win

    if is_win_remote:
        _validate_no_upload_target_collisions(
            planned_dirs,
            planned_files,
            case_insensitive=True,
            remote_display=remote_display,
        )

    if root_info is None:
        return

    def _key(p: str) -> str:
        if is_win_remote:
            return _canonicalize_windows_remote_path_key(p)
        return p

    planned_dir_map: dict[str, str] = {_key(d): d for d in planned_dirs}
    planned_file_keys: set[str] = {_key(f) for f in planned_files}

    canonical_root = root_info.path or remote_root
    check_stack: list[tuple[str, str]] = [(canonical_root, remote_root)]
    visited: set[str] = {_key(canonical_root)}

    while check_stack:
        actual_dir, logical_dir = check_stack.pop()
        entries = sandbox.files.list_directory(
            DirectoryListEntry(path=actual_dir, depth=1)
        )
        if not isinstance(entries, list):
            continue
        for entry in entries:
            if not isinstance(entry, EntryInfo):
                continue
            try:
                child_name = _extract_direct_child_name(
                    actual_dir, entry.path, allow_env_syntax=True
                )
            except click.ClickException:
                continue
            logical_child = _join_remote_child(logical_dir, child_name)
            child_key = _key(logical_child)
            in_dirs = child_key in planned_dir_map
            in_files = child_key in planned_file_keys
            if in_dirs or in_files:
                if entry.entry_type == "symlink":
                    raise click.ClickException(
                        f"Refusing to upload over existing remote symbolic link '{entry.path}'."
                    )
                if in_dirs and entry.entry_type not in (
                    "directory",
                    None,
                ):
                    raise click.ClickException(
                        f"Cannot create remote directory '{planned_dir_map[child_key]}': non-directory exists at '{entry.path}'."
                    )
                if in_files and entry.entry_type == "directory":
                    raise click.ClickException(
                        f"Cannot overwrite remote directory '{entry.path}' with a regular file."
                    )
                actual_entry_key = _key(entry.path)
                if (
                    in_dirs
                    and entry.entry_type == "directory"
                    and actual_entry_key not in visited
                ):
                    visited.add(actual_entry_key)
                    check_stack.append((entry.path, planned_dir_map[child_key]))


def _upload_recursive(
    sandbox: Any, source_root: Path, local_path: str, remote_path: str
) -> None:
    """Safely walk ``source_root`` and upload directories and regular files."""
    if not remote_path.strip():
        raise click.ClickException("Remote path cannot be empty.")

    try:
        root_lstat = os.lstat(source_root)
    except OSError as exc:
        raise click.ClickException(f"Cannot access '{local_path}': {exc}") from exc

    if stat.S_ISLNK(root_lstat.st_mode):
        raise click.ClickException(
            f"Local path '{local_path}' is a symbolic link; refusing recursive upload."
        )

    resolved_root = source_root.resolve(strict=True)

    if stat.S_ISREG(root_lstat.st_mode):
        flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
        fd = os.open(source_root, flags)
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise click.ClickException(
                    f"Local path '{local_path}' is not a regular file."
                )
            data_stream = os.fdopen(fd, "rb")
        except BaseException:
            os.close(fd)
            raise
        with data_stream as data:
            sandbox.files.write_file(remote_path, data)
        return

    if not stat.S_ISDIR(root_lstat.st_mode):
        raise click.ClickException(
            f"Local path '{local_path}' is not a regular file or directory."
        )

    remote_root = _normalize_remote_root(remote_path)
    dirs_to_create: list[str] = []
    if remote_root not in ("/", ".") and not re.fullmatch(
        r"[A-Za-z]:[\\/]", remote_root
    ):
        dirs_to_create.append(remote_root)

    # Each file entry stores rel_parts relative to resolved_root and destination remote path.
    files_to_upload: list[tuple[tuple[str, ...], str]] = []

    root_dir_fd: int | None = None
    if _SUPPORTS_DIR_FD:
        dir_flags = (
            os.O_RDONLY
            | getattr(os, "O_DIRECTORY", 0)
            | getattr(os, "O_NOFOLLOW", 0)
        )
        try:
            root_dir_fd = os.open(source_root, dir_flags)
            root_fd_stat = os.fstat(root_dir_fd)
            if not stat.S_ISDIR(root_fd_stat.st_mode):
                os.close(root_dir_fd)
                raise click.ClickException(
                    f"Local path '{local_path}' is not a directory."
                )
            root_id = (root_fd_stat.st_dev, root_fd_stat.st_ino)
        except OSError as exc:
            if root_dir_fd is not None:
                os.close(root_dir_fd)
            raise click.ClickException(
                f"Cannot safely open directory '{local_path}': {exc}"
            ) from exc
    else:
        root_id = (root_lstat.st_dev, root_lstat.st_ino)

    try:
        # Stack holds: (rel_parts_from_root, current_remote_dir, active_dir_ids, display_dir)
        stack: list[
            tuple[tuple[str, ...], str, frozenset[tuple[int, int]], Path]
        ] = [((), remote_root, frozenset({root_id}), source_root)]

        while stack:
            rel_parts, current_remote, active_ids, display_dir = stack.pop()
            dir_fd: int | None = None
            try:
                if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                    dir_fd = _open_rel_dir_fd(root_dir_fd, rel_parts, local_path)
                    try:
                        with os.scandir(dir_fd) as it:
                            entries = sorted(it, key=lambda e: e.name)
                    except OSError as exc:
                        raise click.ClickException(
                            f"Cannot read directory '{display_dir}': {exc}"
                        ) from exc
                else:
                    cur_local = resolved_root.joinpath(*rel_parts)
                    try:
                        with os.scandir(cur_local) as it:
                            entries = sorted(it, key=lambda e: e.name)
                    except OSError as exc:
                        raise click.ClickException(
                            f"Cannot read directory '{display_dir}': {exc}"
                        ) from exc

                subdirs: list[
                    tuple[tuple[str, ...], str, frozenset[tuple[int, int]], Path]
                ] = []
                for entry in entries:
                    name = entry.name
                    _validate_upload_child_name(name, str(display_dir))
                    entry_display = display_dir / name
                    child_remote = _join_remote_child(current_remote, name)
                    try:
                        if dir_fd is not None:
                            entry_lstat = os.stat(
                                name, dir_fd=dir_fd, follow_symlinks=False
                            )
                        else:
                            entry_lstat = entry.stat(follow_symlinks=False)
                    except OSError as exc:
                        raise click.ClickException(
                            f"Cannot stat '{entry_display}': {exc}"
                        ) from exc

                    if stat.S_ISLNK(entry_lstat.st_mode):
                        try:
                            resolved_target = (
                                resolved_root.joinpath(*rel_parts, name)
                            ).resolve(strict=True)
                            target_stat = os.lstat(resolved_target)
                        except OSError as exc:
                            raise click.ClickException(
                                f"Cannot resolve symbolic link '{entry_display}': {exc}"
                            ) from exc

                        if not resolved_target.is_relative_to(resolved_root):
                            raise click.ClickException(
                                f"Symbolic link '{entry_display}' points outside '{local_path}'."
                            )

                        target_rel_parts = resolved_target.relative_to(
                            resolved_root
                        ).parts
                        for tp in target_rel_parts:
                            if (
                                tp in ("", ".", "..")
                                or "/" in tp
                                or "\\" in tp
                                or "\x00" in tp
                            ):
                                raise click.ClickException(
                                    f"Unsafe symbolic link target '{resolved_target}'."
                                )

                        target_id = (target_stat.st_dev, target_stat.st_ino)
                        if stat.S_ISDIR(target_stat.st_mode):
                            if target_id in active_ids or not target_rel_parts:
                                raise click.ClickException(
                                    f"Symbolic link cycle detected at '{entry_display}'."
                                )
                            if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                                os.close(
                                    _open_rel_dir_fd(
                                        root_dir_fd, target_rel_parts, local_path
                                    )
                                )
                            dirs_to_create.append(child_remote)
                            subdirs.append(
                                (
                                    target_rel_parts,
                                    child_remote,
                                    active_ids | {target_id},
                                    entry_display,
                                )
                            )
                        elif stat.S_ISREG(target_stat.st_mode):
                            files_to_upload.append((target_rel_parts, child_remote))
                        else:
                            raise click.ClickException(
                                f"Unsupported special file at symbolic link '{entry_display}'."
                            )
                    elif stat.S_ISDIR(entry_lstat.st_mode):
                        dir_id = (entry_lstat.st_dev, entry_lstat.st_ino)
                        if dir_id in active_ids:
                            raise click.ClickException(
                                f"Directory cycle detected at '{entry_display}'."
                            )
                        child_rel = (*rel_parts, name)
                        if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                            os.close(
                                _open_rel_dir_fd(root_dir_fd, child_rel, local_path)
                            )
                        else:
                            real_dir = resolved_root.joinpath(*child_rel).resolve(
                                strict=True
                            )
                            if not real_dir.is_relative_to(resolved_root):
                                raise click.ClickException(
                                    f"Directory '{entry_display}' resolves outside '{local_path}'."
                                )
                        dirs_to_create.append(child_remote)
                        subdirs.append(
                            (
                                child_rel,
                                child_remote,
                                active_ids | {dir_id},
                                entry_display,
                            )
                        )
                    elif stat.S_ISREG(entry_lstat.st_mode):
                        files_to_upload.append(((*rel_parts, name), child_remote))
                    else:
                        raise click.ClickException(
                            f"Unsupported special file '{entry_display}'; only regular files and directories can be uploaded recursively."
                        )

                stack.extend(reversed(subdirs))
            finally:
                if dir_fd is not None:
                    os.close(dir_fd)

        planned_file_paths = [dst for _, dst in files_to_upload]
        _validate_no_upload_target_collisions(
            dirs_to_create,
            planned_file_paths,
            case_insensitive=_is_windows_remote_path(remote_root),
            remote_display=remote_path,
        )
        _verify_remote_destination_no_symlinks(
            sandbox,
            remote_root,
            dirs_to_create,
            planned_file_paths,
            remote_display=remote_path,
        )

        if dirs_to_create:
            from opensandbox.models.filesystem import WriteEntry

            sandbox.files.create_directories([WriteEntry(path=d) for d in dirs_to_create])

        for file_rel_parts, dst_remote in files_to_upload:
            with _open_rel_regular_file(
                root_dir_fd, resolved_root, file_rel_parts, local_path
            ) as data:
                sandbox.files.write_file(dst_remote, data)
    finally:
        if root_dir_fd is not None:
            os.close(root_dir_fd)


def _validate_safe_child_name(
    name: str, remote_entry_path: str, *, allow_env_syntax: bool = False
) -> None:
    """Validate that a remote directory entry name is a single safe path segment."""
    if not name or name in (".", ".."):
        raise click.ClickException(
            f"Unsafe remote entry path '{remote_entry_path}': invalid entry name '{name}'."
        )
    if "/" in name or "\\" in name or "\x00" in name:
        raise click.ClickException(
            f"Unsafe remote entry path '{remote_entry_path}': path separators are not allowed in entry name '{name}'."
        )
    if PurePosixPath(name).parts != (name,):
        raise click.ClickException(
            f"Unsafe remote entry path '{remote_entry_path}'."
        )
    local_part = Path(name)
    if (
        local_part.drive
        or local_part.root
        or local_part.is_absolute()
        or local_part.parts != (name,)
    ):
        raise click.ClickException(
            f"Unsafe remote entry path '{remote_entry_path}' for host filesystem."
        )
    if not allow_env_syntax:
        _reject_execd_env_expansion(remote_entry_path, remote_entry_path)


def _extract_direct_child_name(
    parent_remote: str, entry_path: str, *, allow_env_syntax: bool = False
) -> str:
    """Extract and validate a direct child segment from ``list_directory(depth=1)``."""
    if not isinstance(entry_path, str) or not entry_path:
        raise click.ClickException("Remote directory listing returned an empty path.")

    if _is_windows_remote_path(parent_remote):
        win_parent = parent_remote.replace("/", "\\")
        if re.fullmatch(r"[A-Za-z]:\\+", win_parent):
            win_prefix = win_parent[:2] + "\\"
        else:
            win_prefix = win_parent.rstrip("\\") + "\\"
        fwd_prefix = win_prefix.replace("\\", "/")
        if entry_path[: len(win_prefix)].casefold() == win_prefix.casefold():
            prefix = entry_path[: len(win_prefix)]
        elif entry_path[: len(fwd_prefix)].casefold() == fwd_prefix.casefold():
            prefix = entry_path[: len(fwd_prefix)]
        else:
            raise click.ClickException(
                f"Unsafe remote entry path '{entry_path}' outside '{parent_remote}'."
            )
    else:
        stripped = parent_remote.rstrip("/")
        norm_parent = "/" if not stripped and parent_remote.startswith("/") else stripped
        prefix = "/" if norm_parent == "/" else f"{norm_parent}/"
        if not entry_path.startswith(prefix):
            raise click.ClickException(
                f"Unsafe remote entry path '{entry_path}' outside '{parent_remote}'."
            )

    child_name = entry_path[len(prefix) :]
    _validate_safe_child_name(
        child_name, entry_path, allow_env_syntax=allow_env_syntax
    )
    return child_name


def _resolve_confined_destination(
    dest_root: Path, rel_parts: tuple[str, ...], local_root_display: str
) -> Path:
    """Resolve ``dest_root / rel_parts`` rejecting any symlink traversal or escape."""
    cur = dest_root
    for part in rel_parts:
        _validate_safe_child_name(part, "/".join(rel_parts), allow_env_syntax=True)
        cur = cur / part
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            st = None
        if st is not None and stat.S_ISLNK(st.st_mode):
            raise click.ClickException(
                f"Refusing to traverse or overwrite symbolic link '{cur}' inside '{local_root_display}'."
            )

    resolved = cur.resolve(strict=False)
    if resolved == dest_root or not resolved.is_relative_to(dest_root):
        raise click.ClickException(
            f"Refusing to write '{cur}' outside destination '{local_root_display}'."
        )
    return cur


def _probe_directory_name_alias(
    dest_dir: Path,
    dir_fd: int | None,
    *,
    create_suffix: str,
    lookup_transform: Any,
) -> bool:
    """Probe whether ``dest_dir`` treats ``candidate`` and ``lookup_transform(candidate)`` as the same entry."""
    create_flags = (
        os.O_WRONLY
        | os.O_CREAT
        | os.O_EXCL
        | getattr(os, "O_NOFOLLOW", 0)
    )
    probe_name: str | None = None
    probe_fd: int | None = None
    try:
        for _ in range(8):
            candidate = f".osb-probe-{secrets.token_hex(8)}{create_suffix}"
            try:
                if dir_fd is not None and _SUPPORTS_DIR_FD:
                    probe_fd = os.open(candidate, create_flags, 0o600, dir_fd=dir_fd)
                else:
                    probe_fd = os.open(dest_dir / candidate, create_flags, 0o600)
                probe_name = candidate
                break
            except FileExistsError:
                continue
        else:
            return os.name == "nt"

        created_st = os.fstat(probe_fd)
        os.close(probe_fd)
        probe_fd = None

        alt_name = lookup_transform(probe_name)
        if alt_name == probe_name:
            return False
        try:
            if dir_fd is not None and _SUPPORTS_DIR_FD:
                alt_st = os.stat(alt_name, dir_fd=dir_fd, follow_symlinks=False)
            else:
                alt_st = os.lstat(dest_dir / alt_name)
        except FileNotFoundError:
            return False

        return os.path.samestat(created_st, alt_st)
    except OSError:
        return os.name == "nt"
    finally:
        if probe_fd is not None:
            try:
                os.close(probe_fd)
            except OSError:
                pass
        if probe_name is not None:
            try:
                if dir_fd is not None and _SUPPORTS_DIR_FD:
                    os.unlink(probe_name, dir_fd=dir_fd)
                else:
                    os.unlink(dest_dir / probe_name)
            except OSError:
                pass


def _is_directory_case_insensitive(dest_dir: Path, dir_fd: int | None) -> bool:
    """Return True if ``dest_dir`` resolves ASCII case-variant filenames to the same inode."""
    return _probe_directory_name_alias(
        dest_dir,
        dir_fd,
        create_suffix="a",
        lookup_transform=lambda s: s.upper(),
    )


def _is_directory_norm_insensitive(dest_dir: Path, dir_fd: int | None) -> bool:
    """Return True if ``dest_dir`` resolves NFC and NFD filenames to the same inode."""
    return _probe_directory_name_alias(
        dest_dir,
        dir_fd,
        create_suffix="\u00e9",
        lookup_transform=lambda s: unicodedata.normalize("NFD", s),
    )


def _is_directory_trailing_dot_space_insensitive(
    dest_dir: Path, dir_fd: int | None
) -> bool:
    """Return True if ``dest_dir`` aliases trailing dots/spaces on entry names (Win32)."""
    return _probe_directory_name_alias(
        dest_dir,
        dir_fd,
        create_suffix="",
        lookup_transform=lambda s: f"{s}.",
    )


def _validate_no_download_sibling_collisions(
    entries_with_names: list[tuple[Any, str]],
    *,
    root_dir_fd: int | None,
    dest_root: Path,
    rel_parts: tuple[str, ...],
    local_root_display: str,
) -> None:
    """Reject colliding sibling download destinations before creating or overwriting local entries."""
    materialized = [
        (entry, name)
        for entry, name in entries_with_names
        if entry.entry_type in ("directory", "file", None)
    ]
    if len(materialized) < 2:
        return

    seen_exact: dict[str, str] = {}
    folded_groups: dict[str, list[tuple[Any, str]]] = {}
    for entry, name in materialized:
        prev_exact = seen_exact.get(name)
        if prev_exact is not None:
            raise click.ClickException(
                f"Duplicate remote entry '{entry.path}' collides with '{prev_exact}' under '{local_root_display}'."
            )
        seen_exact[name] = entry.path
        folded_key = unicodedata.normalize("NFC", name).rstrip(". ").casefold()
        folded_groups.setdefault(folded_key, []).append((entry, name))

    candidate_groups = [grp for grp in folded_groups.values() if len(grp) > 1]
    if not candidate_groups:
        return

    local_dir_fd: int | None = None
    local_dir_path = dest_root
    try:
        if root_dir_fd is not None and _SUPPORTS_DIR_FD:
            local_dir_fd = (
                os.dup(root_dir_fd)
                if not rel_parts
                else _open_rel_dir_fd(root_dir_fd, rel_parts, local_root_display)
            )
        elif rel_parts:
            local_dir_path = _resolve_confined_destination(
                dest_root, rel_parts, local_root_display
            )

        case_insensitive: bool | None = None
        norm_insensitive: bool | None = None
        trailing_insensitive: bool | None = None

        for grp in candidate_groups:
            for idx, (first_entry, first_name) in enumerate(grp):
                first_nfc = unicodedata.normalize("NFC", first_name)
                first_stripped = first_nfc.rstrip(". ")
                for other_entry, other_name in grp[idx + 1 :]:
                    other_nfc = unicodedata.normalize("NFC", other_name)
                    other_stripped = other_nfc.rstrip(". ")
                    if first_nfc == other_nfc and first_name != other_name:
                        if norm_insensitive is None:
                            norm_insensitive = _is_directory_norm_insensitive(
                                local_dir_path, local_dir_fd
                            )
                        if norm_insensitive:
                            raise click.ClickException(
                                f"Colliding remote paths '{first_entry.path}' and '{other_entry.path}' "
                                f"map to the same Unicode-normalized local destination under '{local_root_display}'."
                            )
                    elif first_nfc != other_nfc and first_nfc.casefold() == other_nfc.casefold():
                        if case_insensitive is None:
                            case_insensitive = _is_directory_case_insensitive(
                                local_dir_path, local_dir_fd
                            )
                        if case_insensitive:
                            raise click.ClickException(
                                f"Case-colliding remote paths '{first_entry.path}' and '{other_entry.path}' "
                                f"map to the same local destination under '{local_root_display}'."
                            )
                    elif first_stripped == other_stripped:
                        if trailing_insensitive is None:
                            trailing_insensitive = (
                                _is_directory_trailing_dot_space_insensitive(
                                    local_dir_path, local_dir_fd
                                )
                            )
                        if trailing_insensitive:
                            raise click.ClickException(
                                f"Colliding remote paths '{first_entry.path}' and '{other_entry.path}' "
                                f"map to the same Win32 destination under '{local_root_display}'."
                            )
                    elif first_stripped.casefold() == other_stripped.casefold():
                        if case_insensitive is None:
                            case_insensitive = _is_directory_case_insensitive(
                                local_dir_path, local_dir_fd
                            )
                        if case_insensitive:
                            if trailing_insensitive is None:
                                trailing_insensitive = (
                                    _is_directory_trailing_dot_space_insensitive(
                                        local_dir_path, local_dir_fd
                                    )
                                )
                            if trailing_insensitive:
                                raise click.ClickException(
                                    f"Colliding remote paths '{first_entry.path}' and '{other_entry.path}' "
                                    f"map to the same Win32 destination under '{local_root_display}'."
                                )
    finally:
        if local_dir_fd is not None:
            os.close(local_dir_fd)


def _ensure_confined_subdir_fd(
    root_dir_fd: int,
    rel_parts: tuple[str, ...],
    local_root_display: str,
    *,
    remote_entry_path: str,
    written_dir_inodes: dict[tuple[int, int], str],
    written_file_inodes: dict[tuple[int, int], str],
) -> None:
    """Create leaf directory ``rel_parts`` inside ``root_dir_fd`` without symlink races."""
    parent_fd = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], local_root_display)
    leaf = rel_parts[-1]
    try:
        try:
            st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
        except FileNotFoundError:
            os.mkdir(leaf, 0o777, dir_fd=parent_fd)
            st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)

        if stat.S_ISLNK(st.st_mode):
            raise click.ClickException(
                f"Refusing to traverse or overwrite symbolic link '{'/'.join(rel_parts)}' inside '{local_root_display}'."
            )
        inode_id = (st.st_dev, st.st_ino)
        if inode_id in written_file_inodes:
            raise click.ClickException(
                f"Case-colliding remote paths '{written_file_inodes[inode_id]}' and '{remote_entry_path}' "
                f"map to the same local destination inside '{local_root_display}'."
            )
        if not stat.S_ISDIR(st.st_mode):
            raise click.ClickException(
                f"Cannot create directory '{'/'.join(rel_parts)}' inside '{local_root_display}': path exists and is not a directory."
            )
        prev_dir = written_dir_inodes.get(inode_id)
        if prev_dir is not None and prev_dir != remote_entry_path:
            raise click.ClickException(
                f"Case-colliding remote directories '{prev_dir}' and '{remote_entry_path}' "
                f"map to the same local directory inside '{local_root_display}'."
            )
        written_dir_inodes[inode_id] = remote_entry_path
    except OSError as exc:
        raise click.ClickException(
            f"Cannot create directory '{'/'.join(rel_parts)}' inside '{local_root_display}': {exc}"
        ) from exc
    finally:
        os.close(parent_fd)


def _stage_and_replace_file_fd(
    sandbox: Any,
    remote_entry_path: str,
    root_dir_fd: int,
    rel_parts: tuple[str, ...],
    local_root_display: str,
    *,
    written_dir_inodes: dict[tuple[int, int], str],
    written_file_inodes: dict[tuple[int, int], str],
) -> None:
    """Stage and atomically replace a regular file using a pinned ``dir_fd``."""
    parent_fd = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], local_root_display)
    leaf = rel_parts[-1]
    stage_name: str | None = None
    try:
        existing_mode: int | None = None
        try:
            file_st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
        except FileNotFoundError:
            file_st = None

        if file_st is not None:
            existing_inode = (file_st.st_dev, file_st.st_ino)
            prev_remote = written_file_inodes.get(existing_inode) or written_dir_inodes.get(
                existing_inode
            )
            if prev_remote is not None and prev_remote != remote_entry_path:
                raise click.ClickException(
                    f"Case-colliding remote paths '{prev_remote}' and '{remote_entry_path}' "
                    f"map to the same local destination inside '{local_root_display}'."
                )
            if stat.S_ISLNK(file_st.st_mode):
                raise click.ClickException(
                    f"Refusing to overwrite symbolic link '{'/'.join(rel_parts)}' inside '{local_root_display}'."
                )
            if stat.S_ISDIR(file_st.st_mode):
                raise click.ClickException(
                    f"Cannot overwrite directory '{'/'.join(rel_parts)}' with file '{remote_entry_path}'."
                )
            if not stat.S_ISREG(file_st.st_mode):
                raise click.ClickException(
                    f"Refusing to overwrite special file '{'/'.join(rel_parts)}' inside '{local_root_display}'."
                )
            existing_mode = file_st.st_mode
            check_fd = os.open(
                leaf,
                os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0),
                dir_fd=parent_fd,
            )
            os.close(check_fd)

        stage_flags = (
            os.O_WRONLY
            | os.O_CREAT
            | os.O_EXCL
            | getattr(os, "O_BINARY", 0)
            | getattr(os, "O_NOFOLLOW", 0)
        )
        for _ in range(8):
            candidate_name = f".osb-download-{secrets.token_hex(8)}.tmp"
            try:
                stage_fd = os.open(candidate_name, stage_flags, 0o600, dir_fd=parent_fd)
                stage_name = candidate_name
                break
            except FileExistsError:
                continue
        else:
            raise click.ClickException(
                f"Failed to allocate staging file in '{local_root_display}'."
            )

        try:
            if existing_mode is not None and hasattr(os, "fchmod"):
                os.fchmod(stage_fd, existing_mode & 0o777)
            elif hasattr(os, "fchmod"):
                # Respect current process umask for newly created regular files.
                umask = os.umask(0o077)
                os.umask(umask)
                os.fchmod(stage_fd, 0o666 & ~umask)
            out_file = os.fdopen(stage_fd, "wb")
        except BaseException:
            os.close(stage_fd)
            raise

        with out_file as out:
            _stream_remote_file(sandbox, remote_entry_path, out)
            staged_st = os.fstat(out.fileno())

        try:
            pre_st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
        except FileNotFoundError:
            pre_st = None
        if pre_st is not None:
            pre_inode = (pre_st.st_dev, pre_st.st_ino)
            prev_remote = written_file_inodes.get(pre_inode) or written_dir_inodes.get(
                pre_inode
            )
            if prev_remote is not None and prev_remote != remote_entry_path:
                raise click.ClickException(
                    f"Case-colliding remote paths '{prev_remote}' and '{remote_entry_path}' "
                    f"map to the same local destination inside '{local_root_display}'."
                )
            if stat.S_ISLNK(pre_st.st_mode) or stat.S_ISDIR(pre_st.st_mode):
                raise click.ClickException(
                    f"Unsafe local target '{'/'.join(rel_parts)}' detected before replace."
                )

        os.rename(stage_name, leaf, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
        stage_name = None
        written_file_inodes[(staged_st.st_dev, staged_st.st_ino)] = remote_entry_path
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise click.ClickException(
                f"Refusing to traverse or overwrite symbolic link '{'/'.join(rel_parts)}' inside '{local_root_display}'."
            ) from exc
        raise
    finally:
        if stage_name is not None:
            try:
                os.unlink(stage_name, dir_fd=parent_fd)
            except OSError:
                pass
        os.close(parent_fd)


def _download_single_file(sandbox: Any, remote_path: str, local_path: str) -> bool:
    """Download a single file atomically. Returns True if success message should be shown."""
    from opensandbox.exceptions import SandboxException

    destination = Path(local_path)
    try:
        destination_stat = destination.stat()
    except FileNotFoundError:
        destination_stat = None
    destination_mode = destination_stat.st_mode if destination_stat is not None else None

    if destination_mode is not None and stat.S_ISDIR(destination_mode):
        raise click.ClickException(
            f"Local destination '{local_path}' is a directory. Specify a file path or pass -r / --recursive to download directories."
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

    try:
        if destination_is_stdout or (
            destination_mode is not None and not stat.S_ISREG(destination_mode)
        ):
            destination.parent.mkdir(parents=True, exist_ok=True)
            # Special files stream directly and are never replaced; dup stdout
            # to preserve its offset/append mode.
            stream = (
                os.fdopen(os.dup(sys.stdout.fileno()), "wb")
                if destination_is_stdout
                else destination.open("wb")
            )
            with stream as out:
                _stream_remote_file(sandbox, remote_path, out)
        else:
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination = destination.resolve()
            if destination_mode is not None:
                # Check write permission without truncating the existing file.
                os.close(os.open(destination, os.O_WRONLY))

            with TemporaryDirectory(prefix=".osb-download-", dir=destination.parent) as temp_dir:
                staged = Path(temp_dir) / "download"
                with staged.open("wb") as out:
                    _stream_remote_file(sandbox, remote_path, out)
                if destination_mode is not None:
                    staged.chmod(destination_mode & 0o777)
                staged.replace(destination)
    except SandboxException as exc:
        if _is_remote_directory_error(exc):
            raise click.ClickException(
                f"Remote path '{remote_path}' is a directory. Pass -r / --recursive to download directories."
            ) from exc
        raise

    return not destination_is_stdout


def _download_recursive(sandbox: Any, remote_path: str, local_path: str) -> bool:
    """Recursively download a remote directory into ``local_path`` safely."""
    if not remote_path.strip():
        raise click.ClickException("Remote path cannot be empty.")

    dest_input = Path(local_path)
    try:
        dest_lstat = os.lstat(dest_input)
    except FileNotFoundError:
        dest_lstat = None

    if dest_lstat is not None and stat.S_ISLNK(dest_lstat.st_mode):
        raise click.ClickException(
            f"Local destination '{local_path}' is a symbolic link; refusing recursive download."
        )

    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo

    info_map = sandbox.files.get_file_info([remote_path])
    root_info: EntryInfo | None = None
    if isinstance(info_map, dict):
        candidate = info_map.get(remote_path)
        if candidate is None and len(info_map) == 1:
            candidate = next(iter(info_map.values()))
        if isinstance(candidate, EntryInfo):
            root_info = candidate

    if root_info is not None:
        if root_info.entry_type == "file":
            return _download_single_file(sandbox, remote_path, local_path)
        if root_info.entry_type is not None and root_info.entry_type != "directory":
            raise click.ClickException(
                f"Remote path '{remote_path}' is a {root_info.entry_type}; refusing recursive download."
            )
        remote_root = root_info.path or remote_path
        if root_info.path:
            _reject_execd_env_expansion(root_info.path, remote_path)
    else:
        remote_root = remote_path

    try:
        root_entries = sandbox.files.list_directory(
            DirectoryListEntry(path=remote_root, depth=1)
        )
    except SandboxException as exc:
        if "not a directory" in str(exc).lower():
            return _download_single_file(sandbox, remote_path, local_path)
        raise

    if dest_lstat is not None and not stat.S_ISDIR(dest_lstat.st_mode):
        raise click.ClickException(
            f"Local destination '{local_path}' exists and is not a directory."
        )

    if dest_lstat is None:
        dest_input.parent.mkdir(parents=True, exist_ok=True)
        os.mkdir(dest_input)

    root_dir_fd: int | None = None
    if _SUPPORTS_DIR_FD:
        dir_flags = (
            os.O_RDONLY
            | getattr(os, "O_DIRECTORY", 0)
            | getattr(os, "O_NOFOLLOW", 0)
        )
        try:
            root_dir_fd = os.open(dest_input, dir_flags)
            if not stat.S_ISDIR(os.fstat(root_dir_fd).st_mode):
                os.close(root_dir_fd)
                raise click.ClickException(
                    f"Local destination '{local_path}' is not a safe directory."
                )
        except OSError as exc:
            if root_dir_fd is not None:
                os.close(root_dir_fd)
            raise click.ClickException(
                f"Local destination '{local_path}' is not a safe directory: {exc}"
            ) from exc
    else:
        verified_root_lstat = os.lstat(dest_input)
        if stat.S_ISLNK(verified_root_lstat.st_mode) or not stat.S_ISDIR(
            verified_root_lstat.st_mode
        ):
            raise click.ClickException(
                f"Local destination '{local_path}' is not a safe directory."
            )

    dest_root = dest_input.resolve(strict=True)

    try:
        visited_remote_dirs: set[str] = {remote_root}
        written_dir_inodes: dict[tuple[int, int], str] = {}
        written_file_inodes: dict[tuple[int, int], str] = {}
        stack: list[tuple[str, tuple[str, ...], list[EntryInfo] | None]] = [
            (remote_root, (), root_entries)
        ]

        while stack:
            curr_remote, rel_parts, preloaded = stack.pop()
            entries = (
                preloaded
                if preloaded is not None
                else sandbox.files.list_directory(
                    DirectoryListEntry(path=curr_remote, depth=1)
                )
            )
            sorted_entries = sorted(entries, key=lambda e: e.path)
            entries_with_names = [
                (entry, _extract_direct_child_name(curr_remote, entry.path))
                for entry in sorted_entries
            ]
            _validate_no_download_sibling_collisions(
                entries_with_names,
                root_dir_fd=root_dir_fd,
                dest_root=dest_root,
                rel_parts=rel_parts,
                local_root_display=local_path,
            )

            subdirs_to_push: list[
                tuple[str, tuple[str, ...], list[EntryInfo] | None]
            ] = []

            for entry, child_name in entries_with_names:
                child_rel = (*rel_parts, child_name)
                etype = entry.entry_type

                if etype == "directory":
                    if entry.path in visited_remote_dirs:
                        raise click.ClickException(
                            f"Remote directory cycle detected at '{entry.path}'."
                        )
                    visited_remote_dirs.add(entry.path)
                    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                        _ensure_confined_subdir_fd(
                            root_dir_fd,
                            child_rel,
                            local_path,
                            remote_entry_path=entry.path,
                            written_dir_inodes=written_dir_inodes,
                            written_file_inodes=written_file_inodes,
                        )
                    else:
                        target_local = _resolve_confined_destination(
                            dest_root, child_rel, local_path
                        )
                        try:
                            sub_st = os.lstat(target_local)
                        except FileNotFoundError:
                            os.mkdir(target_local)
                            sub_st = os.lstat(target_local)
                        else:
                            if stat.S_ISLNK(sub_st.st_mode) or not stat.S_ISDIR(
                                sub_st.st_mode
                            ):
                                raise click.ClickException(
                                    f"Cannot create directory '{target_local}': path exists and is not a directory."
                                )
                        sub_inode = (sub_st.st_dev, sub_st.st_ino)
                        if sub_inode != (0, 0):
                            prev_entry = written_dir_inodes.get(
                                sub_inode
                            ) or written_file_inodes.get(sub_inode)
                            if prev_entry is not None and prev_entry != entry.path:
                                raise click.ClickException(
                                    f"Case-colliding remote paths '{prev_entry}' and '{entry.path}' "
                                    f"map to the same local destination under '{local_path}'."
                                )
                            written_dir_inodes[sub_inode] = entry.path
                    subdirs_to_push.append((entry.path, child_rel, None))
                elif etype in ("file", None):
                    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                        _stage_and_replace_file_fd(
                            sandbox,
                            entry.path,
                            root_dir_fd,
                            child_rel,
                            local_path,
                            written_dir_inodes=written_dir_inodes,
                            written_file_inodes=written_file_inodes,
                        )
                    else:
                        target_local = _resolve_confined_destination(
                            dest_root, child_rel, local_path
                        )
                        existing_mode: int | None = None
                        try:
                            file_st = os.lstat(target_local)
                        except FileNotFoundError:
                            file_st = None
                        if file_st is not None:
                            file_inode = (file_st.st_dev, file_st.st_ino)
                            if file_inode != (0, 0):
                                prev_entry = written_file_inodes.get(
                                    file_inode
                                ) or written_dir_inodes.get(file_inode)
                                if prev_entry is not None and prev_entry != entry.path:
                                    raise click.ClickException(
                                        f"Case-colliding remote paths '{prev_entry}' and '{entry.path}' "
                                        f"map to the same local destination under '{local_path}'."
                                    )
                            if stat.S_ISLNK(file_st.st_mode):
                                raise click.ClickException(
                                    f"Refusing to overwrite symbolic link '{target_local}'."
                                )
                            if stat.S_ISDIR(file_st.st_mode):
                                raise click.ClickException(
                                    f"Cannot overwrite directory '{target_local}' with file '{entry.path}'."
                                )
                            if not stat.S_ISREG(file_st.st_mode):
                                raise click.ClickException(
                                    f"Refusing to overwrite special file '{target_local}'."
                                )
                            existing_mode = file_st.st_mode
                            os.close(
                                os.open(
                                    target_local,
                                    os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0),
                                )
                            )
                        with TemporaryDirectory(
                            prefix=".osb-download-", dir=target_local.parent
                        ) as temp_dir:
                            staged = Path(temp_dir) / "download"
                            with staged.open("wb") as out:
                                _stream_remote_file(sandbox, entry.path, out)
                            if existing_mode is not None:
                                staged.chmod(existing_mode & 0o777)
                            staged.replace(target_local)
                        final_st = os.lstat(target_local)
                        final_inode = (final_st.st_dev, final_st.st_ino)
                        if final_inode != (0, 0):
                            written_file_inodes[final_inode] = entry.path
                else:
                    click.echo(
                        f"Warning: skipping {etype} entry '{entry.path}'.", err=True
                    )

            stack.extend(reversed(subdirs_to_push))
    finally:
        if root_dir_fd is not None:
            os.close(root_dir_fd)

    return True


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
@output_option("raw", help_text="Output format: raw.")
@click.pass_obj
@handle_errors
def file_cat(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    encoding: str,
    output_format: str | None,
) -> None:
    """Read a file from the sandbox."""
    prepare_output(obj, output_format, allowed=("raw",), fallback="raw")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        content = sandbox.files.read_file(path, encoding=encoding)
        click.echo(content, nl=False)
    finally:
        sandbox.close()


@file_group.command("ls")
@click.argument("sandbox_id")
@click.argument("path", default=".")
@click.option(
    "--depth",
    "-d",
    type=click.IntRange(min=0),
    default=None,
    help="Maximum child directory depth to list.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_ls(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    depth: int | None,
    output_format: str | None,
) -> None:
    """List directory contents in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    if not path.strip():
        raise click.BadParameter("Path cannot be empty.", param_hint="'path'")
    from opensandbox.models.filesystem import DirectoryListEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        entries = sandbox.files.list_directory(DirectoryListEntry(path=path, depth=depth))
        if not entries:
            if obj.output.fmt in ("json", "yaml"):
                obj.output.print_models([], columns=[])
            else:
                obj.output.info("Directory is empty.")
            return
        if obj.output.fmt in ("json", "yaml"):
            obj.output.print_models(
                entries,
                columns=["path", "entry_type", "size", "mode", "owner", "modified_at"],
            )
        else:
            obj.output.print_models(
                entries,
                columns=["path", "entry_type", "size", "mode", "owner"],
                title="Directory Listing",
            )
    finally:
        sandbox.close()


@file_group.command("write")
@click.argument("sandbox_id")
@click.argument("path")
@click.option("--content", "-c", default=None, help="Content to write. Reads from stdin if not provided.")
@click.option("--encoding", default="utf-8", help="File encoding.")
@click.option("--mode", default=None, help="File permission mode (e.g. 0644).")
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
    mode: str | None,
    owner: str | None,
    group: str | None,
    output_format: str | None,
) -> None:
    """Write content to a file in the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    file_content = content
    if file_content is None:
        if sys.stdin.isatty():
            click.echo("Reading from stdin (Ctrl+D to finish):", err=True)
        file_content = sys.stdin.read()

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        kwargs: dict = {"encoding": encoding}
        if mode is not None:
            kwargs["mode"] = _parse_permission_mode(mode)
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
@click.argument("local_path", type=click.Path(exists=True))
@click.argument("remote_path")
@click.option(
    "-r",
    "--recursive",
    is_flag=True,
    default=False,
    help="Upload directories recursively.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_upload(
    obj: ClientContext,
    sandbox_id: str,
    local_path: str,
    remote_path: str,
    recursive: bool,
    output_format: str | None,
) -> None:
    """Upload a local file or directory to the sandbox."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    source = Path(local_path)
    if not recursive and source.is_dir():
        if source.is_symlink():
            raise click.ClickException(
                f"Local path '{local_path}' is a symbolic link to a directory; pass the target directory path with -r / --recursive."
            )
        raise click.ClickException(
            f"Local path '{local_path}' is a directory. Pass -r / --recursive to upload directories."
        )

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        if recursive:
            _upload_recursive(sandbox, source, local_path, remote_path)
        else:
            with source.open("rb") as data:
                sandbox.files.write_file(remote_path, data)
        obj.output.success(f"Uploaded: {local_path} → {remote_path}")
    finally:
        sandbox.close()


@file_group.command("download")
@click.argument("sandbox_id")
@click.argument("remote_path")
@click.argument("local_path", type=click.Path(readable=False))
@click.option(
    "-r",
    "--recursive",
    is_flag=True,
    default=False,
    help="Download directories recursively.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_download(
    obj: ClientContext,
    sandbox_id: str,
    remote_path: str,
    local_path: str,
    recursive: bool,
    output_format: str | None,
) -> None:
    """Download a file or directory to the host; regular files are replaced only on success."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        if recursive:
            emit_success = _download_recursive(sandbox, remote_path, local_path)
        else:
            emit_success = _download_single_file(sandbox, remote_path, local_path)
        if emit_success:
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
@click.option("--mode", default=None, help="Directory permission mode.")
@click.option("--owner", default=None, help="Directory owner.")
@click.option("--group", default=None, help="Directory group.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_mkdir(
    obj: ClientContext,
    sandbox_id: str,
    paths: tuple[str, ...],
    mode: str | None,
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
                kwargs["mode"] = _parse_permission_mode(mode)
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
        if not results:
            if obj.output.fmt in ("json", "yaml"):
                obj.output.print_models([], columns=[])
            else:
                obj.output.info("No files found.")
            return
        if obj.output.fmt in ("json", "yaml"):
            obj.output.print_models(results, columns=["path", "size", "mode", "owner", "modified_at"])
        else:
            obj.output.print_models(results, columns=["path", "size", "owner"], title="Search Results")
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
@click.option("--mode", required=True, help="Permission mode (e.g. 0755).")
@click.option("--owner", default=None, help="File owner.")
@click.option("--group", default=None, help="File group.")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def file_chmod(
    obj: ClientContext,
    sandbox_id: str,
    path: str,
    mode: str,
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
                    mode=_parse_permission_mode(mode),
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
    """Replace content in a file."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    from opensandbox.models.filesystem import ContentReplaceEntry

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.files.replace_contents(
            [ContentReplaceEntry(path=path, old_content=old, new_content=new)]
        )
        obj.output.success(f"Replaced in: {path}")
    finally:
        sandbox.close()
