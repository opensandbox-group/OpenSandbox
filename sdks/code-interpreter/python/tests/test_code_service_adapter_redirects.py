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

import json

import httpx
import pytest
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxEndpoint

from code_interpreter.adapters.code_adapter import CodesAdapter
from code_interpreter.sync.adapters.code_adapter import CodesAdapterSync


def _make_redirect_transport(recorded_requests: list[httpx.Request]) -> httpx.MockTransport:
    def handle(request: httpx.Request) -> httpx.Response:
        recorded_requests.append(request)
        if request.url.host == "a.example":
            return httpx.Response(
                307,
                headers={"Location": f"http://b.example:44772{request.url.path}"},
            )
        if request.url.path == "/code/context":
            return httpx.Response(200, json={"id": "ctx-1", "language": "python"})
        if request.url.path == "/code":
            events = [
                {"type": "stdout", "timestamp": 1, "text": "ok\n"},
                {
                    "type": "execution_complete",
                    "timestamp": 2,
                    "execution_time_in_millis": 1,
                },
            ]
            return httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                content="".join(f"data: {json.dumps(event)}\n\n" for event in events),
            )
        return httpx.Response(404)

    return httpx.MockTransport(handle)


@pytest.mark.asyncio
@pytest.mark.parametrize("operation", ["context", "run"])
async def test_async_codes_adapter_follows_redirects_strips_protected_headers_and_runs_hooks(
    operation: str,
) -> None:
    recorded_requests: list[httpx.Request] = []
    hook_urls: list[str] = []

    async def on_request(request: httpx.Request) -> None:
        hook_urls.append(str(request.url))
        request.headers["X-Hook-Added"] = "yes"

    config = ConnectionConfig(
        domain="a.example:8080",
        protocol="http",
        api_key="secret-api-key",
        use_server_proxy=True,
        follow_redirects=True,
        headers={"X-Custom": "keep-me"},
        event_hooks={"request": [on_request]},
        transport=_make_redirect_transport(recorded_requests),
    )
    endpoint = SandboxEndpoint(
        endpoint="a.example:44772",
        headers={"X-EXECD-ACCESS-TOKEN": "secret-execd-token"},
    )
    adapter = CodesAdapter(endpoint, config)
    try:
        if operation == "context":
            context = await adapter.create_context("python")
            assert context.id == "ctx-1"
        else:
            execution = await adapter.run("print('ok')")
            assert execution.text == "ok"
    finally:
        await adapter.aclose()

    assert len(recorded_requests) == 2
    first, second = recorded_requests
    assert first.url.host == "a.example"
    assert first.headers["OPEN-SANDBOX-API-KEY"] == "secret-api-key"
    assert first.headers["X-EXECD-ACCESS-TOKEN"] == "secret-execd-token"
    assert first.headers["X-Custom"] == "keep-me"
    assert first.headers["X-Hook-Added"] == "yes"

    assert second.url.host == "b.example"
    assert "OPEN-SANDBOX-API-KEY" not in second.headers
    assert "X-EXECD-ACCESS-TOKEN" not in second.headers
    assert second.headers["X-Custom"] == "keep-me"
    assert second.headers["X-Hook-Added"] == "yes"
    assert len(hook_urls) == 2


@pytest.mark.asyncio
@pytest.mark.parametrize("operation", ["context", "run"])
async def test_async_codes_adapter_does_not_follow_redirects_by_default(
    operation: str,
) -> None:
    recorded_requests: list[httpx.Request] = []
    config = ConnectionConfig(
        domain="a.example:8080",
        protocol="http",
        transport=_make_redirect_transport(recorded_requests),
    )
    endpoint = SandboxEndpoint(endpoint="a.example:44772")
    adapter = CodesAdapter(endpoint, config)
    try:
        with pytest.raises(SandboxApiException) as exc_info:
            if operation == "context":
                await adapter.create_context("python")
            else:
                await adapter.run("print('ok')")
        assert exc_info.value.status_code == 307
    finally:
        await adapter.aclose()

    assert len(recorded_requests) == 1


@pytest.mark.parametrize("operation", ["context", "run"])
def test_sync_codes_adapter_follows_redirects_strips_protected_headers_and_runs_hooks(
    operation: str,
) -> None:
    recorded_requests: list[httpx.Request] = []
    hook_urls: list[str] = []

    def on_request(request: httpx.Request) -> None:
        hook_urls.append(str(request.url))
        request.headers["X-Hook-Added"] = "yes"

    config = ConnectionConfigSync(
        domain="a.example:8080",
        protocol="http",
        api_key="secret-api-key",
        use_server_proxy=True,
        follow_redirects=True,
        headers={"X-Custom": "keep-me"},
        event_hooks={"request": [on_request]},
        transport=_make_redirect_transport(recorded_requests),
    )
    endpoint = SandboxEndpoint(
        endpoint="a.example:44772",
        headers={"X-EXECD-ACCESS-TOKEN": "secret-execd-token"},
    )
    adapter = CodesAdapterSync(endpoint, config)
    try:
        if operation == "context":
            context = adapter.create_context("python")
            assert context.id == "ctx-1"
        else:
            execution = adapter.run("print('ok')")
            assert execution.text == "ok"
    finally:
        adapter.close()

    assert len(recorded_requests) == 2
    first, second = recorded_requests
    assert first.url.host == "a.example"
    assert first.headers["OPEN-SANDBOX-API-KEY"] == "secret-api-key"
    assert first.headers["X-EXECD-ACCESS-TOKEN"] == "secret-execd-token"
    assert first.headers["X-Custom"] == "keep-me"
    assert first.headers["X-Hook-Added"] == "yes"

    assert second.url.host == "b.example"
    assert "OPEN-SANDBOX-API-KEY" not in second.headers
    assert "X-EXECD-ACCESS-TOKEN" not in second.headers
    assert second.headers["X-Custom"] == "keep-me"
    assert second.headers["X-Hook-Added"] == "yes"
    assert len(hook_urls) == 2


@pytest.mark.parametrize("operation", ["context", "run"])
def test_sync_codes_adapter_does_not_follow_redirects_by_default(
    operation: str,
) -> None:
    recorded_requests: list[httpx.Request] = []
    config = ConnectionConfigSync(
        domain="a.example:8080",
        protocol="http",
        transport=_make_redirect_transport(recorded_requests),
    )
    endpoint = SandboxEndpoint(endpoint="a.example:44772")
    adapter = CodesAdapterSync(endpoint, config)
    try:
        with pytest.raises(SandboxApiException) as exc_info:
            if operation == "context":
                adapter.create_context("python")
            else:
                adapter.run("print('ok')")
        assert exc_info.value.status_code == 307
    finally:
        adapter.close()

    assert len(recorded_requests) == 1
