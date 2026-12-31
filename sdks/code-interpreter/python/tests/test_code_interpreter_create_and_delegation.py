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
import asyncio
import time
from datetime import timedelta

import httpx
import pytest
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxReadyTimeoutException,
)
from opensandbox.models.execd import Execution
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.sandbox import SandboxSync

from code_interpreter import CodeInterpreter
from code_interpreter.adapters.code_adapter import CodesAdapter
from code_interpreter.adapters.factory import AdapterFactory
from code_interpreter.code_interpreter import RUNTIME_PROCESS_CHECK_COMMAND
from code_interpreter.sync.code_interpreter import CodeInterpreterSync


class _FakeCommands:
    def __init__(self, error=None, exit_code=0) -> None:
        self._error = error
        self._exit_code = exit_code
        self.commands: list[str] = []

    async def run(self, command, *, opts=None, handlers=None):
        self.commands.append(command)
        return Execution(error=self._error, exit_code=self._exit_code)


class _FakeSandbox:
    def __init__(self, commands_error=None, commands_exit_code=0) -> None:
        self._id = str(__import__("uuid").uuid4())
        self.connection_config = ConnectionConfig(protocol="http")
        self.commands = _FakeCommands(commands_error, commands_exit_code)
        self.files = object()
        self.metrics = object()

    @property
    def id(self):
        return self._id

    async def get_endpoint(self, port: int) -> SandboxEndpoint:
        return SandboxEndpoint(endpoint="localhost:44772", port=port)

    async def is_healthy(self) -> bool:
        return True

    async def get_info(self):  # pragma: no cover
        raise RuntimeError("not used")

    async def get_metrics(self):  # pragma: no cover
        raise RuntimeError("not used")

    async def renew(self, timeout):  # pragma: no cover
        raise RuntimeError("not used")


@pytest.mark.asyncio
async def test_create_requires_sandbox() -> None:
    with pytest.raises(InvalidArgumentException):
        await CodeInterpreter.create(sandbox=None)  # type: ignore[arg-type]


@pytest.mark.asyncio
async def test_create_wires_code_service_and_delegates_properties(
    monkeypatch,
) -> None:
    async def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapter, "ping", healthy_ping)
    sbx = _FakeSandbox()
    ci = await CodeInterpreter.create(sandbox=sbx)  # type: ignore[arg-type]

    assert ci.id == sbx.id
    assert ci.files is sbx.files
    assert ci.commands is sbx.commands
    assert ci.metrics is sbx.metrics

    # codes service should be present and callable (no network)
    assert ci.codes is not None


@pytest.mark.asyncio
async def test_create_pings_until_code_service_ready(monkeypatch) -> None:
    attempts = {"count": 0}

    async def flaky_ping(self) -> bool:
        attempts["count"] += 1
        return attempts["count"] >= 3

    monkeypatch.setattr(CodesAdapter, "ping", flaky_ping)
    sbx = _FakeSandbox()
    ci = await CodeInterpreter.create(  # type: ignore[arg-type]
        sandbox=sbx,
        ready_timeout=timedelta(seconds=5),
        health_check_polling_interval=timedelta(milliseconds=10),
    )

    assert attempts["count"] == 3
    assert await ci.is_healthy()


@pytest.mark.asyncio
async def test_create_times_out_when_code_service_never_ready(monkeypatch) -> None:
    async def dead_ping(self) -> bool:
        return False

    monkeypatch.setattr(CodesAdapter, "ping", dead_ping)
    sbx = _FakeSandbox()

    with pytest.raises(SandboxReadyTimeoutException):
        await CodeInterpreter.create(  # type: ignore[arg-type]
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )


@pytest.mark.asyncio
async def test_create_times_out_when_a_probe_hangs(monkeypatch) -> None:
    """A probe that never answers must not hold create() past ready_timeout."""

    async def hung_ping(self) -> bool:
        await asyncio.sleep(3600)
        return True

    monkeypatch.setattr(CodesAdapter, "ping", hung_ping)
    sbx = _FakeSandbox()
    started = time.monotonic()

    with pytest.raises(SandboxReadyTimeoutException):
        await asyncio.wait_for(
            CodeInterpreter.create(  # type: ignore[arg-type]
                sandbox=sbx,
                ready_timeout=timedelta(milliseconds=200),
                health_check_polling_interval=timedelta(milliseconds=10),
            ),
            timeout=5,
        )
    assert time.monotonic() - started < 2


@pytest.mark.asyncio
async def test_create_times_out_when_a_probe_suppresses_cancellation(monkeypatch) -> None:
    """A probe that swallows the cancellation and reports healthy late must not
    hold create() past ready_timeout or turn the timeout into success."""

    async def stubborn_ping(self) -> bool:
        try:
            await asyncio.sleep(3600)
        except asyncio.CancelledError:
            await asyncio.sleep(1)
        return True

    monkeypatch.setattr(CodesAdapter, "ping", stubborn_ping)
    sbx = _FakeSandbox()
    started = time.monotonic()

    with pytest.raises(SandboxReadyTimeoutException):
        await asyncio.wait_for(
            CodeInterpreter.create(  # type: ignore[arg-type]
                sandbox=sbx,
                ready_timeout=timedelta(milliseconds=200),
                health_check_polling_interval=timedelta(milliseconds=10),
            ),
            timeout=5,
        )
    assert time.monotonic() - started < 0.9
    # Let the abandoned probe finish before the event loop closes.
    await asyncio.sleep(1.1)


@pytest.mark.asyncio
async def test_cancelling_create_cancels_the_running_probe(monkeypatch) -> None:
    probe_cancelled = asyncio.Event()

    async def slow_ping(self) -> bool:
        try:
            await asyncio.sleep(3600)
        except asyncio.CancelledError:
            probe_cancelled.set()
            raise
        return True

    monkeypatch.setattr(CodesAdapter, "ping", slow_ping)
    sbx = _FakeSandbox()

    with pytest.raises(asyncio.TimeoutError):
        await asyncio.wait_for(
            CodeInterpreter.create(  # type: ignore[arg-type]
                sandbox=sbx,
                ready_timeout=timedelta(seconds=30),
                health_check_polling_interval=timedelta(milliseconds=10),
            ),
            timeout=0.1,
        )
    await asyncio.wait_for(probe_cancelled.wait(), timeout=1)


@pytest.mark.asyncio
async def test_cancelling_create_closes_code_service_clients(monkeypatch) -> None:
    check_started = asyncio.Event()

    async def wait_for_cancellation(self, timeout, polling_interval) -> None:
        check_started.set()
        await asyncio.sleep(3600)

    monkeypatch.setattr(CodeInterpreter, "check_ready", wait_for_cancellation)

    created = []
    original = AdapterFactory.create_code_execution_service

    def capture_service(self, endpoint):
        service = original(self, endpoint)
        created.append(service)
        return service

    monkeypatch.setattr(
        AdapterFactory, "create_code_execution_service", capture_service
    )

    task = asyncio.create_task(
        CodeInterpreter.create(  # type: ignore[arg-type]
            sandbox=_FakeSandbox(),
            ready_timeout=timedelta(seconds=30),
        )
    )
    await asyncio.wait_for(check_started.wait(), timeout=1)
    task.cancel()

    with pytest.raises(asyncio.CancelledError):
        await task

    assert created
    assert created[0]._httpx_client.is_closed
    assert created[0]._sse_client.is_closed


@pytest.mark.asyncio
async def test_create_skip_health_check_does_not_ping(monkeypatch) -> None:
    def boom(self) -> bool:
        raise AssertionError("ping must not be called when skip_health_check=True")

    monkeypatch.setattr(CodesAdapter, "ping", boom)
    sbx = _FakeSandbox()
    ci = await CodeInterpreter.create(  # type: ignore[arg-type]
        sandbox=sbx,
        skip_health_check=True,
    )

    assert ci.id == sbx.id


@pytest.mark.asyncio
async def test_create_runs_runtime_process_check_script(monkeypatch) -> None:
    async def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapter, "ping", healthy_ping)
    sbx = _FakeSandbox()
    ci = await CodeInterpreter.create(  # type: ignore[arg-type]
        sandbox=sbx,
    )

    assert await ci.is_healthy()
    # One command per strict check: once during create(), once for is_healthy().
    assert sbx.commands.commands == [
        RUNTIME_PROCESS_CHECK_COMMAND,
        RUNTIME_PROCESS_CHECK_COMMAND,
    ]
    assert "/dev/tcp/127.0.0.1/" in sbx.commands.commands[0]
    assert "${JUPYTER_PORT:-44771}" in sbx.commands.commands[0]


@pytest.mark.asyncio
async def test_create_times_out_when_runtime_process_missing(monkeypatch) -> None:
    from opensandbox.models.execd import ExecutionError

    async def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapter, "ping", healthy_ping)
    sbx = _FakeSandbox(
        commands_error=ExecutionError(
            name="CommandExecError", value="1", timestamp=0
        ),
        commands_exit_code=1,
    )

    with pytest.raises(SandboxReadyTimeoutException):
        await CodeInterpreter.create(  # type: ignore[arg-type]
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )


@pytest.mark.asyncio
async def test_create_times_out_when_runtime_check_is_unconfirmed(monkeypatch) -> None:
    # A stream that ends without an error or completion event leaves the
    # exit code unknown; that does not prove the runtime port is open.
    async def healthy_ping(self) -> bool:
        return True

    monkeypatch.setattr(CodesAdapter, "ping", healthy_ping)
    sbx = _FakeSandbox(commands_exit_code=None)

    with pytest.raises(SandboxReadyTimeoutException):
        await CodeInterpreter.create(  # type: ignore[arg-type]
            sandbox=sbx,
            ready_timeout=timedelta(milliseconds=50),
            health_check_polling_interval=timedelta(milliseconds=10),
        )


class _FakeSyncCommands:
    def __init__(self, exit_code) -> None:
        self._exit_code = exit_code

    def run(self, command, *, opts=None, handlers=None):
        return Execution(error=None, exit_code=self._exit_code)


class _FakeSyncSandbox:
    def __init__(self, exit_code) -> None:
        self.commands = _FakeSyncCommands(exit_code)


class _HealthyCodesSync:
    def ping(self) -> bool:
        return True


def test_sync_create_shares_ready_timeout_between_ping_and_runtime(monkeypatch) -> None:
    elapsed = 0.0
    clock = time.monotonic
    monkeypatch.setattr(time, "monotonic", lambda: clock() + elapsed)
    probes = []

    def respond(request: httpx.Request) -> httpx.Response:
        nonlocal elapsed
        path = request.url.path
        if path not in ("/ping", "/command"):
            return httpx.Response(200, json={"endpoint": "localhost:44772"})

        probes.append((path, request.extensions["timeout"]["read"]))
        if path == "/ping":
            elapsed += 2
            return httpx.Response(200)
        return httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            content='data: {"type":"execution_complete","timestamp":1}\n\n',
        )

    config = ConnectionConfigSync(
        domain="localhost:8080",
        request_timeout=timedelta(seconds=60),
        transport=httpx.MockTransport(respond),
    )
    with SandboxSync.connect("sb", config, skip_health_check=True) as sandbox:
        with CodeInterpreterSync.create(
            sandbox, ready_timeout=timedelta(seconds=5)
        ) as interpreter:
            assert interpreter.is_healthy()

    assert [path for path, _ in probes] == ["/ping", "/command"] * 2
    assert 0 < probes[0][1] <= 5
    assert 0 < probes[1][1] <= 3
    # A standalone check must still use the configured request timeout.
    assert probes[2:] == [("/ping", 60), ("/command", 60)]


def test_sync_check_ready_rejects_late_success(monkeypatch) -> None:
    sandbox = _FakeSyncSandbox(exit_code=0)
    sandbox.id = "sb"
    ci = CodeInterpreterSync(sandbox, _HealthyCodesSync())  # type: ignore[arg-type]
    clock = time.monotonic

    def late_success() -> bool:
        monkeypatch.setattr(time, "monotonic", lambda: clock() + 10)
        return True

    monkeypatch.setattr(ci, "is_healthy", late_success)
    with pytest.raises(SandboxReadyTimeoutException, match="skip_health_check=True"):
        ci.check_ready(timedelta(seconds=5), timedelta(milliseconds=10))


@pytest.mark.parametrize(("exit_code", "healthy"), [(0, True), (None, False)])
def test_sync_is_healthy_requires_confirmed_runtime_exit_code(
    exit_code, healthy
) -> None:
    ci = CodeInterpreterSync(
        _FakeSyncSandbox(exit_code),  # type: ignore[arg-type]
        _HealthyCodesSync(),  # type: ignore[arg-type]
    )

    assert ci.is_healthy() is healthy


@pytest.mark.asyncio
async def test_create_failure_releases_service_clients(monkeypatch) -> None:
    from code_interpreter.adapters.factory import AdapterFactory

    async def failing_check(self, timeout, polling_interval) -> None:
        raise SandboxReadyTimeoutException("health check timed out")

    monkeypatch.setattr(CodeInterpreter, "check_ready", failing_check)

    created: list[CodesAdapter] = []
    original = AdapterFactory.create_code_execution_service

    def capture(self, endpoint):
        service = original(self, endpoint)
        created.append(service)
        return service

    monkeypatch.setattr(AdapterFactory, "create_code_execution_service", capture)

    sbx = _FakeSandbox()
    with pytest.raises(SandboxReadyTimeoutException):
        await CodeInterpreter.create(sandbox=sbx)  # type: ignore[arg-type]

    # Failed creation must still release the service's clients.
    assert created and created[0]._httpx_client.is_closed
    assert created[0]._sse_client.is_closed
