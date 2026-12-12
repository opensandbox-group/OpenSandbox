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


from datetime import datetime, timedelta, timezone
from queue import Queue
from random import Random
from threading import Event, Thread, enumerate as enumerate_threads
from time import monotonic
from unittest.mock import patch

import pytest

from opensandbox_server.services.docker.expiration_scheduler import _ExpirationScheduler


class Clock:
    now = datetime(2026, 1, 1, tzinfo=timezone.utc)

    def __call__(self):
        return self.now

    def advance(self, scheduler, seconds):
        with scheduler._condition:
            self.now += timedelta(seconds=seconds)
            scheduler._condition.notify_all()


@pytest.fixture
def scheduler():
    clock = Clock()
    scheduler = _ExpirationScheduler(clock=clock)
    try:
        yield scheduler, clock
    finally:
        scheduler.close()


def test_ten_thousand_deadlines_share_four_workers(scheduler):
    scheduler, clock = scheduler
    before = set(enumerate_threads())
    rng = Random(2718)
    buckets = [set() for _ in range(10)]
    callbacks = Queue()

    def record(task):
        callbacks.put((task.sandbox_id, task.run_at, clock()))

    for index in range(10_000):
        offset = rng.randrange(len(buckets))
        sandbox_id = f"sandbox-{index}"
        buckets[offset].add(sandbox_id)
        scheduler.schedule(sandbox_id, clock() + timedelta(seconds=offset + 1), record)

    assert set(enumerate_threads()) == before
    scheduler.start()
    assert 0 < len(set(enumerate_threads()) - before) <= 4
    assert callbacks.empty()
    for expected in buckets:
        clock.advance(scheduler, 1)
        actual = []
        for _ in expected:
            sandbox_id, run_at, observed = callbacks.get(timeout=5)
            assert observed == run_at == clock()
            actual.append(sandbox_id)
        assert len(actual) == len(set(actual))
        assert set(actual) == expected
        assert callbacks.empty()
    scheduler.close()
    assert set(enumerate_threads()) == before


def test_earlier_insertion_wakes_a_waiting_worker(monkeypatch):
    waiting = Event()
    called = Event()
    clock = Clock()
    scheduler = _ExpirationScheduler(worker_count=1, clock=clock)
    wait = scheduler._condition.wait

    def observe_wait(timeout=None):
        if timeout is not None:
            waiting.set()
        return wait(timeout)

    monkeypatch.setattr(scheduler._condition, "wait", observe_wait)
    try:
        scheduler.start()
        scheduler.schedule("later", clock() + timedelta(seconds=20), lambda task: None)
        assert waiting.wait(5)
        scheduler.schedule("earlier", clock(), lambda task: called.set())
        assert called.wait(5)
    finally:
        scheduler.close()


@pytest.mark.parametrize("action", ["replace", "cancel"])
def test_claimed_task_loses_identity_at_same_deadline(scheduler, action):
    scheduler, clock = scheduler
    claimed = Queue()
    processed = Queue()
    release = Event()

    def old_callback(task):
        claimed.put(task)
        assert release.wait(5)
        if scheduler.is_current(task):
            processed.put("old")

    scheduler.schedule("sandbox", clock(), old_callback)
    scheduler.start()
    try:
        task = claimed.get(timeout=5)
        assert scheduler.is_current(task)
        if action == "replace":
            scheduler.schedule("sandbox", clock(), lambda task: processed.put("new"))
        else:
            scheduler.cancel("sandbox")
        assert not scheduler.is_current(task)
        scheduler.schedule("marker", clock(), lambda task: processed.put("marker"))
        observed = {processed.get(timeout=5) for _ in range(2 if action == "replace" else 1)}
        assert observed == ({"new", "marker"} if action == "replace" else {"marker"})
    finally:
        release.set()
        scheduler.close()
    assert processed.empty()


def test_repeated_replacement_and_cancellation_bound_heap(scheduler):
    scheduler, clock = scheduler
    seen = Queue()
    deadline = clock() + timedelta(seconds=1)

    def callback(task):
        seen.put(task.sandbox_id)

    scheduler.schedule("first", deadline, callback)
    for index in range(10_000):
        # A live earlier deadline prevents the workers from pruning these entries.
        scheduler.schedule("renewed", deadline + timedelta(seconds=index), callback)
        scheduler.schedule("cancelled", deadline + timedelta(seconds=index), callback)
        scheduler.cancel("cancelled")
    assert len(scheduler._heap) <= 2 * len(scheduler._current) + 64
    scheduler.start()
    clock.advance(scheduler, 1)
    assert seen.get(timeout=5) == "first"
    assert seen.empty()
    clock.advance(scheduler, 9_999)
    assert seen.get(timeout=5) == "renewed"
    scheduler.close()
    assert seen.empty()


def test_worker_continues_after_callback_exception():
    clock = Clock()
    scheduler = _ExpirationScheduler(worker_count=1, clock=clock)
    next_task = Event()

    def fail(task):
        raise ValueError("unexpected test failure")

    scheduler.schedule("broken-sandbox", clock(), fail)
    scheduler.schedule("healthy", clock(), lambda task: next_task.set())
    with patch(
        "opensandbox_server.services.docker.expiration_scheduler.logger.exception"
    ) as log_exception:
        try:
            scheduler.start()
            assert next_task.wait(5)
            log_exception.assert_called_once_with(
                "Unexpected expiration failure for sandbox broken-sandbox"
            )
        finally:
            scheduler.close()


def test_close_discards_pending_deadlines_but_finishes_in_flight_cleanup(scheduler):
    scheduler, clock = scheduler
    release = Event()
    entered = Queue()
    cleaned = Queue()
    pending_ran = Event()

    def blocked(task):
        entered.put(task)
        assert release.wait(5)
        return lambda: cleaned.put(task.sandbox_id)

    for index in range(4):
        scheduler.schedule(f"active-{index}", clock(), blocked)
    scheduler.schedule("pending", clock(), lambda task: pending_ran.set())
    scheduler.start()
    try:
        for _ in range(4):
            assert scheduler.is_current(entered.get(timeout=5))
        max_wait = 0.15
        elapsed = []

        def close():
            started = monotonic()
            scheduler.close(timeout=max_wait)
            elapsed.append(monotonic() - started)

        closer = Thread(target=close)
        closer.start()
        closer.join(1)
        assert not closer.is_alive()
        assert elapsed[0] < max_wait * 3
        assert all(worker.is_alive() for worker in scheduler._workers)
        assert not scheduler._heap
        assert not scheduler._current
    finally:
        release.set()
        scheduler.close()
    assert not pending_ran.is_set()
    assert all(not worker.is_alive() for worker in scheduler._workers)
    assert {cleaned.get_nowait() for _ in range(4)} == {f"active-{index}" for index in range(4)}
