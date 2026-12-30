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

import asyncio
from datetime import datetime, timezone

import httpx
import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.models.sandboxes import (
    PagedSnapshotInfos,
    PaginationInfo,
    SandboxInfo,
    SnapshotFilter,
    SnapshotInfo,
)
from opensandbox.models.templates import (
    PagedTemplateInfos,
    TemplateFilter,
    TemplateInfo,
)

from opensandbox_mcp.server import ServerState, register_tools


class _FakeMCP:

    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


class _FakeManager:
    instances: list[_FakeManager] = []

    def __init__(self, config) -> None:
        self.config = config
        self.closed = False
        self.killed: list[str] = []
        self.paused: list[str] = []
        self.calls: list[tuple] = []
        _FakeManager.instances.append(self)

    @classmethod
    async def create(cls, connection_config=None):
        return cls(connection_config)

    async def kill_sandbox(self, sandbox_id: str) -> None:
        self.killed.append(sandbox_id)

    async def pause_sandbox(self, sandbox_id: str) -> None:
        self.paused.append(sandbox_id)

    async def list_sandbox_infos(self, filter=None):
        return None

    async def create_snapshot(self, sandbox_id, name=None, mode=None):
        self.calls.append(("create_snapshot", sandbox_id, name, mode))
        return _snapshot("snap-1", sandbox_id, name=name)

    async def get_snapshot(self, snapshot_id):
        self.calls.append(("get_snapshot", snapshot_id))
        return _snapshot(snapshot_id, "sbx-1", state="Ready")

    async def list_snapshots(self, filter):
        self.calls.append(("list_snapshots", filter))
        return PagedSnapshotInfos(
            snapshot_infos=[_snapshot("snap-1", "sbx-1", state="Ready")],
            pagination=_PAGE,
        )

    async def delete_snapshot(self, snapshot_id):
        self.calls.append(("delete_snapshot", snapshot_id))

    async def get_template(self, template_id):
        self.calls.append(("get_template", template_id))
        return _template(template_id)

    async def list_templates(self, filter):
        self.calls.append(("list_templates", filter))
        return PagedTemplateInfos(template_infos=[_template("tpl-1")], pagination=_PAGE)

    async def close(self) -> None:
        self.closed = True


_CREATED_AT = datetime(2026, 1, 1, tzinfo=timezone.utc)
_PAGE = PaginationInfo(
    page=1, page_size=20, total_items=1, total_pages=1, has_next_page=False
)


def _snapshot(
    snapshot_id: str, sandbox_id: str, *, name=None, state: str = "Creating"
) -> SnapshotInfo:
    return SnapshotInfo(
        id=snapshot_id,
        sandbox_id=sandbox_id,
        name=name,
        mode="full",
        status={"state": state},
        created_at=_CREATED_AT,
    )


def _template(template_id: str) -> TemplateInfo:
    return TemplateInfo(
        template_id=template_id,
        image="python:3.12",
        publish="s3://templates/python",
        format="native",
        status={"phase": "Succeeded"},
        created_at=_CREATED_AT,
        updated_at=_CREATED_AT,
    )


class _SpyTransport(httpx.AsyncBaseTransport):
    """Wraps a transport and records whether aclose() was invoked."""

    def __init__(self, inner) -> None:
        self._inner = inner
        self.closed = False

    async def handle_async_request(self, request):
        return await self._inner.handle_async_request(request)

    async def aclose(self) -> None:
        self.closed = True


class _FakeSandbox:
    def __init__(self, sandbox_id: str) -> None:
        self.id = sandbox_id
        self.closed = False
        self.killed = False
        self.paused = False

    async def kill(self) -> None:
        self.killed = True

    async def pause(self) -> None:
        self.paused = True

    async def close(self) -> None:
        self.closed = True


@pytest.fixture()
def server(monkeypatch):
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)
    _FakeManager.instances = []
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    return fake, state


@pytest.mark.asyncio
async def test_kill_manager_fallback_keeps_shared_transport_open(server) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    response = await fake.tools["sandbox_kill"]("sbx-unknown")

    assert response.status == "killed"
    manager = _FakeManager.instances[-1]
    assert manager.killed == ["sbx-unknown"]
    assert manager.closed
    assert spy.closed is False


def test_borrowed_config_shares_transport_without_ownership() -> None:
    from opensandbox_mcp.server import _borrowed_config

    state = ServerState(
        connection_config=ConnectionConfig().with_transport_if_missing()
    )
    borrowed = _borrowed_config(state)

    assert borrowed is not state.connection_config
    assert borrowed.transport is state.connection_config.transport
    assert borrowed._owns_transport is False
    assert state.connection_config._owns_transport is True


@pytest.mark.asyncio
async def test_concurrent_connect_creates_single_registry_entry(
    server, monkeypatch
) -> None:
    fake, state = server
    connect_calls: list[str] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            connect_calls.append(sandbox_id)
            await asyncio.sleep(0.01)
            return _MetricsSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    await asyncio.gather(
        fake.tools["sandbox_get_metrics"]("sbx-race", connect_if_missing=True),
        fake.tools["sandbox_get_metrics"]("sbx-race", connect_if_missing=True),
    )

    assert connect_calls == ["sbx-race"], (
        "concurrent calls raced past the registry and connected twice"
    )
    assert state.sandboxes["sbx-race"].id == "sbx-race"


@pytest.mark.asyncio
async def test_slow_connect_does_not_block_unrelated_registry_ops(
    server, monkeypatch
) -> None:
    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            return _MetricsSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    slow = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-slow", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    # sbx-slow's connect is hanging; an unrelated kill must not wait on it.
    response = await asyncio.wait_for(
        fake.tools["sandbox_kill"]("sbx-other"), timeout=1
    )
    assert response.status == "killed"
    assert _FakeManager.instances[-1].killed == ["sbx-other"]

    release.set()
    metrics = await asyncio.wait_for(slow, timeout=1)
    assert metrics == "metrics"
    assert state.sandboxes["sbx-slow"].id == "sbx-slow"


@pytest.mark.asyncio
async def test_failed_connect_is_not_sticky(server, monkeypatch) -> None:
    fake, state = server
    attempts: list[str] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            attempts.append(sandbox_id)
            if len(attempts) == 1:
                raise RuntimeError("transient connect failure")
            return _MetricsSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    with pytest.raises(RuntimeError, match="transient connect failure"):
        await fake.tools["sandbox_get_metrics"]("sbx-flaky", connect_if_missing=True)

    metrics = await fake.tools["sandbox_get_metrics"](
        "sbx-flaky", connect_if_missing=True
    )
    assert metrics == "metrics"
    assert attempts == ["sbx-flaky", "sbx-flaky"]
    assert state.connecting == {}


@pytest.mark.asyncio
async def test_cancelled_caller_does_not_cancel_coalesced_connect(
    server, monkeypatch
) -> None:
    """Cancelling one tool call must not fail others waiting on the same connect.

    MCP cancels a tool call's handler when the client cancels the request.
    """
    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()
    connect_calls: list[str] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            connect_calls.append(sandbox_id)
            entered.set()
            await release.wait()
            return _MetricsSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    cancelled = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-shared", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    waiting = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-shared", connect_if_missing=True)
    )
    await asyncio.sleep(0)

    cancelled.cancel()
    with pytest.raises(asyncio.CancelledError):
        await cancelled
    release.set()

    assert await asyncio.wait_for(waiting, timeout=1) == "metrics"
    assert connect_calls == ["sbx-shared"]
    assert state.sandboxes["sbx-shared"].id == "sbx-shared"


@pytest.mark.asyncio
async def test_connect_finished_after_its_caller_cancelled_is_registered(
    server, monkeypatch
) -> None:
    """A connect whose only caller was cancelled still registers the sandbox,
    so the next call reuses it instead of connecting again."""
    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()
    connect_calls: list[str] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            connect_calls.append(sandbox_id)
            entered.set()
            await release.wait()
            return _MetricsSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    cancelled = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-orphan", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    connect_task = state.connecting["sbx-orphan"]
    cancelled.cancel()
    with pytest.raises(asyncio.CancelledError):
        await cancelled
    release.set()
    await asyncio.wait_for(connect_task, timeout=1)

    metrics = await fake.tools["sandbox_get_metrics"](
        "sbx-orphan", connect_if_missing=True
    )
    assert metrics == "metrics"
    assert connect_calls == ["sbx-orphan"]


@pytest.mark.asyncio
async def test_connect_failure_after_its_caller_cancelled_is_not_logged(
    server, monkeypatch
) -> None:
    """A connect that fails after its only caller was cancelled is not
    reported to the loop exception handler: no request is waiting for it, and
    the next call simply connects again."""
    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            raise RuntimeError("transient connect failure")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)
    loop = asyncio.get_running_loop()
    reported: list[dict] = []
    loop.set_exception_handler(lambda _loop, context: reported.append(context))

    cancelled = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-orphan", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    connect_task = state.connecting["sbx-orphan"]
    cancelled.cancel()
    with pytest.raises(asyncio.CancelledError):
        await cancelled
    release.set()
    await asyncio.wait_for(connect_task, timeout=1)
    await asyncio.sleep(0)

    assert reported == []


@pytest.mark.asyncio
async def test_kill_during_inflight_connect_does_not_resurrect_sandbox(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()
    created_sandboxes: list[_FakeSandbox] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            sbx = _MetricsSandbox(sandbox_id)
            created_sandboxes.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-kill-race", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-kill-race")
    release.set()

    with pytest.raises(ToolError, match="killed while connection was in progress"):
        await inflight

    assert "sbx-kill-race" not in state.sandboxes
    assert created_sandboxes[0].closed is True


@pytest.mark.asyncio
async def test_explicit_sandbox_connect_killed_inflight_does_not_register(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    release = asyncio.Event()
    entered = asyncio.Event()
    connected: list[_FakeSandbox] = []

    class _InfoSandbox(_FakeSandbox):
        async def get_info(self):
            raise AssertionError("get_info must not run when killed during connect")

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            sbx = _InfoSandbox(sandbox_id)
            connected.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-explicit-race"))
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-explicit-race")
    release.set()

    with pytest.raises(ToolError, match="killed while connection was in progress"):
        await inflight

    assert "sbx-explicit-race" not in state.sandboxes
    assert connected[0].closed is True


class _ReadFiles:
    def __init__(self) -> None:
        self.calls: list[tuple[str, str | None, str | None]] = []

    async def read_file(self, path, encoding=None, range_header=None):
        self.calls.append((path, encoding, range_header))
        return "content"


class _ReadSandbox(_FakeSandbox):
    def __init__(self, sandbox_id: str) -> None:
        super().__init__(sandbox_id)
        self.files = _ReadFiles()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "encoding", ["not-a-codec", "hex", "base64", "rot13", "bz2"]
)
async def test_file_read_unsupported_encoding_is_actionable_tool_error(
    server, monkeypatch, encoding
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    connects: list[str] = []

    class _UnexpectedConnect:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            connects.append(sandbox_id)
            raise AssertionError(
                "sandbox must not be contacted for an invalid encoding"
            )

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _UnexpectedConnect)

    with pytest.raises(ToolError) as excinfo:
        await fake.tools["file_read"](
            "sbx-unregistered",
            "/tmp/a.txt",
            encoding=encoding,
            connect_if_missing=True,
        )

    assert str(excinfo.value) == f"Unsupported text encoding: {encoding!r}"
    assert connects == []
    assert "sbx-unregistered" not in state.sandboxes


@pytest.mark.asyncio
async def test_file_read_passes_valid_encoding_to_sdk(server) -> None:
    fake, state = server
    sbx = _ReadSandbox("sbx-read")
    state.sandboxes["sbx-read"] = sbx

    response = await fake.tools["file_read"](
        "sbx-read", "/tmp/a.txt", encoding="latin-1"
    )

    assert response.path == "/tmp/a.txt"
    assert response.content == "content"
    assert sbx.files.calls == [("/tmp/a.txt", "latin-1", None)]


@pytest.mark.asyncio
async def test_sandbox_connect_get_info_failure_keeps_existing_registration(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, state = server
    existing = _FakeSandbox("sbx-keep")
    state.sandboxes["sbx-keep"] = existing
    connected: list[_FakeSandbox] = []

    class _FailingInfoSandbox(_FakeSandbox):
        async def get_info(self):
            raise SandboxException("transient failure")

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            sbx = _FailingInfoSandbox(sandbox_id)
            connected.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    with pytest.raises(ToolError, match="transient failure"):
        await fake.tools["sandbox_connect"]("sbx-keep")

    assert state.sandboxes["sbx-keep"] is existing
    assert existing.closed is False
    assert connected[0].closed is True


@pytest.mark.asyncio
async def test_sandbox_connect_killed_during_get_info_does_not_register(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    connected: list[_FakeSandbox] = []

    class _SlowInfoSandbox(_FakeSandbox):
        async def get_info(self):
            entered.set()
            await release.wait()
            return None

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            sbx = _SlowInfoSandbox(sandbox_id)
            connected.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-slow-info"))
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-slow-info")
    release.set()

    with pytest.raises(ToolError, match="killed while connection was in progress"):
        await inflight

    assert "sbx-slow-info" not in state.sandboxes
    assert connected[0].closed is True


@pytest.mark.asyncio
async def test_sandbox_connect_killed_during_failing_get_info_reports_kill(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    connected: list[_FakeSandbox] = []

    class _FailingSlowInfoSandbox(_FakeSandbox):
        async def get_info(self):
            entered.set()
            await release.wait()
            raise SandboxException("transient 503")

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            sbx = _FailingSlowInfoSandbox(sandbox_id)
            connected.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(
        fake.tools["sandbox_connect"]("sbx-failing-info")
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-failing-info")
    release.set()

    with pytest.raises(ToolError, match="killed while connection was in progress"):
        await inflight

    assert "sbx-failing-info" not in state.sandboxes
    assert connected[0].closed is True


@pytest.mark.asyncio
async def test_pause_drops_the_registered_handle(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-pause")
    state.sandboxes["sbx-pause"] = sandbox

    response = await fake.tools["sandbox_pause"]("sbx-pause")

    assert response.status == "paused"
    assert sandbox.paused is True
    assert sandbox.closed is True
    assert "sbx-pause" not in state.sandboxes
    assert _FakeManager.instances == []


@pytest.mark.asyncio
async def test_pause_without_a_registered_handle_goes_through_the_manager(server) -> None:
    fake, state = server

    response = await fake.tools["sandbox_pause"]("sbx-unregistered")

    assert response.status == "paused"
    manager = _FakeManager.instances[-1]
    assert manager.paused == ["sbx-unregistered"]
    assert manager.closed


@pytest.mark.asyncio
async def test_failed_pause_keeps_the_registered_handle(server, monkeypatch) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, state = server
    sandbox = _FakeSandbox("sbx-pause-fail")
    state.sandboxes["sbx-pause-fail"] = sandbox

    async def _fail(self) -> None:
        raise SandboxException("sandbox is not running")

    monkeypatch.setattr(_FakeSandbox, "pause", _fail)

    with pytest.raises(ToolError, match="not running"):
        await fake.tools["sandbox_pause"]("sbx-pause-fail")

    assert state.sandboxes["sbx-pause-fail"] is sandbox
    assert sandbox.closed is False


@pytest.mark.asyncio
async def test_pause_drops_a_handle_registered_while_it_was_in_flight(
    server, monkeypatch
) -> None:
    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()

    class _SlowPauseManager(_FakeManager):
        async def pause_sandbox(self, sandbox_id: str) -> None:
            entered.set()
            await release.wait()
            self.paused.append(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _SlowPauseManager)

    inflight = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-late"))
    await asyncio.wait_for(entered.wait(), timeout=1)
    # A connect that started before the pause finishes while it is in flight.
    late = _FakeSandbox("sbx-late")
    state.sandboxes["sbx-late"] = late
    release.set()

    assert (await inflight).status == "paused"

    assert "sbx-late" not in state.sandboxes
    assert late.closed is True


@pytest.mark.asyncio
async def test_pause_fences_a_lazy_connect_that_started_before_it(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    created: list[_FakeSandbox] = []

    class _MetricsSandbox(_FakeSandbox):
        async def get_metrics(self):
            return "metrics"

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            sbx = _MetricsSandbox(sandbox_id)
            created.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(
        fake.tools["sandbox_get_metrics"]("sbx-pause-race", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    # Nothing is registered yet, so the pause goes through the manager and
    # completes before the connect returns its handle.
    response = await fake.tools["sandbox_pause"]("sbx-pause-race")

    assert response.status == "paused"
    release.set()
    with pytest.raises(ToolError, match="paused while connection was in progress"):
        await inflight

    assert "sbx-pause-race" not in state.sandboxes
    assert created[0].closed is True
    # A connection that starts after the pause is not affected.
    assert (
        await fake.tools["sandbox_get_metrics"]("sbx-pause-race", connect_if_missing=True)
        == "metrics"
    )
    assert state.sandboxes["sbx-pause-race"] is created[1]


@pytest.mark.asyncio
async def test_sandbox_connect_paused_inflight_does_not_register(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    connected: list[_FakeSandbox] = []

    class _InfoSandbox(_FakeSandbox):
        async def get_info(self):
            raise AssertionError("get_info must not run when paused during connect")

    class _FakeServerSandboxModule:
        @staticmethod
        async def connect(sandbox_id, connection_config=None, **kwargs):
            entered.set()
            await release.wait()
            sbx = _InfoSandbox(sandbox_id)
            connected.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-paused-race"))
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_pause"]("sbx-paused-race")
    release.set()

    with pytest.raises(ToolError, match="paused while connection was in progress"):
        await inflight

    assert "sbx-paused-race" not in state.sandboxes
    assert connected[0].closed is True


class _InfoSandbox(_FakeSandbox):
    def __init__(self, sandbox_id: str) -> None:
        super().__init__(sandbox_id)
        self.info = SandboxInfo.model_construct(id=sandbox_id)

    async def get_info(self):
        return self.info


@pytest.mark.asyncio
async def test_resume_registers_the_resumed_handle_and_closes_the_old_one(
    server, monkeypatch
) -> None:
    fake, state = server
    old = _FakeSandbox("sbx-resume")
    state.sandboxes["sbx-resume"] = old
    resumed = _InfoSandbox("sbx-resume")
    calls: list[tuple] = []

    class _FakeServerSandboxModule:
        @staticmethod
        async def resume(sandbox_id, connection_config=None, **kwargs):
            calls.append((sandbox_id, kwargs))
            return resumed

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    response = await fake.tools["sandbox_resume"]("sbx-resume")

    assert calls == [("sbx-resume", {})]
    assert response.sandbox_id == "sbx-resume"
    assert response.info is resumed.info
    assert state.sandboxes["sbx-resume"] is resumed
    assert old.closed is True
    assert resumed.closed is False


@pytest.mark.asyncio
async def test_resume_get_info_failure_keeps_existing_registration(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, state = server
    existing = _FakeSandbox("sbx-keep")
    state.sandboxes["sbx-keep"] = existing

    class _FailingInfoSandbox(_FakeSandbox):
        async def get_info(self):
            raise SandboxException("transient failure")

    class _FakeServerSandboxModule:
        @staticmethod
        async def resume(sandbox_id, connection_config=None, **kwargs):
            return _FailingInfoSandbox(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    with pytest.raises(ToolError, match="transient failure"):
        await fake.tools["sandbox_resume"]("sbx-keep")

    assert state.sandboxes["sbx-keep"] is existing
    assert existing.closed is False


@pytest.mark.asyncio
async def test_resume_killed_during_get_info_does_not_register(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError

    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    resumed: list[_FakeSandbox] = []

    class _SlowInfoSandbox(_FakeSandbox):
        async def get_info(self):
            entered.set()
            await release.wait()
            return None

    class _FakeServerSandboxModule:
        @staticmethod
        async def resume(sandbox_id, connection_config=None, **kwargs):
            sbx = _SlowInfoSandbox(sandbox_id)
            resumed.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeServerSandboxModule)

    inflight = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-slow-info"))
    await asyncio.wait_for(entered.wait(), timeout=1)
    await fake.tools["sandbox_kill"]("sbx-slow-info")
    release.set()

    with pytest.raises(ToolError, match="killed while connection was in progress"):
        await inflight

    assert "sbx-slow-info" not in state.sandboxes
    assert resumed[0].closed is True


@pytest.mark.asyncio
async def test_create_server_lifespan_closes_owned_transport_on_exit() -> None:
    from opensandbox_mcp.server import create_server

    cfg = ConnectionConfig().with_transport_if_missing()
    spy = _SpyTransport(cfg.transport)
    cfg.transport = spy

    mcp = create_server(connection_config=cfg)
    async with mcp._lowlevel_server.lifespan(mcp._lowlevel_server):
        assert spy.closed is False
    assert spy.closed is True


@pytest.mark.asyncio
async def test_snapshot_create_goes_through_the_manager(server) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    info = await fake.tools["snapshot_create"](
        "sbx-1", name="before-upgrade", mode="rootfsOnly"
    )

    assert info.id == "snap-1"
    assert info.name == "before-upgrade"
    manager = _FakeManager.instances[-1]
    assert manager.calls == [("create_snapshot", "sbx-1", "before-upgrade", "rootfsOnly")]
    assert manager.closed
    assert spy.closed is False


@pytest.mark.asyncio
async def test_snapshot_create_leaves_the_registered_handle_alone(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-1")
    state.sandboxes["sbx-1"] = sandbox

    await fake.tools["snapshot_create"]("sbx-1")

    assert state.sandboxes["sbx-1"] is sandbox
    assert sandbox.closed is False
    assert _FakeManager.instances[-1].calls == [
        ("create_snapshot", "sbx-1", None, None)
    ]


@pytest.mark.asyncio
async def test_snapshot_get_list_and_delete(server) -> None:
    fake, _ = server

    info = await fake.tools["snapshot_get"]("snap-1")
    assert info.status.state == "Ready"

    page = await fake.tools["snapshot_list"]()
    assert [s.id for s in page.snapshot_infos] == ["snap-1"]
    listed_with = _FakeManager.instances[-1].calls[0][1]
    assert isinstance(listed_with, SnapshotFilter)

    response = await fake.tools["snapshot_delete"]("snap-1")
    assert response.status == "deleted"
    assert _FakeManager.instances[-1].calls == [("delete_snapshot", "snap-1")]
    assert all(manager.closed for manager in _FakeManager.instances)


@pytest.mark.asyncio
async def test_snapshot_list_passes_the_filter_through(server) -> None:
    fake, _ = server
    wanted = SnapshotFilter(sandbox_id="sbx-1", states=["Ready"], page_size=5)

    await fake.tools["snapshot_list"](filter=wanted)

    assert _FakeManager.instances[-1].calls == [("list_snapshots", wanted)]


@pytest.mark.asyncio
async def test_template_get_and_list(server) -> None:
    fake, _ = server

    info = await fake.tools["template_get"]("tpl-1")
    assert info.template_id == "tpl-1"
    assert info.status.phase == "Succeeded"

    wanted = TemplateFilter(metadata={"team": "ml"}, page_size=10)
    page = await fake.tools["template_list"](filter=wanted)
    assert [t.template_id for t in page.template_infos] == ["tpl-1"]
    assert _FakeManager.instances[-1].calls == [("list_templates", wanted)]

    await fake.tools["template_list"]()
    assert isinstance(_FakeManager.instances[-1].calls[0][1], TemplateFilter)
    assert all(manager.closed for manager in _FakeManager.instances)


@pytest.mark.asyncio
async def test_snapshot_sdk_error_is_reported_as_a_tool_error(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, _ = server

    async def _missing(self, snapshot_id) -> None:
        raise SandboxException(f"snapshot {snapshot_id} not found")

    monkeypatch.setattr(_FakeManager, "delete_snapshot", _missing)

    with pytest.raises(ToolError, match="snap-gone not found"):
        await fake.tools["snapshot_delete"]("snap-gone")

    assert _FakeManager.instances[-1].closed


@pytest.mark.asyncio
async def test_snapshot_create_timeout_warns_against_a_blind_retry(
    server, monkeypatch
) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxError, SandboxException

    fake, _ = server

    async def _timeout(self, sandbox_id, name=None, mode=None):
        raise SandboxException(
            "Request timed out", error=SandboxError(SandboxError.TIMEOUT, "Request timed out")
        )

    monkeypatch.setattr(_FakeManager, "create_snapshot", _timeout)

    with pytest.raises(ToolError, match="may still have been created") as raised:
        await fake.tools["snapshot_create"]("sbx-slow")

    assert "filter.sandbox_id='sbx-slow'" in str(raised.value)
    assert _FakeManager.instances[-1].closed


@pytest.mark.asyncio
async def test_snapshot_create_other_errors_are_unchanged(server, monkeypatch) -> None:
    from mcp.server.mcpserver.exceptions import ToolError
    from opensandbox.exceptions import SandboxException

    fake, _ = server

    async def _not_running(self, sandbox_id, name=None, mode=None):
        raise SandboxException("Snapshot can only be created from a Running sandbox.")

    monkeypatch.setattr(_FakeManager, "create_snapshot", _not_running)

    with pytest.raises(ToolError) as raised:
        await fake.tools["snapshot_create"]("sbx-paused")

    assert str(raised.value) == "Snapshot can only be created from a Running sandbox."
