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
"""Pool namespace management helpers."""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable
from concurrent.futures import Future, wait
from contextvars import copy_context
from threading import TIMEOUT_MAX, Thread
from uuid import uuid4

from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    PoolDestroyedException,
    PoolDestroyIncompleteException,
)
from opensandbox.manager import SandboxManager
from opensandbox.pool_types import (
    AsyncPoolStateStore,
    PoolDestroyOptions,
    PoolDestroyResult,
    PoolDestroyState,
    PoolDestroyStrategy,
    PoolStateStore,
)
from opensandbox.sync.manager import SandboxManagerSync

logger = logging.getLogger(__name__)


def _drain_timeout(pool_name: str) -> PoolDestroyIncompleteException:
    return PoolDestroyIncompleteException(
        f"Pool destroy drain timed out: pool_name={pool_name}"
    )


def _check_deadline(pool_name: str, deadline: float | None) -> None:
    if deadline is not None and time.monotonic() >= deadline:
        raise _drain_timeout(pool_name)


class SandboxPoolManagerSync:
    """Synchronous manager for shared sandbox pool namespaces."""

    def __init__(
        self,
        *,
        state_store: PoolStateStore,
        connection_config: ConnectionConfigSync | None = None,
        owner_id: str | None = None,
        sandbox_manager_factory: Callable[
            [ConnectionConfigSync], SandboxManagerSync
        ] = SandboxManagerSync.create,
    ) -> None:
        self._state_store = state_store
        self._connection_config = connection_config or ConnectionConfigSync()
        self._owner_id = owner_id or f"pool-manager-{uuid4()}"
        self._sandbox_manager_factory = sandbox_manager_factory

    def destroy(
        self,
        pool_name: str,
        options: PoolDestroyOptions | None = None,
    ) -> PoolDestroyResult:
        options = options or PoolDestroyOptions()
        _validate_destroy_options(options)
        state = self._state_store.get_destroy_state(pool_name)
        if state == PoolDestroyState.DESTROYED:
            return PoolDestroyResult(
                pool_name=pool_name,
                state=PoolDestroyState.DESTROYED,
                drained_idle_count=0,
                killed_idle_count=0,
                persistent_state_cleared=False,
            )

        try:
            self._state_store.begin_destroy(pool_name, self._owner_id)
        except PoolDestroyedException:
            return PoolDestroyResult(
                pool_name=pool_name,
                state=PoolDestroyState.DESTROYED,
                drained_idle_count=0,
                killed_idle_count=0,
                persistent_state_cleared=False,
            )

        drained, killed = self._drain(pool_name, options.drain_timeout.total_seconds())
        try:
            self._state_store.clear_pool_state(pool_name)
        except Exception as exc:
            raise PoolDestroyIncompleteException(
                f"Pool destroy failed to clear persistent state: pool_name={pool_name}",
                exc,
            ) from exc
        try:
            self._state_store.mark_destroyed(
                pool_name,
                self._owner_id,
                options.tombstone_ttl,
            )
        except Exception as exc:
            raise PoolDestroyIncompleteException(
                f"Pool destroy failed to write tombstone: pool_name={pool_name}",
                exc,
            ) from exc
        return PoolDestroyResult(
            pool_name=pool_name,
            state=PoolDestroyState.DESTROYED,
            drained_idle_count=drained,
            killed_idle_count=killed,
            persistent_state_cleared=True,
        )

    def _drain(self, pool_name: str, timeout: float) -> tuple[int, int]:
        if not timeout:
            return self._drain_idle(pool_name, None)

        # Blocking stores and transports cannot be interrupted. The worker owns
        # the manager until the current call exits, but never finalizes the pool.
        deadline = time.monotonic() + timeout
        result: Future[tuple[int, int]] = Future()

        def run() -> None:
            try:
                result.set_result(self._drain_idle(pool_name, deadline))
            except BaseException as exc:
                result.set_exception(exc)

        Thread(
            target=copy_context().run,
            args=(run,),
            name="opensandbox-drain",
            daemon=True,
        ).start()
        while not result.done():
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise _drain_timeout(pool_name)
            wait([result], timeout=min(remaining, TIMEOUT_MAX))
        counts = result.result()
        _check_deadline(pool_name, deadline)
        return counts

    def _drain_idle(self, pool_name: str, deadline: float | None) -> tuple[int, int]:
        manager = self._sandbox_manager_factory(self._connection_for_pool_resource())
        drained = killed = 0
        try:
            while True:
                _check_deadline(pool_name, deadline)
                sandbox_id = self._state_store.try_take_idle(pool_name)
                if sandbox_id is None:
                    _check_deadline(pool_name, deadline)
                    return drained, killed
                # A late take already removed this ID. Finish its best-effort
                # cleanup, then check the budget before taking another.
                drained += 1
                try:
                    manager.kill_sandbox(sandbox_id)
                    killed += 1
                except Exception as exc:
                    logger.warning(
                        "destroy: failed to kill idle sandbox: pool_name=%s sandbox_id=%s error=%s",
                        pool_name,
                        sandbox_id,
                        exc,
                    )
        finally:
            manager.close()

    def _connection_for_pool_resource(self) -> ConnectionConfigSync:
        if (
            self._connection_config.transport is not None
            and not self._connection_config._owns_transport
        ):
            return self._connection_config
        config = self._connection_config.model_copy(update={"transport": None})
        config._owns_transport = True
        return config


# Keep a strong reference while a cancelled drain releases its manager.
_closing_drains: set[asyncio.Task[tuple[int, int]]] = set()


def _observe_drain(task: asyncio.Task[tuple[int, int]]) -> None:
    _closing_drains.discard(task)
    if not task.cancelled():
        task.exception()


class SandboxPoolManagerAsync:
    """Async manager for shared sandbox pool namespaces."""

    def __init__(
        self,
        *,
        state_store: AsyncPoolStateStore,
        connection_config: ConnectionConfig | None = None,
        owner_id: str | None = None,
        sandbox_manager_factory: Callable[
            [ConnectionConfig], Awaitable[SandboxManager]
        ] = SandboxManager.create,
    ) -> None:
        self._state_store = state_store
        self._connection_config = connection_config or ConnectionConfig()
        self._owner_id = owner_id or f"pool-manager-{uuid4()}"
        self._sandbox_manager_factory = sandbox_manager_factory

    async def destroy(
        self,
        pool_name: str,
        options: PoolDestroyOptions | None = None,
    ) -> PoolDestroyResult:
        options = options or PoolDestroyOptions()
        _validate_destroy_options(options)
        state = await self._state_store.get_destroy_state(pool_name)
        if state == PoolDestroyState.DESTROYED:
            return PoolDestroyResult(
                pool_name=pool_name,
                state=PoolDestroyState.DESTROYED,
                drained_idle_count=0,
                killed_idle_count=0,
                persistent_state_cleared=False,
            )

        try:
            await self._state_store.begin_destroy(pool_name, self._owner_id)
        except PoolDestroyedException:
            return PoolDestroyResult(
                pool_name=pool_name,
                state=PoolDestroyState.DESTROYED,
                drained_idle_count=0,
                killed_idle_count=0,
                persistent_state_cleared=False,
            )

        drained, killed = await self._drain(
            pool_name, options.drain_timeout.total_seconds()
        )
        try:
            await self._state_store.clear_pool_state(pool_name)
        except Exception as exc:
            raise PoolDestroyIncompleteException(
                f"Pool destroy failed to clear persistent state: pool_name={pool_name}",
                exc,
            ) from exc
        try:
            await self._state_store.mark_destroyed(
                pool_name,
                self._owner_id,
                options.tombstone_ttl,
            )
        except Exception as exc:
            raise PoolDestroyIncompleteException(
                f"Pool destroy failed to write tombstone: pool_name={pool_name}",
                exc,
            ) from exc
        return PoolDestroyResult(
            pool_name=pool_name,
            state=PoolDestroyState.DESTROYED,
            drained_idle_count=drained,
            killed_idle_count=killed,
            persistent_state_cleared=True,
        )

    async def _drain(self, pool_name: str, timeout: float) -> tuple[int, int]:
        if not timeout:
            return await self._drain_idle(pool_name, None)

        deadline = time.monotonic() + timeout
        task = asyncio.create_task(self._drain_idle(pool_name, deadline))
        try:
            done, _ = await asyncio.wait(
                {task}, timeout=max(0, deadline - time.monotonic())
            )
            if not done:
                raise _drain_timeout(pool_name)
            counts = task.result()
            _check_deadline(pool_name, deadline)
            return counts
        finally:
            if not task.done():
                task.cancel()
            _closing_drains.add(task)
            task.add_done_callback(_observe_drain)

    async def _drain_idle(
        self, pool_name: str, deadline: float | None
    ) -> tuple[int, int]:
        manager = await self._sandbox_manager_factory(
            self._connection_for_pool_resource()
        )
        drained = killed = 0
        try:
            while True:
                _check_deadline(pool_name, deadline)
                sandbox_id = await self._state_store.try_take_idle(pool_name)
                if sandbox_id is None:
                    _check_deadline(pool_name, deadline)
                    return drained, killed
                # A late take already removed this ID. Finish its best-effort
                # cleanup, then check the budget before taking another.
                drained += 1
                try:
                    await manager.kill_sandbox(sandbox_id)
                    killed += 1
                except Exception as exc:
                    logger.warning(
                        "destroy: failed to kill idle sandbox: pool_name=%s sandbox_id=%s error=%s",
                        pool_name,
                        sandbox_id,
                        exc,
                    )
        finally:
            await manager.close()

    def _connection_for_pool_resource(self) -> ConnectionConfig:
        if (
            self._connection_config.transport is not None
            and not self._connection_config._owns_transport
        ):
            return self._connection_config
        config = self._connection_config.model_copy(update={"transport": None})
        config._owns_transport = True
        return config


def _validate_destroy_options(options: PoolDestroyOptions) -> None:
    if options.strategy is not PoolDestroyStrategy.FORCE:
        raise ValueError("Only FORCE pool destroy strategy is supported")


SandboxPoolManager = SandboxPoolManagerSync

__all__ = [
    "SandboxPoolManager",
    "SandboxPoolManagerAsync",
    "SandboxPoolManagerSync",
]
