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

from __future__ import annotations

import asyncio
import contextlib

import anyio
import httpx
import pytest
from mcp.server.mcpserver.exceptions import ToolError
from opensandbox.config import ConnectionConfig
from opensandbox.models.sandboxes import SandboxInfo

from opensandbox_mcp.server import register_tools


class _FakeMCP:
    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


class _FakeSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.closed = False
        self.killed = False
        self.kill_before_close = False
        self.close_started = asyncio.Event()
        self.allow_close = asyncio.Event()
        self.allow_close.set()
        self.info = SandboxInfo.model_construct(id=sandbox_id)

    async def get_metrics(self) -> dict[str, int]:
        return {"cpu": 1}

    async def get_info(self) -> SandboxInfo:
        return self.info

    async def kill(self) -> None:
        self.kill_before_close = not self.closed
        self.killed = True

    async def close(self) -> None:
        self.close_started.set()
        await anyio.lowlevel.checkpoint()
        await self.allow_close.wait()
        self.closed = True


@pytest.mark.asyncio
async def test_aclose_cancels_inflight_lazy_connect_before_closing_transport(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    entered = asyncio.Event()
    cancelled = asyncio.Event()
    events: list[str] = []

    class _TrackingTransport(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
            return httpx.Response(200)

        async def aclose(self) -> None:
            events.append("transport_closed")

    class _BlockingConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            entered.set()
            try:
                await asyncio.Future()
            except asyncio.CancelledError:
                events.append("connect_cancelled")
                cancelled.set()
                raise

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _BlockingConnect)
    cfg = ConnectionConfig(transport=_TrackingTransport()).with_transport_if_missing()
    # Ensure the server state owns the tracking transport so aclose() closes it.
    cfg._owns_transport = True

    fake = _FakeMCP()
    state = register_tools(fake, connection_config=cfg)

    inflight = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-inflight", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    await state.aclose()

    try:
        assert cancelled.is_set()
        assert events == ["connect_cancelled", "transport_closed"]
        assert state.connecting == {}
        assert state.sandboxes == {}
    finally:
        if not inflight.done():
            inflight.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await inflight


@pytest.mark.asyncio
async def test_aclose_fences_lazy_connect_that_returns_after_shutdown(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    entered = asyncio.Event()
    release = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _StubbornConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            entered.set()
            try:
                await release.wait()
            except asyncio.CancelledError:
                sbx = _FakeSandbox(sandbox_id)
                created.append(sbx)
                return sbx
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _StubbornConnect)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )

    inflight = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-stubborn", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    await state.aclose()
    release.set()

    with pytest.raises(ToolError, match="closed"):
        await inflight

    assert len(created) == 1
    assert created[0].closed is True
    assert "sbx-stubborn" not in state.sandboxes
    assert state.connecting == {}


@pytest.mark.asyncio
async def test_aclose_fences_inflight_sandbox_connect_and_resume(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connect_entered = asyncio.Event()
    resume_entered = asyncio.Event()
    release = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _SlowLifecycleSandbox:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connect_entered.set()
            await release.wait()
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            return sbx

        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            resume_entered.set()
            await release.wait()
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _SlowLifecycleSandbox)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )

    connect_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-c"))
    resume_task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-r"))
    await asyncio.wait_for(connect_entered.wait(), timeout=1)
    await asyncio.wait_for(resume_entered.wait(), timeout=1)

    await state.aclose()
    release.set()

    with pytest.raises(ToolError, match="closed"):
        await connect_task
    with pytest.raises(ToolError, match="closed"):
        await resume_task

    assert len(created) == 2
    assert all(sbx.closed for sbx in created)
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_add_after_aclose_closes_sandbox_and_raises() -> None:
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    await state.aclose()

    late = _FakeSandbox("sbx-late")
    with pytest.raises(ToolError, match="closed"):
        await state.add(late)

    assert late.closed is True
    assert "sbx-late" not in state.sandboxes


@pytest.mark.asyncio
async def test_lazy_connect_after_aclose_fails_without_calling_connect(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connect_calls: list[str] = []

    class _UnexpectedConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connect_calls.append(sandbox_id)
            return _FakeSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _UnexpectedConnect)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    await state.aclose()

    with pytest.raises(ToolError, match="closed"):
        await fake.tools["sandbox_get_metrics"]("sbx-after", connect_if_missing=True)

    assert connect_calls == []
    assert state.connecting == {}
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_cancelled_lazy_connect_waiting_on_lock_closes_sandbox(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connect_returned = asyncio.Event()
    entered_lock = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _TrackingLock(asyncio.Lock):
        async def acquire(self) -> bool:
            if connect_returned.is_set() and self.locked():
                entered_lock.set()
            return await super().acquire()

    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    state.lock = _TrackingLock()

    class _LockingConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            await state.lock.acquire()
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            connect_returned.set()
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _LockingConnect)

    inflight = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-lock", connect_if_missing=True)
    )
    try:
        await asyncio.wait_for(entered_lock.wait(), timeout=1)
        assert len(created) == 1
        connect_task = state.connecting["sbx-lock"]
        connect_task.cancel()
    finally:
        state.lock.release()

    with pytest.raises(asyncio.CancelledError):
        await inflight

    assert created[0].closed is True
    assert "sbx-lock" not in state.sandboxes


@pytest.mark.asyncio
async def test_cancelled_sandbox_connect_waiting_on_lock_closes_sandbox(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connect_returned = asyncio.Event()
    entered_lock = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _TrackingLock(asyncio.Lock):
        async def acquire(self) -> bool:
            if connect_returned.is_set() and self.locked():
                entered_lock.set()
            return await super().acquire()

    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    state.lock = _TrackingLock()

    class _LockingConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            await state.lock.acquire()
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            connect_returned.set()
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _LockingConnect)

    inflight = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-lock-connect"))
    try:
        await asyncio.wait_for(entered_lock.wait(), timeout=1)
        assert len(created) == 1
        inflight.cancel()
    finally:
        state.lock.release()

    with pytest.raises(asyncio.CancelledError):
        await inflight

    assert created[0].closed is True
    assert "sbx-lock-connect" not in state.sandboxes


@pytest.mark.asyncio
async def test_sandbox_connect_and_resume_after_aclose_fail_without_network(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls: list[tuple[str, str]] = []

    class _UnexpectedLifecycle:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            calls.append(("connect", sandbox_id))
            return _FakeSandbox(sandbox_id)

        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            calls.append(("resume", sandbox_id))
            return _FakeSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _UnexpectedLifecycle)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    await state.aclose()

    with pytest.raises(ToolError, match="closed"):
        await fake.tools["sandbox_connect"]("sbx-after-c")
    with pytest.raises(ToolError, match="closed"):
        await fake.tools["sandbox_resume"]("sbx-after-r")

    assert calls == []
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_sandbox_create_after_aclose_fails_without_network(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls: list[str] = []

    class _UnexpectedCreate:
        @staticmethod
        async def create(*args, **kwargs):
            calls.append("create")
            return _FakeSandbox("sbx-after-create")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _UnexpectedCreate)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    await state.aclose()

    with pytest.raises(ToolError, match="closed"):
        await fake.tools["sandbox_create"](image="python:3.11")

    assert calls == []
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_aclose_fences_inflight_sandbox_create_and_kills_remote_sandbox(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    entered = asyncio.Event()
    release = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _SlowCreate:
        @staticmethod
        async def create(*args, **kwargs):
            entered.set()
            await release.wait()
            sbx = _FakeSandbox("sbx-inflight-create")
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _SlowCreate)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )

    create_task = asyncio.create_task(
        fake.tools["sandbox_create"](image="python:3.11")
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    await state.aclose()
    release.set()

    with pytest.raises(ToolError, match="closed"):
        await create_task

    assert len(created) == 1
    assert created[0].killed is True
    assert created[0].kill_before_close is True
    assert created[0].closed is True
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_cancelled_get_info_during_aclose_preserves_cancellation(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    entered_info = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _CancellingInfoSandbox(_FakeSandbox):
        async def get_info(self) -> SandboxInfo:
            entered_info.set()
            await asyncio.Future()
            return self.info

    class _ConnectSandbox:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            sbx = _CancellingInfoSandbox(sandbox_id)
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _ConnectSandbox)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )

    connect_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-cancel-info"))
    await asyncio.wait_for(entered_info.wait(), timeout=1)
    await state.aclose()
    connect_task.cancel()

    with pytest.raises(asyncio.CancelledError):
        await connect_task

    assert len(created) == 1
    assert created[0].closed is True
    assert state.sandboxes == {}


@pytest.mark.asyncio
async def test_anyio_cancelled_sandbox_connect_waiting_on_lock_closes_sandbox(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    connect_returned = asyncio.Event()
    entered_lock = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _TrackingLock(asyncio.Lock):
        async def acquire(self) -> bool:
            if connect_returned.is_set() and self.locked():
                entered_lock.set()
            return await super().acquire()

    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    state.lock = _TrackingLock()

    class _LockingConnect:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            await state.lock.acquire()
            sbx = _FakeSandbox(sandbox_id)
            created.append(sbx)
            connect_returned.set()
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _LockingConnect)

    async def _run_in_scope(scope: anyio.CancelScope) -> None:
        with scope:
            await fake.tools["sandbox_connect"]("sbx-anyio-lock")

    scope = anyio.CancelScope()
    task = asyncio.create_task(_run_in_scope(scope))
    try:
        await asyncio.wait_for(entered_lock.wait(), timeout=1)
        assert len(created) == 1
        scope.cancel()
        await asyncio.wait_for(task, timeout=1)
    finally:
        state.lock.release()

    assert created[0].closed is True
    assert "sbx-anyio-lock" not in state.sandboxes


@pytest.mark.asyncio
@pytest.mark.parametrize("operation", ["sandbox_pause", "sandbox_kill"])
@pytest.mark.parametrize("reconnect", [False, True])
async def test_aclose_drains_invalidated_connect(
    monkeypatch: pytest.MonkeyPatch, operation: str, reconnect: bool
) -> None:
    started: asyncio.Queue[None] = asyncio.Queue()
    finished: list[str] = []

    class _BlockingConnect:
        @staticmethod
        async def connect(sandbox_id: str, **kwargs):
            started.put_nowait(None)
            try:
                await asyncio.Future()
            finally:
                finished.append("connect")

    class _Manager:
        @classmethod
        async def create(cls, **kwargs):
            return cls()

        async def pause_sandbox(self, sandbox_id: str) -> None:
            pass

        kill_sandbox = pause_sandbox

        async def close(self) -> None:
            pass

    class _Transport(httpx.AsyncBaseTransport):
        async def aclose(self) -> None:
            finished.append("transport")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _BlockingConnect)
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _Manager)
    cfg = ConnectionConfig(transport=_Transport()).with_transport_if_missing()
    cfg._owns_transport = True
    fake = _FakeMCP()
    state = register_tools(fake, connection_config=cfg)
    workers = []

    async def disconnect_caller() -> None:
        call = asyncio.create_task(
            fake.tools["sandbox_healthcheck"]("same-id", connect_if_missing=True)
        )
        await asyncio.wait_for(started.get(), timeout=1)
        workers.append(state.connecting["same-id"])
        call.cancel()
        with pytest.raises(asyncio.CancelledError):
            await call

    try:
        await disconnect_caller()
        await fake.tools[operation]("same-id")
        assert not state.connecting
        if reconnect:
            await disconnect_caller()
            assert workers[0] is not workers[1]
        await asyncio.wait_for(state.aclose(), timeout=1)
        assert finished == ["connect"] * len(workers) + ["transport"]
        assert all(worker.done() for worker in workers)
        assert not state.connecting
    finally:
        for worker in workers:
            worker.cancel()
        await asyncio.gather(*workers, return_exceptions=True)


@pytest.mark.asyncio
async def test_aclose_waits_for_displaced_handle(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    entered = asyncio.Event()
    release = asyncio.Event()
    closed: list[str] = []

    class _Transport(httpx.AsyncBaseTransport):
        async def aclose(self) -> None:
            closed.append("transport")

    class _Handle(_FakeSandbox):
        async def close(self) -> None:
            await super().close()
            closed.append("old" if self is old else "new")

    old = _Handle("same-id")
    old.allow_close.clear()
    new = _Handle("same-id")

    class _Connect:
        @staticmethod
        async def connect(sandbox_id: str, **kwargs):
            entered.set()
            await release.wait()
            return new

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _Connect)
    fake = _FakeMCP()
    cfg = ConnectionConfig(transport=_Transport()).with_transport_if_missing()
    cfg._owns_transport = True
    state = register_tools(fake, connection_config=cfg)
    caller = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("same-id", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    await state.add(old)
    release.set()
    await asyncio.wait_for(old.close_started.wait(), timeout=1)
    shutdown = asyncio.create_task(state.aclose())
    try:
        done, _ = await asyncio.wait({shutdown}, timeout=0.02)
        assert state._closed
        assert not done
        assert not new.close_started.is_set()
    finally:
        old.allow_close.set()
    await asyncio.wait_for(shutdown, timeout=1)
    assert closed == ["old", "new", "transport"]
    with pytest.raises(asyncio.CancelledError):
        await caller
