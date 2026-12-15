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
"""Internal kill-outcome classification and detached sandbox_destroyer dispatch."""

from __future__ import annotations

import asyncio
import inspect
import logging
import threading
from collections.abc import Awaitable
from typing import TYPE_CHECKING

from opensandbox.exceptions import SandboxApiException
from opensandbox.pool_types import (
    AsyncPooledSandboxDestroyer,
    PooledSandboxDestroyContext,
    PooledSandboxDestroyer,
    PooledSandboxDestroyReason,
    PooledSandboxKillOutcome,
)

if TYPE_CHECKING:
    from opensandbox.sandbox import Sandbox
    from opensandbox.sync.sandbox import SandboxSync

logger = logging.getLogger(__name__)

# Module-level strong references for in-flight detached async destroyer tasks so
# short-lived pool/manager instances (or a pool GC'd right after shutdown) cannot
# orphan pending callbacks before they finish or log failures.
_INFLIGHT_ASYNC_DESTROYER_TASKS: set[asyncio.Task[None]] = set()


def classify_kill_error(error: BaseException | None) -> PooledSandboxKillOutcome:
    """Classify a remote kill result into its OSEP-0005 kill outcome."""
    if error is None:
        return PooledSandboxKillOutcome.KILLED
    if isinstance(error, SandboxApiException) and error.status_code == 404:
        return PooledSandboxKillOutcome.NOT_FOUND
    return PooledSandboxKillOutcome.FAILED


def dispatch_sync_sandbox_destroyer(
    destroyer: PooledSandboxDestroyer | None,
    *,
    pool_name: str,
    owner_id: str,
    sandbox_id: str,
    reason: PooledSandboxDestroyReason,
    kill_outcome: PooledSandboxKillOutcome,
    sandbox: SandboxSync | None = None,
) -> None:
    """Invoke a sync ``sandbox_destroyer`` detached on a daemon thread."""
    if destroyer is None:
        return
    context = PooledSandboxDestroyContext(
        pool_name=pool_name,
        owner_id=owner_id,
        sandbox_id=sandbox_id,
        reason=reason,
        kill_outcome=kill_outcome,
        sandbox=sandbox,
    )

    def _run() -> None:
        try:
            destroyer(context)
        except Exception as exc:
            logger.warning(
                "Pooled sandbox destroyer failed: pool_name=%s owner_id=%s "
                "sandbox_id=%s reason=%s kill_outcome=%s error=%s",
                context.pool_name,
                context.owner_id,
                context.sandbox_id,
                context.reason.value,
                context.kill_outcome.value,
                exc,
            )

    try:
        thread = threading.Thread(
            target=_run,
            name=f"sandbox-pool-destroyer-{pool_name}",
            daemon=True,
        )
        thread.start()
    except Exception as exc:
        logger.warning(
            "Failed to schedule pooled sandbox destroyer: pool_name=%s owner_id=%s "
            "sandbox_id=%s reason=%s kill_outcome=%s error=%s",
            context.pool_name,
            context.owner_id,
            context.sandbox_id,
            context.reason.value,
            context.kill_outcome.value,
            exc,
        )


def dispatch_async_sandbox_destroyer(
    destroyer: AsyncPooledSandboxDestroyer | None,
    *,
    pool_name: str,
    owner_id: str,
    sandbox_id: str,
    reason: PooledSandboxDestroyReason,
    kill_outcome: PooledSandboxKillOutcome,
    sandbox: Sandbox | None = None,
) -> None:
    """Invoke an async ``sandbox_destroyer`` detached without blocking the caller."""
    if destroyer is None:
        return
    context = PooledSandboxDestroyContext(
        pool_name=pool_name,
        owner_id=owner_id,
        sandbox_id=sandbox_id,
        reason=reason,
        kill_outcome=kill_outcome,
        sandbox=sandbox,
    )

    def _log_failure(exc: Exception) -> None:
        logger.warning(
            "Pooled sandbox destroyer failed: pool_name=%s owner_id=%s "
            "sandbox_id=%s reason=%s kill_outcome=%s error=%s",
            context.pool_name,
            context.owner_id,
            context.sandbox_id,
            context.reason.value,
            context.kill_outcome.value,
            exc,
        )

    try:
        result = destroyer(context)
    except Exception as exc:
        _log_failure(exc)
        return

    if not inspect.isawaitable(result):
        return

    async def _run_awaitable(awaitable: Awaitable[None]) -> None:
        try:
            await awaitable
        except Exception as exc:
            _log_failure(exc)

    wrapper = _run_awaitable(result)
    try:
        task = asyncio.create_task(
            wrapper,
            name=f"sandbox-pool-destroyer-{pool_name}",
        )
    except RuntimeError as exc:
        wrapper.close()
        if inspect.iscoroutine(result):
            result.close()
        logger.warning(
            "Failed to schedule pooled sandbox destroyer: pool_name=%s owner_id=%s "
            "sandbox_id=%s reason=%s kill_outcome=%s error=%s",
            context.pool_name,
            context.owner_id,
            context.sandbox_id,
            context.reason.value,
            context.kill_outcome.value,
            exc,
        )
        return

    _INFLIGHT_ASYNC_DESTROYER_TASKS.add(task)
    task.add_done_callback(_INFLIGHT_ASYNC_DESTROYER_TASKS.discard)
