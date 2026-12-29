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
#
from __future__ import annotations

import pytest
from mcp.server.mcpserver.exceptions import ToolError
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import InvalidArgumentException, SandboxApiException
from opensandbox.models.execd import Execution

from opensandbox_mcp.server import register_tools


class _FakeMCP:

    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


class _FakeCommands:
    """Records SDK session calls and returns canned results."""

    def __init__(self) -> None:
        self.calls: list[tuple] = []
        self.error: Exception | None = None

    async def create_session(self, *, working_directory: str | None = None) -> str:
        self.calls.append(("create_session", working_directory))
        if self.error is not None:
            raise self.error
        return "sess-1"

    async def run_in_session(
        self, session_id, command, *, working_directory=None, timeout=None
    ) -> Execution:
        self.calls.append(
            ("run_in_session", session_id, command, working_directory, timeout)
        )
        if self.error is not None:
            raise self.error
        return Execution(id=session_id, exit_code=0)

    async def delete_session(self, session_id: str) -> None:
        self.calls.append(("delete_session", session_id))
        if self.error is not None:
            raise self.error


class _FakeSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.commands = _FakeCommands()


@pytest.fixture()
async def server():
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    sandbox = _FakeSandbox("sbx-1")
    await state.add(sandbox)
    return fake, state, sandbox


async def test_create_returns_the_session_id(server) -> None:
    fake, _, sandbox = server

    session = await fake.tools["command_session_create"]("sbx-1")

    assert session.sandbox_id == "sbx-1"
    assert session.session_id == "sess-1"
    assert sandbox.commands.calls == [("create_session", None)]


async def test_create_forwards_working_directory(server) -> None:
    fake, _, sandbox = server

    await fake.tools["command_session_create"]("sbx-1", working_directory="/app")

    assert sandbox.commands.calls == [("create_session", "/app")]


async def test_run_forwards_command_to_the_session(server) -> None:
    fake, _, sandbox = server

    execution = await fake.tools["command_session_run"](
        "sbx-1", "sess-1", "export ENV=ci", working_directory="/app"
    )

    assert execution.exit_code == 0
    assert sandbox.commands.calls == [
        ("run_in_session", "sess-1", "export ENV=ci", "/app", None)
    ]


async def test_run_forwards_timeout_seconds(server) -> None:
    fake, _, sandbox = server

    await fake.tools["command_session_run"](
        "sbx-1", "sess-1", "make test", timeout_seconds=90
    )

    timeout = sandbox.commands.calls[0][4]
    assert timeout.total_seconds() == 90


@pytest.mark.parametrize("timeout_seconds", [0, -5, 1e-7, 0.0005])
async def test_run_rejects_sub_millisecond_timeout(server, timeout_seconds) -> None:
    fake, _, sandbox = server

    with pytest.raises(ToolError, match="timeout_seconds"):
        await fake.tools["command_session_run"](
            "sbx-1", "sess-1", "ls", timeout_seconds=timeout_seconds
        )
    assert sandbox.commands.calls == []


async def test_delete_reports_deleted(server) -> None:
    fake, _, sandbox = server

    result = await fake.tools["command_session_delete"]("sbx-1", "sess-1")

    assert result.status == "deleted"
    assert sandbox.commands.calls == [("delete_session", "sess-1")]


async def test_session_workflow_reuses_one_session(server) -> None:
    fake, _, sandbox = server

    session = await fake.tools["command_session_create"]("sbx-1")
    await fake.tools["command_session_run"]("sbx-1", session.session_id, "cd /app")
    await fake.tools["command_session_run"]("sbx-1", session.session_id, "pwd")
    await fake.tools["command_session_delete"]("sbx-1", session.session_id)

    assert sandbox.commands.calls == [
        ("create_session", None),
        ("run_in_session", "sess-1", "cd /app", None, None),
        ("run_in_session", "sess-1", "pwd", None, None),
        ("delete_session", "sess-1"),
    ]


_SESSION_TOOL_ARGS = [
    ("command_session_create", ()),
    ("command_session_run", ("sess-missing", "ls")),
    ("command_session_delete", ("sess-missing",)),
]


@pytest.mark.parametrize(("tool_name", "args"), _SESSION_TOOL_ARGS)
async def test_sdk_errors_become_tool_errors(server, tool_name, args) -> None:
    fake, _, sandbox = server
    sandbox.commands.error = SandboxApiException(
        "session sess-missing not found", status_code=404
    )

    with pytest.raises(ToolError, match="session sess-missing not found"):
        await fake.tools[tool_name]("sbx-1", *args)


async def test_sdk_argument_errors_become_tool_errors(server) -> None:
    fake, _, sandbox = server
    sandbox.commands.error = InvalidArgumentException("session_id cannot be empty")

    with pytest.raises(ToolError, match="session_id cannot be empty"):
        await fake.tools["command_session_run"]("sbx-1", " ", "ls")


@pytest.mark.parametrize(("tool_name", "args"), _SESSION_TOOL_ARGS)
async def test_unregistered_sandbox_requires_connect(server, tool_name, args) -> None:
    fake, _, _ = server

    with pytest.raises(ToolError, match="Sandbox not found in local registry"):
        await fake.tools[tool_name]("sbx-unknown", *args)


async def test_connect_if_missing_registers_sandbox(server, monkeypatch) -> None:
    fake, state, _ = server
    connected: list[str] = []

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            connected.append(sandbox_id)
            return _FakeSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    session = await fake.tools["command_session_create"](
        "sbx-new", connect_if_missing=True
    )
    await fake.tools["command_session_run"]("sbx-new", session.session_id, "ls")

    assert connected == ["sbx-new"]
    assert state.sandboxes["sbx-new"].commands.calls == [
        ("create_session", None),
        ("run_in_session", "sess-1", "ls", None, None),
    ]
