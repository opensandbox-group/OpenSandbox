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
Synchronous interactive PTY service adapter.
"""

from __future__ import annotations

import threading
from collections.abc import Iterator
from types import TracebackType
from typing import Any

import httpx
from websockets.datastructures import Headers
from websockets.exceptions import ConnectionClosed, InvalidStatus
from websockets.sync.client import ClientConnection, connect
from websockets.typing import Subprotocol
from websockets.uri import parse_uri

from opensandbox._httpx import _is_protected_header, build_redirect_client_options
from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    handle_api_error,
    require_parsed,
)
from opensandbox.adapters.pty_adapter import convert_ws_exception
from opensandbox.config.connection_sync import ConnectionConfigSync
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
from opensandbox.sync.services.pty import PtyConnectionSync, PtyServiceSync

_REDIRECT_STATUS_CODES = frozenset({300, 301, 302, 303, 307, 308})


class _RedirectBlockedError(Exception):
    """Internal wrapper stopping websockets.sync.client.connect from following a redirect."""

    def __init__(self, inner: InvalidStatus) -> None:
        super().__init__(str(inner))
        self.inner = inner


def _make_protected_sync_connection_factory(
    initial_uri: str,
    *,
    follow_redirects: bool,
) -> type[ClientConnection]:
    """Build a ``ClientConnection`` subclass compatible with ``websockets`` >= 15.0 that
    strips OpenSandbox credentials on cross-origin redirects and honors ``follow_redirects=False``."""
    origin_uri = parse_uri(initial_uri)

    class _OriginGuardedClientConnection(ClientConnection):
        def handshake(
            self,
            additional_headers: Any = None,
            user_agent_header: str | None = None,
            timeout: float | None = None,
        ) -> None:
            current_uri = self.protocol.uri
            if (
                current_uri.secure != origin_uri.secure
                or current_uri.host != origin_uri.host
                or current_uri.port != origin_uri.port
            ) and additional_headers is not None:
                additional_headers = Headers(
                    (k, v)
                    for k, v in Headers(additional_headers).raw_items()
                    if not _is_protected_header(k)
                )
            try:
                super().handshake(
                    additional_headers=additional_headers,
                    user_agent_header=user_agent_header,
                    timeout=timeout,
                )
            except InvalidStatus as exc:
                if (
                    not follow_redirects
                    and exc.response.status_code in _REDIRECT_STATUS_CODES
                ):
                    raise _RedirectBlockedError(exc) from exc
                raise

    return _OriginGuardedClientConnection


class SyncPtyConnectionImpl(PtyConnectionSync):
    """Concrete synchronous PTY WebSocket session handle."""

    def __init__(self, ws: ClientConnection) -> None:
        self._ws = ws
        self._send_lock = threading.Lock()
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

    def send_stdin(self, data: bytes | str) -> None:
        frame = encode_stdin_frame(data)
        try:
            with self._send_lock:
                self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY send_stdin") from exc

    def resize(self, cols: int, rows: int) -> None:
        frame = encode_resize_frame(cols, rows)
        try:
            with self._send_lock:
                self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY resize") from exc

    def send_signal(self, signal: str) -> None:
        frame = encode_signal_frame(signal)
        try:
            with self._send_lock:
                self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY send_signal") from exc

    def ping(self) -> None:
        frame = encode_ping_frame()
        try:
            with self._send_lock:
                self._ws.send(frame)
        except Exception as exc:
            self._capture_close_state()
            raise convert_ws_exception(exc, "PTY ping") from exc

    def recv(self, timeout: float | None = None) -> PtyFrame | None:
        try:
            raw = self._ws.recv(timeout=timeout)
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

    def __iter__(self) -> Iterator[PtyFrame]:
        while True:
            frame = self.recv()
            if frame is None:
                return
            yield frame

    def close(self) -> None:
        try:
            self._ws.close()
        except Exception as exc:
            raise convert_ws_exception(exc, "PTY close") from exc
        finally:
            self._capture_close_state()

    def __enter__(self) -> SyncPtyConnectionImpl:
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        self.close()


class PtyAdapterSync(PtyServiceSync):
    """Synchronous implementation of :class:`PtyServiceSync`."""

    def __init__(
        self,
        connection_config: ConnectionConfigSync,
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
        self._httpx_client = httpx.Client(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=self.connection_config.transport,
            **build_redirect_client_options(self.connection_config, base_url),
        )
        self._client.set_httpx_client(self._httpx_client)

    def create(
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
            response_obj = create_pty_session.sync_detailed(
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

    def get_status(self, session_id: str) -> PtySessionStatus:
        validate_session_id(session_id)
        try:
            from opensandbox.api.execd.api.pty import get_pty_session_status
            from opensandbox.api.execd.models.pty_session_status_response import (
                PtySessionStatusResponse,
            )

            response_obj = get_pty_session_status.sync_detailed(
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

    def delete(self, session_id: str) -> None:
        validate_session_id(session_id)
        try:
            from opensandbox.api.execd.api.pty import delete_pty_session

            response_obj = delete_pty_session.sync_detailed(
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
    ) -> PtyConnectionSync:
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

        conn_factory = _make_protected_sync_connection_factory(
            ws_url,
            follow_redirects=self.connection_config.follow_redirects,
        )
        try:
            ws_raw: Any = connect(
                ws_url,
                subprotocols=[Subprotocol(PTY_WEBSOCKET_PROTOCOL)],
                additional_headers=headers or None,
                user_agent_header=user_agent,
                open_timeout=open_timeout,
                max_size=None,
                create_connection=conn_factory,
            )
            ws: ClientConnection = ws_raw
            if hasattr(ws, "pending_legacy_warning"):
                ws.pending_legacy_warning = False
        except _RedirectBlockedError as redir_exc:
            raise convert_ws_exception(redir_exc.inner, "PTY connect") from redir_exc.inner
        except Exception as exc:
            raise convert_ws_exception(exc, "PTY connect") from exc
        return SyncPtyConnectionImpl(ws)
