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
from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo
from opensandbox.models.sandboxes import (
    SandboxImageSpec,
    SandboxInfo,
    SandboxStatus,
)

from opensandbox_mcp.server import (
    MAX_DIRECTORY_LIST_DEPTH,
    MAX_FILE_INFO_PATHS,
    create_server,
    register_tools,
)

_FIXED_TS = datetime(2026, 4, 15, 12, 0, 0, tzinfo=timezone.utc)


def _make_entry(
    path: str,
    *,
    entry_type: str = "file",
    size: int = 42,
    mode: int = 644,
    owner: str = "root",
    group: str = "root",
) -> EntryInfo:
    return EntryInfo(
        path=path,
        type=entry_type,
        mode=mode,
        owner=owner,
        group=group,
        size=size,
        modified_at=_FIXED_TS,
        created_at=_FIXED_TS,
    )


def _make_sandbox_info(sandbox_id: str, state: str = "Running") -> SandboxInfo:
    return SandboxInfo(
        id=sandbox_id,
        status=SandboxStatus(state=state),
        entrypoint=["/bin/sh"],
        image=SandboxImageSpec(image="python:3.11"),
        created_at=_FIXED_TS,
        expires_at=_FIXED_TS + timedelta(minutes=10),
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
        self._inner = inner
        self.closed = False

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        return await self._inner.handle_async_request(request)

    async def aclose(self) -> None:
        self.closed = True


class _FakeFilesystem:
    def __init__(self) -> None:
        self.list_calls: list[DirectoryListEntry] = []
        self.info_calls: list[list[str]] = []
        self.entries: list[EntryInfo] = []
        self.info_map: dict[str, EntryInfo] = {}
        self.error: Exception | None = None

    async def list_directory(self, entry: DirectoryListEntry) -> list[EntryInfo]:
        self.list_calls.append(entry)
        if self.error is not None:
            raise self.error
        return list(self.entries)

    async def get_file_info(self, paths: list[str]) -> dict[str, EntryInfo]:
        self.info_calls.append(list(paths))
        if self.error is not None:
            raise self.error
        return {p: self.info_map[p] for p in paths if p in self.info_map}


class _FakeSandbox(Sandbox):
    def __init__(self, sandbox_id: str, connection_config: ConnectionConfig | None = None) -> None:
        self.id = sandbox_id
        self._connection_config = connection_config or ConnectionConfig()
        self._filesystem_service = _FakeFilesystem()
        self.closed = False
        self.paused = False
        self.pause_error: Exception | None = None
        self.info_error: Exception | None = None
        self.info_gate: asyncio.Event | None = None
        self.info_entered: asyncio.Event | None = None
        self.info: SandboxInfo = _make_sandbox_info(sandbox_id)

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
        return _make_sandbox_info(sandbox_id, state="Paused")

    async def close(self) -> None:
        self.closed = True
        if self.config is not None:
            await self.config.close_transport_if_owned()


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
    async with create_client_server_memory_streams() as (
        client_streams,
        server_streams,
    ):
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


# ---------------------------------------------------------------------------
# file_list_directory tests
# ---------------------------------------------------------------------------


async def test_file_list_directory_returns_entries_and_forwards_depth(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-ls")
    sandbox.files.entries = [
        _make_entry("/workspace/app.py", entry_type="file", size=128, mode=644),
        _make_entry("/workspace/src", entry_type="directory", size=0, mode=755),
    ]
    await state.add(sandbox)

    entries = await fake.tools["file_list_directory"]("sbx-ls", "/workspace")
    assert len(entries) == 2
    assert entries[0].path == "/workspace/app.py"
    assert entries[0].entry_type == "file"
    assert entries[0].size == 128
    assert entries[1].path == "/workspace/src"
    assert entries[1].entry_type == "directory"
    assert sandbox.files.list_calls == [DirectoryListEntry(path="/workspace", depth=None)]

    await fake.tools["file_list_directory"]("sbx-ls", "/workspace", depth=2)
    assert sandbox.files.list_calls[-1] == DirectoryListEntry(path="/workspace", depth=2)


async def test_file_list_directory_empty_directory(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-empty")
    await state.add(sandbox)

    entries = await fake.tools["file_list_directory"]("sbx-empty", "/empty")
    assert entries == []


async def test_file_list_directory_connect_if_missing_auto_connects(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    connected: list[str] = []
    remote_sandbox = _FakeSandbox("sbx-auto")
    remote_sandbox.files.entries = [_make_entry("/etc/hosts", size=64)]

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connected.append(sandbox_id)
            return remote_sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    with pytest.raises(ToolError, match="Sandbox not found in local registry"):
        await fake.tools["file_list_directory"]("sbx-auto", "/etc")

    entries = await fake.tools["file_list_directory"](
        "sbx-auto", "/etc", connect_if_missing=True
    )
    assert [e.path for e in entries] == ["/etc/hosts"]
    assert connected == ["sbx-auto"]
    assert state.sandboxes["sbx-auto"] is remote_sandbox


@pytest.mark.parametrize(
    ("sandbox_id", "path", "depth", "match"),
    [
        ("", "/workspace", None, "sandbox_id must be a non-blank string"),
        ("   ", "/workspace", None, "sandbox_id must be a non-blank string"),
        ("sbx-1", "", None, "path must be a non-blank string"),
        ("sbx-1", "   ", None, "path must be a non-blank string"),
        ("sbx-1", "/workspace", -1, "depth must be an integer between 0"),
        (
            "sbx-1",
            "/workspace",
            MAX_DIRECTORY_LIST_DEPTH + 1,
            "depth must be an integer between 0",
        ),
        ("sbx-1", "/workspace", True, "depth must be an integer between 0"),
    ],
)
async def test_file_list_directory_validation_errors_do_not_connect(
    server,
    monkeypatch: pytest.MonkeyPatch,
    sandbox_id: str,
    path: str,
    depth: int | None,
    match: str,
) -> None:
    fake, _ = server
    connect_called = False

    class _FailConnect:
        @staticmethod
        async def connect(*args, **kwargs):
            nonlocal connect_called
            connect_called = True
            raise AssertionError("connect must not run on invalid input")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FailConnect)

    with pytest.raises(ToolError, match=match):
        await fake.tools["file_list_directory"](
            sandbox_id, path, depth=depth, connect_if_missing=True
        )
    assert connect_called is False


async def test_file_list_directory_propagates_sdk_errors_as_tool_error(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-err")
    sandbox.files.error = SandboxApiException("directory not found: /missing", status_code=404)
    await state.add(sandbox)

    with pytest.raises(ToolError, match="directory not found: /missing"):
        await fake.tools["file_list_directory"]("sbx-err", "/missing")


# ---------------------------------------------------------------------------
# file_get_info tests
# ---------------------------------------------------------------------------


async def test_file_get_info_single_and_multi_path_serialization(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-info")
    sandbox.files.info_map = {
        "/app/main.py": _make_entry("/app/main.py", entry_type="file", size=512),
        "/app/lib": _make_entry("/app/lib", entry_type="directory", size=0, mode=755),
    }
    await state.add(sandbox)

    single = await fake.tools["file_get_info"]("sbx-info", ["/app/main.py"])
    assert list(single.keys()) == ["/app/main.py"]
    assert single["/app/main.py"].size == 512

    multi = await fake.tools["file_get_info"](
        "sbx-info", ["/app/main.py", "/app/lib"]
    )
    assert set(multi.keys()) == {"/app/main.py", "/app/lib"}
    assert multi["/app/lib"].entry_type == "directory"
    assert multi["/app/lib"].mode == 755


@pytest.mark.parametrize(
    ("sandbox_id", "paths", "match"),
    [
        ("", ["/app/a.py"], "sandbox_id must be a non-blank string"),
        ("sbx-1", [], "paths must be a non-empty list"),
        ("sbx-1", ["/app/a.py", ""], "Each entry in paths must be a non-blank string"),
        ("sbx-1", ["   "], "Each entry in paths must be a non-blank string"),
        (
            "sbx-1",
            [f"/app/f_{i}.txt" for i in range(MAX_FILE_INFO_PATHS + 1)],
            f"at most {MAX_FILE_INFO_PATHS}",
        ),
    ],
)
async def test_file_get_info_validation_errors_do_not_connect(
    server,
    monkeypatch: pytest.MonkeyPatch,
    sandbox_id: str,
    paths: list[str],
    match: str,
) -> None:
    fake, _ = server
    connect_called = False

    class _FailConnect:
        @staticmethod
        async def connect(*args, **kwargs):
            nonlocal connect_called
            connect_called = True
            raise AssertionError("connect must not run on invalid input")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FailConnect)

    with pytest.raises(ToolError, match=match):
        await fake.tools["file_get_info"](
            sandbox_id, paths, connect_if_missing=True
        )
    assert connect_called is False


async def test_file_tools_protocol_round_trip(monkeypatch: pytest.MonkeyPatch) -> None:
    remote_sandbox = _FakeSandbox("sbx-proto")
    remote_sandbox.files.entries = [
        _make_entry("/workspace/README.md", entry_type="file", size=256)
    ]
    remote_sandbox.files.info_map = {
        "/workspace/README.md": _make_entry(
            "/workspace/README.md", entry_type="file", size=256
        )
    }

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return remote_sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    async with _client_session() as session:
        await session.initialize()
        ls_res = await session.call_tool(
            "file_list_directory",
            {
                "sandbox_id": "sbx-proto",
                "path": "/workspace",
                "connect_if_missing": True,
            },
        )
        info_res = await session.call_tool(
            "file_get_info",
            {
                "sandbox_id": "sbx-proto",
                "paths": ["/workspace/README.md"],
            },
        )

    assert isinstance(ls_res, types.CallToolResult)
    assert ls_res.is_error is False
    assert ls_res.structured_content is not None
    assert ls_res.structured_content["result"][0]["path"] == "/workspace/README.md"
    assert ls_res.structured_content["result"][0]["type"] == "file"
    assert ls_res.structured_content["result"][0]["size"] == 256

    assert isinstance(info_res, types.CallToolResult)
    assert info_res.is_error is False
    assert info_res.structured_content is not None
    assert info_res.structured_content["/workspace/README.md"]["size"] == 256
    assert info_res.structured_content["/workspace/README.md"]["mode"] == 644


# ---------------------------------------------------------------------------
# sandbox_pause tests
# ---------------------------------------------------------------------------


async def test_sandbox_pause_cached_evicts_and_closes_stale_client(server) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    cached = _FakeSandbox("sbx-cached", connection_config=state.connection_config.model_copy())
    cached._connection_config._owns_transport = False
    await state.add(cached)

    res = await fake.tools["sandbox_pause"]("sbx-cached")

    assert res.status == "pause_accepted"
    assert cached.paused is True
    assert cached.closed is True
    assert "sbx-cached" not in state.sandboxes
    assert _FakeManager.instances == []
    assert spy.closed is False


async def test_sandbox_pause_uncached_uses_manager_and_closes_it(server) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    res = await fake.tools["sandbox_pause"]("sbx-uncached")

    assert res.status == "pause_accepted"
    assert len(_FakeManager.instances) == 1
    manager = _FakeManager.instances[0]
    assert manager.paused == ["sbx-uncached"]
    assert manager.closed is True
    assert spy.closed is False


async def test_sandbox_pause_failure_preserves_running_cached_sandbox(server) -> None:
    fake, state = server
    cached = _FakeSandbox("sbx-501")
    cached.pause_error = SandboxApiException(
        "pause not supported by runtime", status_code=501
    )
    await state.add(cached)

    with pytest.raises(ToolError, match="pause not supported by runtime"):
        await fake.tools["sandbox_pause"]("sbx-501")

    assert cached.closed is False
    assert state.sandboxes.get("sbx-501") is cached


@pytest.mark.parametrize(
    ("conflict_message", "wait_flag"),
    [
        ("Cannot pause: operation in progress (phase=Pausing)", False),
        ("Sandbox is already paused", True),
        ("Sandbox is not in a running state.", False),
    ],
)
async def test_sandbox_pause_conflict_409_evicts_cached_client_and_retires_connects(
    server,
    monkeypatch: pytest.MonkeyPatch,
    conflict_message: str,
    wait_flag: bool,
) -> None:
    """Regression (PR #3409): HTTP 409 on pause indicates the sandbox has already
    left Running (e.g. Pausing/Paused on K8s or paused/stopped on Docker), so the
    cached client and any concurrent pre-conflict connects must be evicted."""
    fake, state = server
    cached = _FakeSandbox("sbx-409")
    cached.pause_error = SandboxApiException(conflict_message, status_code=409)
    await state.add(cached)

    connect_entered = asyncio.Event()
    connect_release = asyncio.Event()
    late_connect = _FakeSandbox("sbx-409")

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connect_entered.set()
            await connect_release.wait()
            return late_connect

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    explicit_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-409"))
    await asyncio.wait_for(connect_entered.wait(), timeout=1)

    with pytest.raises(ToolError, match=conflict_message[:20]):
        await fake.tools["sandbox_pause"]("sbx-409", wait=wait_flag)

    assert cached.closed is True
    assert "sbx-409" not in state.sandboxes
    assert "sbx-409" not in state.sandboxes.controller.pausing_ids

    connect_release.set()
    with pytest.raises(ToolError, match="pause/resume transition"):
        await asyncio.wait_for(explicit_task, timeout=1)
    assert late_connect.closed is True
    assert "sbx-409" not in state.sandboxes


async def test_sandbox_pause_uncached_failure_closes_manager_and_raises_tool_error(
    server,
) -> None:
    fake, _ = server
    _FakeManager.pause_error = SandboxApiException(
        "sandbox not found", status_code=404
    )

    with pytest.raises(ToolError, match="sandbox not found"):
        await fake.tools["sandbox_pause"]("sbx-missing")

    assert len(_FakeManager.instances) == 1
    assert _FakeManager.instances[0].closed is True


async def test_sandbox_pause_evicts_concurrent_connect_if_missing(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    connect_entered = asyncio.Event()
    connect_release = asyncio.Event()
    late_sandbox = _FakeSandbox("sbx-race")
    late_sandbox.files.entries = []

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            connect_entered.set()
            await connect_release.wait()
            return late_sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    ls_task = asyncio.create_task(
        fake.tools["file_list_directory"](
            "sbx-race", "/workspace", connect_if_missing=True
        )
    )
    await asyncio.wait_for(connect_entered.wait(), timeout=1)

    pause_res = await fake.tools["sandbox_pause"]("sbx-race")
    assert pause_res.status == "pause_accepted"

    connect_release.set()
    await asyncio.wait_for(ls_task, timeout=1)
    # Allow the background stale-connect eviction callback to settle.
    await asyncio.sleep(0)
    await asyncio.sleep(0)

    assert late_sandbox.closed is True
    assert "sbx-race" not in state.sandboxes


# ---------------------------------------------------------------------------
# sandbox_resume tests
# ---------------------------------------------------------------------------


async def test_sandbox_resume_registers_live_client_and_closes_prior_cached(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    spy = _SpyTransport(state.connection_config.transport)
    state.connection_config.transport = spy

    stale_cached = _FakeSandbox("sbx-res")
    await state.add(stale_cached)

    resume_calls: list[dict[str, object]] = []
    resumed_sandbox: _FakeSandbox | None = None

    class _FakeSandboxModule:
        @staticmethod
        async def resume(
            sandbox_id: str,
            connection_config: ConnectionConfig | None = None,
            resume_timeout: timedelta = timedelta(seconds=30),
            health_check_polling_interval: timedelta = timedelta(milliseconds=200),
            skip_health_check: bool = False,
        ) -> _FakeSandbox:
            nonlocal resumed_sandbox
            resume_calls.append(
                {
                    "sandbox_id": sandbox_id,
                    "resume_timeout": resume_timeout,
                    "polling_interval": health_check_polling_interval,
                    "skip_health_check": skip_health_check,
                    "owns_transport": (
                        connection_config._owns_transport
                        if connection_config is not None
                        else None
                    ),
                }
            )
            resumed_sandbox = _FakeSandbox(sandbox_id, connection_config=connection_config)
            return resumed_sandbox

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    response = await fake.tools["sandbox_resume"](
        "sbx-res",
        resume_timeout_seconds=45.5,
        health_check_polling_interval_ms=150,
        skip_health_check=True,
    )

    assert response.sandbox_id == "sbx-res"
    assert response.info.id == "sbx-res"
    assert stale_cached.closed is True
    assert resumed_sandbox is not None
    assert resumed_sandbox.closed is False
    assert state.sandboxes["sbx-res"] is resumed_sandbox
    assert spy.closed is False
    assert resume_calls == [
        {
            "sandbox_id": "sbx-res",
            "resume_timeout": timedelta(seconds=45.5),
            "polling_interval": timedelta(milliseconds=150),
            "skip_health_check": True,
            "owns_transport": False,
        }
    ]


@pytest.mark.parametrize(
    ("kwargs", "match"),
    [
        ({"sandbox_id": ""}, "sandbox_id must be a non-blank string"),
        ({"sandbox_id": "   "}, "sandbox_id must be a non-blank string"),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": float("nan")},
            "resume_timeout_seconds must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": float("inf")},
            "resume_timeout_seconds must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": 0},
            "resume_timeout_seconds must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": -5},
            "resume_timeout_seconds must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": 1e20},
            "resume_timeout_seconds is out of supported range",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": 1e-12},
            "resume_timeout_seconds is too small",
        ),
        (
            {"sandbox_id": "sbx-1", "resume_timeout_seconds": True},
            "resume_timeout_seconds must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "health_check_polling_interval_ms": 0},
            "health_check_polling_interval_ms must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "health_check_polling_interval_ms": -10},
            "health_check_polling_interval_ms must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "health_check_polling_interval_ms": float("nan")},
            "health_check_polling_interval_ms must be a positive finite number",
        ),
        (
            {"sandbox_id": "sbx-1", "health_check_polling_interval_ms": 1e20},
            "health_check_polling_interval_ms is out of supported range",
        ),
    ],
)
async def test_sandbox_resume_rejects_invalid_durations(
    server,
    monkeypatch: pytest.MonkeyPatch,
    kwargs: dict[str, object],
    match: str,
) -> None:
    fake, _ = server
    resume_called = False

    class _FailResume:
        @staticmethod
        async def resume(*args, **kw):
            nonlocal resume_called
            resume_called = True
            raise AssertionError("Sandbox.resume must not be called on invalid input")

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FailResume)

    sandbox_id = str(kwargs.pop("sandbox_id"))
    with pytest.raises(ToolError, match=match):
        await fake.tools["sandbox_resume"](sandbox_id, **kwargs)
    assert resume_called is False


async def test_sandbox_resume_cleans_up_sandbox_when_get_info_fails(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    stale_pre_resume = _FakeSandbox("sbx-fail-info")
    await state.add(stale_pre_resume)

    resumed_holder: list[_FakeSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)
            sbx.info_error = SandboxApiException(
                "control plane unavailable", status_code=503
            )
            resumed_holder.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    with pytest.raises(ToolError, match="control plane unavailable"):
        await fake.tools["sandbox_resume"]("sbx-fail-info")

    assert len(resumed_holder) == 1
    assert resumed_holder[0].closed is True
    assert stale_pre_resume.closed is True
    assert "sbx-fail-info" not in state.sandboxes


async def test_sandbox_resume_cleans_up_sandbox_when_cancelled_during_post_resume_info(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    info_entered = asyncio.Event()
    info_gate = asyncio.Event()
    resumed_holder: list[_FakeSandbox] = []

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            sbx = _FakeSandbox(sandbox_id, connection_config=connection_config)
            sbx.info_entered = info_entered
            sbx.info_gate = info_gate
            resumed_holder.append(sbx)
            return sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-cancel"))
    await asyncio.wait_for(info_entered.wait(), timeout=1)

    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task

    assert len(resumed_holder) == 1
    assert resumed_holder[0].closed is True
    assert "sbx-cancel" not in state.sandboxes


async def test_concurrent_pause_then_resume_serializes_cleanly(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    pause_entered = asyncio.Event()
    pause_release = asyncio.Event()
    events: list[str] = []

    class _SlowPauseManager(_FakeManager):
        async def pause_sandbox(self, sandbox_id: str) -> None:
            events.append("pause_start")
            pause_entered.set()
            await pause_release.wait()
            events.append("pause_end")
            self.paused.append(sandbox_id)

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _SlowPauseManager)

    resumed_sbx = _FakeSandbox("sbx-order")

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            events.append("resume")
            return resumed_sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    pause_task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-order"))
    await asyncio.wait_for(pause_entered.wait(), timeout=1)

    resume_task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-order"))
    await asyncio.sleep(0)
    assert not resume_task.done()

    pause_release.set()
    await asyncio.wait_for(asyncio.gather(pause_task, resume_task), timeout=1)

    assert events == ["pause_start", "pause_end", "resume"]
    assert resumed_sbx.closed is False
    assert state.sandboxes.get("sbx-order") is resumed_sbx


async def test_delayed_resume_serialized_before_newer_pause(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression: a newer pause waiting behind an in-flight resume must execute
    after resume finishes and leave the registry empty and closed."""
    fake, state = server
    info_entered = asyncio.Event()
    info_release = asyncio.Event()
    resumed_sbx = _FakeSandbox("sbx-rp")
    resumed_sbx.info_entered = info_entered
    resumed_sbx.info_gate = info_release

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            return resumed_sbx

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    resume_task = asyncio.create_task(fake.tools["sandbox_resume"]("sbx-rp"))
    await asyncio.wait_for(info_entered.wait(), timeout=1)

    pause_task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-rp"))
    await asyncio.sleep(0)
    assert not pause_task.done()

    info_release.set()
    await asyncio.wait_for(asyncio.gather(resume_task, pause_task), timeout=1)

    assert resumed_sbx.paused is True
    assert resumed_sbx.closed is True
    assert "sbx-rp" not in state.sandboxes


async def test_pre_pause_connect_does_not_erase_successful_resume(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression: a slow auto-connect started before pause+resume must never
    overwrite or evict the newly resumed Sandbox client when it finishes late."""
    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    late = _FakeSandbox("sbx-late")
    resumed = _FakeSandbox("sbx-late")

    class _FakeSandboxModule:
        @staticmethod
        async def connect(*args, **kwargs):
            entered.set()
            await release.wait()
            return late

        @staticmethod
        async def resume(*args, **kwargs):
            return resumed

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    connect_task = asyncio.create_task(
        fake.tools["file_list_directory"](
            "sbx-late", "/", connect_if_missing=True
        )
    )
    await asyncio.wait_for(entered.wait(), timeout=1)

    await fake.tools["sandbox_pause"]("sbx-late")
    await fake.tools["sandbox_resume"]("sbx-late")
    assert state.sandboxes.get("sbx-late") is resumed

    release.set()
    await asyncio.wait_for(connect_task, timeout=1)
    for _ in range(5):
        await asyncio.sleep(0)

    assert state.sandboxes.get("sbx-late") is resumed
    assert resumed.closed is False
    assert late.closed is True


async def test_sandbox_resume_sdk_failure_evicts_stale_cached_client(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression: if Sandbox.resume fails during endpoint/readiness polling after
    the backend may already have resumed, any stale pre-resume cached client must
    be evicted and closed."""
    fake, state = server
    stale_cached = _FakeSandbox("sbx-readiness-timeout")
    await state.add(stale_cached)

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            raise SandboxApiException(
                "readiness timed out after resume", status_code=504
            )

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    with pytest.raises(ToolError, match="readiness timed out after resume"):
        await fake.tools["sandbox_resume"]("sbx-readiness-timeout")

    assert stale_cached.closed is True
    assert "sbx-readiness-timeout" not in state.sandboxes


async def test_sandbox_resume_rejects_paused_info_state(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake, state = server
    resumed = _FakeSandbox("sbx-still-paused")
    resumed.info = _make_sandbox_info("sbx-still-paused", state="Paused")

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            return resumed

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    with pytest.raises(ToolError, match="Paused"):
        await fake.tools["sandbox_resume"]("sbx-still-paused")

    assert resumed.closed is True
    assert "sbx-still-paused" not in state.sandboxes


async def test_explicit_sandbox_connect_retired_across_pause_and_resume(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression: an explicit sandbox_connect started before pause->resume must
    not overwrite the newly resumed Sandbox client when it finishes late."""
    fake, state = server
    entered = asyncio.Event()
    release = asyncio.Event()
    late_explicit = _FakeSandbox("sbx-exp")
    resumed = _FakeSandbox("sbx-exp")

    class _FakeSandboxModule:
        @staticmethod
        async def connect(*args, **kwargs):
            entered.set()
            await release.wait()
            return late_explicit

        @staticmethod
        async def resume(*args, **kwargs):
            return resumed

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    connect_task = asyncio.create_task(fake.tools["sandbox_connect"]("sbx-exp"))
    await asyncio.wait_for(entered.wait(), timeout=1)

    await fake.tools["sandbox_pause"]("sbx-exp")
    await fake.tools["sandbox_resume"]("sbx-exp")
    assert state.sandboxes.get("sbx-exp") is resumed

    release.set()
    with pytest.raises(ToolError, match="pause/resume transition"):
        await asyncio.wait_for(connect_task, timeout=1)

    assert state.sandboxes.get("sbx-exp") is resumed
    assert resumed.closed is False
    assert late_explicit.closed is True


async def test_ambiguous_pause_failure_and_cancellation_evict_cached_client(
    server,
) -> None:
    """Regression: HTTP 500 or cancellation during pause may occur after the
    backend already committed Paused; cached clients must be evicted."""
    fake, state = server
    cached_500 = _FakeSandbox("sbx-500")
    cached_500.pause_error = SandboxApiException(
        "Failed to pause egress sidecar", status_code=500
    )
    await state.add(cached_500)

    with pytest.raises(ToolError, match="Failed to pause egress sidecar"):
        await fake.tools["sandbox_pause"]("sbx-500")

    assert cached_500.closed is True
    assert "sbx-500" not in state.sandboxes

    pause_entered = asyncio.Event()
    pause_gate = asyncio.Event()

    class _SlowPauseSandbox(_FakeSandbox):
        async def pause(self) -> None:
            pause_entered.set()
            await pause_gate.wait()

    cached_cancel = _SlowPauseSandbox("sbx-cancel-pause")
    await state.add(cached_cancel)

    task = asyncio.create_task(fake.tools["sandbox_pause"]("sbx-cancel-pause"))
    await asyncio.wait_for(pause_entered.wait(), timeout=1)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task

    assert cached_cancel.closed is True
    assert "sbx-cancel-pause" not in state.sandboxes


async def test_sandbox_pause_wait_true_polls_until_paused_and_handles_failures(
    server,
) -> None:
    fake, _ = server
    _FakeManager.info_sequence = [
        _make_sandbox_info("sbx-wait", state="Running"),
        _make_sandbox_info("sbx-wait", state="Pausing"),
        _make_sandbox_info("sbx-wait", state="Paused"),
    ]

    res = await fake.tools["sandbox_pause"](
        "sbx-wait", wait=True, timeout_seconds=5, poll_interval_ms=5
    )
    assert res.status == "paused"
    assert all(m.closed for m in _FakeManager.instances)

    failed_info = SandboxInfo(
        id="sbx-pause-fail",
        status=SandboxStatus(
            state="Running", reason="PauseFailed", message="commit pod failed"
        ),
        entrypoint=["/bin/sh"],
        image=SandboxImageSpec(image="python:3.11"),
        created_at=_FIXED_TS,
        expires_at=_FIXED_TS + timedelta(minutes=10),
    )
    _FakeManager.info_sequence = [failed_info]
    with pytest.raises(ToolError, match="PauseFailed"):
        await fake.tools["sandbox_pause"](
            "sbx-pause-fail", wait=True, timeout_seconds=5, poll_interval_ms=5
        )


async def test_sandbox_pause_wait_true_fences_connects_during_polling_window(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression (PR #3409): while wait=True polling is active, both explicit
    sandbox_connect and auto-connect data tools (connect_if_missing=True) must be
    rejected before executing against a snapshotting sandbox, and pre-pause
    in-flight auto-connects resolving during polling must also be rejected."""
    fake, state = server
    poll_entered = asyncio.Event()
    allow_paused = asyncio.Event()
    pre_pause_connect_entered = asyncio.Event()
    pre_pause_connect_release = asyncio.Event()

    class _PollingManager(_FakeManager):
        polls = 0

        async def get_sandbox_info(self, sandbox_id: str) -> SandboxInfo:
            _PollingManager.polls += 1
            if _PollingManager.polls == 1:
                poll_entered.set()
                await allow_paused.wait()
                return _make_sandbox_info(sandbox_id, state="Pausing")
            return _make_sandbox_info(sandbox_id, state="Paused")

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _PollingManager)

    pre_pause_late = _FakeSandbox("sbx-poll-race")
    resumed_after = _FakeSandbox("sbx-poll-race")
    connect_calls = 0

    class _FakeSandboxModule:
        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            nonlocal connect_calls
            connect_calls += 1
            if connect_calls == 1:
                pre_pause_connect_entered.set()
                await pre_pause_connect_release.wait()
                return pre_pause_late
            raise AssertionError(
                "Sandbox.connect must not be called while pausing_ids fence is active"
            )

        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            return resumed_after

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    # Start an auto-connect before pause begins, then hold it until mid-polling.
    pre_pause_ls_task = asyncio.create_task(
        fake.tools["file_list_directory"](
            "sbx-poll-race", "/", connect_if_missing=True
        )
    )
    await asyncio.wait_for(pre_pause_connect_entered.wait(), timeout=1)

    pause_task = asyncio.create_task(
        fake.tools["sandbox_pause"](
            "sbx-poll-race", wait=True, timeout_seconds=5, poll_interval_ms=5
        )
    )
    await asyncio.wait_for(poll_entered.wait(), timeout=1)

    # 1. Explicit sandbox_connect during wait=True polling must be rejected immediately.
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["sandbox_connect"]("sbx-poll-race")

    # 2. Data tools with connect_if_missing=True (and False) during wait=True polling
    #    must be rejected immediately without calling Sandbox.connect or mutating files.
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["file_list_directory"](
            "sbx-poll-race", "/", connect_if_missing=True
        )
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["file_write"](
            "sbx-poll-race", "/race.txt", "stale", connect_if_missing=True
        )
    with pytest.raises(ToolError, match="currently pausing"):
        await fake.tools["file_list_directory"](
            "sbx-poll-race", "/", connect_if_missing=False
        )
    assert connect_calls == 1
    assert "sbx-poll-race" not in state.sandboxes

    # 3. Pre-pause auto-connect finishing while wait=True polling is still active
    #    must be rejected before running list_directory and closed cleanly.
    pre_pause_connect_release.set()
    with pytest.raises(ToolError, match="currently pausing"):
        await asyncio.wait_for(pre_pause_ls_task, timeout=1)
    for _ in range(5):
        await asyncio.sleep(0)
    assert pre_pause_late.files.list_calls == []
    assert pre_pause_late.closed is True
    assert "sbx-poll-race" not in state.sandboxes

    allow_paused.set()
    pause_res = await asyncio.wait_for(pause_task, timeout=1)
    assert pause_res.status == "paused"
    assert "sbx-poll-race" not in state.sandboxes

    await fake.tools["sandbox_resume"]("sbx-poll-race")
    assert state.sandboxes.get("sbx-poll-race") is resumed_after
    assert resumed_after.closed is False


async def test_sandbox_pause_wait_true_detects_k8s_batchsandbox_pause_failure(
    server,
) -> None:
    """Regression (PR #3409): on Kubernetes BatchSandbox, a failed pause snapshot
    with a surviving Pod transitions Pausing -> Succeed (PauseFailed=True), which
    BatchSandboxProvider.get_status maps to state='Running', reason='RUNNING',
    whereas delayed initial reconciliation (>2s in Running before Pausing) must
    continue polling up to timeout_seconds rather than failing prematurely."""
    fake, _ = server

    def _k8s_status(sandbox_id: str, state: str, reason: str, msg: str) -> SandboxInfo:
        return SandboxInfo(
            id=sandbox_id,
            status=SandboxStatus(state=state, reason=reason, message=msg),
            entrypoint=["/bin/sh"],
            image=SandboxImageSpec(image="python:3.11"),
            created_at=_FIXED_TS,
            expires_at=_FIXED_TS + timedelta(minutes=10),
        )

    # Case 1: Initial Running lag -> Pausing -> rollback to Running (reason=RUNNING).
    _FakeManager.info_sequence = [
        _k8s_status("sbx-k8s-rollback", "Running", "RUNNING", "Sandbox is running"),
        _k8s_status("sbx-k8s-rollback", "Pausing", "PAUSING", "Pausing sandbox"),
        _k8s_status("sbx-k8s-rollback", "Running", "RUNNING", "Sandbox is running"),
    ]
    with pytest.raises(ToolError, match="state returned to Running"):
        await asyncio.wait_for(
            fake.tools["sandbox_pause"](
                "sbx-k8s-rollback",
                wait=True,
                timeout_seconds=300,
                poll_interval_ms=5,
            ),
            timeout=1,
        )

    # Case 2: Delayed controller reconciliation stays Running for >2 seconds across
    # multiple polls before transitioning Running -> Pausing -> Paused, and succeeds.
    _FakeManager.info_sequence = [
        _k8s_status("sbx-k8s-delayed", "Running", "RUNNING", "Sandbox is running"),
        _k8s_status("sbx-k8s-delayed", "Running", "RUNNING", "Sandbox is running"),
        _k8s_status("sbx-k8s-delayed", "Running", "RUNNING", "Sandbox is running"),
        _k8s_status("sbx-k8s-delayed", "Running", "RUNNING", "Sandbox is running"),
        _k8s_status("sbx-k8s-delayed", "Pausing", "PAUSING", "Pausing sandbox"),
        _k8s_status("sbx-k8s-delayed", "Paused", "PAUSED", "Sandbox is paused"),
    ]
    res = await asyncio.wait_for(
        fake.tools["sandbox_pause"](
            "sbx-k8s-delayed",
            wait=True,
            timeout_seconds=10,
            poll_interval_ms=700,
        ),
        timeout=5,
    )
    assert res.status == "paused"

    # Case 3: Sandbox remaining Running past caller's timeout_seconds raises timeout.
    _FakeManager.info_sequence = [
        _k8s_status("sbx-k8s-timeout", "Running", "RUNNING", "Sandbox is running"),
    ]
    with pytest.raises(
        ToolError, match="Timed out after 0.03s waiting for sandbox sbx-k8s-timeout"
    ):
        await asyncio.wait_for(
            fake.tools["sandbox_pause"](
                "sbx-k8s-timeout",
                wait=True,
                timeout_seconds=0.03,
                poll_interval_ms=5,
            ),
            timeout=1,
        )


async def test_sandbox_pause_wait_true_releases_fence_when_pre_poll_close_cancelled_or_fails(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression (PR #3409): cancelling sandbox_pause(..., wait=True) or hitting an
    exception while initial cleanup awaits shielded evicted.close() must still release
    the pausing_ids fence so subsequent connect/resume operations are not wedged."""
    fake, state = server
    close_entered = asyncio.Event()
    close_release = asyncio.Event()

    class _SlowCloseSandbox(_FakeSandbox):
        async def close(self) -> None:
            close_entered.set()
            await close_release.wait()
            await super().close()

    cached = _SlowCloseSandbox("sbx-fence-cancel")
    await state.add(cached)

    pause_task = asyncio.create_task(
        fake.tools["sandbox_pause"](
            "sbx-fence-cancel",
            wait=True,
            timeout_seconds=5,
            poll_interval_ms=5,
        )
    )
    await asyncio.wait_for(close_entered.wait(), timeout=1)
    assert "sbx-fence-cancel" in state.sandboxes.controller.pausing_ids

    pause_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(pause_task, timeout=1)

    assert "sbx-fence-cancel" not in state.sandboxes.controller.pausing_ids
    close_release.set()
    for _ in range(3):
        await asyncio.sleep(0)
    assert cached.closed is True

    resumed = _FakeSandbox("sbx-fence-cancel")
    reconnected = _FakeSandbox("sbx-fence-cancel")

    class _FakeSandboxModule:
        @staticmethod
        async def resume(sandbox_id: str, connection_config=None, **kwargs):
            return resumed

        @staticmethod
        async def connect(sandbox_id: str, connection_config=None, **kwargs):
            return reconnected

    monkeypatch.setattr("opensandbox_mcp.server.Sandbox", _FakeSandboxModule)

    resume_res = await fake.tools["sandbox_resume"]("sbx-fence-cancel")
    assert resume_res.sandbox_id == "sbx-fence-cancel"
    assert await state.get("sbx-fence-cancel") is resumed

    connect_res = await fake.tools["sandbox_connect"]("sbx-fence-cancel")
    assert connect_res.sandbox_id == "sbx-fence-cancel"
    assert await state.get("sbx-fence-cancel") is reconnected

    # Also verify close() raising an exception releases the fence.
    class _FailingCloseSandbox(_FakeSandbox):
        async def close(self) -> None:
            raise RuntimeError("close transport failure")

    failing_cached = _FailingCloseSandbox("sbx-fence-err")
    await state.add(failing_cached)

    with pytest.raises(RuntimeError, match="close transport failure"):
        await fake.tools["sandbox_pause"](
            "sbx-fence-err",
            wait=True,
            timeout_seconds=5,
            poll_interval_ms=5,
        )
    assert "sbx-fence-err" not in state.sandboxes.controller.pausing_ids


async def test_sandbox_pause_wait_true_enforces_deadline_around_slow_status_requests(
    server, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Regression (PR #3409): slow or hung get_sandbox_info calls (including SDK
    retries with 30s default request timeouts) must be bounded by the remaining
    timeout_seconds deadline rather than stalling past it."""
    fake, state = server

    class _SlowInfoManager(_FakeManager):
        calls = 0

        async def get_sandbox_info(self, sandbox_id: str) -> SandboxInfo:
            _SlowInfoManager.calls += 1
            if sandbox_id == "sbx-hang-after-pausing" and _SlowInfoManager.calls == 1:
                return _make_sandbox_info(sandbox_id, state="Pausing")
            await asyncio.sleep(30)
            return _make_sandbox_info(sandbox_id, state="Paused")

    monkeypatch.setattr("opensandbox_mcp.server.SandboxManager", _SlowInfoManager)

    loop = asyncio.get_running_loop()
    t0 = loop.time()
    with pytest.raises(
        ToolError,
        match=r"Timed out after 0\.05s waiting for sandbox sbx-hang-first to reach Paused \(last state=unknown\)",
    ):
        await asyncio.wait_for(
            fake.tools["sandbox_pause"](
                "sbx-hang-first",
                wait=True,
                timeout_seconds=0.05,
                poll_interval_ms=10,
            ),
            timeout=1,
        )
    assert (loop.time() - t0) < 0.5
    assert "sbx-hang-first" not in state.sandboxes.controller.pausing_ids

    _SlowInfoManager.calls = 0
    t1 = loop.time()
    with pytest.raises(
        ToolError,
        match=r"Timed out after 0\.06s waiting for sandbox sbx-hang-after-pausing to reach Paused \(last state=Pausing\)",
    ):
        await asyncio.wait_for(
            fake.tools["sandbox_pause"](
                "sbx-hang-after-pausing",
                wait=True,
                timeout_seconds=0.06,
                poll_interval_ms=5,
            ),
            timeout=1,
        )
    assert (loop.time() - t1) < 0.5
    assert "sbx-hang-after-pausing" not in state.sandboxes.controller.pausing_ids
    assert all(m.closed for m in _SlowInfoManager.instances)
