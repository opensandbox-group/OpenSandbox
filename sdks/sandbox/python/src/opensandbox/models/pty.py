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
Data models and wire framing helpers for interactive PTY sessions.
"""

from __future__ import annotations

import json
import struct
from typing import TYPE_CHECKING, Literal, TypeAlias
from urllib.parse import quote, urlencode, urlsplit, urlunsplit

from pydantic import BaseModel, Field

from opensandbox.exceptions import InvalidArgumentException, SandboxInternalException

if TYPE_CHECKING:
    from opensandbox.config import ConnectionConfig
    from opensandbox.config.connection_sync import ConnectionConfigSync
    from opensandbox.models.sandboxes import SandboxEndpoint

PTY_WEBSOCKET_PROTOCOL = "opensandbox-pty"
PTY_WEBSOCKET_TOKEN_PREFIX = "base64url.bearer.execd.opensandbox."
WS_CLOSE_TAKEN_OVER = 4001

BIN_STDIN = 0x00
BIN_STDOUT = 0x01
BIN_STDERR = 0x02
BIN_REPLAY = 0x03

PtySessionMode: TypeAlias = Literal["pty", "pipe"]
PtySessionRole: TypeAlias = Literal["holder", "viewer"]


class PtySession(BaseModel):
    """Created interactive PTY session handle."""

    session_id: str = Field(description="Unique PTY session identifier")


class PtySessionStatus(BaseModel):
    """Running state and replay byte offset of an interactive PTY session."""

    session_id: str = Field(description="Unique PTY session identifier")
    running: bool = Field(description="Whether the shell process is currently alive")
    output_offset: int = Field(
        description="Next byte offset in the replay stream for reconnecting with since="
    )


class PtyConnectedFrame(BaseModel):
    """Initial control frame sent by execd when a PTY WebSocket attaches."""

    type: Literal["connected"] = "connected"
    session_id: str
    mode: PtySessionMode
    role: PtySessionRole


class PtyOutputFrame(BaseModel):
    """Binary output or replay chunk received from a PTY WebSocket."""

    type: Literal["stdout", "stderr", "replay"]
    data: bytes
    offset: int | None = None

    @property
    def text(self) -> str:
        """Decode ``data`` as UTF-8 text (replacing invalid sequences)."""
        return self.data.decode("utf-8", errors="replace")


class PtyExitFrame(BaseModel):
    """Control frame sent when the remote shell process exits."""

    type: Literal["exit"] = "exit"
    exit_code: int = 0


class PtyErrorFrame(BaseModel):
    """Structured error control frame sent over a PTY WebSocket."""

    type: Literal["error"] = "error"
    code: str = ""
    error: str = ""


class PtyPongFrame(BaseModel):
    """Application-level pong response to a JSON ping frame."""

    type: Literal["pong"] = "pong"
    timestamp: int | None = None


PtyFrame: TypeAlias = (
    PtyConnectedFrame
    | PtyOutputFrame
    | PtyExitFrame
    | PtyErrorFrame
    | PtyPongFrame
)


def validate_session_id(session_id: str) -> str:
    if not isinstance(session_id, str) or not session_id.strip():
        raise InvalidArgumentException("session_id cannot be empty")
    return session_id


def build_pty_ws_url(
    endpoint: str,
    protocol: str,
    session_id: str,
    *,
    pty: bool = True,
    since: int | None = None,
    takeover: bool = False,
    mode: PtySessionRole = "holder",
) -> str:
    """Build the target ``ws://`` or ``wss://`` URL for ``GET /pty/{sessionId}/ws``."""
    validate_session_id(session_id)
    if since is not None and (isinstance(since, bool) or since < 0):
        raise InvalidArgumentException("since must be a non-negative integer")
    if mode not in ("holder", "viewer"):
        raise InvalidArgumentException("mode must be 'holder' or 'viewer'")

    raw = endpoint.strip().rstrip("/")
    scheme = protocol.lower()
    for candidate in ("http", "https", "ws", "wss"):
        prefix = f"{candidate}://"
        if raw.lower().startswith(prefix):
            scheme = candidate
            raw = raw[len(prefix) :]
            break

    if scheme in ("https", "wss"):
        ws_scheme = "wss"
    elif scheme in ("http", "ws"):
        ws_scheme = "ws"
    else:
        raise InvalidArgumentException(f"Unsupported protocol scheme: {protocol!r}")

    split = urlsplit(f"{ws_scheme}://{raw}")
    escaped_id = quote(session_id, safe="")
    base_path = split.path.rstrip("/")
    ws_path = f"{base_path}/pty/{escaped_id}/ws"

    params: list[tuple[str, str]] = []
    if not pty:
        params.append(("pty", "0"))
    if since is not None:
        params.append(("since", str(since)))
    if takeover:
        params.append(("takeover", "1"))
    if mode == "viewer":
        params.append(("mode", "viewer"))

    query = urlencode(params)
    if split.query:
        query = f"{split.query}&{query}" if query else split.query

    return urlunsplit((split.scheme, split.netloc, ws_path, query, ""))


def build_pty_data_plane_headers(
    execd_endpoint: SandboxEndpoint,
    connection_config: ConnectionConfig | ConnectionConfigSync,
) -> dict[str, str]:
    """Build execd data-plane headers, stripping ``OPEN-SANDBOX-API-KEY`` in direct mode."""
    headers = dict(execd_endpoint.build_request_headers(connection_config))
    if not connection_config.use_server_proxy:
        for key in [k for k in headers if k.lower() == "open-sandbox-api-key"]:
            del headers[key]
    return headers


def encode_stdin_frame(data: bytes | str) -> bytes:
    payload = data.encode("utf-8") if isinstance(data, str) else bytes(data)
    return bytes([BIN_STDIN]) + payload


def encode_resize_frame(cols: int, rows: int) -> str:
    if isinstance(cols, bool) or cols <= 0 or cols > 65535:
        raise InvalidArgumentException("cols must be between 1 and 65535")
    if isinstance(rows, bool) or rows <= 0 or rows > 65535:
        raise InvalidArgumentException("rows must be between 1 and 65535")
    return json.dumps({"type": "resize", "cols": cols, "rows": rows})


def encode_signal_frame(signal: str) -> str:
    if not isinstance(signal, str) or not signal.strip():
        raise InvalidArgumentException("signal cannot be empty")
    return json.dumps({"type": "signal", "signal": signal.strip()})


def encode_ping_frame() -> str:
    return json.dumps({"type": "ping"})


def decode_pty_frame(message: bytes | str) -> PtyFrame:
    """Decode a binary or text WebSocket message into a typed :data:`PtyFrame`."""
    if isinstance(message, (bytes, bytearray, memoryview)):
        raw = bytes(message)
        if not raw:
            raise SandboxInternalException("Received empty binary PTY frame")
        prefix = raw[0]
        if prefix == BIN_STDOUT:
            return PtyOutputFrame(type="stdout", data=raw[1:])
        if prefix == BIN_STDERR:
            return PtyOutputFrame(type="stderr", data=raw[1:])
        if prefix == BIN_REPLAY:
            if len(raw) < 9:
                raise SandboxInternalException(
                    f"Malformed PTY replay frame ({len(raw)} bytes)"
                )
            (offset,) = struct.unpack(">q", raw[1:9])
            return PtyOutputFrame(type="replay", data=raw[9:], offset=offset)
        raise SandboxInternalException(
            f"Unknown PTY binary frame prefix: 0x{prefix:02x}"
        )

    try:
        payload = json.loads(message)
    except json.JSONDecodeError as exc:
        raise SandboxInternalException(
            f"Malformed JSON PTY control frame: {exc}", cause=exc
        ) from exc

    if not isinstance(payload, dict):
        raise SandboxInternalException("Expected JSON object in PTY control frame")

    frame_type = payload.get("type")
    if frame_type == "connected":
        mode_raw = payload.get("mode")
        role_raw = payload.get("role")
        mode: PtySessionMode = "pipe" if mode_raw == "pipe" else "pty"
        role: PtySessionRole = "viewer" if role_raw == "viewer" else "holder"
        return PtyConnectedFrame(
            session_id=str(payload.get("session_id") or ""),
            mode=mode,
            role=role,
        )
    if frame_type == "exit":
        raw_exit = payload.get("exit_code")
        exit_code = int(raw_exit) if raw_exit is not None else 0
        return PtyExitFrame(exit_code=exit_code)
    if frame_type == "error":
        return PtyErrorFrame(
            code=str(payload.get("code") or ""),
            error=str(payload.get("error") or ""),
        )
    if frame_type == "pong":
        ts = payload.get("timestamp")
        return PtyPongFrame(timestamp=int(ts) if ts is not None else None)

    raise SandboxInternalException(f"Unknown PTY JSON frame type: {frame_type!r}")
