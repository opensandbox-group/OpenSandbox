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
from __future__ import annotations

import json
from unittest.mock import AsyncMock, Mock

import httpx
import pytest

from opensandbox.adapters.converter.sandbox_model_converter import SandboxModelConverter
from opensandbox.api.lifecycle.api.sandboxes import post_sandboxes_sandbox_id_pause
from opensandbox.api.lifecycle.client import Client
from opensandbox.api.lifecycle.models import PauseSandboxRequest
from opensandbox.api.lifecycle.types import UNSET
from opensandbox.exceptions import InvalidArgumentException


@pytest.mark.asyncio
async def test_both_adapters_omit_body_by_default_and_send_optimize_true(monkeypatch):
    from opensandbox.adapters.sandboxes_adapter import SandboxesAdapter
    from opensandbox.config import ConnectionConfig
    from opensandbox.config.connection_sync import ConnectionConfigSync
    from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync

    response = Mock(status_code=202, parsed=None)
    send_async = AsyncMock(return_value=response)
    send_sync = Mock(return_value=response)
    monkeypatch.setattr(post_sandboxes_sandbox_id_pause, "asyncio_detailed", send_async)
    monkeypatch.setattr(post_sandboxes_sandbox_id_pause, "sync_detailed", send_sync)

    async_adapter = SandboxesAdapter(ConnectionConfig())
    sync_adapter = SandboxesAdapterSync(ConnectionConfigSync())

    await async_adapter.pause_sandbox("fsb-1")
    sync_adapter.pause_sandbox("fsb-1")
    for send in (send_async, send_sync):
        assert send.call_args.kwargs["body"] is UNSET

    await async_adapter.pause_sandbox("fsb-1", optimize=True)
    sync_adapter.pause_sandbox("fsb-1", optimize=True)
    for send in (send_async, send_sync):
        assert send.call_args.kwargs["body"] == PauseSandboxRequest(optimize=True)


def test_pause_optimize_converter_requires_bool_and_omits_false():
    assert SandboxModelConverter.to_api_pause_request() is UNSET
    assert SandboxModelConverter.to_api_pause_request(False) is UNSET
    assert SandboxModelConverter.to_api_pause_request(True) == PauseSandboxRequest(optimize=True)
    for invalid in (None, 1, 0, "true"):
        with pytest.raises(InvalidArgumentException):
            SandboxModelConverter.to_api_pause_request(invalid)  # type: ignore[arg-type]


@pytest.mark.asyncio
async def test_sandbox_and_manager_forward_optimize_only_when_enabled():
    from opensandbox.config import ConnectionConfig
    from opensandbox.config.connection_sync import ConnectionConfigSync
    from opensandbox.manager import SandboxManager
    from opensandbox.sandbox import Sandbox
    from opensandbox.sync.manager import SandboxManagerSync
    from opensandbox.sync.sandbox import SandboxSync

    async_svc = Mock()
    async_svc.pause_sandbox = AsyncMock()
    async_sbx = Sandbox(
        sandbox_id="fsb-1",
        sandbox_service=async_svc,
        command_service=Mock(),
        filesystem_service=Mock(),
        metrics_service=Mock(),
        health_service=Mock(),
        egress_service=Mock(),
        connection_config=ConnectionConfig(),
    )
    await async_sbx.pause()
    async_svc.pause_sandbox.assert_awaited_once_with("fsb-1")
    async_svc.invalidate_endpoint_cache.assert_called_once_with("fsb-1")

    async_svc.pause_sandbox.reset_mock()
    await async_sbx.pause(optimize=True)
    async_svc.pause_sandbox.assert_awaited_once_with("fsb-1", optimize=True)

    async_mgr = SandboxManager(sandbox_service=async_svc, connection_config=ConnectionConfig())
    async_svc.pause_sandbox.reset_mock()
    await async_mgr.pause_sandbox("fsb-1")
    async_svc.pause_sandbox.assert_awaited_once_with("fsb-1")
    async_svc.pause_sandbox.reset_mock()
    await async_mgr.pause_sandbox("fsb-1", optimize=True)
    async_svc.pause_sandbox.assert_awaited_once_with("fsb-1", optimize=True)

    sync_svc = Mock()
    sync_sbx = SandboxSync(
        sandbox_id="fsb-1",
        sandbox_service=sync_svc,
        command_service=Mock(),
        filesystem_service=Mock(),
        metrics_service=Mock(),
        health_service=Mock(),
        egress_service=Mock(),
        connection_config=ConnectionConfigSync(),
    )
    sync_sbx.pause()
    sync_svc.pause_sandbox.assert_called_once_with("fsb-1")
    sync_svc.invalidate_endpoint_cache.assert_called_once_with("fsb-1")

    sync_svc.pause_sandbox.reset_mock()
    sync_sbx.pause(optimize=True)
    sync_svc.pause_sandbox.assert_called_once_with("fsb-1", optimize=True)

    sync_mgr = SandboxManagerSync(sandbox_service=sync_svc, connection_config=ConnectionConfigSync())
    sync_svc.pause_sandbox.reset_mock()
    sync_mgr.pause_sandbox("fsb-1")
    sync_svc.pause_sandbox.assert_called_once_with("fsb-1")
    sync_svc.pause_sandbox.reset_mock()
    sync_mgr.pause_sandbox("fsb-1", optimize=True)
    sync_svc.pause_sandbox.assert_called_once_with("fsb-1", optimize=True)


BASE_URL = "http://sandbox.test/v1"


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("kwargs", "expected_json"),
    [
        ({}, None),
        ({"body": PauseSandboxRequest()}, {}),
        ({"body": PauseSandboxRequest(optimize=True)}, {"optimize": True}),
        ({"body": PauseSandboxRequest(optimize=False)}, {"optimize": False}),
        ({"body": PauseSandboxRequest(optimize=None)}, {"optimize": None}),
    ],
    ids=[
        "omitted-body",
        "empty-object",
        "optimize-true",
        "optimize-false",
        "optimize-null",
    ],
)
async def test_generated_pause_client_sends_optional_body(kwargs, expected_json):
    requests: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        return httpx.Response(202)

    transport = httpx.MockTransport(handle)
    client = Client(base_url=BASE_URL)
    async with httpx.AsyncClient(base_url=BASE_URL, transport=transport) as http:
        client.set_async_httpx_client(http)
        response = await post_sandboxes_sandbox_id_pause.asyncio_detailed(
            "sandbox-1", client=client, **kwargs
        )
        assert response.status_code == 202
    with httpx.Client(base_url=BASE_URL, transport=transport) as http:
        client.set_httpx_client(http)
        response = post_sandboxes_sandbox_id_pause.sync_detailed(
            "sandbox-1", client=client, **kwargs
        )
        assert response.status_code == 202

    assert len(requests) == 2
    for request in requests:
        assert request.method == "POST"
        assert str(request.url) == f"{BASE_URL}/sandboxes/sandbox-1/pause"
        if expected_json is None:
            assert request.content == b""
        else:
            assert request.headers["content-type"] == "application/json"
            assert json.loads(request.content) == expected_json
