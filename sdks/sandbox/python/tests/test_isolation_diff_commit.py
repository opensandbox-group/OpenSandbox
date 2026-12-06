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
"""Tests for isolated session diff and commit (async and sync adapters)."""

from __future__ import annotations

import json

import httpx
import pytest

from opensandbox.adapters.isolated_adapter import IsolatedSessionsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import InvalidArgumentException, SandboxApiException
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedWorkspaceSpec,
)
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.isolated_adapter import IsolatedSessionsAdapterSync


class _TrackableAsyncByteStream(httpx.AsyncByteStream):
    def __init__(self, chunks: list[bytes]) -> None:
        self._chunks = chunks
        self.closed = False

    async def __aiter__(self):
        for chunk in self._chunks:
            yield chunk

    async def aclose(self) -> None:
        self.closed = True


class _TrackableSyncByteStream(httpx.SyncByteStream):
    def __init__(self, chunks: list[bytes]) -> None:
        self._chunks = chunks
        self.closed = False

    def __iter__(self):
        yield from self._chunks

    def close(self) -> None:
        self.closed = True


@pytest.mark.asyncio
async def test_async_diff_stream_cleanup_proxy_headers_and_commit() -> None:
    seen_requests: list[httpx.Request] = []
    stream_holder: list[_TrackableAsyncByteStream] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen_requests.append(request)
        if request.method == "POST" and request.url.path.endswith(
            "/v1/isolated/session"
        ):
            return httpx.Response(
                201,
                json={"session_id": "sess-async-1"},
            )
        if request.method == "GET" and request.url.path.endswith(
            "/v1/isolated/session/sess-async-1/diff"
        ):
            path_q = request.url.params.get("path")
            if path_q == "/too-large":
                return httpx.Response(
                    413,
                    json={
                        "code": "PAYLOAD_TOO_LARGE",
                        "message": "diff exceeds max bytes",
                    },
                )
            stream = _TrackableAsyncByteStream([b"chunk-1-", b"chunk-2"])
            stream_holder.append(stream)
            return httpx.Response(
                200,
                headers={"Content-Type": "application/gzip"},
                stream=stream,
            )
        if request.method == "POST" and request.url.path.endswith(
            "/v1/isolated/session/sess-async-1/commit"
        ):
            body = json.loads(request.content.decode("utf-8"))
            if body.get("paths") == ["/busy"]:
                return httpx.Response(
                    409,
                    json={"code": "SESSION_BUSY", "message": "background run active"},
                )
            return httpx.Response(
                200,
                json={
                    "committed_paths": body.get("paths") or ["/workspace"],
                    "files_written": 4,
                    "entries_deleted": 2,
                    "upper_reset": bool(body.get("reset_upper_after")),
                },
            )
        return httpx.Response(404)

    cfg = ConnectionConfig(
        domain="proxy.example.com",
        api_key="server-api-key",
        use_server_proxy=True,
        transport=httpx.MockTransport(handler),
    )
    endpoint = SandboxEndpoint(
        endpoint="proxy.example.com/sandboxes/sbx-1/proxy/44772",
        headers={"X-EXECD-ACCESS-TOKEN": "execd-token"},
    )
    adapter = IsolatedSessionsAdapter(cfg, endpoint)
    session = await adapter.create(
        CreateIsolatedSessionRequest(
            workspace=IsolatedWorkspaceSpec(path="/workspace", mode="overlay")
        )
    )

    # Full diff via session handle forwards server proxy API key + execd token + path query.
    archive = await session.diff(path="/workspace")
    assert archive == b"chunk-1-chunk-2"
    diff_req = seen_requests[-1]
    assert diff_req.headers.get("OPEN-SANDBOX-API-KEY") == "server-api-key"
    assert diff_req.headers.get("X-EXECD-ACCESS-TOKEN") == "execd-token"
    assert diff_req.headers.get("Accept") == "application/gzip"
    assert diff_req.url.params.get("path") == "/workspace"
    assert stream_holder[-1].closed is True

    # Early break out of async diff_stream closes underlying httpx stream via aclose().
    gen = session.diff_stream()
    first = await anext(gen)
    assert first == b"chunk-1-"
    await gen.aclose()
    assert stream_holder[-1].closed is True

    # Commit via session handle.
    result = await session.commit(paths=["/workspace"], reset_upper_after=True)
    assert result.committed_paths == ["/workspace"]
    assert result.files_written == 4
    assert result.entries_deleted == 2
    assert result.upper_reset is True

    # 413 and 409 error mapping.
    with pytest.raises(SandboxApiException) as exc_413:
        await adapter.diff("sess-async-1", path="/too-large")
    assert exc_413.value.status_code == 413

    with pytest.raises(SandboxApiException) as exc_409:
        await adapter.commit("sess-async-1", paths=["/busy"])
    assert exc_409.value.status_code == 409

    with pytest.raises(InvalidArgumentException):
        adapter.diff_stream("  ")
    with pytest.raises(InvalidArgumentException):
        await adapter.commit("")


def test_sync_diff_stream_cleanup_proxy_headers_and_commit() -> None:
    seen_requests: list[httpx.Request] = []
    stream_holder: list[_TrackableSyncByteStream] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen_requests.append(request)
        if request.method == "POST" and request.url.path.endswith(
            "/v1/isolated/session"
        ):
            return httpx.Response(201, json={"session_id": "sess-sync-1"})
        if request.method == "GET" and request.url.path.endswith(
            "/v1/isolated/session/sess-sync-1/diff"
        ):
            stream = _TrackableSyncByteStream([b"sync-1-", b"sync-2"])
            stream_holder.append(stream)
            return httpx.Response(
                200,
                headers={"Content-Type": "application/gzip"},
                stream=stream,
            )
        if request.method == "POST" and request.url.path.endswith(
            "/v1/isolated/session/sess-sync-1/commit"
        ):
            body = json.loads(request.content.decode("utf-8"))
            return httpx.Response(
                200,
                json={
                    "committed_paths": ["/workspace"],
                    "files_written": 1,
                    "entries_deleted": 0,
                    "upper_reset": bool(body.get("reset_upper_after")),
                },
            )
        return httpx.Response(404)

    cfg = ConnectionConfigSync(
        domain="proxy.example.com",
        api_key="sync-api-key",
        use_server_proxy=True,
        transport=httpx.MockTransport(handler),
    )
    endpoint = SandboxEndpoint(
        endpoint="proxy.example.com/sandboxes/sbx-1/proxy/44772",
        headers={"X-EXECD-ACCESS-TOKEN": "execd-sync-token"},
    )
    adapter = IsolatedSessionsAdapterSync(cfg, endpoint)
    session = adapter.create(
        CreateIsolatedSessionRequest(
            workspace=IsolatedWorkspaceSpec(path="/workspace", mode="overlay")
        )
    )

    assert session.diff(path="/workspace") == b"sync-1-sync-2"
    assert seen_requests[-1].headers.get("OPEN-SANDBOX-API-KEY") == "sync-api-key"
    assert stream_holder[-1].closed is True

    it = session.diff_stream()
    assert next(it) == b"sync-1-"
    it.close()
    assert stream_holder[-1].closed is True

    res = session.commit(reset_upper_after=False)
    assert res.committed_paths == ["/workspace"]
    assert res.files_written == 1
    assert res.upper_reset is False


def test_generated_isolated_session_diff_returns_file_on_200() -> None:
    from uuid import UUID

    from opensandbox.api.execd.api.isolated_execution import isolated_session_diff
    from opensandbox.api.execd.client import Client
    from opensandbox.api.execd.types import File

    def handler(request: httpx.Request) -> httpx.Response:
        assert (
            request.url.path
            == "/v1/isolated/session/00000000-0000-0000-0000-000000000001/diff"
        )
        return httpx.Response(
            200,
            headers={"Content-Type": "application/gzip"},
            content=b"raw-tar-gz",
        )

    client = Client(
        base_url="http://localhost:44772",
        raise_on_unexpected_status=True,
        httpx_args={"transport": httpx.MockTransport(handler)},
    )
    parsed = isolated_session_diff.sync(
        UUID("00000000-0000-0000-0000-000000000001"),
        client=client,
        path="/workspace",
    )
    assert isinstance(parsed, File)
    assert parsed.payload.read() == b"raw-tar-gz"
