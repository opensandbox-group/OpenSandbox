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

from datetime import timedelta

import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.execd import Execution
from opensandbox.models.sandboxes import SandboxEndpoint

from code_interpreter import CodeInterpreter
from code_interpreter.adapters.code_adapter import CodesAdapter
from code_interpreter.sync.adapters.code_adapter import CodesAdapterSync
from code_interpreter.sync.code_interpreter import CodeInterpreterSync


class _Commands:
    def __init__(self, error: Exception | None = None) -> None:
        self.calls: list[str] = []
        self._error = error

    async def run(self, command, *, opts=None, handlers=None):
        self.calls.append(command)
        if self._error is not None:
            raise self._error
        return Execution(error=None, exit_code=0)


class _Sandbox:
    def __init__(self, commands_error: Exception | None = None) -> None:
        self._id = "sbx-auth"
        self.connection_config = ConnectionConfig(protocol="http")
        self.commands = _Commands(commands_error)
        self.files = object()
        self.metrics = object()

    @property
    def id(self) -> str:
        return self._id

    async def get_endpoint(self, port: int) -> SandboxEndpoint:
        return SandboxEndpoint(endpoint="localhost:44772", port=port)

    async def is_healthy(self) -> bool:
        return True


class _SyncCommands:
    def __init__(self, error: Exception | None = None) -> None:
        self.calls: list[str] = []
        self._error = error

    def run(self, command, *, opts=None, handlers=None):
        self.calls.append(command)
        if self._error is not None:
            raise self._error
        return Execution(error=None, exit_code=0)


class _SyncSandbox:
    def __init__(self, commands_error: Exception | None = None) -> None:
        self._id = "sbx-auth"
        self.connection_config = ConnectionConfigSync(protocol="http")
        self.commands = _SyncCommands(commands_error)
        self.files = object()
        self.metrics = object()

    @property
    def id(self) -> str:
        return self._id

    def get_endpoint(self, port: int) -> SandboxEndpoint:
        return SandboxEndpoint(endpoint="localhost:44772", port=port)

    def is_healthy(self) -> bool:
        return True


@pytest.mark.parametrize("status", [401, 403])
@pytest.mark.asyncio
async def test_async_create_rethrows_auth_rejection(monkeypatch, status: int) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)
    attempts = 0

    async def reject_ping(self) -> bool:
        nonlocal attempts
        attempts += 1
        raise auth_error

    monkeypatch.setattr(CodesAdapter, "ping", reject_ping)
    sbx = _Sandbox()

    with pytest.raises(SandboxApiException) as caught:
        await CodeInterpreter.create(
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )

    assert caught.value is auth_error
    assert attempts == 1
    assert sbx.commands.calls == []


@pytest.mark.parametrize("status", [401, 403])
def test_sync_create_rethrows_auth_rejection(monkeypatch, status: int) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)
    attempts = 0

    def reject_ping(self) -> bool:
        nonlocal attempts
        attempts += 1
        raise auth_error

    monkeypatch.setattr(CodesAdapterSync, "ping", reject_ping)
    sbx = _SyncSandbox()

    with pytest.raises(SandboxApiException) as caught:
        CodeInterpreterSync.create(
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )

    assert caught.value is auth_error
    assert attempts == 1
    assert sbx.commands.calls == []


@pytest.mark.parametrize("status", [401, 403])
@pytest.mark.asyncio
async def test_async_create_rethrows_auth_rejection_from_runtime_check(
    monkeypatch, status: int
) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)

    async def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapter, "ping", healthy_ping)
    sbx = _Sandbox(commands_error=auth_error)

    with pytest.raises(SandboxApiException) as caught:
        await CodeInterpreter.create(
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )

    assert caught.value is auth_error
    assert len(sbx.commands.calls) == 1


@pytest.mark.parametrize("status", [401, 403])
def test_sync_create_rethrows_auth_rejection_from_runtime_check(
    monkeypatch, status: int
) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)

    def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapterSync, "ping", healthy_ping)
    sbx = _SyncSandbox(commands_error=auth_error)

    with pytest.raises(SandboxApiException) as caught:
        CodeInterpreterSync.create(
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )

    assert caught.value is auth_error
    assert len(sbx.commands.calls) == 1


@pytest.mark.parametrize("status", [401, 403])
@pytest.mark.asyncio
async def test_async_is_healthy_remains_false_on_auth_rejection(status: int) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)

    class _Codes:
        async def ping(self) -> bool:
            raise auth_error

    interpreter = CodeInterpreter(_Sandbox(), _Codes())  # type: ignore[arg-type]
    assert await interpreter.is_healthy() is False


@pytest.mark.parametrize("status", [401, 403])
def test_sync_is_healthy_remains_false_on_auth_rejection(status: int) -> None:
    auth_error = SandboxApiException("execd rejected credentials", status_code=status)

    class _CodesSync:
        def ping(self) -> bool:
            raise auth_error

    interpreter = CodeInterpreterSync(_SyncSandbox(), _CodesSync())  # type: ignore[arg-type]
    assert interpreter.is_healthy() is False


class _Resp:
    def __init__(self, status_code: int) -> None:
        self.status_code = status_code
        self.parsed = None


@pytest.mark.parametrize("status", [401, 403])
@pytest.mark.asyncio
async def test_async_codes_ping_rethrows_auth_rejection(monkeypatch, status: int) -> None:
    async def fake_asyncio_detailed(*, client):
        return _Resp(status)

    monkeypatch.setattr(
        "opensandbox.api.execd.api.health.ping.asyncio_detailed",
        fake_asyncio_detailed,
    )
    adapter = CodesAdapter(
        SandboxEndpoint(endpoint="localhost:44772", port=44772),
        ConnectionConfig(protocol="http"),
    )

    with pytest.raises(SandboxApiException) as caught:
        await adapter.ping()

    assert caught.value.status_code == status


@pytest.mark.parametrize("status", [401, 403])
def test_sync_codes_ping_rethrows_auth_rejection(monkeypatch, status: int) -> None:
    def fake_sync_detailed(*, client):
        return _Resp(status)

    monkeypatch.setattr(
        "opensandbox.api.execd.api.health.ping.sync_detailed",
        fake_sync_detailed,
    )
    adapter = CodesAdapterSync(
        SandboxEndpoint(endpoint="localhost:44772", port=44772),
        ConnectionConfigSync(protocol="http"),
    )

    with pytest.raises(SandboxApiException) as caught:
        adapter.ping()

    assert caught.value.status_code == status


@pytest.mark.asyncio
async def test_async_codes_ping_keeps_non_auth_failures_unhealthy(monkeypatch) -> None:
    async def fake_asyncio_detailed(*, client):
        return _Resp(503)

    monkeypatch.setattr(
        "opensandbox.api.execd.api.health.ping.asyncio_detailed",
        fake_asyncio_detailed,
    )
    adapter = CodesAdapter(
        SandboxEndpoint(endpoint="localhost:44772", port=44772),
        ConnectionConfig(protocol="http"),
    )

    assert await adapter.ping() is False
