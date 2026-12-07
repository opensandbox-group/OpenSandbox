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

import json
import os
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import MagicMock, patch

import pytest
import yaml
from click.testing import CliRunner
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo

from opensandbox_cli.main import cli
from opensandbox_cli.output import OutputFormatter

_TS = datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc)


def _entry(
    path: str,
    *,
    entry_type: str = "file",
    size: int = 10,
    mode: int = 644,
    owner: str = "root",
    group: str = "root",
) -> EntryInfo:
    return EntryInfo(
        path=path,
        type=entry_type,
        mode=mode,
        owner=owner,
        group=group,
        size=size,
        modified_at=_TS,
        created_at=_TS,
    )


def _invoke(
    runner: CliRunner,
    args: list[str],
    *,
    sandbox: MagicMock | None = None,
    output_format: str = "json",
):
    ctx = MagicMock()
    ctx.resolved_config = {
        "api_key": "test-key",
        "domain": "localhost:8080",
        "protocol": "http",
        "request_timeout": 30,
        "use_server_proxy": False,
        "color": False,
        "default_image": None,
        "default_timeout": None,
    }
    ctx.config_path = Path("/tmp/mock-config.toml")
    ctx.cli_overrides = {}
    ctx.output = OutputFormatter(output_format, color=False)

    def _make_output(fmt: str) -> OutputFormatter:
        formatter = OutputFormatter(fmt, color=False)
        ctx.output = formatter
        return formatter

    ctx.make_output.side_effect = _make_output
    ctx.connect_sandbox.return_value = sandbox or MagicMock()
    ctx.close = MagicMock()

    with patch("opensandbox_cli.main.resolve_config", return_value=ctx.resolved_config), patch(
        "opensandbox_cli.main.ClientContext", return_value=ctx
    ):
        return runner.invoke(cli, args, catch_exceptions=False)


@pytest.fixture()
def runner() -> CliRunner:
    return CliRunner()


class TestFileLs:
    def test_help_lists_ls_and_recursive_options(self, runner: CliRunner) -> None:
        help_res = runner.invoke(cli, ["file", "--help"])
        assert help_res.exit_code == 0
        assert "ls" in help_res.output

        ls_help = runner.invoke(cli, ["file", "ls", "--help"])
        assert ls_help.exit_code == 0
        assert "--depth" in ls_help.output

        up_help = runner.invoke(cli, ["file", "upload", "--help"])
        assert up_help.exit_code == 0
        assert "--recursive" in up_help.output

        dl_help = runner.invoke(cli, ["file", "download", "--help"])
        assert dl_help.exit_code == 0
        assert "--recursive" in dl_help.output

    def test_ls_defaults_path_to_dot_and_formats_json(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/app.py", entry_type="file", size=42),
            _entry("/workspace/src", entry_type="directory", size=0, mode=755),
        ]

        result = _invoke(runner, ["file", "ls", "sb-1", "-o", "json"], sandbox=mock_sb)
        assert result.exit_code == 0
        mock_sb.files.list_directory.assert_called_once_with(
            DirectoryListEntry(path=".", depth=None)
        )
        data = json.loads(result.stdout)
        assert [row["path"] for row in data] == ["/workspace/app.py", "/workspace/src"]
        assert [row["entry_type"] for row in data] == ["file", "directory"]
        mock_sb.close.assert_called_once()

    def test_ls_passes_custom_path_and_depth_and_formats_table_and_yaml(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/src/main.py", entry_type="file", size=99)
        ]

        table_res = _invoke(
            runner,
            ["file", "ls", "sb-1", "/workspace/src", "--depth", "2", "-o", "table"],
            sandbox=mock_sb,
            output_format="table",
        )
        assert table_res.exit_code == 0
        assert "/workspace/src/main.py" in table_res.stdout
        assert "file" in table_res.stdout
        mock_sb.files.list_directory.assert_called_with(
            DirectoryListEntry(path="/workspace/src", depth=2)
        )

        yaml_res = _invoke(
            runner,
            ["file", "ls", "sb-1", "/workspace/src", "-o", "yaml"],
            sandbox=mock_sb,
        )
        assert yaml_res.exit_code == 0
        parsed = yaml.safe_load(yaml_res.stdout)
        assert parsed[0]["path"] == "/workspace/src/main.py"

    @pytest.mark.parametrize("fmt", ["json", "yaml", "table"])
    def test_ls_empty_directory(self, runner: CliRunner, fmt: str) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.return_value = []

        result = _invoke(
            runner, ["file", "ls", "sb-1", "/empty", "-o", fmt], sandbox=mock_sb
        )
        assert result.exit_code == 0
        if fmt == "json":
            assert json.loads(result.stdout) == []
        elif fmt == "yaml":
            assert yaml.safe_load(result.stdout) == []
        else:
            assert "Directory is empty." in result.stdout

    def test_ls_rejects_blank_path(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(runner, ["file", "ls", "sb-1", "   "], sandbox=mock_sb)
        assert result.exit_code != 0
        assert "Path cannot be empty" in result.output
        mock_sb.files.list_directory.assert_not_called()


class TestRecursiveUpload:
    def test_upload_directory_without_recursive_fails_clearly(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "mydir"
        src_dir.mkdir()
        mock_sb = MagicMock()

        result = _invoke(
            runner,
            ["file", "upload", "sb-1", str(src_dir), "/workspace/mydir"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "-r / --recursive" in result.output
        mock_sb.files.write_file.assert_not_called()
        mock_sb.files.create_directories.assert_not_called()

    def test_upload_recursive_creates_empty_dirs_and_uploads_posix_paths(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "bundle"
        (src_dir / "empty_sub").mkdir(parents=True)
        (src_dir / "nested" / "deep").mkdir(parents=True)
        (src_dir / "root.txt").write_bytes(b"root-bytes")
        (src_dir / "nested" / "deep" / "code.py").write_bytes(b"print(1)\n")

        mock_sb = MagicMock()
        uploaded: dict[str, bytes] = {}

        def _capture_write(remote_path: str, data) -> None:
            uploaded[remote_path] = data.read()

        mock_sb.files.write_file.side_effect = _capture_write

        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/bundle/", "-o", "json"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0, result.output
        created_dirs = [
            entry.path for entry in mock_sb.files.create_directories.call_args.args[0]
        ]
        assert created_dirs == [
            "/workspace/bundle",
            "/workspace/bundle/empty_sub",
            "/workspace/bundle/nested",
            "/workspace/bundle/nested/deep",
        ]
        assert uploaded == {
            "/workspace/bundle/root.txt": b"root-bytes",
            "/workspace/bundle/nested/deep/code.py": b"print(1)\n",
        }
        assert json.loads(result.stdout)["status"] == "ok"
        mock_sb.close.assert_called_once()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink test")
    def test_upload_recursive_rejects_escaping_symlink_before_any_remote_writes(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        outside = tmp_path / "secret.txt"
        outside.write_text("top-secret", encoding="utf-8")
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "ok.txt").write_text("ok", encoding="utf-8")
        (src_dir / "leak.txt").symlink_to(outside)

        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/src"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "points outside" in result.output
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink test")
    def test_upload_recursive_rejects_symlink_cycle(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "src"
        sub = src_dir / "sub"
        sub.mkdir(parents=True)
        (sub / "loop").symlink_to(src_dir)

        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/src"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "cycle" in result.output.lower()
        mock_sb.files.write_file.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX literal backslash filename test")
    def test_upload_recursive_rejects_backslash_in_local_filename(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "..\\escape.txt").write_text("bad", encoding="utf-8")

        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "C:\\workspace\\dst"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "path separators are not allowed" in result.output
        mock_sb.files.write_file.assert_not_called()

    def test_upload_recursive_rejects_execd_env_var_filename(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "Outer$Inner.class").write_bytes(b"bytecode")

        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/out"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "environment variable expansion" in result.output
        mock_sb.files.write_file.assert_not_called()

    def test_upload_recursive_rejects_existing_remote_symlink_destination(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "config").write_text("new", encoding="utf-8")

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/dest": _entry(
                "/workspace/dest", entry_type="directory", mode=755
            )
        }
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/dest/config", entry_type="symlink")
        ]

        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/dest"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "remote symbolic link" in result.output.lower()
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

    def test_upload_recursive_rejects_windows_case_aliased_remote_symlink_and_drive_root(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands.file import _normalize_remote_root

        assert _normalize_remote_root("C:/") == "C:/"
        assert _normalize_remote_root("C:\\") == "C:\\"

        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "CONFIG").write_text("new", encoding="utf-8")

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "C:/": _entry("C:\\", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("C:\\config", entry_type="symlink")
        ]

        result = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "C:/"],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "remote symbolic link" in result.output.lower()
        mock_sb.files.write_file.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX dir_fd and FD leak test")
    def test_posix_dir_fd_enabled_and_no_fd_leak_on_recursive_transfers(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands.file import _SUPPORTS_DIR_FD

        assert _SUPPORTS_DIR_FD is True

        def _open_fd_count() -> int:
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
        mock_sb.files.get_file_info.side_effect = SandboxApiException(
            message="file not found", status_code=404
        )

        before = _open_fd_count()
        up_res = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/dst"],
            sandbox=mock_sb,
        )
        assert up_res.exit_code == 0, up_res.output
        assert _open_fd_count() == before

    def test_upload_recursive_rejects_windows_case_colliding_destinations_before_writes(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        src_dir = tmp_path / "src"
        src_dir.mkdir()
        real_file = src_dir / "real.txt"
        real_file.write_bytes(b"hello")
        file_stat = os.lstat(real_file)

        class _FakeEntry:
            def __init__(self, name: str, st: os.stat_result) -> None:
                self.name = name
                self._st = st

            def stat(self, *, follow_symlinks: bool = True) -> os.stat_result:
                return self._st

        class _FakeScandir:
            def __init__(self, entries: list[_FakeEntry]) -> None:
                self._entries = entries

            def __enter__(self) -> list[_FakeEntry]:
                return self._entries

            def __exit__(self, *args) -> None:
                return None

        fake_entries = [
            _FakeEntry("A.txt", file_stat),
            _FakeEntry("a.txt", file_stat),
        ]

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.side_effect = SandboxApiException(
            message="not found", status_code=404
        )

        with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
            file_mod.os, "scandir", return_value=_FakeScandir(fake_entries)
        ):
            res_win = _invoke(
                runner,
                ["file", "upload", "-r", "sb-1", str(src_dir), "C:\\workspace\\dst"],
                sandbox=mock_sb,
            )
        assert res_win.exit_code != 0
        assert "Case-colliding remote upload destinations" in res_win.output
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

        # Also verify relative remote path "." when remote sandbox reports a Windows path.
        mock_sb_rel = MagicMock()
        mock_sb_rel.files.get_file_info.return_value = {
            ".": _entry("C:\\Users\\Administrator", entry_type="directory", mode=755)
        }
        with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
            file_mod.os, "scandir", return_value=_FakeScandir(fake_entries)
        ):
            res_rel = _invoke(
                runner,
                ["file", "upload", "-r", "sb-1", str(src_dir), "."],
                sandbox=mock_sb_rel,
            )
        assert res_rel.exit_code != 0
        assert "Case-colliding remote upload destinations" in res_rel.output
        mock_sb_rel.files.create_directories.assert_not_called()
        mock_sb_rel.files.write_file.assert_not_called()

        # Also test dir/x vs DIR/y collision via _validate_no_upload_target_collisions.
        with pytest.raises(Exception, match="Case-colliding remote upload destinations"):
            file_mod._validate_no_upload_target_collisions(
                ["C:\\dst", "C:\\dst\\dir", "C:\\dst\\DIR"],
                ["C:\\dst\\dir\\x.txt", "C:\\dst\\DIR\\y.txt"],
                case_insensitive=True,
                remote_display="C:\\dst",
            )
        # POSIX remote targets remain case-sensitive and allow A.txt + a.txt.
        file_mod._validate_no_upload_target_collisions(
            ["/workspace/dst", "/workspace/dst/dir", "/workspace/dst/DIR"],
            ["/workspace/dst/A.txt", "/workspace/dst/a.txt"],
            case_insensitive=False,
            remote_display="/workspace/dst",
        )

    @pytest.mark.parametrize(
        ("first_name", "second_name"),
        [
            ("a", "a."),
            ("a", "a.."),
            ("a", "a "),
            ("A.", "a "),
            (".hidden", ".hidden."),
        ],
    )
    def test_upload_recursive_rejects_windows_trailing_dot_and_space_aliases(
        self,
        runner: CliRunner,
        tmp_path: Path,
        first_name: str,
        second_name: str,
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        src_dir = tmp_path / "src"
        src_dir.mkdir()

        if os.name != "nt":
            (src_dir / first_name).write_bytes(b"first")
            (src_dir / second_name).write_bytes(b"second")
            mock_sb = MagicMock()
            mock_sb.files.get_file_info.side_effect = SandboxApiException(
                message="not found", status_code=404
            )
            res = _invoke(
                runner,
                ["file", "upload", "-r", "sb-1", str(src_dir), "C:\\workspace\\dst"],
                sandbox=mock_sb,
            )
            assert res.exit_code != 0
            assert "alias to the same Win32 path" in res.output
            mock_sb.files.create_directories.assert_not_called()
            mock_sb.files.write_file.assert_not_called()

        # Cross-platform check including directory component aliases and invalid dot/space-only names.
        with pytest.raises(Exception, match="alias to the same Win32 path"):
            file_mod._validate_no_upload_target_collisions(
                ["C:\\dst"],
                [f"C:\\dst\\{first_name}", f"C:\\dst\\{second_name}"],
                case_insensitive=True,
                remote_display="C:\\dst",
            )
        with pytest.raises(Exception, match="alias to the same Win32 path"):
            file_mod._validate_no_upload_target_collisions(
                ["C:\\dst", "C:\\dst\\dir", "C:\\dst\\dir."],
                ["C:\\dst\\dir\\x.txt", "C:\\dst\\dir.\\y.txt"],
                case_insensitive=True,
                remote_display="C:\\dst",
            )
        for bad_only in ("...", "   ", ".. "):
            with pytest.raises(Exception, match="consists only of dots or spaces"):
                file_mod._validate_no_upload_target_collisions(
                    ["C:\\dst"],
                    [f"C:\\dst\\{bad_only}"],
                    case_insensitive=True,
                    remote_display="C:\\dst",
                )

    @pytest.mark.skipif(os.name == "nt", reason="POSIX trailing-dot filename test")
    def test_upload_recursive_rejects_trailing_dot_over_existing_windows_remote_symlink(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "config.").write_bytes(b"payload")

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "C:\\dest": _entry("C:\\dest", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("C:\\dest\\config", entry_type="symlink")
        ]

        res = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), "C:\\dest"],
            sandbox=mock_sb,
        )
        assert res.exit_code != 0
        assert "remote symbolic link" in res.output.lower()
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()

    def test_upload_recursive_probes_missing_slash_rooted_targets_for_windows(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        src_dir = tmp_path / "src"
        src_dir.mkdir()
        real_file = src_dir / "real.txt"
        real_file.write_bytes(b"hello")
        file_stat = os.lstat(real_file)

        class _FakeEntry:
            def __init__(self, name: str, st: os.stat_result) -> None:
                self.name = name
                self._st = st

            def stat(self, *, follow_symlinks: bool = True) -> os.stat_result:
                return self._st

        class _FakeScandir:
            def __init__(self, entries: list[_FakeEntry]) -> None:
                self._entries = entries

            def __enter__(self) -> list[_FakeEntry]:
                return self._entries

            def __exit__(self, *args) -> None:
                return None

        # 1) Both /workspace and /workspace/new are 404; '.' probe reveals Windows C:\workspace.
        for pair, expected_msg in (
            (["A.txt", "a.txt"], "Case-colliding remote upload destinations"),
            (["a", "a."], "alias to the same Win32 path"),
        ):
            fake_entries = [_FakeEntry(n, file_stat) for n in pair]
            mock_sb_missing = MagicMock()

            def _missing_then_win_cwd(paths: list[str]):
                if paths == ["."]:
                    return {
                        ".": _entry(
                            "C:\\workspace", entry_type="directory", mode=755
                        )
                    }
                raise SandboxApiException(message="not found", status_code=404)

            mock_sb_missing.files.get_file_info.side_effect = _missing_then_win_cwd

            with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
                file_mod.os, "scandir", return_value=_FakeScandir(fake_entries)
            ):
                res = _invoke(
                    runner,
                    ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/new"],
                    sandbox=mock_sb_missing,
                )
            assert res.exit_code != 0
            assert expected_msg in res.output
            mock_sb_missing.files.create_directories.assert_not_called()
            mock_sb_missing.files.write_file.assert_not_called()

        # 2) Existing /workspace ancestor returns C:\workspace directly while /workspace/new is 404.
        mock_sb_anc = MagicMock()

        def _existing_win_parent(paths: list[str]):
            if paths == ["/workspace"]:
                return {
                    "/workspace": _entry(
                        "C:\\workspace", entry_type="directory", mode=755
                    )
                }
            raise SandboxApiException(message="not found", status_code=404)

        mock_sb_anc.files.get_file_info.side_effect = _existing_win_parent
        with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
            file_mod.os,
            "scandir",
            return_value=_FakeScandir(
                [_FakeEntry("A.txt", file_stat), _FakeEntry("a.txt", file_stat)]
            ),
        ):
            res_anc = _invoke(
                runner,
                ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/new"],
                sandbox=mock_sb_anc,
            )
        assert res_anc.exit_code != 0
        assert "Case-colliding remote upload destinations" in res_anc.output
        mock_sb_anc.files.create_directories.assert_not_called()
        mock_sb_anc.files.write_file.assert_not_called()

        # 3) On a POSIX sandbox ('.' -> '/workspace'), missing /workspace/new allows A.txt + a.txt and a + a.
        import io

        posix_entries = [
            _FakeEntry("A.txt", file_stat),
            _FakeEntry("a.txt", file_stat),
            _FakeEntry("a", file_stat),
            _FakeEntry("a.", file_stat),
        ]
        mock_sb_posix = MagicMock()
        uploaded_posix: list[str] = []
        mock_sb_posix.files.write_file.side_effect = (
            lambda rp, data: uploaded_posix.append(rp)
        )

        def _missing_then_posix_cwd(paths: list[str]):
            if paths == ["."]:
                return {
                    ".": _entry("/workspace", entry_type="directory", mode=755)
                }
            raise SandboxApiException(message="not found", status_code=404)

        mock_sb_posix.files.get_file_info.side_effect = _missing_then_posix_cwd
        with patch.object(file_mod, "_SUPPORTS_DIR_FD", False), patch.object(
            file_mod.os, "scandir", return_value=_FakeScandir(posix_entries)
        ), patch.object(
            file_mod,
            "_open_rel_regular_file",
            side_effect=lambda *_a, **_kw: io.BytesIO(b"ok"),
        ):
            res_posix = _invoke(
                runner,
                ["file", "upload", "-r", "sb-1", str(src_dir), "/workspace/new"],
                sandbox=mock_sb_posix,
            )
        assert res_posix.exit_code == 0, res_posix.output
        assert sorted(uploaded_posix) == [
            "/workspace/new/A.txt",
            "/workspace/new/a",
            "/workspace/new/a.",
            "/workspace/new/a.txt",
        ]

    @pytest.mark.parametrize(
        ("remote_target", "info_entries", "expected_fragment"),
        [
            (
                "/workspace/link/new",
                {
                    "/workspace": ("directory", "/workspace"),
                    "/workspace/link": ("symlink", "/workspace/link"),
                },
                "symbolic link ancestor '/workspace/link'",
            ),
            (
                "/workspace/link/existing",
                {
                    "/workspace": ("directory", "/workspace"),
                    "/workspace/link": ("symlink", "/workspace/link"),
                    "/workspace/link/existing": ("directory", "/workspace/link/existing"),
                },
                "symbolic link ancestor '/workspace/link'",
            ),
            (
                "link/new",
                {
                    "link": ("symlink", "/workspace/link"),
                },
                "symbolic link ancestor 'link'",
            ),
            (
                "~/link/new",
                {
                    "~": ("directory", "/home/user"),
                    "~/link": ("symlink", "/home/user/link"),
                },
                "symbolic link ancestor '~/link'",
            ),
            (
                "/workspace/missing/../link/new",
                {
                    "/workspace": ("directory", "/workspace"),
                    "/workspace/link": ("symlink", "/workspace/link"),
                },
                "symbolic link ancestor",
            ),
            (
                "C:\\workspace\\link\\new",
                {
                    "C:\\workspace": ("directory", "C:\\workspace"),
                    "C:\\workspace\\link": ("symlink", "C:\\workspace\\link"),
                },
                "symbolic link ancestor 'C:\\workspace\\link'",
            ),
            (
                "$TARGET_ROOT/new",
                {
                    "$TARGET_ROOT": ("directory", "/workspace/link/sub"),
                    "/workspace": ("directory", "/workspace"),
                    "/workspace/link": ("symlink", "/workspace/link"),
                },
                "symbolic link ancestor '/workspace/link'",
            ),
            (
                "/workspace/file.txt/new",
                {
                    "/workspace": ("directory", "/workspace"),
                    "/workspace/file.txt": ("file", "/workspace/file.txt"),
                },
                "non-directory ancestor '/workspace/file.txt'",
            ),
        ],
    )
    def test_upload_recursive_rejects_symlink_or_non_dir_in_remote_root_ancestors(
        self,
        runner: CliRunner,
        tmp_path: Path,
        remote_target: str,
        info_entries: dict[str, tuple[str, str]],
        expected_fragment: str,
    ) -> None:
        src_dir = tmp_path / "src"
        src_dir.mkdir()
        (src_dir / "hello.txt").write_bytes(b"hello")

        mock_sb = MagicMock()

        def _fake_get_info(paths: list[str]):
            p = paths[0]
            if p in info_entries:
                etype, resolved_path = info_entries[p]
                return {p: _entry(resolved_path, entry_type=etype, mode=755)}
            raise SandboxApiException(message="not found", status_code=404)

        mock_sb.files.get_file_info.side_effect = _fake_get_info

        res = _invoke(
            runner,
            ["file", "upload", "-r", "sb-1", str(src_dir), remote_target],
            sandbox=mock_sb,
        )
        assert res.exit_code != 0
        assert expected_fragment in res.output
        mock_sb.files.list_directory.assert_not_called()
        mock_sb.files.create_directories.assert_not_called()
        mock_sb.files.write_file.assert_not_called()


class TestRecursiveDownload:
    def test_download_remote_directory_without_recursive_fails_clearly(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.read_bytes_stream.side_effect = SandboxApiException(
            message="Stream file /workspace/dir failed: path is a directory: /workspace/dir",
            status_code=400,
        )
        dest = tmp_path / "out"

        result = _invoke(
            runner,
            ["file", "download", "sb-1", "/workspace/dir", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "-r / --recursive" in result.output
        assert not dest.exists()

    def test_download_to_existing_local_dir_without_recursive_fails_clearly(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        dest = tmp_path / "existing_dir"
        dest.mkdir()
        mock_sb = MagicMock()

        result = _invoke(
            runner,
            ["file", "download", "sb-1", "/workspace/file.txt", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "-r / --recursive" in result.output
        mock_sb.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_creates_empty_dirs_and_writes_files_safely(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            ".": _entry("/workspace/out", entry_type="directory", size=0, mode=755)
        }

        listings = {
            "/workspace/out": [
                _entry("/workspace/out/readme.md", entry_type="file"),
                _entry("/workspace/out/empty_dir", entry_type="directory", mode=755),
                _entry("/workspace/out/nested", entry_type="directory", mode=755),
                _entry("/workspace/out/skip_link", entry_type="symlink"),
            ],
            "/workspace/out/empty_dir": [],
            "/workspace/out/nested": [
                _entry("/workspace/out/nested/data.bin", entry_type="file"),
            ],
        }
        mock_sb.files.list_directory.side_effect = lambda req: listings[req.path]

        streams = {
            "/workspace/out/readme.md": [b"# hello\n"],
            "/workspace/out/nested/data.bin": [b"\x00\x01", b"\x02\x03"],
        }

        class _ClosableStream:
            def __init__(self, chunks: list[bytes]) -> None:
                self._iter = iter(chunks)
                self.closed = False

            def __iter__(self):
                return self

            def __next__(self) -> bytes:
                return next(self._iter)

            def close(self) -> None:
                self.closed = True

        created_streams: list[_ClosableStream] = []

        def _open_stream(remote_path: str) -> _ClosableStream:
            s = _ClosableStream(streams[remote_path])
            created_streams.append(s)
            return s

        mock_sb.files.read_bytes_stream.side_effect = _open_stream

        dest = tmp_path / "downloaded"
        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", ".", str(dest), "-o", "json"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0, result.output
        assert (dest / "readme.md").read_bytes() == b"# hello\n"
        assert (dest / "nested" / "data.bin").read_bytes() == b"\x00\x01\x02\x03"
        assert (dest / "empty_dir").is_dir()
        assert not (dest / "skip_link").exists()
        assert all(s.closed for s in created_streams)
        assert json.loads(result.stdout)["status"] == "ok"
        assert "skipping symlink" in result.stderr

    @pytest.mark.parametrize(
        "malicious_path",
        [
            "/workspace/out/../.bashrc",
            "/workspace/out/..",
            "/workspace/out/sub/../../evil",
            "/workspace/out/..\\evil.txt",
            "/etc/passwd",
            "/workspace/out/bad\x00name",
        ],
    )
    def test_download_recursive_blocks_remote_path_traversal(
        self, runner: CliRunner, tmp_path: Path, malicious_path: str
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry(malicious_path, entry_type="file")
        ]

        dest = tmp_path / "safe_dest"
        outside_sentinel = tmp_path / ".bashrc"
        outside_sentinel.write_text("untouched", encoding="utf-8")

        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "Unsafe remote entry path" in result.output
        assert outside_sentinel.read_text(encoding="utf-8") == "untouched"
        mock_sb.files.read_bytes_stream.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink test")
    def test_download_recursive_blocks_host_symlink_escape(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        outside_dir = tmp_path / "outside"
        outside_dir.mkdir()
        dest = tmp_path / "dest"
        dest.mkdir()
        # Plant a symlink directory inside dest pointing outside dest!
        (dest / "sub").symlink_to(outside_dir)

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.side_effect = lambda req: (
            [_entry("/workspace/out/sub", entry_type="directory", mode=755)]
            if req.path == "/workspace/out"
            else [_entry("/workspace/out/sub/pwned.txt", entry_type="file")]
        )

        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "symbolic link" in result.output.lower()
        assert not (outside_dir / "pwned.txt").exists()
        mock_sb.files.read_bytes_stream.assert_not_called()

    @pytest.mark.skipif(os.name == "nt", reason="POSIX symlink test")
    def test_download_recursive_blocks_host_symlink_file_overwrite(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        victim = tmp_path / "victim.txt"
        victim.write_text("keep-me", encoding="utf-8")
        dest = tmp_path / "dest"
        dest.mkdir()
        (dest / "evil.txt").symlink_to(victim)

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/out/evil.txt", entry_type="file")
        ]

        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "symbolic link" in result.output.lower()
        assert victim.read_text(encoding="utf-8") == "keep-me"
        mock_sb.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_supports_windows_unc_remote_root(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        unc_root = "\\\\server\\share\\dir"
        unc_file = "\\\\server\\share\\dir\\hello.txt"
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            unc_root: _entry(unc_root, entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry(unc_file, entry_type="file")
        ]
        mock_sb.files.read_bytes_stream.return_value = iter([b"unc-ok"])

        dest = tmp_path / "unc_out"
        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", unc_root, str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0, result.output
        assert (dest / "hello.txt").read_bytes() == b"unc-ok"

    def test_download_recursive_rejects_execd_env_var_remote_entry(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/out/Outer$Inner.class", entry_type="file")
        ]

        dest = tmp_path / "dest"
        result = _invoke(
            runner,
            ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
            sandbox=mock_sb,
        )
        assert result.exit_code != 0
        assert "environment variable expansion" in result.output
        mock_sb.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_rejects_case_colliding_paths_on_case_insensitive_dest(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/out/A.txt", entry_type="file"),
            _entry("/workspace/out/a.txt", entry_type="file"),
        ]

        dest = tmp_path / "case_ins_dest"
        dest.mkdir()
        existing = dest / "a.txt"
        existing.write_bytes(b"keep-existing")

        with patch.object(file_mod, "_is_directory_case_insensitive", return_value=True):
            result = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
                sandbox=mock_sb,
            )

        assert result.exit_code != 0
        assert "Case-colliding remote paths" in result.output
        # Neither file was streamed and existing local file was untouched!
        mock_sb.files.read_bytes_stream.assert_not_called()
        assert existing.read_bytes() == b"keep-existing"

        # Directory vs directory case collision (dir/x and DIR/y) is also rejected before mkdir.
        mock_sb_dirs = MagicMock()
        mock_sb_dirs.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb_dirs.files.list_directory.return_value = [
            _entry("/workspace/out/dir", entry_type="directory", mode=755),
            _entry("/workspace/out/DIR", entry_type="directory", mode=755),
        ]
        dest_dirs = tmp_path / "case_ins_dirs"
        with patch.object(file_mod, "_is_directory_case_insensitive", return_value=True):
            dir_res = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest_dirs)],
                sandbox=mock_sb_dirs,
            )
        assert dir_res.exit_code != 0
        assert "Case-colliding remote paths" in dir_res.output
        assert list(dest_dirs.iterdir()) == []

    def test_download_recursive_case_sensitive_probe_and_distinct_paths(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        probe_dir = tmp_path / "probe_check"
        probe_dir.mkdir()
        is_ci_fs = file_mod._is_directory_case_insensitive(probe_dir, None)
        # Ensure probe cleaned up after itself.
        assert list(probe_dir.iterdir()) == []

        # Verify _is_directory_case_insensitive returns False when uppercased lookup raises FileNotFoundError.
        real_stat = file_mod.os.stat
        real_lstat = file_mod.os.lstat

        def _case_sensitive_stat(path, *args, **kwargs):
            name = os.path.basename(str(path))
            if name.startswith(".OSB-PROBE-"):
                raise FileNotFoundError(name)
            return real_stat(path, *args, **kwargs)

        def _case_sensitive_lstat(path, *args, **kwargs):
            name = os.path.basename(str(path))
            if name.startswith(".OSB-PROBE-"):
                raise FileNotFoundError(name)
            return real_lstat(path, *args, **kwargs)

        with patch.object(file_mod.os, "stat", side_effect=_case_sensitive_stat), patch.object(
            file_mod.os, "lstat", side_effect=_case_sensitive_lstat
        ):
            assert file_mod._is_directory_case_insensitive(probe_dir, None) is False
        assert list(probe_dir.iterdir()) == []

        if not is_ci_fs:
            # Genuinely case-sensitive POSIX filesystem (e.g. Linux ext4/tmpfs):
            # A.txt and a.txt must both download cleanly without false-positive collision!
            mock_sb = MagicMock()
            mock_sb.files.get_file_info.return_value = {
                "/workspace/out": _entry(
                    "/workspace/out", entry_type="directory", mode=755
                )
            }
            mock_sb.files.list_directory.return_value = [
                _entry("/workspace/out/A.txt", entry_type="file"),
                _entry("/workspace/out/a.txt", entry_type="file"),
            ]
            payloads = {
                "/workspace/out/A.txt": [b"UPPER"],
                "/workspace/out/a.txt": [b"lower"],
            }
            mock_sb.files.read_bytes_stream.side_effect = (
                lambda p: iter(payloads[p])
            )
            dest = tmp_path / "cs_dest"
            res = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest)],
                sandbox=mock_sb,
            )
            assert res.exit_code == 0, res.output
            assert (dest / "A.txt").read_bytes() == b"UPPER"
            assert (dest / "a.txt").read_bytes() == b"lower"
        else:
            # Host tmp_path is case-insensitive (e.g. macOS APFS / Windows NTFS):
            # 1) Sibling validator allows A.txt + a.txt when _is_directory_case_insensitive is False:
            with patch.object(
                file_mod, "_is_directory_case_insensitive", return_value=False
            ):
                file_mod._validate_no_download_sibling_collisions(
                    [
                        (_entry("/workspace/out/A.txt"), "A.txt"),
                        (_entry("/workspace/out/a.txt"), "a.txt"),
                    ],
                    root_dir_fd=None,
                    dest_root=probe_dir,
                    rel_parts=(),
                    local_root_display=str(probe_dir),
                )
            # 2) Unpatched real download onto APFS/NTFS rejects A.txt + a.txt before streaming!
            mock_sb_real = MagicMock()
            mock_sb_real.files.get_file_info.return_value = {
                "/workspace/out": _entry(
                    "/workspace/out", entry_type="directory", mode=755
                )
            }
            mock_sb_real.files.list_directory.return_value = [
                _entry("/workspace/out/A.txt", entry_type="file"),
                _entry("/workspace/out/a.txt", entry_type="file"),
            ]
            dest_real = tmp_path / "real_ci_dest"
            res_real = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest_real)],
                sandbox=mock_sb_real,
            )
            assert res_real.exit_code != 0
            assert "Case-colliding remote paths" in res_real.output
            mock_sb_real.files.read_bytes_stream.assert_not_called()

    def test_download_recursive_rejects_trailing_dot_aliases_when_win32_aliasing_active(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from opensandbox_cli.commands import file as file_mod

        mock_sb = MagicMock()
        mock_sb.files.get_file_info.return_value = {
            "/workspace/out": _entry("/workspace/out", entry_type="directory", mode=755)
        }
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/out/a", entry_type="file"),
            _entry("/workspace/out/a.", entry_type="file"),
        ]

        dest_win = tmp_path / "win32_dest"
        with patch.object(
            file_mod, "_is_directory_trailing_dot_space_insensitive", return_value=True
        ):
            res_win = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest_win)],
                sandbox=mock_sb,
            )
        assert res_win.exit_code != 0
        assert "same Win32 destination" in res_win.output
        mock_sb.files.read_bytes_stream.assert_not_called()

        if os.name != "nt":
            payloads = {
                "/workspace/out/a": [b"plain"],
                "/workspace/out/a.": [b"dotted"],
            }
            mock_sb.files.read_bytes_stream.side_effect = lambda p: iter(payloads[p])
            dest_posix = tmp_path / "posix_dot_dest"
            res_posix = _invoke(
                runner,
                ["file", "download", "-r", "sb-1", "/workspace/out", str(dest_posix)],
                sandbox=mock_sb,
            )
            assert res_posix.exit_code == 0, res_posix.output
            assert (dest_posix / "a").read_bytes() == b"plain"
            assert (dest_posix / "a.").read_bytes() == b"dotted"
