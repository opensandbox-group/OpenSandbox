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

from __future__ import annotations

import io
import json
import os
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import MagicMock, patch

import pytest
from click.testing import CliRunner
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.filesystem import EntryInfo

from opensandbox_cli.commands import file as file_mod
from opensandbox_cli.main import cli
from opensandbox_cli.output import OutputFormatter

_TS = datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc)


def _entry(path: str, *, entry_type: str = "file", size: int = 10, mode: int = 644) -> EntryInfo:
    return EntryInfo(path=path, type=entry_type, mode=mode, owner="root", group="root", size=size, modified_at=_TS, created_at=_TS)


def _not_found(*_a, **_kw):
    raise SandboxApiException(message="not found", status_code=404)


class _FakeEntry:
    def __init__(self, name: str, st: os.stat_result) -> None:
        self.name, self._st = name, st

    def stat(self, *, follow_symlinks: bool = True) -> os.stat_result:
        return self._st


class _FakeScandir:
    def __init__(self, entries: list[_FakeEntry]) -> None:
        self._entries = entries

    def __enter__(self) -> list[_FakeEntry]:
        return self._entries

    def __exit__(self, *args) -> None:
        return None


def _invoke(runner: CliRunner, args: list[str], *, sandbox: MagicMock | None = None, output_format: str = "json"):
    ctx = MagicMock()
    ctx.resolved_config = {
        "api_key": "test-key", "domain": "localhost:8080", "protocol": "http", "request_timeout": 30,
        "use_server_proxy": False, "color": False, "default_image": None, "default_timeout": None,
    }
    ctx.config_path, ctx.cli_overrides, ctx.output = Path("/tmp/mock-config.toml"), {}, OutputFormatter(output_format, color=False)
    ctx.make_output.side_effect = lambda fmt: setattr(ctx, "output", OutputFormatter(fmt, color=False)) or ctx.output
    ctx.connect_sandbox.return_value = sandbox or MagicMock()
    ctx.close = MagicMock()
    with patch("opensandbox_cli.main.resolve_config", return_value=ctx.resolved_config), patch("opensandbox_cli.main.ClientContext", return_value=ctx):
        return runner.invoke(cli, args, catch_exceptions=False)


@pytest.fixture()
def runner() -> CliRunner:
    return CliRunner()


class TestRecursiveUpload:
    def test_help_and_non_recursive_directory_rejection(self, runner: CliRunner, tmp_path: Path) -> None:
        for sub in ("upload", "download"):
            res = runner.invoke(cli, ["file", sub, "--help"])
            assert res.exit_code == 0 and "--recursive" in res.output and "-r" in res.output
        src_dir = tmp_path / "mydir"
        src_dir.mkdir()
        mock_sb = MagicMock()
        res = _invoke(runner, ["file", "upload", "sb-1", str(src_dir), "/workspace/mydir"], sandbox=mock_sb)
        assert res.exit_code != 0 and "-r / --recursive" in res.output
        mock_sb.files.write_file.assert_not_called()

    def test_upload_recursive_creates_empty_dirs_and_uploads_posix_paths(self, runner: CliRunner, tmp_path: Path) -> None:
        src_dir = tmp_path / "bundle"
        (src_dir / "empty_sub").mkdir(parents=True)
        (src_dir / "nested" / "deep").mkdir(parents=True)
        (src_dir / "root.txt").write_bytes(b"root-bytes")
        (src_dir / "nested" / "deep" / "code.py").write_bytes(b"print(1)\n")

        mock_sb, uploaded = MagicMock(), {}
        mock_sb.files.get_file_info.side_effect = _not_found
        mock_sb.files.write_file.side_effect = lambda rp, data: uploaded.__setitem__(rp, data.read())

        result = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/bundle/", "-o", "json"], sandbox=mock_sb)
        assert result.exit_code == 0, result.output
        assert [e.path for e in mock_sb.files.create_directories.call_args.args[0]] == [
            "/workspace/bundle", "/workspace/bundle/empty_sub", "/workspace/bundle/nested", "/workspace/bundle/nested/deep",
        ]
        assert uploaded == {"/workspace/bundle/root.txt": b"root-bytes", "/workspace/bundle/nested/deep/code.py": b"print(1)\n"}
        assert json.loads(result.stdout)["status"] == "ok"
        mock_sb.close.assert_called_once()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink & backslash filename tests")
    @pytest.mark.parametrize("case", ["escape_symlink", "symlink_cycle", "backslash_name", "env_var_name"])
    def test_upload_recursive_rejects_unsafe_local_entries_before_writes(self, runner: CliRunner, tmp_path: Path, case: str) -> None:
        src_dir, remote = tmp_path / "src", "/workspace/src"
        src_dir.mkdir()
        if case == "escape_symlink":
            outside = tmp_path / "secret.txt"
            outside.write_text("secret", encoding="utf-8")
            (src_dir / "leak.txt").symlink_to(outside)
            expected = "points outside"
        elif case == "symlink_cycle":
            sub = src_dir / "sub"
            sub.mkdir()
            (sub / "loop").symlink_to(src_dir)
            expected = "cycle"
        elif case == "backslash_name":
            (src_dir / "..\\escape.txt").write_text("bad", encoding="utf-8")
            remote, expected = "C:\\workspace\\dst", "path separators are not allowed"
        else:
            (src_dir / "Outer$Inner.class").write_bytes(b"bytecode")
            expected = "environment variable expansion"

        mock_sb = MagicMock()
        res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), remote], sandbox=mock_sb)
        assert res.exit_code != 0 and expected in res.output.lower()
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

    @pytest.mark.parametrize(("local_name", "remote_root", "info_path", "listed_path"), [
        ("config", "/workspace/dest", "/workspace/dest", "/workspace/dest/config"),
        ("CONFIG", "C:/", "C:\\", "C:\\config"),
        ("caf\u00e9", "C:\\dest", "C:\\dest", "C:\\dest\\cafe\u0301"),
    ])
    def test_upload_recursive_rejects_existing_remote_symlinks_including_win32_aliases(
        self, runner: CliRunner, tmp_path: Path, local_name: str, remote_root: str, info_path: str, listed_path: str
    ) -> None:
        assert file_mod._normalize_remote_root("C:/") == "C:/" and file_mod._normalize_remote_root("C:\\") == "C:\\"
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / local_name).write_bytes(b"new")
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {remote_root: _entry(info_path, entry_type="directory", mode=755)}
        mock_sb.files.list_directory.return_value = [_entry(listed_path, entry_type="symlink")]
        res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), remote_root], sandbox=mock_sb)
        assert res.exit_code != 0 and "remote symbolic link" in res.output.lower()
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX dir_fd and FD leak test")
    def test_posix_dir_fd_enabled_and_no_fd_leak(self, runner: CliRunner, tmp_path: Path) -> None:
        assert file_mod._SUPPORTS_DIR_FD is True

        def _fd_count() -> int:
            count = 0
            for fd in range(256):
                try:
                    os.fstat(fd)
                    count += 1
                except OSError:
                    pass
            return count

        src_dir = tmp_path / "src"
        (src_dir / "a" / "b").mkdir(parents=True)
        (src_dir / "a" / "b" / "f.txt").write_bytes(b"ok")
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.side_effect = _not_found
        before = _fd_count()
        res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/dst"], sandbox=mock_sb)
        assert res.exit_code == 0 and _fd_count() == before

    @pytest.mark.parametrize(("pair", "expected_msg"), [
        (("A.txt", "a.txt"), "Case-colliding remote upload destinations"),
        (("a", "a."), "alias to the same Win32 path"),
        (("a", "a "), "alias to the same Win32 path"),
        (("A.", "a "), "alias to the same Win32 path"),
        ((".hidden", ".hidden."), "alias to the same Win32 path"),
    ])
    def test_upload_recursive_rejects_windows_case_and_trailing_dot_space_collisions(
        self, runner: CliRunner, tmp_path: Path, pair: tuple[str, str], expected_msg: str
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        real_file = src_dir / "real.txt"
        real_file.write_bytes(b"hello")
        fake_entries = [_FakeEntry(pair[0], os.lstat(real_file)), _FakeEntry(pair[1], os.lstat(real_file))]
        for remote_arg, info_fn in [
            ("C:\\workspace\\dst", _not_found),
            (".", lambda _p: {".": _entry("C:\\Users\\Administrator", entry_type="directory", mode=755)}),
            ("/workspace/new", lambda p: {".": _entry("C:\\workspace", entry_type="directory", mode=755)} if p == ["."] else _not_found()),
            ("/workspace/new", lambda p: {"/workspace": _entry("C:\\workspace", entry_type="directory", mode=755)} if p == ["/workspace"] else _not_found()),
        ]:
            mock_sb = MagicMock()
            mock_sb.files.get_file_info.side_effect = info_fn
            with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(file_mod.os, "scandir", return_value=_FakeScandir(fake_entries)):
                res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), remote_arg], sandbox=mock_sb)
            assert res.exit_code != 0 and expected_msg in res.output
            mock_sb.files.create_directories.assert_not_called()
            mock_sb.files.write_file.assert_not_called()
        for bad_only in ("...", "   ", ".. "):
            with pytest.raises(Exception, match="consists only of dots or spaces"):
                file_mod._validate_no_upload_target_collisions(["C:\\dst"], [f"C:\\dst\\{bad_only}"], case_insensitive=True, remote_display="C:\\dst")

        for single_alias, substr in [
            ("report.", "alias to the same Win32 path"),
            ("report ", "alias to the same Win32 path"),
            ("CON.txt", "reserved Win32 device name"),
            ("NUL", "reserved Win32 device name"),
            ("COM\u00b9.log", "reserved Win32 device name"),
            ("alt:stream", "invalid Win32 or alternate-data-stream"),
        ]:
            mock_alias = MagicMock()
            mock_alias.files.get_file_info.side_effect = _not_found
            with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
                file_mod.os, "scandir", return_value=_FakeScandir([_FakeEntry(single_alias, os.lstat(real_file))])
            ):
                res_alias = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "C:\\workspace\\dst"], sandbox=mock_alias)
            assert res_alias.exit_code != 0 and substr in res_alias.output
            mock_alias.files.write_file.assert_not_called()

    def test_upload_recursive_allows_case_and_trailing_dot_siblings_on_posix_target(self, runner: CliRunner, tmp_path: Path) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        real_file = src_dir / "real.txt"
        real_file.write_bytes(b"ok")
        entries = [_FakeEntry(n, os.lstat(real_file)) for n in ("A.txt", "a.txt", "a", "a.")]
        mock_sb, uploaded = MagicMock(), []
        mock_sb.files.write_file.side_effect = lambda rp, _d: uploaded.append(rp)
        mock_sb.files.get_file_info.side_effect = lambda p: {".": _entry("/workspace", entry_type="directory", mode=755)} if p == ["."] else _not_found()
        with (
            patch.object(file_mod, "_SUPPORTS_DIR_FD", False),
            patch.object(file_mod.os, "scandir", return_value=_FakeScandir(entries)),
            patch.object(file_mod, "_open_rel_regular_file", side_effect=lambda *_a, **_k: io.BytesIO(b"ok")),
        ):
            res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/new"], sandbox=mock_sb)
        assert res.exit_code == 0 and sorted(uploaded) == ["/workspace/new/A.txt", "/workspace/new/a", "/workspace/new/a.", "/workspace/new/a.txt"]

    def test_upload_recursive_probes_bare_windows_drive_roots_before_joining_children(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        """Codex P1: bare/drive-relative targets like 'C:' or 'C:sub' must resolve to the
        drive's working directory on Windows (never 'C:/<child>') or fail closed if ambiguous."""
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "app.py").write_bytes(b"code")

        # 1) Windows sandbox resolves 'C:' -> 'C:\Users\app\work' (and 'C:sub' -> 'C:\Users\app\work\sub').
        for target, expected_dir, expected_file in [
            ("C:", "C:\\Users\\app\\work", "C:\\Users\\app\\work\\app.py"),
            ("C:sub", "C:\\Users\\app\\work\\sub", "C:\\Users\\app\\work\\sub\\app.py"),
        ]:
            mock_win = MagicMock()
            written: list[str] = []
            mock_win.files.write_file.side_effect = lambda rp, _d, w=written: w.append(rp)

            def _win_info(paths: list[str]):
                p = paths[0]
                if p in ("C:", "C:\\Users", "C:\\Users\\app", "C:\\Users\\app\\work"):
                    return {p: _entry("C:\\Users\\app\\work" if p == "C:" else p, entry_type="directory", mode=755)}
                raise SandboxApiException(message="not found", status_code=404)

            mock_win.files.get_file_info.side_effect = _win_info
            mock_win.files.list_directory.return_value = []
            res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), target], sandbox=mock_win)
            assert res.exit_code == 0, res.output
            assert [e.path for e in mock_win.files.create_directories.call_args.args[0]] == [expected_dir]
            assert written == [expected_file]

        # 2) Unresolvable drive 'Z:' on a Windows sandbox is rejected explicitly before writes.
        mock_unres = MagicMock()
        mock_unres.files.get_file_info.side_effect = (
            lambda p: {".": _entry("C:\\workspace", entry_type="directory", mode=755)} if p == ["."] else _not_found()
        )
        res_unres = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "Z:"], sandbox=mock_unres)
        assert res_unres.exit_code != 0 and "Ambiguous Windows drive-relative remote path 'Z:'" in res_unres.output
        mock_unres.files.write_file.assert_not_called()

        # 3) On a confirmed POSIX sandbox ('.' -> '/workspace'), 'C:' is treated as a literal POSIX directory.
        mock_posix = MagicMock()
        posix_written: list[str] = []
        mock_posix.files.write_file.side_effect = lambda rp, _d: posix_written.append(rp)
        mock_posix.files.get_file_info.side_effect = (
            lambda p: {".": _entry("/workspace", entry_type="directory", mode=755)} if p == ["."] else _not_found()
        )
        res_posix = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), "C:"], sandbox=mock_posix)
        assert res_posix.exit_code == 0 and posix_written == ["C:/app.py"]

    @pytest.mark.parametrize(
        ("remote_target", "info_entries", "expected_fragment"),
        [
            ("/workspace/link/new", {"/workspace": ("directory", "/workspace"), "/workspace/link": ("symlink", "/workspace/link")}, "symbolic link ancestor '/workspace/link'"),
            ("link/new", {"link": ("symlink", "/workspace/link")}, "symbolic link ancestor 'link'"),
            ("~/link/new", {"~": ("directory", "/home/user"), "~/link": ("symlink", "/home/user/link")}, "symbolic link ancestor '~/link'"),
            ("/workspace/missing/../link/new", {"/workspace": ("directory", "/workspace"), "/workspace/link": ("symlink", "/workspace/link")}, "symbolic link ancestor"),
            ("C:\\workspace\\link\\new", {"C:\\workspace": ("directory", "C:\\workspace"), "C:\\workspace\\link": ("symlink", "C:\\workspace\\link")}, "symbolic link ancestor 'C:\\workspace\\link'"),
            ("$TARGET_ROOT/new", {"$TARGET_ROOT": ("directory", "/workspace/link/sub"), "/workspace": ("directory", "/workspace"), "/workspace/link": ("symlink", "/workspace/link")}, "symbolic link ancestor '/workspace/link'"),
            ("/workspace/file.txt/new", {"/workspace": ("directory", "/workspace"), "/workspace/file.txt": ("file", "/workspace/file.txt")}, "non-directory ancestor '/workspace/file.txt'"),
        ],
    )
    def test_upload_recursive_rejects_symlink_or_non_dir_in_remote_root_ancestors(
        self, runner: CliRunner, tmp_path: Path, remote_target: str, info_entries: dict[str, tuple[str, str]], expected_fragment: str
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "hello.txt").write_bytes(b"hello")
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.side_effect = lambda p: (
            {p[0]: _entry(info_entries[p[0]][1], entry_type=info_entries[p[0]][0], mode=755)}
            if p[0] in info_entries
            else _not_found()
        )
        res = _invoke(runner, ["file", "upload", "-r", "sb-1", str(src_dir), remote_target], sandbox=mock_sb)
        assert res.exit_code != 0 and expected_fragment in res.output
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()


class TestRecursiveDownload:
    def test_download_directory_without_recursive_fails_clearly(self, runner: CliRunner, tmp_path: Path) -> None:
        mock_sb = MagicMock()
        mock_sb.files.read_bytes_stream.side_effect = SandboxApiException(
            message="path is a directory: /workspace/dir", status_code=400
        )
        res1 = _invoke(runner, ["file", "download", "sb-1", "/workspace/dir", str(tmp_path / "out")], sandbox=mock_sb)
        assert res1.exit_code != 0 and "-r / --recursive" in res1.output

        existing_dir = tmp_path / "existing_dir"
        existing_dir.mkdir()
        mock_sb2 = MagicMock()
        res2 = _invoke(runner, ["file", "download", "sb-1", "/workspace/f.txt", str(existing_dir)], sandbox=mock_sb2)
        assert res2.exit_code != 0 and "-r / --recursive" in res2.output
        mock_sb2.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_creates_empty_dirs_writes_files_and_supports_unc(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {".": _entry("/workspace/out", entry_type="directory", mode=755)}
        listings = {
            "/workspace/out": [
                _entry("/workspace/out/readme.md", entry_type="file"),
                _entry("/workspace/out/empty_dir", entry_type="directory", mode=755),
                _entry("/workspace/out/nested", entry_type="directory", mode=755),
                _entry("/workspace/out/skip_link", entry_type="symlink"),
            ],
            "/workspace/out/empty_dir": [],
            "/workspace/out/nested": [_entry("/workspace/out/nested/data.bin", entry_type="file")],
        }
        mock_sb.files.list_directory.side_effect = lambda req: listings[req.path]
        streams = {"/workspace/out/readme.md": [b"# hello\n"], "/workspace/out/nested/data.bin": [b"\x00\x01", b"\x02\x03"]}

        class _ClosableStream:
            def __init__(self, chunks: list[bytes]) -> None:
                self._iter, self.closed = iter(chunks), False

            def __iter__(self):
                return self

            def __next__(self) -> bytes:
                return next(self._iter)

            def close(self) -> None:
                self.closed = True

        opened: list[_ClosableStream] = []
        mock_sb.files.read_bytes_stream.side_effect = lambda rp: (opened.append(_ClosableStream(streams[rp])) or opened[-1])

        dest = tmp_path / "downloaded"
        res = _invoke(runner, ["file", "download", "-r", "sb-1", ".", str(dest), "-o", "json"], sandbox=mock_sb)
        assert res.exit_code == 0, res.output
        assert (dest / "readme.md").read_bytes() == b"# hello\n"
        assert (dest / "nested" / "data.bin").read_bytes() == b"\x00\x01\x02\x03"
        assert (dest / "empty_dir").is_dir() and not (dest / "skip_link").exists()
        assert all(s.closed for s in opened) and "skipping symlink" in res.stderr

        unc_root = "\\\\server\\share\\dir"
        mock_unc = MagicMock()
        mock_unc.files.get_file_info.return_value = {unc_root: _entry(unc_root, entry_type="directory", mode=755)}
        mock_unc.files.list_directory.return_value = [_entry(f"{unc_root}\\hello.txt", entry_type="file")]
        mock_unc.files.read_bytes_stream.return_value = iter([b"unc-ok"])
        unc_dest = tmp_path / "unc_out"
        assert _invoke(runner, ["file", "download", "-r", "sb-1", unc_root, str(unc_dest)], sandbox=mock_unc).exit_code == 0
        assert (unc_dest / "hello.txt").read_bytes() == b"unc-ok"

    @pytest.mark.parametrize(
        ("malicious_path", "expected_msg"),
        [
            ("/workspace/out/../.bashrc", "Unsafe remote entry path"),
            ("/workspace/out/..", "Unsafe remote entry path"),
            ("/workspace/out/sub/../../evil", "Unsafe remote entry path"),
            ("/workspace/out/..\\evil.txt", "Unsafe remote entry path"),
            ("/etc/passwd", "Unsafe remote entry path"),
            ("/workspace/out/bad\x00name", "Unsafe remote entry path"),
            ("/workspace/out/Outer$Inner.class", "environment variable expansion"),
        ],
    )
    def test_download_recursive_blocks_remote_traversal_and_env_expansion(
        self, runner: CliRunner, tmp_path: Path, malicious_path: str, expected_msg: str
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
        mock_sb.files.list_directory.return_value = [_entry(malicious_path, entry_type="file")]
        res = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(tmp_path / "safe")], sandbox=mock_sb)
        assert res.exit_code != 0 and expected_msg in res.output
        mock_sb.files.read_bytes_stream.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink tests")
    @pytest.mark.parametrize("kind", ["dir_escape", "file_overwrite"])
    def test_download_recursive_blocks_host_symlinks(self, runner: CliRunner, tmp_path: Path, kind: str) -> None:
        dest = tmp_path / "dest"
        dest.mkdir()
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
        if kind == "dir_escape":
            outside = tmp_path / "outside"
            outside.mkdir()
            (dest / "sub").symlink_to(outside)
            mock_sb.files.list_directory.side_effect = lambda req: (
                [_entry("/workspace/out/sub", entry_type="directory", mode=755)]
                if req.path == "/workspace/out"
                else [_entry("/workspace/out/sub/pwned.txt", entry_type="file")]
            )
        else:
            victim = tmp_path / "victim.txt"
            victim.write_text("keep-me", encoding="utf-8")
            (dest / "evil.txt").symlink_to(victim)
            mock_sb.files.list_directory.return_value = [_entry("/workspace/out/evil.txt", entry_type="file")]

        res = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)], sandbox=mock_sb)
        assert res.exit_code != 0 and "symbolic link" in res.output.lower()
        mock_sb.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_case_and_trailing_dot_collision_guards(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        probe_dir = tmp_path / "probe_check"
        probe_dir.mkdir()
        is_ci_fs = file_mod._is_directory_case_insensitive(probe_dir, None)
        assert list(probe_dir.iterdir()) == []

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/out/A.txt", entry_type="file"),
            _entry("/workspace/out/a.txt", entry_type="file"),
        ]
        dest_ci = tmp_path / "ci_dest"
        dest_ci.mkdir()
        (dest_ci / "a.txt").write_bytes(b"keep")
        with patch.object(file_mod, "_is_directory_case_insensitive", return_value=True):
            res_ci = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(dest_ci)], sandbox=mock_sb)
        assert res_ci.exit_code != 0 and "Case-colliding remote paths" in res_ci.output
        assert (dest_ci / "a.txt").read_bytes() == b"keep"

        if not is_ci_fs:
            mock_sb.files.read_bytes_stream.side_effect = lambda p: iter([b"UPPER" if p.endswith("A.txt") else b"lower"])
            cs_dest = tmp_path / "cs_dest"
            assert _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(cs_dest)], sandbox=mock_sb).exit_code == 0
            assert (cs_dest / "A.txt").read_bytes() == b"UPPER" and (cs_dest / "a.txt").read_bytes() == b"lower"

        mock_dot = MagicMock()
        mock_dot.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
        mock_dot.files.list_directory.return_value = [
            _entry("/workspace/out/a", entry_type="file"),
            _entry("/workspace/out/a.", entry_type="file"),
        ]
        with patch.object(file_mod, "_is_directory_trailing_dot_space_insensitive", return_value=True):
            res_dot = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(tmp_path / "w32")], sandbox=mock_dot)
        assert res_dot.exit_code != 0 and "same Win32 destination" in res_dot.output

        # Single trailing-dot/space or Win32 device/ADS entry must be rejected before overwriting local 'report'.
        w32_single = tmp_path / "w32_single"
        w32_single.mkdir()
        (w32_single / "report").write_bytes(b"do-not-clobber")
        for bad_remote in ("/workspace/out/report.", "/workspace/out/report "):
            mock_s = MagicMock()
            mock_s.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
            mock_s.files.list_directory.return_value = [_entry(bad_remote, entry_type="file")]
            with patch.object(file_mod, "_is_directory_trailing_dot_space_insensitive", return_value=True):
                res_s = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(w32_single)], sandbox=mock_s)
            assert res_s.exit_code != 0 and "same Win32 destination" in res_s.output
            mock_s.files.read_bytes_stream.assert_not_called()
        assert (w32_single / "report").read_bytes() == b"do-not-clobber"

        for win_bad, substr in [
            ("/workspace/out/report.", "Win32 destination"),
            ("/workspace/out/NUL.txt", "reserved Win32 device name"),
            ("/workspace/out/COM1", "reserved Win32 device name"),
            ("/workspace/out/alt:stream", "alternate-data-stream"),
        ]:
            mock_w = MagicMock()
            mock_w.files.get_file_info.return_value = {"/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)}
            mock_w.files.list_directory.return_value = [_entry(win_bad, entry_type="file")]
            with patch.object(file_mod, "_is_windows_local_destination", return_value=True):
                res_w = _invoke(runner, ["file", "download", "-r", "sb-1", "/workspace/out", str(w32_single)], sandbox=mock_w)
            assert res_w.exit_code != 0 and substr in res_w.output
            mock_w.files.read_bytes_stream.assert_not_called()


def test_non_dir_fd_fallback_rejects_identity_changes(tmp_path: Path) -> None:
    root = tmp_path / "root"
    root.mkdir()
    (root / "f.txt").write_bytes(b"x")
    real_fstat = os.fstat
    swapped = lambda fd: type("S", (), {**{k: getattr(real_fstat(fd), k) for k in ("st_mode", "st_dev")}, "st_ino": real_fstat(fd).st_ino + 1})()  # noqa: E731
    with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(file_mod.os, "fstat", swapped):
        with pytest.raises(Exception, match="changed during open"):
            file_mod._open_rel_regular_file(None, root.resolve(), ("f.txt",), str(root))

    dest = (tmp_path / "dest").resolve()
    (dest / "sub").mkdir(parents=True)
    (dest / "sub" / "f.txt").write_bytes(b"orig")

    real_lstat, seen = os.lstat, []

    def _lstat(path, *a, **k):
        st = real_lstat(path, *a, **k)
        if Path(path) != dest / "sub":
            return st
        ino = st.st_ino + (1 if seen else 0)  # parent identity changes after staging
        return type("S", (), {"st_mode": st.st_mode, "st_dev": st.st_dev, "st_ino": ino})()

    with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(file_mod, "_stream_remote_file", side_effect=lambda *_a, **_k: seen.append(1)), patch.object(file_mod.os, "lstat", _lstat):
        with pytest.raises(Exception, match="changed during download"):
            file_mod._stage_and_replace_confined_file(
                MagicMock(), "/r/sub/f.txt", None, dest, ("sub", "f.txt"), str(dest), written_dir_inodes={}, written_file_inodes={}
            )
    assert (dest / "sub" / "f.txt").read_bytes() == b"orig"
