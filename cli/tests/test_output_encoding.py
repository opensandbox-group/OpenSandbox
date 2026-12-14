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

"""Regression guard: CLI output must survive streams that cannot encode emoji.

Legacy Windows code pages (cp936/cp1252, ...) and POSIX ``C`` locales cannot
represent the emoji and box-drawing characters the CLI prints. Streams that
cannot represent a character must escape it (``backslashreplace``) instead of
raising ``UnicodeEncodeError`` or substituting ``?``.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path
from unittest.mock import MagicMock, patch

import pytest
import yaml
from click.testing import CliRunner, Result

from opensandbox_cli import main as cli_main
from opensandbox_cli.main import cli
from opensandbox_cli.output import OutputFormatter


def _gbk_runner() -> CliRunner:
    """Return a runner whose captured output uses a legacy Windows code page."""
    return CliRunner(charset="gbk")


class TestNonUtf8Streams:
    @pytest.mark.parametrize("charset", ["gbk", "cp1252"])
    def test_help_output_is_not_aborted(self, charset: str) -> None:
        runner = CliRunner(charset=charset)

        root_help = runner.invoke(cli, ["--help"])
        assert root_help.exit_code == 0
        assert "Usage:" in root_help.output

        config_help = runner.invoke(cli, ["config", "--help"])
        assert config_help.exit_code == 0
        assert "Manage CLI configuration" in config_help.output

    def test_config_messages_are_not_aborted(self, tmp_path: Path) -> None:
        runner = _gbk_runner()
        cfg_path = tmp_path / "config.toml"

        init = runner.invoke(cli, ["--config", str(cfg_path), "config", "init"])
        assert init.exit_code == 0
        assert cfg_path.exists()
        assert "Config file created" in init.output

        set_result = runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "connection.domain", "team.host"],
        )
        assert set_result.exit_code == 0
        assert 'domain = "team.host"' in cfg_path.read_text(encoding="utf-8")

    def test_utf8_streams_still_render_emoji(self, tmp_path: Path) -> None:
        result = CliRunner().invoke(
            cli, ["--config", str(tmp_path / "config.toml"), "config", "init"]
        )

        assert result.exit_code == 0
        assert "\u2705" in result.output

    @pytest.mark.parametrize(
        ("charset", "name"),
        [("ascii", "caf\u00e9"), ("gbk", "img-\U0001f680"), ("utf-8", "img-\U0001f680")],
    )
    def test_json_output_round_trips(
        self, tmp_path: Path, charset: str, name: str
    ) -> None:
        cfg_path = str(tmp_path / f"{name}.toml")
        result = CliRunner(charset=charset).invoke(
            cli, ["--config", cfg_path, "config", "show", "-o", "json"]
        )

        assert result.exit_code == 0
        assert json.loads(result.stdout)["config_path"] == cfg_path
        if charset == "utf-8":
            assert name in result.stdout

    def test_yaml_output_round_trips_on_gbk(self, tmp_path: Path) -> None:
        runner = _gbk_runner()
        cfg_path = tmp_path / "config.toml"
        runner.invoke(cli, ["--config", str(cfg_path), "config", "init"])
        value = "img-\u2705"
        set_result = runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "defaults.image", value],
        )
        assert set_result.exit_code == 0

        result = runner.invoke(
            cli, ["--config", str(cfg_path), "config", "show", "-o", "yaml"]
        )

        assert result.exit_code == 0
        assert "\u2705" not in result.output
        assert yaml.safe_load(result.output)["default_image"] == value


def _invoke_on_gbk(args: list[str], sandbox: MagicMock) -> Result:
    """Run the CLI against a mocked SDK with a gbk output stream."""
    ctx = MagicMock()
    ctx.resolved_config = {"color": False}
    ctx.make_output.side_effect = lambda fmt: OutputFormatter(fmt, color=False)
    ctx.connect_sandbox.return_value = sandbox
    runner = CliRunner(charset="gbk")
    with patch("opensandbox_cli.main.resolve_config", return_value={}), patch(
        "opensandbox_cli.main.ClientContext", return_value=ctx
    ):
        return runner.invoke(cli, args, catch_exceptions=False)


class TestPayloadOutputIsLossless:
    """Payload writes must not degrade to ``?`` on non-UTF-8 streams."""

    def test_file_cat_streams_payload_without_loss(self) -> None:
        sandbox = MagicMock()
        sandbox.files.read_file.return_value = "file \u2705"
        result = _invoke_on_gbk(["file", "cat", "sb-1", "/note.txt"], sandbox)

        assert result.exit_code == 0
        assert result.output == "file \\u2705"


class _RecordingStream:
    """Stand-in for a text stream whose error handler can be reconfigured."""

    def __init__(self, encoding: str) -> None:
        self.encoding = encoding
        self.errors: str | None = None
        self.reconfigured: list[dict[str, str]] = []

    def reconfigure(self, **kwargs: str) -> None:
        self.reconfigured.append(kwargs)


def test_only_unencodable_streams_are_reconfigured(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    stdout = _RecordingStream("utf-8")
    stderr = _RecordingStream("gbk")
    monkeypatch.setattr(sys, "stdout", stdout)
    monkeypatch.setattr(sys, "stderr", stderr)

    cli_main._configure_output_streams()

    assert stdout.reconfigured == []
    assert stderr.reconfigured == [{"errors": "backslashreplace"}]
