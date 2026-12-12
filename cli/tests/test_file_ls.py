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

    with (
        patch("opensandbox_cli.main.resolve_config", return_value=ctx.resolved_config),
        patch("opensandbox_cli.main.ClientContext", return_value=ctx),
    ):
        return runner.invoke(cli, args, catch_exceptions=False)


@pytest.fixture()
def runner() -> CliRunner:
    return CliRunner()


class TestFileLs:
    def test_help_lists_ls_and_depth_option(self, runner: CliRunner) -> None:
        help_res = runner.invoke(cli, ["file", "--help"])
        assert help_res.exit_code == 0
        assert "ls" in help_res.output

        ls_help = runner.invoke(cli, ["file", "ls", "--help"])
        assert ls_help.exit_code == 0
        assert "--depth" in ls_help.output
        assert "-d" in ls_help.output

    def test_ls_defaults_path_to_dot_sorts_and_preserves_raw_json(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/src", entry_type="directory", size=0, mode=755),
            _entry("/workspace/app.py", entry_type="file", size=2048, mode=644),
        ]

        result = _invoke(runner, ["file", "ls", "sb-1", "-o", "json"], sandbox=mock_sb)
        assert result.exit_code == 0
        mock_sb.files.list_directory.assert_called_once_with(
            DirectoryListEntry(path=".", depth=None)
        )
        data = json.loads(result.stdout)
        assert [row["path"] for row in data] == ["/workspace/app.py", "/workspace/src"]
        assert [row["entry_type"] for row in data] == ["file", "directory"]
        assert [row["size"] for row in data] == [2048, 0]
        assert [row["mode"] for row in data] == [644, 755]
        mock_sb.close.assert_called_once()

    @pytest.mark.parametrize("depth_flag", ["--depth", "-d"])
    def test_ls_passes_custom_path_and_depth_and_formats_table_and_yaml(
        self, runner: CliRunner, depth_flag: str
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.return_value = [
            _entry("/workspace/src/sub", entry_type="directory", size=0, mode=755),
            _entry("/workspace/src/main.py", entry_type="file", size=2048, mode=644),
            _entry("/workspace/src/tiny.txt", entry_type="file", size=99, mode=600),
        ]

        table_res = _invoke(
            runner,
            ["file", "ls", "sb-1", "/workspace/src", depth_flag, "2", "-o", "table"],
            sandbox=mock_sb,
            output_format="table",
        )
        assert table_res.exit_code == 0
        assert "/workspace/src/sub/" in table_res.stdout
        assert "/workspace/src/main.py" in table_res.stdout
        assert "2.0 KiB" in table_res.stdout
        assert "99 B" in table_res.stdout
        assert "0755" in table_res.stdout
        assert "0644" in table_res.stdout
        assert "0600" in table_res.stdout
        mock_sb.files.list_directory.assert_called_with(
            DirectoryListEntry(path="/workspace/src", depth=2)
        )

        yaml_res = _invoke(
            runner,
            ["file", "ls", "sb-1", "/workspace/src", "-d", "1", "-o", "yaml"],
            sandbox=mock_sb,
        )
        assert yaml_res.exit_code == 0
        parsed = yaml.safe_load(yaml_res.stdout)
        assert [p["path"] for p in parsed] == [
            "/workspace/src/main.py",
            "/workspace/src/sub",
            "/workspace/src/tiny.txt",
        ]
        assert parsed[0]["size"] == 2048 and parsed[0]["mode"] == 644
        mock_sb.files.list_directory.assert_called_with(
            DirectoryListEntry(path="/workspace/src", depth=1)
        )

    @pytest.mark.parametrize("fmt", ["json", "yaml", "table"])
    def test_ls_empty_directory_and_depth_zero_distinction(
        self, runner: CliRunner, fmt: str
    ) -> None:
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

        depth_zero_res = _invoke(
            runner,
            ["file", "ls", "sb-1", "/nonempty", "--depth", "0", "-o", fmt],
            sandbox=mock_sb,
        )
        assert depth_zero_res.exit_code == 0
        if fmt == "json":
            assert json.loads(depth_zero_res.stdout) == []
        elif fmt == "yaml":
            assert yaml.safe_load(depth_zero_res.stdout) == []
        else:
            assert "No child entries listed (--depth 0)." in depth_zero_res.stdout
            assert "Directory is empty." not in depth_zero_res.stdout

    @pytest.mark.parametrize(
        ("args", "expected_msg"),
        [
            (["file", "ls", "sb-1", "   "], "Path cannot be empty"),
            (["file", "ls", "sb-1", "/workspace", "--depth", "-1"], "is not in the range"),
        ],
    )
    def test_ls_rejects_invalid_arguments(
        self, runner: CliRunner, args: list[str], expected_msg: str
    ) -> None:
        mock_sb = MagicMock()
        result = _invoke(runner, args, sandbox=mock_sb)
        assert result.exit_code != 0
        assert expected_msg in result.output
        mock_sb.files.list_directory.assert_not_called()

    def test_ls_propagates_sdk_error_and_closes_sandbox(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.files.list_directory.side_effect = SandboxApiException(
            "directory not found: /missing", status_code=404
        )

        result = _invoke(runner, ["file", "ls", "sb-1", "/missing"], sandbox=mock_sb)
        assert result.exit_code != 0
        assert "directory not found: /missing" in result.output
        mock_sb.close.assert_called_once()
