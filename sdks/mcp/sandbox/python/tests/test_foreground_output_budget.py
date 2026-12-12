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

"""Tests for foreground command_run output budgeting and timeout forwarding."""

from __future__ import annotations

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import timedelta

import anyio
import pytest
from mcp import types
from mcp.client.session import ClientSession
from mcp.server.mcpserver.exceptions import ToolError
from mcp.shared.memory import create_client_server_memory_streams
from opensandbox.adapters.converter.event_node import EventNode, EventNodeError
from opensandbox.adapters.converter.execution_event_dispatcher import (
    ExecutionEventDispatcher,
)
from opensandbox.config import ConnectionConfig
from opensandbox.models.execd import (
    Execution,
    ExecutionComplete,
    ExecutionError,
    ExecutionHandlers,
    ExecutionLogs,
    ExecutionResult,
    OutputMessage,
    RunCommandOpts,
)

from opensandbox_mcp.server import (
    DEFAULT_MAX_OUTPUT_BYTES,
    MAX_FOREGROUND_OUTPUT_BYTES,
    MAX_STREAM_MESSAGES,
    CommandExecution,
    ServerState,
    _truncate_utf8_prefix,
    create_server,
    register_tools,
)


class _FakeMCP:
    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


class _StreamingFakeCommands:
    """Simulates SDK CommandsAdapter.run using the real ExecutionEventDispatcher."""

    def __init__(self) -> None:
        self.last_command: str | None = None
        self.last_opts: RunCommandOpts | None = None
        self.last_handlers: ExecutionHandlers | None = None
        self.last_sdk_execution: Execution | None = None
        self.events: list[EventNode] = []
        self.canned_execution: Execution | None = None

    async def run(
        self,
        command: str,
        *,
        opts: RunCommandOpts | None = None,
        handlers: ExecutionHandlers | None = None,
    ) -> Execution:
        self.last_command = command
        self.last_opts = opts
        self.last_handlers = handlers
        if self.canned_execution is not None:
            return self.canned_execution

        execution = Execution(id=None, result=[], error=None)
        dispatcher = ExecutionEventDispatcher(execution, handlers)
        for event in self.events:
            await dispatcher.dispatch(event)

        if opts is None or not opts.background:
            if execution.error is not None:
                execution.exit_code = execution.error.exit_code
            elif execution.complete is not None:
                execution.exit_code = 0
        self.last_sdk_execution = execution
        return execution


class _FakeSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.commands = _StreamingFakeCommands()


@pytest.fixture()
async def harness() -> tuple[_FakeMCP, ServerState, _FakeSandbox]:
    fake = _FakeMCP()
    state = register_tools(
        fake,  # type: ignore[arg-type]
        connection_config=ConnectionConfig().with_transport_if_missing(),
    )
    sandbox = _FakeSandbox("sbx-1")
    await state.add(sandbox)  # type: ignore[arg-type]
    return fake, state, sandbox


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


@pytest.mark.parametrize("budget", range(0, 22))
def test_truncate_utf8_prefix_never_corrupts_multibyte_codepoints(
    budget: int,
) -> None:
    # Mix 1-byte ASCII ("A"), 2-byte ("é"), 3-byte CJK ("中"), and 4-byte emoji ("🚀").
    sample = "Aé中🚀B构建"
    total_bytes = len(sample.encode("utf-8"))

    kept_text, kept_bytes, omitted_bytes = _truncate_utf8_prefix(sample, budget)

    assert "\ufffd" not in kept_text
    assert kept_bytes == len(kept_text.encode("utf-8"))
    assert kept_bytes <= budget
    assert kept_bytes + omitted_bytes == total_bytes
    assert sample.startswith(kept_text)


async def test_foreground_command_run_uses_skip_accumulation_and_preserves_small_output(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    fake, _, sandbox = harness
    sandbox.commands.events = [
        EventNode(type="init", text="exec-101", timestamp=1000),
        EventNode(type="stdout", text="hello world\n", timestamp=1001),
        EventNode(type="stderr", text="warn: minor\n", timestamp=1002),
        EventNode(
            type="execution_complete",
            timestamp=1005,
            execution_time=5,
        ),
    ]

    result = await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1",
        "echo hello",
        working_directory="/workspace",
    )

    assert isinstance(result, Execution)
    assert isinstance(result, CommandExecution)
    assert sandbox.commands.last_handlers is not None
    assert sandbox.commands.last_handlers.skip_accumulation is True
    assert sandbox.commands.last_sdk_execution is not None
    # SDK's internal Execution.logs stayed completely empty thanks to skip_accumulation=True.
    assert sandbox.commands.last_sdk_execution.logs.stdout == []
    assert sandbox.commands.last_sdk_execution.logs.stderr == []

    assert result.id == "exec-101"
    assert result.exit_code == 0
    assert result.complete == ExecutionComplete(
        timestamp=1005, execution_time_in_millis=5
    )
    assert [m.text for m in result.logs.stdout] == ["hello world\n"]
    assert [m.text for m in result.logs.stderr] == ["warn: minor\n"]
    assert result.truncated is False
    assert result.omitted_bytes == 0
    assert result.stdout_truncated is False
    assert result.stderr_truncated is False
    assert sandbox.commands.last_opts is not None
    assert sandbox.commands.last_opts.working_directory == "/workspace"
    assert sandbox.commands.last_opts.timeout is None


async def test_exact_budget_fit_is_not_marked_truncated(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    fake, _, sandbox = harness
    payload = "0123456789"  # 10 bytes
    sandbox.commands.events = [
        EventNode(type="init", text="exec-exact", timestamp=1),
        EventNode(type="stdout", text=payload, timestamp=2),
        EventNode(type="stdout", text="", timestamp=3),
        EventNode(
            type="execution_complete", timestamp=4, execution_time=3
        ),
    ]

    result = await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "printf 0123456789", max_output_bytes=10
    )

    assert result.text == payload
    assert result.truncated is False
    assert result.omitted_bytes == 0
    assert result.stdout_truncated is False
    assert result.stderr_truncated is False


async def test_multibyte_cjk_boundary_truncation_keeps_strict_stream_order(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    """When a 3-byte CJK codepoint straddles max_output_bytes, partial bytes are
    dropped cleanly AND subsequent ASCII chunks do not jump ahead out-of-order."""
    fake, _, sandbox = harness
    # "你好" = 6 UTF-8 bytes; budget = 5 keeps "你" (3 bytes) and omits "好" (3 bytes).
    # Subsequent "tail" (4 ASCII bytes) + stderr "错" (3 bytes) must also be omitted.
    sandbox.commands.events = [
        EventNode(type="init", text="exec-cjk", timestamp=10),
        EventNode(type="stdout", text="你好", timestamp=11),
        EventNode(type="stdout", text="tail", timestamp=12),
        EventNode(type="stderr", text="", timestamp=13),
        EventNode(type="stderr", text="错", timestamp=14),
        EventNode(
            type="execution_complete", timestamp=15, execution_time=5
        ),
    ]

    result = await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "run-build", max_output_bytes=5
    )

    assert [m.text for m in result.logs.stdout] == ["你"]
    assert result.logs.stderr == []
    assert result.truncated is True
    assert result.stdout_truncated is True
    assert result.stderr_truncated is True
    # Total streamed: 6 + 4 + 0 + 3 = 13 bytes; kept: 3 bytes -> omitted: 10 bytes.
    assert result.omitted_bytes == 10


async def test_stderr_overflow_and_nonzero_exit_error_preserved(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    """Truncation preserves non-zero exit_code and ExecutionError details."""
    fake, _, sandbox = harness
    # Budget = 2 bytes, first stderr chunk is 3-byte CJK "败" -> 0 bytes kept, 3 omitted.
    sandbox.commands.events = [
        EventNode(type="init", text="exec-err", timestamp=20),
        EventNode(type="stderr", text="败", timestamp=21),
        EventNode(type="stdout", text="after", timestamp=22),
        EventNode(
            type="error",
            timestamp=23,
            error=EventNodeError(
                ename="CommandExecError",
                evalue="exit status 2",
                traceback=["line 1"],
                exit_code=2,
            ),
        ),
    ]

    result = await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "failing-build", max_output_bytes=2
    )

    assert result.id == "exec-err"
    assert result.exit_code == 2
    assert result.error is not None
    assert result.error.name == "CommandExecError"
    assert result.error.exit_code == 2
    assert result.logs.stdout == []
    assert result.logs.stderr == []
    assert result.truncated is True
    assert result.stderr_truncated is True
    assert result.stdout_truncated is True
    assert result.omitted_bytes == 8


async def test_canned_execution_fallback_and_init_id_fallback(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    """Supports test doubles returning pre-populated Execution.logs without invoking handlers."""
    fake, _, sandbox = harness
    sandbox.commands.canned_execution = Execution(
        id="exec-canned",
        execution_count=1,
        result=[ExecutionResult(text="res", timestamp=1)],
        error=ExecutionError(name="Err", value="1", timestamp=2, exit_code=1),
        complete=ExecutionComplete(timestamp=3, execution_time_in_millis=2),
        exit_code=1,
        logs=ExecutionLogs(
            stdout=[OutputMessage(text="abcdef", timestamp=1, is_error=False)],
            stderr=[OutputMessage(text="ghijkl", timestamp=2, is_error=True)],
        ),
    )

    result = await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "test", max_output_bytes=8
    )

    assert result.id == "exec-canned"
    assert [m.text for m in result.logs.stdout] == ["abcdef"]
    assert [m.text for m in result.logs.stderr] == ["gh"]
    assert result.truncated is True
    assert result.stdout_truncated is False
    assert result.stderr_truncated is True
    assert result.omitted_bytes == 4


@pytest.mark.parametrize(
    "bad_timeout",
    [0, -0.5, float("nan"), float("inf"), float("-inf"), True, False],
)
async def test_timeout_seconds_validation(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
    bad_timeout: object,
) -> None:
    fake, _, _ = harness
    with pytest.raises(ToolError, match="timeout_seconds must be a positive finite"):
        await fake.tools["command_run"](  # type: ignore[operator]
            "sbx-1", "sleep 10", timeout_seconds=bad_timeout
        )


@pytest.mark.parametrize(
    "bad_budget",
    [0, -1, MAX_FOREGROUND_OUTPUT_BYTES + 1, True, False],
)
async def test_max_output_bytes_validation(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
    bad_budget: object,
) -> None:
    fake, _, _ = harness
    with pytest.raises(ToolError, match="max_output_bytes must be between 1 and"):
        await fake.tools["command_run"](  # type: ignore[operator]
            "sbx-1", "ls", max_output_bytes=bad_budget
        )


async def test_timeout_seconds_forwarded_for_foreground_and_background(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
) -> None:
    fake, _, sandbox = harness
    sandbox.commands.events = [
        EventNode(type="init", text="exec-timeout", timestamp=1),
        EventNode(
            type="execution_complete", timestamp=2, execution_time=1
        ),
    ]

    await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "pytest -q", timeout_seconds=12.5
    )
    assert sandbox.commands.last_opts is not None
    assert sandbox.commands.last_opts.timeout == timedelta(seconds=12.5)
    assert sandbox.commands.last_opts.background is False

    await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "pytest -q", background=True, timeout_seconds=30
    )
    assert sandbox.commands.last_opts is not None
    assert sandbox.commands.last_opts.timeout == timedelta(seconds=30)
    assert sandbox.commands.last_opts.background is True
    assert sandbox.commands.last_handlers is None


@pytest.mark.parametrize("tiny_timeout", [1e-7, 5e-324, 0.0004, 0.001])
async def test_sub_millisecond_positive_timeout_seconds_rounds_up_to_nonzero_execd_timeout(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
    tiny_timeout: float,
) -> None:
    """Positive sub-millisecond timeout_seconds must never round to timedelta(0) /
    timeout=0 (which execd Controller.Execute treats as no deadline)."""
    from opensandbox.adapters.converter.execution_converter import ExecutionConverter

    fake, _, sandbox = harness
    sandbox.commands.events = [
        EventNode(type="init", text="exec-subms", timestamp=1),
        EventNode(type="execution_complete", timestamp=2, execution_time=1),
    ]

    await fake.tools["command_run"](  # type: ignore[operator]
        "sbx-1", "true", timeout_seconds=tiny_timeout
    )

    assert sandbox.commands.last_opts is not None
    assert sandbox.commands.last_opts.timeout == timedelta(milliseconds=1)
    api_req = ExecutionConverter.to_api_run_command_request(
        "true", sandbox.commands.last_opts
    )
    assert api_req.timeout == 1


@pytest.mark.parametrize("huge_timeout", [1e20, 10**20])
async def test_overflow_timeout_seconds_raises_tool_error(
    harness: tuple[_FakeMCP, ServerState, _FakeSandbox],
    huge_timeout: float,
) -> None:
    fake, _, _ = harness
    with pytest.raises(ToolError, match="timeout_seconds is out of supported range"):
        await fake.tools["command_run"](  # type: ignore[operator]
            "sbx-1", "sleep 1", timeout_seconds=huge_timeout
        )


async def test_mcp2_command_run_schema_and_truncated_round_trip(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Protocol-level verification of command_run schema and bounded payload."""
    sandbox = _FakeSandbox("sbx-proto")
    sandbox.commands.events = [
        EventNode(type="init", text="exec-proto", timestamp=100),
        EventNode(type="stdout", text="构建输出-" * 20, timestamp=101),
        EventNode(
            type="execution_complete", timestamp=120, execution_time=20
        ),
    ]

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        listed = await mcp_session.list_tools()
        tools = {tool.name: tool for tool in listed.tools}
        schema = tools["command_run"].input_schema
        assert schema["properties"]["max_output_bytes"]["default"] == DEFAULT_MAX_OUTPUT_BYTES
        assert "timeout_seconds" in schema["properties"]

        res = await mcp_session.call_tool(
            "command_run",
            {
                "sandbox_id": "sbx-proto",
                "command": "make",
                "timeout_seconds": 5.0,
                "max_output_bytes": 32,
                "connect_if_missing": True,
            },
        )

    assert isinstance(res, types.CallToolResult)
    assert res.is_error is False
    assert res.structured_content is not None
    assert res.structured_content["id"] == "exec-proto"
    assert res.structured_content["exit_code"] == 0
    assert res.structured_content["truncated"] is True
    assert res.structured_content["stdout_truncated"] is True
    assert res.structured_content["stderr_truncated"] is False
    # "构建输出-" is 13 UTF-8 bytes; 32 bytes fits 2 full repeats (26 bytes) + "构建" (6 bytes) = 32 bytes!
    kept = res.structured_content["logs"]["stdout"][0]["text"]
    assert len(kept.encode("utf-8")) == 32
    assert res.structured_content["omitted_bytes"] == (13 * 20) - 32


async def test_tiny_fragment_stream_coalesces_messages_and_bounds_wire_size(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A yes '' stream emitting 65,536 single-byte '\\n' events must coalesce past
    MAX_STREAM_MESSAGES so JSON-RPC framing overhead stays strictly bounded."""
    sandbox = _FakeSandbox("sbx-yes")
    events: list[EventNode] = [EventNode(type="init", text="exec-yes", timestamp=1)]
    # 200 single-byte stderr chunks + empty chunk + 65,536 single-byte stdout '\n' chunks.
    events.extend(
        EventNode(type="stderr", text="!", timestamp=10 + i) for i in range(200)
    )
    events.append(EventNode(type="stderr", text="", timestamp=250))
    events.extend(
        EventNode(type="stdout", text="", timestamp=260)
        for _ in range(2)
    )
    events.extend(
        EventNode(type="stdout", text="\n", timestamp=300 + i)
        for i in range(DEFAULT_MAX_OUTPUT_BYTES)
    )
    events.append(
        EventNode(type="execution_complete", timestamp=99999, execution_time=50)
    )
    sandbox.commands.events = events

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        res = await mcp_session.call_tool(
            "command_run",
            {
                "sandbox_id": "sbx-yes",
                "command": "yes ''",
                "connect_if_missing": True,
            },
        )

    assert isinstance(res, types.CallToolResult)
    assert res.is_error is False
    assert res.structured_content is not None
    stdout_msgs = res.structured_content["logs"]["stdout"]
    stderr_msgs = res.structured_content["logs"]["stderr"]
    assert len(stdout_msgs) == MAX_STREAM_MESSAGES
    assert len(stderr_msgs) == MAX_STREAM_MESSAGES
    kept_bytes = sum(len(m["text"].encode("utf-8")) for m in stdout_msgs) + sum(
        len(m["text"].encode("utf-8")) for m in stderr_msgs
    )
    assert kept_bytes == DEFAULT_MAX_OUTPUT_BYTES
    assert res.structured_content["truncated"] is True
    assert res.structured_content["omitted_bytes"] == 200

    # Without coalescing, 65,536 OutputMessage wrappers would serialize to ~9.8 MiB.
    # With MAX_STREAM_MESSAGES=128 per stream, total CallToolResult JSON (including
    # escaped "\\n" in structured_content + TextContent) stays ~357 KiB (< 400 KiB).
    wire_bytes = len(res.model_dump_json(by_alias=True).encode("utf-8"))
    assert wire_bytes < 400 * 1024

