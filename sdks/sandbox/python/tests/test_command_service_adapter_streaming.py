#
# Copyright 2025 The OpenSandbox Authors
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

import json
from collections.abc import AsyncIterator
from contextlib import aclosing, closing
from datetime import timedelta

import httpx
import pytest

from opensandbox.adapters.command_adapter import CommandsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxConnectionException,
    SandboxError,
    SandboxInternalException,
)
from opensandbox.models.execd import ExecutionHandlers, OutputMessage, RunCommandOpts
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync

_UNICODE_SEPARATORS = "before\u0085middle\u2028middle\u2029after"

# Arguments a shell would rewrite: a literal "$HOME", an embedded space, a
# single quote, and an empty string. They must reach the process verbatim.
LITERAL_ARGV = [
    "python3",
    "-c",
    "import sys; print(sys.argv[1:])",
    "a b",
    "$HOME",
    "x'y",
    "",
]


class _SseTransport(httpx.AsyncBaseTransport):
    def __init__(self, explicit_exit_code: bool = False) -> None:
        self.explicit_exit_code = explicit_exit_code
        self.last_request: httpx.Request | None = None

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        self.last_request = request
        body = request.content.decode("utf-8") if isinstance(request.content, (bytes, bytearray)) else ""
        payload = json.loads(body) if body else {}

        if request.url.path == "/command" and payload.get("command") == "echo hi":
            sse = (
                b'data: {"type":"init","text":"exec-1","timestamp":1}\n\n'
                b'\n'
                b'data: {"type":"stdout","text":"hi","timestamp":2}\n\n'
                b"not-json\n\n"
                b'data: {"type":"result","results":{"text":"ok"},"timestamp":3}\n\n'
                b'data: {"type":"execution_complete","timestamp":4,"execution_time":5}\n\n'
            )
            if self.explicit_exit_code:
                sse = sse.replace(b'"execution_time":5}', b'"execution_time":5,"exit_code":0}')
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        if (
            request.url.path == "/command"
            and payload.get("command") == "unicode separators"
        ):
            events = [
                {"type": "init", "text": "exec-unicode", "timestamp": 1},
                {"type": "stdout", "text": _UNICODE_SEPARATORS, "timestamp": 2},
                {
                    "type": "execution_complete",
                    "timestamp": 3,
                    "execution_time": 4,
                },
            ]
            sse = b"".join(
                f"{json.dumps(event, ensure_ascii=False)}\n\n".encode()
                for event in events
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        if request.url.path == "/command" and payload.get("argv") == LITERAL_ARGV:
            # Simulate execd's native argv execution: run the payload as
            # `python3 -c <code> <args...>` directly (no shell) and stream
            # back what `print(sys.argv[1:])` produces — with -c, Python's
            # sys.argv[1:] is exactly the trailing literal arguments.
            printed = str(payload["argv"][3:]) + "\n"
            events = [
                {"type": "init", "text": "exec-argv", "timestamp": 1},
                {"type": "stdout", "text": printed, "timestamp": 2},
                {
                    "type": "execution_complete",
                    "timestamp": 3,
                    "execution_time": 4,
                },
            ]
            sse = b"".join(
                f"{json.dumps(event, ensure_ascii=False)}\n\n".encode()
                for event in events
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        if request.url.path == "/session/sess-1/run" and payload.get("command") == "pwd":
            sse = (
                b'event: stdout\n'
                b'data: {"type":"stdout","text":"/var","timestamp":1}\n\n'
                b'event: execution_complete\n'
                b'data: {"type":"execution_complete","timestamp":2,"execution_time":3}\n\n'
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        if request.url.path == "/session/sess-2/run" and payload.get("command") == "exit 7":
            sse = (
                b'data: {"type":"init","text":"sess-exec-2","timestamp":1}\n\n'
                b'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"7","traceback":["exit status 7"]},"timestamp":2}\n\n'
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        if request.url.path == "/command" and payload.get("command") == "exit null":
            sse = (
                b'data: {"type":"init","text":"exec-null","timestamp":1}\n\n'
                b'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"fork/exec /usr/bin/bash: resource temporarily unavailable","traceback":null},"timestamp":2}\n\n'
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

        return httpx.Response(500, content=b"boom", request=request)


@pytest.mark.asyncio
@pytest.mark.parametrize("explicit_exit_code", [False, True])
async def test_run_command_streaming_happy_path_updates_execution(explicit_exit_code: bool) -> None:
    transport = _SseTransport(explicit_exit_code)
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("echo hi")
    assert execution.id == "exec-1"
    assert execution.logs.stdout[0].text == "hi"
    assert execution.result[0].text == "ok"
    assert execution.complete is not None
    assert execution.complete.execution_time_in_millis == 5
    assert execution.exit_code == 0

    assert transport.last_request is not None
    assert transport.last_request.headers.get("accept") == "text/event-stream"


@pytest.mark.asyncio
async def test_run_command_streaming_preserves_unicode_separators() -> None:
    cfg = ConnectionConfig(protocol="http", transport=_SseTransport())
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("unicode separators")

    assert execution.logs.stdout[0].text == _UNICODE_SEPARATORS
    assert execution.complete is not None
    assert execution.exit_code == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [True, False])
@pytest.mark.parametrize(
    ("session", "parts", "expected"),
    [
        (False, ["x" * 64, "end\n"], "x" * 64 + "end"),
        (False, ["x" * 47, "next"], "x" * 47 + "\nnext"),
        # Bash holds 17 bytes for __ENV_DUMP_START__ and prepends them to
        # the next piece. Both the scan and the hold-back respect UTF-8.
        (
            True,
            ["x" * 47, "y" * 64, "z" * 18 + "\r", "\n", "next"],
            "x" * 47 + "y" * 64 + "z" * 18 + "\nnext",
        ),
        # With two four-byte characters both cuts retreat three bytes.
        # The next piece starts with 20 held bytes and grows to 67 bytes.
        (
            True,
            ["x" * 41, "💡" + "y" * 16 + "💡" + "a" * 43, "a" * 27 + "\n"],
            "x" * 41 + "💡" + "y" * 16 + "💡" + "a" * 70,
        ),
        (True, ["x" * 47, "y"], "x" * 47 + "y"),
        (True, ["x" * 46, "next"], "x" * 46 + "\nnext"),
        (True, ["short", "next"], "short\nnext"),
    ],
    ids=["command", "legacy", "bash", "bash-utf8", "bash-eof", "near-cut", "short"],
)
async def test_command_output_boundaries(
    monkeypatch: pytest.MonkeyPatch,
    sync: bool,
    session: bool,
    parts: list[str],
    expected: str,
) -> None:
    monkeypatch.setattr("opensandbox.models.execd._MAX_COMMAND_LINE_BYTES", 64)
    events = [{"type": "stdout", "text": part, "timestamp": 1} for part in parts]
    events.append({"type": "execution_complete", "timestamp": 2})
    body = "".join(f"data: {json.dumps(event)}\n\n" for event in events)
    transport = httpx.MockTransport(
        lambda _: httpx.Response(
            200, headers={"Content-Type": "text/event-stream"}, content=body
        )
    )
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    if sync:
        cfg = ConnectionConfigSync(transport=transport)
        with closing(CommandsAdapterSync(cfg, endpoint)) as client:
            execution = client.run_in_session("sess", "cmd") if session else client.run("cmd")
    else:
        config = ConnectionConfig(transport=transport)
        async with aclosing(CommandsAdapter(config, endpoint)) as adapter:
            execution = (
                await adapter.run_in_session("sess", "cmd")
                if session
                else await adapter.run("cmd")
            )
    assert execution.text == expected
    assert [m.text for m in execution.logs.stdout] == parts


@pytest.mark.asyncio
async def test_run_command_argv_streams_literal_arguments() -> None:
    transport = _SseTransport()
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run(LITERAL_ARGV)

    assert execution.id == "exec-argv"
    assert execution.logs.stdout[0].text == str(LITERAL_ARGV[3:]) + "\n"
    assert "$HOME" in execution.logs.stdout[0].text
    assert execution.complete is not None
    assert execution.exit_code == 0

    assert transport.last_request is not None
    body = json.loads(transport.last_request.content.decode("utf-8"))
    assert body == {"argv": LITERAL_ARGV}


@pytest.mark.asyncio
async def test_run_command_streaming_non_zero_exit_updates_exit_code() -> None:
    class _ErrorTransport(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            sse = (
                b'data: {"type":"init","text":"exec-2","timestamp":1}\n\n'
                b'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"7","traceback":["exit status 7"]},"timestamp":2}\n\n'
            )
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content=sse,
                request=request,
            )

    cfg = ConnectionConfig(protocol="http", transport=_ErrorTransport())
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("exit 7")
    assert execution.id == "exec-2"
    assert execution.error is not None
    assert execution.error.value == "7"
    assert execution.complete is None
    assert execution.exit_code == 7


@pytest.mark.asyncio
async def test_run_command_streaming_tolerates_null_traceback() -> None:
    cfg = ConnectionConfig(protocol="http", transport=_SseTransport())
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("exit null")

    assert execution.id == "exec-null"
    assert execution.error is not None
    assert execution.error.value == "fork/exec /usr/bin/bash: resource temporarily unavailable"
    assert execution.error.traceback == []
    assert execution.complete is None


@pytest.mark.asyncio
async def test_run_command_rejects_blank_command() -> None:
    cfg = ConnectionConfig(protocol="http")
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(InvalidArgumentException):
        await adapter.run("   ")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "timeout",
    [timedelta(milliseconds=-1), timedelta(microseconds=-1), timedelta(microseconds=-999)],
)
async def test_run_command_rejects_negative_timeout(timeout: timedelta) -> None:
    cfg = ConnectionConfig(protocol="http")
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(InvalidArgumentException):
        await adapter.run("pwd", opts=RunCommandOpts(timeout=timeout))


@pytest.mark.asyncio
async def test_run_command_non_200_raises_api_exception() -> None:
    transport = _SseTransport()
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(SandboxApiException):
        await adapter.run("other")


@pytest.mark.asyncio
async def test_run_in_session_streaming_uses_generated_fields_and_exit_code() -> None:
    transport = _SseTransport()
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run_in_session(
        "sess-1",
        "pwd",
        working_directory="/var",
        timeout=timedelta(seconds=5),
    )

    assert execution.logs.stdout[0].text == "/var"
    assert execution.complete is not None
    assert execution.complete.execution_time_in_millis == 3
    assert execution.exit_code == 0

    assert transport.last_request is not None
    assert transport.last_request.url.path == "/session/sess-1/run"
    request_body = json.loads(transport.last_request.content.decode("utf-8"))
    assert request_body == {
        "command": "pwd",
        "cwd": "/var",
        "timeout": 5000,
    }


@pytest.mark.asyncio
async def test_run_in_session_non_zero_exit_updates_exit_code() -> None:
    cfg = ConnectionConfig(protocol="http", transport=_SseTransport())
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run_in_session("sess-2", "exit 7")

    assert execution.id == "sess-exec-2"
    assert execution.error is not None
    assert execution.error.value == "7"
    assert execution.complete is None
    assert execution.exit_code == 7


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "timeout",
    [timedelta(milliseconds=-1), timedelta(microseconds=-1), timedelta(microseconds=-999)],
)
async def test_run_in_session_rejects_negative_timeout(timeout: timedelta) -> None:
    transport = _SseTransport()
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(InvalidArgumentException):
        await adapter.run_in_session("sess-1", "pwd", timeout=timeout)
    assert transport.last_request is None


class _EarlyCloseAfterCompleteStream(httpx.AsyncByteStream):
    """Yields SSE bytes then simulates the connection closing before the
    chunked terminator arrives (regression case for #1528)."""

    def __init__(self, sse: bytes) -> None:
        self._sse = sse

    async def __aiter__(self):
        yield self._sse
        raise httpx.RemoteProtocolError(
            "peer closed connection without sending complete message body "
            "(incomplete chunked read)"
        )


class _EarlyCloseTransport(httpx.AsyncBaseTransport):
    """Transport whose SSE response body closes early right after the
    ``execution_complete`` event, before the chunked terminator is sent."""

    def __init__(self, sse: bytes) -> None:
        self._sse = sse

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            stream=_EarlyCloseAfterCompleteStream(self._sse),
            request=request,
        )


_EARLY_CLOSE_SSE = (
    b'data: {"type":"init","text":"exec-bg","timestamp":1}\n\n'
    b'data: {"type":"execution_complete","timestamp":2,"execution_time":3}\n\n'
)


@pytest.mark.asyncio
async def test_run_background_command_breaks_on_complete_before_terminator() -> None:
    """Background commands must not wait for the chunked terminator: once
    ``execution_complete`` arrives, the SDK should stop reading the stream
    even if the connection is closed early (#1528)."""
    cfg = ConnectionConfig(
        protocol="http", transport=_EarlyCloseTransport(_EARLY_CLOSE_SSE)
    )
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("sleep 1", opts=RunCommandOpts(background=True))

    assert execution.id == "exec-bg"
    assert execution.complete is not None
    assert execution.complete.execution_time_in_millis == 3
    # Background executions do not synthesize an exit code from the stream.
    assert execution.exit_code is None


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "sse",
    [
        _EARLY_CLOSE_SSE,
        b'data: {"type":"execution_complete","timestamp":1,"exit_code":null}\n\n',
        b'data: {"type":"error","timestamp":1,"error":{"evalue":"7","exit_code":null}}\n\n',
        b'data: {"type":"execution_complete","timestamp":1,"exit_code":false}\n\n',
        b'data: {"type":"error","timestamp":1,"error":{"exit_code":"7"}}\n\n',
        b'data: {"type":"error","timestamp":1,"error":"malformed"}\n\n',
        b'data: {"type":"execution_complete","timestamp":1,"exit_code":0}\n',
        b'{"type":"error","timestamp":1,"error":{"exit_code":7}}\n',
    ],
)
async def test_foreground_propagates_read_errors_without_a_complete_exit(sse: bytes) -> None:
    cfg = ConnectionConfig(
        protocol="http", transport=_EarlyCloseTransport(sse)
    )
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(SandboxConnectionException):
        await adapter.run("sleep 1", opts=RunCommandOpts(background=False))


@pytest.mark.asyncio
@pytest.mark.parametrize("command", [("tool", "arg"), None, 123])
async def test_run_rejects_unsupported_command_types(command) -> None:
    cfg = ConnectionConfig(protocol="http", transport=_SseTransport())
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    with pytest.raises(InvalidArgumentException, match="shell text or an argv list"):
        await adapter.run(command)


@pytest.mark.asyncio
async def test_foreground_rejects_eof_without_terminal_event() -> None:
    transport = httpx.MockTransport(
        lambda _: httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            content=b'data: {"type":"stdout","text":"partial","timestamp":1}\n\n',
        )
    )
    cfg = ConnectionConfig(protocol="http", transport=transport)
    adapter = CommandsAdapter(cfg, SandboxEndpoint(endpoint="localhost:44772", port=44772))

    with pytest.raises(SandboxInternalException, match="without a terminal event"):
        await adapter.run("echo test")


@pytest.mark.asyncio
@pytest.mark.parametrize("failure", [False, True])
@pytest.mark.parametrize("late_output", [False, True])
@pytest.mark.parametrize("exit_code", ["missing", "null", "integer"])
async def test_foreground_terminal_exit_code_controls_stream_closure(
    failure: bool, late_output: bool, exit_code: str
) -> None:
    """Only explicit integer terminal codes cause trailing output to be discarded."""
    terminal = (
        {"type": "error", "error": {"ename": "CommandExecError", "evalue": "7", "traceback": []}}
        if failure else
        {"type": "execution_complete", "execution_time": 5}
    )
    explicit = exit_code == "integer"
    expected_code = 7 if failure else 0
    if exit_code != "missing":
        payload = terminal["error"] if failure else terminal
        payload["exit_code"] = expected_code if explicit else None
    output = [
        {"type": "stdout", "text": "last stdout"},
        {"type": "stderr", "text": "last stderr"},
    ]
    events = [terminal, *output] if late_output else [*output, terminal]

    class Stream(httpx.AsyncByteStream):
        closed = False
        exhausted = False

        async def __aiter__(self) -> AsyncIterator[bytes]:
            for timestamp, event in enumerate(events, start=1):
                frame = f"data: {json.dumps({'timestamp': timestamp, **event})}\n\n".encode()
                # Split frames across reads to exercise incremental SSE decoding.
                yield frame[:7]
                yield frame[7:]
            self.exhausted = True

        async def aclose(self) -> None:
            self.closed = True

    stream = Stream()
    transport = httpx.MockTransport(
        lambda request: httpx.Response(
            200, headers={"Content-Type": "text/event-stream"}, stream=stream
        )
    )
    cfg = ConnectionConfig(protocol="http", transport=transport)
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    execution = await adapter.run("echo test")

    if explicit and late_output:
        assert not execution.logs.stdout
        assert not execution.logs.stderr
    else:
        assert [item.text for item in execution.logs.stdout] == ["last stdout"]
        assert [item.text for item in execution.logs.stderr] == ["last stderr"]
    assert execution.exit_code == expected_code
    assert (execution.complete is None) == failure
    assert stream.exhausted == (not explicit)
    assert stream.closed


class _ErrorEventTransport(httpx.AsyncBaseTransport):
    """Replies to any request with a single execution error event."""

    def __init__(self, error: dict) -> None:
        self._error = error

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        sse = (
            b'data: {"type":"init","text":"exec-err","timestamp":1}\n\n'
            + b"data: "
            + json.dumps({"type": "error", "error": self._error, "timestamp": 2}).encode()
            + b"\n\n"
        )
        return httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            content=sse,
            request=request,
        )


@pytest.mark.asyncio
@pytest.mark.parametrize("in_session", [False, True])
@pytest.mark.parametrize(
    ("error", "expected_error_exit_code", "expected_exit_code"),
    [
        # exit_code is authoritative and wins over evalue.
        ({"ename": "CommandExecError", "evalue": "3", "exit_code": 3}, 3, 3),
        # A shell killed by a signal is a failure with exit_code -1.
        ({"ename": "CommandExecError", "evalue": "-1", "exit_code": -1}, -1, -1),
        (
            {"ename": "CommandTimeout", "evalue": "-1", "traceback": ["signal: terminated"], "exit_code": -1},
            -1,
            -1,
        ),
        (
            {"ename": "CommandTimeout", "evalue": "137", "traceback": ["exit status 137"], "exit_code": 137},
            137,
            137,
        ),
        # Start failure: no exit_code and a free-form evalue.
        ({"ename": "CommandExecError", "evalue": "fork/exec /bin/sh: argument list too long"}, None, None),
        # Older servers without exit_code: fall back to parsing evalue.
        ({"ename": "CommandExecError", "evalue": "7"}, None, 7),
    ],
)
async def test_error_exit_code_propagates_to_execution(
    error: dict,
    expected_error_exit_code: int | None,
    expected_exit_code: int | None,
    in_session: bool,
) -> None:
    cfg = ConnectionConfig(protocol="http", transport=_ErrorEventTransport(error))
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    if in_session:
        execution = await adapter.run_in_session("sess-err", "cmd")
    else:
        execution = await adapter.run("cmd")

    assert execution.error is not None
    assert execution.error.name == error["ename"]
    assert execution.error.value == error["evalue"]
    assert execution.error.traceback == error.get("traceback", [])
    assert execution.error.exit_code == expected_error_exit_code
    assert execution.exit_code == expected_exit_code
    assert execution.complete is None


def test_server_stream_event_preserves_optional_zero_exit_code() -> None:
    from opensandbox.api.execd.models.server_stream_event import ServerStreamEvent

    explicit = ServerStreamEvent.from_dict({"type": "execution_complete", "exit_code": 0})
    assert explicit.exit_code == 0
    assert explicit.to_dict()["exit_code"] == 0
    legacy = ServerStreamEvent.from_dict({"type": "execution_complete"})
    assert "exit_code" not in legacy.to_dict()


class _FaultInjectedAsyncStream(httpx.AsyncByteStream):
    def __init__(self, chunks: list[bytes], *, fail_mid_stream: bool = False) -> None:
        self._chunks = chunks
        self._fail_mid_stream = fail_mid_stream

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for chunk in self._chunks:
            yield chunk
        if self._fail_mid_stream:
            raise httpx.RemoteProtocolError("incomplete chunked read mid-stream")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("case", "chunks", "fail_mid_stream", "expected_stdout", "expected_outcome"),
    [
        ("empty_200_eof", [], False, [], "incomplete"),
        (
            "eof_after_init",
            [b'data: {"type":"init","text":"sess-init","timestamp":1}\n\n'],
            False,
            [],
            "incomplete",
        ),
        (
            "eof_after_partial_stdout",
            [
                b'data: {"type":"init","text":"sess-part","timestamp":1}\n\n',
                b'data: {"type":"stdout","text":"part-1","timestamp":2}\n\n',
                b'data: {"type":"stdout","text":"part-2","timestamp":3}\n\n',
            ],
            False,
            ["part-1", "part-2"],
            "incomplete",
        ),
        (
            "complete_after_stdout",
            [
                b'data: {"type":"init","text":"sess-ok","timestamp":1}\n\n',
                b'data: {"type":"stdout","text":"done","timestamp":2}\n\n',
                b'data: {"type":"execution_complete","timestamp":3,"execution_time":4}\n\n',
            ],
            False,
            ["done"],
            "complete",
        ),
        (
            "execution_error_terminal",
            [
                b'data: {"type":"init","text":"sess-err","timestamp":1}\n\n',
                b'data: {"type":"error","error":{"ename":"CommandExecError","evalue":"9","exit_code":9},"timestamp":2}\n\n',
                b'data: {"type":"stdout","text":"late","timestamp":3}\n\n',
            ],
            False,
            ["late"],
            "exec_error",
        ),
        (
            "transport_read_error_mid_stream",
            [
                b'data: {"type":"init","text":"sess-drop","timestamp":1}\n\n',
                b'data: {"type":"stdout","text":"partial","timestamp":2}\n\n',
            ],
            True,
            ["partial"],
            "transport_error",
        ),
    ],
    ids=lambda val: val if isinstance(val, str) else None,
)
async def test_run_in_session_sse_fault_matrix(
    case: str,
    chunks: list[bytes],
    fail_mid_stream: bool,
    expected_stdout: list[str],
    expected_outcome: str,
) -> None:
    requests: list[httpx.Request] = []
    seen_stdout: list[str] = []
    seen_init: list[str] = []

    class _MatrixTransport(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            requests.append(request)
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                stream=_FaultInjectedAsyncStream(
                    chunks, fail_mid_stream=fail_mid_stream
                ),
                request=request,
            )

    async def on_stdout(msg: OutputMessage) -> None:
        seen_stdout.append(msg.text)

    async def on_init(init_ev) -> None:
        seen_init.append(init_ev.id)

    cfg = ConnectionConfig(protocol="http", transport=_MatrixTransport())
    adapter = CommandsAdapter(
        cfg, SandboxEndpoint(endpoint="localhost:44772", port=44772)
    )
    handlers = ExecutionHandlers(on_stdout=on_stdout, on_init=on_init)

    if expected_outcome == "incomplete":
        with pytest.raises(SandboxInternalException) as exc_info:
            await adapter.run_in_session("sess-matrix", "export X=1", handlers=handlers)
        assert exc_info.value.error.code == SandboxError.COMMAND_STREAM_INCOMPLETE
    elif expected_outcome == "transport_error":
        with pytest.raises(SandboxConnectionException) as conn_exc:
            await adapter.run_in_session("sess-matrix", "export X=1", handlers=handlers)
        assert conn_exc.value.error.code != SandboxError.COMMAND_STREAM_INCOMPLETE
    elif expected_outcome == "complete":
        execution = await adapter.run_in_session(
            "sess-matrix", "export X=1", handlers=handlers
        )
        assert execution.id == "sess-ok"
        assert execution.complete is not None
        assert execution.error is None
        assert execution.exit_code == 0
        assert [m.text for m in execution.logs.stdout] == expected_stdout
    elif expected_outcome == "exec_error":
        execution = await adapter.run_in_session(
            "sess-matrix", "export X=1", handlers=handlers
        )
        assert execution.id == "sess-err"
        assert execution.complete is None
        assert execution.error is not None
        assert execution.error.exit_code == 9
        assert execution.exit_code == 9

    assert seen_stdout == expected_stdout
    if case != "empty_200_eof":
        assert len(seen_init) == 1
    # Session commands mutate shell state and must never be auto-replayed.
    assert len(requests) == 1, f"case={case} replayed session command"
