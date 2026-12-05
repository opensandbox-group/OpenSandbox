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

"""Renew-intent JSON parsing and bounded coalescing queue simulation tests."""

import asyncio
from collections import deque
from datetime import datetime, timedelta, timezone
import json
import logging
from typing import Optional
from unittest.mock import AsyncMock, MagicMock

import pytest
from redis.exceptions import RedisError

from opensandbox_server.config import (
    AppConfig,
    RenewIntentConfig,
    RenewIntentRedisConfig,
    RuntimeConfig,
    ServerConfig,
)
from opensandbox_server.integrations.renew_intent.constants import INTENT_MAX_AGE_SECONDS
from opensandbox_server.integrations.renew_intent.consumer import (
    RenewIntentConsumer,
    RenewWorkItem,
)
from opensandbox_server.integrations.renew_intent.intent import parse_renew_intent_json
from opensandbox_server.integrations.renew_intent.logutil import (
    RENEW_EVENT_DROPPED,
    RENEW_SOURCE_REDIS_QUEUE,
)


def _make_config(
    *,
    enabled: bool = True,
    min_interval_seconds: int = 60,
    redis_enabled: bool = False,
    concurrency: int = 4,
) -> AppConfig:
    return AppConfig(
        server=ServerConfig(),
        renew_intent=RenewIntentConfig(
            enabled=enabled,
            min_interval_seconds=min_interval_seconds,
            redis=RenewIntentRedisConfig(
                enabled=redis_enabled,
                dsn="redis://127.0.0.1:6379/0" if redis_enabled else None,
                consumer_concurrency=concurrency,
            ),
        ),
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:latest"),
    )


class _DeterministicRedisList:
    """In-memory async Redis list supporting deterministic BRPOP backpressure checks."""

    def __init__(self, payloads: list[str]) -> None:
        # LPUSH pushes to head, BRPOP pops from tail -> FIFO over payloads as given.
        self.items: deque[str] = deque(payloads)
        self.brpop_calls = 0
        self.closed = False
        self._has_item = asyncio.Event()
        if self.items:
            self._has_item.set()

    def push(self, payload: str) -> None:
        self.items.append(payload)
        self._has_item.set()

    async def brpop(self, key: str, timeout: int) -> Optional[tuple[str, str]]:
        self.brpop_calls += 1
        if not self.items:
            try:
                await asyncio.wait_for(self._has_item.wait(), timeout=0.02)
            except asyncio.TimeoutError:
                return None
        if not self.items:
            self._has_item.clear()
            return None
        val = self.items.popleft()
        if not self.items:
            self._has_item.clear()
        return (key, val)

    async def aclose(self) -> None:
        self.closed = True


def test_parse_matches_ingress_intent_shape():
    raw = (
        '{"sandbox_id":"abc","observed_at":"2026-03-22T12:00:00.123456789Z",'
        '"port":8080,"request_uri":"/x"}'
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.sandbox_id == "abc"
    assert intent.port == 8080
    assert intent.request_uri == "/x"
    assert intent.observed_at.tzinfo is not None


@pytest.mark.parametrize(
    ("observed_at", "microsecond"),
    [
        # Go's RFC3339Nano drops trailing zeros, so any fraction length can arrive.
        ("2026-03-22T12:00:00.5Z", 500000),
        ("2026-03-22T12:00:00.12Z", 120000),
        ("2026-03-22T12:00:00.1234Z", 123400),
        ("2026-03-22T12:00:00.12345Z", 123450),
        ("2026-03-22T12:00:00.12345+08:00", 123450),
    ],
)
def test_parse_accepts_short_fractional_seconds(observed_at, microsecond):
    intent = parse_renew_intent_json(json.dumps({"sandbox_id": "abc", "observed_at": observed_at}))
    assert intent is not None
    assert intent.observed_at.microsecond == microsecond


def test_parse_rejects_bad_json():
    assert parse_renew_intent_json("not json") is None


@pytest.mark.parametrize("raw", ["[]", "null", '"sbx-1"', "1"])
def test_parse_rejects_non_object_json(raw):
    assert parse_renew_intent_json(raw) is None


def test_parse_reads_ingress_namespace():
    raw = (
        '{"namespace":"tenant-a","sandbox_id":"abc",'
        '"observed_at":"2026-03-22T12:00:00.123456789Z"}'
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.namespace == "tenant-a"


@pytest.mark.parametrize(
    "namespace_json",
    [None, '""', '"   "', "7"],
)
def test_parse_namespace_absent_or_invalid(namespace_json):
    base = '"sandbox_id":"abc","observed_at":"2026-03-22T12:00:00Z"'
    raw = "{" + base + "}" if namespace_json is None else (
        "{" + base + f',"namespace":{namespace_json}' + "}"
    )
    intent = parse_renew_intent_json(raw)
    assert intent is not None
    assert intent.namespace is None


@pytest.mark.parametrize(
    "observed_at,expect_stale",
    [
        (datetime.now(timezone.utc) - timedelta(seconds=400), True),
        (datetime.now(timezone.utc) - timedelta(seconds=10), False),
    ],
)
def test_stale_gate(observed_at, expect_stale):
    assert RenewIntentConsumer._is_stale(observed_at) is expect_stale


@pytest.mark.asyncio
async def test_simulation_hot_sandbox_10k_burst_coalesces_and_preserves_fairness():
    """
    Deterministic simulation:
    - 10,000-intent burst for ``sbx-hot`` + 50 other sandboxes while ``sbx-hot``'s
      backend renewal is held behind an explicit gate.
    - Pending queue size stays <= 51 (1 entry per unique sandbox).
    - Coalescing retains the newest ``observed_at`` (and ignores out-of-order older timestamps).
    - All 50 other sandboxes complete renewal fairly BEFORE ``sbx-hot`` finishes its slow call,
      proving ``sbx-hot`` neither floods the queue nor monopolizes all worker tasks.
    """
    base_time = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)
    sim_clock = {"now": base_time}
    cfg = _make_config(enabled=True, min_interval_seconds=60, concurrency=4)
    consumer = RenewIntentConsumer(
        cfg,
        MagicMock(),
        MagicMock(),
        redis_client=None,
        clock=lambda: sim_clock["now"],
    )

    hot_started = asyncio.Event()
    release_hot = asyncio.Event()
    cold_all_done = asyncio.Event()
    renewed_order: list[str] = []
    hot_in_flight = 0
    max_hot_in_flight = 0
    max_observed_pending = 0

    async def fake_renew(sandbox_id: str, *, source: str, namespace=None) -> bool:
        nonlocal hot_in_flight, max_hot_in_flight
        if sandbox_id == "sbx-hot":
            hot_in_flight += 1
            max_hot_in_flight = max(max_hot_in_flight, hot_in_flight)
            hot_started.set()
            try:
                await release_hot.wait()
            finally:
                hot_in_flight -= 1
        else:
            await asyncio.sleep(0)
        renewed_order.append(sandbox_id)
        if sum(1 for s in renewed_order if s.startswith("sbx-cold-")) == 50:
            cold_all_done.set()
        return True

    consumer._controller.renew_after_gates = fake_renew  # type: ignore[method-assign]

    # Pre-enqueue 5,000 hot intents + 50 cold sandboxes before starting workers
    for i in range(5_000):
        sim_clock["now"] = base_time + timedelta(milliseconds=i)
        consumer.submit_from_proxy("sbx-hot")
        max_observed_pending = max(max_observed_pending, consumer.pending_count)

    # Out-of-order older intent for the same (None, "sbx-hot") key must NOT overwrite newer observed_at
    newest_before = base_time + timedelta(milliseconds=4_999)
    consumer._work_queue.try_put(
        RenewWorkItem(
            source=RENEW_SOURCE_REDIS_QUEUE,
            sandbox_id="sbx-hot",
            observed_at=base_time,
            namespace="",
        )
    )
    assert consumer._work_queue._pending[(None, "sbx-hot")].observed_at == newest_before

    for idx in range(50):
        consumer.submit_from_proxy(f"sbx-cold-{idx}")
        max_observed_pending = max(max_observed_pending, consumer.pending_count)

    assert consumer.pending_count == 51
    assert max_observed_pending <= 51

    consumer._spawn_tasks()
    try:
        await asyncio.wait_for(hot_started.wait(), timeout=2.0)

        # Send another 5,000 hot intents while sbx-hot is actively in-flight on 1 worker
        for i in range(5_000, 10_000):
            sim_clock["now"] = base_time + timedelta(milliseconds=i)
            consumer.submit_from_proxy("sbx-hot")
            max_observed_pending = max(max_observed_pending, consumer.pending_count)

        assert max_observed_pending <= 51
        assert consumer._work_queue._pending[(None, "sbx-hot")].observed_at == (
            base_time + timedelta(milliseconds=9_999)
        )

        # All 50 cold sandboxes complete on the remaining 3 workers BEFORE sbx-hot is released!
        await asyncio.wait_for(cold_all_done.wait(), timeout=2.0)
        assert len(renewed_order) == 50
        assert all(s.startswith("sbx-cold-") for s in renewed_order)
        assert max_hot_in_flight == 1

        release_hot.set()
        while consumer.pending_count > 0 or consumer.in_flight_count > 0:
            await asyncio.sleep(0.005)

        assert renewed_order.count("sbx-hot") == 1
        assert len(set(renewed_order)) == 51
        # 10,000 total hot intents: 1 popped initially + 1 coalesced in-flight follow-up => 9,998 coalesced
        assert consumer.coalesced_count >= 9_998
        assert consumer.dropped_count == 0
    finally:
        release_hot.set()
        await consumer.stop()


@pytest.mark.asyncio
async def test_simulation_queued_intent_crossing_max_age_skipped_on_dequeue():
    """
    Deterministic simulation:
    - ``sbx-stale`` and ``sbx-refreshed`` both enter the queue while fresh (age = 0s).
    - While blocked behind ``sbx-blocker``, simulated time advances past ``INTENT_MAX_AGE_SECONDS``.
    - ``sbx-refreshed`` receives a fresh coalesced intent before dequeue; ``sbx-stale`` does not.
    - On dequeue, ``sbx-stale`` is dropped without calling ``controller.renew_after_gates``,
      whereas ``sbx-refreshed`` is renewed.
    """
    t0 = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)
    sim_clock = {"now": t0}
    cfg = _make_config(enabled=True, min_interval_seconds=60, concurrency=1)
    consumer = RenewIntentConsumer(
        cfg,
        MagicMock(),
        MagicMock(),
        redis_client=None,
        clock=lambda: sim_clock["now"],
    )

    blocker_started = asyncio.Event()
    release_blocker = asyncio.Event()
    controller_calls: list[str] = []

    async def fake_renew(sandbox_id: str, *, source: str, namespace=None) -> bool:
        controller_calls.append(sandbox_id)
        if sandbox_id == "sbx-blocker":
            blocker_started.set()
            await release_blocker.wait()
        return True

    consumer._controller.renew_after_gates = fake_renew  # type: ignore[method-assign]

    consumer.submit_from_proxy("sbx-blocker")
    consumer.submit_from_proxy("sbx-stale")
    consumer.submit_from_proxy("sbx-refreshed")

    consumer._spawn_tasks()
    try:
        await asyncio.wait_for(blocker_started.wait(), timeout=2.0)
        assert consumer.pending_count == 2

        # At t0 + 250s, sbx-refreshed receives new traffic -> coalesced observed_at updated
        sim_clock["now"] = t0 + timedelta(seconds=250)
        consumer.submit_from_proxy("sbx-refreshed")

        # At t0 + 305s (> INTENT_MAX_AGE_SECONDS=300s), blocker finishes:
        # - sbx-stale age is 305s -> stale -> skipped on dequeue!
        # - sbx-refreshed age is 55s -> fresh -> renewed!
        sim_clock["now"] = t0 + timedelta(seconds=INTENT_MAX_AGE_SECONDS + 5)
        release_blocker.set()

        while consumer.pending_count > 0 or consumer.in_flight_count > 0:
            await asyncio.sleep(0.005)

        assert controller_calls == ["sbx-blocker", "sbx-refreshed"]
        assert "sbx-stale" not in controller_calls
        assert consumer.stale_skipped_count == 1
    finally:
        release_blocker.set()
        await consumer.stop()


@pytest.mark.asyncio
async def test_simulation_proxy_capacity_full_drops_non_blocking_with_structured_log():
    """
    When ``max_pending_sandboxes`` unique sandboxes are queued:
    - Coalescing into an ALREADY pending sandbox still succeeds non-blockingly.
    - New sandboxes are shed non-blockingly without spawning tasks, incrementing ``dropped_count``
      and emitting rate-limited ``intent_dropped`` warning logs.
    """
    cfg = _make_config(enabled=True, min_interval_seconds=60, concurrency=1)
    consumer = RenewIntentConsumer(
        cfg,
        MagicMock(),
        MagicMock(),
        redis_client=None,
        max_pending_sandboxes=4,
    )

    records: list[logging.LogRecord] = []

    class _Capture(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            records.append(record)

    handler = _Capture()
    consumer_logger = logging.getLogger(
        "opensandbox_server.integrations.renew_intent.consumer"
    )
    consumer_logger.addHandler(handler)
    try:
        for i in range(4):
            consumer.submit_from_proxy(f"sbx-kept-{i}")
        assert consumer.pending_count == 4
        assert consumer.dropped_count == 0

        # Coalescing into an existing pending entry succeeds even when capacity is full
        consumer.submit_from_proxy("sbx-kept-0")
        assert consumer.pending_count == 4
        assert consumer.coalesced_count == 1
        assert consumer.dropped_count == 0

        # 50 distinct overflow sandboxes drop immediately without blocking or growing memory
        for i in range(50):
            consumer.submit_from_proxy(f"sbx-overflow-{i}")

        assert consumer.pending_count == 4
        assert consumer.dropped_count == 50

        drop_logs = [
            r
            for r in records
            if getattr(r, "renew_event", None) == RENEW_EVENT_DROPPED
            and getattr(r, "renew_skip_reason", None) == "pending_queue_full"
        ]
        # Rate-limited: 50 synchronous drops emit exactly 1 warning log in the window
        assert len(drop_logs) == 1
    finally:
        consumer_logger.removeHandler(handler)


@pytest.mark.asyncio
async def test_simulation_redis_feeder_applies_bounded_backpressure_and_stops_cleanly():
    """
    Deterministic simulation:
    - Redis list holds 20 distinct fresh intents while ``max_pending_sandboxes=3`` and 1 worker
      is blocked on the 1st item.
    - The Redis feeder stops calling ``BRPOP`` once the 3 pending slots are filled, leaving the
      remaining items in Redis rather than draining them into unbounded Python heap.
    - Releasing the worker drains all 20 items cleanly, and ``stop()`` leaves zero leaked tasks.
    """
    now = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)
    payloads = [
        json.dumps(
            {
                "sandbox_id": f"sbx-redis-{i}",
                "observed_at": now.isoformat(),
                "namespace": "tenant-r",
            }
        )
        for i in range(20)
    ]
    fake_redis = _DeterministicRedisList(payloads)
    cfg = _make_config(
        enabled=True, min_interval_seconds=60, redis_enabled=True, concurrency=1
    )
    consumer = RenewIntentConsumer(
        cfg,
        MagicMock(),
        MagicMock(),
        redis_client=fake_redis,  # type: ignore[arg-type]
        max_pending_sandboxes=3,
        clock=lambda: now,
    )

    first_started = asyncio.Event()
    release_all = asyncio.Event()
    renewed: list[str] = []

    async def fake_renew(sandbox_id: str, *, source: str, namespace=None) -> bool:
        assert source == RENEW_SOURCE_REDIS_QUEUE
        assert namespace == "tenant-r"
        if not first_started.is_set():
            first_started.set()
            await release_all.wait()
        renewed.append(sandbox_id)
        return True

    consumer._controller.renew_after_gates = fake_renew  # type: ignore[method-assign]
    consumer._spawn_tasks()

    try:
        await asyncio.wait_for(first_started.wait(), timeout=2.0)
        # Let feeder fill up to max_pending_sandboxes=3 and pause at wait_for_slot()
        for _ in range(10):
            await asyncio.sleep(0)
            if consumer.pending_count == 3:
                break

        assert consumer.pending_count == 3
        assert consumer.in_flight_count == 1
        # 1 in-flight + 3 pending = 4 popped; remaining 16 stay in Redis!
        assert len(fake_redis.items) == 16
        calls_while_blocked = fake_redis.brpop_calls
        await asyncio.sleep(0.03)
        assert fake_redis.brpop_calls == calls_while_blocked
        assert len(fake_redis.items) == 16

        # Unblock worker -> all remaining 16 items flow through and renew
        release_all.set()
        for _ in range(200):
            if len(renewed) == 20 and consumer.pending_count == 0 and consumer.in_flight_count == 0:
                break
            await asyncio.sleep(0.005)

        assert len(renewed) == 20
        assert len(fake_redis.items) == 0
    finally:
        release_all.set()
        await consumer.stop()

    assert fake_redis.closed is True
    assert consumer._tasks == []


@pytest.mark.asyncio
async def test_consumer_start_lifecycle_and_redis_error_resilience(monkeypatch):
    """Covers start() disabled / redis failure fallback, bad/stale payloads, and stop()."""
    disabled_cfg = _make_config(enabled=False)
    assert await RenewIntentConsumer.start(disabled_cfg, MagicMock(), MagicMock()) is None

    # Redis connect failure falls back to proxy-only consumer
    redis_cfg = _make_config(enabled=True, redis_enabled=True, concurrency=1)

    async def _fail_connect(_cfg):
        raise RedisError("boom")

    monkeypatch.setattr(
        "opensandbox_server.integrations.renew_intent.consumer.connect_renew_intent_redis_from_config",
        _fail_connect,
    )
    fallback_consumer = await RenewIntentConsumer.start(
        redis_cfg, MagicMock(), MagicMock()
    )
    assert fallback_consumer is not None
    assert fallback_consumer._feeder_count == 0
    await fallback_consumer.stop()

    # Stale and malformed payloads in Redis are skipped without calling controller
    now = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)
    stale_ts = (now - timedelta(seconds=INTENT_MAX_AGE_SECONDS + 10)).isoformat()
    fake_redis = _DeterministicRedisList(
        [
            "not-json",
            json.dumps({"sandbox_id": "sbx-old", "observed_at": stale_ts}),
            json.dumps({"sandbox_id": "sbx-ok", "observed_at": now.isoformat()}),
        ]
    )
    consumer = RenewIntentConsumer(
        redis_cfg,
        MagicMock(),
        MagicMock(),
        redis_client=fake_redis,  # type: ignore[arg-type]
        clock=lambda: now,
    )
    done = asyncio.Event()
    renew = AsyncMock(side_effect=lambda *a, **kw: (done.set(), True)[1])
    consumer._controller.renew_after_gates = renew  # type: ignore[method-assign]
    consumer._spawn_tasks()
    try:
        await asyncio.wait_for(done.wait(), timeout=2.0)
        assert consumer.stale_skipped_count == 1
        renew.assert_awaited_once_with("sbx-ok", source=RENEW_SOURCE_REDIS_QUEUE, namespace=None)
    finally:
        await consumer.stop()


@pytest.mark.asyncio
async def test_coalescing_queue_edge_cases_and_processor_fault_isolation():
    from opensandbox_server.integrations.renew_intent.consumer import _BoundedCoalescingWorkQueue

    with pytest.raises(ValueError, match="max_pending"):
        _BoundedCoalescingWorkQueue(0)

    q = _BoundedCoalescingWorkQueue(1)
    t0 = datetime(2026, 6, 1, 12, 0, 0)  # naive datetime normalized safely
    t1 = datetime(2026, 6, 1, 12, 0, 5, tzinfo=timezone.utc)
    item0 = RenewWorkItem(source="redis_queue", sandbox_id="sbx-a", observed_at=t0)
    item1 = RenewWorkItem(source="redis_queue", sandbox_id="sbx-a", observed_at=t1)
    item_b = RenewWorkItem(source="redis_queue", sandbox_id="sbx-b", observed_at=t1)

    assert await q.put(item0) is True
    # Coalesce via async put() even when max_pending=1 is full
    assert await q.put(item1) is True
    assert q.coalesced_count == 1

    # Second distinct item awaits slot via async put() until get() frees capacity
    put_b_task = asyncio.create_task(q.put(item_b))
    await asyncio.sleep(0)
    assert not put_b_task.done()

    popped_a = await q.get()
    assert popped_a is not None and popped_a.sandbox_id == "sbx-a"
    assert await put_b_task is True
    q.finish("sbx-a")
    popped_b = await q.get()
    assert popped_b is not None and popped_b.sandbox_id == "sbx-b"
    q.finish("sbx-b")

    q.close()
    assert q.try_put(item0) is False
    assert await q.put(item0) is False
    assert await q.get() is None

    # Processor fault isolation: unexpected exception on one sandbox does not kill worker
    cfg = _make_config(enabled=True, concurrency=1)
    consumer = RenewIntentConsumer(cfg, MagicMock(), MagicMock(), redis_client=None)
    second_done = asyncio.Event()

    async def flaky_renew(sandbox_id: str, *, source: str, namespace=None) -> bool:
        if sandbox_id == "sbx-boom":
            raise RuntimeError("transient crash")
        second_done.set()
        return True

    consumer._controller.renew_after_gates = flaky_renew  # type: ignore[method-assign]
    consumer._spawn_tasks()
    try:
        consumer.submit_from_proxy("sbx-boom")
        consumer.submit_from_proxy("sbx-healthy")
        await asyncio.wait_for(second_done.wait(), timeout=2.0)
    finally:
        await consumer.stop()


@pytest.mark.asyncio
async def test_multi_namespace_same_sandbox_id_isolated_when_workers_saturated():
    """
    Regression test: when two namespaces (``ns-a`` and ``ns-b``) submit intents for the
    same ``sandbox_id`` while workers are saturated, neither overwrites or coalesces into
    the other's pending or in-flight slot, and both execute ``renew_after_gates`` with
    their respective namespaces (without cross-namespace throttle suppression).
    """
    now = datetime(2026, 6, 1, 12, 0, 0, tzinfo=timezone.utc)
    later = now + timedelta(seconds=2)
    payloads = [
        json.dumps(
            {
                "sandbox_id": "sbx-blocker",
                "observed_at": now.isoformat(),
                "namespace": "ns-blocker",
            }
        ),
        json.dumps(
            {
                "sandbox_id": "sbx-shared",
                "observed_at": now.isoformat(),
                "namespace": "ns-a",
            }
        ),
        json.dumps(
            {
                "sandbox_id": "sbx-shared",
                "observed_at": later.isoformat(),
                "namespace": "ns-b",
            }
        ),
        # Duplicate within ns-a (with whitespace) coalesces only into ("ns-a", "sbx-shared")
        json.dumps(
            {
                "sandbox_id": "sbx-shared",
                "observed_at": (now + timedelta(seconds=1)).isoformat(),
                "namespace": "  ns-a  ",
            }
        ),
        # Absent and blank namespaces normalize identically to (None, "sbx-shared")
        json.dumps(
            {
                "sandbox_id": "sbx-shared",
                "observed_at": now.isoformat(),
            }
        ),
        json.dumps(
            {
                "sandbox_id": "sbx-shared",
                "observed_at": later.isoformat(),
                "namespace": "   ",
            }
        ),
    ]
    fake_redis = _DeterministicRedisList(payloads)
    cfg = _make_config(
        enabled=True, min_interval_seconds=60, redis_enabled=True, concurrency=1
    )
    consumer = RenewIntentConsumer(
        cfg,
        MagicMock(),
        MagicMock(),
        redis_client=fake_redis,  # type: ignore[arg-type]
        max_pending_sandboxes=10,
        clock=lambda: later,
    )

    blocker_started = asyncio.Event()
    release_blocker = asyncio.Event()
    ns_a_started = asyncio.Event()
    release_ns_a = asyncio.Event()
    all_done = asyncio.Event()
    renew_calls: list[tuple[str, Optional[str]]] = []

    async def fake_renew(sandbox_id: str, *, source: str, namespace=None) -> bool:
        if sandbox_id == "sbx-blocker":
            blocker_started.set()
            await release_blocker.wait()
            return True
        if sandbox_id == "sbx-shared" and namespace == "ns-a":
            ns_a_started.set()
            await release_ns_a.wait()
        renew_calls.append((sandbox_id, namespace))
        if len(renew_calls) >= 3:
            all_done.set()
        return True

    consumer._controller.renew_after_gates = fake_renew  # type: ignore[method-assign]
    consumer._spawn_tasks()

    try:
        await asyncio.wait_for(blocker_started.wait(), timeout=2.0)
        for _ in range(20):
            await asyncio.sleep(0)
            if len(fake_redis.items) == 0 and consumer.pending_count == 3:
                break

        # ("ns-a", "sbx-shared"), ("ns-b", "sbx-shared"), and (None, "sbx-shared") stay distinct!
        assert consumer.pending_count == 3
        assert set(consumer._work_queue._pending.keys()) == {
            ("ns-a", "sbx-shared"),
            ("ns-b", "sbx-shared"),
            (None, "sbx-shared"),
        }
        assert consumer.coalesced_count == 2

        # Release blocker so ("ns-a", "sbx-shared") enters in-flight; while ns-a is in-flight,
        # ("ns-b", "sbx-shared") must NOT be gated by ns-a's in-flight key and executes once free.
        release_blocker.set()
        await asyncio.wait_for(ns_a_started.wait(), timeout=2.0)
        assert ("ns-a", "sbx-shared") in consumer._work_queue._in_flight
        assert ("ns-b", "sbx-shared") in consumer._work_queue._ready

        release_ns_a.set()
        await asyncio.wait_for(all_done.wait(), timeout=2.0)

        assert renew_calls == [
            ("sbx-shared", "ns-a"),
            ("sbx-shared", "ns-b"),
            ("sbx-shared", None),
        ]
    finally:
        release_blocker.set()
        release_ns_a.set()
        await consumer.stop()
