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
Asynchronous interactive PTY service adapter.
"""

from __future__ import annotations

import asyncio
from collections.abc import AsyncIterator, Generator
from types import TracebackType
from typing import Any

import httpx
import websockets.asyncio.client as ws_async_client
from websockets.datastructures import Headers
from websockets.exceptions import (
    ConnectionClosed,
    InvalidStatus,
    WebSocketException,
)
from websockets.typing import Subprotocol
from websockets.uri import parse_uri

from opensandbox._httpx import _is_protected_header, build_async_redirect_client_options
from opensandbox.adapters.converter.exception_converter import (
    ExceptionConverter,
    _build_api_exception,
    _retry_after_from_headers,
)
from opensandbox.adapters.converter.response_handler import (
    extract_request_id,
    handle_api_error,
    require_parsed,
)
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import (
    SandboxConnectionException,
    SandboxException,
    SandboxInternalException,
    SandboxTimeoutException,
)
from opensandbox.models.pty import (
    PTY_WEBSOCKET_PROTOCOL,
    WS_CLOSE_TAKEN_OVER,
    PtyFrame,
    PtySession,
    PtySessionRole,
    PtySessionStatus,
    build_pty_data_plane_headers,
    build_pty_ws_url,
    decode_pty_frame,
    encode_ping_frame,
    encode_resize_frame,
    encode_signal_frame,
    encode_stdin_frame,
    validate_session_id,
)
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.services.pty import PtyConnectContext, PtyConnection, PtyService


def convert_ws_exception(exc: Exception, operation: str = "PTY WebSocket") -> SandboxException:
    """Convert a ``websockets`` or OS exception into a typed ``SandboxException``."""
    if isinstance(exc, SandboxException):
        return exc
    if isinstance(exc, InvalidStatus):
        resp = exc.response
        body_bytes = bytes(resp.body) if getattr(resp, "body", None) else None
        headers = getattr(resp, "headers", None)
        return _build_api_exception(
            status_code=int(resp.status_code),
            content=body_bytes,
            cause=exc,
            request_id=extract_request_id(headers),
            retry_after=_retry_after_from_headers(headers),
        )
    if isinstance(exc, TimeoutError):
        return SandboxTimeoutException(
            message=f"{operation} timed out: {exc}",
            cause=exc,
        )
    if isinstance(exc, OSError):
        return SandboxConnectionException(
            message=f"{operation} network connectivity error: {exc}",
            cause=exc,
            is_retryable=True,
        )
    if isinstance(exc, WebSocketException):
        return SandboxInternalException(
            message=f"{operation} protocol error: {exc}",
            cause=exc,
        )
    return ExceptionConverter.to_sandbox_exception(exc)


class _ProtectedAsyncConnect(ws_async_client.connect):
    """WebSocket connector that strips OpenSandbox auth headers on cross-origin redirects."""

    def __init__(self, uri: str, *, follow_redirects: bool, **kwargs: Any) -> None:
        self._follow_redirects = follow_redirects
        super().__init__(uri, **kwargs)

    def process_redirect(self, exc: Exception) -> Exception | str:
        if not self._follow_redirects:
            return exc
        old_ws_uri = self.ws_uri
        result = super().process_redirect(exc)
        if isinstance(result, str):
            new_ws_uri = parse_uri(result)
            if (
                old_ws_uri.secure != new_ws_uri.secure
                or old_ws_uri.host != new_ws_uri.host
                or old_ws_uri.port != new_ws_uri.port
            ) and self.additional_headers is not None:
                self.additional_headers = Headers(
                    (k, v)
                    for k, v in Headers(self.additional_headers).raw_items()
                    if not _is_protected_header(k)
                )
        return result


class AsyncPtyConnectionImpl(PtyConnection):
    """Concrete asynchronous PTY WebSocket session handle."""

    def __init__(self, ws: ws_async_client.ClientConnection) -> None:
        self._ws = ws
        self._send_lock = asyncio.Lock()
        self._close_code: int | None = None
        self._close_reason: str | None = None

    def _capture_close_state(self) -> None:
        rcvd = getattr(self._ws, "close_code", None)
        if rcvd is not None and self._close_code is None:
            self._close_code = int(rcvd)
            reason = getattr(self._ws, "close_reason", None)
            self._close_reason = str(reason) if reason is not None else ""

    @property
    def close_code(self) -> int | None:
        self._capture_close_state()
        return self._close_code

    @property
    def close_reason(self) -> str | None:
        self._capture_close_state()
        return self._close_reason

    @property
    def taken_over(self) -> bool:
        return self.close_code == WS_CLOSE_TAKEN_OVER

    async def send_stdin(self, data: bytes | str) -> None:
        frame = encode_stdin_frame(data)
        try:
            async with self._send_lock:
                await self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY send_stdin") from exc

    async def resize(self, cols: int, rows: int) -> None:
        frame = encode_resize_frame(cols, rows)
        try:
            async with self._send_lock:
                await self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY resize") from exc

    async def send_signal(self, signal: str) -> None:
        frame = encode_signal_frame(signal)
        try:
            async with self._send_lock:
                await self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY send_signal") from exc

    async def ping(self) -> None:
        frame = encode_ping_frame()
        try:
            async with self._send_lock:
                await self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY ping") from exc

    async def recv(self) -> PtyFrame | None:
        try:
            raw = await self._ws.recv()
        except ConnectionClosed as closed:
            if closed.rcvd is not None:
                self._close_code = int(closed.rcvd.code)
                self._close_reason = str(closed.rcvd.reason or "")
            else:
                self._capture_close_state()
            return None
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY recv") from exc
        return decode_pty_frame(raw)

    async def __aiter__(self) -> AsyncIterator[PtyFrame]:
        while True:
            frame = await self.recv()
            if frame is None:
                return
            yield frame

    async def close(self) -> None:
        try:
            await self._ws.close()
        except Exception as exc:
            raise convert_ws_exception(exc, "PTY close") from exc
        finally:
            self._capture_close_state()

    async def __aenter__(self) -> AsyncPtyConnectionImpl:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        await self.close()


class _AsyncPtyConnectContext(PtyConnectContext):
    def __init__(
        self,
        uri: str,
        *,
        headers: dict[str, str],
        user_agent: str,
        open_timeout: float | None,
        follow_redirects: bool,
    ) -> None:
        self._uri = uri
        self._headers = headers
        self._user_agent = user_agent
        self._open_timeout = open_timeout
        self._follow_redirects = follow_redirects
        self._conn: AsyncPtyConnectionImpl | None = None

    async def _open(self) -> AsyncPtyConnectionImpl:
        connector = _ProtectedAsyncConnect(
            self._uri,
            follow_redirects=self._follow_redirects,
            subprotocols=[Subprotocol(PTY_WEBSOCKET_PROTOCOL)],
            additional_headers=self._headers or None,
            user_agent_header=self._user_agent,
            open_timeout=self._open_timeout,
            max_size=None,
        )
        try:
            ws = await connector
        except Exception as exc:
            raise convert_ws_exception(exc, "PTY connect") from exc
        self._conn = AsyncPtyConnectionImpl(ws)
        return self._conn

    def __await__(self) -> Generator[Any, None, PtyConnection]:
        return self._open().__await__()

    async def __aenter__(self) -> PtyConnection:
        return await self._open()

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        if self._conn is not None:
            await self._conn.close()


class PtyAdapter(PtyService):
    """Implementation of :class:`PtyService` backed by execd REST and WebSocket endpoints."""

    def __init__(
        self,
        connection_config: ConnectionConfig,
        execd_endpoint: SandboxEndpoint,
    ) -> None:
        self.connection_config = connection_config
        self.execd_endpoint = execd_endpoint
        from opensandbox.api.execd import Client

        protocol = self.connection_config.protocol
        base_url = f"{protocol}://{self.execd_endpoint.endpoint}"
        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        timeout = httpx.Timeout(timeout_seconds)

        headers = build_pty_data_plane_headers(
            self.execd_endpoint, self.connection_config
        )
        self._client = Client(
            base_url=base_url,
            timeout=timeout,
            follow_redirects=self.connection_config.follow_redirects,
        )
        self._httpx_client = httpx.AsyncClient(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=self.connection_config.transport,
            **build_async_redirect_client_options(self.connection_config, base_url),
        )
        self._client.set_async_httpx_client(self._httpx_client)

    async def create(
        self,
        *,
        cwd: str | None = None,
        command: str | None = None,
    ) -> PtySession:
        try:
            from opensandbox.api.execd.api.pty import create_pty_session
            from opensandbox.api.execd.models.create_pty_session_request import (
                CreatePtySessionRequest,
            )
            from opensandbox.api.execd.models.create_pty_session_response import (
                CreatePtySessionResponse,
            )
            from opensandbox.api.execd.types import UNSET

            req = CreatePtySessionRequest(
                cwd=cwd if cwd is not None else UNSET,
                command=command if command is not None else UNSET,
            )
            response_obj = await create_pty_session.asyncio_detailed(
                client=self._client,
                body=req,
            )
            handle_api_error(response_obj, "Create PTY session")
            parsed = require_parsed(
                response_obj, CreatePtySessionResponse, "Create PTY session"
            )
            return PtySession(session_id=parsed.session_id)
        except Exception as exc:
            raise ExceptionConverter.to_sandbox_exception(exc) from exc

    async def get_status(self, session_id: str) -> PtySessionStatus:
        validate_session_id(session_id)
        try:
            from opensandbox.api.execd.api.pty import get_pty_session_status
            from opensandbox.api.execd.models.pty_session_status_response import (
                PtySessionStatusResponse,
            )

            response_obj = await get_pty_session_status.asyncio_detailed(
                session_id=session_id,
                client=self._client,
            )
            handle_api_error(response_obj, f"Get PTY session status {session_id}")
            parsed = require_parsed(
                response_obj,
                PtySessionStatusResponse,
                f"Get PTY session status {session_id}",
            )
            return PtySessionStatus(
                session_id=parsed.session_id,
                running=parsed.running,
                output_offset=parsed.output_offset,
            )
        except Exception as exc:
            raise ExceptionConverter.to_sandbox_exception(exc) from exc

    async def delete(self, session_id: str) -> None:
        validate_session_id(session_id)
        try:
            from opensandbox.api.execd.api.pty import delete_pty_session

            response_obj = await delete_pty_session.asyncio_detailed(
                session_id=session_id,
                client=self._client,
            )
            handle_api_error(response_obj, f"Delete PTY session {session_id}")
        except Exception as exc:
            raise ExceptionConverter.to_sandbox_exception(exc) from exc

    def connect(
        self,
        session_id: str,
        *,
        pty: bool = True,
        since: int | None = None,
        takeover: bool = False,
        mode: PtySessionRole = "holder",
    ) -> PtyConnectContext:
        ws_url = build_pty_ws_url(
            self.execd_endpoint.endpoint,
            self.connection_config.protocol,
            session_id,
            pty=pty,
            since=since,
            takeover=takeover,
            mode=mode,
        )
        headers = build_pty_data_plane_headers(
            self.execd_endpoint, self.connection_config
        )
        user_agent = headers.pop("User-Agent", self.connection_config.user_agent)
        for key in [k for k in headers if k.lower() == "user-agent"]:
            user_agent = headers.pop(key)

        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        open_timeout = timeout_seconds if timeout_seconds > 0 else None
        return _AsyncPtyConnectContext(
            ws_url,
            headers=headers,
            user_agent=user_agent,
            open_timeout=open_timeout,
            follow_redirects=self.connection_config.follow_redirects,
        )
