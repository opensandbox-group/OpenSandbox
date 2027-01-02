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

from datetime import datetime, timedelta, timezone
from threading import Lock, Thread

import pytest

from opensandbox.pool import InMemoryAsyncPoolStateStore, InMemoryPoolStateStore


def test_in_memory_store_takes_idle_fifo_once() -> None:
    store = InMemoryPoolStateStore()
    store.put_idle("pool", "sandbox-1")
    store.put_idle("pool", "sandbox-2")

    assert store.try_take_idle("pool") == "sandbox-1"
    assert store.try_take_idle("pool") == "sandbox-2"
    assert store.try_take_idle("pool") is None
    assert store.snapshot_counters("pool").idle_count == 0


def test_in_memory_store_duplicate_put_has_single_membership() -> None:
    store = InMemoryPoolStateStore()
    store.put_idle("pool", "sandbox-1")
    store.put_idle("pool", "sandbox-1")

    assert store.snapshot_counters("pool").idle_count == 1
    assert store.try_take_idle("pool") == "sandbox-1"
    assert store.try_take_idle("pool") is None


def test_in_memory_store_reaps_expired_idle() -> None:
    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(milliseconds=1))
    store.put_idle("pool", "sandbox-1")

    store.reap_expired_idle("pool", datetime.now(timezone.utc) + timedelta(seconds=1))

    assert store.try_take_idle("pool") is None
    assert store.snapshot_counters("pool").idle_count == 0


def test_in_memory_store_try_take_idle_min_ttl_surfaces_alive_below_threshold() -> None:
    store = InMemoryPoolStateStore()
    # Entries get a 5s TTL — still alive (server-side TTL has not elapsed) but below 60s.
    store.set_idle_entry_ttl("pool", timedelta(seconds=5))
    store.put_idle("pool", "sandbox-1")
    store.put_idle("pool", "sandbox-2")

    result = store.try_take_idle_min_ttl("pool", timedelta(seconds=60))
    assert result.sandbox_id is None
    assert set(result.discarded_alive_sandbox_ids) == {"sandbox-1", "sandbox-2"}
    assert store.snapshot_counters("pool").idle_count == 0


def test_in_memory_store_try_take_idle_min_ttl_silently_drops_expired() -> None:
    """Already-expired entries are dropped without surfacing — the server has reaped them."""
    import time

    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(milliseconds=1))
    store.put_idle("pool", "expired")
    time.sleep(0.02)
    store.set_idle_entry_ttl("pool", timedelta(minutes=10))
    store.put_idle("pool", "alive")

    result = store.try_take_idle_min_ttl("pool", timedelta(seconds=60))
    assert result.sandbox_id == "alive"
    assert result.discarded_alive_sandbox_ids == ()


def test_in_memory_store_try_take_idle_min_ttl_returns_entries_above_threshold() -> None:
    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(minutes=10))
    store.put_idle("pool", "sandbox-1")

    result = store.try_take_idle_min_ttl("pool", timedelta(seconds=60))
    assert result.sandbox_id == "sandbox-1"
    assert result.discarded_alive_sandbox_ids == ()


def test_in_memory_store_try_take_idle_min_ttl_zero_falls_back_to_base() -> None:
    store = InMemoryPoolStateStore()
    store.put_idle("pool", "sandbox-1")

    first = store.try_take_idle_min_ttl("pool", timedelta(0))
    assert first.sandbox_id == "sandbox-1"
    assert first.discarded_alive_sandbox_ids == ()

    store.put_idle("pool", "sandbox-2")
    second = store.try_take_idle_min_ttl("pool", timedelta(seconds=-1))
    assert second.sandbox_id == "sandbox-2"
    assert second.discarded_alive_sandbox_ids == ()


def test_in_memory_store_reap_expired_idle_min_ttl_returns_alive_evicted() -> None:
    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(seconds=5))
    store.put_idle("pool", "sandbox-1")
    store.put_idle("pool", "sandbox-2")

    discarded_alive = store.reap_expired_idle_min_ttl(
        "pool", datetime.now(timezone.utc), timedelta(seconds=60)
    )

    assert set(discarded_alive) == {"sandbox-1", "sandbox-2"}
    assert store.snapshot_counters("pool").idle_count == 0


def test_in_memory_store_reap_expired_idle_min_ttl_keeps_above_threshold() -> None:
    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(minutes=10))
    store.put_idle("pool", "sandbox-1")

    discarded_alive = store.reap_expired_idle_min_ttl(
        "pool", datetime.now(timezone.utc), timedelta(seconds=60)
    )

    assert discarded_alive == ()
    assert store.snapshot_counters("pool").idle_count == 1


def test_in_memory_store_reap_expired_idle_min_ttl_excludes_already_expired() -> None:
    """Already-expired entries are evicted but not returned — server has reaped them."""
    import time

    store = InMemoryPoolStateStore()
    store.set_idle_entry_ttl("pool", timedelta(milliseconds=1))
    store.put_idle("pool", "expired")
    time.sleep(0.02)
    store.set_idle_entry_ttl("pool", timedelta(seconds=5))
    store.put_idle("pool", "alive")

    discarded_alive = store.reap_expired_idle_min_ttl(
        "pool", datetime.now(timezone.utc), timedelta(seconds=60)
    )

    assert discarded_alive == ("alive",)
    assert store.snapshot_counters("pool").idle_count == 0


_IDLE_TTLS = (
    ("expired", 2),
    ("first", 10),
    ("at-now", 3),
    ("at-cutoff", 7),
    ("second", 8),
    ("near", 4),
)


@pytest.mark.parametrize(
    ("elapsed", "min_ttl", "discarded", "remaining"),
    [
        (0, 1, (), [name for name, _ in _IDLE_TTLS]),
        (3, 4, ("at-cutoff", "near"), ["first", "second"]),
        (3, 0, (), ["first", "at-cutoff", "second", "near"]),
        (3, -1, (), ["first", "at-cutoff", "second", "near"]),
    ],
)
async def test_reap_min_ttl_preserves_fifo(
    monkeypatch: pytest.MonkeyPatch,
    elapsed: int,
    min_ttl: int,
    discarded: tuple[str, ...],
    remaining: list[str],
) -> None:
    start = datetime.now(timezone.utc)
    monkeypatch.setattr("opensandbox._pool_store._now", lambda: start)
    monkeypatch.setattr("opensandbox._async_pool_store._now", lambda: start)
    store = InMemoryPoolStateStore()
    async_store = InMemoryAsyncPoolStateStore()
    for sandbox_id, seconds in _IDLE_TTLS:
        ttl = timedelta(seconds=seconds)
        store.set_idle_entry_ttl("pool", ttl)
        store.put_idle("pool", sandbox_id)
        await async_store.set_idle_entry_ttl("pool", ttl)
        await async_store.put_idle("pool", sandbox_id)

    now = start + timedelta(seconds=elapsed)
    threshold = timedelta(seconds=min_ttl)
    assert store.reap_expired_idle_min_ttl("pool", now, threshold) == discarded
    assert (
        await async_store.reap_expired_idle_min_ttl("pool", now, threshold) == discarded
    )
    assert store.snapshot_counters("pool").idle_count == len(remaining)
    assert (await async_store.snapshot_counters("pool")).idle_count == len(remaining)
    assert [store.try_take_idle("pool") for _ in remaining] == remaining
    assert [await async_store.try_take_idle("pool") for _ in remaining] == remaining


def test_in_memory_store_concurrent_take_is_unique() -> None:
    store = InMemoryPoolStateStore()
    for i in range(100):
        store.put_idle("pool", f"sandbox-{i}")

    taken: set[str] = set()
    errors: list[Exception] = []
    taken_lock = Lock()

    def worker() -> None:
        try:
            while True:
                sandbox_id = store.try_take_idle("pool")
                if sandbox_id is None:
                    return
                with taken_lock:
                    if sandbox_id in taken:
                        raise AssertionError(f"duplicate take: {sandbox_id}")
                    taken.add(sandbox_id)
        except Exception as exc:
            errors.append(exc)

    threads = [Thread(target=worker) for _ in range(8)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()

    assert errors == []
    assert len(taken) == 100
    assert store.snapshot_counters("pool").idle_count == 0
