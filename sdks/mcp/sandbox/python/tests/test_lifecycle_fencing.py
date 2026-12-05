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

"""Deterministic barrier-synchronized lifecycle fencing and creation tests."""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import datetime, timezone

import anyio
import pytest
from mcp import types
from mcp.client.session import ClientSession
from mcp.server.mcpserver.exceptions import ToolError
from mcp.shared.memory import create_client_server_memory_streams
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import (
    SandboxImageSpec,
    SandboxInfo,
    SandboxStatus,
)

from opensandbox_mcp.server import ServerState, create_server, register_tools


def _sample_info(sandbox_id: str) -> SandboxInfo:
    return SandboxInfo(
        id=sandbox_id,
        status=SandboxStatus(state="Running"),
        entrypoint=["/bin/sh"],
        created_at=datetime(2026, 1, 1, tzinfo=timezone.utc),
        image=SandboxImageSpec(image="python:3.11"),
    )


class _FakeMCP:
    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


class _BarrierSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.closed = False
        self.close_calls = 0
        self.killed = False
        self.kill_error: Exception | None = None
        self.info_error: Exception | None = None
        self.info_entered: asyncio.Event | None = None
        self.info_release: asyncio.Event | None = None

    async def get_metrics(self) -> str:
        return f"metrics:{self.id}"

    async def get_info(self) -> SandboxInfo:
        if self.info_entered is not None:
            self.info_entered.set()
        if self.info_release is not None:
            await self.info_release.wait()
        if self.info_error is not None:
            raise self.info_error
        return _sample_info(self.id)

    async def kill(self) -> None:
        if self.kill_error is not None:
            raise self.kill_error
        self.killed = True

    async def close(self) -> None:
        self.closed = True
        self.close_calls += 1


class _ControllableManager:
    instances: list[_ControllableManager] = []
    kill_error: Exception | None = None
    kill_entered: asyncio.Event | None = None
    kill_release: asyncio.Event | None = None

    def __init__(self, config) -> None:
        self.config = config
        self.closed = False
        self.killed: list[str] = []
        _ControllableManager.instances.append(self)

    @classmethod
    def reset(cls) -> None:
        cls.instances = []
        cls.kill_error = None
        cls.kill_entered = None
        cls.kill_release = None

    @classmethod
    async def create(cls, connection_config=None):
        return cls(connection_config)

    async def kill_sandbox(self, sandbox_id: str) -> None:
        if _ControllableManager.kill_entered is not None:
            _ControllableManager.kill_entered.set()
        if _ControllableManager.kill_release is not None:
            await _ControllableManager.kill_release.wait()
        if _ControllableManager.kill_error is not None:
            raise _ControllableManager.kill_error
        self.killed.append(sandbox_id)

    async def close(self) -> None:
        self.closed = True


@pytest.fixture()
def harness(monkeypatch: pytest.MonkeyPatch) -> tuple[_FakeMCP, ServerState]:
    _ControllableManager.reset()
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _ControllableManager)
    fake = _FakeMCP()
    state = register_tools(
        fake,  # type: ignore[arg-type]
        connection_config=ConnectionConfig().with_transport_if_missing(),
    )
    return fake, state


@asynccontextmanager
async def _client_session() -> AsyncIterator[ClientSession]:
    server = create_server()
    async with create_client_server_memory_streams() as (
        client_streams,
        server_streams,
    ):
        async with anyio.create_task_group() as task_group:
            task_group.start_soon(
                server._lowlevel_server.run,
                server_streams[0],
                server_streams[1],
                server._lowlevel_server.create_initialization_options(),
            )
            async with ClientSession(*client_streams) as session:
                yield session
            task_group.cancel_scope.cancel()


async def test_schedule_a_implicit_connect_fenced_when_kill_completes_mid_connect(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule A: implicit _get_or_connect pauses after Sandbox.connect()
    endpoint resolution, sandbox_kill runs to completion, then connect resumes.
    The dead client must be closed and never cached in ServerState."""
    fake, state = harness
    connect_ready = asyncio.Event()
    resume_connect = asyncio.Event()
    created_clients: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            client = _BarrierSandbox(sandbox_id)
            created_clients.append(client)
            connect_ready.set()
            await resume_connect.wait()
            return client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    connect_task = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-a", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.wait_for(connect_ready.wait(), timeout=1)

    kill_res = await fake.tools["sandbox_kill"]("sbx-a")  # type: ignore[operator]
    assert kill_res.status == "killed"
    assert _ControllableManager.instances[-1].killed == ["sbx-a"]

    resume_connect.set()
    with pytest.raises(ToolError, match="terminated while connecting"):
        await asyncio.wait_for(connect_task, timeout=1)

    assert len(created_clients) == 1
    assert created_clients[0].closed is True
    assert created_clients[0].close_calls == 1
    assert "sbx-a" not in state.sandboxes
    assert state.connecting == {}
    assert state.killing == {}
    assert state.killed_at == {}


async def test_schedule_a_in_flight_kill_fences_both_active_and_new_connects(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule A (in-flight kill variant): while sandbox_kill is suspended inside
    remote kill_sandbox, an already-running connect finishing early is fenced and
    closed, and a brand-new connect attempt fails fast without calling Sandbox.connect."""
    fake, state = harness
    connect_entered = asyncio.Event()
    resume_connect = asyncio.Event()
    kill_entered = asyncio.Event()
    resume_kill = asyncio.Event()
    _ControllableManager.kill_entered = kill_entered
    _ControllableManager.kill_release = resume_kill
    connect_calls: list[str] = []
    clients: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connect_calls.append(sandbox_id)
            client = _BarrierSandbox(sandbox_id)
            clients.append(client)
            connect_entered.set()
            await resume_connect.wait()
            return client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    in_flight_connect = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-midkill", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.wait_for(connect_entered.wait(), timeout=1)

    kill_task = asyncio.create_task(
        fake.tools["sandbox_kill"]("sbx-midkill")  # type: ignore[operator]
    )
    await asyncio.wait_for(kill_entered.wait(), timeout=1)

    # New connect arriving while kill is actively running fails immediately.
    with pytest.raises(ToolError, match="being terminated"):
        await fake.tools["sandbox_get_metrics"](  # type: ignore[operator]
            "sbx-midkill", connect_if_missing=True
        )
    assert connect_calls == ["sbx-midkill"]

    # Earlier connect finishes while kill is still in flight -> fenced & closed.
    resume_connect.set()
    with pytest.raises(ToolError, match="terminated while connecting"):
        await asyncio.wait_for(in_flight_connect, timeout=1)
    assert clients[0].closed is True
    assert "sbx-midkill" not in state.sandboxes

    resume_kill.set()
    kill_res = await asyncio.wait_for(kill_task, timeout=1)
    assert kill_res.status == "killed"
    assert state.killing == {}
    assert state.killed_at == {}


async def test_schedule_a_cancelled_caller_fenced_connect_closes_without_loop_error(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """When the caller cancels while connect is in flight AND sandbox_kill runs,
    the orphaned connect closes its client, stays out of state, and reports no
    unhandled task exception."""
    fake, state = harness
    entered = asyncio.Event()
    release = asyncio.Event()
    clients: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            client = _BarrierSandbox(sandbox_id)
            clients.append(client)
            entered.set()
            await release.wait()
            return client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)
    loop = asyncio.get_running_loop()
    reported: list[dict] = []
    loop.set_exception_handler(lambda _loop, context: reported.append(context))

    caller = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-cancel-kill", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    bg_task = state.connecting["sbx-cancel-kill"]

    caller.cancel()
    with pytest.raises(asyncio.CancelledError):
        await caller

    await fake.tools["sandbox_kill"]("sbx-cancel-kill")  # type: ignore[operator]
    release.set()
    await asyncio.wait_for(bg_task, timeout=1)
    await asyncio.sleep(0)

    assert reported == []
    assert clients[0].closed is True
    assert "sbx-cancel-kill" not in state.sandboxes
    assert state.killed_at == {}


async def test_schedule_b_explicit_sandbox_connect_interleaved_with_kill(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule B (during connect): explicit sandbox_connect interleaved with
    sandbox_kill closes the dead client and does not leave it in state."""
    fake, state = harness
    connect_entered = asyncio.Event()
    resume_connect = asyncio.Event()
    clients: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            client = _BarrierSandbox(sandbox_id)
            clients.append(client)
            connect_entered.set()
            await resume_connect.wait()
            return client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    connect_task = asyncio.create_task(
        fake.tools["sandbox_connect"]("sbx-b1")  # type: ignore[operator]
    )
    await asyncio.wait_for(connect_entered.wait(), timeout=1)

    # Default sandbox_connect and implicit connect share identical readiness semantics
    # and coalesce onto the same task.
    implicit_waiter = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-b1", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.sleep(0)
    assert len(clients) == 1

    await fake.tools["sandbox_kill"]("sbx-b1")  # type: ignore[operator]
    resume_connect.set()

    with pytest.raises(ToolError, match="terminated while connecting"):
        await asyncio.wait_for(connect_task, timeout=1)
    with pytest.raises(ToolError, match="terminated while connecting"):
        await asyncio.wait_for(implicit_waiter, timeout=1)

    assert len(clients) == 1
    assert clients[0].closed is True
    assert "sbx-b1" not in state.sandboxes
    assert state.connecting == {}
    assert state.killed_at == {}


async def test_schedule_b_explicit_sandbox_connect_killed_during_get_info(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule B (during post-connect get_info): if sandbox_kill runs after
    Sandbox.connect registered the client while sandbox_connect awaits get_info,
    sandbox_kill evicts and closes the client and sandbox_connect fails fenced."""
    fake, state = harness
    info_entered = asyncio.Event()
    info_release = asyncio.Event()
    clients: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            client = _BarrierSandbox(sandbox_id)
            client.info_entered = info_entered
            client.info_release = info_release
            clients.append(client)
            return client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    connect_task = asyncio.create_task(
        fake.tools["sandbox_connect"]("sbx-b2")  # type: ignore[operator]
    )
    await asyncio.wait_for(info_entered.wait(), timeout=1)
    assert state.sandboxes.get("sbx-b2") is clients[0]

    await fake.tools["sandbox_kill"]("sbx-b2")  # type: ignore[operator]
    assert clients[0].killed is True
    assert clients[0].closed is True
    assert "sbx-b2" not in state.sandboxes

    info_release.set()
    with pytest.raises(ToolError, match="terminated while connecting"):
        await asyncio.wait_for(connect_task, timeout=1)

    assert "sbx-b2" not in state.sandboxes
    assert state.killed_at == {}


async def test_schedule_b_explicit_reconnect_closes_replaced_client(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Explicit sandbox_connect replacing an older cached client closes the replaced one."""
    fake, state = harness
    old_client = _BarrierSandbox("sbx-refresh")
    await state.add(old_client)  # type: ignore[arg-type]

    fresh_client = _BarrierSandbox("sbx-refresh")

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return fresh_client

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    res = await fake.tools["sandbox_connect"]("sbx-refresh")  # type: ignore[operator]
    assert res.sandbox_id == "sbx-refresh"
    assert res.info is not None
    assert old_client.closed is True
    assert fresh_client.closed is False
    assert state.sandboxes["sbx-refresh"] is fresh_client


async def test_schedule_c_failed_remote_kill_allows_subsequent_connect_and_isolates_ids(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule C: remote sandbox_kill failure leaves fence state consistent so a
    subsequent connect succeeds, and concurrent operations on different sandbox IDs
    never block or fence one another."""
    fake, state = harness
    _ControllableManager.kill_error = SandboxApiException(
        "upstream 503 Service Unavailable", status_code=503
    )

    other_entered = asyncio.Event()
    other_release = asyncio.Event()

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            if sandbox_id == "sbx-other":
                other_entered.set()
                await other_release.wait()
            return _BarrierSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    # Start an unrelated slow connect on sbx-other.
    other_task = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-other", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.wait_for(other_entered.wait(), timeout=1)

    # Remote kill on sbx-c fails with 503 -> surfaces as ToolError.
    with pytest.raises(ToolError, match="503 Service Unavailable"):
        await fake.tools["sandbox_kill"]("sbx-c")  # type: ignore[operator]

    assert state.killing == {}
    assert "sbx-c" not in state.sandboxes

    # Subsequent connect to sbx-c succeeds cleanly because kill is no longer active.
    reconnected = await fake.tools["sandbox_connect"]("sbx-c")  # type: ignore[operator]
    assert reconnected.sandbox_id == "sbx-c"
    assert state.sandboxes["sbx-c"].id == "sbx-c"

    # Unrelated sbx-other was never blocked or fenced by sbx-c's failed kill.
    other_release.set()
    assert await asyncio.wait_for(other_task, timeout=1) == "metrics:sbx-other"
    assert state.sandboxes["sbx-other"].id == "sbx-other"
    assert state.killed_at == {}


async def test_schedule_c_cached_sandbox_kill_failure_cleans_fence(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule C (cached client variant): if sandbox.kill() raises 503 on an
    already-cached sandbox, the old client is closed, fence state clears, and a
    subsequent connect works."""
    fake, state = harness
    cached = _BarrierSandbox("sbx-cached-fail")
    cached.kill_error = SandboxApiException("kill 503", status_code=503)
    await state.add(cached)  # type: ignore[arg-type]

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return _BarrierSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    with pytest.raises(ToolError, match="kill 503"):
        await fake.tools["sandbox_kill"]("sbx-cached-fail")  # type: ignore[operator]

    assert cached.closed is True
    assert state.killing == {}
    assert state.killed_at == {}
    assert "sbx-cached-fail" not in state.sandboxes

    metrics = await fake.tools["sandbox_get_metrics"](  # type: ignore[operator]
        "sbx-cached-fail", connect_if_missing=True
    )
    assert metrics == "metrics:sbx-cached-fail"
    assert state.sandboxes["sbx-cached-fail"].id == "sbx-cached-fail"


async def test_schedule_d_sandbox_create_preserves_id_when_report_progress_raises(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule D (progress error): post-create report_progress raising must never
    hide the provisioned sandbox_id or drop the sandbox from local state."""
    fake, state = harness
    create_calls: list[str] = []

    class _BrokenProgressCtx:
        async def report_progress(
            self, *, progress: float, total: float, message: str
        ) -> None:
            if progress >= 0.8:
                raise RuntimeError("notification transport closed")

    class _FakeSandboxModule:
        @staticmethod
        async def create(image_spec, **kwargs):
            create_calls.append(image_spec.image)
            return _BarrierSandbox("sbx-created-prog")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    result = await fake.tools["sandbox_create"](  # type: ignore[operator]
        "python:3.11", ctx=_BrokenProgressCtx()
    )

    assert result.sandbox_id == "sbx-created-prog"
    assert result.info is not None
    assert result.info.id == "sbx-created-prog"
    assert result.warning is None
    assert create_calls == ["python:3.11"]
    assert state.sandboxes["sbx-created-prog"].id == "sbx-created-prog"


async def test_schedule_d_sandbox_create_preserves_id_when_get_info_fails_over_mcp(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Schedule D (get_info 503 over full MCP protocol): when Sandbox.create()
    succeeds and get_info() raises 503, the MCP tool returns is_error=False with
    sandbox_id and warning populated, keeping the sandbox registered locally."""
    created_sandboxes: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def create(image_spec, **kwargs):
            sbx = _BarrierSandbox("sbx-created-503")
            sbx.info_error = SandboxApiException(
                "503 Service Unavailable", status_code=503
            )
            created_sandboxes.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        create_res = await mcp_session.call_tool(
            "sandbox_create",
            {
                "image": "python:3.11",
                "auth_username": "registry-user",
                "auth_password": "registry-token",
            },
        )
        # Subsequent tool call uses the already-registered sandbox without connect_if_missing!
        metrics_Check = created_sandboxes[0]
        assert metrics_Check.closed is False
        # Clear transient 503 and verify sandbox_get_info reuses the registered instance.
        created_sandboxes[0].info_error = None
        info_res = await mcp_session.call_tool(
            "sandbox_get_info", {"sandbox_id": "sbx-created-503"}
        )

    assert isinstance(create_res, types.CallToolResult)
    assert create_res.is_error is False
    assert create_res.structured_content is not None
    assert create_res.structured_content["sandbox_id"] == "sbx-created-503"
    assert create_res.structured_content["info"] is None
    assert "sbx-created-503" in create_res.structured_content["warning"]
    assert "503 Service Unavailable" in create_res.structured_content["warning"]
    assert len(created_sandboxes) == 1

    assert isinstance(info_res, types.CallToolResult)
    assert info_res.is_error is False
    assert info_res.structured_content is not None
    assert info_res.structured_content["id"] == "sbx-created-503"


async def test_sandbox_create_fenced_when_killed_during_provisioning_or_get_info(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """If sandbox_kill targets a sandbox_id while sandbox_create is still provisioning
    or fetching info, the dead client is closed and never retained."""
    fake, state = harness
    create_entered = asyncio.Event()
    create_release = asyncio.Event()
    created: list[_BarrierSandbox] = []

    class _FakeSandboxDuringCreate:
        @staticmethod
        async def create(image_spec, **kwargs):
            sbx = _BarrierSandbox("sbx-create-race-1")
            created.append(sbx)
            create_entered.set()
            await create_release.wait()
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxDuringCreate)

    task1 = asyncio.create_task(fake.tools["sandbox_create"]("python:3.11"))  # type: ignore[operator]
    await asyncio.wait_for(create_entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-create-race-1")  # type: ignore[operator]
    create_release.set()

    with pytest.raises(ToolError, match="terminated during creation"):
        await asyncio.wait_for(task1, timeout=1)
    assert created[0].closed is True
    assert "sbx-create-race-1" not in state.sandboxes

    # Variant 2: killed during get_info when get_info raises 404 AND when get_info succeeds.
    for sbx_id, fail_info in [("sbx-create-race-2", True), ("sbx-create-race-3", False)]:
        info_entered = asyncio.Event()
        info_release = asyncio.Event()

        class _FakeSandboxDuringInfo:
            @staticmethod
            async def create(
                image_spec,
                _id=sbx_id,
                _fail=fail_info,
                _entered=info_entered,
                _release=info_release,
                **kwargs,
            ):
                sbx = _BarrierSandbox(_id)
                sbx.info_entered = _entered
                sbx.info_release = _release
                if _fail:
                    sbx.info_error = SandboxApiException("404 Not Found", status_code=404)
                created.append(sbx)
                return sbx

        monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxDuringInfo)
        task = asyncio.create_task(fake.tools["sandbox_create"]("python:3.11"))  # type: ignore[operator]
        await asyncio.wait_for(info_entered.wait(), timeout=1)
        await fake.tools["sandbox_kill"](sbx_id)  # type: ignore[operator]
        info_release.set()

        with pytest.raises(ToolError, match="terminated during creation"):
            await asyncio.wait_for(task, timeout=1)
        assert created[-1].closed is True
        assert sbx_id not in state.sandboxes


async def test_concurrent_kills_and_explicit_connect_during_kill(
    harness: tuple[_FakeMCP, ServerState],
) -> None:
    """Overlapping sandbox_kill calls maintain accurate reference counting on killing,
    and explicit sandbox_connect rejects while any kill is still active."""
    fake, state = harness
    kill_entered = asyncio.Event()
    kill_release = asyncio.Event()
    _ControllableManager.kill_entered = kill_entered
    _ControllableManager.kill_release = kill_release

    k1 = asyncio.create_task(fake.tools["sandbox_kill"]("sbx-multi-kill"))  # type: ignore[operator]
    k2 = asyncio.create_task(fake.tools["sandbox_kill"]("sbx-multi-kill"))  # type: ignore[operator]
    await asyncio.wait_for(kill_entered.wait(), timeout=1)
    await asyncio.sleep(0)
    assert state.killing["sbx-multi-kill"] == 2

    with pytest.raises(ToolError, match="being terminated"):
        await fake.tools["sandbox_connect"]("sbx-multi-kill")  # type: ignore[operator]

    kill_release.set()
    await asyncio.gather(k1, k2)
    assert state.killing == {}
    assert state.killed_at == {}


async def test_sandbox_create_fenced_during_final_report_progress_await(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """If sandbox_kill runs while sandbox_create awaits the final progress=1.0
    notification (both normal and warning paths), sandbox_create must raise ToolError
    instead of returning a killed SandboxInfoResponse."""
    fake, state = harness

    for sbx_id, fail_info in [("sbx-final-ok", False), ("sbx-final-warn", True)]:
        final_progress_entered = asyncio.Event()
        final_progress_release = asyncio.Event()
        created: list[_BarrierSandbox] = []

        class _PausingProgressCtx:
            def __init__(
                self,
                entered: asyncio.Event = final_progress_entered,
                release: asyncio.Event = final_progress_release,
            ) -> None:
                self._entered = entered
                self._release = release

            async def report_progress(
                self, *, progress: float, total: float, message: str
            ) -> None:
                if progress == 1.0:
                    self._entered.set()
                    await self._release.wait()

        class _FakeSandboxFinalRace:
            @staticmethod
            async def create(
                image_spec,
                _id: str = sbx_id,
                _fail: bool = fail_info,
                _created: list[_BarrierSandbox] = created,
                **kwargs,
            ):
                sbx = _BarrierSandbox(_id)
                if _fail:
                    sbx.info_error = SandboxApiException(
                        "503 Service Unavailable", status_code=503
                    )
                _created.append(sbx)
                return sbx

        monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxFinalRace)

        create_task = asyncio.create_task(
            fake.tools["sandbox_create"](  # type: ignore[operator]
                "python:3.11", ctx=_PausingProgressCtx()
            )
        )
        await asyncio.wait_for(final_progress_entered.wait(), timeout=1)

        await fake.tools["sandbox_kill"](sbx_id)  # type: ignore[operator]
        final_progress_release.set()

        with pytest.raises(ToolError, match="terminated during creation"):
            await asyncio.wait_for(create_task, timeout=1)
        assert created[0].closed is True
        assert sbx_id not in state.sandboxes
        assert state.killed_at == {}


async def test_custom_connect_options_do_not_coalesce_with_default_connect(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Custom sandbox_connect options must neither wait behind a slow 30s default
    connect nor cause an implicit readiness-requiring connect to skip health checks."""
    fake, state = harness
    default_entered = asyncio.Event()
    default_release = asyncio.Event()
    skip_entered = asyncio.Event()
    skip_release = asyncio.Event()
    recorded_calls: list[tuple[str, dict]] = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            recorded_calls.append((sandbox_id, dict(kwargs)))
            if sandbox_id == "sbx-fast-override" and not kwargs.get("skip_health_check"):
                default_entered.set()
                await default_release.wait()
            if sandbox_id == "sbx-no-skip-leak" and kwargs.get("skip_health_check"):
                skip_entered.set()
                await skip_release.wait()
            return _BarrierSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    # 1. Slow default connect is stuck; explicit connect_timeout_seconds=1 + skip_health_check=True
    #    runs directly with its own parameters without waiting on default_release.
    slow_default = asyncio.create_task(
        fake.tools["sandbox_get_metrics"](  # type: ignore[operator]
            "sbx-fast-override", connect_if_missing=True
        )
    )
    await asyncio.wait_for(default_entered.wait(), timeout=1)

    fast_res = await asyncio.wait_for(
        fake.tools["sandbox_connect"](  # type: ignore[operator]
            "sbx-fast-override",
            connect_timeout_seconds=1,
            skip_health_check=True,
        ),
        timeout=1,
    )
    assert fast_res.sandbox_id == "sbx-fast-override"
    default_release.set()
    assert await asyncio.wait_for(slow_default, timeout=1) == "metrics:sbx-fast-override"

    # 2. Explicit skip_health_check=True connect is in flight; implicit connect_if_missing=True
    #    must NOT coalesce onto the unverified connect and instead runs its own health-checked connect.
    unverified_connect = asyncio.create_task(
        fake.tools["sandbox_connect"](  # type: ignore[operator]
            "sbx-no-skip-leak", skip_health_check=True
        )
    )
    await asyncio.wait_for(skip_entered.wait(), timeout=1)
    assert "sbx-no-skip-leak" not in state.connecting

    verified_metrics = await asyncio.wait_for(
        fake.tools["sandbox_get_metrics"](  # type: ignore[operator]
            "sbx-no-skip-leak", connect_if_missing=True
        ),
        timeout=1,
    )
    assert verified_metrics == "metrics:sbx-no-skip-leak"
    skip_release.set()
    await asyncio.wait_for(unverified_connect, timeout=1)

    no_skip_calls = [
        kw for sid, kw in recorded_calls if sid == "sbx-no-skip-leak"
    ]
    assert len(no_skip_calls) == 2
    assert no_skip_calls[0].get("skip_health_check") is True
    assert "skip_health_check" not in no_skip_calls[1]


async def test_killed_at_watermarks_pruned_while_unrelated_and_rolling_ops_run(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """killed_at entries for killed sandboxes are pruned immediately even while an
    unrelated connect hangs indefinitely or rolling create operations overlap."""
    fake, state = harness
    hung_entered = asyncio.Event()
    hung_release = asyncio.Event()

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            if sandbox_id == "sbx-hung":
                hung_entered.set()
                await hung_release.wait()
            return _BarrierSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    hung_task = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-hung", connect_if_missing=True)  # type: ignore[operator]
    )
    await asyncio.wait_for(hung_entered.wait(), timeout=1)

    # Kill 10 unrelated sandboxes while sbx-hung remains stuck at start_seq=0.
    for i in range(10):
        await fake.tools["sandbox_kill"](f"sbx-ephemeral-{i}")  # type: ignore[operator]

    # None of those 10 unrelated IDs are retained in killed_at!
    assert state.killed_at == {}

    # Now test rolling create operations: c1 starts, sbx-roll is killed, c2 starts, c1 finishes -> pruned!
    c1_seq = await state.begin_create_op()
    await fake.tools["sandbox_kill"]("sbx-roll")  # type: ignore[operator]
    assert "sbx-roll" in state.killed_at
    c2_seq = await state.begin_create_op()
    await state.finish_create_op(c1_seq)
    # min_create_seq advanced to c2_seq >= killed_at["sbx-roll"], so sbx-roll is pruned while c2 is still active!
    assert state.killed_at == {}
    await state.finish_create_op(c2_seq)

    hung_release.set()
    assert await asyncio.wait_for(hung_task, timeout=1) == "metrics:sbx-hung"
    assert state._active_id_seqs == {}


async def test_resolved_create_promotes_to_per_id_tracking_while_get_info_hangs(
    harness: tuple[_FakeMCP, ServerState],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Once Sandbox.create() returns a sandbox ID, its sequence must transfer out of
    _active_create_seqs into _active_id_seqs[sandbox.id] before awaiting get_info() or
    progress notifications so unrelated kills prune killed_at immediately."""
    fake, state = harness
    info_entered = asyncio.Event()
    info_release = asyncio.Event()
    created: list[_BarrierSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def create(image_spec, **kwargs):
            sbx = _BarrierSandbox("sbx-resolved-create")
            sbx.info_entered = info_entered
            sbx.info_release = info_release
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    create_task = asyncio.create_task(
        fake.tools["sandbox_create"]("python:3.11")  # type: ignore[operator]
    )
    await asyncio.wait_for(info_entered.wait(), timeout=1)

    # Sequence was promoted out of _active_create_seqs into _active_id_seqs["sbx-resolved-create"].
    assert state._active_create_seqs == {}
    assert "sbx-resolved-create" in state._active_id_seqs

    # Unrelated kills are pruned immediately even while get_info() hangs indefinitely.
    for i in range(10):
        await fake.tools["sandbox_kill"](f"sbx-unrelated-{i}")  # type: ignore[operator]
    assert state.killed_at == {}

    # Killing the created sandbox itself still fences sandbox_create and cleans up on exit.
    await fake.tools["sandbox_kill"]("sbx-resolved-create")  # type: ignore[operator]
    assert "sbx-resolved-create" in state.killed_at

    info_release.set()
    with pytest.raises(ToolError, match="terminated during creation"):
        await asyncio.wait_for(create_task, timeout=1)

    assert created[0].closed is True
    assert "sbx-resolved-create" not in state.sandboxes
    assert state._active_create_seqs == {}
    assert state._active_id_seqs == {}
    assert state.killed_at == {}


@pytest.mark.parametrize(
    ("sbx_id", "fail_info"),
    [("sbx-mcp-final-ok", False), ("sbx-mcp-final-warn", True)],
)
async def test_mcp_protocol_create_fenced_during_final_progress_callback(
    monkeypatch: pytest.MonkeyPatch,
    sbx_id: str,
    fail_info: bool,
) -> None:
    """Over a real MCP ClientSession, a concurrent sandbox_kill arriving while
    sandbox_create awaits the final progress=1.0 notification fails sandbox_create
    on both the normal path and the get_info warning path."""
    from mcp.server.mcpserver import Context

    _ControllableManager.reset()
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _ControllableManager)
    created: list[_BarrierSandbox] = []
    final_progress_entered = asyncio.Event()
    final_progress_release = asyncio.Event()
    orig_report_progress = Context.report_progress

    async def _pausing_report_progress(
        self: Context[None, None],
        progress: float,
        total: float | None = None,
        message: str | None = None,
    ) -> None:
        await orig_report_progress(self, progress=progress, total=total, message=message)
        if progress == 1.0:
            final_progress_entered.set()
            await final_progress_release.wait()

    monkeypatch.setattr(Context, "report_progress", _pausing_report_progress)

    class _FakeSandboxProto:
        @staticmethod
        async def create(image_spec, **kwargs):
            sbx = _BarrierSandbox(sbx_id)
            if fail_info:
                sbx.info_error = SandboxApiException(
                    "503 Service Unavailable", status_code=503
                )
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxProto)

    seen_progress: list[float] = []

    async def _on_progress(
        progress: float, total: float | None, message: str | None
    ) -> None:
        seen_progress.append(progress)

    async with _client_session() as mcp_session:
        await mcp_session.initialize()
        create_task = asyncio.create_task(
            mcp_session.call_tool(
                "sandbox_create",
                {"image": "python:3.11"},
                progress_callback=_on_progress,
            )
        )
        await asyncio.wait_for(final_progress_entered.wait(), timeout=1)
        kill_res = await mcp_session.call_tool(
            "sandbox_kill", {"sandbox_id": sbx_id}
        )
        assert kill_res.is_error is False
        final_progress_release.set()
        create_res = await asyncio.wait_for(create_task, timeout=1)

    assert 1.0 in seen_progress
    assert create_res.is_error is True
    assert created[0].closed is True


@pytest.mark.parametrize(
    ("connect_timeout_seconds", "polling_ms"),
    [
        (1e20, 200),
        (float("inf"), 200),
        (float("nan"), 200),
        (30, 10**20),
    ],
)
async def test_sandbox_connect_invalid_duration_does_not_leak_active_id_seqs(
    harness: tuple[_FakeMCP, ServerState],
    connect_timeout_seconds: float,
    polling_ms: int,
) -> None:
    """Out-of-range or non-finite custom connect durations raise ToolError before
    allocating sequences, leaving _active_id_seqs empty and future kills prunable."""
    fake, state = harness

    with pytest.raises(ToolError, match="Invalid connection duration parameter"):
        await fake.tools["sandbox_connect"](  # type: ignore[operator]
            "sbx-overflow",
            connect_timeout_seconds=connect_timeout_seconds,
            health_check_polling_interval_ms=polling_ms,
        )

    assert state._active_id_seqs == {}
    await fake.tools["sandbox_kill"]("sbx-overflow")  # type: ignore[operator]
    assert state.killed_at == {}



