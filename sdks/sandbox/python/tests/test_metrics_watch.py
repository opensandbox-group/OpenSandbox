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

import asyncio
from collections.abc import AsyncIterator, Iterator
from contextlib import aclosing, closing

import httpx
import pytest

from opensandbox.adapters.metrics_adapter import MetricsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxEndpoint, SandboxMetrics
from opensandbox.sandbox import Sandbox
from opensandbox.services import Metrics, StreamingMetrics
from opensandbox.sync.adapters.metrics_adapter import MetricsAdapterSync
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.sync.services import MetricsSync, StreamingMetricsSync


class _TrackingAsyncStream(httpx.AsyncByteStream):
    def __init__(
        self, chunks: list[bytes], *, hang_after_chunks: bool = False
    ) -> None:
        self._chunks = chunks
        self._hang_after_chunks = hang_after_chunks
        self.closed = False

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for chunk in self._chunks:
            yield chunk
        if self._hang_after_chunks:
            await asyncio.Future()

    async def aclose(self) -> None:
        self.closed = True


class _TrackingSyncStream(httpx.SyncByteStream):
    def __init__(self, chunks: list[bytes], *, infinite_tail: bool = False) -> None:
        self._chunks = chunks
        self._infinite_tail = infinite_tail
        self.closed = False

    def __iter__(self) -> Iterator[bytes]:
        yield from self._chunks
        while self._infinite_tail and not self.closed:
            yield (
                b'{"cpu_count":4,"cpu_used_pct":99.0,'
                b'"mem_total_mib":8192,"mem_used_mib":4096,"timestamp":9999}\n'
            )

    def close(self) -> None:
        self.closed = True


def _make_endpoint() -> SandboxEndpoint:
    return SandboxEndpoint(
        endpoint="localhost:44772",
        port=44772,
        headers={"X-EXECD-ACCESS-TOKEN": "tok-123"},
    )


@pytest.mark.asyncio
async def test_async_watch_metrics_parses_sse_and_ndjson_and_utf8_splits() -> None:
    note_utf8 = "状态正常🚀".encode()
    payload1 = (
        b"\xef\xbb\xbf: keepalive\n"
        b"event: metric\n"
        b"id: 1\n"
        b"retry: 1000\n"
        b'data: {"cpu_count":2,"cpu_used_pct":12.5,"mem_total_mib":1024,'
        b'"mem_used_mib":256,"timestamp":1000,"note":"'
        + note_utf8[:5]
    )
    payload2 = (
        note_utf8[5:]
        + b'","future_field":{"nested":true}}\n\n'
        b'{"error":"transient sampler failure"}\n'
        b'{"cpu_count":4,"cpu_used_pct":50.0,"mem_total_mib":2048,'
        b'"mem_used_mib":512,"timestamp":2000,"extra_metric":42}\n'
        b"data: {\n"
        b'data: "cpu_count": 8, "cpu_used_pct": 75.0,\n'
        b'data: "mem_total_mib": 4096, "mem_used_mib": 1024, "timestamp": 3000\n'
        b"data: }\n\n"
    )
    stream = _TrackingAsyncStream([payload1, payload2])
    captured_requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        captured_requests.append(request)
        return httpx.Response(
            200,
            headers={"Content-Type": "text/event-stream"},
            stream=stream,
        )

    cfg = ConnectionConfig(protocol="http", transport=httpx.MockTransport(handler))
    adapter = MetricsAdapter(cfg, _make_endpoint())

    got = [m async for m in adapter.watch_metrics("sbx-1")]

    assert len(captured_requests) == 1
    assert captured_requests[0].url.path == "/metrics/watch"
    assert captured_requests[0].headers["accept"] == "text/event-stream"
    assert captured_requests[0].headers["x-execd-access-token"] == "tok-123"
    assert stream.closed is True

    assert [m.cpu_count for m in got] == [2.0, 4.0, 8.0]
    assert [m.cpu_used_percentage for m in got] == [12.5, 50.0, 75.0]
    assert [m.memory_total_in_mib for m in got] == [1024.0, 2048.0, 4096.0]
    assert [m.memory_used_in_mib for m in got] == [256.0, 512.0, 1024.0]
    assert [m.timestamp for m in got] == [1000, 2000, 3000]


@pytest.mark.asyncio
async def test_async_watch_metrics_closes_stream_on_early_break_and_cancel() -> None:
    chunks = [
        b'{"cpu_count":2,"cpu_used_pct":10.0,"mem_total_mib":1024,"mem_used_mib":128,"timestamp":1}\n',
        b'{"cpu_count":2,"cpu_used_pct":20.0,"mem_total_mib":1024,"mem_used_mib":256,"timestamp":2}\n',
    ]
    early_stream = _TrackingAsyncStream(chunks, hang_after_chunks=True)

    cfg = ConnectionConfig(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                200, headers={"Content-Type": "text/event-stream"}, stream=early_stream
            )
        ),
    )
    adapter = MetricsAdapter(cfg, _make_endpoint())

    seen = []
    async with aclosing(adapter.watch_metrics()) as it:
        async for m in it:
            seen.append(m.timestamp)
            break

    assert seen == [1]
    assert early_stream.closed is True

    cancel_stream = _TrackingAsyncStream(chunks[:1], hang_after_chunks=True)
    cfg_cancel = ConnectionConfig(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                stream=cancel_stream,
            )
        ),
    )
    adapter_cancel = MetricsAdapter(cfg_cancel, _make_endpoint())
    first_received = asyncio.Event()

    async def _consume() -> None:
        async for _ in adapter_cancel.watch_metrics():
            first_received.set()

    task = asyncio.create_task(_consume())
    await first_received.wait()
    await asyncio.sleep(0)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert cancel_stream.closed is True


@pytest.mark.asyncio
@pytest.mark.parametrize("status_code", [401, 500])
async def test_async_watch_metrics_raises_api_exception_on_http_error(
    status_code: int,
) -> None:
    cfg = ConnectionConfig(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                status_code,
                json={"code": "RUNTIME_ERROR", "message": "metrics unavailable"},
            )
        ),
    )
    adapter = MetricsAdapter(cfg, _make_endpoint())

    with pytest.raises(SandboxApiException) as exc_info:
        async for _ in adapter.watch_metrics("sbx-err"):
            pass

    assert exc_info.value.status_code == status_code
    assert "metrics unavailable" in str(exc_info.value)


def test_sync_watch_metrics_parses_sse_ndjson_and_closes_on_break() -> None:
    stream = _TrackingSyncStream(
        [
            b'data: {"cpu_count":1,"cpu_used_pct":5.5,"mem_total_mib":512,"mem_used_mib":64,"timestamp":10,"extra":"ok"}\n\n',
            b'{"cpu_count":2,"cpu_used_pct":15.5,"mem_total_mib":512,"mem_used_mib":128,"timestamp":20}\n',
        ],
        infinite_tail=True,
    )
    cfg = ConnectionConfigSync(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                200, headers={"Content-Type": "text/event-stream"}, stream=stream
            )
        ),
    )
    adapter = MetricsAdapterSync(cfg, _make_endpoint())

    got = []
    with closing(adapter.watch_metrics("sbx-sync")) as it:
        for m in it:
            got.append(m)
            if len(got) == 2:
                break

    assert stream.closed is True
    assert [m.timestamp for m in got] == [10, 20]
    assert [m.cpu_count for m in got] == [1.0, 2.0]


def test_sync_watch_metrics_raises_api_exception_on_http_error() -> None:
    cfg = ConnectionConfigSync(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                401,
                json={"code": "UNAUTHORIZED", "message": "invalid token"},
            )
        ),
    )
    adapter = MetricsAdapterSync(cfg, _make_endpoint())

    with pytest.raises(SandboxApiException) as exc_info:
        list(adapter.watch_metrics("sbx-401"))

    assert exc_info.value.status_code == 401
    assert "invalid token" in str(exc_info.value)


@pytest.mark.asyncio
async def test_async_sandbox_watch_metrics_guards_get_only_service() -> None:
    sample = SandboxMetrics(
        cpu_count=2.0,
        cpu_used_percentage=10.0,
        memory_total_in_mib=512.0,
        memory_used_in_mib=64.0,
        timestamp=123,
    )

    class _GetOnlyMetrics:
        async def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
            assert sandbox_id == "sbx-legacy-async"
            return sample

    class _NullWatchMetrics(_GetOnlyMetrics):
        watch_metrics = None

    class _CustomStreamingMetrics:
        def __init__(self) -> None:
            self.watched_ids: list[str] = []

        async def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
            return sample

        async def watch_metrics(
            self, sandbox_id: str = ""
        ) -> AsyncIterator[SandboxMetrics]:
            self.watched_ids.append(sandbox_id)
            yield sample

    cfg = ConnectionConfig(
        protocol="http",
        transport=httpx.MockTransport(lambda _req: httpx.Response(200, json={})),
    )
    builtin = MetricsAdapter(cfg, _make_endpoint())
    try:
        assert isinstance(builtin, StreamingMetrics)
        assert Metrics in StreamingMetrics.__mro__
    finally:
        await builtin._httpx_client.aclose()
        await builtin._sse_client.aclose()

    legacy_service: Metrics = _GetOnlyMetrics()
    assert not isinstance(legacy_service, StreamingMetrics)

    sandbox = object.__new__(Sandbox)
    sandbox.id = "sbx-legacy-async"
    sandbox._metrics_service = legacy_service

    assert await sandbox.get_metrics() == sample
    with pytest.raises(
        NotImplementedError,
        match="The selected metrics adapter does not support streaming metrics",
    ):
        sandbox.watch_metrics()

    sandbox._metrics_service = _NullWatchMetrics()
    with pytest.raises(
        NotImplementedError,
        match="The selected metrics adapter does not support streaming metrics",
    ):
        sandbox.watch_metrics()

    streaming_service = _CustomStreamingMetrics()
    assert isinstance(streaming_service, StreamingMetrics)
    sandbox._metrics_service = streaming_service
    got = [m async for m in sandbox.watch_metrics()]
    assert got == [sample]
    assert streaming_service.watched_ids == ["sbx-legacy-async"]


def test_sync_sandbox_watch_metrics_guards_custom_get_only_metrics_service() -> None:
    sample = SandboxMetrics(
        cpu_count=4.0,
        cpu_used_percentage=25.0,
        memory_total_in_mib=1024.0,
        memory_used_in_mib=256.0,
        timestamp=456,
    )

    class _GetOnlyMetricsSync:
        def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
            assert sandbox_id == "sbx-legacy-sync"
            return sample

    class _NullWatchMetricsSync(_GetOnlyMetricsSync):
        watch_metrics = None

    class _CustomStreamingMetricsSync:
        def __init__(self) -> None:
            self.watched_ids: list[str] = []

        def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
            return sample

        def watch_metrics(self, sandbox_id: str = "") -> Iterator[SandboxMetrics]:
            self.watched_ids.append(sandbox_id)
            yield sample

    cfg = ConnectionConfigSync(
        protocol="http",
        transport=httpx.MockTransport(lambda _req: httpx.Response(200, json={})),
    )
    builtin = MetricsAdapterSync(cfg, _make_endpoint())
    try:
        assert isinstance(builtin, StreamingMetricsSync)
        assert MetricsSync in StreamingMetricsSync.__mro__
    finally:
        builtin._httpx_client.close()
        builtin._sse_client.close()

    legacy_service: MetricsSync = _GetOnlyMetricsSync()
    assert not isinstance(legacy_service, StreamingMetricsSync)

    sandbox = object.__new__(SandboxSync)
    sandbox.id = "sbx-legacy-sync"
    sandbox._metrics_service = legacy_service

    assert sandbox.get_metrics() == sample
    with pytest.raises(
        NotImplementedError,
        match="The selected metrics adapter does not support streaming metrics",
    ):
        sandbox.watch_metrics()

    sandbox._metrics_service = _NullWatchMetricsSync()
    with pytest.raises(
        NotImplementedError,
        match="The selected metrics adapter does not support streaming metrics",
    ):
        sandbox.watch_metrics()

    streaming_service = _CustomStreamingMetricsSync()
    assert isinstance(streaming_service, StreamingMetricsSync)
    sandbox._metrics_service = streaming_service
    assert list(sandbox.watch_metrics()) == [sample]
    assert streaming_service.watched_ids == ["sbx-legacy-sync"]


@pytest.mark.asyncio
async def test_watch_metrics_buffers_multiline_sse_split_scalar_and_nested_object() -> (
    None
):
    multiline_payload = (
        b"data: {\n"
        b'data:   "cpu_used_pct": 12.5,\n'
        b'data:   "mem_total_mib": 1024,\n'
        b'data:   "mem_used_mib": 256,\n'
        b'data:   "timestamp": 4000,\n'
        b'data:   "cpu_count":\n'
        b"data:   2\n"
        b"data: }\n\n"
        b"data: {\n"
        b'data:   "cpu_count": 4,\n'
        b'data:   "cpu_used_pct": 50.0,\n'
        b'data:   "mem_total_mib": 2048,\n'
        b'data:   "mem_used_mib": 512,\n'
        b'data:   "timestamp": 5000,\n'
        b'data:   "future_field":\n'
        b'data:   {"nested": true}\n'
        b"data: }"
    )

    async_stream = _TrackingAsyncStream([multiline_payload])
    async_cfg = ConnectionConfig(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                stream=async_stream,
            )
        ),
    )
    async_adapter = MetricsAdapter(async_cfg, _make_endpoint())
    try:
        async_got = [m async for m in async_adapter.watch_metrics("sbx-multiline")]
    finally:
        await async_adapter._httpx_client.aclose()
        await async_adapter._sse_client.aclose()

    assert [(m.cpu_count, m.timestamp) for m in async_got] == [(2.0, 4000), (4.0, 5000)]

    sync_stream = _TrackingSyncStream([multiline_payload])
    sync_cfg = ConnectionConfigSync(
        protocol="http",
        transport=httpx.MockTransport(
            lambda _req: httpx.Response(
                200,
                headers={"Content-Type": "text/event-stream"},
                stream=sync_stream,
            )
        ),
    )
    sync_adapter = MetricsAdapterSync(sync_cfg, _make_endpoint())
    try:
        sync_got = list(sync_adapter.watch_metrics("sbx-multiline"))
    finally:
        sync_adapter._httpx_client.close()
        sync_adapter._sse_client.close()

    assert [(m.cpu_count, m.timestamp) for m in sync_got] == [(2.0, 4000), (4.0, 5000)]
