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
Isolated session service interface.

Protocol for namespace-isolated execution operations (OSEP-0013).
"""

from __future__ import annotations

import logging
from collections.abc import AsyncIterator
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from typing import Protocol

from opensandbox.models.execd import Execution, ExecutionHandlers
from opensandbox.models.isolated import (
    BindMount,
    CreateIsolatedSessionRequest,
    IsolatedBackgroundRun,
    IsolatedCapabilities,
    IsolatedCommitResult,
    IsolatedRunLogs,
    IsolatedRunOpts,
    IsolatedRunStatus,
    IsolatedSessionInfo,
    IsolatedSessionState,
    IsolatedSessionSummary,
    IsolatedWorkspaceSpec,
)
from opensandbox.services.filesystem import Filesystem

logger = logging.getLogger(__name__)


class IsolationSession(Protocol):
    """Handle to a single isolated bash session."""

    @property
    def session_id(self) -> str: ...

    @property
    def info(self) -> IsolatedSessionInfo: ...

    @property
    def files(self) -> Filesystem: ...

    async def run(
        self,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
        handlers: ExecutionHandlers | None = None,
    ) -> Execution: ...

    async def run_background(
        self,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
    ) -> IsolatedBackgroundRun:
        """Start *code* detached inside the session and return a run handle.

        The run's combined output and exit code are captured by execd; poll
        them with :meth:`run_status` and :meth:`run_logs`. The run is not
        time-limited and idle GC is suspended while it is active.
        """
        ...

    async def run_status(self, run_id: str) -> IsolatedRunStatus:
        """Return the lifecycle state of a background run."""
        ...

    async def run_logs(self, run_id: str, cursor: int = 0) -> IsolatedRunLogs:
        """Return the background run's log from *cursor* plus the next cursor.

        Each call returns at most 16 MiB; pass the returned ``cursor`` to
        fetch the remainder. Per-run log retention is capped at 16 MiB
        (output beyond it is discarded when the run finishes), so drain
        incrementally while the run is active if more than one page is needed.
        """
        ...

    async def get(self) -> IsolatedSessionState: ...

    async def diff(self, *, path: str | None = None) -> bytes:
        """Download a persisted overlay upper directory as ``.tar.gz`` bytes."""
        ...

    def diff_stream(self, *, path: str | None = None) -> AsyncIterator[bytes]:
        """Stream a persisted overlay upper directory as ``.tar.gz`` chunks."""
        ...

    async def commit(
        self,
        *,
        paths: list[str] | None = None,
        reset_upper_after: bool = False,
    ) -> IsolatedCommitResult:
        """Merge persisted overlay upper changes into lower mounts (per-entry atomic replacement; upper preserved on error for idempotent retry)."""
        ...

    async def delete(self) -> None: ...


class IsolationService(Protocol):
    """Service for managing namespace-isolated bash sessions."""

    async def create(
        self, request: CreateIsolatedSessionRequest
    ) -> IsolationSession: ...

    async def attach(self, session_id: str) -> IsolationSession:
        """Rebuild a session handle from an existing ``session_id``.

        Fetches the current session state from execd and returns the same
        handle type as :meth:`create`. Useful for stateless callers (e.g.
        serverless workers restarted mid-flight) that only have a session ID.

        When the execd side echoes the creation-parameter fields (``profile``,
        ``workspace``, ``binds`` etc.), they populate ``handle.info``. Older
        execd builds omit these fields; ``handle.info`` then only carries the
        session ID (creation-parameter fields are ``None``) but ``run``/``get``/
        ``delete``/``files`` still work because they only need the session ID.

        Raises the SDK's standard not-found error when the session does not
        exist on execd.
        """
        ...

    async def capabilities(self) -> IsolatedCapabilities: ...

    async def list(self) -> list[IsolatedSessionSummary]: ...

    async def diff(self, session_id: str, *, path: str | None = None) -> bytes:
        """Download a persisted overlay upper directory as ``.tar.gz`` bytes."""
        ...

    def diff_stream(
        self, session_id: str, *, path: str | None = None
    ) -> AsyncIterator[bytes]:
        """Stream a persisted overlay upper directory as ``.tar.gz`` chunks."""
        ...

    async def commit(
        self,
        session_id: str,
        *,
        paths: list[str] | None = None,
        reset_upper_after: bool = False,
    ) -> IsolatedCommitResult:
        """Merge persisted overlay upper changes into lower mounts (per-entry atomic replacement; upper preserved on error for idempotent retry)."""
        ...

    async def run_once(
        self,
        code: str,
        *,
        workspace: str,
        workspace_mode: str | None = None,
        opts: IsolatedRunOpts | None = None,
        handlers: ExecutionHandlers | None = None,
        profile: str | None = None,
        share_net: bool | None = None,
        binds: list[BindMount] | None = None,
    ) -> Execution:
        """Create a session, run *code*, and delete the session (auto-cleanup)."""
        ...

    def session(
        self,
        request: CreateIsolatedSessionRequest,
    ) -> AbstractAsyncContextManager[IsolationSession]:
        """Async context manager: create a session and delete it on exit."""
        ...


class IsolationServiceMixin:
    """Default implementations for :class:`IsolationService` convenience helpers.

    Concrete adapters provide ``create``/``capabilities`` and inherit
    ``run_once``/``session`` from this mixin (mirrors Kotlin's default
    interface methods). ``create`` is the only required dependency.
    """

    async def create(
        self, request: CreateIsolatedSessionRequest
    ) -> IsolationSession: ...

    async def run_once(
        self,
        code: str,
        *,
        workspace: str,
        workspace_mode: str | None = None,
        opts: IsolatedRunOpts | None = None,
        handlers: ExecutionHandlers | None = None,
        profile: str | None = None,
        share_net: bool | None = None,
        binds: list[BindMount] | None = None,
    ) -> Execution:
        request = CreateIsolatedSessionRequest(
            workspace=IsolatedWorkspaceSpec(path=workspace, mode=workspace_mode),
            profile=profile,
            share_net=share_net,
            binds=binds,
        )
        session = await self.create(request)
        try:
            return await session.run(code, opts=opts, handlers=handlers)
        finally:
            try:
                await session.delete()
            except Exception:
                logger.warning(
                    "failed to delete isolated session %s", session.session_id
                )

    @asynccontextmanager
    async def session(
        self,
        request: CreateIsolatedSessionRequest,
    ) -> AsyncIterator[IsolationSession]:
        session = await self.create(request)
        try:
            yield session
        finally:
            try:
                await session.delete()
            except Exception:
                logger.warning(
                    "failed to delete isolated session %s", session.session_id
                )
