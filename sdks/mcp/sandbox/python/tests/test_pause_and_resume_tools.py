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
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone

import anyio
import httpx
import pytest
from mcp import types
from mcp.client.session import ClientSession
from mcp.server.mcpserver.exceptions import ToolError
from mcp.shared.memory import create_client_server_memory_streams
from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxImageSpec, SandboxInfo, SandboxStatus

from opensandbox_mcp.server import create_server, register_tools

_FIXED_TS = datetime(2026, 4, 15, 12, 0, 0, tzinfo=timezone.utc)


def _info(
    sandbox_id: str,
    state: str = "Running",
    reason: str | None = None,
    message: str | None = None,
) -> SandboxInfo:
    return SandboxInfo(
        id=sandbox_id, status=SandboxStatus(state=state, reason=reason, message=message),
        entrypoint=["/bin/sh"], image=SandboxImageSpec(image="python:3.11"),
        created_at=_FIXED_TS, expires_at=_FIXED_TS + timedelta(minutes=10),
    )


class _FakeMCP:
    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func
        return decorator


class _SpyTransport(httpx.AsyncBaseTransport):
    def __init__(self, inner: httpx.AsyncBaseTransport) -> None:
        self._inner, self.closed = inner, False

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        return await self._inner.handle_async_request(request)

    async def aclose(self) -> None:
        self.closed = True


class _FakeFilesystem:
    def __init__(self) -> None:
        self.reads: list[str] = []
        self.writes: list[tuple[str, str]] = []

    async def read_file(self, path: str, **kwargs) -> str:
        self.reads.append(path)
        return "ok"

    async def write_file(self, path: str, data: str, **kwargs) -> None:
        self.writes.append((path, data))


class _FakeSandbox(Sandbox):
    def __init__(
        self, sandbox_id: str, connection_config: ConnectionConfig | None = None
    ) -> None:
        self.id = sandbox_id
        self._connection_config = connection_config or ConnectionConfig()
        self._filesystem_service = _FakeFilesystem()
        self.closed, self.close_count, self.paused = False, 0, False
        self.pause_error: Exception | None = None
        self.info_error: Exception | None = None
        self.info_gate: asyncio.Event | None = None
        self.info_entered: asyncio.Event | None = None
        self.info: SandboxInfo = _info(sandbox_id)

    @property
    def files(self) -> _FakeFilesystem:
        return self._filesystem_service

    async def pause(self) -> None:
        if self.pause_error is not None:
            raise self.pause_error
        self.paused = True

    async def get_info(self) -> SandboxInfo:
        if self.info_entered is not None:
            self.info_entered.set()
        if self.info_gate is not None:
            await self.info_gate.wait()
        if self.info_error is not None:
            raise self.info_error
        return self.info

    async def close(self) -> None:
        self.closed = True
        self.close_count += 1
        await self._connection_config.close_transport_if_owned()


class _FakeManager:
    instances: list[_FakeManager] = []
    pause_error: Exception | None = None
    info_sequence: list[SandboxInfo] = []

    def __init__(self, config: ConnectionConfig | None) -> None:
        self.config = config
        self.closed = False
        self.paused: list[str] = []
        _FakeManager.instances.append(self)

    @classmethod
    async def create(cls, connection_config: ConnectionConfig | None = None) -> _FakeManager:
        return cls(connection_config)

    async def pause_sandbox(self, sandbox_id: str) -> None:
        if _FakeManager.pause_error is not None:
            raise _FakeManager.pause_error
        self.paused.append(sandbox_id)

    async def get_sandbox_info(self, sandbox_id: str) -> SandboxInfo:
        if _FakeManager.info_sequence:
            if len(_FakeManager.info_sequence) > 1:
                return _FakeManager.info_sequence.pop(0)
            return _FakeManager.info_sequence[0]
        return _info(sandbox_id, state="Paused")

    async def close(self) -> None:
        self.closed = True
        if self.config is not None:
            await self.config.close_transport_if_owned()


def _patch_sandbox(monkeypatch: pytest.MonkeyPatch, *, connect=None, resume=None) -> None:
    attrs = {}
    if connect is not None:
        attrs["connect"] = staticmethod(connect)
    if resume is not None:
        attrs["resume"] = staticmethod(resume)
    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", type("_S", (), attrs))


@pytest.fixture()
def server(monkeypatch: pytest.MonkeyPatch):
    _FakeManager.instances = []
    _FakeManager.pause_error = None
    _FakeManager.info_sequence = []
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)
    fake = _FakeMCP()
    state = register_tools(
        fake, connection_config=ConnectionConfig().with_transport_if_missing()
    )
    return fake, state


@asynccontextmanager
async def _client_session(
    connection_config: ConnectionConfig | None = None,
) -> AsyncIterator[ClientSession]:
    mcp_server = create_server(connection_config=connection_config)
    async with create_client_server_memory_streams() as (client_streams, server_streams):
        async with anyio.create_task_group() as task_group:
            task_group.start_soon(
                mcp_server._lowlevel_server.run,
                server_streams[0],
                server_streams[1],
                mcp_server._lowlevel_server.create_initialization_options(),
            )
            async with ClientSession(*client_streams) as session:
                yield session
            task_group.cancel_scope.cancel()


async def test_sandbox_pause_cached_and_uncached_evict_without_closing_shared_transport(
    server,
) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    cached = _FakeSandbox("sbx-cached", connection_config=state.connection_config.model_copy())
    cached._connection_config._owns_transport = False
    await state.add(cached)

    res = await fake.tools["sandbox_pause"]("sbx-cached")
    assert (res.status, cached.paused, cached.closed) == ("pause_accepted", True, True)
    assert "sbx-cached" not in state.sandboxes
    assert _FakeManager.instances == [] and spy.closed is False

    res2 = await fake.tools["sandbox_pause"]("sbx-uncached")
    assert res2.status == "pause_accepted"
    assert len(_FakeManager.instances) == 1
    assert _FakeManager.instances[0].paused == ["sbx-uncached"]
    assert _FakeManager.instances[0].closed is True and spy.closed is False


@pytest.mark.parametrize("status_code", [400, 401, 403, 501])
async def test_sandbox_pause_non_mutating_errors_preserve_cached_sandbox(
    server, status_code: int
) -> None:
    fake, state = server
    cached = _FakeSandbox(f"sbx-{status_code}")
    cached.pause_error = SandboxApiException("pause rejected", status_code=status_code)
    await state.add(cached)

    with pytest.raises(ToolError, match="pause rejected"):
        await fake.tools["sandbox_pause"](cached.id)

    assert cached.closed is False and state.sandboxes.get(cached.id) is cached
    assert cached.id not in state.sandboxes.controller.pause_pending_ids


@pytest.mark.parametrize(
    ("conflict_message", "wait_flag"),
    [
        ("Cannot pause: operation in progress (phase=Pausing)", False),
        ("Sandbox is already paused", True),
        ("Sandbox is not in a running state.", False),
    ],
)
async def test_sandbox_pause_conflict_409_evicts_cached_and_retires_connects(
    server, monkeypatch: pytest.MonkeyPatch, conflict_message: str, wait_flag: bool
) -> None:
    fake, state = server
    cached = _FakeSandbox("sbx-409")
    cached.pause_error = SandboxApiException(conflict_message, status_code=409)
    await state.add(cached)

    entered, release = asyncio.Event(), asyncio.Event()
    late = _FakeSandbox("sbx-409")

    async def _connect(*args, **kwargs):
        entered.set()
        await release.wait()
        return late

    _patch_sandbox(monkeypatch, connect=_connect)
    explicit_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-409"))
    await asyncio.wait_for(entered.wait(), timeout=1)

    with pytest.raises(ToolError, match=conflict_message[:20]):
        await fake.tools["sandbox_pause"]("sbx-409", wait=wait_flag)

    assert cached.closed is True and "sbx-409" not in state.sandboxes
    assert "sbx-409" not in state.sandboxes.controller.pausing_ids
    assert "sbx-409" in state.sandboxes.controller.pause_pending_ids

    release.set()
    with pytest.raises(ToolError, match="pause/resume transition"):
        await asyncio.wait_for(explicit_task, timeout=1)
    assert late.closed is True

    _FakeManager.info_sequence = [_info("sbx-409", state="Pausing")]
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"]("sbx-409")


async def test_sandbox_pause_uncached_404_500_and_cancel_cleanup(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    _FakeManager.pause_error = SandboxApiException("sandbox not found", status_code=404)
    with pytest.raises(ToolError, match="sandbox not found"):
        await fake.tools["sandbox_pause"]("sbx-missing")
    assert _FakeManager.instances[0].closed is True
    assert "sbx-missing" not in state.sandboxes.controller.pause_pending_ids

    _FakeManager.pause_error = None
    cached_500 = _FakeSandbox("sbx-500")
    cached_500.pause_error = SandboxApiException("sidecar error", status_code=500)
    await state.add(cached_500)
    with pytest.raises(ToolError, match="sidecar error"):
        await fake.tools["sandbox_pause"]("sbx-500")
    assert cached_500.closed is True and "sbx-500" not in state.sandboxes
    assert "sbx-500" in state.sandboxes.controller.pause_pending_ids

    reconnected_500 = _FakeSandbox("sbx-500")
    _patch_sandbox(monkeypatch, connect=lambda *a, **k: asyncio.sleep(0, reconnected_500))
    _FakeManager.info_sequence = [
        _info("sbx-500", state="Pausing"),
        _info("sbx-500", state="Running"),
    ]
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"]("sbx-500")
    assert (await fake.tools["sandbox_connect"]("sbx-500")).sandbox_id == "sbx-500"
    assert "sbx-500" not in state.sandboxes.controller.pause_pending_ids

    entered, gate = asyncio.Event(), asyncio.Event()

    class _SlowPause(_FakeSandbox):
        async def pause(self) -> None:
            entered.set()
            await gate.wait()

    cached_cancel = _SlowPause("sbx-cancel-pause")
    await state.add(cached_cancel)
    task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-cancel-pause"))
    await asyncio.wait_for(entered.wait(), timeout=1)

    # Codex P1: pause fence is already active while the pause request is in flight.
    assert "sbx-cancel-pause" in state.sandboxes.controller.pausing_ids
    assert state.sandboxes.get("sbx-cancel-pause") is None
    for call in (
        lambda: fake.tools["file_read"]("sbx-cancel-pause", "/a", connect_if_missing=False),
        lambda: fake.tools["file_write"]("sbx-cancel-pause", "/a", "x", connect_if_missing=True),
        lambda: fake.tools["sandbox_connect"]("sbx-cancel-pause"),
    ):
        with pytest.raises(ToolError, match="currently pausing"):
            await call()
    assert cached_cancel.files.reads == []

    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert cached_cancel.closed is True and "sbx-cancel-pause" not in state.sandboxes
    assert "sbx-cancel-pause" in state.sandboxes.controller.pause_pending_ids


async def test_sandbox_pause_wait_false_fences_post_accept_and_inflight_connects(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Codex P1: wait=False installs a transition marker until Paused/resume or failure."""
    fake, state = server
    entered, release = asyncio.Event(), asyncio.Event()
    late_inflight, reconnected = _FakeSandbox("sbx-async"), _FakeSandbox("sbx-async")
    connect_calls = 0

    async def _connect(*args, **kwargs):
        nonlocal connect_calls
        connect_calls += 1
        if connect_calls == 1:
            entered.set()
            await release.wait()
            return late_inflight
        return reconnected

    _patch_sandbox(monkeypatch, connect=_connect)
    write_task = asyncio.create_task(
        fake.tools["file_write"]("sbx-async", "/race.txt", "x", connect_if_missing=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    res = await fake.tools["sandbox_pause"]("sbx-async", wait=False)
    assert res.status == "pause_accepted"
    assert "sbx-async" in state.sandboxes.controller.pause_pending_ids

    release.set()
    with pytest.raises(ToolError, match="currently pausing"):
        await asyncio.wait_for(write_task, timeout=1)
    assert late_inflight.files.writes == [] and late_inflight.closed is True

    _FakeManager.info_sequence = [
        _info("sbx-async", state="Running", reason="RUNNING"),
        _info("sbx-async", state="Pausing", reason="PAUSING"),
        _info("sbx-async", state="Paused", reason="PAUSED"),
    ]
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["file_write"]("sbx-async", "/a.txt", "x", connect_if_missing=True)
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"]("sbx-async")
    with pytest.raises(ToolError, match="is paused; call sandbox_resume"):
        await fake.tools["file_read"]("sbx-async", "/a", connect_if_missing=True)
    assert connect_calls == 1

    # External Resuming remains fenced until settled Running is observed.
    _FakeManager.info_sequence = [
        _info("sbx-async", state="Resuming", reason="RESUMING"),
        _info("sbx-async", state="Running", reason="RUNNING"),
    ]
    with pytest.raises(ToolError, match="currently resuming"):
        await fake.tools["sandbox_connect"]("sbx-async", skip_health_check=True)
    assert "sbx-async" in state.sandboxes.controller.pause_pending_ids
    assert (await fake.tools["file_read"]("sbx-async", "/a", connect_if_missing=True)).content == "ok"
    assert state.sandboxes["sbx-async"] is reconnected

    # PAUSE_FAILED rollback also clears the wait=False transition fence.
    await fake.tools["sandbox_pause"]("sbx-async", wait=False)
    _FakeManager.info_sequence = [
        _info("sbx-async", state="Running", reason="PAUSE_FAILED", message="commit failed")
    ]
    assert (await fake.tools["sandbox_connect"]("sbx-async")).sandbox_id == "sbx-async"
    assert "sbx-async" not in state.sandboxes.controller.pause_pending_ids


async def test_rejected_resume_preserves_strict_pause_fence(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    controller = state.sandboxes.controller
    _patch_sandbox(monkeypatch, connect=lambda sid, **k: asyncio.sleep(0, _FakeSandbox(sid)))
    await fake.tools["sandbox_pause"]("sbx-strict", wait=False)
    assert "sbx-strict" in controller.pause_pending_ids

    async def _err(code: int, *args, **kwargs):
        raise SandboxApiException("rejected", status_code=code)

    _patch_sandbox(monkeypatch, resume=lambda *a, **k: _err(409))
    with pytest.raises(ToolError):
        await fake.tools["sandbox_resume"]("sbx-strict")
    assert "sbx-strict" in controller.pause_pending_ids
    assert "sbx-strict" not in controller.pause_saw_non_running

    _FakeManager.info_sequence = [_info("sbx-strict", state="Running")]
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"]("sbx-strict")
    assert "sbx-strict" in controller.pause_pending_ids

    # A non-409 failure (resume may have been accepted) falls back to settled-running.
    _patch_sandbox(monkeypatch, resume=lambda *a, **k: _err(504))
    with pytest.raises(ToolError):
        await fake.tools["sandbox_resume"]("sbx-strict")
    assert "sbx-strict" in controller.pause_saw_non_running


@pytest.mark.parametrize("transitional_states", [("Paused", "Resuming"), ("Pending",)])
async def test_resume_polls_transitional_states_until_running(
    server, monkeypatch: pytest.MonkeyPatch, transitional_states: tuple[str, ...]
) -> None:
    fake, state = server
    seqs = [_info("sbx-poll", status) for status in (*transitional_states, "Running")]

    async def _resume(sandbox_id: str, connection_config=None, **kwargs):
        sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)

        async def _get_info():
            return seqs.pop(0) if len(seqs) > 1 else seqs[0]

        sbx.get_info = _get_info  # type: ignore[method-assign]
        return sbx

    _patch_sandbox(monkeypatch, resume=_resume)
    res = await fake.tools["sandbox_resume"](
        "sbx-poll", skip_health_check=True, resume_timeout_seconds=2, health_check_polling_interval_ms=10
    )
    assert res.info.status.state == "Running"
    assert res.sandbox_id == "sbx-poll" and "sbx-poll" in state.sandboxes
    assert "sbx-poll" not in state.sandboxes.controller.pause_pending_ids


@pytest.mark.parametrize(
    ("sequence", "timeout_s", "expected_status", "err_match"),
    [
        ([("Running", "RUNNING", "r"), ("Running", "RUNNING", "r"), ("Pausing", "PAUSING", "p"), ("Paused", "PAUSED", "p")], 5.0, "paused", None),
        ([("Running", "PAUSE_FAILED", "registry push denied")], 300.0, None, "PAUSE_FAILED.*registry push denied"),
        ([("Running", "RUNNING", "running"), ("Running", "PAUSE_FAILED", "commit failed")], 300.0, None, "PAUSE_FAILED.*commit failed"),
        ([("Running", "RUNNING", "r"), ("Pausing", "PAUSING", "p"), ("Running", "RUNNING", "r")], 300.0, None, "state returned to Running"),
        ([("Failed", "PodFailed", "crashed")], 300.0, None, "failed to pause.*state=Failed"),
        ([("Running", "RUNNING", "running")], 0.03, None, "Timed out after 0.03s"),
    ],
)
async def test_sandbox_pause_wait_true_transitions_k8s_pause_failed_and_timeouts(
    server, sequence: list[tuple[str, str, str]], timeout_s: float, expected_status: str | None, err_match: str | None
) -> None:
    fake, _ = server
    _FakeManager.info_sequence = [_info("sbx-w", state=s, reason=r, message=m) for s, r, m in sequence]
    call = fake.tools["sandbox_pause"]("sbx-w", wait=True, timeout_seconds=timeout_s, poll_interval_ms=5)
    if expected_status is not None:
        res = await asyncio.wait_for(call, timeout=2)
        assert res.status == expected_status and all(m.closed for m in _FakeManager.instances)
    else:
        assert err_match is not None
        with pytest.raises(ToolError, match=err_match):
            await asyncio.wait_for(call, timeout=1)


async def test_sandbox_pause_wait_true_fences_connects_and_enforces_status_deadlines(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    poll_entered, allow_paused = asyncio.Event(), asyncio.Event()
    pre_entered, pre_release = asyncio.Event(), asyncio.Event()

    class _PollingManager(_FakeManager):
        polls = 0

        async def get_sandbox_info(self, sandbox_id: str) -> SandboxInfo:
            _PollingManager.polls += 1
            if sandbox_id.startswith("sbx-hang"):
                if sandbox_id == "sbx-hang-2" and _PollingManager.polls == 1:
                    return _info(sandbox_id, state="Pausing")
                await asyncio.sleep(30)
            if _PollingManager.polls == 1:
                poll_entered.set()
                await allow_paused.wait()
                return _info(sandbox_id, state="Pausing")
            return _info(sandbox_id, state="Paused")

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _PollingManager)
    pre_late, resumed_after = _FakeSandbox("sbx-poll"), _FakeSandbox("sbx-poll")
    connect_calls = 0

    async def _connect(*args, **kwargs):
        nonlocal connect_calls
        connect_calls += 1
        if connect_calls == 1:
            pre_entered.set()
            await pre_release.wait()
            return pre_late
        raise AssertionError("connect must not run while pausing_ids is active")

    _patch_sandbox(monkeypatch, connect=_connect, resume=lambda *a, **k: asyncio.sleep(0, resumed_after))
    pre_task = asyncio.create_task(
        fake.tools["file_write"]("sbx-poll", "/x.txt", "stale", connect_if_missing=True)
    )
    await asyncio.wait_for(pre_entered.wait(), timeout=1)

    pause_task = asyncio.create_task(
        fake.tools["sandbox_pause"]("sbx-poll", wait=True, timeout_seconds=5, poll_interval_ms=5)
    )
    await asyncio.wait_for(poll_entered.wait(), timeout=1)

    for call in (
        lambda: fake.tools["sandbox_connect"]("sbx-poll"),
        lambda: fake.tools["file_write"]("sbx-poll", "/y.txt", "s", connect_if_missing=True),
        lambda: fake.tools["file_read"]("sbx-poll", "/y.txt", connect_if_missing=False),
    ):
        with pytest.raises(ToolError, match="currently pausing"):
            await call()
    assert connect_calls == 1

    pre_release.set()
    with pytest.raises(ToolError, match="currently pausing"):
        await asyncio.wait_for(pre_task, timeout=1)
    assert pre_late.files.writes == [] and pre_late.closed is True

    allow_paused.set()
    assert (await asyncio.wait_for(pause_task, timeout=1)).status == "paused"
    await fake.tools["sandbox_resume"]("sbx-poll")
    assert state.sandboxes.get("sbx-poll") is resumed_after

    for sbx_id, expected_last in [("sbx-hang-1", "unknown"), ("sbx-hang-2", "Pausing")]:
        _PollingManager.polls = 0
        with pytest.raises(ToolError, match=rf"Timed out after 0\.05s.*{sbx_id}.*last state={expected_last}"):
            await asyncio.wait_for(
                fake.tools["sandbox_pause"](sbx_id, wait=True, timeout_seconds=0.05, poll_interval_ms=5),
                timeout=1,
            )
        assert sbx_id not in state.sandboxes.controller.pausing_ids


async def test_sandbox_pause_wait_true_releases_fence_when_pre_poll_close_cancelled_or_fails(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    close_entered, close_release = asyncio.Event(), asyncio.Event()

    class _SlowClose(_FakeSandbox):
        async def close(self) -> None:
            close_entered.set()
            await close_release.wait()
            await super().close()

    await state.add(_SlowClose("sbx-fc"))
    pause_task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-fc", wait=True))
    await asyncio.wait_for(close_entered.wait(), timeout=1)
    assert "sbx-fc" in state.sandboxes.controller.pausing_ids

    pause_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(pause_task, timeout=1)
    assert "sbx-fc" not in state.sandboxes.controller.pausing_ids
    close_release.set()
    await asyncio.sleep(0)

    resumed = _FakeSandbox("sbx-fc")
    _patch_sandbox(monkeypatch, resume=lambda *a, **k: asyncio.sleep(0, resumed))
    await fake.tools["sandbox_resume"]("sbx-fc")
    assert await state.get("sbx-fc") is resumed

    class _FailClose(_FakeSandbox):
        async def close(self) -> None:
            raise RuntimeError("close transport failure")

    await state.add(_FailClose("sbx-fe"))
    with pytest.raises(RuntimeError, match="close transport failure"):
        await fake.tools["sandbox_pause"]("sbx-fe", wait=True)
    assert "sbx-fe" not in state.sandboxes.controller.pausing_ids


async def test_sandbox_resume_hides_stale_cached_client_throughout_resume_and_registers_fresh(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Codex P2: stale cached client must be hidden/evicted before awaiting Sandbox.resume."""
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    stale_cached = _FakeSandbox("sbx-res")
    await state.add(stale_cached)
    entered, release = asyncio.Event(), asyncio.Event()
    resume_calls: list[dict[str, object]] = []
    resumed_holder: list[_FakeSandbox] = []

    async def _resume(
        sandbox_id: str,
        connection_config: ConnectionConfig | None = None,
        resume_timeout: timedelta = timedelta(seconds=30),
        health_check_polling_interval: timedelta = timedelta(milliseconds=200),
        skip_health_check: bool = False,
    ) -> _FakeSandbox:
        resume_calls.append(
            {
                "sandbox_id": sandbox_id,
                "resume_timeout": resume_timeout,
                "polling_interval": health_check_polling_interval,
                "skip_health_check": skip_health_check,
                "owns_transport": connection_config._owns_transport if connection_config else None,
            }
        )
        entered.set()
        await release.wait()
        sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)
        resumed_holder.append(sbx)
        return sbx

    async def _fail_connect(*args, **kwargs):
        raise AssertionError("connect must not run during sandbox_resume")

    _patch_sandbox(monkeypatch, connect=_fail_connect, resume=_resume)
    resume_task = asyncio.create_task(
        fake.tools["sandbox_resume"](
            "sbx-res",
            resume_timeout_seconds=45.5,
            health_check_polling_interval_ms=150,
            skip_health_check=True,
        )
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    assert stale_cached.closed is True and state.sandboxes.get("sbx-res") is None
    assert "sbx-res" in state.sandboxes.controller.resuming_ids

    for call in (
        lambda: fake.tools["file_read"]("sbx-res", "/app.py", connect_if_missing=False),
        lambda: fake.tools["file_write"]("sbx-res", "/app.py", "d", connect_if_missing=True),
        lambda: fake.tools["sandbox_connect"]("sbx-res"),
    ):
        with pytest.raises(ToolError, match="currently resuming"):
            await call()
    assert stale_cached.files.reads == []

    release.set()
    response = await asyncio.wait_for(resume_task, timeout=1)
    assert response.sandbox_id == "sbx-res" and stale_cached.close_count == 1
    assert state.sandboxes["sbx-res"] is resumed_holder[0]
    assert "sbx-res" not in state.sandboxes.controller.resuming_ids
    assert spy.closed is False and resume_calls[0]["owns_transport"] is False


@pytest.mark.parametrize(
    ("tool_name", "kwargs", "match"),
    [
        ("sandbox_pause", {"sandbox_id": ""}, "sandbox_id must be a non-blank string"),
        ("sandbox_pause", {"sandbox_id": "sbx-1", "wait": "yes"}, "wait must be a boolean"),
        ("sandbox_pause", {"sandbox_id": "sbx-1", "timeout_seconds": 0}, "positive finite"),
        ("sandbox_pause", {"sandbox_id": "sbx-1", "poll_interval_ms": -1}, "positive finite"),
        ("sandbox_resume", {"sandbox_id": "   "}, "sandbox_id must be a non-blank string"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "skip_health_check": "no"}, "boolean"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "resume_timeout_seconds": float("nan")}, "positive finite"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "resume_timeout_seconds": True}, "positive finite"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "resume_timeout_seconds": 1e20}, "out of supported range"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "resume_timeout_seconds": 1e-12}, "too small"),
        ("sandbox_resume", {"sandbox_id": "sbx-1", "health_check_polling_interval_ms": 0}, "positive finite"),
    ],
)
async def test_pause_and_resume_input_validation(
    server, tool_name: str, kwargs: dict[str, object], match: str
) -> None:
    fake, _ = server
    call_kwargs = dict(kwargs)
    sandbox_id = str(call_kwargs.pop("sandbox_id"))
    with pytest.raises(ToolError, match=match):
        await fake.tools[tool_name](sandbox_id, **call_kwargs)


async def test_sandbox_resume_error_cancellation_and_paused_info_cleanup(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    stale1 = _FakeSandbox("sbx-r-err")
    await state.add(stale1)

    async def _err_resume(*args, **kwargs):
        raise SandboxApiException("readiness timed out", status_code=504)

    _patch_sandbox(monkeypatch, resume=_err_resume)
    with pytest.raises(ToolError, match="readiness timed out"):
        await fake.tools["sandbox_resume"]("sbx-r-err")
    assert stale1.closed is True and "sbx-r-err" not in state.sandboxes
    assert "sbx-r-err" not in state.sandboxes.controller.resuming_ids
    assert "sbx-r-err" in state.sandboxes.controller.pause_pending_ids

    holder: list[_FakeSandbox] = []
    mode = "error"
    info_entered, info_gate = asyncio.Event(), asyncio.Event()

    async def _mode_resume(sandbox_id: str, connection_config=None, **kwargs):
        sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)
        if mode == "error":
            sbx.info_error = SandboxApiException("cp down", status_code=503)
        elif mode == "paused":
            sbx.info = _info(sandbox_id, state="Paused")
        elif mode == "resuming":
            sbx.info = _info(sandbox_id, state="Resuming")
        elif mode == "running":
            sbx.info = _info(sandbox_id, state="Running")
        else:
            sbx.info_entered, sbx.info_gate = info_entered, info_gate
        holder.append(sbx)
        return sbx

    _patch_sandbox(
        monkeypatch,
        connect=lambda sid, **k: asyncio.sleep(0, _FakeSandbox(sid)),
        resume=_mode_resume,
    )
    with pytest.raises(ToolError, match="cp down"):
        await fake.tools["sandbox_resume"]("sbx-info-err")
    assert holder[-1].closed is True and "sbx-info-err" not in state.sandboxes
    assert "sbx-info-err" in state.sandboxes.controller.pause_pending_ids

    mode = "paused"
    with pytest.raises(ToolError, match="Paused"):
        await fake.tools["sandbox_resume"](
            "sbx-still-paused", resume_timeout_seconds=0.05, health_check_polling_interval_ms=10
        )
    assert holder[-1].closed is True and "sbx-still-paused" not in state.sandboxes
    assert "sbx-still-paused" in state.sandboxes.controller.pause_pending_ids

    mode = "resuming"
    with pytest.raises(ToolError, match="did not reach Running"):
        await fake.tools["sandbox_resume"](
            "sbx-still-resuming", resume_timeout_seconds=0.05, health_check_polling_interval_ms=10
        )
    assert holder[-1].closed is True and "sbx-still-resuming" in state.sandboxes.controller.pause_pending_ids

    mode = "cancel"
    cancel_task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-cancel"))
    await asyncio.wait_for(info_entered.wait(), timeout=1)
    cancel_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await cancel_task
    assert holder[-1].closed is True and "sbx-cancel" not in state.sandboxes
    assert "sbx-cancel" not in state.sandboxes.controller.resuming_ids
    assert "sbx-cancel" in state.sandboxes.controller.pause_pending_ids

    # Connects remain fenced while Resuming/Paused, while sandbox_resume retry is allowed.
    _FakeManager.info_sequence = [
        _info("sbx-cancel", state="Resuming"),
        _info("sbx-cancel", state="Paused"),
        _info("sbx-cancel", state="Running"),
    ]
    with pytest.raises(ToolError, match="currently resuming"):
        await fake.tools["sandbox_connect"]("sbx-cancel", skip_health_check=True)
    with pytest.raises(ToolError, match="is paused; call sandbox_resume"):
        await fake.tools["file_read"]("sbx-cancel", "/a", connect_if_missing=True)
    assert (await fake.tools["sandbox_connect"]("sbx-cancel")).sandbox_id == "sbx-cancel"
    assert "sbx-cancel" not in state.sandboxes.controller.pause_pending_ids

    mode = "running"
    assert (await fake.tools["sandbox_resume"]("sbx-still-paused")).sandbox_id == "sbx-still-paused"
    assert "sbx-still-paused" not in state.sandboxes.controller.pause_pending_ids


async def test_pause_resume_serialization_and_late_connect_retirement(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    pause_entered, pause_release = asyncio.Event(), asyncio.Event()
    events: list[str] = []

    class _SlowPauseManager(_FakeManager):
        async def pause_sandbox(self, sandbox_id: str) -> None:
            events.append("pause_start")
            pause_entered.set()
            await pause_release.wait()
            events.append("pause_end")

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _SlowPauseManager)
    resumed_order = _FakeSandbox("sbx-order")

    async def _order_resume(*args, **kwargs):
        events.append("resume")
        return resumed_order

    _patch_sandbox(monkeypatch, resume=_order_resume)
    p_task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-order"))
    await asyncio.wait_for(pause_entered.wait(), timeout=1)
    r_task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-order"))
    await asyncio.sleep(0)
    assert not r_task.done()
    pause_release.set()
    await asyncio.wait_for(asyncio.gather(p_task, r_task), timeout=1)
    assert events == ["pause_start", "pause_end", "resume"]
    assert state.sandboxes.get("sbx-order") is resumed_order

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)
    auto_entered, exp_entered, release_late = asyncio.Event(), asyncio.Event(), asyncio.Event()
    late_auto, late_exp, resumed_fresh = (
        _FakeSandbox("sbx-late"),
        _FakeSandbox("sbx-late"),
        _FakeSandbox("sbx-late"),
    )
    calls = 0

    async def _race_connect(*args, **kwargs):
        nonlocal calls
        calls += 1
        idx = calls
        (auto_entered if idx == 1 else exp_entered).set()
        await release_late.wait()
        return late_auto if idx == 1 else late_exp

    _patch_sandbox(
        monkeypatch,
        connect=_race_connect,
        resume=lambda *a, **k: asyncio.sleep(0, resumed_fresh),
    )
    auto_task = asyncio.create_task(
        fake.tools["file_read"]("sbx-late", "/a", connect_if_missing=True)
    )
    await asyncio.wait_for(auto_entered.wait(), timeout=1)
    exp_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-late"))
    await asyncio.wait_for(exp_entered.wait(), timeout=1)

    await fake.tools["sandbox_pause"]("sbx-late")
    await fake.tools["sandbox_resume"]("sbx-late")
    assert state.sandboxes.get("sbx-late") is resumed_fresh

    release_late.set()
    for t in (auto_task, exp_task):
        with pytest.raises(ToolError, match="pause/resume transition"):
            await asyncio.wait_for(t, timeout=1)

    assert state.sandboxes.get("sbx-late") is resumed_fresh and resumed_fresh.closed is False
    assert late_auto.closed is True and late_auto.files.reads == [] and late_exp.closed is True


async def test_pause_and_resume_protocol_round_trip(monkeypatch: pytest.MonkeyPatch) -> None:
    _FakeManager.instances, _FakeManager.pause_error, _FakeManager.info_sequence = [], None, []
    resumed_sbx = _FakeSandbox("sbx-proto")
    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _FakeManager)
    _patch_sandbox(monkeypatch, resume=lambda *a, **k: asyncio.sleep(0, resumed_sbx))

    async with _client_session() as session:
        await session.initialize()
        pause_res = await session.call_tool("sandbox_pause", {"sandbox_id": "sbx-proto"})
        resume_res = await session.call_tool(
            "sandbox_resume", {"sandbox_id": "sbx-proto", "skip_health_check": True}
        )

    assert isinstance(pause_res, types.CallToolResult) and pause_res.is_error is False
    assert pause_res.structured_content == {"status": "pause_accepted"}
    assert isinstance(resume_res, types.CallToolResult) and resume_res.is_error is False
    assert resume_res.structured_content is not None
    assert resume_res.structured_content["sandbox_id"] == "sbx-proto"


@pytest.mark.parametrize("first_is_get_info", [False, True])
async def test_concurrent_probes_and_get_info_cannot_clear_pause_fence_out_of_order(
    server, monkeypatch: pytest.MonkeyPatch, first_is_get_info: bool
) -> None:
    fake, state = server
    sid = "sbx-race"
    state.sandboxes.controller.mark_pause_pending(sid)
    entered, gate, started = asyncio.Event(), asyncio.Event(), []
    infos = [_info(sid, state="Running"), _info(sid, state="Pausing"), _info(sid, state="Pausing")]

    async def _get(self, sandbox_id: str) -> SandboxInfo:
        idx = len(started)
        started.append(idx)
        if idx == 0:
            entered.set()
            await gate.wait()  # earlier Running fetch responds late
        return infos[idx]

    monkeypatch.setattr(_FakeManager, "get_sandbox_info", _get)
    first = asyncio.create_task(
        fake.tools["sandbox_get_info"](sid)
        if first_is_get_info
        else fake.tools["sandbox_connect"](sid, skip_health_check=True)
    )
    await asyncio.wait_for(entered.wait(), timeout=1)
    second = asyncio.create_task(fake.tools["sandbox_connect"](sid, skip_health_check=True))
    await asyncio.sleep(0.01)
    assert started == [0]  # second probe is serialized behind the first
    gate.set()
    if first_is_get_info:
        assert (await asyncio.wait_for(first, timeout=1)).status.state == "Running"
    else:
        with pytest.raises(ToolError, match="currently pausing"):
            await asyncio.wait_for(first, timeout=1)
    for call in (lambda: asyncio.wait_for(second, timeout=1), lambda: fake.tools["sandbox_connect"](sid, skip_health_check=True)):
        with pytest.raises(ToolError, match="currently pausing"):
            await call()
    assert sid in state.sandboxes.controller.pause_pending_ids


async def test_resume_deadline_cancels_slow_sdk_resume(server, monkeypatch: pytest.MonkeyPatch) -> None:
    fake, state = server
    sid = "sbx-slow-resume"
    cancelled = asyncio.Event()

    async def _slow_resume(*args, **kwargs):
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            cancelled.set()
            raise

    _patch_sandbox(monkeypatch, resume=_slow_resume)
    with pytest.raises(ToolError, match="did not reach Running"):
        await asyncio.wait_for(fake.tools["sandbox_resume"](sid, resume_timeout_seconds=0.05), timeout=1)
    assert cancelled.is_set()
    assert sid not in state.sandboxes.controller.resuming_ids


async def test_resume_shares_single_deadline_and_bounds_slow_get_info(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    holder: list[_FakeSandbox] = []

    async def _slow_resume(sandbox_id: str, connection_config=None, **kwargs):
        await asyncio.sleep(0.03)
        sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)

        async def _slow_info() -> SandboxInfo:
            await asyncio.sleep(0.5)
            return _info(sandbox_id, state="Running")

        sbx.get_info = _slow_info  # type: ignore[method-assign]
        holder.append(sbx)
        return sbx

    _patch_sandbox(monkeypatch, resume=_slow_resume)
    start = asyncio.get_running_loop().time()
    with pytest.raises(ToolError, match="did not reach Running"):
        await fake.tools["sandbox_resume"]("sbx-slow-info", resume_timeout_seconds=0.06, skip_health_check=True)
    assert asyncio.get_running_loop().time() - start < 0.25 and holder[-1].closed is True
    assert "sbx-slow-info" not in state.sandboxes and "sbx-slow-info" not in state.sandboxes.controller.resuming_ids
    assert "sbx-slow-info" in state.sandboxes.controller.pause_pending_ids


async def test_inflight_pause_failed_probe_cannot_clear_retry_strict_pause_marker(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    sid, ctrl = "sbx-retry-epoch", state.sandboxes.controller
    ctrl.mark_pause_pending(sid)
    entered, gate, calls = asyncio.Event(), asyncio.Event(), []
    infos = [_info(sid, state="Running", reason="PAUSE_FAILED"), _info(sid, state="Running", reason="RUNNING")]

    async def _get(self, sandbox_id: str) -> SandboxInfo:
        idx = len(calls)
        calls.append(idx)
        if idx == 0:
            entered.set()
            await gate.wait()
        return infos[idx]

    monkeypatch.setattr(_FakeManager, "get_sandbox_info", _get)
    stale_get = asyncio.create_task(fake.tools["sandbox_get_info"](sid))
    await asyncio.wait_for(entered.wait(), timeout=1)
    assert (await fake.tools["sandbox_pause"](sid, wait=False)).status == "pause_accepted"
    gate.set()
    assert (await asyncio.wait_for(stale_get, timeout=1)).status.reason == "PAUSE_FAILED"
    assert sid in ctrl.pause_pending_ids and sid not in ctrl.pause_saw_non_running
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"](sid, skip_health_check=True)
    assert sid not in state.sandboxes and sid in ctrl.pause_pending_ids
