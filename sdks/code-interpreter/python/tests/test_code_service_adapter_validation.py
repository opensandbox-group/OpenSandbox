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
"""Blank identifier and language validation for async and sync code adapters."""

from __future__ import annotations

from collections.abc import Awaitable, Callable

import httpx
import pytest
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import InvalidArgumentException
from opensandbox.models.sandboxes import SandboxEndpoint

from code_interpreter.adapters.code_adapter import CodesAdapter
from code_interpreter.sync.adapters.code_adapter import CodesAdapterSync

ENDPOINT = SandboxEndpoint(endpoint="localhost:44772", port=44772)


def _make_recording_transport(
    recorded: list[httpx.Request],
) -> httpx.MockTransport:
    def handle(request: httpx.Request) -> httpx.Response:
        recorded.append(request)
        if request.method == "GET" and request.url.path == "/code/contexts":
            return httpx.Response(200, json=[{"id": "ctx-1", "language": "python"}])
        if request.url.path in ("/code/context", "/code/contexts/ctx-1"):
            return httpx.Response(200, json={"id": "ctx-1", "language": "python"})
        return httpx.Response(200)

    return httpx.MockTransport(handle)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("method_name", "blank_value"),
    [
        ("get_context", ""),
        ("get_context", "   "),
        ("delete_context", ""),
        ("delete_context", "   "),
        ("interrupt", ""),
        ("interrupt", "   "),
        ("create_context", ""),
        ("create_context", "   "),
        ("delete_contexts", ""),
        ("delete_contexts", "   "),
    ],
)
async def test_async_codes_adapter_rejects_blank_args_without_request(
    method_name: str,
    blank_value: str,
) -> None:
    recorded: list[httpx.Request] = []
    adapter = CodesAdapter(
        ENDPOINT,
        ConnectionConfig(
            protocol="http", transport=_make_recording_transport(recorded)
        ),
    )
    method: Callable[[str], Awaitable[object]] = getattr(adapter, method_name)
    try:
        with pytest.raises(InvalidArgumentException):
            await method(blank_value)
    finally:
        await adapter.aclose()

    assert recorded == []


@pytest.mark.parametrize(
    ("method_name", "blank_value"),
    [
        ("get_context", ""),
        ("get_context", "   "),
        ("delete_context", ""),
        ("delete_context", "   "),
        ("interrupt", ""),
        ("interrupt", "   "),
        ("create_context", ""),
        ("create_context", "   "),
        ("delete_contexts", ""),
        ("delete_contexts", "   "),
    ],
)
def test_sync_codes_adapter_rejects_blank_args_without_request(
    method_name: str,
    blank_value: str,
) -> None:
    recorded: list[httpx.Request] = []
    adapter = CodesAdapterSync(
        ENDPOINT,
        ConnectionConfigSync(
            protocol="http", transport=_make_recording_transport(recorded)
        ),
    )
    method: Callable[[str], object] = getattr(adapter, method_name)
    try:
        with pytest.raises(InvalidArgumentException):
            method(blank_value)
    finally:
        adapter.close()

    assert recorded == []


@pytest.mark.asyncio
async def test_async_list_contexts_still_allows_empty_language() -> None:
    recorded: list[httpx.Request] = []
    adapter = CodesAdapter(
        ENDPOINT,
        ConnectionConfig(protocol="http", transport=_make_recording_transport(recorded)),
    )
    try:
        contexts = await adapter.list_contexts("")
    finally:
        await adapter.aclose()

    assert len(contexts) == 1
    assert contexts[0].id == "ctx-1"
    assert len(recorded) == 1
    assert recorded[0].url.path == "/code/contexts"


def test_sync_list_contexts_still_allows_empty_language() -> None:
    recorded: list[httpx.Request] = []
    adapter = CodesAdapterSync(
        ENDPOINT,
        ConnectionConfigSync(
            protocol="http", transport=_make_recording_transport(recorded)
        ),
    )
    try:
        contexts = adapter.list_contexts("")
    finally:
        adapter.close()

    assert len(contexts) == 1
    assert contexts[0].id == "ctx-1"
    assert len(recorded) == 1
    assert recorded[0].url.path == "/code/contexts"
