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
from datetime import timedelta

import httpx
import pytest

from opensandbox.adapters.converter.sandbox_model_converter import SandboxModelConverter
from opensandbox.api.lifecycle.api.sandboxes import post_sandboxes_sandbox_id_resume
from opensandbox.api.lifecycle.client import Client
from opensandbox.api.lifecycle.models import ResumeSandboxRequest


@pytest.mark.asyncio
async def test_both_adapters_send_resume_lifetime(monkeypatch):
    from unittest.mock import AsyncMock, Mock

    from opensandbox.adapters.sandboxes_adapter import SandboxesAdapter
    from opensandbox.config import ConnectionConfig
    from opensandbox.config.connection_sync import ConnectionConfigSync
    from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync

    response = Mock(status_code=202, parsed=None)
    send_async = AsyncMock(return_value=response)
    send_sync = Mock(return_value=response)
    monkeypatch.setattr(post_sandboxes_sandbox_id_resume, "asyncio_detailed", send_async)
    monkeypatch.setattr(post_sandboxes_sandbox_id_resume, "sync_detailed", send_sync)
    await SandboxesAdapter(ConnectionConfig()).resume_sandbox("fsb-1", timeout=timedelta(minutes=2))
    SandboxesAdapterSync(ConnectionConfigSync()).resume_sandbox("fsb-1", timeout=timedelta(minutes=2))
    for send in (send_async, send_sync):
        assert send.call_args.kwargs["body"] == ResumeSandboxRequest(timeout=120)


def test_resume_lifetime_is_optional_and_requires_positive_whole_seconds():
    from opensandbox.api.lifecycle.types import UNSET
    from opensandbox.exceptions import InvalidArgumentException

    assert SandboxModelConverter.to_api_resume_request(None) is UNSET
    assert SandboxModelConverter.to_api_resume_request(timedelta(hours=1)) == ResumeSandboxRequest(timeout=3600)
    for value in (timedelta(0), timedelta(seconds=-1), timedelta(milliseconds=1500)):
        with pytest.raises(InvalidArgumentException):
            SandboxModelConverter.to_api_resume_request(value)


BASE_URL = "http://sandbox.test/v1"


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("kwargs", "expected_json"),
    [
        ({}, None),
        ({"body": ResumeSandboxRequest()}, {}),
        ({"body": ResumeSandboxRequest(timeout=3600)}, {"timeout": 3600}),
        ({"body": ResumeSandboxRequest(timeout=None)}, {"timeout": None}),
    ],
    ids=["omitted-body", "empty-object", "positive-timeout", "null-timeout"],
)
async def test_generated_resume_client_sends_optional_body(kwargs, expected_json):
    requests: list[httpx.Request] = []

    def handle(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        return httpx.Response(202)

    transport = httpx.MockTransport(handle)
    client = Client(base_url=BASE_URL)
    async with httpx.AsyncClient(base_url=BASE_URL, transport=transport) as http:
        client.set_async_httpx_client(http)
        response = await post_sandboxes_sandbox_id_resume.asyncio_detailed(
            "sandbox-1", client=client, **kwargs
        )
        assert response.status_code == 202
    with httpx.Client(base_url=BASE_URL, transport=transport) as http:
        client.set_httpx_client(http)
        response = post_sandboxes_sandbox_id_resume.sync_detailed(
            "sandbox-1", client=client, **kwargs
        )
        assert response.status_code == 202

    assert len(requests) == 2
    for request in requests:
        assert request.method == "POST"
        assert str(request.url) == f"{BASE_URL}/sandboxes/sandbox-1/resume"
        if expected_json is None:
            assert request.content == b""
        else:
            assert request.headers["content-type"] == "application/json"
            assert json.loads(request.content) == expected_json
