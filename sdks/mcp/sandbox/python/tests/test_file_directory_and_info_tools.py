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

from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from datetime import datetime, timezone

import anyio
import pytest
from mcp import types
from mcp.client.session import ClientSession
from mcp.server.mcpserver.exceptions import ToolError
from mcp.shared.memory import create_client_server_memory_streams
from opensandbox import Sandbox
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.filesystem import DirectoryListEntry, EntryInfo

from opensandbox_mcp.server import (
    DEFAULT_DIRECTORY_LIST_MAX_ENTRIES,
    MAX_DIRECTORY_LIST_DEPTH,
    MAX_DIRECTORY_LIST_ENTRIES,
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


class _FakeMCP:
    def __init__(self) -> None:
        self.tools: dict[str, object] = {}

    def tool(self):
        def decorator(func):
            self.tools[func.__name__] = func
            return func

        return decorator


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
    def __init__(
        self, sandbox_id: str, connection_config: ConnectionConfig | None = None
    ) -> None:
        self.id = sandbox_id
        self._connection_config = connection_config or ConnectionConfig()
        self._filesystem_service = _FakeFilesystem()

    @property
    def files(self) -> _FakeFilesystem:
        return self._filesystem_service


@pytest.fixture()
def server():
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


async def test_file_list_directory_returns_sorted_entries_depth_and_truncation(
    server,
) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-ls")
    sandbox.files.entries = [
        _make_entry("/workspace/src", entry_type="directory", size=0, mode=755),
        _make_entry("/workspace/app.py", entry_type="file", size=128, mode=644),
        _make_entry("/workspace/README.md", entry_type="file", size=64, mode=644),
    ]
    await state.add(sandbox)

    res = await fake.tools["file_list_directory"]("sbx-ls", "/workspace")
    assert res.path == "/workspace"
    assert res.total_entries == 3
    assert res.returned_entries == 3
    assert res.truncated is False
    assert [e.path for e in res.entries] == [
        "/workspace/README.md",
        "/workspace/app.py",
        "/workspace/src",
    ]
    assert res.entries[1].size == 128
    assert res.entries[2].entry_type == "directory"
    assert sandbox.files.list_calls == [
        DirectoryListEntry(path="/workspace", depth=None)
    ]

    capped = await fake.tools["file_list_directory"](
        "sbx-ls", "/workspace", depth=2, max_entries=2
    )
    assert capped.total_entries == 3
    assert capped.returned_entries == 2
    assert capped.truncated is True
    assert [e.path for e in capped.entries] == [
        "/workspace/README.md",
        "/workspace/app.py",
    ]
    assert sandbox.files.list_calls[-1] == DirectoryListEntry(
        path="/workspace", depth=2
    )


async def test_file_list_directory_empty_directory(server) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-empty")
    await state.add(sandbox)

    res = await fake.tools["file_list_directory"]("sbx-empty", "/empty")
    assert res.entries == []
    assert res.total_entries == 0
    assert res.returned_entries == 0
    assert res.truncated is False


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

    res = await fake.tools["file_list_directory"](
        "sbx-auto", "/etc", connect_if_missing=True
    )
    assert [e.path for e in res.entries] == ["/etc/hosts"]
    assert connected == ["sbx-auto"]
    assert state.sandboxes["sbx-auto"] is remote_sandbox


@pytest.mark.parametrize(
    ("sandbox_id", "path", "depth", "max_entries", "connect_flag", "match"),
    [
        ("", "/workspace", None, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "sandbox_id must be a non-blank string"),
        ("   ", "/workspace", None, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "sandbox_id must be a non-blank string"),
        ("sbx-1", "", None, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "path must be a non-blank string"),
        ("sbx-1", "   ", None, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "path must be a non-blank string"),
        ("sbx-1", "/workspace", -1, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "depth must be an integer between 0"),
        (
            "sbx-1",
            "/workspace",
            MAX_DIRECTORY_LIST_DEPTH + 1,
            DEFAULT_DIRECTORY_LIST_MAX_ENTRIES,
            True,
            "depth must be an integer between 0",
        ),
        ("sbx-1", "/workspace", True, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, True, "depth must be an integer between 0"),
        ("sbx-1", "/workspace", None, 0, True, "max_entries must be an integer between 1"),
        ("sbx-1", "/workspace", None, -5, True, "max_entries must be an integer between 1"),
        (
            "sbx-1",
            "/workspace",
            None,
            MAX_DIRECTORY_LIST_ENTRIES + 1,
            True,
            "max_entries must be an integer between 1",
        ),
        ("sbx-1", "/workspace", None, True, True, "max_entries must be an integer between 1"),
        ("sbx-1", "/workspace", None, DEFAULT_DIRECTORY_LIST_MAX_ENTRIES, "yes", "connect_if_missing must be a boolean"),
    ],
)
async def test_file_list_directory_validation_errors_do_not_connect(
    server,
    monkeypatch: pytest.MonkeyPatch,
    sandbox_id: str,
    path: str,
    depth: int | None,
    max_entries: object,
    connect_flag: object,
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
            sandbox_id,
            path,
            depth=depth,
            max_entries=max_entries,
            connect_if_missing=connect_flag,
        )
    assert connect_called is False


@pytest.mark.parametrize("tool_name", ["file_list_directory", "file_get_info"])
async def test_file_inspection_tools_propagate_sdk_errors_as_tool_error(
    server, tool_name: str
) -> None:
    fake, state = server
    sandbox = _FakeSandbox("sbx-err")
    sandbox.files.error = SandboxApiException("path not found: /missing", status_code=404)
    await state.add(sandbox)

    arg = "/missing" if tool_name == "file_list_directory" else ["/missing"]
    with pytest.raises(ToolError, match="path not found: /missing"):
        await fake.tools[tool_name]("sbx-err", arg)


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
    ("sandbox_id", "paths", "connect_flag", "match"),
    [
        ("", ["/app/a.py"], True, "sandbox_id must be a non-blank string"),
        ("sbx-1", [], True, "paths must be a non-empty list"),
        ("sbx-1", ["/app/a.py", ""], True, "Each entry in paths must be a non-blank string"),
        ("sbx-1", ["   "], True, "Each entry in paths must be a non-blank string"),
        (
            "sbx-1",
            [f"/app/f_{i}.txt" for i in range(MAX_FILE_INFO_PATHS + 1)],
            True,
            f"at most {MAX_FILE_INFO_PATHS}",
        ),
        ("sbx-1", ["/app/a.py"], "yes", "connect_if_missing must be a boolean"),
    ],
)
async def test_file_get_info_validation_errors_do_not_connect(
    server,
    monkeypatch: pytest.MonkeyPatch,
    sandbox_id: str,
    paths: list[str],
    connect_flag: object,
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
            sandbox_id, paths, connect_if_missing=connect_flag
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
    assert ls_res.structured_content["path"] == "/workspace"
    assert ls_res.structured_content["total_entries"] == 1
    assert ls_res.structured_content["returned_entries"] == 1
    assert ls_res.structured_content["truncated"] is False
    assert ls_res.structured_content["entries"][0]["path"] == "/workspace/README.md"
    assert ls_res.structured_content["entries"][0]["type"] == "file"
    assert ls_res.structured_content["entries"][0]["size"] == 256

    assert isinstance(info_res, types.CallToolResult)
    assert info_res.is_error is False
    assert info_res.structured_content is not None
    assert info_res.structured_content["/workspace/README.md"]["size"] == 256
    assert info_res.structured_content["/workspace/README.md"]["mode"] == 644
