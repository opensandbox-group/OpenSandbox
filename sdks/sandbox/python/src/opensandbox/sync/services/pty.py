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
Synchronous interactive PTY service interface.
"""

from __future__ import annotations

from collections.abc import Iterator
from types import TracebackType
from typing import Protocol

from opensandbox.exceptions import SandboxInternalException
from opensandbox.models.pty import (
    PtyFrame,
    PtySession,
    PtySessionRole,
    PtySessionStatus,
)


class PtyConnectionSync(Protocol):
    """Interactive synchronous WebSocket connection to an execd PTY session."""

    @property
    def close_code(self) -> int | None: ...

    @property
    def close_reason(self) -> str | None: ...

    @property
    def taken_over(self) -> bool: ...

    def send_stdin(self, data: bytes | str) -> None: ...

    def resize(self, cols: int, rows: int) -> None: ...

    def send_signal(self, signal: str) -> None: ...

    def ping(self) -> None: ...

    def recv(self, timeout: float | None = None) -> PtyFrame | None: ...

    def __iter__(self) -> Iterator[PtyFrame]: ...

    def close(self) -> None: ...

    def __enter__(self) -> PtyConnectionSync: ...

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: TracebackType | None,
    ) -> None: ...


class PtyServiceSync(Protocol):
    """Synchronous service for interactive PTY and pipe shell sessions."""

    def create(
        self,
        *,
        cwd: str | None = None,
        command: str | None = None,
    ) -> PtySession: ...

    def get_status(self, session_id: str) -> PtySessionStatus: ...

    def delete(self, session_id: str) -> None: ...

    def connect(
        self,
        session_id: str,
        *,
        pty: bool = True,
        since: int | None = None,
        takeover: bool = False,
        mode: PtySessionRole = "holder",
    ) -> PtyConnectionSync: ...


class UnavailablePtyServiceSync:
    """Fallback sync PTY service used when a custom AdapterFactorySync omits ``create_pty_service``."""

    _MESSAGE = (
        "PTY service is not available: the adapter factory did not provide a PtyServiceSync."
    )

    def create(
        self,
        *,
        cwd: str | None = None,
        command: str | None = None,
    ) -> PtySession:
        del cwd, command
        raise SandboxInternalException(self._MESSAGE)

    def get_status(self, session_id: str) -> PtySessionStatus:
        del session_id
        raise SandboxInternalException(self._MESSAGE)

    def delete(self, session_id: str) -> None:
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
    ) -> PtyConnectionSync:
        del session_id, pty, since, takeover, mode
        raise SandboxInternalException(self._MESSAGE)
