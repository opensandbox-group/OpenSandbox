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

import logging
from collections import deque
from dataclasses import dataclass, field
from datetime import datetime, timezone
from heapq import heapify, heappop, heappush
from itertools import count
from threading import Condition, Thread
from time import monotonic
from typing import Callable

logger = logging.getLogger(__name__)

_Cleanup = Callable[[], None]


@dataclass(order=True, frozen=True)
class _ExpirationTask:
    run_at: datetime
    sequence: int
    sandbox_id: str = field(compare=False)
    callback: Callable[["_ExpirationTask"], _Cleanup | None] = field(compare=False)


class _ExpirationScheduler:
    def __init__(
        self,
        worker_count: int = 4,
        *,
        clock: Callable[[], datetime] = lambda: datetime.now(timezone.utc),
    ) -> None:
        self._worker_count = worker_count
        self._clock = clock
        self._condition = Condition()
        self._sequence = count()
        self._heap: list[_ExpirationTask] = []
        self._current: dict[str, _ExpirationTask] = {}
        self._cleanups: deque[tuple[str, _Cleanup]] = deque()
        self._active_expirations = 0
        self._workers: list[Thread] = []
        self._enabled = False
        self._closed = False

    def start(self) -> None:
        with self._condition:
            if not self._closed:
                self._enabled = True
                self._start_workers_if_needed()

    def _start_workers_if_needed(self) -> None:
        if not self._enabled or self._workers or not self._heap:
            return
        for index in range(self._worker_count):
            # Leave one worker available even when every other worker is
            # blocked on resources belonging to already-removed containers.
            can_cleanup = index > 0 or self._worker_count == 1
            worker = Thread(
                target=self._run,
                args=(can_cleanup,),
                name=f"docker-expiration-{index}",
                daemon=True,
            )
            worker.start()
            self._workers.append(worker)

    def schedule(
        self, sandbox_id: str, run_at: datetime, callback: Callable[[_ExpirationTask], _Cleanup | None]
    ) -> None:
        with self._condition:
            if self._closed:
                return
            task = _ExpirationTask(run_at, next(self._sequence), sandbox_id, callback)
            self._current[sandbox_id] = task
            heappush(self._heap, task)
            self._compact_heap()
            self._start_workers_if_needed()
            if self._heap[0] is task:
                self._condition.notify_all()

    def cancel(self, sandbox_id: str) -> None:
        with self._condition:
            task = self._current.pop(sandbox_id, None)
            if self._heap and self._heap[0] is task:
                self._condition.notify_all()
            self._compact_heap()

    def is_current(self, task: _ExpirationTask) -> bool:
        with self._condition:
            return self._current.get(task.sandbox_id) is task

    def close(self, timeout: float = 1.0) -> None:
        deadline = monotonic() + timeout
        with self._condition:
            self._closed = True
            self._current.clear()
            self._heap.clear()
            self._condition.notify_all()
        for worker in self._workers:
            worker.join(max(0.0, deadline - monotonic()))

    def _compact_heap(self) -> None:
        # Amortize rebuilds while bounding entries left behind by renewal or deletion.
        if len(self._heap) > 2 * len(self._current) + 64:
            self._heap = [task for task in self._heap if self._current.get(task.sandbox_id) is task]
            heapify(self._heap)

    def _take_work(self, can_cleanup: bool) -> _ExpirationTask | tuple[str, _Cleanup] | None:
        with self._condition:
            while True:
                if can_cleanup and self._cleanups:
                    return self._cleanups.popleft()
                if self._closed:
                    # In-flight removals can still hand off cleanup after close.
                    if not can_cleanup or not self._active_expirations:
                        return None
                    self._condition.wait()
                    continue
                if not self._heap:
                    self._condition.wait()
                    continue
                task = self._heap[0]
                if self._current.get(task.sandbox_id) is not task:
                    heappop(self._heap)
                    continue
                delay = (task.run_at - self._clock()).total_seconds()
                if delay <= 0:
                    # Keep claimed entries current until completion so that a
                    # lifecycle-locked caller can still replace or cancel them.
                    self._active_expirations += 1
                    return heappop(self._heap)
                # Condition uses elapsed time. Recheck absolute deadlines
                # periodically in case the wall clock moves forward.
                self._condition.wait(min(delay, 60))

    def _run(self, can_cleanup: bool) -> None:
        while (work := self._take_work(can_cleanup)) is not None:
            if isinstance(work, _ExpirationTask):
                self._run_expiration(work)
            else:
                sandbox_id, cleanup = work
                try:
                    cleanup()
                except Exception:
                    logger.exception(f"Unexpected expiration cleanup failure for sandbox {sandbox_id}")

    def _run_expiration(self, task: _ExpirationTask) -> None:
        cleanup = None
        try:
            cleanup = task.callback(task)
        except Exception:
            logger.exception(f"Unexpected expiration failure for sandbox {task.sandbox_id}")
        finally:
            with self._condition:
                if self._current.get(task.sandbox_id) is task:
                    del self._current[task.sandbox_id]
                    self._compact_heap()
                if cleanup is not None:
                    self._cleanups.append((task.sandbox_id, cleanup))
                self._active_expirations -= 1
                if cleanup is not None or self._closed:
                    self._condition.notify_all()
