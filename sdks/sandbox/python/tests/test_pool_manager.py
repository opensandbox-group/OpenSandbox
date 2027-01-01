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

from __future__ import annotations

import asyncio
from datetime import timedelta
from threading import Event
from typing import Any, cast

import httpx
import pytest

from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import PoolDestroyIncompleteException
from opensandbox.manager import SandboxManager
from opensandbox.pool import (
    InMemoryAsyncPoolStateStore,
    InMemoryPoolStateStore,
    PoolDestroyOptions,
    PoolDestroyState,
    SandboxPoolManagerAsync,
    SandboxPoolManagerSync,
)


def test_pool_manager_destroy_drains_idle_clears_state_and_writes_tombstone() -> None:
    store = InMemoryPoolStateStore()
    store.set_max_idle("pool", 2)
    store.set_idle_entry_ttl("pool", timedelta(minutes=5))
    store.put_idle("pool", "id-1")
    store.put_idle("pool", "id-2")
    manager = _RecordingManager()
    pool_manager = SandboxPoolManagerSync(
        state_store=store,
        owner_id="destroyer",
        sandbox_manager_factory=lambda config: manager,  # type: ignore[arg-type,return-value]
    )

    result = pool_manager.destroy("pool", PoolDestroyOptions())

    assert result.pool_name == "pool"
    assert result.state == PoolDestroyState.DESTROYED
    assert result.drained_idle_count == 2
    assert result.killed_idle_count == 2
    assert result.persistent_state_cleared
    assert manager.killed == ["id-1", "id-2"]
    assert manager.closed
    assert store.snapshot_counters("pool").idle_count == 0
    assert store.get_max_idle("pool") is None
    assert store.get_destroy_state("pool") == PoolDestroyState.DESTROYED


def test_pool_manager_destroy_failure_leaves_destroying_for_retry() -> None:
    store = _FailingClearStore()
    store.put_idle("pool", "id-1")
    manager = _RecordingManager()
    pool_manager = SandboxPoolManagerSync(
        state_store=store,
        owner_id="destroyer",
        sandbox_manager_factory=lambda config: manager,  # type: ignore[arg-type,return-value]
    )

    with pytest.raises(PoolDestroyIncompleteException):
        pool_manager.destroy("pool")

    assert manager.killed == ["id-1"]
    assert manager.closed
    assert store.get_destroy_state("pool") == PoolDestroyState.DESTROYING


def test_pool_manager_zero_drain_timeout_means_no_timeout() -> None:
    store = InMemoryPoolStateStore()
    store.put_idle("pool", "id-1")
    manager = _RecordingManager()
    pool_manager = SandboxPoolManagerSync(
        state_store=store,
        owner_id="destroyer",
        sandbox_manager_factory=lambda config: manager,  # type: ignore[arg-type,return-value]
    )

    result = pool_manager.destroy(
        "pool",
        PoolDestroyOptions(drain_timeout=timedelta(0)),
    )

    assert result.state == PoolDestroyState.DESTROYED
    assert result.drained_idle_count == 1
    assert manager.killed == ["id-1"]


@pytest.mark.asyncio
async def test_async_pool_manager_destroy_drains_idle_clears_state_and_writes_tombstone() -> (
    None
):
    store = InMemoryAsyncPoolStateStore()
    await store.set_max_idle("pool", 2)
    await store.set_idle_entry_ttl("pool", timedelta(minutes=5))
    await store.put_idle("pool", "id-1")
    await store.put_idle("pool", "id-2")
    manager = _RecordingAsyncManager()
    pool_manager = SandboxPoolManagerAsync(
        state_store=store,
        owner_id="destroyer",
        sandbox_manager_factory=lambda config: _async_manager_factory(manager),
    )

    result = await pool_manager.destroy("pool", PoolDestroyOptions())

    assert result.pool_name == "pool"
    assert result.state == PoolDestroyState.DESTROYED
    assert result.drained_idle_count == 2
    assert result.killed_idle_count == 2
    assert result.persistent_state_cleared
    assert manager.killed == ["id-1", "id-2"]
    assert manager.closed
    assert (await store.snapshot_counters("pool")).idle_count == 0
    assert await store.get_max_idle("pool") is None
    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYED


@pytest.mark.parametrize("block", ["take", "kill"])
def test_destroy_timeout_leaves_current_cleanup_to_worker(block: str) -> None:
    release = Event()
    closed = Event()

    class Store(InMemoryPoolStateStore):
        def try_take_idle(self, pool_name: str) -> str | None:
            if block == "take":
                release.wait(3)
            return super().try_take_idle(pool_name)

    class Manager(_RecordingManager):
        def kill_sandbox(self, sandbox_id: str) -> None:
            if block == "kill":
                release.wait(3)
            super().kill_sandbox(sandbox_id)

        def close(self) -> None:
            super().close()
            closed.set()

    store = Store()
    store.put_idle("pool", "first")
    store.put_idle("pool", "second")
    manager = Manager()
    pool = SandboxPoolManagerSync(
        state_store=store,
        sandbox_manager_factory=lambda config: manager,  # type: ignore[arg-type,return-value]
    )
    try:
        with pytest.raises(PoolDestroyIncompleteException, match="timed out"):
            pool.destroy(
                "pool", PoolDestroyOptions(drain_timeout=timedelta(milliseconds=100))
            )
        assert not closed.is_set()
        assert store.get_destroy_state("pool") == PoolDestroyState.DESTROYING
    finally:
        release.set()
    assert closed.wait(3)
    assert manager.killed == ["first"]
    assert store.try_take_idle("pool") == "second"


@pytest.mark.asyncio
@pytest.mark.parametrize("block", ["take", "kill"])
async def test_async_destroy_timeout_cancels_drain_and_allows_retry(block: str) -> None:
    closed = asyncio.Event()
    cancelled = asyncio.Event()

    async def stall_once() -> None:
        if not cancelled.is_set():
            try:
                await asyncio.Event().wait()
            except asyncio.CancelledError:
                cancelled.set()
                raise

    class Store(InMemoryAsyncPoolStateStore):
        async def try_take_idle(self, pool_name: str) -> str | None:
            if block == "take":
                await stall_once()
            return await super().try_take_idle(pool_name)

    class Manager(_RecordingAsyncManager):
        async def kill_sandbox(self, sandbox_id: str) -> None:
            if block == "kill":
                await stall_once()
            await super().kill_sandbox(sandbox_id)

        async def close(self) -> None:
            await super().close()
            closed.set()

    store = Store()
    await store.put_idle("pool", "first")
    await store.put_idle("pool", "second")
    pool = SandboxPoolManagerAsync(
        state_store=store,
        sandbox_manager_factory=lambda config: _async_manager_factory(Manager()),
    )
    options = PoolDestroyOptions(drain_timeout=timedelta(milliseconds=100))
    with pytest.raises(PoolDestroyIncompleteException, match="timed out"):
        await asyncio.wait_for(pool.destroy("pool", options), timeout=3)
    await asyncio.wait_for(closed.wait(), timeout=3)
    assert cancelled.is_set()
    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYING
    result = await pool.destroy("pool", PoolDestroyOptions(drain_timeout=timedelta(0)))
    assert result.state == PoolDestroyState.DESTROYED
    assert result.killed_idle_count == (2 if block == "take" else 1)


class _RecordingManager:
    def __init__(self) -> None:
        self.killed: list[str] = []
        self.closed = False

    def kill_sandbox(self, sandbox_id: str) -> None:
        self.killed.append(sandbox_id)

    def close(self) -> None:
        self.closed = True


class _RecordingAsyncManager:
    def __init__(self) -> None:
        self.killed: list[str] = []
        self.closed = False

    async def kill_sandbox(self, sandbox_id: str) -> None:
        self.killed.append(sandbox_id)

    async def close(self) -> None:
        self.closed = True


class _FailingClearStore(InMemoryPoolStateStore):
    def clear_pool_state(self, pool_name: str) -> None:
        raise RuntimeError("clear failed")


async def _async_manager_factory(
    manager: _RecordingAsyncManager,
) -> SandboxManager:
    return cast(SandboxManager, manager)


def test_pool_manager_preserves_user_managed_sync_transport() -> None:
    transport = _SyncTransport()
    captured: list[ConnectionConfigSync] = []

    def manager_factory(config: ConnectionConfigSync) -> _RecordingManager:
        captured.append(config)
        return _RecordingManager()

    pool_manager = SandboxPoolManagerSync(
        state_store=InMemoryPoolStateStore(),
        connection_config=ConnectionConfigSync(transport=transport),
        sandbox_manager_factory=manager_factory,  # type: ignore[arg-type,return-value]
    )

    pool_manager.destroy("pool")

    assert captured[0].transport is transport
    assert not captured[0]._owns_transport


class _SyncTransport(httpx.BaseTransport):
    def handle_request(self, request: Any) -> Any:
        return httpx.Response(200, request=request)
