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

import asyncio
import hashlib
import json
import os
import sys
import tempfile
import time
import tracemalloc
from collections.abc import Iterator
from contextlib import contextmanager, nullcontext
from datetime import datetime, timedelta, timezone
from email.parser import BytesParser
from email.policy import default as email_policy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from io import IOBase
from pathlib import Path
from threading import Thread
from typing import Any, Literal
from unittest.mock import MagicMock, patch

import httpx
import pytest
import websockets
import yaml
from click.testing import CliRunner, Result
from opensandbox.adapters.converter.event_node import EventNode
from opensandbox.config import ConnectionConfigSync
from opensandbox.exceptions import (
    SandboxError,
    SandboxInternalException,
    SandboxTimeoutException,
)
from opensandbox.models.diagnostics import DiagnosticContent, DiagnosticContext
from opensandbox.models.execd import (
    CommandLogs,
    CommandStatus,
    Execution,
    ExecutionComplete,
    ExecutionError,
)
from opensandbox.models.sandboxes import (
    PagedSnapshotInfos,
    PaginationInfo,
    SandboxEndpoint,
    SandboxImageSpec,
    SandboxMetrics,
    SnapshotInfo,
    SnapshotStatus,
)
from opensandbox.models.templates import (
    CreateTemplateRequest,
    PagedTemplateInfos,
    TemplateInfo,
    TemplateStatus,
)
from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync
from opensandbox.sync.adapters.converter.execution_event_dispatcher import (
    ExecutionEventDispatcherSync,
)
from opensandbox.sync.adapters.filesystem_adapter import FilesystemAdapterSync

from opensandbox_cli.client import ClientContext
from opensandbox_cli.commands.terminal import (
    _connect_and_stream,
    _delete_pty_session,
    _LocalDisconnect,
    _make_stdin_reader,
    _raw_mode,
    _TerminalHeartbeatTimeout,
    stream_pty,
)
from opensandbox_cli.config import load_config_file
from opensandbox_cli.main import cli
from opensandbox_cli.output import OutputFormatter


def _build_mock_client_context(
    *,
    manager: MagicMock | None = None,
    sandbox: MagicMock | None = None,
    output_format: str = "json",
) -> MagicMock:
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
    ctx.cli_overrides = {
        "api_key": None,
        "domain": None,
        "protocol": None,
        "request_timeout": None,
        "use_server_proxy": None,
    }
    ctx.output = OutputFormatter(output_format, color=False)
    def _make_output(fmt: str) -> OutputFormatter:
        formatter = OutputFormatter(fmt, color=False)
        ctx.output = formatter
        return formatter
    ctx.make_output.side_effect = _make_output
    ctx.get_manager.return_value = manager or MagicMock()
    ctx.connect_sandbox.return_value = sandbox or MagicMock()
    ctx.connection_config = MagicMock()
    ctx.close = MagicMock()
    return ctx


def _invoke(
    runner: CliRunner,
    args: list[str],
    *,
    manager: MagicMock | None = None,
    sandbox: MagicMock | None = None,
    output_format: str = "json",
    input: str | bytes | None = None,
) -> Result:
    """Invoke CLI with mocked ClientContext."""
    mock_ctx = _build_mock_client_context(
        manager=manager, sandbox=sandbox, output_format=output_format
    )

    with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
         patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
        mock_resolve.return_value = mock_ctx.resolved_config
        result = runner.invoke(cli, args, input=input, catch_exceptions=False)
    return result


class TestConfigInit:
    def test_init_creates_file(self, runner: CliRunner, tmp_path: Path) -> None:
        cfg_path = tmp_path / "config.toml"
        result = runner.invoke(cli, ["--config", str(cfg_path), "config", "init"])
        assert result.exit_code == 0
        assert "Config file created" in result.output


class TestConfigShow:
    def test_show_json_output(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--api-key", "test-key", "config", "show", "-o", "json"])
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert "api_key" in data
        assert data["api_key"] == "te****ey"
        assert data["config_path"].endswith(".opensandbox/config.toml")
        assert "config_file_exists" in data

    def test_show_table_output(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--api-key", "test-key", "config", "show"])
        assert result.exit_code == 0
        assert "api_key" in result.output
        assert "test-key" not in result.output
        assert "te****ey" in result.output

    def test_global_request_timeout_flag_overrides_resolved_config(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--request-timeout", "45", "config", "show", "-o", "json"])
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["request_timeout"] == 45

    def test_global_no_color_flag_overrides_resolved_config(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--no-color", "config", "show", "-o", "json"])
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["color"] is False


class TestConfigSet:
    def test_set_uses_root_config_path(self, runner: CliRunner, tmp_path: Path) -> None:
        cfg_path = tmp_path / "custom.toml"
        runner.invoke(cli, ["--config", str(cfg_path), "config", "init"])

        result = runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "connection.domain", "team.host"],
        )

        assert result.exit_code == 0
        assert 'domain = "team.host"' in cfg_path.read_text()
        assert "Set connection.domain = team.host" in result.output

    def test_set_creates_missing_section(self, runner: CliRunner, tmp_path: Path) -> None:
        cfg_path = tmp_path / "config.toml"
        cfg_path.write_text("[connection]\n")

        result = runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "defaults.image", "python:3.12"],
        )

        assert result.exit_code == 0
        parsed = load_config_file(cfg_path)
        assert parsed["defaults"]["image"] == "python:3.12"

    def test_set_infers_scalar_types(self, runner: CliRunner, tmp_path: Path) -> None:
        cfg_path = tmp_path / "config.toml"
        cfg_path.write_text("[connection]\n")

        runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "connection.request_timeout", "45"],
        )
        runner.invoke(
            cli,
            ["--config", str(cfg_path), "config", "set", "connection.use_server_proxy", "true"],
        )

        parsed = load_config_file(cfg_path)
        assert parsed["connection"]["request_timeout"] == 45
        assert parsed["connection"]["use_server_proxy"] is True


# Sandbox commands


class TestSandboxList:
    def test_list_normalizes_state_filters_case_insensitively(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_result = MagicMock()
        mock_result.sandbox_infos = []
        mock_mgr.list_sandbox_infos.return_value = mock_result

        result = _invoke(
            runner,
            [
                "sandbox", "list", "-o", "json",
                "--state", "running", "--state", "PAUSED", "--state", "resuming",
            ],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        filt = mock_mgr.list_sandbox_infos.call_args.args[0]
        assert filt.states == ["Running", "Paused", "Resuming"]

    def test_list_rejects_unknown_state_filter(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        result = _invoke(
            runner,
            ["sandbox", "list", "--state", "runing"],
            manager=mock_mgr,
        )

        assert result.exit_code != 0
        assert "Invalid sandbox state 'runing'" in result.output
        mock_mgr.list_sandbox_infos.assert_not_called()

    def test_list_passes_user_page_through_to_sdk(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_result = MagicMock()
        mock_result.sandbox_infos = []
        mock_result.pagination.model_dump.return_value = {
            "page": 1,
            "page_size": 20,
            "total_items": 0,
            "total_pages": 0,
            "has_next_page": False,
        }
        mock_mgr.list_sandbox_infos.return_value = mock_result

        result = _invoke(
            runner,
            ["sandbox", "list", "--page", "1", "--page-size", "20", "-o", "json"],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        filt = mock_mgr.list_sandbox_infos.call_args.args[0]
        assert filt.page == 1
        data = json.loads(result.output)
        assert data["pagination"]["page"] == 1
        assert data["items"] == []


class TestSandboxCreate:
    def test_request_timeout_overflow_names_field_and_file(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        path = tmp_path / "request.json"
        path.write_text(json.dumps({"image": "alpine", "timeout": 10**20}))

        with patch("opensandbox.sync.sandbox.SandboxSync.create") as create:
            result = _invoke(runner, ["sandbox", "create", "-f", str(path)])

        assert result.exit_code == 1
        assert "timeout" in result.output
        assert str(path) in result.output
        assert "out of range" in result.output
        assert "OverflowError" not in result.output
        create.assert_not_called()

    @pytest.mark.parametrize("value", ["0s", "59s"])
    def test_create_rejects_short_timeout(self, runner: CliRunner, value: str) -> None:
        with patch("opensandbox.sync.sandbox.SandboxSync.create") as create:
            result = _invoke(
                runner, ["sandbox", "create", "--image", "alpine", "--timeout", value]
            )

        assert result.exit_code != 0
        assert "--timeout" in result.output
        assert "at least 60 seconds" in result.output
        create.assert_not_called()

    @pytest.mark.parametrize("value", [0, 59, True, "60"])
    def test_create_rejects_invalid_file_timeout(
        self, runner: CliRunner, tmp_path: Path, value: object
    ) -> None:
        path = tmp_path / "request.json"
        path.write_text(json.dumps({"image": "alpine", "timeout": value}))

        with patch("opensandbox.sync.sandbox.SandboxSync.create") as create:
            result = _invoke(runner, ["sandbox", "create", "-f", str(path)])

        assert result.exit_code == 1
        assert str(path) in result.output
        assert "timeout" in result.output
        assert "at least 60 seconds" in result.output
        create.assert_not_called()

    @pytest.mark.parametrize("from_file", [False, True])
    def test_create_rejects_inherited_short_timeout(
        self, runner: CliRunner, tmp_path: Path, from_file: bool
    ) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text('[defaults]\ntimeout = "30s"\n')
        args = ["--image", "alpine"]
        if from_file:
            path = tmp_path / "request.json"
            path.write_text(json.dumps({"image": "alpine"}))
            args = ["-f", str(path)]

        with patch("opensandbox.sync.sandbox.SandboxSync.create") as create:
            result = runner.invoke(cli, ["--config", str(cfg), "sandbox", "create", *args])

        assert result.exit_code == 1
        assert "defaults.timeout" in result.output
        assert "at least 60 seconds" in result.output
        create.assert_not_called()

    @pytest.mark.parametrize("from_file", [False, True])
    @pytest.mark.parametrize(("flag", "seconds"), [("60s", 60), ("none", None)])
    def test_create_overrides_short_default_timeout(
        self, runner: CliRunner, tmp_path: Path, from_file: bool, flag: str, seconds: int | None
    ) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text('[defaults]\ntimeout = "30s"\n')
        args = ["--image", "alpine", "--timeout", flag]
        if from_file:
            path = tmp_path / "request.json"
            path.write_text(json.dumps({"image": "alpine", "timeout": seconds}))
            args = ["-f", str(path)]

        with patch("opensandbox.sync.sandbox.SandboxSync.create") as create:
            create.return_value.id = "sb-123"
            result = runner.invoke(
                cli, ["--config", str(cfg), "sandbox", "create", *args, "--ready-timeout", "5s"]
            )

        assert result.exit_code == 0, result.output
        expected = timedelta(seconds=seconds) if seconds is not None else None
        assert create.call_args.kwargs["timeout"] == expected
        assert create.call_args.kwargs["ready_timeout"] == timedelta(seconds=5)

    def test_create_uses_config_defaults(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"
        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        mock_ctx.resolved_config["default_image"] = "python:3.12"
        mock_ctx.resolved_config["default_timeout"] = "15m"

        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(cli, ["sandbox", "create", "-o", "json"], catch_exceptions=False)

        assert result.exit_code == 0
        mock_create.assert_called_once()
        mock_sb.close.assert_called_once()
        assert mock_create.call_args.args[0] == "python:3.12"
        assert mock_create.call_args.kwargs["timeout"].total_seconds() == 900

    def test_create_requires_image_when_no_default(self, runner: CliRunner) -> None:
        result = _invoke(runner, ["sandbox", "create"])
        assert result.exit_code != 0
        assert "Sandbox image is required" in result.output

    @pytest.mark.parametrize("option", ["--template", "--snapshot-id"])
    @pytest.mark.parametrize("value", ["", " \t"])
    def test_create_rejects_blank_source_id_with_default_image(
        self, runner: CliRunner, tmp_path: Path, option: str, value: str
    ) -> None:
        config = tmp_path / "config.toml"
        config.write_text('[defaults]\nimage = "python:3.12"\n')
        with patch("opensandbox.sync.sandbox.SandboxSync") as sdk:
            result = runner.invoke(
                cli,
                ["--config", str(config), "sandbox", "create", option, value, "--timeout", "30m"],
                catch_exceptions=False,
            )

        sdk.create.assert_not_called()
        sdk.create_from_template.assert_not_called()
        assert result.exit_code != 0
        assert f"{option} must not be blank" in result.output

    def test_create_supports_timeout_none(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--image", "python:3.12", "--timeout", "none"],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert mock_create.call_args.kwargs["timeout"] is None
        data = json.loads(result.output)
        assert data["timeout"] == "manual-cleanup"

    def test_create_reports_sdk_default_timeout_when_unset(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--image", "python:3.12"],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert "timeout" not in mock_create.call_args.kwargs
        data = json.loads(result.output)
        assert data["timeout"] == "sdk-default"

    def test_create_passes_image_auth_to_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--image",
                    "private.example.com/team/app:latest",
                    "--image-auth-username",
                    "alice",
                    "--image-auth-password",
                    "secret-token",
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        image_arg = mock_create.call_args.args[0]
        assert isinstance(image_arg, SandboxImageSpec)
        assert image_arg.image == "private.example.com/team/app:latest"
        assert image_arg.auth is not None
        assert image_arg.auth.username == "alice"
        assert image_arg.auth.password == "secret-token"

    def test_create_loads_volumes_from_file(self, runner: CliRunner, tmp_path: Path) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"
        volumes_path = tmp_path / "volumes.json"
        volumes_path.write_text(json.dumps([
            {
                "name": "workdir",
                "host": {"path": "/tmp/workdir"},
                "mountPath": "/workspace",
            }
        ]))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--image", "python:3.12", "--volumes-file", str(volumes_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        volumes = mock_create.call_args.kwargs["volumes"]
        assert len(volumes) == 1
        assert volumes[0].name == "workdir"
        assert volumes[0].mount_path == "/workspace"

    @pytest.mark.parametrize(
        ("flag", "content", "message"),
        [
            ("--network-policy-file", "{not json", "Invalid JSON in network policy file"),
            ("--network-policy-file", "[]", "Network policy file"),
            (
                "--network-policy-file",
                json.dumps({"defaultAction": "deny", "egress": [{"action": "maybe", "target": "x"}]}),
                "Invalid network policy file",
            ),
            ("--volumes-file", "[oops", "Invalid JSON in volumes file"),
            ("--volumes-file", json.dumps(["workdir"]), "Invalid volume at index 0 in volumes file"),
            ("--volumes-file", json.dumps([{"name": "workdir"}]), "mountPath: Field required"),
        ],
    )
    def test_create_reports_invalid_policy_and_volume_files(
        self, runner: CliRunner, tmp_path: Path, flag: str, content: str, message: str
    ) -> None:
        path = tmp_path / "input.json"
        path.write_text(content)

        mock_ctx = _build_mock_client_context(sandbox=MagicMock())
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create") as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "--image", "python:3.12", flag, str(path)],
            )

        assert result.exit_code == 1
        assert message in result.output
        assert str(path) in result.output
        mock_create.assert_not_called()

    def test_create_builds_entrypoint_argv_from_repeated_flags(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--image",
                    "python:3.12",
                    "--entrypoint",
                    "python",
                    "--entrypoint",
                    "-m",
                    "--entrypoint",
                    "http.server",
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["entrypoint"] == [
            "python",
            "-m",
            "http.server",
        ]

    def test_create_passes_extensions_to_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--image",
                    "python:3.12",
                    "--extension",
                    "storage.id=abc123",
                    "--extension",
                    "runtime.profile=fast",
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["extensions"] == {
            "storage.id": "abc123",
            "runtime.profile": "fast",
        }

    def test_create_passes_credential_proxy_to_sdk(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"
        policy_path = tmp_path / "network-policy.json"
        policy_path.write_text(json.dumps({
            "defaultAction": "deny",
            "egress": [{"action": "allow", "target": "api.example.com"}],
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--image",
                    "python:3.12",
                    "--network-policy-file",
                    str(policy_path),
                    "--credential-proxy",
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert mock_create.call_args.kwargs["network_policy"].egress[0].target == "api.example.com"
        assert mock_create.call_args.kwargs["credential_proxy"].enabled is True

    def test_create_passes_secure_access_to_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-secure"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--image",
                    "python:3.12",
                    "--secure-access",
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        mock_sb.close.assert_called_once()
        assert mock_create.call_args.kwargs["secure_access"] is True

    @pytest.mark.parametrize("env", [None, {"K": "V"}, {"K": ""}, {"K": "a=b", "OTHER": " spaced "}])
    def test_create_from_template_calls_sdk(
        self, runner: CliRunner, tmp_path: Path, env: dict[str, str] | None
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl"
        policy_path = tmp_path / "network-policy.json"
        policy_path.write_text(json.dumps({
            "defaultAction": "deny",
            "egress": [{"action": "allow", "target": "api.example.com"}],
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox",
                    "create",
                    "-o",
                    "json",
                    "--template",
                    "tpl_abc",
                    "--timeout",
                    "30m",
                    *[arg for key, value in (env or {}).items() for arg in ("--env", f"{key}={value}")],
                    "--metadata",
                    "team=infra",
                    "--extension",
                    "storage.id=abc123",
                    "--network-policy-file",
                    str(policy_path),
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        mock_sb.close.assert_called_once()
        assert mock_create.call_args.args[0] == "tpl_abc"
        kwargs = mock_create.call_args.kwargs
        assert kwargs["timeout"].total_seconds() == 1800
        assert kwargs["metadata"] == {"team": "infra"}
        assert kwargs["extensions"] == {"storage.id": "abc123"}
        assert kwargs["network_policy"].egress[0].target == "api.example.com"
        if env is None:
            assert "env" not in kwargs
        else:
            assert kwargs["env"] == env
        data = json.loads(result.output)
        assert data["template"] == "tpl_abc"

    @pytest.mark.parametrize("option,value", [
        ("--image", "python:3.12"),
        ("--image-auth-username", "alice"),
        ("--image-auth-password", "secret"),
        ("--resource", "cpu=1"),
        ("--entrypoint", "sh"),
        ("--credential-proxy", None),
        ("--snapshot-id", "snap-1"),
    ])
    def test_create_from_template_rejects_workload_flags_with_env(
        self, runner: CliRunner, tmp_path: Path, option: str, value: str | None
    ) -> None:
        flags = [option] if value is None else [option, value]
        with patch("opensandbox.sync.sandbox.SandboxSync.create_from_template") as mock_create:
            result = _invoke(runner, [
                "sandbox", "create", "--template", "tpl_abc", "--timeout", "30m",
                "--env", "K=V", *flags,
            ])

        assert result.exit_code != 0
        assert option in result.output
        assert "cannot be combined with --template" in result.output or "mutually exclusive" in result.output
        mock_create.assert_not_called()

    def test_create_from_template_requires_timeout(self, runner: CliRunner) -> None:
        result = _invoke(runner, ["sandbox", "create", "--template", "tpl_abc"])
        assert result.exit_code != 0
        assert "--timeout is required" in result.output

    def test_create_from_template_forwards_secure_access_flag_and_file(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl-sec"
        mock_ctx = _build_mock_client_context(sandbox=mock_sb)

        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--template", "tpl_abc", "--timeout", "30m", "--secure-access"],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["secure_access"] is True

        request_path = tmp_path / "template-secure-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 1800,
            "secureAccess": True,
        }))
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["secure_access"] is True

    def test_create_from_template_secure_access_errors_clearly_on_older_sdk(
        self, runner: CliRunner
    ) -> None:
        def _legacy_create_from_template(
            template_id, *, timeout, connection_config=None, skip_health_check=False
        ):
            raise AssertionError("should not be called")

        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch(
                 "opensandbox.sync.sandbox.SandboxSync.create_from_template",
                 new=_legacy_create_from_template,
             ):
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "--template", "tpl_abc", "--timeout", "30m", "--secure-access"],
            )

        assert result.exit_code != 0
        assert "does not support template 'secure_access'" in result.output
        assert "Upgrade 'opensandbox'" in result.output

    @pytest.mark.parametrize(
        ("flags", "expected_resource_kwargs"),
        [
            ([], {}),
            (["--resource", "cpu=2"], {"resource": {"cpu": "2"}}),
            (["--inherit-snapshot-resources"], {"inherit_snapshot_resources": True}),
        ],
    )
    def test_create_from_snapshot_calls_sdk(
        self, runner: CliRunner, flags: list[str], expected_resource_kwargs: dict
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-snap"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--snapshot-id", "snap-1", "--timeout", "10m", *flags],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once_with(
            None, snapshot_id="snap-1", timeout=timedelta(minutes=10),
            connection_config=mock_ctx.connection_config, skip_health_check=False,
            **expected_resource_kwargs,
        )
        data = json.loads(result.output)
        assert data["snapshot_id"] == "snap-1"

    @pytest.mark.parametrize(
        ("flags", "message"),
        [
            (["--image", "alpine"], "requires --snapshot-id"),
            (["--template", "tpl_abc"], "requires --snapshot-id"),
            (["--snapshot-id", "snap-1", "--resource", "cpu=2"], "and --resource are mutually exclusive"),
        ],
    )
    def test_inherit_snapshot_resources_rejects_conflicts(
        self, runner: CliRunner, flags: list[str], message: str
    ) -> None:
        result = _invoke(runner, ["sandbox", "create", "--inherit-snapshot-resources", *flags])
        assert result.exit_code != 0
        assert message in result.output

    def test_create_from_file_maps_wire_request(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-file"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "image": "python:3.12",
            "timeout": 1800,
            "resourceLimits": {"cpu": "1", "memory": "2Gi"},
            "env": {"FOO": "bar"},
            "metadata": {"team": "infra"},
            "extensions": {"storage.id": "abc123"},
            "entrypoint": ["python", "-m", "http.server"],
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.args[0] == "python:3.12"
        kwargs = mock_create.call_args.kwargs
        assert kwargs["timeout"].total_seconds() == 1800
        assert kwargs["resource"] == {"cpu": "1", "memory": "2Gi"}
        assert kwargs["env"] == {"FOO": "bar"}
        assert kwargs["metadata"] == {"team": "infra"}
        assert kwargs["extensions"] == {"storage.id": "abc123"}
        assert kwargs["entrypoint"] == ["python", "-m", "http.server"]
        data = json.loads(result.output)
        assert data["request_file"] == str(request_path)
        assert data["image"] == "python:3.12"

    def test_create_from_file_with_image_auth(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-file"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "image": {
                "uri": "private.example.com/team/app:latest",
                "auth": {"username": "alice", "password": "secret-token"},
            },
            "timeout": 600,
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        image_arg = mock_create.call_args.args[0]
        assert isinstance(image_arg, SandboxImageSpec)
        assert image_arg.image == "private.example.com/team/app:latest"
        assert image_arg.auth is not None
        assert image_arg.auth.username == "alice"
        assert image_arg.auth.password == "secret-token"

    def test_create_from_file_supports_manual_cleanup(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-file"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({"image": "python:3.12", "timeout": None}))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert mock_create.call_args.kwargs["timeout"] is None
        data = json.loads(result.output)
        assert data["timeout"] == "manual-cleanup"

    @pytest.mark.parametrize("env", [None, {}, {"K": "V"}, {"K": "", "OTHER": "a=b"}])
    def test_create_from_file_with_template_calls_sdk(
        self, runner: CliRunner, tmp_path: Path, env: dict[str, str] | None
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 1800,
            "env": env,
            "metadata": {"team": "infra"},
            "extensions": {"storage.id": "abc123"},
            "networkPolicy": {
                "defaultAction": "deny",
                "egress": [{"action": "allow", "target": "api.example.com"}],
            },
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.args[0] == "tpl_abc"
        kwargs = mock_create.call_args.kwargs
        assert kwargs["timeout"].total_seconds() == 1800
        assert kwargs["metadata"] == {"team": "infra"}
        assert kwargs["extensions"] == {"storage.id": "abc123"}
        assert kwargs["network_policy"].egress[0].target == "api.example.com"
        if env is None:
            assert "env" not in kwargs
        else:
            assert kwargs["env"] == env

    @pytest.mark.parametrize("field,value", [
        ("resourceLimits", {"cpu": "1"}),
        ("resourceRequests", {"cpu": "1"}),
        ("entrypoint", ["sh"]),
        ("platform", {"os": "linux", "arch": "amd64"}),
        ("credentialProxy", True),
        ("lifecycle", {"preStart": {"command": ["echo", "hi"]}}),
        ("image", "python:3.12"),
        ("snapshotId", "snap-1"),
    ])
    def test_create_from_template_file_rejects_workload_fields_with_env(
        self, runner: CliRunner, tmp_path: Path, field: str, value: object
    ) -> None:
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc", "timeout": 1800, "env": {"K": "V"}, field: value,
        }))
        with patch("opensandbox.sync.sandbox.SandboxSync.create_from_template") as mock_create:
            result = _invoke(runner, ["sandbox", "create", "-f", str(request_path)])

        assert result.exit_code != 0
        assert f"'{field}'" in result.output or (field == "lifecycle" and "'lifecycle.preStart'" in result.output)
        assert "cannot combine 'templateId'" in result.output or "must set only one" in result.output
        mock_create.assert_not_called()

    def test_create_from_template_env_errors_clearly_on_older_sdk(
        self, runner: CliRunner
    ) -> None:
        def _legacy_create_from_template(
            template_id, *, timeout, connection_config=None, skip_health_check=False
        ):
            raise AssertionError("should not be called")

        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch(
                 "opensandbox.sync.sandbox.SandboxSync.create_from_template",
                 new=_legacy_create_from_template,
             ):
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "--template", "tpl_abc", "--timeout", "30m", "--env", "K=V"],
            )

        assert result.exit_code != 0
        assert "does not support template 'env'" in result.output
        assert "Upgrade 'opensandbox'" in result.output

    def test_create_from_template_forwards_volumes_flag_and_file(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl-vol"
        volumes_payload = [
            {
                "name": "ws",
                "pvc": {"claimName": "ws-claim", "storage": "2Gi"},
                "mountPath": "/workspace",
            }
        ]
        volumes_path = tmp_path / "volumes.json"
        volumes_path.write_text(json.dumps(volumes_payload))
        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                [
                    "sandbox", "create", "-o", "json",
                    "--template", "tpl_abc",
                    "--timeout", "30m",
                    "--volumes-file", str(volumes_path),
                ],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["volumes"][0].pvc.claim_name == "ws-claim"

        request_path = tmp_path / "template-volumes-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 1800,
            "volumes": volumes_payload,
        }))
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.kwargs["volumes"][0].name == "ws"

    @pytest.mark.parametrize(
        "flags",
        [
            ["--image", "python:3.11"],
            ["--template", ""],
            ["--snapshot-id", ""],
            ["--env", "K=V"],
            ["--inherit-snapshot-resources"],
            ["--secure-access"],
        ],
    )
    def test_create_from_file_rejects_payload_flags(
        self, runner: CliRunner, tmp_path: Path, flags: list[str]
    ) -> None:
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({"image": "python:3.12"}))

        with patch("opensandbox.sync.sandbox.SandboxSync") as sdk:
            result = _invoke(
                runner,
                ["sandbox", "create", "-f", str(request_path), *flags],
            )
        sdk.create.assert_not_called()
        sdk.create_from_template.assert_not_called()
        assert result.exit_code != 0
        assert f"--file cannot be combined with: {flags[0]}" in result.output

    def test_create_from_file_applies_default_timeout(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-file"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({"image": "python:3.12"}))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        mock_ctx.resolved_config["default_timeout"] = "15m"
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert mock_create.call_args.kwargs["timeout"].total_seconds() == 900

    def test_create_from_file_allows_secure_access_false_with_template(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 600,
            "secureAccess": False,
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_create.assert_called_once()
        assert mock_create.call_args.args[0] == "tpl_abc"


    def test_create_from_file_supports_template_idle_policy_and_rejects_hooks(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-tpl-idle"
        request_path = tmp_path / "sandbox-request.json"
        request_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 600,
            "lifecycle": {
                "idlePolicy": {
                    "idleTimeoutSeconds": 120,
                    "onIdle": "pause",
                    "wakeOnAccess": True,
                }
            },
        }))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create_from_template", return_value=mock_sb) as mock_create:
            result = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "-f", str(request_path)],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        assert mock_create.call_args.kwargs["idle_policy"].idle_timeout_seconds == 120
        mock_sb.close.assert_called_once()

        bad_path = tmp_path / "bad-template-hook.json"
        bad_path.write_text(json.dumps({
            "templateId": "tpl_abc",
            "timeout": 600,
            "lifecycle": {"preStart": {"command": ["echo", "hi"]}},
        }))
        bad_result = _invoke(runner, ["sandbox", "create", "-f", str(bad_path)])
        assert bad_result.exit_code != 0
        assert "lifecycle.preStart" in bad_result.output

    def test_create_supports_pool_ref_without_image(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-pool"
        request_path = tmp_path / "pool-request.json"
        request_path.write_text(json.dumps({"extensions": {"poolRef": "warm-pool"}}))

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        mock_ctx.resolved_config["default_image"] = "should-not-be-used:latest"
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.create", return_value=mock_sb) as mock_create:
            file_res = runner.invoke(
                cli, ["sandbox", "create", "-o", "json", "-f", str(request_path)], catch_exceptions=False
            )
            flag_res = runner.invoke(
                cli,
                ["sandbox", "create", "-o", "json", "--extension", "poolRef=warm-pool"],
                catch_exceptions=False,
            )

        assert file_res.exit_code == 0
        assert flag_res.exit_code == 0
        assert json.loads(file_res.output)["pool_ref"] == "warm-pool"
        assert json.loads(flag_res.output)["pool_ref"] == "warm-pool"
        assert [c.args[0] for c in mock_create.call_args_list] == [None, None]


def _make_template_info(phase: str = "Pending") -> TemplateInfo:
    return TemplateInfo(
        templateId="tpl_abc",
        image="python:3.12",
        publish="s3://bucket/publish",
        format="overlaybd",
        status=TemplateStatus(phase=phase),
        created_at=datetime(2026, 1, 1, tzinfo=timezone.utc),
        updated_at=datetime(2026, 1, 1, tzinfo=timezone.utc),
    )


class TestTemplateCommands:
    @pytest.mark.parametrize("publish", ["s3://bucket/publish", "oci://registry.example.com/team/templates"])
    def test_create_builds_request(self, runner: CliRunner, publish: str) -> None:
        mock_mgr = MagicMock()
        mock_mgr.create_template.return_value = _make_template_info()

        result = _invoke(
            runner,
            [
                "template",
                "create",
                "--image",
                "python:3.12",
                "--publish",
                publish,
                "--format",
                "overlaybd" if publish.startswith("oci://") else "native",
                "--resource",
                "cpu=1",
                "--entrypoint",
                "python",
                "--env",
                "FOO=bar",
                "--metadata",
                "team=infra",
                "--readiness-probe",
                "tcp://127.0.0.1:44772",
                "-o",
                "json",
            ],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        req = mock_mgr.create_template.call_args.args[0]
        assert isinstance(req, CreateTemplateRequest)
        assert req.image == "python:3.12"
        assert req.publish == publish
        assert req.format == ("overlaybd" if publish.startswith("oci://") else "native")
        assert req.resource_limits == {"cpu": "1"}
        assert req.entrypoint == ["python"]
        assert req.env == {"FOO": "bar"}
        assert req.metadata == {"team": "infra"}
        assert req.readiness is not None
        assert req.readiness.probe == "tcp://127.0.0.1:44772"
        data = json.loads(result.output)
        assert data["template_id"] == "tpl_abc"

    @pytest.mark.parametrize("publish", ["s3://bucket/publish", "oci://registry.example.com/team/templates"])
    def test_create_from_file_builds_request(
        self, runner: CliRunner, tmp_path: Path, publish: str
    ) -> None:
        mock_mgr = MagicMock()
        mock_mgr.create_template.return_value = _make_template_info()
        request_path = tmp_path / "template-request.json"
        request_path.write_text(json.dumps({
            "image": "python:3.12",
            "publish": publish,
            "format": "overlaybd" if publish.startswith("oci://") else "native",
            "resourceLimits": {"cpu": "1", "memory": "512Mi"},
            "entrypoint": ["python", "-m", "http.server"],
            "env": {"FOO": "bar"},
            "metadata": {"team": "infra"},
            "readiness": {"probe": "tcp://127.0.0.1:44772", "warmupSeconds": 90},
        }))

        result = _invoke(
            runner,
            ["template", "create", "-f", str(request_path), "-o", "json"],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        req = mock_mgr.create_template.call_args.args[0]
        assert isinstance(req, CreateTemplateRequest)
        assert req.image == "python:3.12"
        assert req.publish == publish
        assert req.format == ("overlaybd" if publish.startswith("oci://") else "native")
        assert req.resource_limits == {"cpu": "1", "memory": "512Mi"}
        assert req.entrypoint == ["python", "-m", "http.server"]
        assert req.env == {"FOO": "bar"}
        assert req.metadata == {"team": "infra"}
        assert req.readiness is not None
        assert req.readiness.probe == "tcp://127.0.0.1:44772"
        assert req.readiness.warmup_seconds == 90
        data = json.loads(result.output)
        assert data["request_file"] == str(request_path)

    @pytest.mark.parametrize(
        ("readiness", "field"),
        [
            ({"warmupSecond": 90}, "readiness.warmupSecond"),
            ({"probe": "cmd://true", "proeb": "cmd://false"}, "readiness.proeb"),
            ({"warmupSeconds": True}, "readiness.warmupSeconds"),
            ({"warmupSeconds": -1}, "readiness.warmupSeconds"),
            ({"warmupSeconds": 1.5}, "readiness.warmupSeconds"),
            ({"warmupSeconds": "1.5"}, "readiness.warmupSeconds"),
            ({"warmup_seconds": "-1"}, "readiness.warmup_seconds"),
            ({"warmup_seconds": False}, "readiness.warmup_seconds"),
            ({"warmupSeconds": True, "warmup_seconds": 30}, "readiness.warmupSeconds"),
        ],
    )
    def test_create_from_file_rejects_invalid_readiness(
        self, runner: CliRunner, tmp_path: Path, readiness: dict, field: str
    ) -> None:
        manager = MagicMock()
        path = tmp_path / "template.json"
        path.write_text(json.dumps({
            "image": "python:3.12",
            "publish": "oci://registry.example.com/team/templates",
            "readiness": readiness,
        }))

        result = _invoke(runner, ["template", "create", "-f", str(path)], manager=manager)

        assert result.exit_code == 1
        assert str(path) in result.output
        assert field in result.output
        manager.create_template.assert_not_called()

    @pytest.mark.parametrize(
        ("readiness", "seconds"),
        [
            ({}, None),
            ({"warmupSeconds": None}, None),
            ({"warmupSeconds": 0}, 0),
            ({"warmup_seconds": 30}, 30),
            ({"warmupSeconds": 60.0}, 60),
            ({"warmupSeconds": "90"}, 90),
            ({"warmupSeconds": "90.0"}, 90),
            ({"warmup_seconds": "0"}, 0),
            ({"warmup_seconds": False, "warmupSeconds": "30"}, 30),
            ({"warmupSeconds": None, "warmup_seconds": 30}, None),
            ({"warmupSeconds": 0, "warmup_seconds": -1}, 0),
            ({"warmupSeconds": 30, "warmup_seconds": "abc"}, 30),
        ],
    )
    def test_create_from_file_preserves_readiness(
        self, runner: CliRunner, tmp_path: Path, readiness: dict, seconds: int | None
    ) -> None:
        manager = MagicMock()
        manager.create_template.return_value = _make_template_info()
        path = tmp_path / "template.json"
        path.write_text(json.dumps({
            "image": "python:3.12",
            "publish": "oci://registry.example.com/team/templates",
            "readiness": readiness,
        }))

        result = _invoke(runner, ["template", "create", "-f", str(path)], manager=manager)

        assert result.exit_code == 0
        assert manager.create_template.call_args.args[0].readiness.warmup_seconds == seconds

    def test_get_list_delete_use_manager(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_mgr.get_template.return_value = _make_template_info()
        mock_mgr.list_templates.return_value = PagedTemplateInfos(
            template_infos=[_make_template_info()],
            pagination=PaginationInfo(
                page=1, page_size=20, total_items=1, total_pages=1, has_next_page=False
            ),
        )

        assert _invoke(runner, ["template", "get", "tpl_abc", "-o", "json"], manager=mock_mgr).exit_code == 0
        assert _invoke(runner, ["template", "list", "-o", "json"], manager=mock_mgr).exit_code == 0
        assert _invoke(runner, ["template", "delete", "tpl_abc"], manager=mock_mgr).exit_code == 0

        mock_mgr.get_template.assert_called_once_with("tpl_abc")
        mock_mgr.delete_template.assert_called_once_with("tpl_abc")
        mock_mgr.list_templates.assert_called_once()

    def test_get_table_includes_manifest_ref(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        info = _make_template_info("Succeeded")
        info.status = TemplateStatus(
            phase="Succeeded",
            manifestRef="s3://bucket/publish/manifest.json",
        )
        mock_mgr.get_template.return_value = info

        result = _invoke(runner, ["template", "get", "tpl_abc"], manager=mock_mgr)

        assert result.exit_code == 0
        assert "s3://bucket/publish/manifest.json" in result.output


def _make_snapshot_info(
    state: str = "Succeeded", mode: Literal["full", "rootfsOnly"] = "full"
) -> SnapshotInfo:
    return SnapshotInfo(
        id="snap-1",
        sandbox_id="sb-123",
        name="golden",
        mode=mode,
        status=SnapshotStatus(state=state),
        created_at=datetime(2026, 1, 1, tzinfo=timezone.utc),
    )


class TestSnapshotCommands:
    def test_create_calls_manager(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_mgr.create_snapshot.return_value = _make_snapshot_info()

        result = _invoke(
            runner,
            ["snapshot", "create", "sb-123", "--name", "golden", "-o", "json"],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        mock_mgr.create_snapshot.assert_called_once_with("sb-123", name="golden", mode=None)
        data = json.loads(result.output)
        assert data["id"] == "snap-1"
        assert data["mode"] == "full"

    @pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
    def test_create_passes_mode(
        self, runner: CliRunner, mode: Literal["full", "rootfsOnly"]
    ) -> None:
        mock_mgr = MagicMock()
        mock_mgr.create_snapshot.return_value = _make_snapshot_info(mode=mode)

        result = _invoke(
            runner,
            ["snapshot", "create", "sb-123", "--mode", mode, "-o", "json"],
            manager=mock_mgr,
        )

        assert result.exit_code == 0, result.output
        mock_mgr.create_snapshot.assert_called_once_with("sb-123", name=None, mode=mode)
        assert json.loads(result.output)["mode"] == mode

    def test_create_rejects_unknown_mode(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()

        result = _invoke(
            runner, ["snapshot", "create", "sb-123", "--mode", "memory"], manager=mock_mgr
        )

        assert result.exit_code != 0
        assert "--mode" in result.output
        mock_mgr.create_snapshot.assert_not_called()

    def test_get_list_delete_use_manager(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_mgr.get_snapshot.return_value = _make_snapshot_info()
        mock_mgr.list_snapshots.return_value = PagedSnapshotInfos(
            snapshot_infos=[_make_snapshot_info()],
            pagination=PaginationInfo(
                page=1, page_size=20, total_items=1, total_pages=1, has_next_page=False
            ),
        )

        assert _invoke(runner, ["snapshot", "get", "snap-1", "-o", "json"], manager=mock_mgr).exit_code == 0
        assert _invoke(
            runner,
            ["snapshot", "list", "--sandbox-id", "sb-123", "-o", "json"],
            manager=mock_mgr,
        ).exit_code == 0
        assert _invoke(runner, ["snapshot", "delete", "snap-1"], manager=mock_mgr).exit_code == 0

        mock_mgr.get_snapshot.assert_called_once_with("snap-1")
        mock_mgr.delete_snapshot.assert_called_once_with("snap-1")
        filt = mock_mgr.list_snapshots.call_args.args[0]
        assert filt.sandbox_id == "sb-123"

    def test_list_normalizes_state_filters_case_insensitively(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        mock_mgr.list_snapshots.return_value = PagedSnapshotInfos(
            snapshot_infos=[],
            pagination=PaginationInfo(
                page=1, page_size=20, total_items=0, total_pages=0, has_next_page=False
            ),
        )

        result = _invoke(
            runner,
            ["snapshot", "list", "-o", "json", "--state", "ready", "--state", "FAILED"],
            manager=mock_mgr,
        )

        assert result.exit_code == 0
        filt = mock_mgr.list_snapshots.call_args.args[0]
        assert filt.states == ["Ready", "Failed"]

    def test_list_rejects_unknown_state_filter(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        result = _invoke(
            runner,
            ["snapshot", "list", "--state", "redy"],
            manager=mock_mgr,
        )

        assert result.exit_code != 0
        assert "Invalid snapshot state 'redy'" in result.output
        mock_mgr.list_snapshots.assert_not_called()


class TestSandboxKill:
    def test_kill_multiple(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        result = _invoke(runner, ["sandbox", "kill", "id1", "id2", "-o", "json"], manager=mock_mgr)
        assert result.exit_code == 0
        assert mock_mgr.kill_sandbox.call_count == 2
        data = json.loads(result.output)
        assert data == [
            {"sandbox_id": "id1", "status": "deletion_requested"},
            {"sandbox_id": "id2", "status": "deletion_requested"},
        ]


class TestSandboxPause:
    def test_pause_reports_request_accepted(self, runner: CliRunner) -> None:
        mock_mgr = MagicMock()
        result = _invoke(runner, ["sandbox", "pause", "sb-123"], manager=mock_mgr)
        assert result.exit_code == 0
        mock_mgr.pause_sandbox.assert_called_once_with("sb-123")
        assert "Pause request accepted: sb-123" in result.output


class TestSandboxResume:
    def test_resume_uses_sdk_resume_and_waits_for_readiness(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.resume", return_value=mock_sb) as mock_resume:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(cli, ["sandbox", "resume", "sb-123"], catch_exceptions=False)

        assert result.exit_code == 0
        mock_resume.assert_called_once_with(
            "sb-123",
            connection_config=mock_ctx.connection_config,
            skip_health_check=False,
        )
        mock_sb.close.assert_called_once()
        assert "Sandbox resumed: sb-123" in result.output

    def test_resume_accepts_skip_health_check_and_timeout(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-123"

        mock_ctx = _build_mock_client_context(sandbox=mock_sb)
        with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
             patch("opensandbox.sync.sandbox.SandboxSync.resume", return_value=mock_sb) as mock_resume:
            mock_resolve.return_value = mock_ctx.resolved_config
            result = runner.invoke(
                cli,
                ["sandbox", "resume", "sb-123", "--skip-health-check", "--resume-timeout", "45s", "--timeout", "1h"],
                catch_exceptions=False,
            )

        assert result.exit_code == 0
        mock_resume.assert_called_once_with(
            "sb-123",
            connection_config=mock_ctx.connection_config,
            skip_health_check=True,
            resume_timeout=timedelta(seconds=45),
            timeout=timedelta(hours=1),
        )
        mock_sb.close.assert_called_once()


class TestSandboxMetrics:
    @pytest.mark.parametrize("fmt", ["json", "yaml"])
    def test_metrics_fetches_snapshot(self, runner: CliRunner, fmt: str) -> None:
        mock_sb = MagicMock()
        mock_sb.get_metrics.return_value = SandboxMetrics(
            cpu_count=2,
            cpu_used_percentage=12.5,
            memory_total_in_mib=1024,
            memory_used_in_mib=256,
            timestamp=1710000000000,
            cpu_nr_throttled=0,
            workload_cpu_nr_throttled=5,
            workload_cpu_throttled_usec=100,
            cpu_some_pressure_avg10=0,
            io_full_pressure_avg10=7.25,
        )

        result = _invoke(runner, ["sandbox", "metrics", "sb-1", "-o", fmt], sandbox=mock_sb)
        assert result.exit_code == 0
        data = json.loads(result.output) if fmt == "json" else yaml.safe_load(result.output)
        assert data["cpu_used_percentage"] == 12.5
        assert data["cpu_nr_throttled"] == 0
        assert data["workload_cpu_nr_throttled"] == 5
        assert data["workload_cpu_throttled_usec"] == 100
        assert "cpu_throttled_usec" not in data
        assert data["cpu_some_pressure_avg10"] == 0
        assert "mem_full_pressure_avg10" not in data
        assert data["io_full_pressure_avg10"] == 7.25

    @pytest.mark.parametrize("fmt", ["raw", "table", None])
    def test_metrics_snapshot_display(self, runner: CliRunner, fmt: str | None) -> None:
        mock_sb = MagicMock()
        mock_sb.get_metrics.return_value = SandboxMetrics(
            cpu_count=2, cpu_used_percentage=12.5, memory_total_in_mib=1024,
            memory_used_in_mib=256, timestamp=1710000000000,
            cpu_nr_throttled=5, io_full_pressure_avg10=7.25,
        )
        args = ["sandbox", "metrics", "sb-1"]
        if fmt:
            args.extend(["-o", fmt])
        result = _invoke(runner, args, sandbox=mock_sb)

        assert result.exit_code == 0
        assert result.stderr == ""
        mock_sb.get_metrics.assert_called_once_with()
        mock_sb.close.assert_called_once_with()
        if fmt == "raw":
            assert result.stdout == "[2024-03-09T16:00:00+00:00] cpu=12.50% cores=2 mem=256.00/1024.00MiB\n"
        else:
            assert "Sandbox Metrics" in result.stdout
            assert "cpu_nr_throttled" in result.stdout

    @pytest.mark.parametrize("fmt", ["json", "yaml", "raw", "table"])
    def test_metrics_watch_streams_samples(self, runner: CliRunner, fmt: str) -> None:
        class _FakeResponse:
            def __init__(self) -> None:
                self.lines = [
                    'data: {"cpu_count": 2, "cpu_used_pct": 12.5, "mem_total_mib": 1024, "mem_used_mib": 256, "timestamp": 1710000000000}',
                    "",
                    'data: {"cpu_count": 2, "cpu_used_pct": 18.0, "mem_total_mib": 1024, "mem_used_mib": 300, "timestamp": 1710000001000, "cpu_nr_throttled": 0, "cpu_throttled_usec": 0, "workload_cpu_nr_throttled": 5, "workload_cpu_throttled_usec": 100, "cpu_some_pressure_avg10": 0, "io_full_pressure_avg10": 7.25}',
                    '{"cpu_count": 2, "cpu_used_pct": 18.0, "mem_total_mib": 1024, "mem_used_mib": 300, "timestamp": 1710000002000, "cpu_some_pressure_avg10": 8.5, "mem_full_pressure_avg10": 4.25, "io_full_pressure_avg10": 3.125}',
                ]

            def __enter__(self) -> _FakeResponse:
                return self

            def __exit__(self, exc_type, exc, tb) -> None:
                return None

            def raise_for_status(self) -> None:
                return None

            def iter_lines(self):
                yield from self.lines

        mock_sb = MagicMock()
        mock_sb.metrics._httpx_client.stream.return_value = _FakeResponse()

        result = _invoke(
            runner,
            ["sandbox", "metrics", "sb-1", "--watch", "-o", fmt],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        if fmt in ("raw", "table"):
            assert result.output.splitlines() == [
                "[2024-03-09T16:00:00+00:00] cpu=12.50% cores=2 mem=256.00/1024.00MiB",
                "[2024-03-09T16:00:01+00:00] cpu=18.00% cores=2 mem=300.00/1024.00MiB",
                "[2024-03-09T16:00:02+00:00] cpu=18.00% cores=2 mem=300.00/1024.00MiB",
            ]
            return
        if fmt == "yaml":
            samples = list(yaml.safe_load_all(result.output))
            assert [sample["timestamp"] for sample in samples] == [1710000000000, 1710000001000, 1710000002000]
            assert samples[1]["cpu_nr_throttled"] == 0
            assert samples[1]["workload_cpu_throttled_usec"] == 100
            assert samples[1]["cpu_some_pressure_avg10"] == 0
            assert "mem_full_pressure_avg10" not in samples[1]
            assert samples[2]["mem_full_pressure_avg10"] == 4.25
            return

        lines = [json.loads(line) for line in result.output.strip().splitlines()]
        assert len(lines) == 3
        assert lines[0]["cpu_used_percentage"] == 12.5
        assert lines[0].keys().isdisjoint({
            "cpu_nr_throttled",
            "cpu_throttled_usec",
            "workload_cpu_nr_throttled",
            "workload_cpu_throttled_usec",
            "cpu_some_pressure_avg10",
            "mem_full_pressure_avg10",
            "io_full_pressure_avg10",
        })
        assert lines[1]["memory_used_in_mib"] == 300
        assert lines[1]["cpu_nr_throttled"] == 0
        assert lines[1]["cpu_throttled_usec"] == 0
        assert lines[1]["workload_cpu_nr_throttled"] == 5
        assert lines[1]["workload_cpu_throttled_usec"] == 100
        assert lines[1]["cpu_some_pressure_avg10"] == 0
        assert "mem_full_pressure_avg10" not in lines[1]
        assert lines[1]["io_full_pressure_avg10"] == 7.25
        assert lines[2]["mem_full_pressure_avg10"] == 4.25


class TestSandboxEndpoint:
    def test_endpoint_passes_valid_port_to_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_endpoint = MagicMock()
        mock_endpoint.model_dump.return_value = {"endpoint": "http://example.test"}
        mock_sb.get_endpoint.return_value = mock_endpoint

        result = _invoke(
            runner,
            ["sandbox", "endpoint", "sb-1", "--port", "8080", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.get_endpoint.assert_called_once_with(8080)


class TestSandboxHealth:
    @pytest.mark.parametrize("output_format", ["table", "json", "yaml"])
    def test_unhealthy_sandbox_exits_nonzero(
        self, runner: CliRunner, output_format: str
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.is_healthy.return_value = False

        result = _invoke(
            runner,
            ["sandbox", "health", "sb-1", "-o", output_format],
            sandbox=mock_sb,
            output_format=output_format,
        )

        assert result.exit_code == 1
        mock_sb.close.assert_called_once()
        if output_format == "json":
            assert json.loads(result.output)["healthy"] is False
        elif output_format == "yaml":
            assert "healthy: false" in result.output
        else:
            assert "is unhealthy" in result.output

    def test_healthy_sandbox_exits_zero(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.is_healthy.return_value = True

        result = _invoke(
            runner,
            ["sandbox", "health", "sb-1", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert json.loads(result.output)["healthy"] is True


# File commands


class TestFileCat:
    @pytest.mark.parametrize(
        ("args", "offset", "limit", "encoding", "content"),
        [
            ([], None, None, "utf-8", "hello world\n"),
            (["--limit", "1"], None, 1, "utf-8", "first"),
            (["--offset", "9"], 9, None, "utf-8", ""),
            (
                ["--offset", str(2**63 - 1), "--limit", str(2**63 - 1)],
                2**63 - 1, 2**63 - 1, "utf-8", "",
            ),
            (
                ["--offset", "2", "--limit", "2", "--encoding", "latin-1"],
                2, 2, "latin-1", "café\nlast",
            ),
        ],
    )
    def test_cat_outputs_content(
        self,
        runner: CliRunner,
        args: list[str],
        offset: int | None,
        limit: int | None,
        encoding: str,
        content: str,
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.files.read_file.return_value = content
        result = _invoke(
            runner,
            ["file", "cat", "sb-1", "/tmp/log", *args],
            sandbox=mock_sb,
            output_format="table",
        )
        assert result.exit_code == 0
        assert result.output == content
        mock_sb.files.read_file.assert_called_once_with(
            "/tmp/log", encoding=encoding, offset=offset, limit=limit
        )

    @pytest.mark.parametrize("option", ["--offset", "--limit"])
    @pytest.mark.parametrize("value", ["0", "-1", "1.5", str(2**63)])
    def test_invalid_line_range_fails_before_connecting(
        self, runner: CliRunner, option: str, value: str
    ) -> None:
        with (
            patch("opensandbox_cli.main.resolve_config", return_value={}),
            patch("opensandbox_cli.main.ClientContext.connect_sandbox") as connect,
        ):
            result = runner.invoke(cli, ["file", "cat", "sb-1", "/tmp/log", option, value])
        assert result.exit_code == 2
        assert f"Invalid value for '{option}'" in result.output
        connect.assert_not_called()

    def test_cat_closes_on_read_error(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.files.read_file.side_effect = OSError("read failed")
        result = _invoke(
            runner, ["file", "cat", "sb-1", "/tmp/log", "--limit", "2"], sandbox=sandbox
        )
        assert result.exit_code == 1
        assert "read failed" in result.output
        sandbox.close.assert_called_once()


@pytest.mark.parametrize("command", ["write", "mkdir", "chmod"])
@pytest.mark.parametrize("mode", ["0899", "-1", "10000", "6_44", "abc", ""])
def test_invalid_file_mode_fails_before_reading_or_connecting(command: str, mode: str) -> None:
    with (
        patch("opensandbox_cli.main.resolve_config", return_value={}),
        patch("opensandbox_cli.main.ClientContext.connect_sandbox") as connect,
    ):
        result = CliRunner(echo_stdin=True).invoke(
            cli, ["file", command, "sb-1", "/tmp/test", "--mode", mode], input="unread payload"
        )

    assert result.exit_code == 2
    assert "Invalid value for '--mode'" in result.output
    assert "octal" in result.output
    assert "unread payload" not in result.output
    connect.assert_not_called()
    assert not connect.return_value.files.mock_calls


class _NonSeekablePipe:
    """Non-seekable binary input that rejects unbounded reads."""

    def __init__(self, data: bytes) -> None:
        self._data = data
        self._offset = 0
        self.read_sizes: list[int | None] = []

    def read(self, size: int | None = None) -> bytes:
        self.read_sizes.append(size)
        if size is None or size <= 0:
            raise AssertionError("pipe reads must request a bounded size")
        if self._offset >= len(self._data):
            return b""
        end = min(len(self._data), self._offset + size)
        chunk = self._data[self._offset:end]
        self._offset = end
        return chunk


def _invoke_piped_write(
    runner: CliRunner,
    args: list[str],
    data: bytes,
    *,
    sandbox: MagicMock | None = None,
) -> tuple[Result, _NonSeekablePipe, MagicMock]:
    mock_sb = sandbox or MagicMock()
    pipe = _NonSeekablePipe(data)
    with patch(
        "opensandbox_cli.commands.file.click.get_binary_stream", return_value=pipe
    ):
        result = _invoke(runner, args, sandbox=mock_sb)
    return result, pipe, mock_sb


def _capture_piped_upload(
    sandbox: MagicMock,
) -> list[tuple[str, bytes, dict[str, object]]]:
    uploads: list[tuple[str, bytes, dict[str, object]]] = []

    def _write_file(path: str, stream: object, **kwargs: object) -> None:
        assert isinstance(stream, IOBase)
        assert stream.seekable()
        assert stream.tell() == 0
        uploads.append((path, stream.read(), kwargs))

    sandbox.files.write_file.side_effect = _write_file
    return uploads


class _FailingWriteFile:
    def __init__(self, handle: IOBase) -> None:
        self._handle = handle
        self.closed = False

    def __enter__(self) -> _FailingWriteFile:
        return self

    def __exit__(self, *exc_info: object) -> bool:
        self.closed = True
        self._handle.close()
        return False

    def write(self, data: bytes) -> int:
        del data
        raise OSError("No space left on device")

    def seek(self, offset: int, whence: int = 0) -> int:
        return self._handle.seek(offset, whence)


@contextmanager
def _track_spool(*, fail_write: bool = False) -> Iterator[tuple[list[Any], list[Any]]]:
    opened: list[Any] = []
    directories: list[tempfile.TemporaryDirectory[str]] = []
    real_open = Path.open
    real_tempdir = tempfile.TemporaryDirectory

    def tracking_open(self: Path, *args: Any, **kwargs: Any) -> Any:
        handle = real_open(self, *args, **kwargs)
        if self.name != "stdin":
            return handle
        tracked = _FailingWriteFile(handle) if fail_write else handle
        opened.append(tracked)
        return tracked

    def tracking_tempdir(*args: Any, **kwargs: Any) -> Any:
        directory = real_tempdir(*args, **kwargs)
        directories.append(directory)
        return directory

    with (
        patch.object(Path, "open", tracking_open),
        patch(
            "opensandbox_cli.commands.file.TemporaryDirectory",
            side_effect=tracking_tempdir,
        ),
    ):
        yield opened, directories


class TestFileWrite:
    def test_write_with_content_flag(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "write", "sb-1", "/tmp/test.txt", "-c", "content here"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert "Written" in result.output
        mock_sb.files.write_file.assert_called_once_with(
            "/tmp/test.txt", "content here", encoding="utf-8"
        )

    @pytest.mark.parametrize(("mode", "expected"), [("644", 644), ("0644", 644), ("0", 0)])
    def test_write_parses_permission_mode(self, runner: CliRunner, mode: str, expected: int) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "write", "sb-1", "/tmp/test.txt", "-c", "content here", "--mode", mode],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        mock_sb.files.write_file.assert_called_once_with(
            "/tmp/test.txt", "content here", encoding="utf-8", mode=expected
        )

    def test_write_reads_interactive_stdin_as_text(self, runner: CliRunner) -> None:
        class TtyStdin:
            def isatty(self) -> bool:
                return True

            def read(self) -> str:
                return "typed café\n"

        mock_sys = MagicMock()
        mock_sys.stdin = TtyStdin()
        mock_sb = MagicMock()
        with patch("opensandbox_cli.commands.file.sys", mock_sys):
            result = _invoke(
                runner,
                ["file", "write", "sb-1", "/tmp/test.txt"],
                sandbox=mock_sb,
            )
        assert result.exit_code == 0
        assert "Reading from stdin" in result.stderr
        mock_sb.files.write_file.assert_called_once_with(
            "/tmp/test.txt", "typed café\n", encoding="utf-8"
        )

    @pytest.mark.parametrize(
        "data",
        [
            b"",
            "café 中文 😀\n".encode(),
            b"a\r\nb\rc\n",
            b"binary\x00with\x00nuls\xff\r\n\x1a",
            b"\x89PNG\r\n\x1a\n\xff",
        ],
    )
    def test_write_keeps_piped_bytes(self, data: bytes) -> None:
        mock_sb = MagicMock()
        uploads = _capture_piped_upload(mock_sb)
        # The Windows ANSI code page of a Chinese system.
        result, pipe, _ = _invoke_piped_write(
            CliRunner(charset="cp936"),
            ["file", "write", "sb-1", "/tmp/test.txt"],
            data,
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert uploads == [("/tmp/test.txt", data, {"encoding": "utf-8"})]
        assert pipe.read_sizes
        assert all(
            size is not None and 0 < size <= 64 * 1024 for size in pipe.read_sizes
        )

    def test_write_streams_piped_input_in_bounded_chunks(self) -> None:
        data = bytes(range(256)) * 5_000
        mock_sb = MagicMock()
        uploads = _capture_piped_upload(mock_sb)
        result, pipe, _ = _invoke_piped_write(
            CliRunner(),
            ["file", "write", "sb-1", "/tmp/report.bin", "--mode", "640"],
            data,
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert uploads == [
            ("/tmp/report.bin", data, {"encoding": "utf-8", "mode": 640})
        ]
        assert len(pipe.read_sizes) > 1
        assert all(
            size is not None and 0 < size <= 64 * 1024 for size in pipe.read_sizes
        )

    def test_write_memory_peak_does_not_scale_with_piped_input(self) -> None:
        def measure(total: int) -> int:
            data = b"\xff\x00" * (total // 2)
            mock_sb = MagicMock()
            uploaded: list[tuple[str, int]] = []

            def _write_file(path: str, stream: object, **kwargs: object) -> None:
                del path, kwargs
                digest = hashlib.sha256()
                length = 0
                while chunk := stream.read(64 * 1024):  # type: ignore[attr-defined]
                    digest.update(chunk)
                    length += len(chunk)
                uploaded.append((digest.hexdigest(), length))

            mock_sb.files.write_file.side_effect = _write_file
            was_tracing = tracemalloc.is_tracing()
            if not was_tracing:
                tracemalloc.start()
            try:
                baseline = tracemalloc.get_traced_memory()[0]
                tracemalloc.reset_peak()
                result, _, _ = _invoke_piped_write(
                    CliRunner(),
                    ["file", "write", "sb-1", "/tmp/report.bin"],
                    data,
                    sandbox=mock_sb,
                )
                peak = tracemalloc.get_traced_memory()[1] - baseline
            finally:
                if not was_tracing:
                    tracemalloc.stop()
            assert result.exit_code == 0, result.output
            expected_digest = hashlib.sha256(data).hexdigest()
            assert uploaded == [(expected_digest, total)]
            return peak

        small_peak = measure(128 * 1024)
        large_peak = measure(4 * 1024 * 1024)
        assert large_peak < small_peak + 512 * 1024

    @pytest.mark.parametrize("source", ["gbk", "utf-8"])
    def test_write_does_not_convert_piped_bytes_to_encoding(self, source: str) -> None:
        mock_sb = MagicMock()
        uploads = _capture_piped_upload(mock_sb)
        data = "中文\r\n".encode(source)
        result, _, _ = _invoke_piped_write(
            CliRunner(charset="cp936"),
            ["file", "write", "sb-1", "/tmp/test.txt", "--encoding", "gbk"],
            data,
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert "--encoding does not convert piped input" in result.stderr
        assert uploads == [("/tmp/test.txt", data, {"encoding": "gbk"})]

    @pytest.mark.parametrize("encoding", ["UTF-8", "utf8"])
    def test_write_does_not_warn_for_utf8_aliases(self, encoding: str) -> None:
        mock_sb = MagicMock()
        uploads = _capture_piped_upload(mock_sb)
        result, _, _ = _invoke_piped_write(
            CliRunner(),
            ["file", "write", "sb-1", "/tmp/test.txt", "--encoding", encoding],
            b"data",
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert "--encoding" not in result.stderr
        assert uploads == [("/tmp/test.txt", b"data", {"encoding": encoding})]

    def test_write_passes_file_options_for_piped_input(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        uploads = _capture_piped_upload(mock_sb)
        result, _, _ = _invoke_piped_write(
            runner,
            [
                "file",
                "write",
                "sb-1",
                "/tmp/test.txt",
                "--mode",
                "0640",
                "--owner",
                "alice",
                "--group",
                "staff",
            ],
            b"payload\n",
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert uploads == [
            (
                "/tmp/test.txt",
                b"payload\n",
                {"encoding": "utf-8", "mode": 640, "owner": "alice", "group": "staff"},
            )
        ]

    def test_write_rejects_unknown_encoding_for_piped_input(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "write", "sb-1", "/tmp/test.txt", "--encoding", "nope"],
            sandbox=mock_sb,
            input=b"data",
        )
        assert result.exit_code == 1
        assert "unknown encoding: nope" in result.output
        mock_sb.files.write_file.assert_not_called()

    def test_write_cleans_up_spool_after_pipe_read_error(self) -> None:
        class FailingPipe:
            def read(self, size: int | None = None) -> bytes:
                del size
                raise OSError("read failed")

        ctx = _build_mock_client_context()
        with (
            _track_spool() as (opened, directories),
            patch(
                "opensandbox_cli.commands.file.click.get_binary_stream",
                return_value=FailingPipe(),
            ),
            patch("opensandbox_cli.main.resolve_config", return_value=ctx.resolved_config),
            patch("opensandbox_cli.main.ClientContext", return_value=ctx),
        ):
            result = CliRunner().invoke(cli, ["file", "write", "sb-1", "/tmp/test.txt"])

        assert result.exit_code == 1
        assert "read failed" in result.output
        ctx.connect_sandbox.assert_not_called()
        assert opened and all(handle.closed for handle in opened)
        assert directories and all(not Path(directory.name).exists() for directory in directories)

    def test_write_cleans_up_spool_when_temp_disk_fills(self) -> None:
        ctx = _build_mock_client_context()
        with (
            _track_spool(fail_write=True) as (opened, directories),
            patch(
                "opensandbox_cli.commands.file.click.get_binary_stream",
                return_value=_NonSeekablePipe(b"data"),
            ),
            patch("opensandbox_cli.main.resolve_config", return_value=ctx.resolved_config),
            patch("opensandbox_cli.main.ClientContext", return_value=ctx),
        ):
            result = CliRunner().invoke(cli, ["file", "write", "sb-1", "/tmp/test.txt"])

        assert result.exit_code == 1
        assert "No space left on device" in result.output
        ctx.connect_sandbox.assert_not_called()
        assert opened and all(handle.closed for handle in opened)
        assert directories and all(not Path(directory.name).exists() for directory in directories)

    def test_write_cleans_up_spool_after_upload_error(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.files.write_file.side_effect = OSError("upload failed")
        with _track_spool() as (opened, directories):
            result, _, _ = _invoke_piped_write(
                runner,
                ["file", "write", "sb-1", "/tmp/test.txt"],
                b"data",
                sandbox=mock_sb,
            )

        assert result.exit_code == 1
        assert "upload failed" in result.output
        assert opened and all(handle.closed for handle in opened)
        assert directories and all(not Path(directory.name).exists() for directory in directories)
        mock_sb.close.assert_called_once()

    def test_write_cleans_up_spool_on_interrupt(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.files.write_file.side_effect = KeyboardInterrupt()
        with _track_spool() as (opened, directories):
            result, _, _ = _invoke_piped_write(
                runner,
                ["file", "write", "sb-1", "/tmp/test.txt"],
                b"data",
                sandbox=mock_sb,
            )

        assert result.exit_code != 0
        assert "Aborted!" in result.output
        assert opened and all(handle.closed for handle in opened)
        assert directories and all(not Path(directory.name).exists() for directory in directories)
        mock_sb.close.assert_called_once()

    @pytest.mark.parametrize("use_server_proxy", [False, True])
    def test_write_piped_input_through_sdk_upload_transport(
        self, runner: CliRunner, use_server_proxy: bool
    ) -> None:
        payload = b"\x00\xffline\r\n" * 20_000
        requests: list[httpx.Request] = []
        bodies: list[bytes] = []

        def respond(request: httpx.Request) -> httpx.Response:
            bodies.append(request.read())
            requests.append(request)
            return httpx.Response(200, request=request, content=b"{}")

        sandbox = MagicMock()
        adapter = FilesystemAdapterSync(
            ConnectionConfigSync(
                protocol="http",
                transport=httpx.MockTransport(respond),
                use_server_proxy=use_server_proxy,
            ),
            SandboxEndpoint(endpoint="localhost:44772"),
        )
        sandbox.files = adapter

        def windows_like_temporary_file(*args: Any, **kwargs: Any) -> Any:
            return tempfile.NamedTemporaryFile(*args, delete=False, **kwargs)

        # Simulate Windows, where TemporaryFile returns a wrapper that is not
        # an IOBase and therefore fails real SDK WriteEntry validation.
        with (
            patch(
                "tempfile.TemporaryFile",
                side_effect=windows_like_temporary_file,
            ),
            patch(
                "opensandbox_cli.commands.file.TemporaryFile",
                side_effect=windows_like_temporary_file,
                create=True,
            ),
        ):
            try:
                result, _, _ = _invoke_piped_write(
                    runner,
                    [
                        "file",
                        "write",
                        "sb-1",
                        "/tmp/report.bin",
                        "--mode",
                        "0640",
                        "--owner",
                        "alice",
                        "--group",
                        "staff",
                    ],
                    payload,
                    sandbox=sandbox,
                )
            finally:
                adapter._httpx_client.close()

        assert result.exit_code == 0, result.output
        assert len(requests) == 1
        assert len(bodies) == 1
        headers = {key.lower(): value for key, value in requests[0].headers.items()}
        if use_server_proxy:
            assert "transfer-encoding" not in headers
            assert headers["content-length"] == str(len(bodies[0]))
        else:
            assert headers["transfer-encoding"] == "chunked"
            assert "content-length" not in headers
        content_type = headers["content-type"]
        assert content_type.startswith("multipart/form-data; boundary=")
        message = BytesParser(policy=email_policy).parsebytes(
            f"Content-Type: {content_type}\r\nMIME-Version: 1.0\r\n\r\n".encode()
            + bodies[0]
        )
        parts = {
            part.get_param("name", header="content-disposition"): part
            for part in message.iter_parts()
        }
        assert set(parts) == {"metadata", "file"}
        metadata_payload = parts["metadata"].get_payload(decode=True)
        assert isinstance(metadata_payload, bytes)
        assert json.loads(metadata_payload) == {
            "path": "/tmp/report.bin",
            "owner": "alice",
            "group": "staff",
            "mode": 640,
        }
        file_part = parts["file"]
        assert file_part.get_filename() == (
            "/tmp/report.bin" if use_server_proxy else "report.bin"
        )
        assert file_part.get_content_type() == "application/octet-stream"
        uploaded = file_part.get_payload(decode=True)
        assert isinstance(uploaded, bytes)
        assert uploaded == payload


class TestFileTransfer:
    def test_upload_streams_file_object(self, runner: CliRunner, tmp_path: Path) -> None:
        mock_sb = MagicMock()
        local_path = tmp_path / "upload.bin"
        local_path.write_bytes(b"hello")

        result = _invoke(
            runner,
            ["file", "upload", "sb-1", str(local_path), "/tmp/upload.bin"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        uploaded = mock_sb.files.write_file.call_args.args[1]
        assert hasattr(uploaded, "read")
        assert not isinstance(uploaded, bytes)

    def test_download_streams_chunks_to_disk(self, runner: CliRunner, tmp_path: Path) -> None:
        mock_sb = MagicMock()
        mock_sb.files.read_bytes_stream.return_value = iter([b"hel", b"lo"])
        local_path = tmp_path / "nested" / "download.txt"

        result = _invoke(
            runner,
            ["file", "download", "sb-1", "/tmp/download.txt", str(local_path)],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert local_path.read_bytes() == b"hello"
        mock_sb.files.read_bytes_stream.assert_called_once_with("/tmp/download.txt")

    def test_download_replaces_destination_after_stream_completes(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        local_path = tmp_path / "result.json"
        original = b"previous successful result"
        local_path.write_bytes(original)

        def stream():
            for chunk in [b"new ", b"result"]:
                assert local_path.read_bytes() == original
                yield chunk
            assert local_path.read_bytes() == original

        mock_sb = MagicMock()
        mock_sb.files.read_bytes_stream.return_value = stream()
        result = _invoke(
            runner,
            ["file", "download", "sb-1", "/workspace/result.json", str(local_path)],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0, result.output
        assert local_path.read_bytes() == b"new result"
        assert set(tmp_path.iterdir()) == {local_path}
        mock_sb.close.assert_called_once()

    def test_download_rejects_existing_directory_before_connecting(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
            result = runner.invoke(
                cli, ["file", "download", "sb-1", "/workspace/a.txt", str(tmp_path)]
            )
        assert result.exit_code != 0
        mock_ctx.connect_sandbox.assert_not_called()


class TestFileRm:
    def test_rm_deletes_files(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner, ["file", "rm", "sb-1", "/tmp/a", "/tmp/b", "-o", "json"], sandbox=mock_sb
        )
        assert result.exit_code == 0
        mock_sb.files.delete_files.assert_called_once_with(["/tmp/a", "/tmp/b"])
        data = json.loads(result.output)
        assert data == [
            {"path": "/tmp/a", "status": "deleted"},
            {"path": "/tmp/b", "status": "deleted"},
        ]


class TestFileMv:
    def test_mv_moves_file(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner, ["file", "mv", "sb-1", "/tmp/old", "/tmp/new"], sandbox=mock_sb
        )
        assert result.exit_code == 0
        assert "Moved: /tmp/old" in result.output and "/tmp/new" in result.output
        entries = mock_sb.files.move_files.call_args.args[0]
        assert len(entries) == 1
        assert entries[0].src == "/tmp/old"
        assert entries[0].dest == "/tmp/new"


class TestFileMkdir:
    def test_mkdir_creates_dirs(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner, ["file", "mkdir", "sb-1", "/tmp/dir1", "/tmp/dir2", "-o", "json"], sandbox=mock_sb
        )
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data == [
            {"path": "/tmp/dir1", "status": "created"},
            {"path": "/tmp/dir2", "status": "created"},
        ]
        entries = mock_sb.files.create_directories.call_args.args[0]
        assert all("mode" not in entry.model_fields_set for entry in entries)

    @pytest.mark.parametrize(("mode", "expected"), [("755", 755), ("01777", 1777), ("0", 0)])
    def test_mkdir_parses_octal_mode(self, runner: CliRunner, mode: str, expected: int) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "mkdir", "sb-1", "/tmp/dir1", "/tmp/dir2", "--mode", mode],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        entries = mock_sb.files.create_directories.call_args.args[0]
        assert [entry.mode for entry in entries] == [expected, expected]


class TestFileRmdir:
    def test_rmdir_removes_dirs(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner, ["file", "rmdir", "sb-1", "/workspace/old", "-o", "json"], sandbox=mock_sb
        )
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data == [{"path": "/workspace/old", "status": "removed"}]


class TestFileInfo:
    def test_info_returns_one_aggregated_document(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        entry = MagicMock()
        entry.model_dump.return_value = {
            "mode": 644,
            "owner": "root",
            "group": "root",
            "size": 12,
            "created_at": "2026-01-01T00:00:00Z",
            "modified_at": "2026-01-02T00:00:00Z",
        }
        mock_sb.files.get_file_info.return_value = {
            "/tmp/a": entry,
            "/tmp/b": entry,
        }

        result = _invoke(
            runner,
            ["file", "info", "sb-1", "/tmp/a", "/tmp/b", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        data = json.loads(result.output)
        assert [item["path"] for item in data] == ["/tmp/a", "/tmp/b"]


class TestFileChmod:
    @pytest.mark.parametrize(
        ("mode", "expected"), [("755", 755), ("0004755", 4755), ("7777", 7777), ("0", 0)]
    )
    def test_chmod_parses_permission_mode(self, runner: CliRunner, mode: str, expected: int) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["file", "chmod", "sb-1", "/tmp/test.txt", "--mode", mode],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        entry = mock_sb.files.set_permissions.call_args.args[0][0]
        assert entry.mode == expected


class TestCommandSeparators:
    def test_command_run_supports_shell_payload_after_separator(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        execution = MagicMock()
        execution.error = None
        mock_sb.commands.run.return_value = execution

        result = _invoke(
            runner,
            ["command", "run", "sb-1", "--", "sh", "-lc", "echo ready"],
            sandbox=mock_sb,
            output_format="raw",
        )

        assert result.exit_code == 0
        mock_sb.commands.run.assert_called_once()
        assert mock_sb.commands.run.call_args.args[0] == "sh -lc 'echo ready'"

    def test_command_run_argv_flag_preserves_literal_arguments(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        execution = MagicMock()
        execution.error = None
        mock_sb.commands.run.return_value = execution

        result = _invoke(
            runner,
            [
                "command",
                "run",
                "sb-1",
                "--argv",
                "--",
                "python3",
                "-c",
                "import sys; print(sys.argv[1:])",
                "a b",
                "$HOME",
                "x'y",
                "",
            ],
            sandbox=mock_sb,
            output_format="raw",
        )

        assert result.exit_code == 0
        mock_sb.commands.run.assert_called_once()
        assert mock_sb.commands.run.call_args.args[0] == [
            "python3",
            "-c",
            "import sys; print(sys.argv[1:])",
            "a b",
            "$HOME",
            "x'y",
            "",
        ]

    def test_command_run_help_mentions_separator_rule(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["command", "run", "--help"])
        assert result.exit_code == 0
        assert "Separator rule: use `--` before the sandbox command payload." in result.output

    def test_session_run_help_mentions_separator_rule(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["command", "session", "run", "--help"])
        assert result.exit_code == 0
        assert "Separator rule: use `--` before the sandbox command payload." in result.output


# Egress commands


class TestEgressCommands:
    def test_get_prints_policy(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_policy = MagicMock()
        mock_policy.model_dump.return_value = {
            "defaultAction": "deny",
            "egress": [{"action": "allow", "target": "pypi.org"}],
        }
        mock_sb.get_egress_policy.return_value = mock_policy

        result = _invoke(runner, ["egress", "get", "sb-1", "-o", "json"], sandbox=mock_sb)
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["defaultAction"] == "deny"

    def test_patch_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-1"
        result = _invoke(
            runner,
            ["egress", "patch", "sb-1", "--rule", "allow=pypi.org", "--rule", "deny=bad.example.com", "-o", "json"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        mock_sb.patch_egress_rules.assert_called_once()
        rules = mock_sb.patch_egress_rules.call_args.args[0]
        assert len(rules) == 2
        assert rules[0].action == "allow"
        assert rules[0].target == "pypi.org"
        assert rules[1].action == "deny"
        assert rules[1].target == "bad.example.com"


    def test_patch_rules_file_preserves_port_scopes(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        rules = [
            {"action": "allow", "target": "203.0.113.10/32", "ports": [443]},
            {"action": "deny", "ports": [22, 23]},
        ]
        path = tmp_path / "rules.json"
        path.write_text(json.dumps(rules), encoding="utf-8")
        sandbox = MagicMock(id="sb-1")
        result = _invoke(
            runner, ["egress", "patch", "sb-1", "--rules-file", str(path), "-o", "json"],
            sandbox=sandbox,
        )
        assert result.exit_code == 0
        sandbox.patch_egress_rules.assert_called_once()
        parsed = sandbox.patch_egress_rules.call_args.args[0]
        assert [rule.model_dump(exclude_none=True) for rule in parsed] == rules
        assert json.loads(result.output)["patched_rules"][1]["ports"] == [22, 23]
        sandbox.close.assert_called_once()

    @pytest.mark.parametrize(
        ("content", "extra_args", "message"),
        [
            ("[", [], "Invalid JSON"),
            ("{}", [], "non-empty JSON array"),
            ("[]", [], "non-empty JSON array"),
            ('[{"action":"allow"}]', [], "requires target, ports, or both"),
            ('[{"action":"allow","ports":[0]}]', [], "out of range"),
            ('[{"action":"allow","target":"example.com","ports":[443]}]', [], "not supported for domain targets"),
            ('[{"action":"allow","ports":[443]}]', ["--rule", "allow=pypi.org"], "but not both"),
        ],
    )
    def test_patch_rejects_invalid_rules_before_connecting(
        self, runner: CliRunner, tmp_path: Path, content: str,
        extra_args: list[str], message: str,
    ) -> None:
        path = tmp_path / "rules.json"
        path.write_text(content, encoding="utf-8")
        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
            result = runner.invoke(cli, ["egress", "patch", "sb-1", "--rules-file", str(path), *extra_args])
        assert result.exit_code != 0
        assert message in result.output
        mock_ctx.connect_sandbox.assert_not_called()

    def test_patch_requires_rules(self, runner: CliRunner) -> None:
        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
            result = runner.invoke(cli, ["egress", "patch", "sb-1"])
        assert result.exit_code == 2
        assert "Provide either --rule or --rules-file" in result.output
        mock_ctx.connect_sandbox.assert_not_called()


# Credential Vault commands


class TestCredentialVaultCommands:
    def test_create_reads_payload_file_and_calls_sdk(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        mock_sb = MagicMock()
        mock_state = MagicMock()
        mock_state.model_dump.return_value = {
            "revision": 1,
            "credentials": [{"name": "api-token", "source_type": "inline", "revision": 1}],
            "bindings": [],
        }
        mock_sb.credential_vault.create.return_value = mock_state
        payload_path = tmp_path / "vault.yaml"
        payload_path.write_text(
            """
credentials:
  - name: api-token
    source:
      value: secret-token
bindings: []
""".strip()
        )

        result = _invoke(
            runner,
            ["credential-vault", "create", "sb-1", "--file", str(payload_path), "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.create.assert_called_once_with(
            credentials=[
                {"name": "api-token", "source": {"value": "secret-token"}},
            ],
            bindings=[],
        )
        mock_sb.close.assert_called_once()
        assert "secret-token" not in result.output
        data = json.loads(result.output)
        assert data["revision"] == 1

    def test_create_reports_the_yaml_parser_error(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        payload_path = tmp_path / "vault.yaml"
        payload_path.write_text("credentials: [\n")
        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
            result = runner.invoke(
                cli, ["credential-vault", "create", "sb-1", "--file", str(payload_path)]
            )

        assert result.exit_code != 0
        assert "line" in result.output
        assert str(payload_path) in result.output
        mock_ctx.connect_sandbox.assert_not_called()

    def test_create_and_patch_validate_locally_without_leaking_secrets(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        bad_create = tmp_path / "bad-vault.yaml"
        bad_create.write_text(
            "credentials:\n"
            "  - name: ''\n"
            "    source:\n"
            "      value: TOP-SECRET-CREATE-TOKEN\n"
            "bindings: []\n",
            encoding="utf-8",
        )
        bad_patch = tmp_path / "bad-patch.yaml"
        bad_patch.write_text(
            "credentials:\n"
            "  add:\n"
            "    - name: ''\n"
            "      source:\n"
            "        value: TOP-SECRET-PATCH-TOKEN\n",
            encoding="utf-8",
        )
        mock_ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.resolve_config", return_value=mock_ctx.resolved_config), \
             patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx):
            create_res = runner.invoke(
                cli, ["credential-vault", "create", "sb-1", "--file", str(bad_create)]
            )
            patch_res = runner.invoke(
                cli, ["credential-vault", "patch", "sb-1", "--file", str(bad_patch)]
            )

        assert create_res.exit_code == 1
        assert patch_res.exit_code == 1
        assert "TOP-SECRET-CREATE-TOKEN" not in create_res.output
        assert "TOP-SECRET-PATCH-TOKEN" not in patch_res.output
        mock_ctx.connect_sandbox.assert_not_called()

    def test_get_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_state = MagicMock()
        mock_state.model_dump.return_value = {
            "revision": 1,
            "credentials": [],
            "bindings": [],
        }
        mock_sb.credential_vault.get.return_value = mock_state

        result = _invoke(
            runner,
            ["credential-vault", "get", "sb-1", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.get.assert_called_once_with()
        data = json.loads(result.output)
        assert data["credentials"] == []

    def test_patch_reads_stdin_and_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_state = MagicMock()
        mock_state.model_dump.return_value = {
            "revision": 2,
            "credentials": [{"name": "runtime-token", "source_type": "inline", "revision": 2}],
            "bindings": [],
        }
        mock_sb.credential_vault.patch.return_value = mock_state
        payload = json.dumps({
            "expectedRevision": 1,
            "credentials": {
                "add": [
                    {
                        "name": "runtime-token",
                        "source": {"value": "runtime-secret"},
                    }
                ]
            },
        })

        result = _invoke(
            runner,
            ["credential-vault", "patch", "sb-1", "--file", "-", "-o", "json"],
            sandbox=mock_sb,
            input=payload,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.patch.assert_called_once_with(
            expected_revision=1,
            credentials={
                "add": [
                    {
                        "name": "runtime-token",
                        "source": {"value": "runtime-secret"},
                    }
                ]
            },
            bindings=None,
        )
        assert "runtime-secret" not in result.output
        data = json.loads(result.output)
        assert data["revision"] == 2

    @pytest.mark.parametrize("bom", [b"", b"\xef\xbb\xbf"])
    def test_create_decodes_stdin_as_utf8(self, bom: bytes) -> None:
        mock_sb = MagicMock()
        mock_sb.credential_vault.create.return_value.model_dump.return_value = {"revision": 1}
        credentials = [{"name": "token", "source": {"value": "pässword"}}]
        payload = json.dumps({"credentials": credentials, "bindings": []}, ensure_ascii=False)

        result = _invoke(
            CliRunner(charset="cp936"),
            ["credential-vault", "create", "sb-1", "--file", "-", "-o", "json"],
            sandbox=mock_sb,
            input=bom + payload.encode(),
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.create.assert_called_once_with(
            credentials=credentials, bindings=[]
        )

    def test_create_rejects_stdin_that_is_not_utf8(self) -> None:
        result = _invoke(
            CliRunner(charset="cp936"),
            ["credential-vault", "create", "sb-1", "--file", "-", "-o", "json"],
            input="名称: 值\n".encode("gbk"),
        )
        assert result.exit_code == 1
        assert "Failed to read credential vault payload from -" in result.output

    def test_delete_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-1"

        result = _invoke(
            runner,
            ["credential-vault", "delete", "sb-1", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.delete.assert_called_once_with()
        data = json.loads(result.output)
        assert data == {"sandbox_id": "sb-1", "status": "deleted"}

    def test_credential_list_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        credential = MagicMock()
        credential.model_dump.return_value = {
            "name": "api-token",
            "source_type": "inline",
            "revision": 1,
        }
        mock_sb.credential_vault.list_credentials.return_value = [credential]

        result = _invoke(
            runner,
            ["credential-vault", "credential", "list", "sb-1", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.list_credentials.assert_called_once_with()
        data = json.loads(result.output)
        assert data[0]["name"] == "api-token"

    def test_binding_get_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        binding = MagicMock()
        binding.model_dump.return_value = {
            "name": "api-binding",
            "revision": 1,
            "match": {"hosts": ["api.example.com"]},
            "auth": {"type": "apiKey", "name": "x-api-key"},
        }
        mock_sb.credential_vault.get_binding.return_value = binding

        result = _invoke(
            runner,
            ["credential-vault", "binding", "get", "sb-1", "api-binding", "-o", "json"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        mock_sb.credential_vault.get_binding.assert_called_once_with("api-binding")
        data = json.loads(result.output)
        assert data["auth"]["type"] == "apiKey"


# Command execution


class TestCommandRun:
    @pytest.mark.parametrize("output_format", ["table", "json", "yaml"])
    def test_background_run(self, runner: CliRunner, output_format: str) -> None:
        mock_sb = MagicMock()
        mock_execution = Execution(
            id="exec-123",
            complete=ExecutionComplete(timestamp=1, execution_time_in_millis=2),
        )
        mock_sb.commands.run.return_value = mock_execution

        result = _invoke(
            runner,
            ["command", "run", "sb-1", "-d", "-o", output_format, "--", "echo", "hello"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        if output_format == "json":
            data = json.loads(result.stdout)
            assert data["execution_id"] == "exec-123"
            assert data["mode"] == "background"
        else:
            assert "exec-123" in result.stdout
            assert "background" in result.stdout
        assert not result.stderr
        mock_sb.commands.run.assert_called_once()
        assert mock_sb.commands.run.call_args.args[0] == "echo hello"
        assert mock_sb.commands.run.call_args.kwargs["opts"].background is True
        mock_sb.commands.get_command_status.assert_not_called()
        mock_sb.close.assert_called_once()

    def test_background_run_argv_flag_passes_native_argv(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_execution = Execution(
            id="exec-123",
            complete=ExecutionComplete(timestamp=1, execution_time_in_millis=2),
        )
        mock_sb.commands.run.return_value = mock_execution

        result = _invoke(
            runner,
            ["command", "run", "sb-1", "-d", "--argv", "echo", "hello", "-o", "json"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["execution_id"] == "exec-123"
        assert data["mode"] == "background"
        mock_sb.commands.run.assert_called_once()
        assert mock_sb.commands.run.call_args.args[0] == ["echo", "hello"]

    def test_foreground_run_rejects_json_output(self, runner: CliRunner) -> None:
        result = _invoke(
            runner,
            ["command", "run", "sb-1", "-o", "json", "--", "echo", "hello"],
        )
        assert result.exit_code != 0
        assert "Allowed values: raw" in result.output

    def test_foreground_run_passes_skip_accumulation_and_streams_without_buffering(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        captured_execution: list[Execution] = []

        def fake_run(payload, *, opts, handlers):
            assert handlers is not None
            assert handlers.skip_accumulation is True
            execution = Execution(id=None, execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)
            dispatcher.dispatch(EventNode(type="init", text="exec-stream", timestamp=1))
            for idx in range(2500):
                dispatcher.dispatch(
                    EventNode(
                        type="stdout",
                        text=f"chunk-{idx:04d}\n",
                        timestamp=idx + 2,
                    )
                )
            dispatcher.dispatch(
                EventNode(type="stderr", text="warn-tail", timestamp=3000)
            )
            dispatcher.dispatch(
                EventNode(
                    type="execution_complete",
                    timestamp=3001,
                    execution_time=15,
                )
            )
            captured_execution.append(execution)
            return execution

        mock_sb.commands.run.side_effect = fake_run

        result = _invoke(
            runner,
            ["command", "run", "sb-1", "-o", "raw", "--", "seq", "2500"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert result.stdout == "".join(f"chunk-{idx:04d}\n" for idx in range(2500))
        assert result.stderr == "warn-tail\n"
        assert len(captured_execution) == 1
        assert captured_execution[0].logs.stdout == []
        assert captured_execution[0].logs.stderr == []
        mock_sb.close.assert_called_once()

    @pytest.mark.parametrize("session", [False, True])
    @pytest.mark.parametrize("text", ["warning", "warning\n"])
    def test_stderr_only_run_keeps_stdout_empty(
        self, runner: CliRunner, session: bool, text: str
    ) -> None:
        mock_sb = MagicMock()

        def fake_run(*args, handlers, **kwargs):
            execution = Execution(id="exec-stderr", execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)
            dispatcher.dispatch(EventNode(type="stderr", text=text, timestamp=1))
            dispatcher.dispatch(
                EventNode(type="execution_complete", timestamp=2, execution_time=1)
            )
            return execution

        mock_sb.commands.run.side_effect = fake_run
        mock_sb.commands.run_in_session.side_effect = fake_run
        args = (
            ["command", "session", "run", "sb-1", "sess-1"]
            if session else ["command", "run", "sb-1"]
        )
        result = _invoke(
            runner,
            [*args, "-o", "raw", "--", "sh", "-c", "printf warning >&2"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert result.stdout == ""
        assert result.stderr == "warning\n"
        mock_sb.close.assert_called_once()

    @pytest.mark.parametrize(
        ("outcome", "expected_exit_code", "expected_stdout", "expected_panel"),
        [
            ("complete_with_newline", 0, "ok\n", None),
            ("complete_without_newline", 0, "ok\n", None),
            ("execution_error", 7, "partial\n", "CommandExecError: exit status 7"),
            ("stream_incomplete_exception", 1, "partial\n", "The output stream ended before the command finished"),
            ("missing_complete_event", 1, "partial\n", "The output stream ended before the command finished"),
        ],
    )
    def test_foreground_run_outcome_matrix_with_skip_accumulation(
        self,
        runner: CliRunner,
        outcome: str,
        expected_exit_code: int,
        expected_stdout: str,
        expected_panel: str | None,
    ) -> None:
        mock_sb = MagicMock()

        def fake_run(_payload, *, opts, handlers):
            assert opts.background is False
            assert handlers.skip_accumulation is True
            execution = Execution(id="exec-m", execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)
            dispatcher.dispatch(EventNode(type="init", text="exec-m", timestamp=1))
            if outcome == "complete_with_newline":
                dispatcher.dispatch(EventNode(type="stdout", text="ok\n", timestamp=2))
                dispatcher.dispatch(
                    EventNode(type="execution_complete", timestamp=3, execution_time=1)
                )
                return execution
            if outcome == "complete_without_newline":
                dispatcher.dispatch(EventNode(type="stdout", text="ok", timestamp=2))
                dispatcher.dispatch(
                    EventNode(type="execution_complete", timestamp=3, execution_time=1)
                )
                return execution
            dispatcher.dispatch(EventNode(type="stdout", text="partial", timestamp=2))
            if outcome == "execution_error":
                execution.error = ExecutionError(
                    name="CommandExecError",
                    value="exit status 7",
                    timestamp=3,
                    exit_code=7,
                )
                execution.exit_code = 7
                return execution
            if outcome == "stream_incomplete_exception":
                raise SandboxInternalException(
                    "Foreground command stream ended without a terminal event",
                    error=SandboxError(SandboxError.COMMAND_STREAM_INCOMPLETE),
                )
            return execution

        mock_sb.commands.run.side_effect = fake_run

        result = _invoke(
            runner,
            ["command", "run", "sb-1", "--", "echo", "test"],
            sandbox=mock_sb,
            output_format="raw",
        )

        assert result.exit_code == expected_exit_code
        assert result.stdout.startswith(expected_stdout)
        if expected_panel is not None:
            combined = result.stdout + result.stderr
            assert expected_panel in combined
        mock_sb.close.assert_called_once()

    @pytest.mark.parametrize("session", [False, True])
    @pytest.mark.parametrize(
        ("exit_code", "evalue", "expected"),
        [
            pytest.param(7, "7", 7, id="exited-7"),
            pytest.param(127, "127", 127, id="not-found"),
            pytest.param(137, "137", 137, id="signal-reported-by-shell"),
            pytest.param(255, "255", 255, id="highest"),
            pytest.param(None, "7", 7, id="execd-without-exit-code-field"),
            pytest.param(None, "fork/exec: no such file", 1, id="never-started"),
            pytest.param(-1, "-1", 1, id="killed-by-signal"),
            pytest.param(256, "256", 1, id="too-large-for-a-shell"),
            pytest.param(0, "0", 1, id="zero-despite-error"),
        ],
    )
    def test_failed_foreground_run_exits_with_remote_code(
        self,
        runner: CliRunner,
        session: bool,
        exit_code: int | None,
        evalue: str,
        expected: int,
    ) -> None:
        """Replay execd's stream through the real SDK so its exit code handling is covered too."""
        error = {"ename": "CommandExecError", "evalue": evalue, "traceback": [f"exit status {evalue}"]}
        if exit_code is not None:
            error["exit_code"] = exit_code
        events = [
            {"type": "init", "text": "exec-1", "timestamp": 1},
            {"type": "stdout", "text": "partial\n", "timestamp": 2},
            {"type": "error", "timestamp": 3, "error": error},
        ]
        stream = "".join(f"{json.dumps(event)}\n\n" for event in events)
        paths: list[str] = []

        def respond(request: httpx.Request) -> httpx.Response:
            paths.append(request.url.path)
            return httpx.Response(200, headers={"Content-Type": "text/event-stream"}, text=stream)

        sandbox = MagicMock()
        sandbox.commands = CommandsAdapterSync(
            ConnectionConfigSync(protocol="http", transport=httpx.MockTransport(respond)),
            SandboxEndpoint(endpoint="execd.test:44772"),
        )
        args = ["session", "run", "sb-1", "sess-1"] if session else ["run", "sb-1"]
        result = _invoke(runner, ["command", *args, "-o", "raw", "--", "false"], sandbox=sandbox)

        assert result.exit_code == expected
        assert result.stdout == "partial\n"
        assert f"CommandExecError: {evalue}" in result.stderr
        assert paths == ["/session/sess-1/run" if session else "/command"]
        sandbox.close.assert_called_once()


class TestCommandLogs:
    @pytest.mark.parametrize("cursor", [-1, 2**63])
    def test_rejects_invalid_cursor_before_connecting(
        self, runner: CliRunner, cursor: int
    ) -> None:
        ctx = _build_mock_client_context()
        with patch("opensandbox_cli.main.ClientContext", return_value=ctx):
            result = runner.invoke(
                cli, ["command", "logs", "sb-1", "exec-1", "--cursor", str(cursor), "-o", "json"]
            )

        assert result.exit_code == 2
        assert "--cursor" in result.output
        ctx.connect_sandbox.assert_not_called()

    @pytest.mark.parametrize("cursor", [0, 2**63 - 1])
    def test_passes_cursor_bounds_to_sdk(self, runner: CliRunner, cursor: int) -> None:
        sandbox = MagicMock()
        read = sandbox.commands.get_background_command_logs
        read.return_value = CommandLogs(content="", cursor=cursor)
        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "--cursor", str(cursor), "-o", "json"],
            sandbox=sandbox,
        )

        assert result.exit_code == 0
        read.assert_called_once_with("exec-1", cursor=cursor)

    def test_table_includes_next_cursor(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=False)
        mock_sb.commands.get_background_command_logs.return_value = CommandLogs(
            content="hello-from-exec",
            cursor=424242,
        )

        result = _invoke(
            runner, ["command", "logs", "sb-1", "exec-1"], sandbox=mock_sb
        )

        assert result.exit_code == 0
        assert "hello-from-exec" in result.output
        assert "424242" in result.output.split()

    def test_raw_logs_stay_the_payload(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=False)
        mock_sb.commands.get_background_command_logs.return_value = CommandLogs(
            content="hello-from-exec",
            cursor=424242,
        )

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "-o", "raw"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert "hello-from-exec" in result.output
        assert "424242" not in result.output

    @pytest.mark.parametrize("fmt", ["raw", "table"])
    def test_logs_keep_page_without_tail_cursor(self, runner: CliRunner, fmt: str) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False)
        read = sandbox.commands.get_background_command_logs
        read.side_effect = [
            CommandLogs(content="first-", cursor=106),
            CommandLogs(content="last", cursor=None),
        ]

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "--cursor", "100", "-o", fmt],
            sandbox=sandbox,
        )

        assert result.exit_code == 0
        assert result.stdout.count("first-last") == 1
        assert "106" not in result.stdout.split()
        assert [call.kwargs["cursor"] for call in read.call_args_list] == [100, 106]

    def test_logs_stop_on_repeated_cursor(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False)
        read = sandbox.commands.get_background_command_logs
        read.side_effect = [CommandLogs(content="tail", cursor=4)] * 2

        result = _invoke(
            runner, ["command", "logs", "sb-1", "exec-1", "-o", "raw"], sandbox=sandbox
        )

        assert result.exit_code == 0
        assert result.stdout == "tail\n"
        assert read.call_count == 2

    def test_raw_drains_pages_until_cursor_stops(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=False)
        mock_sb.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="page-one", cursor=10),
            CommandLogs(content="page-two", cursor=18),
            CommandLogs(content="", cursor=18),
        ]

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "-o", "raw"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert "page-onepage-two" in result.output
        assert "page-one\npage-two" not in result.output
        calls = mock_sb.commands.get_background_command_logs.call_args_list
        assert [call.kwargs["cursor"] for call in calls] == [None, 10, 18]

    def test_table_drains_pages_and_shows_last_cursor(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=False)
        mock_sb.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="page-one", cursor=10),
            CommandLogs(content="page-two", cursor=18),
            CommandLogs(content="", cursor=18),
        ]

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "--cursor", "0"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert "page-onepage-two" in result.output
        assert "18" in result.output.split()
        calls = mock_sb.commands.get_background_command_logs.call_args_list
        assert [call.kwargs["cursor"] for call in calls] == [0, 10, 18]

    def test_running_command_returns_single_page(self, runner: CliRunner) -> None:
        """A running command is not drained, so its log cannot be followed forever."""
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=True)
        mock_sb.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="page-one", cursor=8),
            CommandLogs(content="page-two", cursor=16),
        ]

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "-o", "raw"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert result.output == "page-one\n"
        mock_sb.commands.get_command_status.assert_called_once_with("exec-1")
        mock_sb.commands.get_background_command_logs.assert_called_once_with(
            "exec-1", cursor=None
        )

    def test_raw_does_not_add_extra_blank_line_when_content_ends_with_newline(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=True)
        mock_sb.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="line-one\n", cursor=9),
            CommandLogs(content="", cursor=9),
        ]

        first = _invoke(
            runner, ["command", "logs", "sb-1", "exec-1", "-o", "raw"], sandbox=mock_sb
        )
        second = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1", "--cursor", "9", "-o", "raw"],
            sandbox=mock_sb,
        )
        assert first.exit_code == 0
        assert first.output == "line-one\n"
        assert second.exit_code == 0
        assert second.output == ""

    def test_running_command_table_shows_single_page_cursor(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        mock_sb.commands.get_command_status.return_value = CommandStatus(running=True)
        mock_sb.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="tick", cursor=4),
            CommandLogs(content="tock", cursor=8),
        ]

        result = _invoke(
            runner,
            ["command", "logs", "sb-1", "exec-1"],
            sandbox=mock_sb,
        )

        assert result.exit_code == 0
        assert "tick" in result.output
        assert "tock" not in result.output
        assert "4" in result.output.split()
        mock_sb.commands.get_background_command_logs.assert_called_once_with(
            "exec-1", cursor=None
        )


class TestCommandWait:
    @pytest.mark.parametrize(
        ("delay", "status", "request_timeout", "exit_code"),
        [
            ("", 200, 10, 0),
            ("", 404, 10, 1),
            ("endpoint", 200, 10, 124),
            ("status", 200, 10, 124),
            ("status", 404, 10, 124),
            ("logs", 200, 10, 124),
            ("status", 200, 1, 0),
            ("status", 404, 1, 1),
        ],
    )
    def test_http_deadline(
        self,
        runner: CliRunner,
        delay: str,
        status: int,
        request_timeout: int,
        exit_code: int,
    ) -> None:
        requests: list[str] = []

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                code = 200
                if "/endpoints/" in self.path:
                    stage = "endpoint"
                    body = json.dumps({"endpoint": domain}).encode()
                elif self.path == "/command/status/cmd":
                    stage = "status"
                    code = status
                    body = (
                        b'{"running":false,"exit_code":0}'
                        if code == 200
                        else (
                            b'{"code":"COMMAND_NOT_FOUND","message":"Command unknown."}'
                        )
                    )
                else:
                    stage = "logs"
                    body = b""
                requests.append(stage)
                if stage == delay and requests.count(stage) == 1:
                    time.sleep(2.5)
                try:
                    self.send_response(code)
                    self.send_header("EXECD-COMMANDS-TAIL-CURSOR", "0")
                    self.end_headers()
                    self.wfile.write(body)
                except (BrokenPipeError, ConnectionResetError):
                    pass  # The client stopped waiting.

            def log_message(self, format: str, *args: object) -> None:
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            domain = f"127.0.0.1:{server.server_port}"
            thread = Thread(target=server.serve_forever, args=(0.01,))
            thread.start()
            try:
                start = time.monotonic()
                result = runner.invoke(
                    cli,
                    [
                        "--domain",
                        domain,
                        "--protocol",
                        "http",
                        "--request-timeout",
                        str(request_timeout),
                        "command",
                        "wait",
                        "sb",
                        "cmd",
                        "--timeout",
                        "1s" if request_timeout == 10 else "5s",
                        "-o",
                        "json",
                    ],
                )
                elapsed = time.monotonic() - start
            finally:
                server.shutdown()
                thread.join()

        assert result.exit_code == exit_code, result.output
        if request_timeout == 1:
            # The first attempt times out, but the SDK still has time to retry.
            assert requests.count("status") == 2
        assert elapsed < 2
        if exit_code == 124:
            assert elapsed >= 0.9
            assert requests.count(delay) == 1
            final = json.loads(result.stdout)
            assert final["timed_out"] is True
            assert final["cursor"] == 0
        elif exit_code == 1:
            assert not result.stdout
            assert result.stderr
        else:
            assert json.loads(result.stdout)["exit_code"] == 0

    def test_resumes_and_drains_after_exit(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        commands = sandbox.commands
        commands.get_command_status.side_effect = [
            CommandStatus(running=True),
            CommandStatus(running=True),
            CommandStatus(running=False, exit_code=7, error="exit status 7"),
        ]
        read = commands.get_background_command_logs
        read.side_effect = [
            CommandLogs(content="中", cursor=9),
            CommandLogs(content="", cursor=9),
            CommandLogs(content="last", cursor=13),
            CommandLogs(content=" \x1b[31mpage\x1b[0m", cursor=27),
            CommandLogs(content="", cursor=27),
        ]
        with patch("opensandbox_cli.commands.command.sleep"):
            result = _invoke(
                runner, ["command", "wait", "sb-1", "exec-1", "--cursor", "6"], sandbox=sandbox
            )

        assert result.exit_code == 7
        assert result.stdout == "中last \x1b[31mpage\x1b[0m"
        assert "exit status 7" in result.stderr
        assert [call.kwargs["cursor"] for call in read.call_args_list] == [6, 9, 9, 13, 27]
        commands.run.assert_not_called()
        commands.interrupt.assert_not_called()
        sandbox.close.assert_called_once()

    @pytest.mark.parametrize("fmt", ["json", "yaml"])
    def test_finished_command_streams_pages_and_result(self, runner: CliRunner, fmt: str) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False, exit_code=0)
        sandbox.commands.get_background_command_logs.side_effect = [
            CommandLogs(content="a\nb", cursor=3),
            CommandLogs(content="", cursor=3),
        ]
        result = _invoke(runner, ["command", "wait", "sb-1", "exec-1", "-o", fmt], sandbox=sandbox)

        assert result.exit_code == 0
        assert not result.stderr
        records = (
            [json.loads(line) for line in result.stdout.splitlines()]
            if fmt == "json" else list(yaml.safe_load_all(result.stdout))
        )
        assert records == [
            {"content": "a\nb", "cursor": 3},
            {"cursor": 3, "exit_code": 0, "error": None, "timed_out": False},
        ]
        sandbox.commands.get_command_status.assert_called_once_with("exec-1")

    def test_timeout_detaches_with_last_cursor(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=True)
        with patch("opensandbox_cli.commands.command.monotonic", return_value=0) as now, \
             patch("opensandbox_cli.commands.command.sleep") as sleep:
            def read_page(execution_id: str, cursor: int) -> CommandLogs:
                now.return_value = 0.9
                return CommandLogs(content="abc", cursor=3)

            def advance(seconds: float) -> None:
                now.return_value += seconds

            sandbox.commands.get_background_command_logs.side_effect = read_page
            sleep.side_effect = advance
            result = _invoke(
                runner, ["command", "wait", "sb-1", "exec-1", "-t", "1s", "-o", "json"], sandbox=sandbox
            )

        assert result.exit_code == 124
        sleep.assert_called_once_with(pytest.approx(0.1))
        final = json.loads(result.stdout.splitlines()[-1])
        assert final["cursor"] == 3
        assert final["timed_out"] is True
        assert final["exit_code"] is None
        sandbox.commands.interrupt.assert_not_called()
        sandbox.close.assert_called_once()

    @pytest.mark.parametrize("late_error", [False, True])
    def test_timeout_during_status_does_not_start_log_request(
        self, runner: CliRunner, late_error: bool
    ) -> None:
        sandbox = MagicMock()
        with patch("opensandbox_cli.commands.command.monotonic", return_value=0) as now:
            def slow_status(execution_id: str) -> CommandStatus:
                now.return_value = 1
                if late_error:
                    raise SandboxInternalException("Late status error")
                return CommandStatus(running=True)

            sandbox.commands.get_command_status.side_effect = slow_status
            result = _invoke(
                runner, ["command", "wait", "sb-1", "exec-1", "-t", "1s"], sandbox=sandbox
            )
        assert result.exit_code == 124
        assert "--cursor 0" in result.stderr
        sandbox.commands.get_background_command_logs.assert_not_called()
        sandbox.close.assert_called_once()

    @pytest.mark.parametrize("sdk_timeout", [False, True])
    def test_timeout_during_final_log_read(
        self, runner: CliRunner, sdk_timeout: bool
    ) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False, exit_code=0)
        with patch("opensandbox_cli.commands.command.monotonic", return_value=0) as now:
            def slow_tail(execution_id: str, cursor: int) -> CommandLogs:
                now.return_value = 1.2
                if sdk_timeout:
                    raise SandboxTimeoutException("Log request timed out")
                return CommandLogs(content="", cursor=cursor)

            sandbox.commands.get_background_command_logs.side_effect = slow_tail
            result = _invoke(
                runner,
                ["command", "wait", "sb-1", "exec-1", "--cursor", "3", "-t", "1s", "-o", "json"],
                sandbox=sandbox,
            )
        assert result.exit_code == 124
        final = json.loads(result.stdout)
        assert final["cursor"] == 3
        assert final["timed_out"] is True
        assert final["exit_code"] is None

    @pytest.mark.parametrize("timeout_args", [[], ["-t", "1s"]])
    def test_sdk_timeout_without_expired_deadline(
        self, runner: CliRunner, timeout_args: list[str]
    ) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.side_effect = SandboxTimeoutException(
            "Status request timed out"
        )
        with patch("opensandbox_cli.commands.command.monotonic", return_value=0):
            result = _invoke(
                runner, ["command", "wait", "sb-1", "exec-1", *timeout_args], sandbox=sandbox
            )
        assert result.exit_code == 1
        assert "Status request timed out" in result.stderr
        sandbox.close.assert_called_once()

    def test_rejects_zero_timeout(self, runner: CliRunner) -> None:
        result = _invoke(runner, ["command", "wait", "sb-1", "exec-1", "-t", "0s"])
        assert result.exit_code == 2
        assert "--timeout" in result.stderr

    def test_ctrl_c_only_stops_waiting(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.side_effect = KeyboardInterrupt
        result = _invoke(runner, ["command", "wait", "sb-1", "exec-1", "-o", "raw"], sandbox=sandbox)
        assert result.exit_code == 130
        sandbox.commands.interrupt.assert_not_called()
        sandbox.close.assert_called_once()

    @pytest.mark.parametrize("cursor", [None, 3, 4])
    def test_rejects_unusable_log_cursor(self, runner: CliRunner, cursor: int | None) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False, exit_code=0)
        sandbox.commands.get_background_command_logs.return_value = CommandLogs(content="x", cursor=cursor)
        result = _invoke(
            runner, ["command", "wait", "sb-1", "exec-1", "--cursor", "4"], sandbox=sandbox
        )
        assert result.exit_code == 1
        assert not result.stdout
        assert "cursor" in result.stderr
        sandbox.close.assert_called_once()

    def test_unknown_exit_code_is_not_success(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(running=False)
        sandbox.commands.get_background_command_logs.return_value = CommandLogs(content="", cursor=0)
        result = _invoke(runner, ["command", "wait", "sb-1", "exec-1"], sandbox=sandbox)
        assert result.exit_code == 1
        assert "exit code" in result.stderr

    def test_error_with_zero_exit_code_is_not_success(self, runner: CliRunner) -> None:
        sandbox = MagicMock()
        sandbox.commands.get_command_status.return_value = CommandStatus(
            running=False, exit_code=0, error="output copy failed"
        )
        sandbox.commands.get_background_command_logs.return_value = CommandLogs(content="", cursor=0)
        result = _invoke(runner, ["command", "wait", "sb-1", "exec-1"], sandbox=sandbox)
        assert result.exit_code == 1
        assert "output copy failed" in result.stderr


class TestCommandInterrupt:
    def test_interrupt_calls_sdk(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner, ["command", "interrupt", "sb-1", "exec-789"], sandbox=mock_sb
        )
        assert result.exit_code == 0
        mock_sb.commands.interrupt.assert_called_once_with("exec-789")
        assert "Interrupted: exec-789" in result.output


class TestCommandSession:
    def test_session_create(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_sb.id = "sb-1"
        mock_sb.commands.create_session.return_value = "sess-123"
        result = _invoke(
            runner,
            ["command", "session", "create", "sb-1", "--workdir", "/workspace", "-o", "json"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["session_id"] == "sess-123"
        mock_sb.commands.create_session.assert_called_once_with(working_directory="/workspace")

    def test_session_run(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        mock_execution = MagicMock()
        mock_execution.error = None
        mock_sb.commands.run_in_session.return_value = mock_execution
        result = _invoke(
            runner,
            ["command", "session", "run", "sb-1", "sess-123", "--timeout", "30s", "--", "pwd"],
            sandbox=mock_sb,
            output_format="table",
        )
        assert result.exit_code == 0
        mock_sb.commands.run_in_session.assert_called_once()
        assert mock_sb.commands.run_in_session.call_args.args[:2] == ("sess-123", "pwd")
        assert mock_sb.commands.run_in_session.call_args.kwargs["timeout"] == timedelta(seconds=30)
        assert mock_sb.commands.run_in_session.call_args.kwargs["handlers"].skip_accumulation is True

    def test_session_run_streams_without_accumulating_logs(
        self, runner: CliRunner
    ) -> None:
        mock_sb = MagicMock()
        captured: list[Execution] = []

        def fake_run_in_session(session_id, command, *, working_directory, timeout, handlers):
            assert session_id == "sess-123"
            assert handlers.skip_accumulation is True
            execution = Execution(id="sess-exec", execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)
            for idx in range(500):
                dispatcher.dispatch(
                    EventNode(type="stdout", text=f"line-{idx}\n", timestamp=idx + 1)
                )
            dispatcher.dispatch(
                EventNode(type="execution_complete", timestamp=501, execution_time=5)
            )
            captured.append(execution)
            return execution

        mock_sb.commands.run_in_session.side_effect = fake_run_in_session
        result = _invoke(
            runner,
            ["command", "session", "run", "sb-1", "sess-123", "--", "seq", "500"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        assert "line-0\n" in result.stdout
        assert "line-499\n" in result.stdout
        assert captured[0].logs.stdout == []
        assert captured[0].logs.stderr == []

    def test_session_delete(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()
        result = _invoke(
            runner,
            ["command", "session", "delete", "sb-1", "sess-123"],
            sandbox=mock_sb,
        )
        assert result.exit_code == 0
        mock_sb.commands.delete_session.assert_called_once_with("sess-123")
        assert "Deleted session: sess-123" in result.output

    def test_session_run_handles_incomplete_stream(self, runner: CliRunner) -> None:
        mock_sb = MagicMock()

        def fake_run_in_session(_sid, _cmd, *, working_directory, timeout, handlers):
            execution = Execution(id="sess-inc", execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)
            dispatcher.dispatch(EventNode(type="stdout", text="partial", timestamp=1))
            raise SandboxInternalException(
                "Session command stream ended without a terminal event",
                error=SandboxError(SandboxError.COMMAND_STREAM_INCOMPLETE),
            )

        mock_sb.commands.run_in_session.side_effect = fake_run_in_session
        result = _invoke(
            runner,
            ["command", "session", "run", "sb-1", "sess-123", "--", "pwd"],
            sandbox=mock_sb,
            output_format="raw",
        )
        assert result.exit_code == 1
        assert result.stdout == "partial\n"
        assert "The output stream ended before the command finished" in result.stderr
        mock_sb.close.assert_called_once()


# Stable diagnostics


class TestDiagnosticsCommands:
    def test_context_prints_structured_backend(self, runner: CliRunner) -> None:
        manager = MagicMock()
        manager.get_diagnostic_context.return_value = DiagnosticContext(
            sandboxId="sb-1", backendType="kubernetes",
            backendIdentifiers={"namespace": "tenant-ns"}, state="Pending",
        )
        result = _invoke(
            runner, ["diagnostics", "context", "sb-1", "-o", "json"], manager=manager,
        )
        assert result.exit_code == 0
        assert json.loads(result.output)["backend_identifiers"] == {"namespace": "tenant-ns"}
        manager.get_diagnostic_context.assert_called_once_with("sb-1")

    def test_logs_raw_prints_inline_content(self, runner: CliRunner) -> None:
        manager = MagicMock()
        manager.get_diagnostic_logs.return_value = DiagnosticContent(
            sandboxId="sb-1",
            kind="logs",
            scope="container",
            delivery="inline",
            contentType="text/plain; charset=utf-8",
            content="line 1\nline 2",
            truncated=False,
        )

        result = _invoke(
            runner,
            ["diagnostics", "logs", "sb-1", "--scope", "container", "-o", "raw"],
            manager=manager,
        )

        assert result.exit_code == 0
        assert "line 1\nline 2" in result.output
        manager.get_diagnostic_logs.assert_called_once_with("sb-1", scope="container")

    def test_events_json_prints_descriptor(self, runner: CliRunner) -> None:
        manager = MagicMock()
        manager.get_diagnostic_events.return_value = DiagnosticContent(
            sandboxId="sb-1",
            kind="events",
            scope="runtime",
            delivery="url",
            contentType="text/plain; charset=utf-8",
            contentUrl="https://example.com/events.txt",
            contentLength=12,
            truncated=False,
        )

        result = _invoke(
            runner,
            ["diagnostics", "events", "sb-1", "--scope", "runtime", "-o", "json"],
            manager=manager,
        )

        assert result.exit_code == 0
        data = json.loads(result.output)
        assert data["kind"] == "events"
        assert data["scope"] == "runtime"
        assert data["delivery"] == "url"
        assert data["content_url"] == "https://example.com/events.txt"
        assert data["content_length"] == 12
        manager.get_diagnostic_events.assert_called_once_with("sb-1", scope="runtime")

    def test_raw_url_delivery_prints_content_url(self, runner: CliRunner) -> None:
        manager = MagicMock()
        manager.get_diagnostic_logs.return_value = DiagnosticContent(
            sandboxId="sb-1",
            kind="logs",
            scope="container",
            delivery="url",
            contentType="text/plain; charset=utf-8",
            contentUrl="https://example.com/logs.txt",
            truncated=False,
        )

        result = _invoke(
            runner,
            ["diagnostics", "logs", "sb-1", "--scope", "container", "-o", "raw"],
            manager=manager,
        )

        assert result.exit_code == 0
        assert result.output.strip() == "https://example.com/logs.txt"


class _FakePTYWebSocket:
    """Minimal stand-in for a websockets client connection."""

    def __init__(self, incoming: list[bytes | str]) -> None:
        self.transport = MagicMock()
        self._incoming = list(incoming)
        self.sent: list[bytes | str] = []

    async def __aenter__(self) -> _FakePTYWebSocket:
        return self

    async def __aexit__(self, *exc_info: object) -> bool:
        return False

    def __aiter__(self) -> _FakePTYWebSocket:
        return self

    async def __anext__(self) -> bytes | str:
        if not self._incoming:
            raise StopAsyncIteration
        return self._incoming.pop(0)

    async def send(self, data: bytes | str) -> None:
        self.sent.append(data)


class _HeartbeatPTYWebSocket(_FakePTYWebSocket):
    """Keep the socket open and optionally answer application-level probes."""

    def __init__(self, reply: bytes | str | None) -> None:
        super().__init__(['{"type":"connected","mode":"pty","role":"holder"}'])
        self.reply = reply
        self.probes = 0
        self.responses: asyncio.Queue[bytes | str] = asyncio.Queue()

    async def __anext__(self) -> bytes | str:
        if self._incoming:
            return await super().__anext__()
        try:
            # Bound the fixture itself so the pre-fix client also returns.
            return await asyncio.wait_for(self.responses.get(), timeout=1)
        except asyncio.TimeoutError:
            raise StopAsyncIteration from None

    async def send(self, data: bytes | str) -> None:
        await super().send(data)
        if not isinstance(data, str) or json.loads(data).get("type") != "ping":
            return
        self.probes += 1
        if self.reply is not None and self.probes <= 10:
            self.responses.put_nowait(
                self.reply if self.probes < 10 else '{"type":"exit","exit_code":7}'
            )


class _BlockedSendPTYWebSocket(_HeartbeatPTYWebSocket):
    """The remote PTY keeps sending output while a client write is pending."""

    def __init__(self) -> None:
        super().__init__(reply=None)

    async def send(self, data: bytes | str) -> None:
        await super().send(data)
        if not isinstance(data, str) or json.loads(data).get("type") != "ping":
            return
        loop = asyncio.get_running_loop()
        output = loop.call_later(0.15, self.responses.put_nowait, b"\x01still running")
        exit_frame = loop.call_later(
            0.30, self.responses.put_nowait, '{"type":"exit","exit_code":7}'
        )
        try:
            await asyncio.Future()
        finally:
            output.cancel()
            exit_frame.cancel()


def _replay_frame(payload: bytes, offset: int = 0) -> bytes:
    return b"\x03" + offset.to_bytes(8, "big") + payload


def _invoke_terminal(
    runner: CliRunner,
    args: list[str],
    *,
    incoming: list,
    stdin_chunks: list[bytes] | None = None,
    connect_error: Exception | None = None,
    endpoint: str = "execd.example:44772",
    protocol: str = "http",
    websocket: _FakePTYWebSocket | None = None,
):
    """Run `osb terminal` with the execd PTY boundary fully mocked.

    Returns (result, fake_ws, create_mock, delete_mock, connect_calls, stdout).
    """
    sandbox = MagicMock()
    sandbox.get_endpoint.return_value = SandboxEndpoint(endpoint=endpoint)
    mock_ctx = _build_mock_client_context(sandbox=sandbox)
    connection = mock_ctx.connection_config
    connection.user_agent = "osb-test"
    connection.headers = {}
    connection.use_server_proxy = False
    connection.protocol = protocol
    connection.get_api_key.return_value = ""

    ws = websocket if websocket is not None else _FakePTYWebSocket(incoming)
    stdout = bytearray()
    connect_calls: list = []
    chunks = list(stdin_chunks or [])

    async def fake_stdin_read() -> bytes:
        if chunks:
            return chunks.pop(0)
        return b""

    def fake_connect(
        url: str, additional_headers: dict | None = None, **_kwargs: object
    ) -> _FakePTYWebSocket:
        connect_calls.append((url, additional_headers))
        if connect_error is not None:
            raise connect_error
        return ws

    with patch("opensandbox_cli.main.resolve_config") as mock_resolve, \
         patch("opensandbox_cli.main.ClientContext", return_value=mock_ctx), \
         patch("opensandbox_cli.commands.terminal._require_posix_tty"), \
         patch(
             "opensandbox_cli.commands.terminal._posix_tty_io",
             return_value=(fake_stdin_read, stdout.extend, lambda: (80, 24), 0),
         ), \
         patch(
             "opensandbox_cli.commands.terminal._raw_mode",
             return_value=nullcontext(),
         ), \
         patch(
             "opensandbox_cli.commands.terminal._create_pty_session",
             return_value="sess-1",
         ) as create, \
         patch("opensandbox_cli.commands.terminal._delete_pty_session") as delete, \
         patch(
             "opensandbox_cli.commands.terminal.websockets.connect",
             side_effect=fake_connect,
         ):
        mock_resolve.return_value = mock_ctx.resolved_config
        result = runner.invoke(cli, args, catch_exceptions=False)
    return result, ws, create, delete, connect_calls, stdout


class TestTerminal:
    @pytest.mark.parametrize(
        ("request_timeout", "cleanup_timeout"), [(30.0, 2.0), (1.5, 1.5)]
    )
    def test_finished_session_cleanup_uses_short_timeout(
        self, request_timeout: float, cleanup_timeout: float
    ) -> None:
        with patch("opensandbox_cli.commands.terminal.httpx.delete") as delete:
            _delete_pty_session(
                "http://localhost",
                {},
                "sess-1",
                timeout=timedelta(seconds=request_timeout),
            )
        delete.assert_called_once_with(
            "http://localhost/pty/sess-1", headers={}, timeout=cleanup_timeout
        )

    def test_finished_session_cleanup_ignores_timeout(self) -> None:
        with patch(
            "opensandbox_cli.commands.terminal.httpx.delete",
            side_effect=httpx.ReadTimeout("cleanup timed out"),
        ) as delete:
            _delete_pty_session(
                "http://localhost", {}, "sess-1", timeout=timedelta(seconds=30)
            )
        delete.assert_called_once()

    def test_renders_output_sends_stdin_and_exits_with_remote_code(
        self, runner: CliRunner
    ) -> None:
        incoming = [
            '{"type":"connected","mode":"pty","role":"holder"}',
            b"\x01hello",
            _replay_frame(b" world"),
            '{"type":"exit","exit_code":7}',
        ]

        result, ws, create, delete, connect_calls, stdout = _invoke_terminal(
            runner,
            ["terminal", "sbx-1"],
            incoming=incoming,
            stdin_chunks=[b"echo hi\n"],
        )

        assert result.exit_code == 7
        assert bytes(stdout) == b"hello world"
        assert json.loads(ws.sent[0]) == {"type": "resize", "cols": 80, "rows": 24}
        assert ws.sent[1] == b"\x00echo hi\n"
        create.assert_called_once()
        assert create.call_args.args[0] == "http://execd.example:44772"
        assert create.call_args.kwargs["workdir"] is None
        assert connect_calls == [
            ("ws://execd.example:44772/pty/sess-1/ws", {"User-Agent": "osb-test"})
        ]
        assert delete.call_args.args[2] == "sess-1"

    @pytest.mark.parametrize("chunks", [[b"~."], [b"\r~."], [b"\n", b"~", b"."]])
    def test_local_disconnect(self, runner: CliRunner, chunks: list[bytes]) -> None:
        ws = _HeartbeatPTYWebSocket(reply=None)
        result, _, _, delete, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], stdin_chunks=chunks, websocket=ws
        )
        assert result.exit_code == 0
        if chunks == [b"\r~."]:
            assert not any(isinstance(frame, bytes) for frame in ws.sent)
        assert "Disconnected locally. PTY session kept: sess-1" in result.output
        assert all(b"~" not in data for data in ws.sent if isinstance(data, bytes))
        ws.transport.abort.assert_called_once()
        delete.assert_not_called()

    def test_input_overflow_reports_disconnect(self, runner: CliRunner) -> None:
        ws = _HeartbeatPTYWebSocket(reply=None)
        result, _, _, delete, _, _ = _invoke_terminal(
            runner,
            ["terminal", "sbx-1"],
            incoming=[],
            stdin_chunks=[b"x"] * 1025,
            websocket=ws,
        )
        assert result.exit_code == 1
        assert "Terminal input buffer full." in result.output
        assert "The PTY session was kept on the sandbox: sess-1" in result.output
        assert "DELETE http://execd.example:44772/pty/sess-1" in result.output
        ws.transport.abort.assert_called_once()
        delete.assert_not_called()

    @pytest.mark.parametrize("split", [False, True])
    def test_literal_input(self, runner: CliRunner, split: bool) -> None:
        data = b"~~.\r~~\n~/\r~x\n\x00\xff~.\r~"
        chunks = [bytes([b]) for b in data] if split else [data]
        result, ws, _, _, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"],
            incoming=['{"type":"exit","exit_code":7}'], stdin_chunks=chunks,
        )
        assert result.exit_code == 7
        sent = b"".join(frame[1:] for frame in ws.sent if isinstance(frame, bytes))
        assert sent == b"~.\r~\n~/\r~x\n\x00\xff~.\r~"

    @pytest.mark.parametrize("block_resize", [False, True])
    def test_escape_restores_tty_during_blocked_send(self, block_resize: bool) -> None:
        pty = pytest.importorskip("pty")
        termios = pytest.importorskip("termios")

        async def scenario() -> None:
            master, slave = pty.openpty()
            cancelled = asyncio.Event()

            async def handle(ws: websockets.ServerConnection) -> None:
                await ws.wait_closed()

            async def send(ws: websockets.ClientConnection, data: bytes | str) -> None:
                if isinstance(data, str) and not block_resize:
                    os.write(master, b"x")
                    return
                os.write(master, b"\r~.")
                try:
                    await asyncio.Future()
                except asyncio.CancelledError:
                    cancelled.set()
                    raise

            try:
                async with websockets.serve(handle, "127.0.0.1", 0) as server:
                    port = server.sockets[0].getsockname()[1]
                    previous = termios.tcgetattr(slave)
                    with (
                        patch.object(websockets.ClientConnection, "send", send),
                        pytest.raises(_LocalDisconnect),
                        _raw_mode(slave),
                    ):
                        assert termios.tcgetattr(slave) != previous
                        await asyncio.wait_for(
                            _connect_and_stream(
                                f"ws://127.0.0.1:{port}",
                                {},
                                stdin_read=_make_stdin_reader(slave),
                                stdout_write=lambda _: None,
                                get_size=lambda: (80, 24),
                            ),
                            timeout=1,
                        )
                    assert cancelled.is_set()
                    restored = termios.tcgetattr(slave)
                    if sys.platform == "darwin":
                        restored[3] &= ~termios.PENDIN
                        previous[3] &= ~termios.PENDIN
                    assert restored == previous
            finally:
                os.close(master)
                os.close(slave)

        asyncio.run(scenario())

    def test_unresponsive_sandbox_times_out_but_keeps_session(
        self, runner: CliRunner, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        ws = _HeartbeatPTYWebSocket(reply=None)
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_INTERVAL", 0.01
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_TIMEOUT", 0.05
        )

        result, _, _, delete, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], websocket=ws
        )

        assert result.exit_code == 1
        assert "Terminal connection timed out waiting for the sandbox." in result.output
        assert "The PTY session was kept on the sandbox: sess-1" in result.output
        assert ws.probes >= 1
        delete.assert_not_called()

    @pytest.mark.parametrize("reply", ['{"type":"pong"}', b"\x01hello"])
    def test_healthy_idle_terminal_preserves_output_and_exit_status(
        self, runner: CliRunner, monkeypatch: pytest.MonkeyPatch, reply: bytes | str
    ) -> None:
        ws = _HeartbeatPTYWebSocket(reply=reply)
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_INTERVAL", 0.03
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_TIMEOUT", 0.2
        )

        result, _, _, delete, _, stdout = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], websocket=ws
        )

        assert result.exit_code == 7
        assert stdout == (b"hello" * 9 if isinstance(reply, bytes) else b"")
        assert ws.probes >= 10
        delete.assert_called_once()

    def test_remote_output_keeps_terminal_alive_during_a_pending_write(
        self, runner: CliRunner, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        ws = _BlockedSendPTYWebSocket()
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_INTERVAL", 0.01
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_TIMEOUT", 0.2
        )

        result, _, _, _, _, stdout = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], websocket=ws
        )

        assert result.exit_code == 7
        assert stdout == b"still running"

    def test_delayed_connected_frame_extends_terminal_liveness(
        self, runner: CliRunner, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        class StartingPTY(_FakePTYWebSocket):
            async def __anext__(self) -> bytes | str:
                await asyncio.sleep(0.12)
                return await super().__anext__()

        # Every frame arrives within the idle window of its predecessor; the
        # first pong arrives outside the original window from the WS handshake.
        ws = StartingPTY(
            [
                '{"type":"connected","mode":"pty","role":"holder","session_id":"sess-1"}',
                '{"type":"pong"}',
                '{"type":"exit","exit_code":7}',
            ]
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_INTERVAL", 0.03
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_TIMEOUT", 0.14
        )

        result, _, _, delete, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], websocket=ws
        )

        assert result.exit_code == 7
        delete.assert_called_once()

    def test_disconnected_terminal_keeps_session(self, runner: CliRunner) -> None:
        result, _, _, delete, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[]
        )

        assert result.exit_code == 1
        assert "The PTY session was kept on the sandbox: sess-1" in result.output
        assert "Terminal connection lost." in result.output
        delete.assert_not_called()

    def test_failed_connection_removes_unstarted_session(self, runner: CliRunner) -> None:
        result, _, _, delete, _, _ = _invoke_terminal(
            runner, ["terminal", "sbx-1"], incoming=[], connect_error=OSError("closed")
        )

        assert result.exit_code == 1
        assert "Terminal connection failed: closed" in result.output
        delete.assert_called_once()

    def test_heartbeat_timeout_restores_real_tty(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        pty = pytest.importorskip("pty")
        termios = pytest.importorskip("termios")
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_INTERVAL", 0.01
        )
        monkeypatch.setattr(
            "opensandbox_cli.commands.terminal.PTY_HEARTBEAT_TIMEOUT", 0.1
        )

        async def scenario() -> None:
            probe_seen = asyncio.Event()

            async def handle(ws: websockets.ServerConnection) -> None:
                async for message in ws:
                    if isinstance(message, str) and json.loads(message).get("type") == "ping":
                        probe_seen.set()

            async def stdin_read() -> bytes:
                return b""

            async with websockets.serve(handle, "127.0.0.1", 0) as server:
                port = server.sockets[0].getsockname()[1]
                master, slave = pty.openpty()
                try:
                    previous = termios.tcgetattr(slave)
                    with pytest.raises(_TerminalHeartbeatTimeout), _raw_mode(slave):
                        assert termios.tcgetattr(slave) != previous
                        await asyncio.wait_for(
                            _connect_and_stream(
                                f"ws://127.0.0.1:{port}",
                                {},
                                stdin_read=stdin_read,
                                stdout_write=lambda _: None,
                                get_size=lambda: (80, 24),
                            ),
                            timeout=3,
                        )
                    assert probe_seen.is_set()
                    restored = termios.tcgetattr(slave)
                    if sys.platform == "darwin":
                        # macOS can set PENDIN when canonical mode is restored.
                        # Compare the terminal settings independently of pending input.
                        restored[3] &= ~termios.PENDIN
                        previous[3] &= ~termios.PENDIN
                    assert restored == previous
                finally:
                    os.close(master)
                    os.close(slave)

        asyncio.run(scenario())

    def test_workdir_is_forwarded_to_session_creation(
        self, runner: CliRunner
    ) -> None:
        incoming = ['{"type":"exit","exit_code":0}']

        result, _, create, _, _, _ = _invoke_terminal(
            runner,
            ["terminal", "sbx-1", "-w", "/tmp"],
            incoming=incoming,
        )

        assert result.exit_code == 0
        assert create.call_args.kwargs["workdir"] == "/tmp"

    @pytest.mark.parametrize(
        ("endpoint", "protocol", "http_base", "ws_base"),
        [
            (
                "https://sandbox.example.com",
                "https",
                "https://sandbox.example.com",
                "wss://sandbox.example.com",
            ),
            (
                "http://sandbox.example.com:8080/",
                "http",
                "http://sandbox.example.com:8080",
                "ws://sandbox.example.com:8080",
            ),
            (
                "sandbox.example.com/sandboxes/sbx-1/port/44772",
                "https",
                "https://sandbox.example.com/sandboxes/sbx-1/port/44772",
                "wss://sandbox.example.com/sandboxes/sbx-1/port/44772",
            ),
            (
                "https://gw.example.com:8443/sandboxes/sbx-1/port/44772/",
                "http",
                "https://gw.example.com:8443/sandboxes/sbx-1/port/44772",
                "wss://gw.example.com:8443/sandboxes/sbx-1/port/44772",
            ),
            (
                "HTTP://sandbox.example.com",
                "https",
                "http://sandbox.example.com",
                "ws://sandbox.example.com",
            ),
        ],
    )
    def test_endpoint_scheme_is_preserved_or_defaulted(
        self,
        runner: CliRunner,
        endpoint: str,
        protocol: str,
        http_base: str,
        ws_base: str,
    ) -> None:
        result, _, create, delete, connect_calls, _ = _invoke_terminal(
            runner,
            ["terminal", "sbx-1"],
            incoming=['{"type":"exit","exit_code":0}'],
            endpoint=endpoint,
            protocol=protocol,
        )

        assert result.exit_code == 0
        assert create.call_args.args[0] == http_base
        assert connect_calls[0][0] == f"{ws_base}/pty/sess-1/ws"
        assert delete.call_args.args[0] == http_base


class TestStreamPTY:
    def test_error_frames_are_collected_and_exit_code_returned(self) -> None:
        async def scenario() -> tuple[tuple[int | None, list[str]], bytes]:
            ws = _FakePTYWebSocket(
                [
                    b"\x01out",
                    '{"type":"error","error":"boom"}',
                    '{"type":"exit","exit_code":3}',
                ]
            )

            async def stdin_read() -> bytes:
                return b""

            chunks = bytearray()
            return await stream_pty(
                ws, stdin_read=stdin_read, stdout_write=chunks.extend
            ), bytes(chunks)

        (exit_code, errors), written = asyncio.run(scenario())
        assert (exit_code, errors) == (3, ["boom"])
        assert written == b"out"

    def test_replay_frames_skip_offset_and_still_render(self) -> None:
        async def scenario() -> bytes:
            ws = _FakePTYWebSocket([_replay_frame(b"scrollback", offset=42)])

            async def stdin_read() -> bytes:
                return b""

            chunks = bytearray()
            await stream_pty(ws, stdin_read=stdin_read, stdout_write=chunks.extend)
            return bytes(chunks)

        assert asyncio.run(scenario()) == b"scrollback"

    def test_non_dict_json_frames_are_ignored(self) -> None:
        async def scenario() -> tuple[int | None, list[str]]:
            ws = _FakePTYWebSocket(
                [
                    '"just-a-string"',
                    "[1, 2, 3]",
                    '{"type":"exit","exit_code":"not-an-int"}',
                ]
            )

            async def stdin_read() -> bytes:
                return b""

            return await stream_pty(ws, stdin_read=stdin_read, stdout_write=lambda _: None)

        assert asyncio.run(scenario()) == (1, [])


class TestClientContextTransport:
    def test_shared_transport_stays_open_until_context_close(self, tmp_path: Path) -> None:
        ctx = ClientContext(
            resolved_config={
                "api_key": "k",
                "domain": "localhost:8080",
                "protocol": "http",
                "request_timeout": 30,
                "use_server_proxy": False,
                "color": False,
            },
            config_path=tmp_path / "config.toml",
            cli_overrides={},
        )
        conn = ctx.connection_config
        assert conn.transport is not None
        assert conn.owns_transport is False

        with patch.object(conn.transport, "close", wraps=conn.transport.close) as close_spy:
            # Individual SDK consumer close() calls must not tear down the shared pool.
            conn.close_transport_if_owned()
            close_spy.assert_not_called()

            ctx.close()
            close_spy.assert_called_once()
