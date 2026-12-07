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
_WINDOWS_DRIVE_REL_RE = re.compile(r"^[A-Za-z]:(?:$|[^\\/])")
_WIN32_RESERVED_DEVICE_RE = re.compile(
    r"^(?:CON|PRN|AUX|NUL|COM[1-9\u00b9\u00b2\u00b3]|LPT[1-9\u00b9\u00b2\u00b3])$",
    re.IGNORECASE,
)
_WIN32_INVALID_CHARS = frozenset('<>:"|?*')
_EXECD_ENV_VAR_RE = re.compile(r"\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*")
_SUPPORTS_DIR_FD = os.name != "nt" and all(
    fn in os.supports_dir_fd for fn in (os.open, os.stat, os.mkdir, os.rename, os.unlink)
)


def _is_windows_remote_path(path: str) -> bool:
    return bool(_WINDOWS_DRIVE_RE.match(path) or path.startswith("\\\\"))


def _join_remote_child(parent_remote: str, child_name: str) -> str:
    if _is_windows_remote_path(parent_remote) and not ("/" in parent_remote and "\\" not in parent_remote):
        return ntpath.join(parent_remote, child_name)
    return posixpath.join(parent_remote, child_name)


def _normalize_remote_root(remote_path: str) -> str:
    if _is_windows_remote_path(remote_path):
        if re.fullmatch(r"[A-Za-z]:[\\/]+", remote_path):
            return remote_path[:2] + ("\\" if "\\" in remote_path else "/")
        return remote_path.rstrip("\\/")
    return remote_path.rstrip("/") or "/"


def _parse_permission_mode(mode: str) -> int:
    """Parse a permission mode string like 644 or 755."""
    try:
        return int(mode)
    except ValueError as exc:
        raise click.BadParameter(f"Invalid permission mode '{mode}'. Use a permission value like 644 or 755.") from exc


def _stream_remote_file(sandbox: Any, remote_path: str, out: IO[bytes]) -> None:
    stream = sandbox.files.read_bytes_stream(remote_path)
    close = getattr(stream, "close", None)
    try:
        for chunk in stream:
            out.write(chunk)
    finally:
        if callable(close):
            close()


def _is_remote_directory_error(exc: Exception) -> bool:
    return "is a directory" in str(exc).lower()


def _is_remote_not_found_error(exc: Exception) -> bool:
    msg = str(exc).lower()
    return getattr(exc, "status_code", None) == 404 or "not found" in msg or "no such file" in msg


def _reject_execd_env_expansion(name_or_path: str, display_path: str) -> None:
    if (match := _EXECD_ENV_VAR_RE.search(name_or_path)) is not None:
        raise click.ClickException(
            f"Cannot transfer '{display_path}' recursively: '{match.group(0)}' would undergo environment variable expansion on the sandbox file API."
        )


def _validate_upload_child_name(name: str, parent_display: str) -> None:
    if not name or name in (".", ".."):
        raise click.ClickException(f"Unsafe local entry name '{name}' in '{parent_display}'.")
    if "/" in name or "\\" in name or "\x00" in name:
        raise click.ClickException(
            f"Unsafe local entry name '{name}' in '{parent_display}': path separators are not allowed in recursive transfers."
        )
    win_part = PureWindowsPath(name)
    if win_part.drive or win_part.root or PurePosixPath(name).parts != (name,):
        raise click.ClickException(f"Unsafe local entry name '{name}' in '{parent_display}'.")
    _reject_execd_env_expansion(name, f"{parent_display}/{name}")


def _open_rel_dir_fd(root_dir_fd: int, rel_parts: tuple[str, ...], root_display: str) -> int:
    cur_fd = os.dup(root_dir_fd)
    dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        for part in rel_parts:
            next_fd = os.open(part, dir_flags, dir_fd=cur_fd)
            os.close(cur_fd)
            cur_fd = next_fd
            if not stat.S_ISDIR(os.fstat(cur_fd).st_mode):
                raise click.ClickException(f"Expected directory along '{'/'.join(rel_parts)}' under '{root_display}'.")
        return cur_fd
    except click.ClickException:
        os.close(cur_fd)
        raise
    except OSError as exc:
        os.close(cur_fd)
        raise click.ClickException(f"Unsafe or inaccessible directory '{'/'.join(rel_parts)}' under '{root_display}': {exc}") from exc


def _open_rel_regular_file(
    root_dir_fd: int | None, resolved_root: Path, rel_parts: tuple[str, ...], root_display: str
) -> IO[bytes]:
    file_flags = os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
        if not rel_parts:
            raise click.ClickException(f"Invalid empty relative file path under '{root_display}'.")
        parent_fd = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], root_display)
        try:
            fd = os.open(rel_parts[-1], file_flags, dir_fd=parent_fd)
        except OSError as exc:
            raise click.ClickException(f"Cannot open local file '{'/'.join(rel_parts)}' under '{root_display}': {exc}") from exc
        finally:
            os.close(parent_fd)
    else:
        candidate = resolved_root.joinpath(*rel_parts)
        try:
            resolved_file = candidate.resolve(strict=True)
        except OSError as exc:
            raise click.ClickException(f"Cannot access local file '{candidate}': {exc}") from exc
        if resolved_file != resolved_root and not resolved_file.is_relative_to(resolved_root):
            raise click.ClickException(f"Refusing to upload '{candidate}': target resolves outside '{root_display}'.")
        fd = os.open(resolved_file, file_flags)
        # Best-effort (no dir_fd/O_NOFOLLOW): the opened file must still be the checked path.
        try:
            pre_st, opened_st = os.lstat(resolved_file), os.fstat(fd)
            if (
                stat.S_ISLNK(pre_st.st_mode)
                or (pre_st.st_dev, pre_st.st_ino) != (opened_st.st_dev, opened_st.st_ino)
                or not candidate.resolve(strict=True).is_relative_to(resolved_root)
            ):
                raise click.ClickException(f"Local file '{candidate}' changed during open; refusing to upload.")
        except BaseException:
            os.close(fd)
            raise
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise click.ClickException(f"Unsupported non-regular file '{'/'.join(rel_parts)}' under '{root_display}'.")
        return os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise


def _split_windows_remote_components(path: str) -> tuple[str, bool, list[str]]:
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


def _check_win32_component(comp: str) -> str | None:
    if comp in ("", ".", ".."):
        return None
    stripped = comp.rstrip(". ")
    if not stripped:
        return f"component '{comp}' consists only of dots or spaces which Win32 strips"
    if stripped != comp:
        return f"component '{comp}' has trailing dots or spaces that alias to the same Win32 path '{stripped}'"
    if any(ord(ch) < 32 or ch in _WIN32_INVALID_CHARS for ch in comp):
        return f"component '{comp}' contains invalid Win32 or alternate-data-stream characters"
    stem = comp.split(".", 1)[0].rstrip(" ")
    if _WIN32_RESERVED_DEVICE_RE.match(stem):
        return f"component '{comp}' uses reserved Win32 device name '{stem}'"
    return None


def _find_invalid_windows_component(path: str) -> str | None:
    _, _, comps = _split_windows_remote_components(path)
    for comp in comps:
        if (reason := _check_win32_component(comp)) is not None:
            return reason
    return None


def _canonicalize_windows_remote_path_key(path: str) -> str:
    prefix, leading_sep, raw_comps = _split_windows_remote_components(path)
    canon = [c if c in (".", "..") else (c.rstrip(". ") or c) for c in raw_comps]
    if leading_sep:
        joined = f"{prefix}\\" + "\\".join(canon) if canon else (prefix if prefix.startswith("\\\\") else f"{prefix}\\")
    elif prefix:
        joined = f"{prefix}" + "\\".join(canon)
    else:
        joined = "\\".join(canon) if canon else "."
    return joined.casefold()


def _has_windows_upload_collision(planned_dirs: list[str], planned_files: list[str]) -> bool:
    seen: set[str] = set()
    for path in (*planned_dirs, *planned_files):
        if _find_invalid_windows_component(path) is not None:
            return True
        key = _canonicalize_windows_remote_path_key(path)
        if key in seen:
            return True
        seen.add(key)
    return False


def _validate_no_upload_target_collisions(
    planned_dirs: list[str], planned_files: list[str], *, case_insensitive: bool, remote_display: str
) -> None:
    seen: dict[str, tuple[str, str]] = {}
    for kind, path in (*(("directory", d) for d in planned_dirs), *(("file", f) for f in planned_files)):
        if case_insensitive:
            key = _canonicalize_windows_remote_path_key(path)
        else:
            key = path
        if (prev := seen.get(key)) is not None:
            prev_kind, prev_path = prev
            if case_insensitive:
                if unicodedata.normalize("NFC", prev_path.replace("/", "\\")).casefold() == unicodedata.normalize("NFC", path.replace("/", "\\")).casefold():
                    raise click.ClickException(f"Case-colliding remote upload destinations '{prev_path}' ({prev_kind}) and '{path}' ({kind}) cannot both be uploaded to case-insensitive destination '{remote_display}'.")
                raise click.ClickException(f"Colliding Windows remote upload destinations '{prev_path}' ({prev_kind}) and '{path}' ({kind}) alias to the same Win32 path under '{remote_display}'.")
            raise click.ClickException(f"Duplicate remote upload destination '{path}' under '{remote_display}'.")
        if case_insensitive and (bad_reason := _find_invalid_windows_component(path)) is not None:
            raise click.ClickException(f"Invalid Windows remote upload destination '{path}' under '{remote_display}': {bad_reason}.")
        seen[key] = (kind, path)


def _probe_remote_is_windows(sandbox: Any) -> tuple[bool, bool]:
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import EntryInfo

    try:
        cwd_map = sandbox.files.get_file_info(["."])
    except SandboxException:
        return False, False
    if isinstance(cwd_map, dict) and cwd_map:
        cwd_info = cwd_map.get(".") or next(iter(cwd_map.values()))
        if isinstance(cwd_info, EntryInfo) and cwd_info.path:
            return _is_windows_remote_path(cwd_info.path), True
    return False, False


def _resolve_drive_relative_remote_root(sandbox: Any, remote_path: str) -> str:
    """Resolve or reject ambiguous bare/drive-relative paths like ``C:`` or ``C:sub`` before planning children."""
    if not _WINDOWS_DRIVE_REL_RE.match(remote_path):
        return remote_path
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import EntryInfo

    drive, suffix = remote_path[:2], remote_path[2:]
    try:
        info_map = sandbox.files.get_file_info([drive])
    except SandboxException as exc:
        if not _is_remote_not_found_error(exc):
            raise
        info_map = None

    cand = (info_map.get(drive) or (next(iter(info_map.values())) if len(info_map) == 1 else None)) if isinstance(info_map, dict) and info_map else None
    drive_info = cand if isinstance(cand, EntryInfo) else None
    if drive_info is not None and drive_info.path:
        if _is_windows_remote_path(drive_info.path):
            if drive_info.entry_type == "symlink":
                raise click.ClickException(f"Remote destination '{remote_path}' resolves through symbolic link '{drive_info.path}'; refusing recursive upload.")
            if drive_info.entry_type not in (None, "directory"):
                raise click.ClickException(f"Remote destination '{remote_path}' resolves to non-directory '{drive_info.path}'.")
            resolved = drive_info.path
            for part in [s for s in re.split(r"[\\/]+", suffix) if s]:
                resolved = _join_remote_child(resolved, part)
            return resolved
        if drive_info.path.startswith("/"):
            return remote_path

    is_win, platform_known = _probe_remote_is_windows(sandbox)
    if platform_known and not is_win:
        return remote_path
    raise click.ClickException(f"Ambiguous Windows drive-relative remote path '{remote_path}'; specify an explicit anchored path such as '{drive}/...' or '{drive}\\...'.")


def _build_remote_prefix_chain(remote_root: str, *, is_win_remote: bool, _allow_clean: bool = True) -> list[str]:
    if remote_root in ("/", ".", "~") or (is_win_remote and remote_root == "\\"):
        return [remote_root]
    if _WINDOWS_DRIVE_RE.match(remote_root):
        if re.fullmatch(r"[A-Za-z]:[\\/]+", remote_root):
            return [remote_root]
        sep = "/" if ("/" in remote_root and "\\" not in remote_root) else "\\"
        base, segments = f"{remote_root[:2]}{sep}", [s for s in re.split(r"[\\/]+", remote_root[2:]) if s]
        raw = [base + sep.join(segments[:i]) for i in range(1, len(segments))] + [remote_root]
    elif remote_root.startswith("\\\\"):
        parts = [s for s in re.split(r"[\\/]+", remote_root.lstrip("\\/")) if s]
        if len(parts) <= 2:
            return [remote_root]
        base, segments = f"\\\\{parts[0]}\\{parts[1]}\\", parts[2:]
        raw = [base + "\\".join(segments[:i]) for i in range(1, len(segments))] + [remote_root]
    elif remote_root.startswith("/") or (is_win_remote and remote_root.startswith("\\")):
        stripped = remote_root.lstrip("\\/" if is_win_remote else "/")
        if not stripped:
            return [remote_root]
        lead = "\\" if (is_win_remote and remote_root.startswith("\\")) else "/"
        segments = [s for s in re.split(r"[\\/]+" if is_win_remote else r"/+", stripped) if s]
        raw = [lead + lead.join(segments[:i]) for i in range(1, len(segments))] + [remote_root]
    else:
        join_sep = "\\" if (is_win_remote and "\\" in remote_root and "/" not in remote_root) else "/"
        segments = [s for s in re.split(r"[\\/]+" if is_win_remote else r"/+", remote_root) if s]
        if len(segments) <= 1:
            return [remote_root]
        raw = [join_sep.join(segments[:i]) for i in range(1, len(segments))] + [remote_root]

    if _allow_clean and ".." in segments:
        cleaned = (ntpath.normpath if is_win_remote else posixpath.normpath)(remote_root)
        if is_win_remote and "/" in remote_root and "\\" not in remote_root:
            cleaned = cleaned.replace("\\", "/")
        if cleaned != remote_root:
            for cp in _build_remote_prefix_chain(cleaned, is_win_remote=is_win_remote, _allow_clean=False):
                if cp not in raw:
                    raw.insert(-1, cp)
    return list(dict.fromkeys(raw))


def _same_trimmed_remote_path(a: str, b: str) -> bool:
    return (a.rstrip("\\/") or a[:1]) == (b.rstrip("\\/") or b[:1])


def _verify_remote_destination_no_symlinks(
    sandbox: Any, remote_root: str, planned_dirs: list[str], planned_files: list[str], *, remote_display: str
) -> None:
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo

    is_win_remote = _is_windows_remote_path(remote_root)
    platform_known = is_win_remote
    if not platform_known and "\\" in remote_root:
        probed_win, probed_known = _probe_remote_is_windows(sandbox)
        if probed_known:
            platform_known, is_win_remote = True, probed_win

    cleaned_root = (ntpath.normpath if is_win_remote else posixpath.normpath)(remote_root)
    if is_win_remote and "/" in remote_root and "\\" not in remote_root:
        cleaned_root = cleaned_root.replace("\\", "/")
    root_aliases = {remote_root, cleaned_root}
    queried_prefixes: set[str] = set()
    queue = _build_remote_prefix_chain(remote_root, is_win_remote=is_win_remote)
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
                is_win_remote = is_win_remote or _is_windows_remote_path(candidate_val.path)

        prefix_info = info_map.get(prefix)
        if prefix_info is None and len(info_map) == 1:
            only_key, only_val = next(iter(info_map.items()))
            if not (only_key == "." and prefix != ".") and (
                prefix in root_aliases or not any(_same_trimmed_remote_path(only_key, r) for r in root_aliases)
            ):
                prefix_info = only_val
        if not isinstance(prefix_info, EntryInfo):
            continue
        if prefix_info.entry_type == "symlink":
            raise click.ClickException(
                f"Remote destination '{remote_root}' is a symbolic link; refusing recursive upload."
                if prefix in root_aliases
                else f"Remote destination '{remote_root}' has symbolic link ancestor '{prefix}'; refusing recursive upload."
            )
        if prefix_info.entry_type not in (None, "directory"):
            raise click.ClickException(
                f"Remote destination '{remote_root}' exists and is not a directory."
                if prefix in root_aliases
                else f"Remote destination '{remote_root}' has non-directory ancestor '{prefix}'."
            )
        if (_EXECD_ENV_VAR_RE.search(prefix) is not None or prefix == "~") and prefix_info.path and prefix_info.path != prefix:
            expanded = _build_remote_prefix_chain(prefix_info.path, is_win_remote=is_win_remote or _is_windows_remote_path(prefix_info.path))
            queue = [ep for ep in expanded if ep not in queried_prefixes] + queue
        if prefix in root_aliases:
            root_info = prefix_info

    has_win_hazard = _has_windows_upload_collision(planned_dirs, planned_files)
    if not platform_known and has_win_hazard:
        probed_win, probed_known = _probe_remote_is_windows(sandbox)
        if probed_known:
            platform_known, is_win_remote = True, is_win_remote or probed_win

    if is_win_remote or (has_win_hazard and not platform_known):
        _validate_no_upload_target_collisions(planned_dirs, planned_files, case_insensitive=True, remote_display=remote_display)
    if root_info is None:
        return

    def _key(p: str) -> str:
        return _canonicalize_windows_remote_path_key(p) if is_win_remote else p

    planned_dir_map, planned_file_keys = {_key(d): d for d in planned_dirs}, {_key(f) for f in planned_files}
    canonical_root = root_info.path or remote_root
    check_stack, visited = [(canonical_root, remote_root)], {_key(canonical_root)}

    while check_stack:
        actual_dir, logical_dir = check_stack.pop()
        entries = sandbox.files.list_directory(DirectoryListEntry(path=actual_dir, depth=1))
        if not isinstance(entries, list):
            continue
        for entry in entries:
            if not isinstance(entry, EntryInfo):
                continue
            try:
                child_name = _extract_direct_child_name(actual_dir, entry.path, allow_env_syntax=True)
            except click.ClickException:
                continue
            child_key = _key(_join_remote_child(logical_dir, child_name))
            in_dirs, in_files = child_key in planned_dir_map, child_key in planned_file_keys
            if not (in_dirs or in_files):
                continue
            if entry.entry_type == "symlink":
                raise click.ClickException(f"Refusing to upload over existing remote symbolic link '{entry.path}'.")
            if in_dirs and entry.entry_type not in ("directory", None):
                raise click.ClickException(f"Cannot create remote directory '{planned_dir_map[child_key]}': non-directory exists at '{entry.path}'.")
            if in_files and entry.entry_type == "directory":
                raise click.ClickException(f"Cannot overwrite remote directory '{entry.path}' with a regular file.")
            actual_key = _key(entry.path)
            if in_dirs and entry.entry_type == "directory" and actual_key not in visited:
                visited.add(actual_key)
                check_stack.append((entry.path, planned_dir_map[child_key]))


def _preflight_remote_write_target(sandbox: Any, dst_remote: str) -> None:
    """Best-effort preflight via the SDK ``files`` facade before each ``write_file`` call.

    Note: ``execd``'s ``uploadFile`` endpoint does not expose an atomic ``O_NOFOLLOW`` wire flag,
    so remote destination checks reject pre-existing symlinks/directories but cannot atomically
    prevent concurrent in-sandbox symlink swaps during upload (matching single-file ``upload``).
    """
    from opensandbox.exceptions import SandboxException
    from opensandbox.models.filesystem import EntryInfo

    try:
        info_map = sandbox.files.get_file_info([dst_remote])
    except SandboxException as exc:
        if _is_remote_not_found_error(exc):
            return
        raise
    if not isinstance(info_map, dict) or not info_map:
        return
    cand = info_map.get(dst_remote)
    if cand is None and len(info_map) == 1:
        only_key, only_val = next(iter(info_map.items()))
        if _same_trimmed_remote_path(only_key, dst_remote):
            cand = only_val
    if isinstance(cand, EntryInfo):
        if cand.entry_type == "symlink":
            raise click.ClickException(f"Refusing to upload over existing remote symbolic link '{cand.path or dst_remote}'.")
        if cand.entry_type == "directory":
            raise click.ClickException(f"Cannot overwrite remote directory '{cand.path or dst_remote}' with a regular file.")


def _upload_recursive(sandbox: Any, source_root: Path, local_path: str, remote_path: str) -> None:
    if not remote_path.strip():
        raise click.ClickException("Remote path cannot be empty.")
    try:
        root_lstat = os.lstat(source_root)
    except OSError as exc:
        raise click.ClickException(f"Cannot access '{local_path}': {exc}") from exc
    if stat.S_ISLNK(root_lstat.st_mode):
        raise click.ClickException(f"Local path '{local_path}' is a symbolic link; refusing recursive upload.")

    resolved_root = source_root.resolve(strict=True)
    if stat.S_ISREG(root_lstat.st_mode):
        fd = os.open(source_root, os.O_RDONLY | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0))
        try:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise click.ClickException(f"Local path '{local_path}' is not a regular file.")
            data_stream = os.fdopen(fd, "rb")
        except BaseException:
            os.close(fd)
            raise
        with data_stream as data:
            sandbox.files.write_file(remote_path, data)
        return
    if not stat.S_ISDIR(root_lstat.st_mode):
        raise click.ClickException(f"Local path '{local_path}' is not a regular file or directory.")

    remote_root = _normalize_remote_root(_resolve_drive_relative_remote_root(sandbox, remote_path))
    dirs_to_create = [] if (remote_root in ("/", ".") or re.fullmatch(r"[A-Za-z]:[\\/]", remote_root)) else [remote_root]
    files_to_upload: list[tuple[tuple[str, ...], str]] = []

    root_dir_fd: int | None = None
    if _SUPPORTS_DIR_FD:
        dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
        try:
            root_dir_fd = os.open(source_root, dir_flags)
            root_fd_stat = os.fstat(root_dir_fd)
            if not stat.S_ISDIR(root_fd_stat.st_mode):
                os.close(root_dir_fd)
                raise click.ClickException(f"Local path '{local_path}' is not a directory.")
            root_id = (root_fd_stat.st_dev, root_fd_stat.st_ino)
        except OSError as exc:
            if root_dir_fd is not None:
                os.close(root_dir_fd)
            raise click.ClickException(f"Cannot safely open directory '{local_path}': {exc}") from exc
    else:
        root_id = (root_lstat.st_dev, root_lstat.st_ino)

    try:
        stack: list[tuple[tuple[str, ...], str, frozenset[tuple[int, int]], Path]] = [((), remote_root, frozenset({root_id}), source_root)]
        while stack:
            rel_parts, current_remote, active_ids, display_dir = stack.pop()
            dir_fd: int | None = None
            try:
                if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                    dir_fd = _open_rel_dir_fd(root_dir_fd, rel_parts, local_path)
                    scandir_target: Any = dir_fd
                else:
                    scandir_target = resolved_root.joinpath(*rel_parts)
                try:
                    with os.scandir(scandir_target) as it:
                        entries = sorted(it, key=lambda e: e.name)
                except OSError as exc:
                    raise click.ClickException(f"Cannot read directory '{display_dir}': {exc}") from exc

                subdirs: list[tuple[tuple[str, ...], str, frozenset[tuple[int, int]], Path]] = []
                for entry in entries:
                    name = entry.name
                    _validate_upload_child_name(name, str(display_dir))
                    entry_display = display_dir / name
                    child_remote = _join_remote_child(current_remote, name)
                    try:
                        entry_lstat = os.stat(name, dir_fd=dir_fd, follow_symlinks=False) if dir_fd is not None else entry.stat(follow_symlinks=False)
                    except OSError as exc:
                        raise click.ClickException(f"Cannot stat '{entry_display}': {exc}") from exc

                    if stat.S_ISLNK(entry_lstat.st_mode):
                        try:
                            resolved_target = resolved_root.joinpath(*rel_parts, name).resolve(strict=True)
                            target_stat = os.lstat(resolved_target)
                        except OSError as exc:
                            raise click.ClickException(f"Cannot resolve symbolic link '{entry_display}': {exc}") from exc
                        if not resolved_target.is_relative_to(resolved_root):
                            raise click.ClickException(f"Symbolic link '{entry_display}' points outside '{local_path}'.")
                        target_rel = resolved_target.relative_to(resolved_root).parts
                        if any(tp in ("", ".", "..") or "/" in tp or "\\" in tp or "\x00" in tp for tp in target_rel):
                            raise click.ClickException(f"Unsafe symbolic link target '{resolved_target}'.")
                        target_id = (target_stat.st_dev, target_stat.st_ino)
                        if stat.S_ISDIR(target_stat.st_mode):
                            if target_id in active_ids or not target_rel:
                                raise click.ClickException(f"Symbolic link cycle detected at '{entry_display}'.")
                            if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                                os.close(_open_rel_dir_fd(root_dir_fd, target_rel, local_path))
                            dirs_to_create.append(child_remote)
                            subdirs.append((target_rel, child_remote, active_ids | {target_id}, entry_display))
                        elif stat.S_ISREG(target_stat.st_mode):
                            files_to_upload.append((target_rel, child_remote))
                        else:
                            raise click.ClickException(f"Unsupported special file at symbolic link '{entry_display}'.")
                    elif stat.S_ISDIR(entry_lstat.st_mode):
                        dir_id = (entry_lstat.st_dev, entry_lstat.st_ino)
                        if dir_id in active_ids:
                            raise click.ClickException(f"Directory cycle detected at '{entry_display}'.")
                        child_rel = (*rel_parts, name)
                        if root_dir_fd is not None and _SUPPORTS_DIR_FD:
                            os.close(_open_rel_dir_fd(root_dir_fd, child_rel, local_path))
                        elif not resolved_root.joinpath(*child_rel).resolve(strict=True).is_relative_to(resolved_root):
                            raise click.ClickException(f"Directory '{entry_display}' resolves outside '{local_path}'.")
                        dirs_to_create.append(child_remote)
                        subdirs.append((child_rel, child_remote, active_ids | {dir_id}, entry_display))
                    elif stat.S_ISREG(entry_lstat.st_mode):
                        files_to_upload.append(((*rel_parts, name), child_remote))
                    else:
                        raise click.ClickException(f"Unsupported special file '{entry_display}'; only regular files and directories can be uploaded recursively.")
                stack.extend(reversed(subdirs))
            finally:
                if dir_fd is not None:
                    os.close(dir_fd)

        planned_file_paths = [dst for _, dst in files_to_upload]
        _validate_no_upload_target_collisions(dirs_to_create, planned_file_paths, case_insensitive=_is_windows_remote_path(remote_root), remote_display=remote_path)
        _verify_remote_destination_no_symlinks(sandbox, remote_root, dirs_to_create, planned_file_paths, remote_display=remote_path)
        if dirs_to_create:
            from opensandbox.models.filesystem import WriteEntry

            sandbox.files.create_directories([WriteEntry(path=d) for d in dirs_to_create])
        for file_rel_parts, dst_remote in files_to_upload:
            _preflight_remote_write_target(sandbox, dst_remote)
            with _open_rel_regular_file(root_dir_fd, resolved_root, file_rel_parts, local_path) as data:
                sandbox.files.write_file(dst_remote, data)
    finally:
        if root_dir_fd is not None:
            os.close(root_dir_fd)


def _validate_safe_child_name(
    name: str, remote_entry_path: str, *, allow_env_syntax: bool = False
) -> None:
    if not name or name in (".", ".."):
        raise click.ClickException(f"Unsafe remote entry path '{remote_entry_path}': invalid entry name '{name}'.")
    if "/" in name or "\\" in name or "\x00" in name:
        raise click.ClickException(
            f"Unsafe remote entry path '{remote_entry_path}': path separators are not allowed in entry name '{name}'."
        )
    if PurePosixPath(name).parts != (name,):
        raise click.ClickException(f"Unsafe remote entry path '{remote_entry_path}'.")
    local_part = Path(name)
    if local_part.drive or local_part.root or local_part.is_absolute() or local_part.parts != (name,):
        raise click.ClickException(f"Unsafe remote entry path '{remote_entry_path}' for host filesystem.")
    if not allow_env_syntax:
        _reject_execd_env_expansion(remote_entry_path, remote_entry_path)


def _extract_direct_child_name(
    parent_remote: str, entry_path: str, *, allow_env_syntax: bool = False
) -> str:
    if not isinstance(entry_path, str) or not entry_path:
        raise click.ClickException("Remote directory listing returned an empty path.")
    if _is_windows_remote_path(parent_remote):
        win_parent = parent_remote.replace("/", "\\")
        win_prefix = (win_parent[:2] + "\\") if re.fullmatch(r"[A-Za-z]:\\+", win_parent) else (win_parent.rstrip("\\") + "\\")
        fwd_prefix = win_prefix.replace("\\", "/")
        if entry_path[: len(win_prefix)].casefold() == win_prefix.casefold():
            prefix = entry_path[: len(win_prefix)]
        elif entry_path[: len(fwd_prefix)].casefold() == fwd_prefix.casefold():
            prefix = entry_path[: len(fwd_prefix)]
        else:
            raise click.ClickException(f"Unsafe remote entry path '{entry_path}' outside '{parent_remote}'.")
    else:
        stripped = parent_remote.rstrip("/")
        norm_parent = "/" if not stripped and parent_remote.startswith("/") else stripped
        prefix = "/" if norm_parent == "/" else f"{norm_parent}/"
        if not entry_path.startswith(prefix):
            raise click.ClickException(f"Unsafe remote entry path '{entry_path}' outside '{parent_remote}'.")
    child_name = entry_path[len(prefix) :]
    _validate_safe_child_name(child_name, entry_path, allow_env_syntax=allow_env_syntax)
    return child_name


def _resolve_confined_destination(dest_root: Path, rel_parts: tuple[str, ...], local_root_display: str) -> Path:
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
        raise click.ClickException(f"Refusing to write '{cur}' outside destination '{local_root_display}'.")
    return cur


def _probe_directory_name_alias(
    dest_dir: Path, dir_fd: int | None, *, create_suffix: str, lookup_transform: Any
) -> bool:
    use_fd = dir_fd is not None and _SUPPORTS_DIR_FD
    create_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0)
    probe_name: str | None = None
    probe_fd: int | None = None
    try:
        for _ in range(8):
            cand = f".osb-probe-{secrets.token_hex(8)}{create_suffix}"
            try:
                probe_fd = os.open(cand, create_flags, 0o600, dir_fd=dir_fd) if use_fd else os.open(dest_dir / cand, create_flags, 0o600)
                probe_name = cand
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
            alt_st = os.stat(alt_name, dir_fd=dir_fd, follow_symlinks=False) if use_fd else os.lstat(dest_dir / alt_name)
        except FileNotFoundError:
            return False
        return os.path.samestat(created_st, alt_st)
    except OSError:
        return os.name == "nt"
    finally:
        if probe_fd is not None:
            os.close(probe_fd)
        if probe_name is not None:
            try:
                os.unlink(probe_name, dir_fd=dir_fd) if use_fd else os.unlink(dest_dir / probe_name)
            except OSError:
                pass


def _is_directory_case_insensitive(dest_dir: Path, dir_fd: int | None) -> bool:
    return _probe_directory_name_alias(dest_dir, dir_fd, create_suffix="a", lookup_transform=lambda s: s.upper())


def _is_directory_norm_insensitive(dest_dir: Path, dir_fd: int | None) -> bool:
    return _probe_directory_name_alias(
        dest_dir, dir_fd, create_suffix="\u00e9", lookup_transform=lambda s: unicodedata.normalize("NFD", s)
    )


def _is_directory_trailing_dot_space_insensitive(dest_dir: Path, dir_fd: int | None) -> bool:
    return _probe_directory_name_alias(dest_dir, dir_fd, create_suffix="", lookup_transform=lambda s: f"{s}.")


def _is_windows_local_destination(local_root_display: str) -> bool:
    return os.name == "nt" or _is_windows_remote_path(local_root_display)


def _validate_no_download_sibling_collisions(
    entries_with_names: list[tuple[Any, str]], *, root_dir_fd: int | None, dest_root: Path, rel_parts: tuple[str, ...], local_root_display: str
) -> None:
    materialized = [(e, n) for e, n in entries_with_names if e.entry_type in ("directory", "file", None)]
    if not materialized:
        return
    is_win_local = _is_windows_local_destination(local_root_display)
    seen_exact: dict[str, str] = {}
    folded_groups: dict[str, list[tuple[Any, str]]] = {}
    trailing_entries: list[tuple[Any, str]] = []
    for entry, name in materialized:
        if name in seen_exact:
            raise click.ClickException(f"Duplicate remote entry '{entry.path}' collides with '{seen_exact[name]}' under '{local_root_display}'.")
        seen_exact[name] = entry.path
        if is_win_local and (win_reason := _check_win32_component(name)) is not None:
            raise click.ClickException(f"Invalid Win32 download entry '{entry.path}' ({win_reason}) maps to an unsafe or same Win32 destination under '{local_root_display}'.")
        if name not in (".", "..") and name != name.rstrip(". "):
            trailing_entries.append((entry, name))
        folded_groups.setdefault(unicodedata.normalize("NFC", name).rstrip(". ").casefold(), []).append((entry, name))

    candidate_groups = [grp for grp in folded_groups.values() if len(grp) > 1]
    if not candidate_groups and not trailing_entries:
        return

    local_dir_fd: int | None = None
    local_dir_path = dest_root
    try:
        if root_dir_fd is not None and _SUPPORTS_DIR_FD:
            local_dir_fd = os.dup(root_dir_fd) if not rel_parts else _open_rel_dir_fd(root_dir_fd, rel_parts, local_root_display)
        elif rel_parts:
            local_dir_path = _resolve_confined_destination(dest_root, rel_parts, local_root_display)

        probes: dict[str, bool] = {}

        def _probe(kind: str, fn: Any) -> bool:
            if kind not in probes:
                probes[kind] = fn(local_dir_path, local_dir_fd)
            return probes[kind]

        for grp in candidate_groups:
            for idx, (e1, n1) in enumerate(grp):
                nfc1, strip1 = unicodedata.normalize("NFC", n1), unicodedata.normalize("NFC", n1).rstrip(". ")
                for e2, n2 in grp[idx + 1 :]:
                    nfc2, strip2 = unicodedata.normalize("NFC", n2), unicodedata.normalize("NFC", n2).rstrip(". ")
                    if nfc1 == nfc2 and n1 != n2 and _probe("ni", _is_directory_norm_insensitive):
                        raise click.ClickException(f"Colliding remote paths '{e1.path}' and '{e2.path}' map to the same Unicode-normalized local destination under '{local_root_display}'.")
                    if nfc1 != nfc2 and nfc1.casefold() == nfc2.casefold() and _probe("ci", _is_directory_case_insensitive):
                        raise click.ClickException(f"Case-colliding remote paths '{e1.path}' and '{e2.path}' map to the same local destination under '{local_root_display}'.")
                    if (strip1 == strip2 or (strip1.casefold() == strip2.casefold() and _probe("ci", _is_directory_case_insensitive))) and nfc1 != nfc2 and nfc1.casefold() != nfc2.casefold() and _probe("ti", _is_directory_trailing_dot_space_insensitive):
                        raise click.ClickException(f"Colliding remote paths '{e1.path}' and '{e2.path}' map to the same Win32 destination under '{local_root_display}'.")

        if trailing_entries and _probe("ti", _is_directory_trailing_dot_space_insensitive):
            e0, n0 = trailing_entries[0]
            raise click.ClickException(f"Invalid Win32 download entry '{e0.path}' ('{n0}') maps to the same Win32 destination under '{local_root_display}'.")
    finally:
        if local_dir_fd is not None:
            os.close(local_dir_fd)


def _record_inode_guard(
    st: os.stat_result, remote_entry_path: str, local_root_display: str, *, is_dir: bool,
    written_dir_inodes: dict[tuple[int, int], str], written_file_inodes: dict[tuple[int, int], str],
) -> None:
    inode_id = (st.st_dev, st.st_ino)
    if inode_id == (0, 0):
        return
    prev = written_file_inodes.get(inode_id) or written_dir_inodes.get(inode_id)
    if prev is not None and prev != remote_entry_path:
        raise click.ClickException(f"Case-colliding remote paths '{prev}' and '{remote_entry_path}' map to the same local destination inside '{local_root_display}'.")
    (written_dir_inodes if is_dir else written_file_inodes)[inode_id] = remote_entry_path


def _check_existing_file_target(
    file_st: os.stat_result, target_label: str, remote_entry_path: str, local_root_display: str,
    written_dir_inodes: dict[tuple[int, int], str], written_file_inodes: dict[tuple[int, int], str],
) -> int:
    _record_inode_guard(file_st, remote_entry_path, local_root_display, is_dir=False, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes)
    if stat.S_ISLNK(file_st.st_mode):
        raise click.ClickException(f"Refusing to overwrite symbolic link '{target_label}' inside '{local_root_display}'.")
    if stat.S_ISDIR(file_st.st_mode):
        raise click.ClickException(f"Cannot overwrite directory '{target_label}' with file '{remote_entry_path}'.")
    if not stat.S_ISREG(file_st.st_mode):
        raise click.ClickException(f"Refusing to overwrite special file '{target_label}' inside '{local_root_display}'.")
    return file_st.st_mode


def _ensure_confined_subdir(
    root_dir_fd: int | None, dest_root: Path, rel_parts: tuple[str, ...], local_root_display: str, *,
    remote_entry_path: str, written_dir_inodes: dict[tuple[int, int], str], written_file_inodes: dict[tuple[int, int], str],
) -> None:
    rel_display = "/".join(rel_parts)
    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
        parent_fd, leaf = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], local_root_display), rel_parts[-1]
        try:
            try:
                st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
            except FileNotFoundError:
                os.mkdir(leaf, 0o777, dir_fd=parent_fd)
                st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
            if stat.S_ISLNK(st.st_mode):
                raise click.ClickException(f"Refusing to traverse or overwrite symbolic link '{rel_display}' inside '{local_root_display}'.")
            if not stat.S_ISDIR(st.st_mode):
                raise click.ClickException(f"Cannot create directory '{rel_display}' inside '{local_root_display}': path exists and is not a directory.")
            _record_inode_guard(st, remote_entry_path, local_root_display, is_dir=True, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes)
        except OSError as exc:
            raise click.ClickException(f"Cannot create directory '{rel_display}' inside '{local_root_display}': {exc}") from exc
        finally:
            os.close(parent_fd)
        return

    target_local = _resolve_confined_destination(dest_root, rel_parts, local_root_display)
    try:
        sub_st = os.lstat(target_local)
    except FileNotFoundError:
        os.mkdir(target_local)
        sub_st = os.lstat(target_local)
    if stat.S_ISLNK(sub_st.st_mode) or not stat.S_ISDIR(sub_st.st_mode):
        raise click.ClickException(f"Cannot create directory '{target_local}': path exists and is not a directory.")
    _record_inode_guard(sub_st, remote_entry_path, local_root_display, is_dir=True, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes)


def _stage_and_replace_confined_file(
    sandbox: Any, remote_entry_path: str, root_dir_fd: int | None, dest_root: Path, rel_parts: tuple[str, ...], local_root_display: str, *,
    written_dir_inodes: dict[tuple[int, int], str], written_file_inodes: dict[tuple[int, int], str],
) -> None:
    rel_display = "/".join(rel_parts)
    if root_dir_fd is not None and _SUPPORTS_DIR_FD:
        parent_fd, leaf = _open_rel_dir_fd(root_dir_fd, rel_parts[:-1], local_root_display), rel_parts[-1]
        stage_name: str | None = None
        try:
            existing_mode: int | None = None
            try:
                file_st = os.stat(leaf, dir_fd=parent_fd, follow_symlinks=False)
            except FileNotFoundError:
                file_st = None
            if file_st is not None:
                existing_mode = _check_existing_file_target(file_st, rel_display, remote_entry_path, local_root_display, written_dir_inodes, written_file_inodes)
                os.close(os.open(leaf, os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0), dir_fd=parent_fd))

            stage_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_BINARY", 0) | getattr(os, "O_NOFOLLOW", 0)
            for _ in range(8):
                cand = f".osb-download-{secrets.token_hex(8)}.tmp"
                try:
                    stage_fd = os.open(cand, stage_flags, 0o600, dir_fd=parent_fd)
                    stage_name = cand
                    break
                except FileExistsError:
                    continue
            else:
                raise click.ClickException(f"Failed to allocate staging file in '{local_root_display}'.")

            try:
                if hasattr(os, "fchmod"):
                    if existing_mode is not None:
                        os.fchmod(stage_fd, existing_mode & 0o777)
                    else:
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
                _record_inode_guard(pre_st, remote_entry_path, local_root_display, is_dir=False, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes)
                if stat.S_ISLNK(pre_st.st_mode) or stat.S_ISDIR(pre_st.st_mode):
                    raise click.ClickException(f"Unsafe local target '{rel_display}' detected before replace.")
            os.rename(stage_name, leaf, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
            stage_name = None
            written_file_inodes[(staged_st.st_dev, staged_st.st_ino)] = remote_entry_path
        except OSError as exc:
            if exc.errno == errno.ELOOP:
                raise click.ClickException(f"Refusing to traverse or overwrite symbolic link '{rel_display}' inside '{local_root_display}'.") from exc
            raise
        finally:
            if stage_name is not None:
                try:
                    os.unlink(stage_name, dir_fd=parent_fd)
                except OSError:
                    pass
            os.close(parent_fd)
        return

    target_local = _resolve_confined_destination(dest_root, rel_parts, local_root_display)
    existing_mode = None
    try:
        file_st = os.lstat(target_local)
    except FileNotFoundError:
        file_st = None
    if file_st is not None:
        existing_mode = _check_existing_file_target(file_st, str(target_local), remote_entry_path, local_root_display, written_dir_inodes, written_file_inodes)
        os.close(os.open(target_local, os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0)))
    parent_st = os.lstat(target_local.parent)
    with TemporaryDirectory(prefix=".osb-download-", dir=target_local.parent) as temp_dir:
        staged = Path(temp_dir) / "download"
        with staged.open("wb") as out:
            _stream_remote_file(sandbox, remote_entry_path, out)
        if existing_mode is not None:
            staged.chmod(existing_mode & 0o777)
        # Best-effort re-verification (no dir_fd): parent and target must be unchanged before replace.
        now_parent = os.lstat(target_local.parent)
        if (
            stat.S_ISLNK(now_parent.st_mode)
            or (now_parent.st_dev, now_parent.st_ino) != (parent_st.st_dev, parent_st.st_ino)
            or _resolve_confined_destination(dest_root, rel_parts, local_root_display) != target_local
        ):
            raise click.ClickException(f"Local directory for '{rel_display}' changed during download; refusing to replace.")
        try:
            pre_st = os.lstat(target_local)
        except FileNotFoundError:
            pre_st = None
        if pre_st is not None and (stat.S_ISLNK(pre_st.st_mode) or stat.S_ISDIR(pre_st.st_mode)):
            raise click.ClickException(f"Unsafe local target '{rel_display}' detected before replace.")
        staged.replace(target_local)
    _record_inode_guard(os.lstat(target_local), remote_entry_path, local_root_display, is_dir=False, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes)


def _download_single_file(sandbox: Any, remote_path: str, local_path: str) -> bool:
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
            destination_is_stdout = destination.samefile(f"/dev/fd/{sys.stdout.fileno()}")
    except (OSError, ValueError):
        destination_is_stdout = False

    try:
        if destination_is_stdout or (destination_mode is not None and not stat.S_ISREG(destination_mode)):
            destination.parent.mkdir(parents=True, exist_ok=True)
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

    if _WINDOWS_DRIVE_REL_RE.match(remote_root):
        is_win, platform_known = _probe_remote_is_windows(sandbox)
        if is_win or not platform_known:
            raise click.ClickException(
                f"Ambiguous Windows drive-relative remote path '{remote_path}'; specify an explicit anchored path such as '{remote_path[:2]}/...' or '{remote_path[:2]}\\...'."
            )

    try:
        root_entries = sandbox.files.list_directory(DirectoryListEntry(path=remote_root, depth=1))
    except SandboxException as exc:
        if "not a directory" in str(exc).lower():
            return _download_single_file(sandbox, remote_path, local_path)
        raise

    if dest_lstat is not None and not stat.S_ISDIR(dest_lstat.st_mode):
        raise click.ClickException(f"Local destination '{local_path}' exists and is not a directory.")
    if dest_lstat is None:
        dest_input.parent.mkdir(parents=True, exist_ok=True)
        os.mkdir(dest_input)

    root_dir_fd: int | None = None
    if _SUPPORTS_DIR_FD:
        dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
        try:
            root_dir_fd = os.open(dest_input, dir_flags)
            if not stat.S_ISDIR(os.fstat(root_dir_fd).st_mode):
                os.close(root_dir_fd)
                raise click.ClickException(f"Local destination '{local_path}' is not a safe directory.")
        except OSError as exc:
            if root_dir_fd is not None:
                os.close(root_dir_fd)
            raise click.ClickException(f"Local destination '{local_path}' is not a safe directory: {exc}") from exc
    else:
        verified_lstat = os.lstat(dest_input)
        if stat.S_ISLNK(verified_lstat.st_mode) or not stat.S_ISDIR(verified_lstat.st_mode):
            raise click.ClickException(f"Local destination '{local_path}' is not a safe directory.")

    dest_root = dest_input.resolve(strict=True)
    try:
        visited_remote_dirs: set[str] = {remote_root}
        written_dir_inodes: dict[tuple[int, int], str] = {}
        written_file_inodes: dict[tuple[int, int], str] = {}
        stack: list[tuple[str, tuple[str, ...], list[EntryInfo] | None]] = [(remote_root, (), root_entries)]
        while stack:
            curr_remote, rel_parts, preloaded = stack.pop()
            entries = preloaded if preloaded is not None else sandbox.files.list_directory(DirectoryListEntry(path=curr_remote, depth=1))
            entries_with_names = [(e, _extract_direct_child_name(curr_remote, e.path)) for e in sorted(entries, key=lambda x: x.path)]
            _validate_no_download_sibling_collisions(
                entries_with_names, root_dir_fd=root_dir_fd, dest_root=dest_root, rel_parts=rel_parts, local_root_display=local_path
            )
            subdirs_to_push: list[tuple[str, tuple[str, ...], list[EntryInfo] | None]] = []
            for entry, child_name in entries_with_names:
                child_rel = (*rel_parts, child_name)
                if entry.entry_type == "directory":
                    if entry.path in visited_remote_dirs:
                        raise click.ClickException(f"Remote directory cycle detected at '{entry.path}'.")
                    visited_remote_dirs.add(entry.path)
                    _ensure_confined_subdir(
                        root_dir_fd, dest_root, child_rel, local_path,
                        remote_entry_path=entry.path, written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes,
                    )
                    subdirs_to_push.append((entry.path, child_rel, None))
                elif entry.entry_type in ("file", None):
                    _stage_and_replace_confined_file(
                        sandbox, entry.path, root_dir_fd, dest_root, child_rel, local_path,
                        written_dir_inodes=written_dir_inodes, written_file_inodes=written_file_inodes,
                    )
                else:
                    click.echo(f"Warning: skipping {entry.entry_type} entry '{entry.path}'.", err=True)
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
@click.option("-r", "--recursive", is_flag=True, default=False, help="Upload directories recursively.")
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
@click.option("-r", "--recursive", is_flag=True, default=False, help="Download directories recursively.")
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
