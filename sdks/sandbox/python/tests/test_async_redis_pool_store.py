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
import shutil
import subprocess
import tempfile
import time
from collections.abc import Iterator
from datetime import datetime, timedelta, timezone
from typing import Any
from unittest.mock import AsyncMock

import pytest
from redis import Redis
from redis.asyncio import Redis as AsyncRedis
from redis.exceptions import ConnectionError as RedisConnectionError
from test_redis_pool_store import _FakeRedis

from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import (
    PoolDestroyedException,
    PoolStateStoreUnavailableException,
)
from opensandbox.pool import PoolCreationSpec, SandboxPoolAsync
from opensandbox.pool_redis import AsyncRedisPoolStateStore, RedisPoolStateStore
from opensandbox.pool_types import PoolDestroyState


@pytest.fixture()
async def async_redis_store() -> tuple[AsyncRedisPoolStateStore, Any, str]:
    redis_client = _FakeAsyncRedis()
    key_prefix = "opensandbox:test:async"
    store = AsyncRedisPoolStateStore(redis_client, key_prefix=key_prefix)
    return store, redis_client, key_prefix


@pytest.mark.asyncio
async def test_async_redis_store_put_and_take_idle_fifo(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store

    await store.put_idle("pool", "id-1")
    await store.put_idle("pool", "id-2")
    await store.put_idle("pool", "id-3")

    assert await store.try_take_idle("pool") == "id-1"
    assert await store.try_take_idle("pool") == "id-2"
    assert await store.try_take_idle("pool") == "id-3"
    assert await store.try_take_idle("pool") is None


@pytest.mark.asyncio
async def test_async_redis_store_put_idle_is_idempotent(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store

    await store.put_idle("pool", "id-1")
    await store.put_idle("pool", "id-1")

    assert (await store.snapshot_counters("pool")).idle_count == 1
    assert await store.try_take_idle("pool") == "id-1"
    assert await store.try_take_idle("pool") is None


@pytest.mark.asyncio
async def test_async_redis_store_reap_expired_idle(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store

    await store.set_idle_entry_ttl("pool", timedelta(milliseconds=50))
    await store.put_idle("pool", "id-1")
    await asyncio.sleep(0.1)
    assert (await store.snapshot_counters("pool")).idle_count == 1

    await store.reap_expired_idle("pool", datetime.now(timezone.utc))

    assert (await store.snapshot_counters("pool")).idle_count == 0
    assert await store.try_take_idle("pool") is None


@pytest.mark.asyncio
async def test_async_redis_store_try_take_idle_min_ttl_surfaces_alive_below_threshold(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store
    await store.set_idle_entry_ttl("pool", timedelta(seconds=5))
    await store.put_idle("pool", "id-1")
    await store.put_idle("pool", "id-2")

    result = await store.try_take_idle_min_ttl("pool", timedelta(seconds=60))
    assert result.sandbox_id is None
    assert set(result.discarded_alive_sandbox_ids) == {"id-1", "id-2"}
    assert (await store.snapshot_counters("pool")).idle_count == 0


@pytest.mark.asyncio
async def test_async_redis_store_try_take_idle_min_ttl_returns_above_threshold(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store
    await store.set_idle_entry_ttl("pool", timedelta(minutes=10))
    await store.put_idle("pool", "id-1")

    result = await store.try_take_idle_min_ttl("pool", timedelta(seconds=60))
    assert result.sandbox_id == "id-1"
    assert result.discarded_alive_sandbox_ids == ()


@pytest.mark.asyncio
async def test_async_redis_store_reap_expired_idle_min_ttl_returns_alive_evicted(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store
    await store.set_idle_entry_ttl("pool", timedelta(seconds=5))
    await store.put_idle("pool", "id-1")
    await store.put_idle("pool", "id-2")

    discarded_alive = await store.reap_expired_idle_min_ttl(
        "pool", datetime.now(timezone.utc), timedelta(seconds=60)
    )

    assert set(discarded_alive) == {"id-1", "id-2"}
    assert (await store.snapshot_counters("pool")).idle_count == 0


@pytest.mark.asyncio
async def test_async_redis_store_primary_lock_owner_semantics(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store

    assert await store.try_acquire_primary_lock("pool", "owner-1", timedelta(seconds=60))
    assert await store.try_acquire_primary_lock("pool", "owner-1", timedelta(seconds=60))
    assert await store.renew_primary_lock("pool", "owner-1", timedelta(seconds=60))
    assert not await store.try_acquire_primary_lock(
        "pool", "owner-2", timedelta(seconds=60)
    )
    assert not await store.renew_primary_lock("pool", "owner-2", timedelta(seconds=60))

    await store.release_primary_lock("pool", "owner-2")
    assert not await store.try_acquire_primary_lock(
        "pool", "owner-2", timedelta(seconds=60)
    )

    await store.release_primary_lock("pool", "owner-1")
    assert await store.try_acquire_primary_lock("pool", "owner-2", timedelta(seconds=60))


@pytest.mark.asyncio
async def test_async_redis_store_max_idle_is_shared(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store

    assert await store.get_max_idle("pool") is None
    await store.set_max_idle("pool", 7)
    assert await store.get_max_idle("pool") == 7
    await store.set_max_idle("pool", 0)
    assert await store.get_max_idle("pool") == 0


@pytest.fixture()
def redis_socket() -> Iterator[str]:
    executable = shutil.which("redis-server")
    if not executable:
        pytest.skip("redis-server is required to exercise the warmup Lua script")

    # Keep the Unix socket path short even on macOS. Never use a shared Redis.
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        path = f"{directory}/redis.sock"
        with subprocess.Popen(
            [executable, "--port", "0", "--unixsocket", path, "--save", ""],
            cwd=directory,
        ) as server:
            try:
                deadline = time.monotonic() + 5
                with Redis(unix_socket_path=path) as client:
                    while True:
                        try:
                            client.ping()
                            break
                        except RedisConnectionError:
                            if server.poll() is not None or time.monotonic() >= deadline:
                                raise
                            time.sleep(0.01)
                yield path
            finally:
                server.terminate()


@pytest.mark.asyncio
async def test_redis_warmup_counts_expired_entries_until_reaped(redis_socket: str) -> None:
    with Redis(unix_socket_path=redis_socket) as client:
        async with AsyncRedis(unix_socket_path=redis_socket) as async_client:
            store = RedisPoolStateStore(client)
            remote = AsyncRedisPoolStateStore(async_client)
            store.set_max_idle("pool", 1)
            assert store.try_put_idle_for_warmup("pool", "first")
            assert not await remote.try_put_idle_for_warmup("pool", "late")

            # Expire the entry without reaping it or relying on wall-clock sleeps.
            client.hset(store._idle_expires_key("pool"), "first", "0")
            assert not store.try_put_idle_for_warmup("pool", "late")
            assert not await remote.try_put_idle_for_warmup("pool", "late")
            assert store.snapshot_counters("pool").idle_count == 1

            store.reap_expired_idle("pool", datetime.now(timezone.utc))
            assert await remote.try_put_idle_for_warmup("pool", "late")
            assert store.try_take_idle("pool") == "late"
            assert store.try_take_idle("pool") is None


@pytest.mark.asyncio
async def test_async_redis_warmup_dropped_after_remote_resize_to_zero(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, client, prefix = async_redis_store
    remote = AsyncRedisPoolStateStore(client, prefix)
    closed = asyncio.Event()
    sandbox = AsyncMock(id="late")
    sandbox.is_healthy.return_value = True
    sandbox.close.side_effect = closed.set

    async def shrink_during_warmup(_: Any) -> None:
        await remote.set_max_idle("pool", 0)

    pool = SandboxPoolAsync(
        pool_name="pool",
        max_idle=1,
        state_store=store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=AsyncMock(),
        sandbox_creator=AsyncMock(return_value=sandbox),
        warmup_sandbox_preparer=shrink_during_warmup,
    )
    await pool.start()
    try:
        await asyncio.wait_for(closed.wait(), timeout=2)
        sandbox.kill.assert_awaited_once()
        assert (await pool.snapshot()).failure_count == 0
        assert (await remote.snapshot_counters("pool")).idle_count == 0
        assert await remote.try_take_idle("pool") is None
    finally:
        await pool.shutdown(False)


@pytest.mark.asyncio
async def test_async_redis_store_destroy_fences_writes_and_preserves_tombstone(
    async_redis_store: tuple[AsyncRedisPoolStateStore, Any, str],
) -> None:
    store, _, _ = async_redis_store
    await store.put_idle("pool", "id-1")
    assert await store.try_acquire_primary_lock("pool", "owner-1", timedelta(seconds=60))

    await store.begin_destroy("pool", "destroyer")

    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYING
    assert not await store.try_acquire_primary_lock(
        "pool", "owner-1", timedelta(seconds=60)
    )
    assert not await store.renew_primary_lock("pool", "owner-1", timedelta(seconds=60))
    with pytest.raises(PoolDestroyedException):
        await store.put_idle("pool", "id-2")
    with pytest.raises(PoolDestroyedException):
        await store.set_max_idle("pool", 2)

    await store.clear_pool_state("pool")
    assert (await store.snapshot_counters("pool")).idle_count == 0
    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYING

    await store.mark_destroyed("pool", "destroyer", timedelta(seconds=60))
    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYED
    with pytest.raises(PoolDestroyedException):
        await store.begin_destroy("pool", "destroyer-2")
    assert await store.get_destroy_state("pool") == PoolDestroyState.DESTROYED


@pytest.mark.asyncio
async def test_async_redis_store_wraps_client_failures() -> None:
    store = AsyncRedisPoolStateStore(_BrokenAsyncRedis())

    with pytest.raises(PoolStateStoreUnavailableException):
        await store.get_max_idle("pool")


def test_async_redis_store_rejects_sync_client_shape() -> None:
    with pytest.raises(TypeError, match="redis.asyncio.Redis"):
        AsyncRedisPoolStateStore(_FakeSyncRedis())


class _BrokenAsyncRedis(AsyncRedis):
    def __init__(self) -> None:
        pass

    async def eval(self, script: str, numkeys: int, *args: str) -> str | int | None:
        raise RuntimeError("redis unavailable")

    async def get(self, key: str) -> str | None:
        raise RuntimeError("redis unavailable")

    async def set(
        self,
        key: str,
        value: str,
        *,
        nx: bool = False,
        px: int | None = None,
    ) -> bool:
        raise RuntimeError("redis unavailable")

    async def hdel(self, key: str, field: str) -> int:
        raise RuntimeError("redis unavailable")

    async def lrem(self, key: str, count: int, value: str) -> int:
        raise RuntimeError("redis unavailable")

    async def hlen(self, key: str) -> int:
        raise RuntimeError("redis unavailable")

    async def lrange(self, key: str, start: int, stop: int) -> list[str]:
        raise RuntimeError("redis unavailable")

    async def hgetall(self, key: str) -> dict[str, str]:
        raise RuntimeError("redis unavailable")

    async def delete(self, *keys: str) -> int:
        raise RuntimeError("redis unavailable")


class _FakeSyncRedis(Redis):
    def __init__(self) -> None:
        pass


class _FakeAsyncRedis(AsyncRedis):
    def __init__(self) -> None:
        self._sync = _FakeRedis()

    async def eval(self, script: str, numkeys: int, *args: str) -> str | int | None:
        return self._sync.eval(script, numkeys, *args)

    async def get(self, key: str) -> str | None:
        return self._sync.get(key)

    async def set(
        self,
        key: str,
        value: str,
        *,
        nx: bool = False,
        px: int | None = None,
    ) -> bool:
        return self._sync.set(key, value, nx=nx, px=px)

    async def hdel(self, key: str, field: str) -> int:
        return self._sync.hdel(key, field)

    async def lrem(self, key: str, count: int, value: str) -> int:
        return self._sync.lrem(key, count, value)

    async def hlen(self, key: str) -> int:
        return self._sync.hlen(key)

    async def lrange(self, key: str, start: int, stop: int) -> list[str]:
        return self._sync.lrange(key, start, stop)

    async def hgetall(self, key: str) -> dict[str, str]:
        return self._sync.hgetall(key)

    async def delete(self, *keys: str) -> int:
        return self._sync.delete(*keys)
