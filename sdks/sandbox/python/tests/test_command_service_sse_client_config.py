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
import concurrent.futures
import socket
import threading
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import AsyncMock, Mock

import httpcore
import httpx
import pytest

from opensandbox import transport as transport_module
from opensandbox._httpx import NonClosingAsyncTransport
from opensandbox.adapters.command_adapter import CommandsAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxTimeoutException
from opensandbox.internal.readiness import ReadinessBudget
from opensandbox.models.execd import ExecutionHandlers, RunCommandOpts
from opensandbox.models.execd_sync import ExecutionHandlersSync
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync
from opensandbox.transport import (
    SSE_READ_TIMEOUT_FLOOR_SECONDS,
    RetryAsyncTransport,
    RetryPolicy,
    RetrySyncTransport,
)

_SSE_BODY = (
    b'data: {"type":"init","text":"exec-1","timestamp":1}\n\n'
    b'data: {"type":"execution_complete","timestamp":2,"execution_time":1}\n\n'
)


def _wake_then_stream_handler(calls: list[str]):
    """First /command answer is a gateway wake timeout, then the SSE stream."""

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request.url.path)
        if len(calls) == 1:
            return httpx.Response(
                503,
                headers={"OpenSandbox-Wake": "expired", "Retry-After": "0"},
                json={"code": "sandbox_wake_timeout", "message": "restore in progress"},
            )
        return httpx.Response(
            200, headers={"Content-Type": "text/event-stream"}, content=_SSE_BODY
        )

    return handler


def test_sse_client_has_event_stream_headers_and_bounded_read_timeout() -> None:
    cfg = ConnectionConfig(protocol="http")
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    sse_client = adapter._sse_client
    assert sse_client is not None
    assert sse_client.headers.get("Accept") == "text/event-stream"
    # The read timeout is an idle limit: with the default 30 s request timeout
    # it equals the floor, so a stream that stops sending (pings included)
    # fails instead of blocking forever.
    assert sse_client.timeout.read == SSE_READ_TIMEOUT_FLOOR_SECONDS
    assert sse_client.timeout.connect == 30.0
    assert sse_client.timeout.write == 30.0
    assert sse_client.timeout.pool is None


@pytest.mark.parametrize(
    ("request_timeout", "expected_read"),
    [(timedelta(seconds=5), 30.0), (timedelta(seconds=60), 60.0)],
)
def test_sse_read_timeout_is_request_timeout_with_a_floor(
    request_timeout: timedelta, expected_read: float
) -> None:
    """A short request_timeout must not cut a healthy stream between execd's
    3-second pings; a longer one is honored as is."""
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    async_adapter = CommandsAdapter(
        ConnectionConfig(protocol="http", request_timeout=request_timeout), endpoint
    )
    sync_adapter = CommandsAdapterSync(
        ConnectionConfigSync(protocol="http", request_timeout=request_timeout), endpoint
    )

    assert async_adapter._sse_client.timeout.read == expected_read
    assert sync_adapter._sse_client.timeout.read == expected_read
    assert async_adapter._sse_client.timeout.connect == request_timeout.total_seconds()
    assert sync_adapter._sse_client.timeout.connect == request_timeout.total_seconds()


def _silent_stream_handler(request: httpx.Request) -> httpx.Response:
    """execd accepted the connection but never answered: httpx raises
    ReadTimeout once the read timeout elapses."""
    raise httpx.ReadTimeout("timed out", request=request)


@pytest.mark.asyncio
async def test_run_raises_timeout_when_stream_stays_silent() -> None:
    cfg = ConnectionConfig(
        protocol="http", transport=httpx.MockTransport(_silent_stream_handler)
    )
    adapter = CommandsAdapter(cfg, SandboxEndpoint(endpoint="localhost:44772"))

    with pytest.raises(SandboxTimeoutException):
        await adapter.run("echo hi")


def test_sync_run_raises_timeout_when_stream_stays_silent() -> None:
    cfg = ConnectionConfigSync(
        protocol="http", transport=httpx.MockTransport(_silent_stream_handler)
    )
    adapter = CommandsAdapterSync(cfg, SandboxEndpoint(endpoint="localhost:44772"))

    with pytest.raises(SandboxTimeoutException):
        adapter.run("echo hi")


@pytest.fixture
def silent_server():
    """A server that accepts the connection and never answers: the paused
    sandbox case. Yields its endpoint; closes on teardown."""
    server = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    server.bind(("127.0.0.1", 0))
    server.listen(4)
    held: list[socket.socket] = []
    stop = threading.Event()

    def accept_and_hold() -> None:
        server.settimeout(0.05)
        while not stop.is_set():
            try:
                conn, _ = server.accept()
            except (TimeoutError, OSError):
                continue
            held.append(conn)

    thread = threading.Thread(target=accept_and_hold, daemon=True)
    thread.start()
    try:
        yield f"127.0.0.1:{server.getsockname()[1]}"
    finally:
        stop.set()
        thread.join(1)
        for conn in held:
            conn.close()
        server.close()


@pytest.mark.asyncio
async def test_run_times_out_when_the_sandbox_never_answers(
    silent_server: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(transport_module, "SSE_READ_TIMEOUT_FLOOR_SECONDS", 0.3)
    cfg = ConnectionConfig(protocol="http", request_timeout=timedelta(milliseconds=100))
    adapter = CommandsAdapter(cfg, SandboxEndpoint(endpoint=silent_server))

    # The outer wait_for is a watchdog: if the read timeout regressed to None
    # the test fails here instead of hanging until the CI job limit.
    with pytest.raises(SandboxTimeoutException) as excinfo:
        await asyncio.wait_for(adapter.run("echo hi"), timeout=5)
    assert isinstance(excinfo.value.__cause__, httpx.ReadTimeout)


def test_sync_run_times_out_when_the_sandbox_never_answers(
    silent_server: str, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(transport_module, "SSE_READ_TIMEOUT_FLOOR_SECONDS", 0.3)
    cfg = ConnectionConfigSync(
        protocol="http", request_timeout=timedelta(milliseconds=100)
    )
    adapter = CommandsAdapterSync(cfg, SandboxEndpoint(endpoint=silent_server))

    # Same watchdog as the async test: a regression to an unbounded read must
    # fail within 5 seconds, not hang the suite. The executor is shut down
    # without waiting, so a worker still blocked on the socket does not hold
    # the test; the fixture's teardown closes that connection and releases it.
    pool = concurrent.futures.ThreadPoolExecutor(max_workers=1)
    future = pool.submit(adapter.run, "echo hi")
    try:
        with pytest.raises(SandboxTimeoutException) as excinfo:
            future.result(timeout=5)
    finally:
        pool.shutdown(wait=False)
    assert isinstance(excinfo.value.__cause__, httpx.ReadTimeout)


@pytest.mark.parametrize("case", ["background", "foreground", "read_timeout"])
def test_sync_readiness_streams_commands_before_eof(monkeypatch, case) -> None:
    output = []
    closed = threading.Event()

    def events():
        try:
            yield b'data: {"type":"stdout","text":"first","timestamp":1}\n\n'
            if case == "read_timeout":
                raise httpcore.ReadTimeout("read stalled")
            if case == "foreground":
                assert output == ["first"]
            yield _SSE_BODY
            if case == "background":
                raise httpcore.RemoteProtocolError("missing chunked terminator")
            yield b'data: {"type":"stdout","text":"tail","timestamp":3}\n\n'
        finally:
            closed.set()

    def respond(self, request):
        return httpcore.Response(
            200, headers={"Content-Type": "text/event-stream"}, content=events()
        )

    monkeypatch.setattr(httpcore.ConnectionPool, "handle_request", respond)
    cfg = ConnectionConfigSync(protocol="http").with_transport_if_missing()
    adapter = CommandsAdapterSync(cfg, SandboxEndpoint(endpoint="localhost:44772"))
    budget = ReadinessBudget(timedelta(seconds=5), timedelta(milliseconds=10))

    def run():
        return adapter.run(
            "echo first",
            opts=RunCommandOpts(background=case == "background"),
            handlers=ExecutionHandlersSync(on_stdout=lambda msg: output.append(msg.text)),
        )

    try:
        if case == "read_timeout":
            with pytest.raises(SandboxTimeoutException):
                budget.run_sync(run)
        else:
            assert budget.run_sync(run).complete is not None
        assert output == (["first", "tail"] if case == "foreground" else ["first"])
        assert closed.is_set()
    finally:
        adapter.close()
        cfg.close_transport_if_owned()


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [True, False], ids=["sync", "async"])
@pytest.mark.parametrize(
    ("prefix", "terminal", "exit_code"),
    [
        (b"", b'{"type":"execution_complete","timestamp":2,"exit_code":0}', 0),
        (
            b"data: ",
            b'{"type":"error","timestamp":2,"error":{"ename":"CommandExecError","evalue":"7","exit_code":7}}',
            7,
        ),
    ],
    ids=["success", "failure"],
)
async def test_foreground_closes_response_after_explicit_exit(
    sync: bool, prefix: bytes, terminal: bytes, exit_code: int
) -> None:
    """The client must close the response while the HTTP terminator is withheld."""
    disconnected = threading.Event()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_POST(self) -> None:
            if self.path != "/command":
                self.send_error(404)
                return
            self.rfile.read(int(self.headers["Content-Length"]))
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            output = b'{"type":"stdout","text":"out","timestamp":1}\n\n'
            for chunk in (prefix + output + prefix + terminal + b"\n", b"\n"):
                self.wfile.write(b"%x\r\n" % len(chunk) + chunk + b"\r\n")
            self.wfile.flush()
            self.close_connection = True
            self.connection.settimeout(3)
            if not self.connection.recv(1):
                disconnected.set()

    with HTTPServer(("127.0.0.1", 0), Handler) as server:
        server.timeout = 5
        thread = threading.Thread(target=server.handle_request, daemon=True)
        thread.start()
        endpoint = SandboxEndpoint(endpoint=f"127.0.0.1:{server.server_port}")
        try:
            if sync:
                callback = Mock()
                handlers = ExecutionHandlersSync(
                    on_execution_complete=callback, on_error=callback
                )
                with httpx.HTTPTransport() as transport:
                    adapter = CommandsAdapterSync(
                        ConnectionConfigSync(transport=transport), endpoint
                    )
                    execution = adapter.run("cmd", handlers=handlers)
                    assert disconnected.wait(3)
                callback.assert_called_once_with(execution.error or execution.complete)
            else:
                callback = AsyncMock()
                handlers = ExecutionHandlers(
                    on_execution_complete=callback, on_error=callback
                )
                async with httpx.AsyncHTTPTransport() as transport:
                    adapter = CommandsAdapter(
                        ConnectionConfig(transport=transport), endpoint
                    )
                    execution = await adapter.run("cmd", handlers=handlers)
                    assert await asyncio.to_thread(disconnected.wait, 3)
                callback.assert_awaited_once_with(execution.error or execution.complete)

            assert execution.exit_code == exit_code
            assert execution.text == "out"
        finally:
            thread.join(timeout=6)


def test_sse_client_keeps_only_wake_retry() -> None:
    """
    SSE bootstraps must not go through the general retries: a caller that
    opts into non-idempotent status retries would otherwise trigger
    duplicate execution. The wake-timeout retry stays, since the gateway
    never forwarded a request it answered with a wake timeout.
    """
    cfg = ConnectionConfig(protocol="http").with_transport_if_missing()
    endpoint = SandboxEndpoint(endpoint="localhost:44772", port=44772)
    adapter = CommandsAdapter(cfg, endpoint)

    client_proxy = adapter._httpx_client._transport
    sse_proxy = adapter._sse_client._transport
    assert isinstance(client_proxy, NonClosingAsyncTransport)
    assert isinstance(sse_proxy, NonClosingAsyncTransport)
    client_transport = client_proxy.inner
    sse_transport = sse_proxy.inner
    assert isinstance(client_transport, RetryAsyncTransport)
    assert isinstance(sse_transport, RetryAsyncTransport)
    assert sse_transport is not client_transport
    assert sse_transport.inner is client_transport.inner


@pytest.mark.asyncio
async def test_run_retries_gateway_wake_timeout() -> None:
    calls: list[str] = []
    transport = RetryAsyncTransport(
        httpx.MockTransport(_wake_then_stream_handler(calls)), RetryPolicy()
    )
    cfg = ConnectionConfig(protocol="http", transport=transport)
    adapter = CommandsAdapter(cfg, SandboxEndpoint(endpoint="localhost:44772"))

    execution = await adapter.run("echo hi")

    assert execution.id == "exec-1"
    assert calls == ["/command", "/command"]


def test_sync_run_retries_gateway_wake_timeout() -> None:
    calls: list[str] = []
    transport = RetrySyncTransport(
        httpx.MockTransport(_wake_then_stream_handler(calls)), RetryPolicy()
    )
    cfg = ConnectionConfigSync(protocol="http", transport=transport)
    adapter = CommandsAdapterSync(cfg, SandboxEndpoint(endpoint="localhost:44772"))

    execution = adapter.run("echo hi")

    assert execution.id == "exec-1"
    assert calls == ["/command", "/command"]
