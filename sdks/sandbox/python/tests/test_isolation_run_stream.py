#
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
"""A foreground isolated run must end with execution_complete or error."""

from __future__ import annotations

import json
from contextlib import aclosing, closing

import httpx
import pytest

from opensandbox.adapters.isolated_adapter import IsolatedSessionsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxError, SandboxInternalException
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.isolated_adapter import IsolatedSessionsAdapterSync

_ENDPOINT = SandboxEndpoint(endpoint="localhost:8080", headers={})


def _sse(*events: dict) -> bytes:
    return b"".join(f"data: {json.dumps(e)}\n\n".encode() for e in events)


_CUT_OFF = _sse(
    {"type": "init", "text": "run-1", "timestamp": 1},
    {"type": "stdout", "text": "partial", "timestamp": 2},
)
_COMPLETE = _CUT_OFF + _sse({"type": "execution_complete", "timestamp": 3})


def _handler(body: bytes):
    def handle(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/v1/isolated/session/sess-1/run"
        return httpx.Response(
            200, headers={"Content-Type": "text/event-stream"}, content=body
        )

    return handle


def _async_adapter(body: bytes) -> IsolatedSessionsAdapter:
    config = ConnectionConfig(
        domain="localhost", transport=httpx.MockTransport(_handler(body))
    )
    return IsolatedSessionsAdapter(config, _ENDPOINT)


def _sync_adapter(body: bytes) -> IsolatedSessionsAdapterSync:
    config = ConnectionConfigSync(
        domain="localhost", transport=httpx.MockTransport(_handler(body))
    )
    return IsolatedSessionsAdapterSync(config, _ENDPOINT)


@pytest.mark.asyncio
async def test_run_raises_when_stream_ends_without_terminal_event():
    with pytest.raises(SandboxInternalException) as exc_info:
        await _async_adapter(_CUT_OFF)._run("sess-1", "echo hi")
    assert exc_info.value.error.code == SandboxError.COMMAND_STREAM_INCOMPLETE


@pytest.mark.asyncio
async def test_run_returns_when_stream_completes():
    execution = await _async_adapter(_COMPLETE)._run("sess-1", "echo hi")
    assert execution.exit_code == 0
    assert [m.text for m in execution.logs.stdout] == ["partial"]


def test_sync_run_raises_when_stream_ends_without_terminal_event():
    with pytest.raises(SandboxInternalException) as exc_info:
        _sync_adapter(_CUT_OFF)._run("sess-1", "echo hi")
    assert exc_info.value.error.code == SandboxError.COMMAND_STREAM_INCOMPLETE


def test_sync_run_returns_when_stream_completes():
    execution = _sync_adapter(_COMPLETE)._run("sess-1", "echo hi")
    assert execution.exit_code == 0
    assert [m.text for m in execution.logs.stdout] == ["partial"]


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [True, False])
@pytest.mark.parametrize("length,second", [(64, "next"), (63, "é"), (47, "next"), (8, "next")])
async def test_isolated_run_keeps_complete_lines_separate(
    monkeypatch: pytest.MonkeyPatch, sync: bool, length: int, second: str
) -> None:
    # scanOutputLines strips terminators. Even the isolated marker cut (64 - 56)
    # can represent two complete lines, so their separator must survive.
    monkeypatch.setattr("opensandbox.models.execd._MAX_COMMAND_LINE_BYTES", 64)
    first = "x" * length
    body = _sse(
        {"type": "stdout", "text": first, "timestamp": 1},
        {"type": "stdout", "text": second, "timestamp": 2},
        {"type": "execution_complete", "timestamp": 3},
    )
    if sync:
        with closing(_sync_adapter(body)) as client:
            execution = client._run("sess-1", "echo hi")
    else:
        async with aclosing(_async_adapter(body)) as adapter:
            execution = await adapter._run("sess-1", "echo hi")
    assert execution.text == f"{first}\n{second}"
    assert [m.text for m in execution.logs.stdout] == [first, second]
