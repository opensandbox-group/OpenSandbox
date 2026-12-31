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

"""Command streams must preserve response headers when reading an error body fails."""

from collections.abc import AsyncIterator, Callable, Iterator
from datetime import timedelta

import httpx
import pytest

from opensandbox.adapters.command_adapter import CommandsAdapter
from opensandbox.adapters.isolated_adapter import IsolatedSessionsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    SandboxApiException,
    SandboxException,
    SandboxRateLimitException,
)
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync
from opensandbox.sync.adapters.isolated_adapter import IsolatedSessionsAdapterSync


class _BrokenBody(httpx.SyncByteStream, httpx.AsyncByteStream):
    def __init__(self, error: Exception) -> None:
        self.error = error

    def __iter__(self) -> Iterator[bytes]:
        yield b'{"code":'
        raise self.error

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for chunk in self:
            yield chunk


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize("isolated", [False, True], ids=["command", "isolated"])
@pytest.mark.parametrize(
    ("status", "failure"),
    [
        pytest.param(
            429, lambda: httpx.RemoteProtocolError("incomplete"), id="429-truncated"
        ),
        pytest.param(429, lambda: httpx.ReadTimeout("body"), id="429-timeout"),
        (429, httpx.StreamClosed),
        (429, httpx.StreamConsumed),
        (429, ValueError),
        pytest.param(
            503, lambda: httpx.RemoteProtocolError("incomplete"), id="503-truncated"
        ),
        pytest.param(302, lambda: httpx.ReadTimeout("body"), id="302-timeout"),
    ],
)
async def test_command_error_survives_body_read_failure(
    sync: bool, isolated: bool, status: int, failure: Callable[[], Exception]
) -> None:
    cause = failure()

    def handle(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            status,
            headers={"Retry-After": "7", "X-Request-ID": "req-123"},
            stream=_BrokenBody(cause),
        )

    endpoint = SandboxEndpoint(endpoint="localhost:44772")
    transport = httpx.MockTransport(handle)
    with pytest.raises(SandboxApiException) as caught:
        if sync:
            config = ConnectionConfigSync(transport=transport)
            if isolated:
                IsolatedSessionsAdapterSync(config, endpoint)._run("sess", "echo hi")
            else:
                CommandsAdapterSync(config, endpoint).run("echo hi")
        else:
            async_config = ConnectionConfig(transport=transport)
            if isolated:
                await IsolatedSessionsAdapter(async_config, endpoint)._run(
                    "sess", "echo hi"
                )
            else:
                await CommandsAdapter(async_config, endpoint).run("echo hi")

    exc = caught.value
    assert exc.status_code == status
    assert exc.request_id == "req-123"
    assert exc.is_retryable == (status in (429, 503))
    assert exc.response_body is None
    assert exc.__cause__ is cause
    if status == 429:
        assert isinstance(exc, SandboxRateLimitException)
        assert exc.retry_after == timedelta(seconds=7)


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_set_env_preserves_sandbox_exception_cause(sync: bool) -> None:
    cause = httpx.ReadTimeout("waiting for headers")
    error = SandboxException("request failed", cause=cause)

    def handle(request: httpx.Request) -> httpx.Response:
        raise error

    transport = httpx.MockTransport(handle)
    endpoint = SandboxEndpoint(endpoint="localhost:44772")
    with pytest.raises(SandboxException) as caught:
        if sync:
            config = ConnectionConfigSync(transport=transport)
            CommandsAdapterSync(config, endpoint).set_env("KEY", "value")
        else:
            async_config = ConnectionConfig(transport=transport)
            await CommandsAdapter(async_config, endpoint).set_env("KEY", "value")
    assert caught.value is error
    assert caught.value.__cause__ is cause
