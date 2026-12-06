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
Asynchronous interactive PTY service interface.
"""

from __future__ import annotations

from collections.abc import AsyncIterator, Generator
from contextlib import AbstractAsyncContextManager
from types import TracebackType
from typing import Any, Protocol

from opensandbox.exceptions import SandboxInternalException
from opensandbox.models.pty import (
    PtyFrame,
    PtySession,
    PtySessionRole,
    PtySessionStatus,
)


class PtyConnection(Protocol):
    """Interactive asynchronous WebSocket connection to an execd PTY session."""

    @property
    def close_code(self) -> int | None: ...

    @property
    def close_reason(self) -> str | None: ...

    @property
    def taken_over(self) -> bool: ...

    async def send_stdin(self, data: bytes | str) -> None: ...

    async def resize(self, cols: int, rows: int) -> None: ...

    async def send_signal(self, signal: str) -> None: ...

    async def ping(self) -> None: ...

    async def recv(self) -> PtyFrame | None: ...

    def __aiter__(self) -> AsyncIterator[PtyFrame]: ...

    async def close(self) -> None: ...

    async def __aenter__(self) -> PtyConnection: ...

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None: ...


class PtyConnectContext(AbstractAsyncContextManager[PtyConnection], Protocol):
    """Dual awaitable and async context manager returned by :meth:`PtyService.connect`."""

    def __await__(self) -> Generator[Any, None, PtyConnection]: ...


class PtyService(Protocol):
    """Service for interactive PTY and pipe shell sessions inside a sandbox."""

    async def create(
        self,
        *,
        cwd: str | None = None,
        command: str | None = None,
    ) -> PtySession: ...

    async def get_status(self, session_id: str) -> PtySessionStatus: ...

    async def delete(self, session_id: str) -> None: ...

    def connect(
        self,
        session_id: str,
        *,
        pty: bool = True,
        since: int | None = None,
        takeover: bool = False,
        mode: PtySessionRole = "holder",
    ) -> PtyConnectContext: ...


class _UnavailablePtyConnectContext:
    def __init__(self, message: str) -> None:
        self._message = message

    async def _fail(self) -> PtyConnection:
        raise SandboxInternalException(self._message)

    def __await__(self) -> Generator[Any, None, PtyConnection]:
        return self._fail().__await__()

    async def __aenter__(self) -> PtyConnection:
        return await self._fail()

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None:
        return None


class UnavailablePtyService:
    """Fallback PTY service used when a custom AdapterFactory omits ``create_pty_service``."""

    _MESSAGE = (
        "PTY service is not available: the adapter factory did not provide a PtyService."
    )

    async def create(
        self,
        *,
        cwd: str | None = None,
        command: str | None = None,
    ) -> PtySession:
        del cwd, command
        raise SandboxInternalException(self._MESSAGE)

    async def get_status(self, session_id: str) -> PtySessionStatus:
        del session_id
        raise SandboxInternalException(self._MESSAGE)

    async def delete(self, session_id: str) -> None:
        del session_id
        raise SandboxInternalException(self._MESSAGE)

    def connect(
        self,
        session_id: str,
        *,
        pty: bool = True,
        since: int | None = None,
        takeover: bool = False,
        mode: PtySessionRole = "holder",
    ) -> PtyConnectContext:
        del session_id, pty, since, takeover, mode
        return _UnavailablePtyConnectContext(self._MESSAGE)
