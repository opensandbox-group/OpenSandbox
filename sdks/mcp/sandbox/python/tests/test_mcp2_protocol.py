# Copyright 2026 The OpenSandbox Authors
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

"""Protocol-level regressions for the MCP 2.x server migration."""

from __future__ import annotations

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone
from unittest.mock import ANY, AsyncMock, create_autospec

import anyio
import pytest
from mcp import types
from mcp.client.session import ClientSession
from mcp.shared.memory import create_client_server_memory_streams
from mcp_types.version import HANDSHAKE_PROTOCOL_VERSIONS, LATEST_HANDSHAKE_VERSION
from opensandbox import Sandbox
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.execd import CommandLogs, CommandStatus
from opensandbox.models.sandboxes import SandboxImageAuth, SandboxImageSpec, SandboxInfo

from opensandbox_mcp.server import create_server

_EXPECTED_TOOL_COUNT = 23
_EXPECTED_NEGOTIATED_VERSION = LATEST_HANDSHAKE_VERSION


class _FakeManager:
    def __init__(self, config) -> None:
        self.config = config
        self.closed = False
        self.killed: list[str] = []
        self.paused: list[str] = []

    @classmethod
    async def create(cls, connection_config=None):
        return cls(connection_config)

    async def kill_sandbox(self, sandbox_id: str) -> None:
        self.killed.append(sandbox_id)

    async def pause_sandbox(self, sandbox_id: str) -> None:
        self.paused.append(sandbox_id)

    async def close(self) -> None:
        self.closed = True


class _FakeCommands:
    async def get_command_status(self, execution_id: str) -> CommandStatus:
        if execution_id == "cmd-missing":
            raise SandboxApiException(
                f"command not found: {execution_id}", status_code=404
            )
        return CommandStatus(
            id=execution_id, running=False, exit_code=3, error="exit status 3"
        )

    async def get_background_command_logs(
        self, execution_id: str, cursor: int | None = None
    ) -> CommandLogs:
        return CommandLogs(content="第2步\n", cursor=(cursor or 0) + 8)


class _FakeSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.commands = _FakeCommands()

    async def close(self) -> None:
        return None

    async def get_info(self) -> SandboxInfo:
        return SandboxInfo(
            id=self.id,
            status={"state": "Running"},
            entrypoint=[],
            created_at=datetime(2026, 1, 1, tzinfo=timezone.utc),
        )


class _FakeSandboxModule:
    @staticmethod
    async def connect(sandbox_id, connection_config=None, **kwargs):
        return _FakeSandbox(sandbox_id)


@asynccontextmanager
async def _client_session() -> AsyncIterator[ClientSession]:
    server = create_server()
    async with create_client_server_memory_streams() as (
        client_streams,
        server_streams,
    ):
        async with anyio.create_task_group() as task_group:
            task_group.start_soon(
                server._lowlevel_server.run,
                server_streams[0],
                server_streams[1],
                server._lowlevel_server.create_initialization_options(),
            )
            async with ClientSession(*client_streams) as session:
                yield session
            task_group.cancel_scope.cancel()


def _text_content(result: types.CallToolResult) -> str:
    return "\n".join(
        block.text for block in result.content if isinstance(block, types.TextContent)
    )


async def test_mcp2_initialize_and_list_tools() -> None:
    async with _client_session() as mcp_session:
        initialized = await mcp_session.initialize()
        negotiated_version = mcp_session.protocol_version
        listed = await mcp_session.list_tools()

    names = {tool.name for tool in listed.tools}
    assert initialized.protocol_version == _EXPECTED_NEGOTIATED_VERSION
    assert negotiated_version == _EXPECTED_NEGOTIATED_VERSION
    assert initialized.server_info.name == "OpenSandbox Sandbox"
    assert initialized.capabilities.tools is not None
    assert len(names) == _EXPECTED_TOOL_COUNT
    assert {
        "sandbox_create",
        "sandbox_kill",
        "sandbox_pause",
        "sandbox_resume",
        "command_run",
        "command_get_status",
        "command_get_logs",
        "file_read",
        "file_write",
    } <= names


async def test_mcp2_tool_call_round_trips_structured_output(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool(
            "sandbox_kill", {"sandbox_id": "sandbox-1"}
        )

    assert isinstance(result, types.CallToolResult)
    assert result.is_error is False
    assert result.structured_content == {"status": "killed"}


async def test_mcp2_sandbox_pause_round_trips_structured_output(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool(
            "sandbox_pause", {"sandbox_id": "sandbox-1"}
        )

    assert isinstance(result, types.CallToolResult)
    assert result.is_error is False
    assert result.structured_content == {"status": "paused"}


@pytest.mark.parametrize(
    ("arguments", "expected_source", "expected_options"),
    [
        (
            {
                "image": "python:3.12",
                "auth_username": "example-user",
                "auth_password": "example-password",
                "entrypoint": ["python", "app.py"],
                "env": {"MODE": "test"},
            },
            SandboxImageSpec(
                image="python:3.12",
                auth=SandboxImageAuth(
                    username="example-user", password="example-password"
                ),
            ),
            {
                "snapshot_id": None,
                "inherit_snapshot_resources": False,
                "resource": None,
                "entrypoint": ["python", "app.py"],
                "env": {"MODE": "test"},
            },
        ),
        ({"template_id": "tpl-1"}, "tpl-1", {"env": None}),
        (
            {
                "template_id": "tpl-1",
                "env": {"MODE": "test", "EMPTY": ""},
                "extensions": {
                    "bootstrap.execd.runtime-init": "enable",
                    "poolRef": "pool-1",
                },
            },
            "tpl-1",
            {"env": {"MODE": "test", "EMPTY": ""}},
        ),
        ({"template_id": "tpl-1", "env": {}}, "tpl-1", {"env": None}),
        ({"template_id": "tpl-1", "resource": {}}, "tpl-1", {"env": None}),
        (
            {
                "template_id": " tpl-1 ",
                "auth_username": "",
                "auth_password": "",
                "entrypoint": [],
            },
            "tpl-1",
            {"env": None},
        ),
        (
            {"snapshot_id": " snap-1 ", "entrypoint": []},
            None,
            {
                "snapshot_id": "snap-1",
                "inherit_snapshot_resources": True,
                "resource": None,
                "entrypoint": None,
                "env": None,
            },
        ),
        (
            {"snapshot_id": "snap-1", "resource": {}},
            None,
            {
                "snapshot_id": "snap-1",
                "inherit_snapshot_resources": True,
                "resource": None,
                "entrypoint": None,
                "env": None,
            },
        ),
        (
            {"snapshot_id": "snap-1", "resource": {"cpu": "2", "memory": "4Gi"}},
            None,
            {
                "snapshot_id": "snap-1",
                "inherit_snapshot_resources": False,
                "resource": {"cpu": "2", "memory": "4Gi"},
                "entrypoint": None,
                "env": None,
            },
        ),
    ],
    ids=[
        "image",
        "template",
        "template-env",
        "template-empty-env",
        "template-empty-resource",
        "template-empty-image-options",
        "snapshot-inherited",
        "snapshot-empty",
        "snapshot-explicit",
    ],
)
async def test_mcp2_sandbox_create_registers_sandbox_for_each_source(
    monkeypatch: pytest.MonkeyPatch,
    arguments: dict[str, object],
    expected_source: SandboxImageSpec | str | None,
    expected_options: dict[str, object],
) -> None:
    sandbox = _FakeSandbox("sbx-created")
    create = create_autospec(Sandbox.create, return_value=sandbox)
    create_from_template = create_autospec(Sandbox.create_from_template, return_value=sandbox)
    monkeypatch.setattr(Sandbox, "create", create)
    monkeypatch.setattr(Sandbox, "create_from_template", create_from_template)
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        created = await mcp_session.call_tool(
            "sandbox_create",
            {**arguments, "timeout_seconds": 90, "metadata": {"purpose": "test"}},
        )
        assert created.is_error is False
        assert created.structured_content is not None
        assert created.structured_content["sandbox_id"] == sandbox.id
        info = await mcp_session.call_tool("sandbox_get_info", {"sandbox_id": sandbox.id})
        assert info.is_error is False
        assert info.structured_content == created.structured_content["info"]

    if "template_id" in arguments:
        called, unused = create_from_template, create
    else:
        called, unused = create, create_from_template
    called.assert_awaited_once_with(
        expected_source,
        timeout=timedelta(seconds=90),
        ready_timeout=timedelta(seconds=30),
        metadata={"purpose": "test"},
        network_policy=None,
        extensions=arguments.get("extensions"),
        health_check_polling_interval=timedelta(milliseconds=200),
        skip_health_check=False,
        connection_config=ANY,
        **expected_options,
    )
    unused.assert_not_awaited()


@pytest.mark.parametrize(
    ("arguments", "message"),
    [
        ({}, "Provide exactly one of image, template_id, or snapshot_id"),
        (
            {"image": "alpine", "template_id": "tpl-1"},
            "Provide exactly one of image, template_id, or snapshot_id",
        ),
        (
            {"image": "alpine", "snapshot_id": "snap-1"},
            "Provide exactly one of image, template_id, or snapshot_id",
        ),
        (
            {"template_id": "tpl-1", "snapshot_id": "snap-1"},
            "Provide exactly one of image, template_id, or snapshot_id",
        ),
        ({"image": " "}, "image cannot be blank"),
        ({"template_id": " "}, "template_id cannot be blank"),
        ({"snapshot_id": " "}, "snapshot_id cannot be blank"),
        (
            {"template_id": "tpl-1", "env": {"MODE": "test"}},
            'extensions["bootstrap.execd.runtime-init"] = "enable"',
        ),
        (
            {
                "template_id": "tpl-1",
                "env": {"MODE": "test"},
                "extensions": {"bootstrap.execd.runtime-init": "true"},
            },
            'extensions["bootstrap.execd.runtime-init"] = "enable"',
        ),
        (
            {"template_id": "tpl-1", "resource": {"cpu": "2"}},
            "resource cannot be provided with template_id",
        ),
        (
            {"template_id": "tpl-1", "entrypoint": ["sh"]},
            "entrypoint requires image",
        ),
        (
            {"snapshot_id": "snap-1", "entrypoint": ["sh"]},
            "entrypoint requires image",
        ),
        (
            {"snapshot_id": "snap-1", "auth_username": "example-user"},
            "auth_username and auth_password require image",
        ),
    ],
)
async def test_mcp2_sandbox_create_rejects_invalid_source_options(
    monkeypatch: pytest.MonkeyPatch, arguments: dict[str, object], message: str
) -> None:
    create = AsyncMock()
    create_from_template = AsyncMock()
    monkeypatch.setattr(Sandbox, "create", create)
    monkeypatch.setattr(Sandbox, "create_from_template", create_from_template)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool("sandbox_create", arguments)

    assert result.is_error is True
    assert message in _text_content(result)
    create.assert_not_awaited()
    create_from_template.assert_not_awaited()


async def test_mcp2_expected_tool_errors_keep_actionable_message() -> None:
    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool(
            "sandbox_create",
            {"image": "example", "auth_username": "user"},
        )

    assert isinstance(result, types.CallToolResult)
    assert result.is_error is True
    assert "auth_username and auth_password must be provided together" in _text_content(
        result
    )


async def test_mcp2_sandbox_errors_keep_actionable_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _MissingSandboxManager(_FakeManager):
        async def kill_sandbox(self, sandbox_id: str) -> None:
            raise SandboxApiException(f"Sandbox {sandbox_id} not found", status_code=404)

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _MissingSandboxManager)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool(
            "sandbox_kill", {"sandbox_id": "sbx-missing"}
        )

    assert isinstance(result, types.CallToolResult)
    assert result.is_error is True
    assert "Sandbox sbx-missing not found" in _text_content(result)


async def test_mcp2_command_get_logs_schema_has_optional_cursor() -> None:
    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        listed = await mcp_session.list_tools()

    tools = {tool.name: tool for tool in listed.tools}
    logs_schema = tools["command_get_logs"].input_schema
    assert logs_schema["required"] == ["sandbox_id", "execution_id"]
    assert {"type": "integer"} in logs_schema["properties"]["cursor"]["anyOf"]
    assert tools["command_get_status"].input_schema["required"] == [
        "sandbox_id",
        "execution_id",
    ]


async def test_mcp2_sandbox_renew_describes_expiration_from_now() -> None:
    # Renewal sets expiresAt = now + timeout_seconds and may shorten the
    # sandbox's life; an "additional lifetime" wording makes agents cut a
    # long-lived sandbox short when they ask for "a few more minutes".
    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        listed = await mcp_session.list_tools()

    tools = {tool.name: tool for tool in listed.tools}
    description = tools["sandbox_renew"].description or ""
    assert "Additional lifetime" not in description
    assert "from now" in description
    assert "shorten" in description


async def test_mcp2_command_status_and_logs_round_trip(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        status = await mcp_session.call_tool(
            "command_get_status",
            {
                "sandbox_id": "sbx-1",
                "execution_id": "cmd-1",
                "connect_if_missing": True,
            },
        )
        logs = await mcp_session.call_tool(
            "command_get_logs",
            {"sandbox_id": "sbx-1", "execution_id": "cmd-1", "cursor": 8},
        )

    assert status.is_error is False
    assert status.structured_content is not None
    assert status.structured_content["running"] is False
    assert status.structured_content["exit_code"] == 3
    assert status.structured_content["error"] == "exit status 3"
    assert logs.is_error is False
    assert logs.structured_content == {"content": "第2步\n", "cursor": 16}


async def test_mcp2_command_status_errors_keep_actionable_message(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool(
            "command_get_status",
            {
                "sandbox_id": "sbx-1",
                "execution_id": "cmd-missing",
                "connect_if_missing": True,
            },
        )

    assert result.is_error is True
    assert "command not found: cmd-missing" in _text_content(result)


async def test_file_write_rejects_unsupported_encoding_before_connecting(
    monkeypatch: pytest.MonkeyPatch, invalid_encoding: str
) -> None:
    connect = AsyncMock(side_effect=AssertionError("unexpected connection"))
    monkeypatch.setattr(Sandbox, "connect", connect)
    async with _client_session() as session:
        await session.initialize()
        result = await session.call_tool(
            "file_write",
            {
                "sandbox_id": "sbx-1",
                "path": "/tmp/example.txt",
                "content": "hello",
                "encoding": invalid_encoding,
                "connect_if_missing": True,
            },
        )

    assert result.is_error is True
    assert f"Unsupported text encoding: {invalid_encoding!r}" in _text_content(result)
    connect.assert_not_awaited()


async def test_file_write_passes_valid_text_encoding_to_sdk(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    sandbox = AsyncMock(id="sbx-1")
    monkeypatch.setattr(Sandbox, "connect", AsyncMock(return_value=sandbox))
    async with _client_session() as session:
        await session.initialize()
        result = await session.call_tool(
            "file_write",
            {
                "sandbox_id": "sbx-1",
                "path": "/tmp/example.txt",
                "content": "café",
                "encoding": "latin-1",
                "connect_if_missing": True,
            },
        )

    assert result.structured_content == {"status": "written"}
    sandbox.files.write_file.assert_awaited_once_with(
        "/tmp/example.txt", "café", encoding="latin-1", mode=755, owner=None, group=None
    )


async def test_mcp2_unknown_tool_is_an_error_result() -> None:
    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        result = await mcp_session.call_tool("does_not_exist", {})

    assert isinstance(result, types.CallToolResult)
    assert result.is_error is True
    assert "Unknown tool: does_not_exist" in _text_content(result)


@pytest.mark.parametrize(
    "offered_version",
    (*HANDSHAKE_PROTOCOL_VERSIONS, "2099-01-01"),
)
async def test_mcp2_handshake_version_negotiation_and_legacy_tools(
    offered_version: str,
) -> None:
    expected_version = (
        offered_version
        if offered_version in HANDSHAKE_PROTOCOL_VERSIONS
        else _EXPECTED_NEGOTIATED_VERSION
    )

    async with _client_session() as mcp_session:
        initialized = await mcp_session.send_request(
            types.InitializeRequest(
                params=types.InitializeRequestParams(
                    protocol_version=offered_version,
                    capabilities=types.ClientCapabilities(),
                    client_info=types.Implementation(
                        name="protocol-regression-client",
                        version="1.0.0",
                    ),
                )
            ),
            types.InitializeResult,
        )
        mcp_session.adopt(initialized)
        await mcp_session.send_notification(types.InitializedNotification())
        listed = await mcp_session.list_tools()

    assert initialized.protocol_version == expected_version
    assert len(listed.tools) == _EXPECTED_TOOL_COUNT
