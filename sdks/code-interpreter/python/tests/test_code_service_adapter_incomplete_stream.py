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
"""A /code stream that ends without a terminal event must not look like a finished run."""

from __future__ import annotations

import json

import httpx
import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxError, SandboxException
from opensandbox.models.execd import ExecutionHandlers, OutputMessage
from opensandbox.models.execd_sync import ExecutionHandlersSync
from opensandbox.models.sandboxes import SandboxEndpoint

from code_interpreter.adapters.code_adapter import CodesAdapter
from code_interpreter.sync.adapters.code_adapter import CodesAdapterSync

_CUT_OFF_STREAMS = [
    pytest.param(
        [
            {"type": "init", "text": "exec-cut", "timestamp": 0},
            {"type": "stdout", "text": "step 1 of 3\n", "timestamp": 1},
        ],
        ["step 1 of 3\n"],
        id="after-partial-output",
    ),
    pytest.param(
        [{"type": "init", "text": "exec-cut", "timestamp": 0}],
        [],
        id="after-init",
    ),
    pytest.param([], [], id="empty-body"),
]


def _cut_off_response(events: list[dict]):
    def respond(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            content="".join(f"data: {json.dumps(event)}\n\n" for event in events),
            request=request,
        )

    return respond


@pytest.mark.asyncio
@pytest.mark.parametrize(("events", "streamed"), _CUT_OFF_STREAMS)
async def test_run_code_rejects_stream_without_terminal_event(
    events: list[dict], streamed: list[str]
) -> None:
    seen: list[str] = []

    async def on_stdout(message: OutputMessage) -> None:
        seen.append(message.text)

    adapter = CodesAdapter(
        SandboxEndpoint(endpoint="localhost:44772"),
        ConnectionConfig(
            protocol="http", transport=httpx.MockTransport(_cut_off_response(events))
        ),
    )

    with pytest.raises(SandboxException) as exc:
        await adapter.run("long_job()", handlers=ExecutionHandlers(on_stdout=on_stdout))

    assert exc.value.error.code == SandboxError.COMMAND_STREAM_INCOMPLETE
    assert seen == streamed


@pytest.mark.parametrize(("events", "streamed"), _CUT_OFF_STREAMS)
def test_sync_run_code_rejects_stream_without_terminal_event(
    events: list[dict], streamed: list[str]
) -> None:
    seen: list[str] = []

    adapter = CodesAdapterSync(
        SandboxEndpoint(endpoint="localhost:44772"),
        ConnectionConfigSync(
            protocol="http", transport=httpx.MockTransport(_cut_off_response(events))
        ),
    )

    with pytest.raises(SandboxException) as exc:
        adapter.run(
            "long_job()",
            handlers=ExecutionHandlersSync(on_stdout=lambda m: seen.append(m.text)),
        )

    assert exc.value.error.code == SandboxError.COMMAND_STREAM_INCOMPLETE
    assert seen == streamed
