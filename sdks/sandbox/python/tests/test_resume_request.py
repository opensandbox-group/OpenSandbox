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

import httpx
import pytest

from opensandbox.api.lifecycle.api.sandboxes import post_sandboxes_sandbox_id_resume
from opensandbox.api.lifecycle.client import Client
from opensandbox.api.lifecycle.models import ResumeSandboxRequest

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
