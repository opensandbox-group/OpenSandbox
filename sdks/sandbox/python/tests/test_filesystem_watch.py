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
"""Filesystem watch streams on the async and sync filesystem adapters."""

import json
from collections.abc import AsyncIterator, Iterator

import httpx
import pytest

from opensandbox.adapters.filesystem_adapter import FilesystemAdapter
from opensandbox.adapters.isolated_filesystem_adapter import IsolatedFilesystemAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException, SandboxError, SandboxException
from opensandbox.models.filesystem import FilesystemEvent
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.services import WatchFilesystem
from opensandbox.sync.adapters.filesystem_adapter import FilesystemAdapterSync
from opensandbox.sync.adapters.isolated_filesystem_adapter import (
    IsolatedFilesystemAdapterSync,
)
from opensandbox.sync.services import WatchFilesystemSync

_ENDPOINT = SandboxEndpoint(endpoint="localhost:44772")
_INIT = {"type": "init", "path": "/workspace", "recursive": False, "timestamp": 1}
_ROOT_REMOVED = {"type": "remove", "path": "/workspace", "is_dir": True, "timestamp": 9}


def _body(events: list[dict]) -> bytes:
    """Frame events the way execd does: one JSON object, then a blank line."""
    return b"".join(json.dumps(e).encode() + b"\n\n" for e in events)


class _Stream(httpx.SyncByteStream, httpx.AsyncByteStream):
    """A response body that records whether it was closed, and can fail."""

    def __init__(self, data: bytes, fail: Exception | None = None) -> None:
        self._data = data
        self._fail = fail
        self.closed = False

    def __iter__(self) -> Iterator[bytes]:
        yield self._data
        if self._fail:
            raise self._fail

    async def __aiter__(self) -> AsyncIterator[bytes]:
        yield self._data
        if self._fail:
            raise self._fail

    def close(self) -> None:
        self.closed = True

    async def aclose(self) -> None:
        self.closed = True


class _Server:
    """Answers every request with the given events and records the requests."""

    def __init__(
        self, events: list[dict], status: int = 200, *, tail: bytes = b"", fail: Exception | None = None
    ) -> None:
        self.requests: list[httpx.Request] = []
        self.events: list[FilesystemEvent] = []  # what the client read
        self.stream = _Stream(_body(events) + tail, fail)
        self._status = status

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if self._status != 200:
            return httpx.Response(
                self._status, json={"code": "FILE_NOT_FOUND", "message": "no such directory"}
            )
        return httpx.Response(
            200, headers={"Content-Type": "text/event-stream"}, stream=self.stream
        )


async def _collect(sync: bool, server: _Server, **kwargs) -> list[FilesystemEvent]:
    """Read a watch to its end, returning the events read before any error."""
    events: list[FilesystemEvent] = []
    transport = httpx.MockTransport(server)
    if sync:
        adapter = FilesystemAdapterSync(ConnectionConfigSync(protocol="http", transport=transport), _ENDPOINT)
        try:
            with adapter.watch("/workspace", **kwargs) as watch:
                for event in watch:
                    events.append(event)
        finally:
            server.events = events
            adapter.close()
    else:
        adapter = FilesystemAdapter(ConnectionConfig(protocol="http", transport=transport), _ENDPOINT)
        try:
            async with adapter.watch("/workspace", **kwargs) as watch:
                async for event in watch:
                    events.append(event)
        finally:
            server.events = events
            await adapter.aclose()
    return events


both = pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])


@pytest.mark.asyncio
@both
async def test_watch_delivers_events_until_the_directory_goes(sync: bool) -> None:
    server = _Server([
        _INIT,
        {"type": "create", "path": "/workspace/a", "is_dir": True, "timestamp": 2},
        {"type": "ping", "text": "pong", "timestamp": 3},
        {"type": "rename", "path": "/workspace/a", "new_path": "/workspace/b", "is_dir": True, "timestamp": 4},
        {"type": "rename", "path": "/workspace/b", "is_dir": True, "timestamp": 5},
        {"type": "overflow", "timestamp": 6},
        {"type": "future", "path": "/workspace/x", "timestamp": 7},
        _ROOT_REMOVED,
    ])

    events = await _collect(sync, server)

    assert [e.type for e in events] == ["init", "create", "rename", "rename", "overflow", "future", "remove"]
    assert events[0] == FilesystemEvent(type="init", path="/workspace", recursive=False, timestamp=1)
    assert events[2] == FilesystemEvent(
        type="rename", path="/workspace/a", new_path="/workspace/b", is_dir=True, timestamp=4
    )
    assert events[3].new_path is None
    request = server.requests[0]
    assert request.method == "GET"
    assert request.url.path == "/files/watch"
    assert request.headers["accept"] == "text/event-stream"


@pytest.mark.asyncio
@both
@pytest.mark.parametrize(
    ("kwargs", "query"),
    [
        ({}, {"path": "/workspace"}),
        (
            {"recursive": True, "events": ["create", "rename"]},
            {"path": "/workspace", "recursive": "true", "events": "create,rename"},
        ),
    ],
)
async def test_watch_sends_its_options(sync: bool, kwargs: dict, query: dict) -> None:
    server = _Server([_INIT, _ROOT_REMOVED])
    await _collect(sync, server, **kwargs)
    assert dict(server.requests[0].url.params) == query


@pytest.mark.asyncio
@both
async def test_watch_raises_the_error_that_ended_it(sync: bool) -> None:
    server = _Server([
        _INIT,
        {"type": "error", "error": "watch: watched directory is no longer available", "timestamp": 2},
    ])
    with pytest.raises(SandboxException) as exc:
        await _collect(sync, server)
    assert exc.value.error.code == SandboxError.FILESYSTEM_WATCH_FAILED
    assert "no longer available" in str(exc.value)
    assert [e.type for e in server.events] == ["init", "error"]


# Only execd ends a watch on its own with nothing to say: a stream that stops
# otherwise was cut off, and the directory may still be changing.
@pytest.mark.asyncio
@both
@pytest.mark.parametrize(
    "events",
    [
        [],
        [_INIT],
        [_INIT, {"type": "remove", "path": "/workspace/a", "timestamp": 2}],
    ],
    ids=["before init", "after init", "after a child was removed"],
)
async def test_watch_reports_a_stream_that_was_cut_off(sync: bool, events: list[dict]) -> None:
    with pytest.raises(SandboxException) as exc:
        await _collect(sync, _Server(events))
    assert exc.value.error.code == SandboxError.FILESYSTEM_WATCH_INTERRUPTED


@pytest.mark.asyncio
@both
@pytest.mark.parametrize(
    "server",
    [
        lambda: _Server([_INIT], fail=httpx.RemoteProtocolError("incomplete chunked read")),
        lambda: _Server([_INIT], fail=httpx.ReadTimeout("no ping")),
        lambda: _Server([_INIT], fail=httpx.DecodingError("bad gzip trailer")),
        lambda: _Server([_INIT], tail=b'{"type":"create","pa'),
    ],
    ids=["connection lost", "read timeout", "bad gzip trailer", "last frame cut short"],
)
async def test_watch_reports_a_broken_stream_as_cut_off(sync: bool, server) -> None:
    server = server()
    with pytest.raises(SandboxException) as exc:
        await _collect(sync, server)
    assert exc.value.error.code == SandboxError.FILESYSTEM_WATCH_INTERRUPTED
    assert exc.value.__cause__ is not None
    assert [e.type for e in server.events] == ["init"]


@pytest.mark.asyncio
@both
async def test_watch_ends_once_the_directory_went(sync: bool) -> None:
    server = _Server([_INIT, _ROOT_REMOVED, {"type": "remove", "path": "/workspace/a", "timestamp": 10}])
    events = await _collect(sync, server)
    assert [e.type for e in events] == ["init", "remove", "remove"]


@pytest.mark.asyncio
@both
@pytest.mark.parametrize(
    "server",
    [
        lambda: _Server([_INIT, _ROOT_REMOVED], fail=httpx.RemoteProtocolError("incomplete chunked read")),
        lambda: _Server(
            [_INIT, _ROOT_REMOVED], fail=httpx.DecodingError("bad gzip trailer")
        ),
        lambda: _Server([_INIT, _ROOT_REMOVED], tail=b'{"type":"create","pa'),
    ],
    ids=["connection lost", "bad gzip trailer", "last frame cut short"],
)
async def test_watch_ends_once_the_directory_went_even_if_the_stream_breaks(sync: bool, server) -> None:
    server = server()
    events = await _collect(sync, server)
    assert [e.type for e in events] == ["init", "remove"]


@pytest.mark.asyncio
@both
async def test_watch_error_without_a_reason(sync: bool) -> None:
    with pytest.raises(SandboxException) as exc:
        await _collect(sync, _Server([_INIT, {"type": "error", "timestamp": 2}]))
    assert exc.value.error.code == SandboxError.FILESYSTEM_WATCH_FAILED
    assert "None" not in str(exc.value)


@pytest.mark.asyncio
@both
async def test_watch_raises_the_refusal(sync: bool) -> None:
    with pytest.raises(SandboxApiException) as exc:
        await _collect(sync, _Server([], status=404))
    assert exc.value.status_code == 404
    assert exc.value.error.code == "FILE_NOT_FOUND"


@pytest.mark.asyncio
async def test_closing_an_async_watch_releases_the_response() -> None:
    server = _Server([_INIT, {"type": "create", "path": "/workspace/a", "timestamp": 2}])
    adapter = FilesystemAdapter(
        ConnectionConfig(protocol="http", transport=httpx.MockTransport(server)), _ENDPOINT
    )
    try:
        async with adapter.watch("/workspace") as watch:
            assert (await anext(watch)).type == "init"
        assert server.stream.closed
    finally:
        await adapter.aclose()


def test_closing_a_sync_watch_releases_the_response() -> None:
    server = _Server([_INIT, {"type": "create", "path": "/workspace/a", "timestamp": 2}])
    adapter = FilesystemAdapterSync(
        ConnectionConfigSync(protocol="http", transport=httpx.MockTransport(server)), _ENDPOINT
    )
    try:
        watch = adapter.watch("/workspace")
        assert next(watch).type == "init"
        watch.close()
        assert server.stream.closed
    finally:
        adapter.close()


@pytest.mark.asyncio
async def test_identity_watch_uses_the_identity_route() -> None:
    server = _Server([_INIT, _ROOT_REMOVED])
    adapter = FilesystemAdapter(
        ConnectionConfig(protocol="http", transport=httpx.MockTransport(server)), _ENDPOINT
    )
    try:
        async with adapter.with_identity(1001, 1002).watch("/workspace") as watch:
            async for _ in watch:
                pass
        assert server.requests[0].url.path == "/v1/filesystem/1001/1002/files/watch"
    finally:
        await adapter.aclose()


def test_watch_is_an_optional_capability() -> None:
    config = ConnectionConfig(protocol="http")
    sync_config = ConnectionConfigSync(protocol="http")
    session = "12345678-1234-5678-1234-567812345678"
    assert isinstance(FilesystemAdapter(config, _ENDPOINT), WatchFilesystem)
    assert isinstance(FilesystemAdapterSync(sync_config, _ENDPOINT), WatchFilesystemSync)
    assert not isinstance(IsolatedFilesystemAdapter(config, _ENDPOINT, session), WatchFilesystem)
    assert not isinstance(
        IsolatedFilesystemAdapterSync(sync_config, _ENDPOINT, session), WatchFilesystemSync
    )
