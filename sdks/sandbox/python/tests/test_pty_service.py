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
"""
Unit and real local WebSocket loopback integration tests for async and sync PTY services.
"""

from __future__ import annotations

import asyncio
import json
import struct
import threading
from http import HTTPStatus
from typing import Any
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest
import websockets.asyncio.server as ws_server
from websockets.datastructures import Headers as WSHeaders
from websockets.http11 import Response as WSResponse
from websockets.typing import Subprotocol

from opensandbox.adapters.pty_adapter import PtyAdapter
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxInternalException,
)
from opensandbox.models.pty import (
    BIN_REPLAY,
    BIN_STDERR,
    BIN_STDIN,
    BIN_STDOUT,
    PTY_WEBSOCKET_PROTOCOL,
    WS_CLOSE_TAKEN_OVER,
    PtyConnectedFrame,
    PtyErrorFrame,
    PtyExitFrame,
    PtyOutputFrame,
    PtyPongFrame,
)
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sandbox import Sandbox
from opensandbox.services.pty import UnavailablePtyService
from opensandbox.sync.adapters.pty_adapter import PtyAdapterSync
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.sync.services.pty import UnavailablePtyServiceSync


def _pty_rest_handler(request: httpx.Request, captured: list[httpx.Request]) -> httpx.Response:
    captured.append(request)
    path = request.url.path
    if request.method == "POST" and path.endswith("/pty"):
        return httpx.Response(
            201,
            json={"session_id": "pty-abc"},
            request=request,
        )
    if request.method == "GET" and path.endswith("/pty/pty-abc"):
        return httpx.Response(
            200,
            json={"session_id": "pty-abc", "running": True, "output_offset": 512},
            request=request,
        )
    if request.method == "GET" and path.endswith("/pty/missing"):
        return httpx.Response(
            404,
            json={"code": "CONTEXT_NOT_FOUND", "message": "pty session missing not found"},
            request=request,
        )
    if request.method == "DELETE" and path.endswith("/pty/pty-abc"):
        return httpx.Response(200, content=b"", request=request)
    if request.method == "DELETE" and path.endswith("/pty/missing"):
        return httpx.Response(
            404,
            json={"code": "CONTEXT_NOT_FOUND", "message": "pty session missing not found"},
            request=request,
        )
    if request.method == "DELETE" and path.endswith("/pty/windows"):
        return httpx.Response(
            501,
            json={
                "code": "NOT_SUPPORTED",
                "message": "pty sessions are not supported on this platform",
            },
            request=request,
        )
    return httpx.Response(405, request=request)


class _AsyncMockTransport(httpx.AsyncBaseTransport):
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        await request.aread()
        return _pty_rest_handler(request, self.requests)


class _SyncMockTransport(httpx.BaseTransport):
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        request.read()
        return _pty_rest_handler(request, self.requests)


@pytest.mark.asyncio
async def test_async_pty_rest_lifecycle_and_proxy_headers() -> None:
    transport = _AsyncMockTransport()
    adapter = PtyAdapter(
        ConnectionConfig(
            api_key="tenant-key",
            protocol="http",
            transport=transport,
            use_server_proxy=True,
        ),
        SandboxEndpoint(
            endpoint="proxy.example.com/sandboxes/sbx-1/proxy/44772",
            headers={"X-EXECD-ACCESS-TOKEN": "execd-tok"},
        ),
    )
    try:
        created = await adapter.create(cwd="/workspace", command="bash -i")
        assert created.session_id == "pty-abc"
        body = json.loads(transport.requests[0].content.decode("utf-8"))
        assert body == {"cwd": "/workspace", "command": "bash -i"}
        req_headers = {k.lower(): v for k, v in transport.requests[0].headers.items()}
        assert req_headers["open-sandbox-api-key"] == "tenant-key"
        assert req_headers["x-execd-access-token"] == "execd-tok"

        status = await adapter.get_status("pty-abc")
        assert status.session_id == "pty-abc"
        assert status.running is True
        assert status.output_offset == 512

        with pytest.raises(SandboxApiException) as exc_404:
            await adapter.get_status("missing")
        assert exc_404.value.status_code == 404
        assert exc_404.value.error is not None
        assert exc_404.value.error.code == "CONTEXT_NOT_FOUND"

        await adapter.delete("pty-abc")

        with pytest.raises(SandboxApiException) as del_404:
            await adapter.delete("missing")
        assert del_404.value.status_code == 404
        assert del_404.value.error is not None
        assert del_404.value.error.code == "CONTEXT_NOT_FOUND"

        with pytest.raises(SandboxApiException) as del_501:
            await adapter.delete("windows")
        assert del_501.value.status_code == 501
        assert del_501.value.error is not None
        assert del_501.value.error.code == "NOT_SUPPORTED"
    finally:
        await adapter._httpx_client.aclose()


def test_sync_pty_rest_lifecycle_and_direct_mode_strips_api_key() -> None:
    transport = _SyncMockTransport()
    adapter = PtyAdapterSync(
        ConnectionConfigSync(
            api_key="tenant-key",
            protocol="http",
            headers={"Open-Sandbox-Api-Key": "leaked-config-key"},
            transport=transport,
            use_server_proxy=False,
        ),
        SandboxEndpoint(
            endpoint="10.0.0.5:44772",
            headers={
                "X-EXECD-ACCESS-TOKEN": "execd-tok",
                "OPEN-SANDBOX-API-KEY": "leaked-endpoint-key",
            },
        ),
    )
    try:
        created = adapter.create(cwd="/tmp")
        assert created.session_id == "pty-abc"
        req_headers = {k.lower(): v for k, v in transport.requests[0].headers.items()}
        assert "open-sandbox-api-key" not in req_headers
        assert req_headers["x-execd-access-token"] == "execd-tok"

        status = adapter.get_status("pty-abc")
        assert status.output_offset == 512
        adapter.delete("pty-abc")

        with pytest.raises(SandboxApiException) as del_501:
            adapter.delete("windows")
        assert del_501.value.status_code == 501
        assert del_501.value.error is not None
        assert del_501.value.error.code == "NOT_SUPPORTED"
    finally:
        adapter._httpx_client.close()


@pytest.mark.asyncio
async def test_async_pty_websocket_loopback_frames_takeover_and_redirect_guard() -> None:
    recorded_handshakes: list[tuple[str, dict[str, str], str]] = []
    evil_redirect_headers: list[dict[str, str]] = []

    async def evil_process_request(
        connection: ws_server.ServerConnection, request: Any
    ) -> WSResponse | None:
        del connection
        evil_redirect_headers.append({k.lower(): v for k, v in request.headers.items()})
        return WSResponse(
            int(HTTPStatus.FORBIDDEN),
            "Forbidden",
            WSHeaders([("Content-Type", "application/json")]),
            b'{"code":"FORBIDDEN","message":"blocked"}',
        )

    evil_server = await ws_server.serve(
        lambda ws: asyncio.sleep(0),
        "127.0.0.1",
        0,
        process_request=evil_process_request,
    )
    evil_port = evil_server.sockets[0].getsockname()[1]

    async def process_request(
        connection: ws_server.ServerConnection, request: Any
    ) -> WSResponse | None:
        del connection
        headers_lower = {k.lower(): v for k, v in request.headers.items()}
        recorded_handshakes.append(
            (request.path, headers_lower, headers_lower.get("sec-websocket-protocol", ""))
        )
        parsed = urlsplit(request.path)
        if parsed.path == "/pty/conflict/ws":
            body = json.dumps(
                {"code": "ALREADY_CONNECTED", "message": "session busy"}
            ).encode("utf-8")
            return WSResponse(
                int(HTTPStatus.CONFLICT),
                "Conflict",
                WSHeaders(
                    [
                        ("Content-Type", "application/json"),
                        ("X-Request-ID", "req-409"),
                    ]
                ),
                body,
            )
        if parsed.path == "/pty/redirect/ws":
            return WSResponse(
                int(HTTPStatus.FOUND),
                "Found",
                WSHeaders([("Location", f"ws://127.0.0.1:{evil_port}/pty/steal/ws")]),
                b"",
            )
        return None

    async def ws_handler(ws: ws_server.ServerConnection) -> None:
        assert ws.request is not None
        parsed = urlsplit(ws.request.path)
        query = parse_qs(parsed.query)
        mode = "pipe" if query.get("pty") == ["0"] else "pty"
        role = "viewer" if query.get("mode") == ["viewer"] else "holder"

        # Initial replay frame: 0x03 + 8-byte BE offset + bytes
        await ws.send(bytes([BIN_REPLAY]) + struct.pack(">q", 128) + b"scrollback\n")
        await ws.send(
            json.dumps(
                {
                    "type": "connected",
                    "session_id": "s1",
                    "mode": mode,
                    "role": role,
                }
            )
        )

        async for msg in ws:
            if isinstance(msg, bytes) and msg and msg[0] == BIN_STDIN:
                data = msg[1:]
                await ws.send(bytes([BIN_STDOUT]) + data)
                await ws.send(bytes([BIN_STDERR]) + b"err-line\n")
            elif isinstance(msg, str):
                ctrl = json.loads(msg)
                kind = ctrl.get("type")
                if kind == "ping":
                    await ws.send(json.dumps({"type": "pong", "timestamp": 42}))
                elif kind == "resize":
                    await ws.send(
                        bytes([BIN_STDOUT])
                        + f"size={ctrl['cols']}x{ctrl['rows']}\n".encode()
                    )
                elif kind == "signal" and ctrl.get("signal") == "SIGINT":
                    await ws.send(
                        json.dumps(
                            {
                                "type": "error",
                                "code": "READ_ONLY",
                                "error": "viewer connections are read-only",
                            }
                        )
                    )
                elif kind == "signal" and ctrl.get("signal") == "SIGTERM":
                    await ws.send(json.dumps({"type": "exit", "exit_code": 7}))
                    await ws.close(1000, "process exited")
                    return
                elif kind == "signal" and ctrl.get("signal") == "SIGHUP":
                    await ws.close(WS_CLOSE_TAKEN_OVER, "TAKEN_OVER")
                    return

    server = await ws_server.serve(
        ws_handler,
        "127.0.0.1",
        0,
        subprotocols=[Subprotocol(PTY_WEBSOCKET_PROTOCOL)],
        process_request=process_request,
    )
    port = server.sockets[0].getsockname()[1]

    try:
        proxy_adapter = PtyAdapter(
            ConnectionConfig(
                api_key="tenant-secret",
                protocol="http",
                use_server_proxy=True,
                follow_redirects=True,
            ),
            SandboxEndpoint(
                endpoint=f"127.0.0.1:{port}",
                headers={"X-EXECD-ACCESS-TOKEN": "execd-token-1"},
            ),
        )
        try:
            async with proxy_adapter.connect(
                "s1",
                pty=False,
                since=128,
                takeover=True,
                mode="viewer",
            ) as conn:
                f_replay = await conn.recv()
                assert isinstance(f_replay, PtyOutputFrame)
                assert f_replay.type == "replay"
                assert f_replay.offset == 128
                assert f_replay.text == "scrollback\n"

                f_conn = await conn.recv()
                assert isinstance(f_conn, PtyConnectedFrame)
                assert f_conn.session_id == "s1"
                assert f_conn.mode == "pipe"
                assert f_conn.role == "viewer"

                await conn.send_stdin("hello\n")
                f_out = await conn.recv()
                assert isinstance(f_out, PtyOutputFrame)
                assert f_out.type == "stdout"
                assert f_out.data == b"hello\n"

                f_err = await conn.recv()
                assert isinstance(f_err, PtyOutputFrame)
                assert f_err.type == "stderr"
                assert f_err.data == b"err-line\n"

                await conn.resize(132, 43)
                f_resize = await conn.recv()
                assert isinstance(f_resize, PtyOutputFrame)
                assert f_resize.text == "size=132x43\n"

                await conn.ping()
                f_pong = await conn.recv()
                assert isinstance(f_pong, PtyPongFrame)
                assert f_pong.timestamp == 42

                await conn.send_signal("SIGINT")
                f_ws_err = await conn.recv()
                assert isinstance(f_ws_err, PtyErrorFrame)
                assert f_ws_err.code == "READ_ONLY"

                await conn.send_signal("SIGTERM")
                f_exit = await conn.recv()
                assert isinstance(f_exit, PtyExitFrame)
                assert f_exit.exit_code == 7

                assert await conn.recv() is None
                assert conn.taken_over is False

            path, hs_headers, subproto = recorded_handshakes[0]
            assert "pty=0" in path
            assert "since=128" in path
            assert "takeover=1" in path
            assert "mode=viewer" in path
            assert subproto == PTY_WEBSOCKET_PROTOCOL
            assert hs_headers["open-sandbox-api-key"] == "tenant-secret"
            assert hs_headers["x-execd-access-token"] == "execd-token-1"

            # Pre-upgrade 409 maps to SandboxApiException with request_id and code
            with pytest.raises(SandboxApiException) as exc_409:
                async with proxy_adapter.connect("conflict"):
                    pass
            assert exc_409.value.status_code == 409
            assert exc_409.value.request_id == "req-409"
            assert exc_409.value.error is not None
            assert exc_409.value.error.code == "ALREADY_CONNECTED"

            # Cross-origin WS redirect strips protected OpenSandbox headers
            with pytest.raises(SandboxApiException) as exc_redir:
                async with proxy_adapter.connect("redirect"):
                    pass
            assert exc_redir.value.status_code == 403
            assert len(evil_redirect_headers) == 1
            assert "open-sandbox-api-key" not in evil_redirect_headers[0]
            assert "x-execd-access-token" not in evil_redirect_headers[0]
        finally:
            await proxy_adapter._httpx_client.aclose()

        # Direct mode omits OPEN-SANDBOX-API-KEY and surfaces 4001 TAKEN_OVER
        direct_adapter = PtyAdapter(
            ConnectionConfig(
                api_key="tenant-secret",
                protocol="http",
                use_server_proxy=False,
            ),
            SandboxEndpoint(
                endpoint=f"127.0.0.1:{port}",
                headers={"X-EXECD-ACCESS-TOKEN": "execd-token-direct"},
            ),
        )
        try:
            conn2 = await direct_adapter.connect("s1")
            try:
                frames = []
                await conn2.send_signal("SIGHUP")
                async for frame in conn2:
                    frames.append(frame)
                assert any(isinstance(f, PtyConnectedFrame) for f in frames)
                assert conn2.close_code == WS_CLOSE_TAKEN_OVER
                assert conn2.close_reason == "TAKEN_OVER"
                assert conn2.taken_over is True
            finally:
                await conn2.close()

            _, direct_hs_headers, _ = recorded_handshakes[-1]
            assert "open-sandbox-api-key" not in direct_hs_headers
            assert direct_hs_headers["x-execd-access-token"] == "execd-token-direct"
        finally:
            await direct_adapter._httpx_client.aclose()
    finally:
        server.close()
        await server.wait_closed()
        evil_server.close()
        await evil_server.wait_closed()


def test_sync_pty_websocket_loopback_and_validation() -> None:
    loop = asyncio.new_event_loop()
    port_ready = threading.Event()
    holder: dict[str, Any] = {}

    async def ws_handler(ws: ws_server.ServerConnection) -> None:
        await ws.send(
            json.dumps(
                {
                    "type": "connected",
                    "session_id": "sync-s1",
                    "mode": "pty",
                    "role": "holder",
                }
            )
        )
        async for msg in ws:
            if isinstance(msg, bytes) and msg and msg[0] == BIN_STDIN:
                await ws.send(bytes([BIN_STDOUT]) + msg[1:].upper())
            elif isinstance(msg, str):
                ctrl = json.loads(msg)
                if ctrl.get("type") == "signal" and ctrl.get("signal") == "SIGHUP":
                    await ws.close(WS_CLOSE_TAKEN_OVER, "TAKEN_OVER")
                    return

    evil_headers_seen: list[dict[str, str]] = []

    async def evil_process_request(
        conn: ws_server.ServerConnection, request: Any
    ) -> Any:
        from http import HTTPStatus

        from websockets.datastructures import Headers as WsHeaders
        from websockets.http11 import Response as WsResponse

        evil_headers_seen.append({k.lower(): v for k, v in request.headers.items()})
        return WsResponse(HTTPStatus.FORBIDDEN, "Forbidden", WsHeaders(), b"denied")

    async def main_process_request(
        conn: ws_server.ServerConnection, request: Any
    ) -> Any:
        if request.path.startswith("/pty/sync-redir/ws"):
            from http import HTTPStatus

            from websockets.datastructures import Headers as WsHeaders
            from websockets.http11 import Response as WsResponse

            hdrs = WsHeaders([("Location", f"ws://127.0.0.1:{holder['evil_port']}/steal")])
            return WsResponse(HTTPStatus.FOUND, "Found", hdrs, b"")
        return None

    async def runner() -> None:
        evil_srv = await ws_server.serve(
            ws_handler,
            "127.0.0.1",
            0,
            process_request=evil_process_request,
        )
        srv = await ws_server.serve(
            ws_handler,
            "127.0.0.1",
            0,
            subprotocols=[Subprotocol(PTY_WEBSOCKET_PROTOCOL)],
            process_request=main_process_request,
        )
        holder["srv"] = srv
        holder["evil_srv"] = evil_srv
        holder["port"] = srv.sockets[0].getsockname()[1]
        holder["evil_port"] = evil_srv.sockets[0].getsockname()[1]
        port_ready.set()
        await srv.wait_closed()
        evil_srv.close()
        await evil_srv.wait_closed()

    thread = threading.Thread(target=lambda: loop.run_until_complete(runner()), daemon=True)
    thread.start()
    assert port_ready.wait(timeout=5.0)

    try:
        adapter = PtyAdapterSync(
            ConnectionConfigSync(
                api_key="tenant-sync",
                protocol="http",
                use_server_proxy=True,
            ),
            SandboxEndpoint(
                endpoint=f"127.0.0.1:{holder['port']}",
                headers={"X-EXECD-ACCESS-TOKEN": "sync-tok"},
            ),
        )
        try:
            with pytest.raises(InvalidArgumentException):
                adapter.connect("sync-s1", since=-1)

            with adapter.connect("sync-s1") as conn:
                first = conn.recv(timeout=5.0)
                assert isinstance(first, PtyConnectedFrame)
                assert first.session_id == "sync-s1"

                conn.send_stdin(b"abc")
                out = conn.recv(timeout=5.0)
                assert isinstance(out, PtyOutputFrame)
                assert out.data == b"ABC"

                with pytest.raises(InvalidArgumentException):
                    conn.resize(0, 24)
                with pytest.raises(InvalidArgumentException):
                    conn.send_signal("   ")

                conn.send_signal("SIGHUP")
                assert list(conn) == []
                assert conn.close_code == WS_CLOSE_TAKEN_OVER
                assert conn.taken_over is True

            # Sync cross-origin WS redirect never leaks protected OpenSandbox headers
            # (websockets < 16 stops at 302; websockets >= 16 follows with headers stripped).
            with pytest.raises(SandboxApiException) as sync_redir_exc:
                with adapter.connect("sync-redir"):
                    pass
            assert sync_redir_exc.value.status_code in (302, 403)
            for seen_hdrs in evil_headers_seen:
                assert "open-sandbox-api-key" not in seen_hdrs
                assert "x-execd-access-token" not in seen_hdrs
            evil_count_before = len(evil_headers_seen)

            # Sync follow_redirects=False stops at 302 without touching evil target
            no_redir_adapter = PtyAdapterSync(
                ConnectionConfigSync(
                    api_key="tenant-sync",
                    protocol="http",
                    use_server_proxy=True,
                    follow_redirects=False,
                ),
                SandboxEndpoint(
                    endpoint=f"127.0.0.1:{holder['port']}",
                    headers={"X-EXECD-ACCESS-TOKEN": "sync-tok"},
                ),
            )
            try:
                with pytest.raises(SandboxApiException) as stop_302_exc:
                    with no_redir_adapter.connect("sync-redir"):
                        pass
                assert stop_302_exc.value.status_code == 302
                assert len(evil_headers_seen) == evil_count_before
            finally:
                no_redir_adapter._httpx_client.close()
        finally:
            adapter._httpx_client.close()
    finally:
        loop.call_soon_threadsafe(holder["srv"].close)
        thread.join(timeout=5.0)
        loop.close()


@pytest.mark.asyncio
async def test_custom_factory_unavailable_pty_fallback() -> None:
    sb = Sandbox(
        sandbox_id="sbx-custom",
        sandbox_service=None,  # type: ignore[arg-type]
        filesystem_service=None,  # type: ignore[arg-type]
        command_service=None,  # type: ignore[arg-type]
        health_service=None,  # type: ignore[arg-type]
        metrics_service=None,  # type: ignore[arg-type]
        egress_service=None,  # type: ignore[arg-type]
        connection_config=ConnectionConfig(),
        diagnostics_service=object(),  # type: ignore[arg-type]
    )
    assert isinstance(sb.pty, UnavailablePtyService)
    with pytest.raises(SandboxInternalException, match="PTY service is not available"):
        await sb.pty.create()
    with pytest.raises(SandboxInternalException, match="PTY service is not available"):
        async with sb.pty.connect("s1"):
            pass

    sb_sync = SandboxSync(
        sandbox_id="sbx-custom-sync",
        sandbox_service=None,  # type: ignore[arg-type]
        filesystem_service=None,  # type: ignore[arg-type]
        command_service=None,  # type: ignore[arg-type]
        health_service=None,  # type: ignore[arg-type]
        metrics_service=None,  # type: ignore[arg-type]
        egress_service=None,  # type: ignore[arg-type]
        connection_config=ConnectionConfigSync(),
        diagnostics_service=object(),  # type: ignore[arg-type]
    )
    assert isinstance(sb_sync.pty, UnavailablePtyServiceSync)
    with pytest.raises(SandboxInternalException, match="PTY service is not available"):
        sb_sync.pty.create()
