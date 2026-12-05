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

"""Single renew-intent pipeline: Redis BRPOP feeders + proxy submits → bounded coalescing queue → processors."""

from __future__ import annotations

import asyncio
import logging
import time
from collections import OrderedDict, deque
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Callable, Optional

from redis.exceptions import RedisError

from opensandbox_server.config import AppConfig
from opensandbox_server.integrations.renew_intent.constants import (
    BRPOP_TIMEOUT_SECONDS,
    DROP_LOG_MIN_INTERVAL_SECONDS,
    INTENT_MAX_AGE_SECONDS,
    PROXY_RENEW_MAX_TRACKED_SANDBOXES,
    RENEW_INTENT_MAX_PENDING_SANDBOXES,
)
from opensandbox_server.integrations.renew_intent.controller import AccessRenewController
from opensandbox_server.integrations.renew_intent.intent import parse_renew_intent_json
from opensandbox_server.integrations.renew_intent.logutil import (
    RENEW_EVENT_DROPPED,
    RENEW_EVENT_WORKERS_NOT_STARTED,
    RENEW_EVENT_WORKERS_STARTED,
    RENEW_SOURCE_REDIS_QUEUE,
    RENEW_SOURCE_SERVER_PROXY,
    renew_bundle,
)
from opensandbox_server.integrations.renew_intent.redis_client import connect_renew_intent_redis_from_config
from opensandbox_server.services.extension_service import ExtensionService, require_extension_service
from opensandbox_server.services.factory import create_sandbox_service
from opensandbox_server.services.sandbox_service import SandboxService

if TYPE_CHECKING:
    from redis.asyncio import Redis

logger = logging.getLogger(__name__)


def _utc_now() -> datetime:
    return datetime.now(timezone.utc)


def _as_utc(dt: datetime) -> datetime:
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt


RenewWorkKey = tuple[Optional[str], str]


def _normalize_namespace(namespace: Optional[str]) -> Optional[str]:
    if not isinstance(namespace, str):
        return None
    stripped = namespace.strip()
    return stripped or None


@dataclass(frozen=True)
class RenewWorkItem:
    """One unit of work for the shared renew pipeline."""

    source: str
    sandbox_id: str
    observed_at: datetime
    namespace: Optional[str] = None

    def __post_init__(self) -> None:
        object.__setattr__(self, "namespace", _normalize_namespace(self.namespace))

    @property
    def key(self) -> RenewWorkKey:
        return (self.namespace, self.sandbox_id)


def _merge_work_item(existing: RenewWorkItem, incoming: RenewWorkItem) -> RenewWorkItem:
    """Coalesce duplicate pending intents for one (namespace, sandbox_id), retaining the newest observation."""
    existing_ts = _as_utc(existing.observed_at)
    incoming_ts = _as_utc(incoming.observed_at)
    if incoming_ts >= existing_ts:
        return RenewWorkItem(
            source=incoming.source,
            sandbox_id=incoming.sandbox_id,
            observed_at=incoming.observed_at,
            namespace=incoming.namespace if incoming.namespace is not None else existing.namespace,
        )
    return RenewWorkItem(
        source=existing.source,
        sandbox_id=existing.sandbox_id,
        observed_at=existing.observed_at,
        namespace=existing.namespace if existing.namespace is not None else incoming.namespace,
    )


class _BoundedCoalescingWorkQueue:
    """
    O(unique_sandboxes) bounded FIFO coalescing queue with per-(namespace, sandbox_id) in-flight gating.

    - Duplicate submissions for a pending ``(namespace, sandbox_id)`` coalesce in O(1) without losing
      FIFO position or consuming additional capacity slots.
    - At most one processor worker executes a given ``(namespace, sandbox_id)`` at a time; follow-up
      intents arriving while that key is in-flight coalesce in ``_pending`` and enter ``_ready`` once
      the in-flight execution finishes, preventing one hot sandbox from monopolizing multiple workers.
    - Proxy callers use synchronous ``try_put`` (zero per-request ``asyncio.Task`` churn;
      non-blocking shed when ``max_pending`` unique sandboxes are already queued).
    - Redis feeders await ``wait_for_slot`` before ``BRPOP`` and ``put`` after parsing so
      bursts apply backpressure to Redis instead of growing the Python heap unboundedly.
    """

    def __init__(self, max_pending: int) -> None:
        if max_pending < 1:
            raise ValueError("max_pending must be >= 1")
        self._max_pending = int(max_pending)
        self._pending: dict[RenewWorkKey, RenewWorkItem] = {}
        self._ready: deque[RenewWorkKey] = deque()
        self._in_flight: set[RenewWorkKey] = set()
        self._closed = False
        self.coalesced_count = 0
        self.dropped_count = 0
        self._has_ready = asyncio.Event()
        self._has_space = asyncio.Event()
        self._has_space.set()

    def _sync_events(self) -> None:
        if self._closed or self._ready:
            self._has_ready.set()
        else:
            self._has_ready.clear()

        if self._closed or len(self._pending) < self._max_pending:
            self._has_space.set()
        else:
            self._has_space.clear()

    def qsize(self) -> int:
        return len(self._pending)

    @property
    def in_flight_count(self) -> int:
        return len(self._in_flight)

    def try_put(self, item: RenewWorkItem) -> bool:
        """Non-blocking enqueue/coalesce; returns False only when closed or capacity is full."""
        if self._closed:
            return False
        key = item.key
        if key in self._pending:
            self._pending[key] = _merge_work_item(self._pending[key], item)
            self.coalesced_count += 1
            return True
        if len(self._pending) >= self._max_pending:
            self.dropped_count += 1
            self._sync_events()
            return False
        self._pending[key] = item
        if key not in self._in_flight:
            self._ready.append(key)
        self._sync_events()
        return True

    async def wait_for_slot(self) -> bool:
        """Wait until pending unique-sandbox count is below ``max_pending`` or queue closes."""
        while not self._closed and len(self._pending) >= self._max_pending:
            await self._has_space.wait()
        return not self._closed

    async def put(self, item: RenewWorkItem) -> bool:
        """Coalesce immediately if already pending, otherwise await capacity slot."""
        key = item.key
        while not self._closed:
            if key in self._pending:
                self._pending[key] = _merge_work_item(self._pending[key], item)
                self.coalesced_count += 1
                return True
            if len(self._pending) < self._max_pending:
                self._pending[key] = item
                if key not in self._in_flight:
                    self._ready.append(key)
                self._sync_events()
                return True
            await self._has_space.wait()
        return False

    async def get(self) -> Optional[RenewWorkItem]:
        """Pop next ready unique sandbox key in FIFO order, or return None when closed."""
        while not self._closed:
            if self._ready:
                key = self._ready.popleft()
                work = self._pending.pop(key)
                self._in_flight.add(key)
                self._sync_events()
                return work
            await self._has_ready.wait()
        return None

    def finish(self, key: RenewWorkKey | str) -> None:
        """Mark in-flight execution complete and schedule any coalesced follow-up item."""
        resolved_key: RenewWorkKey = (None, key) if isinstance(key, str) else key
        self._in_flight.discard(resolved_key)
        if resolved_key in self._pending and not self._closed:
            self._ready.append(resolved_key)
        self._sync_events()

    def close(self) -> None:
        self._closed = True
        self._sync_events()


@dataclass
class _MemSandboxState:
    lock: asyncio.Lock
    last_success_monotonic: float | None = None


class RenewIntentConsumer:
    """
    Feeds renew work from Redis BRPOP (optional) and server-proxy ``schedule`` into one
    bounded per-sandbox coalescing queue. Per-sandbox ``asyncio.Lock`` serializes work,
    ``observed_at`` freshness is re-verified on dequeue before renewal, and ``min_interval``
    throttles renews from both sources (ingress also throttles on the producer side).
    """

    def __init__(
        self,
        app_config: AppConfig,
        sandbox_service: SandboxService,
        extension_service: ExtensionService,
        redis_client: Optional["Redis"],
        *,
        max_pending_sandboxes: int = RENEW_INTENT_MAX_PENDING_SANDBOXES,
        clock: Callable[[], datetime] = _utc_now,
    ) -> None:
        self._app_config = app_config
        self._redis = redis_client
        ri = app_config.renew_intent
        self._queue_key = ri.redis.queue_key
        self._feeder_count = ri.redis.consumer_concurrency if redis_client else 0
        self._processor_count = max(1, ri.redis.consumer_concurrency)
        self._min_interval = float(ri.min_interval_seconds)
        self._max_pending = max(1, int(max_pending_sandboxes))
        self._clock = clock
        self._controller = AccessRenewController(sandbox_service, extension_service)
        self._work_queue = _BoundedCoalescingWorkQueue(self._max_pending)
        self._stop = asyncio.Event()
        self._tasks: list[asyncio.Task[None]] = []
        self._mem_states: OrderedDict[RenewWorkKey, _MemSandboxState] = OrderedDict()
        self._max_tracked = PROXY_RENEW_MAX_TRACKED_SANDBOXES
        self._stale_skipped_count = 0
        self._last_drop_log_monotonic: float | None = None
        self._drops_since_last_log = 0

    @property
    def pending_count(self) -> int:
        return self._work_queue.qsize()

    @property
    def in_flight_count(self) -> int:
        return self._work_queue.in_flight_count

    @property
    def coalesced_count(self) -> int:
        return self._work_queue.coalesced_count

    @property
    def dropped_count(self) -> int:
        return self._work_queue.dropped_count

    @property
    def stale_skipped_count(self) -> int:
        return self._stale_skipped_count

    @classmethod
    async def start(
        cls,
        app_config: AppConfig,
        sandbox_service: SandboxService,
        extension_service: ExtensionService,
    ) -> Optional["RenewIntentConsumer"]:
        if not app_config.renew_intent.enabled:
            return None

        redis_client: Optional["Redis"] = None
        if app_config.renew_intent.redis.enabled:
            try:
                redis_client = await connect_renew_intent_redis_from_config(app_config)
            except (RedisError, OSError, TimeoutError) as exc:
                line, ex = renew_bundle(
                    event=RENEW_EVENT_WORKERS_NOT_STARTED,
                    source=RENEW_SOURCE_REDIS_QUEUE,
                    skip_reason="redis_connect_failed",
                    error_type=type(exc).__name__,
                )
                logger.error(f"renew_intent {line} error={exc!s}", extra=ex)
                redis_client = None
            if redis_client is None and app_config.renew_intent.redis.enabled:
                line, ex = renew_bundle(
                    event=RENEW_EVENT_WORKERS_NOT_STARTED,
                    source=RENEW_SOURCE_REDIS_QUEUE,
                    skip_reason="redis_client_none",
                )
                logger.warning(
                    f"renew_intent {line}; continuing with proxy-only renew pipeline",
                    extra=ex,
                )

        consumer = cls(app_config, sandbox_service, extension_service, redis_client)
        consumer._spawn_tasks()
        if redis_client is not None:
            line, ex = renew_bundle(
                event=RENEW_EVENT_WORKERS_STARTED,
                source=RENEW_SOURCE_REDIS_QUEUE,
                worker_count=consumer._feeder_count + consumer._processor_count,
                queue_key=consumer._queue_key,
            )
            logger.info(
                f"renew_intent is enabled: Redis BRPOP feeders + "
                f"unified processors started ({line})",
                extra=ex,
            )
        else:
            logger.info(
                "renew_intent is enabled: unified in-process renew pipeline "
                "(proxy path only; no Redis BRPOP)"
            )
        return consumer

    def submit_from_proxy(self, sandbox_id: str) -> None:
        """Enqueue or coalesce renew work from ``/sandboxes/.../proxy/...`` (non-blocking)."""
        if not self._app_config.renew_intent.enabled or self._stop.is_set():
            return
        accepted = self._work_queue.try_put(
            RenewWorkItem(
                source=RENEW_SOURCE_SERVER_PROXY,
                sandbox_id=sandbox_id,
                observed_at=self._clock(),
            )
        )
        if not accepted and not self._stop.is_set():
            self._record_proxy_drop(sandbox_id)

    def _record_proxy_drop(self, sandbox_id: str) -> None:
        self._drops_since_last_log += 1
        now_mono = time.monotonic()
        if (
            self._last_drop_log_monotonic is None
            or (now_mono - self._last_drop_log_monotonic) >= DROP_LOG_MIN_INTERVAL_SECONDS
        ):
            dropped_window = self._drops_since_last_log
            self._drops_since_last_log = 0
            self._last_drop_log_monotonic = now_mono
            line, ex = renew_bundle(
                event=RENEW_EVENT_DROPPED,
                source=RENEW_SOURCE_SERVER_PROXY,
                sandbox_id=sandbox_id,
                skip_reason="pending_queue_full",
                max_pending=self._max_pending,
                dropped_window=dropped_window,
                dropped_total=self._work_queue.dropped_count,
            )
            logger.warning(f"renew_intent {line}", extra=ex)

    def _spawn_tasks(self) -> None:
        for i in range(self._processor_count):
            self._tasks.append(
                asyncio.create_task(
                    self._processor_loop(i),
                    name=f"renew_intent_processor_{i}",
                )
            )
        for i in range(self._feeder_count):
            self._tasks.append(
                asyncio.create_task(
                    self._brpop_feeder_loop(i),
                    name=f"renew_intent_brpop_{i}",
                )
            )

    @staticmethod
    def _is_stale(observed_at: datetime, *, now: Optional[datetime] = None) -> bool:
        ref = _as_utc(now) if now is not None else _utc_now()
        age = (ref - _as_utc(observed_at)).total_seconds()
        return age > INTENT_MAX_AGE_SECONDS

    def _ensure_mru_mem(self, key: RenewWorkKey) -> _MemSandboxState:
        if key in self._mem_states:
            st = self._mem_states[key]
            self._mem_states.move_to_end(key)
        else:
            st = _MemSandboxState(lock=asyncio.Lock())
            self._mem_states[key] = st
            self._mem_states.move_to_end(key)
        self._evict_mem_lru_unlocked()
        return st

    def _evict_mem_lru_unlocked(self) -> None:
        rotations = 0
        max_rotations = max(len(self._mem_states), 1)
        while len(self._mem_states) > self._max_tracked and rotations < max_rotations:
            k, st = self._mem_states.popitem(last=False)
            if st.lock.locked():
                self._mem_states[k] = st
                self._mem_states.move_to_end(k)
                rotations += 1
            else:
                rotations = 0

    async def _brpop_feeder_loop(self, worker_id: int) -> None:
        assert self._redis is not None
        while not self._stop.is_set():
            if not await self._work_queue.wait_for_slot():
                break
            try:
                result = await self._redis.brpop(
                    self._queue_key,
                    BRPOP_TIMEOUT_SECONDS,
                )
            except asyncio.CancelledError:
                raise
            except (RedisError, OSError) as exc:
                line, ex = renew_bundle(
                    event="worker_redis_error",
                    source=RENEW_SOURCE_REDIS_QUEUE,
                    worker_id=worker_id,
                    error_type=type(exc).__name__,
                )
                logger.warning(f"renew_intent {line} error={exc!s}", extra=ex)
                await asyncio.sleep(1.0)
                continue

            if result is None:
                continue
            _, payload = result
            if not isinstance(payload, str):
                continue
            try:
                intent = parse_renew_intent_json(payload)
                if intent is None:
                    continue
                if self._is_stale(intent.observed_at, now=self._clock()):
                    self._stale_skipped_count += 1
                    continue
                await self._work_queue.put(
                    RenewWorkItem(
                        source=RENEW_SOURCE_REDIS_QUEUE,
                        sandbox_id=intent.sandbox_id,
                        observed_at=intent.observed_at,
                        namespace=intent.namespace,
                    )
                )
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                line, ex = renew_bundle(
                    event="worker_handle_error",
                    source=RENEW_SOURCE_REDIS_QUEUE,
                    worker_id=worker_id,
                    error_type=type(exc).__name__,
                )
                logger.exception(f"renew_intent {line} error={exc!s}", extra=ex)

    async def _processor_loop(self, worker_id: int) -> None:
        while not self._stop.is_set():
            work = await self._work_queue.get()
            if work is None:
                break
            try:
                await self._process_work(work)
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                line, ex = renew_bundle(
                    event="processor_error",
                    source=work.source,
                    sandbox_id=work.sandbox_id,
                    worker_id=worker_id,
                    error_type=type(exc).__name__,
                )
                logger.exception(f"renew_intent {line} error={exc!s}", extra=ex)
            finally:
                self._work_queue.finish(work.key)

    async def _process_work(self, work: RenewWorkItem) -> None:
        if self._redis is None and work.source != RENEW_SOURCE_SERVER_PROXY:
            return

        st = self._ensure_mru_mem(work.key)
        async with st.lock:
            if isinstance(work.observed_at, datetime) and self._is_stale(
                work.observed_at, now=self._clock()
            ):
                self._stale_skipped_count += 1
                line, ex = renew_bundle(
                    event=RENEW_EVENT_DROPPED,
                    source=work.source,
                    sandbox_id=work.sandbox_id,
                    skip_reason="stale_after_queue",
                )
                logger.debug(f"renew_intent {line}", extra=ex)
                return

            now = time.monotonic()
            if (
                st.last_success_monotonic is not None
                and (now - st.last_success_monotonic) < self._min_interval
            ):
                return
            ok = await self._controller.renew_after_gates(
                work.sandbox_id, source=work.source, namespace=work.namespace
            )
            if ok:
                st.last_success_monotonic = time.monotonic()

    async def stop(self) -> None:
        self._stop.set()
        self._work_queue.close()
        for t in self._tasks:
            t.cancel()
        await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        if self._redis is not None:
            try:
                await self._redis.aclose()
            except Exception as exc:
                logger.debug(f"renew_intent redis_close error={exc!s}")


async def start_renew_intent_consumer(
    app_config: AppConfig,
    sandbox_service: SandboxService | None = None,
    extension_service: ExtensionService | None = None,
) -> Optional[RenewIntentConsumer]:
    """Start consumer or ``None`` when ``renew_intent.enabled`` is false."""
    if sandbox_service is None:
        sandbox_service = create_sandbox_service(config=app_config)
    if extension_service is None:
        extension_service = require_extension_service(sandbox_service)
    return await RenewIntentConsumer.start(app_config, sandbox_service, extension_service)
