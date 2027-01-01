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

"""Idle sweeper: the OSEP-0024 auto-pause loop.

Multi-replica without leader election: the per-sandbox lock admits one
replica per idle episode, and FastPath PauseSandbox is an idempotent CAS, so
a lost race still converges to a single pause.

Gates (first failure drops the candidate for this sweep): opt-in -> Running
-> expiry -> idle (value / tombstone / unknown) -> lock -> re-verify ->
activity probe (declared probes; busy answer records activity, only an
explicit not-active proceeds, failure drops) -> post-probe re-verify ->
PauseSandbox. Any Redis failure skips the sweep; the worst case is a missed
pause, never a lost sandbox.
"""

from __future__ import annotations

import asyncio
from collections import deque
from concurrent.futures import ThreadPoolExecutor
import contextvars
from dataclasses import dataclass
import logging
import time
from typing import Callable, Optional, Sequence

from redis.asyncio import Redis
from redis.exceptions import RedisError

from opensandbox_server.config import (
    GATEWAY_ROUTE_MODE_HEADER,
    GATEWAY_ROUTE_MODE_URI,
    INGRESS_MODE_GATEWAY,
    AppConfig,
)
from opensandbox_server.api.schema import Endpoint
from opensandbox_server.integrations.idle_pause.activity import (
    ActivityRegistry,
    ThreadSafeActivityRecorder,
)
from opensandbox_server.integrations.idle_pause.constants import DEFAULT_SWEEP_CONCURRENCY
from opensandbox_server.integrations.idle_pause.decision import IdleVerdict, evaluate_idle
from opensandbox_server.integrations.idle_pause.executor import (
    FastPathPauseExecutor,
    PauseExecutor,
    PauseOutcome,
)
from opensandbox_server.integrations.idle_pause.inventory import (
    FastSandboxInventory,
    SandboxCandidate,
    SandboxInventory,
)
from opensandbox_server.integrations.idle_pause.locking import PauseLockManager
from opensandbox_server.integrations.idle_pause.logutil import (
    IDLEP_EVENT_PAUSE_ISSUED,
    IDLEP_EVENT_SWEEP_COMPLETED,
    IDLEP_EVENT_SWEEP_SKIPPED,
    IDLEP_EVENT_TOMBSTONED,
    IDLEP_SOURCE_SWEEPER,
    idlep_bundle,
)
from opensandbox_server.integrations.idle_pause.metrics import (
    record_pause_request,
    record_probe_outcome,
)
from opensandbox_server.integrations.idle_pause.probe import (
    PROBE_OUTCOME_ACTIVE,
    PROBE_OUTCOME_ERROR,
    ActivityProber,
)
from opensandbox_server.integrations.idle_pause.redis_client import (
    close_idle_pause_redis_client,
    connect_idle_pause_redis_from_config,
    sanitize_dsn,
)
from opensandbox_server.services.fast_sandbox.endpoint import build_endpoint

logger = logging.getLogger(__name__)


def _default_clock() -> int:
    return time.time_ns() // 1_000_000


@dataclass
class SweepStats:
    candidates: int = 0
    opted_in: int = 0
    paused: int = 0
    gated: int = 0
    tombstoned: int = 0
    failed: int = 0


@dataclass(frozen=True)
class _PreparedCandidate:
    candidate: SandboxCandidate
    last_active_ms: Optional[int]
    tombstone_ms: Optional[int]


class _FairCandidateQueue:
    """Work-conserving cross-namespace scheduler (least in-flight + round-robin tie-break)."""

    def __init__(self, by_namespace: list[tuple[str, deque[_PreparedCandidate]]]) -> None:
        self._namespaces: list[str] = [ns for ns, q in by_namespace if q]
        self._queues: dict[str, deque[_PreparedCandidate]] = {
            ns: q for ns, q in by_namespace if q
        }
        self._in_flight: dict[str, int] = {ns: 0 for ns in self._namespaces}
        self._cursor = 0
        self._remaining = sum(len(q) for q in self._queues.values())

    def __len__(self) -> int:
        return self._remaining

    def pop_next(self) -> Optional[tuple[str, _PreparedCandidate]]:
        n = len(self._namespaces)
        if n == 0:
            return None
        best_idx = 0
        best_inflight: Optional[int] = None
        for offset in range(n):
            idx = (self._cursor + offset) % n
            ns = self._namespaces[idx]
            inflight = self._in_flight[ns]
            if best_inflight is None or inflight < best_inflight:
                best_inflight = inflight
                best_idx = idx
                if inflight == 0:
                    break
        chosen_ns = self._namespaces[best_idx]
        queue = self._queues[chosen_ns]
        item = queue.popleft()
        self._remaining -= 1
        self._in_flight[chosen_ns] += 1
        if not queue:
            del self._queues[chosen_ns]
            self._namespaces.pop(best_idx)
            self._cursor = best_idx % len(self._namespaces) if self._namespaces else 0
        else:
            self._cursor = (best_idx + 1) % len(self._namespaces)
        return chosen_ns, item

    def finish(self, namespace: str) -> None:
        if namespace in self._in_flight:
            self._in_flight[namespace] = max(0, self._in_flight[namespace] - 1)


class IdlePauseSweeper:
    """Periodically pauses opted-in fast sandboxes that stayed idle for >= X."""

    def __init__(
        self,
        *,
        namespace_resolver: Callable[[], Sequence[str]],
        inventory: SandboxInventory,
        activity: ActivityRegistry,
        locks: PauseLockManager,
        executor: PauseExecutor,
        sweep_interval_seconds: float = 15.0,
        lock_owner: Optional[str] = None,
        clock: Callable[[], int] = _default_clock,
        owned_redis: Optional[Redis] = None,
        prober: Optional[ActivityProber] = None,
        owned_prober: bool = False,
        max_concurrency: int = DEFAULT_SWEEP_CONCURRENCY,
        on_stop: Optional[Callable[[], None]] = None,
    ) -> None:
        if (
            isinstance(max_concurrency, bool)
            or not isinstance(max_concurrency, int)
            or max_concurrency < 1
        ):
            raise ValueError("max_concurrency must be an integer >= 1")
        # Re-resolved every sweep: tenants hot-reload and HTTP providers may
        # enumerate late.
        self._namespace_resolver = namespace_resolver
        self._inventory = inventory
        self._activity = activity
        self._locks = locks
        self._executor = executor
        self._interval = float(sweep_interval_seconds)
        self._lock_owner = lock_owner or f"sweeper-{id(self):x}"
        self._clock = clock
        # None keeps probe-declared candidates pause-exempt (no gateway routing).
        self._prober = prober
        # Injected probers stay their caller's, mirroring owned_redis.
        self._owned_prober = owned_prober
        self._max_concurrency = int(max_concurrency)
        self._pause_pool: Optional[ThreadPoolExecutor] = None
        # Set only when this sweeper created the client; caller-supplied
        # clients stay the caller's to close.
        self._owned_redis = owned_redis
        self._on_stop = on_stop
        self._task: Optional[asyncio.Task[None]] = None
        self._stopping = asyncio.Event()

    @property
    def max_concurrency(self) -> int:
        return self._max_concurrency

    def _get_pause_pool(self) -> ThreadPoolExecutor:
        if self._pause_pool is None:
            self._pause_pool = ThreadPoolExecutor(
                max_workers=self._max_concurrency,
                thread_name_prefix="idle-pause",
            )
        return self._pause_pool

    def _shutdown_pause_pool(self) -> None:
        if self._pause_pool is not None:
            pool, self._pause_pool = self._pause_pool, None
            pool.shutdown(wait=False, cancel_futures=True)

    async def _run_pause(self, candidate: SandboxCandidate) -> PauseOutcome:
        loop = asyncio.get_running_loop()
        ctx = contextvars.copy_context()
        return await loop.run_in_executor(
            self._get_pause_pool(),
            lambda: ctx.run(self._executor.pause, candidate),
        )

    # -- lifecycle ---------------------------------------------------------

    def start(self) -> "IdlePauseSweeper":
        if self._task is None or self._task.done():
            self._stopping.clear()
            self._task = asyncio.create_task(self._run_loop(), name="idle_pause_sweeper")
        return self

    async def stop(self) -> None:
        self._stopping.set()
        try:
            if self._task is not None:
                self._task.cancel()
                await asyncio.gather(self._task, return_exceptions=True)
                self._task = None
        finally:
            self._shutdown_pause_pool()
        if self._on_stop is not None:
            cb, self._on_stop = self._on_stop, None
            try:
                cb()
            except Exception as exc:  # noqa: BLE001 - shutdown must proceed
                logger.debug(f"idle_pause stop callback deferred error={exc!s}")
        if self._prober is not None and self._owned_prober:
            try:
                await self._prober.aclose()
            except Exception as exc:  # noqa: BLE001 - shutdown must proceed
                logger.debug(f"idle_pause prober close deferred error={exc!s}")
        if self._owned_redis is not None:
            client, self._owned_redis = self._owned_redis, None
            try:
                await close_idle_pause_redis_client(client)
            except Exception as exc:  # noqa: BLE001 - shutdown must proceed
                logger.debug(f"idle_pause redis close deferred error={exc!s}")

    async def _run_loop(self) -> None:
        while not self._stopping.is_set():
            started = time.monotonic()
            try:
                await self.sweep_once()
            except asyncio.CancelledError:
                raise
            except Exception as exc:
                logger.exception(f"idle_pause sweep error={exc!s}")
            elapsed = time.monotonic() - started
            delay = max(0.0, self._interval - elapsed)
            try:
                await asyncio.wait_for(self._stopping.wait(), timeout=delay)
            except asyncio.TimeoutError:
                pass

    # -- sweep -------------------------------------------------------------

    async def sweep_once(self) -> SweepStats:
        """One full pass over all namespaces; never raises."""
        stats = SweepStats()
        try:
            await self._activity.ping()
        except (RedisError, OSError) as exc:
            line, ex = idlep_bundle(
                event=IDLEP_EVENT_SWEEP_SKIPPED,
                source=IDLEP_SOURCE_SWEEPER,
                skip_reason="redis_unreachable",
                error_type=type(exc).__name__,
            )
            logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
            return stats

        namespaces = list(dict.fromkeys(await asyncio.to_thread(self._namespace_resolver)))
        by_namespace: list[tuple[str, deque[_PreparedCandidate]]] = []
        for namespace in namespaces:
            candidates = await asyncio.to_thread(self._inventory.snapshot, namespace)
            prepared = await self._prepare_namespace(namespace, candidates, stats)
            if prepared:
                by_namespace.append((namespace, prepared))

        await self._evaluate_prepared_candidates(by_namespace, stats)

        line, ex = idlep_bundle(
            event=IDLEP_EVENT_SWEEP_COMPLETED,
            source=IDLEP_SOURCE_SWEEPER,
            candidates=stats.candidates,
            opted_in=stats.opted_in,
            paused=stats.paused,
            gated=stats.gated,
            tombstoned=stats.tombstoned,
            failed=stats.failed,
        )
        logger.info(f"idle_pause {line}", extra=ex)
        return stats

    async def _prepare_namespace(
        self, namespace: str, candidates: list[SandboxCandidate], stats: SweepStats
    ) -> deque[_PreparedCandidate]:
        stats.candidates += len(candidates)
        now_ms = self._clock()

        # Pure candidate gates first; survivors reach the shared Redis read.
        eligible = [
            c
            for c in candidates
            if self._passes_static_gates(c, now_ms, stats)
        ]
        if not eligible:
            return deque()

        try:
            activity, tombstones = await self._activity.read_many_with_tombstones(
                [c.sandbox_id for c in eligible]
            )
        except (RedisError, OSError) as exc:
            line, ex = idlep_bundle(
                event=IDLEP_EVENT_SWEEP_SKIPPED,
                source=IDLEP_SOURCE_SWEEPER,
                namespace=namespace,
                skip_reason="redis_read_failed",
                error_type=type(exc).__name__,
            )
            logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
            return deque()

        return deque(
            _PreparedCandidate(
                candidate=candidate,
                last_active_ms=activity.get(candidate.sandbox_id),
                tombstone_ms=tombstones.get(candidate.sandbox_id),
            )
            for candidate in eligible
        )

    async def _evaluate_prepared_candidates(
        self,
        by_namespace: list[tuple[str, deque[_PreparedCandidate]]],
        stats: SweepStats,
    ) -> None:
        fair_queue = _FairCandidateQueue(by_namespace)
        worker_count = min(self._max_concurrency, len(fair_queue))
        if worker_count == 0:
            return

        async def _worker() -> None:
            while not self._stopping.is_set():
                popped = fair_queue.pop_next()
                if popped is None:
                    return
                ns_key, item = popped
                try:
                    await self._evaluate_candidate(
                        item.candidate,
                        item.last_active_ms,
                        item.tombstone_ms,
                        stats,
                    )
                except asyncio.CancelledError:
                    raise
                except Exception as exc:  # noqa: BLE001 - isolate fault to single candidate
                    logger.exception(
                        f"idle_pause candidate evaluation failed "
                        f"sandbox_id={item.candidate.sandbox_id} error={exc!s}"
                    )
                    record_pause_request(outcome="failed")
                    stats.failed += 1
                finally:
                    fair_queue.finish(ns_key)

        if worker_count == 1:
            await _worker()
            return

        worker_tasks = [
            asyncio.create_task(_worker(), name=f"idle_pause_worker_{i}")
            for i in range(worker_count)
        ]
        try:
            await asyncio.gather(*worker_tasks)
        except BaseException:
            for t in worker_tasks:
                if not t.done():
                    t.cancel()
            await asyncio.gather(*worker_tasks, return_exceptions=True)
            raise

    def _passes_static_gates(
        self, candidate: SandboxCandidate, now_ms: int, stats: SweepStats
    ) -> bool:
        policy = candidate.policy
        if policy is None or not policy.auto_pause_enabled:
            return False  # opt-in gate
        stats.opted_in += 1
        if candidate.state != "Running":
            return False  # Pausing/Paused need no action; Resuming is protected
        if candidate.expires_at is not None:
            expires_ms = int(candidate.expires_at.timestamp() * 1000)
            if expires_ms <= now_ms:
                return False  # the expiry path owns expired sandboxes
        return True

    async def _evaluate_candidate(
        self,
        candidate: SandboxCandidate,
        last_active_ms: Optional[int],
        tombstone_ms: Optional[int],
        stats: SweepStats,
    ) -> None:
        assert candidate.policy is not None and candidate.policy.idle_timeout_seconds is not None
        threshold = candidate.policy.idle_timeout_seconds
        now_ms = self._clock()

        # Idle gate: pure function of the activity key and its tombstone.
        if not await self._decide(
            candidate, last_active_ms, tombstone_ms, now_ms, threshold, stats
        ):
            return

        # No prober: a declared probe means ingress observation alone must
        # not pause this workload — stay exempt.
        if candidate.policy.active_probe is not None and self._prober is None:
            record_pause_request(outcome="gated")
            stats.gated += 1
            return

        try:
            acquired = await self._locks.try_acquire(candidate.sandbox_id, self._lock_owner)
        except (RedisError, OSError) as exc:
            # Redis died mid-sweep: drop this candidate, never raise past the
            # sweep — remaining candidates and namespaces keep their shot.
            line, ex = idlep_bundle(
                event=IDLEP_EVENT_SWEEP_SKIPPED,
                source=IDLEP_SOURCE_SWEEPER,
                sandbox_id=candidate.sandbox_id,
                namespace=candidate.namespace,
                skip_reason="lock_acquire_failed",
                error_type=type(exc).__name__,
            )
            logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
            record_pause_request(outcome="gated")
            stats.gated += 1
            return
        if not acquired:
            record_pause_request(outcome="gated")
            stats.gated += 1
            return
        try:
            # Re-verify under lock: a request may have landed since the batch
            # read; a newer observation drops us.
            try:
                current = await self._activity.read(candidate.sandbox_id)
            except (RedisError, OSError) as exc:
                line, ex = idlep_bundle(
                    event=IDLEP_EVENT_SWEEP_SKIPPED,
                    source=IDLEP_SOURCE_SWEEPER,
                    sandbox_id=candidate.sandbox_id,
                    namespace=candidate.namespace,
                    skip_reason="reverify_read_failed",
                    error_type=type(exc).__name__,
                )
                logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
                record_pause_request(outcome="gated")
                stats.gated += 1
                return
            if current != last_active_ms:
                record_pause_request(outcome="gated")
                stats.gated += 1
                return

            # Activity probe: a busy answer records activity, only an
            # explicit not-active proceeds, any failure drops. Re-verify
            # after: the probe spans seconds, so a request may have landed
            # while it ran.
            probe_note: Optional[str] = None
            if candidate.policy.active_probe is not None:
                probe_note = await self._run_probe(candidate, stats)
                if probe_note is None:
                    return
                try:
                    current = await self._activity.read(candidate.sandbox_id)
                except (RedisError, OSError) as exc:
                    line, ex = idlep_bundle(
                        event=IDLEP_EVENT_SWEEP_SKIPPED,
                        source=IDLEP_SOURCE_SWEEPER,
                        sandbox_id=candidate.sandbox_id,
                        namespace=candidate.namespace,
                        skip_reason="post_probe_read_failed",
                        error_type=type(exc).__name__,
                    )
                    logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
                    record_pause_request(outcome="gated")
                    stats.gated += 1
                    return
                if current != last_active_ms:
                    record_pause_request(outcome="gated")
                    stats.gated += 1
                    return

            await self._issue_pause(
                candidate, threshold, now_ms, last_active_ms, stats, probe_note=probe_note
            )
        finally:
            # Best-effort; TTL is the primary release path.
            try:
                await self._locks.release(candidate.sandbox_id, self._lock_owner)
            except (RedisError, OSError) as exc:
                logger.debug(f"idle_pause lock release deferred to TTL error={exc!s}")

    async def _decide(
        self,
        candidate: SandboxCandidate,
        last_active_ms: Optional[int],
        tombstone_ms: Optional[int],
        now_ms: int,
        threshold: int,
        stats: SweepStats,
    ) -> bool:
        if last_active_ms is not None and tombstone_ms is not None:
            # Fresh activity invalidates the old unknown-state clock before any later key eviction.
            try:
                await self._activity.clear_tombstone(candidate.sandbox_id)
            except (RedisError, OSError) as exc:
                line, ex = idlep_bundle(
                    event=IDLEP_EVENT_SWEEP_SKIPPED,
                    source=IDLEP_SOURCE_SWEEPER,
                    sandbox_id=candidate.sandbox_id,
                    namespace=candidate.namespace,
                    skip_reason="tombstone_clear_failed",
                    error_type=type(exc).__name__,
                )
                logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
        decision = evaluate_idle(
            last_active_ms=last_active_ms,
            tombstone_ms=tombstone_ms,
            now_ms=now_ms,
            threshold_seconds=threshold,
        )
        if decision.create_tombstone:
            # Start a fresh observation window rather than treating a missing key as immediately idle.
            try:
                await self._activity.ensure_tombstone(
                    candidate.sandbox_id,
                    now_ms=now_ms,
                    extra_ttl_seconds=max(0, int(self._interval)),
                )
            except (RedisError, OSError) as exc:
                line, ex = idlep_bundle(
                    event=IDLEP_EVENT_SWEEP_SKIPPED,
                    source=IDLEP_SOURCE_SWEEPER,
                    sandbox_id=candidate.sandbox_id,
                    namespace=candidate.namespace,
                    skip_reason="tombstone_write_failed",
                    error_type=type(exc).__name__,
                )
                logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
                return False
            stats.tombstoned += 1
            line, ex = idlep_bundle(
                event=IDLEP_EVENT_TOMBSTONED,
                source=IDLEP_SOURCE_SWEEPER,
                sandbox_id=candidate.sandbox_id,
                namespace=candidate.namespace,
                threshold_seconds=threshold,
            )
            logger.info(f"idle_pause {line}", extra=ex)
        if decision.verdict != IdleVerdict.IDLE:
            return False
        return True

    async def _run_probe(self, candidate: SandboxCandidate, stats: SweepStats) -> Optional[str]:
        """Run the probe; return the pause-audit note, or None to drop the
        candidate (busy answer, probe failure, or timeout)."""
        assert self._prober is not None
        verdict = await self._prober.probe(candidate)
        record_probe_outcome(outcome=verdict.outcome)
        if verdict.outcome == PROBE_OUTCOME_ACTIVE:
            try:
                await self._activity.record(candidate.sandbox_id, now_ms=self._clock())
            except (RedisError, OSError) as exc:
                # The observation write failed, but the verdict stands: this
                # sweep still drops the candidate (never a pause on "active").
                line, ex = idlep_bundle(
                    event=IDLEP_EVENT_SWEEP_SKIPPED,
                    source=IDLEP_SOURCE_SWEEPER,
                    sandbox_id=candidate.sandbox_id,
                    namespace=candidate.namespace,
                    skip_reason="probe_active_record_failed",
                    error_type=type(exc).__name__,
                )
                logger.warning(f"idle_pause {line} error={exc!s}", extra=ex)
            record_pause_request(outcome="gated")
            stats.gated += 1
            return None
        if verdict.outcome == PROBE_OUTCOME_ERROR:
            record_pause_request(outcome="gated")
            stats.gated += 1
            return None
        return verdict.audit_note()

    async def _issue_pause(
        self,
        candidate: SandboxCandidate,
        threshold: int,
        judged_at_ms: int,
        last_active_ms: Optional[int],
        stats: SweepStats,
        probe_note: Optional[str] = None,
    ) -> None:
        if self._stopping.is_set():
            return
        outcome = await self._run_pause(candidate)
        if outcome == PauseOutcome.ACCEPTED:
            record_pause_request(outcome="accepted")
            stats.paused += 1
            if last_active_ms is None:
                try:
                    await self._activity.clear_tombstone(candidate.sandbox_id)
                except (RedisError, OSError):
                    pass
            observation_age = (
                "unknown"
                if last_active_ms is None
                else f"{max(0, judged_at_ms - last_active_ms) / 1000:.1f}s"
            )
            line, ex = idlep_bundle(
                event=IDLEP_EVENT_PAUSE_ISSUED,
                source=IDLEP_SOURCE_SWEEPER,
                sandbox_id=candidate.sandbox_id,
                namespace=candidate.namespace,
                threshold_seconds=threshold,
                last_observation_age=observation_age,
                tombstoned=bool(last_active_ms is None),
                probe_verdict=probe_note,
            )
            logger.info(f"idle_pause {line}", extra=ex)
        elif outcome in (PauseOutcome.STATE_CHANGED, PauseOutcome.NOT_FOUND):
            record_pause_request(outcome="gated")
            stats.gated += 1
        else:
            record_pause_request(outcome="failed")
            stats.failed += 1


async def start_idle_pause_sweeper(
    app_config: AppConfig,
    sandbox_service: object,
    *,
    namespace_resolver: Callable[[], Sequence[str]],
    redis_client: Optional[Redis] = None,
) -> Optional[IdlePauseSweeper]:
    """Build and start the sweeper, or return ``None`` when it must not run.

    Requires ``[automation.idle_pause].enabled``, the fsb (kubernetes) runtime, and a
    Redis connection (malformed DSN degrades the same way — fail toward
    "not pausing"). A client created here is closed by the sweeper's
    ``stop()``; a caller-supplied client stays the caller's.
    """
    if not app_config.automation.idle_pause.enabled:
        return None
    if app_config.runtime.type != "kubernetes":
        logger.info("idle_pause disabled for non-kubernetes runtime (fsb backend only)")
        return None

    # Imported here: FastSandboxService imports this package for its idle
    # policy helpers, so a module-level import would be circular.
    from opensandbox_server.services.composite_service import CompositeSandboxService
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    fsb = None
    if isinstance(sandbox_service, CompositeSandboxService):
        fsb = sandbox_service.fsb_service
    elif isinstance(sandbox_service, FastSandboxService):
        fsb = sandbox_service
    if fsb is None:
        logger.warning("idle_pause enabled but no fsb backend is registered; sweeper not started")
        return None

    owned_redis = False
    if redis_client is None:
        try:
            redis_client = await connect_idle_pause_redis_from_config(app_config)
        except (RedisError, OSError, ValueError) as exc:
            safe_dsn = sanitize_dsn(str(app_config.automation.idle_pause.redis.dsn or ""))
            logger.warning(
                f"idle_pause redis connect failed dsn={safe_dsn} "
                f"error_type={type(exc).__name__}; sweeper not started"
            )
            return None
        owned_redis = redis_client is not None
        if redis_client is None:
            logger.info("idle_pause redis dsn missing; sweeper not started")
            return None

    ip = app_config.automation.idle_pause
    registry = ActivityRegistry(redis_client, activity_ttl_seconds=ip.activity_ttl_seconds)
    # OSEP-0024: the server actor records an activity observation on create
    # and resume so the idle clock restarts from the lifecycle transition.
    fsb.set_activity_recorder(
        ThreadSafeActivityRecorder(registry, asyncio.get_running_loop())
    )
    # The activity-probe pipeline routes through the ingress gateway like any
    # client request; without gateway routing the prober stays None and
    # probe-declared candidates remain pause-exempt.
    prober = _build_activity_prober(app_config)
    sweeper = IdlePauseSweeper(
        namespace_resolver=namespace_resolver,
        inventory=FastSandboxInventory(fsb.cr_reader),
        activity=registry,
        locks=PauseLockManager(redis_client, lock_ttl_seconds=ip.redis.lock_ttl_seconds),
        executor=FastPathPauseExecutor(fsb.fastpath_client),
        sweep_interval_seconds=ip.sweep_interval_seconds,
        owned_redis=redis_client if owned_redis else None,
        prober=prober,
        owned_prober=prober is not None,
        max_concurrency=ip.sweep_concurrency,
        on_stop=lambda: fsb.set_activity_recorder(None),
    )
    sweeper.start()
    probe_gateway = _resolve_probe_gateway_override(app_config)
    probe_gateway_suffix = f" probe_gateway={probe_gateway}" if probe_gateway is not None else ""
    logger.info(
        f"idle_pause sweeper started namespaces={list(dict.fromkeys(namespace_resolver()))} "
        f"sweep_interval={ip.sweep_interval_seconds} "
        f"sweep_concurrency={ip.sweep_concurrency} "
        f"activity_ttl={ip.activity_ttl_seconds} "
        f"prober={'enabled' if prober is not None else 'unavailable'}{probe_gateway_suffix}"
    )
    return sweeper


# Short TTL for signed activeProbe endpoints; must exceed PROBE_TIMEOUT_MAX_SECONDS (10s).
_ACTIVITY_PROBE_ENDPOINT_TTL_SECONDS = 60


def _resolve_probe_gateway_override(app_config: AppConfig) -> Optional[str]:
    automation = getattr(app_config, "automation", None)
    idle_pause = getattr(automation, "idle_pause", None)
    override = getattr(idle_pause, "probe_gateway_address", None)
    if isinstance(override, str) and override.strip():
        return override.strip().rstrip("/")
    return None


def _build_activity_prober(app_config: AppConfig) -> Optional[ActivityProber]:
    """Build the probe client, or None when probes cannot be routed."""
    ingress = app_config.ingress
    if (
        ingress is None
        or ingress.mode != INGRESS_MODE_GATEWAY
        or ingress.gateway is None
        or ingress.gateway.route.mode not in (GATEWAY_ROUTE_MODE_HEADER, GATEWAY_ROUTE_MODE_URI)
        or ingress.secure_access is None
    ):
        return None

    probe_ingress = ingress
    probe_gateway = _resolve_probe_gateway_override(app_config)
    if probe_gateway is not None:
        probe_ingress = ingress.model_copy(
            update={
                "gateway": ingress.gateway.model_copy(
                    update={"address": probe_gateway}
                )
            }
        )

    def build(namespace: str, sandbox_id: str, port: int) -> Endpoint:
        now = int(time.time())
        return build_endpoint(
            probe_ingress,
            namespace,
            sandbox_id,
            port,
            expires=now + _ACTIVITY_PROBE_ENDPOINT_TTL_SECONDS,
            now_unix=now,
        )

    return ActivityProber(endpoint_builder=build)
