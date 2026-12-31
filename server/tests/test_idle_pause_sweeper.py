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

"""Sweeper gate-order tests with in-memory collaborators."""

from datetime import datetime, timedelta, timezone
import logging
from types import SimpleNamespace
from typing import Optional

import pytest
from redis.exceptions import RedisError

from opensandbox_server.config import (
    GatewayConfig,
    GatewayRouteModeConfig,
    IngressConfig,
    SecureAccessConfig,
    SecureAccessKey,
)
from opensandbox_server.integrations.idle_pause.activity import (
    ActivityRegistry,
    unknown_tombstone_key,
)
from opensandbox_server.integrations.idle_pause.executor import PauseOutcome
from opensandbox_server.integrations.idle_pause.inventory import SandboxCandidate
from opensandbox_server.integrations.idle_pause.locking import PauseLockManager
from opensandbox_server.integrations.idle_pause.policy import (
    ActivityProbe,
    IdlePolicy,
    validate_idle_policy,
)
from opensandbox_server.integrations.idle_pause.probe import (
    PROBE_OUTCOME_ACTIVE,
    PROBE_OUTCOME_ERROR,
    PROBE_OUTCOME_NOT_ACTIVE,
)
from opensandbox_server.integrations.idle_pause.sweeper import (
    IdlePauseSweeper,
    _build_activity_prober,
)
from tests.test_idle_pause_activity import FakeAsyncRedis

NOW_MS = 1_000_000_000_000
X = 300


def _policy(**kwargs) -> IdlePolicy:
    return validate_idle_policy(idle_timeout_seconds=X, on_idle="pause", **kwargs)


def _candidate(
    sandbox_id: str = "fsb_1",
    *,
    state: str = "Running",
    policy: Optional[IdlePolicy] = None,
    expires_in: Optional[int] = 3600,
) -> SandboxCandidate:
    expires_at = (
        datetime.now(timezone.utc) + timedelta(seconds=expires_in) if expires_in is not None else None
    )
    return SandboxCandidate(
        sandbox_id=sandbox_id,
        namespace="ns",
        uid="uid-1",
        generation=7,
        state=state,
        expires_at=expires_at,
        policy=policy,
    )


class FakeInventory:
    def __init__(self, candidates: list[SandboxCandidate]):
        self.candidates = candidates

    def snapshot(self, namespace: str) -> list[SandboxCandidate]:
        return list(self.candidates)


class FakeExecutor:
    def __init__(self, outcome: PauseOutcome = PauseOutcome.ACCEPTED):
        self.outcome = outcome
        self.calls: list[SandboxCandidate] = []

    def pause(self, candidate: SandboxCandidate) -> PauseOutcome:
        self.calls.append(candidate)
        return self.outcome


def _sweeper(
    candidates: list[SandboxCandidate],
    redis_client: FakeAsyncRedis,
    executor: FakeExecutor,
    *,
    clock_now: int = NOW_MS,
    namespaces: Optional[list[str]] = None,
    prober: Optional[object] = None,
) -> IdlePauseSweeper:
    return IdlePauseSweeper(
        namespace_resolver=lambda: namespaces or ["ns"],
        inventory=FakeInventory(candidates),
        activity=ActivityRegistry(redis_client, activity_ttl_seconds=1800),  # type: ignore[arg-type]
        locks=PauseLockManager(redis_client, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: clock_now,
        prober=prober,  # type: ignore[arg-type]
    )


@pytest.mark.asyncio
async def test_idle_by_value_issues_pause_with_idempotent_request_id():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)

    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    stats = await sweeper.sweep_once()

    assert len(executor.calls) == 1
    assert executor.calls[0].uid == candidate.uid
    assert executor.calls[0].generation == candidate.generation
    assert stats.paused == 1
    assert stats.gated == 0


@pytest.mark.asyncio
async def test_fresh_activity_never_pauses():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - 1000
    )
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.paused == 0


@pytest.mark.asyncio
async def test_missing_key_creates_tombstone_then_pauses_once_aged():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)

    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.tombstoned == 1
    assert redis.store[unknown_tombstone_key(candidate.sandbox_id)] == str(NOW_MS)
    assert redis.ttls[unknown_tombstone_key(candidate.sandbox_id)] == 1800 + 15

    # Second sweep, tombstone younger than X: still unknown.
    sweeper_later = _sweeper(
        [candidate], redis, executor, clock_now=NOW_MS + (X - 10) * 1000
    )
    await sweeper_later.sweep_once()
    assert executor.calls == []

    # Tombstone aged >= X: idle, pause proceeds.
    sweeper_final = _sweeper(
        [candidate], redis, executor, clock_now=NOW_MS + (X + 1) * 1000
    )
    stats = await sweeper_final.sweep_once()
    assert len(executor.calls) == 1
    assert stats.paused == 1


@pytest.mark.asyncio
async def test_wake_only_policy_is_never_auto_paused():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=validate_idle_policy(idle_timeout_seconds=None))
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.opted_in == 0


@pytest.mark.asyncio
async def test_non_running_and_expired_are_skipped():
    redis = FakeAsyncRedis()
    paused = _candidate("fsb_paused", state="Paused", policy=_policy())
    resuming = _candidate("fsb_resuming", state="Resuming", policy=_policy())
    expired = _candidate("fsb_expired", policy=_policy(), expires_in=-1)
    executor = FakeExecutor()
    sweeper = _sweeper([paused, resuming, expired], redis, executor)
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.paused == 0
    assert stats.opted_in == 3


@pytest.mark.asyncio
async def test_lock_contention_gates_without_pause():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    await PauseLockManager(redis, lock_ttl_seconds=30).try_acquire(  # type: ignore[arg-type]
        candidate.sandbox_id, "other-replica"
    )
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.gated == 1


@pytest.mark.asyncio
async def test_activity_landing_between_read_and_lock_drops_candidate():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    registry = FakeSlippingRegistry(redis, slip_at_read=True)
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=FakeInventory([candidate]),
        activity=registry,  # type: ignore[arg-type]
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - (X + 5) * 1000)
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.gated >= 1


class FakeSlippingRegistry:
    """Re-verify read observes a newer write (a request landed meanwhile)."""

    def __init__(self, redis: FakeAsyncRedis, slip_at_read: bool):
        self._inner = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
        self._slip = slip_at_read
        self._slipped = False

    async def record(self, *args, **kwargs):
        await self._inner.record(*args, **kwargs)

    async def ping(self):
        await self._inner.ping()

    async def read_many_with_tombstones(self, ids):
        return await self._inner.read_many_with_tombstones(ids)

    async def read(self, sandbox_id: str):
        value = await self._inner.read(sandbox_id)
        if self._slip and not self._slipped:
            self._slipped = True
            return (value or 0) + 1  # a request landed meanwhile
        return value

    async def ensure_tombstone(self, *args, **kwargs):
        await self._inner.ensure_tombstone(*args, **kwargs)

    async def clear_tombstone(self, sandbox_id: str):
        await self._inner.clear_tombstone(sandbox_id)


@pytest.mark.asyncio
async def test_declared_probe_gates_pause_until_probe_pipeline_lands():
    redis = FakeAsyncRedis()
    probe = ActivityProbe(port=8080, path="/active", timeout_seconds=2)
    candidate = _candidate(policy=_policy(active_probe=probe))
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.gated == 1


class _StubProber:
    """Scripted prober; optionally records activity while probing."""

    def __init__(self, verdicts: list[tuple[str, Optional[str]]], record_during_probe=None):
        self.verdicts = list(verdicts)
        self.probed: list[SandboxCandidate] = []
        self.record_during_probe = record_during_probe

    async def probe(self, candidate: SandboxCandidate):
        self.probed.append(candidate)
        if self.record_during_probe is not None:
            await self.record_during_probe(candidate)
        outcome, message = self.verdicts.pop(0)
        from opensandbox_server.integrations.idle_pause.probe import ProbeVerdict

        return ProbeVerdict(outcome, message)

    async def aclose(self) -> None:
        pass


def _probe_candidate() -> SandboxCandidate:
    return _candidate(policy=_policy(active_probe=ActivityProbe(port=8080, path="/active")))


@pytest.mark.asyncio
async def test_probe_active_answer_records_activity_and_drops_candidate():
    redis = FakeAsyncRedis()
    candidate = _probe_candidate()
    executor = FakeExecutor()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000)
    prober = _StubProber(
        [(PROBE_OUTCOME_ACTIVE, None)],
        record_during_probe=lambda _c: registry.record(
            candidate.sandbox_id, now_ms=NOW_MS
        ),
    )
    sweeper = _sweeper([candidate], redis, executor, prober=prober)

    stats = await sweeper.sweep_once()
    await sweeper.stop()

    assert executor.calls == []
    assert stats.gated == 1
    # The busy answer IS activity: the key now carries the fresh observation.
    assert await registry.read(candidate.sandbox_id) == NOW_MS


@pytest.mark.asyncio
async def test_probe_not_active_answer_lets_pause_proceed():
    redis = FakeAsyncRedis()
    candidate = _probe_candidate()
    executor = FakeExecutor()
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    prober = _StubProber([(PROBE_OUTCOME_NOT_ACTIVE, "cron loop idle")])
    sweeper = _sweeper([candidate], redis, executor, prober=prober)

    stats = await sweeper.sweep_once()
    await sweeper.stop()

    assert len(executor.calls) == 1
    assert stats.paused == 1
    assert stats.gated == 0


@pytest.mark.asyncio
async def test_probe_error_drops_candidate_without_pause():
    redis = FakeAsyncRedis()
    candidate = _probe_candidate()
    executor = FakeExecutor()
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    prober = _StubProber([(PROBE_OUTCOME_ERROR, None)])
    sweeper = _sweeper([candidate], redis, executor, prober=prober)

    stats = await sweeper.sweep_once()
    await sweeper.stop()

    assert executor.calls == []
    assert stats.gated == 1


@pytest.mark.asyncio
async def test_request_landing_during_probe_drops_candidate():
    redis = FakeAsyncRedis()
    candidate = _probe_candidate()
    executor = FakeExecutor()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000)
    prober = _StubProber(
        [(PROBE_OUTCOME_NOT_ACTIVE, None)],
        record_during_probe=lambda _c: registry.record(
            candidate.sandbox_id, now_ms=NOW_MS
        ),
    )
    sweeper = _sweeper([candidate], redis, executor, prober=prober)

    stats = await sweeper.sweep_once()
    await sweeper.stop()

    # The second re-verify catches the observation that landed while the
    # probe ran: no pause, next sweep re-evaluates.
    assert executor.calls == []
    assert stats.gated == 1


@pytest.mark.asyncio
async def test_pause_state_changed_counts_as_gated_not_failed():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor(outcome=PauseOutcome.STATE_CHANGED)
    sweeper = _sweeper([candidate], redis, executor)
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    stats = await sweeper.sweep_once()
    assert stats.gated == 1
    assert stats.failed == 0


@pytest.mark.asyncio
async def test_redis_unreachable_skips_sweep_entirely():
    redis = FakeAsyncRedis(fail=True)
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    stats = await sweeper.sweep_once()
    assert executor.calls == []
    assert stats.candidates == 0


@pytest.mark.asyncio
async def test_pause_issued_audit_line_carries_threshold_and_age():
    class Capture(logging.Handler):
        def __init__(self) -> None:
            super().__init__()
            self.records: list[logging.LogRecord] = []

        def emit(self, record: logging.LogRecord) -> None:
            self.records.append(record)

    # configure_logging sets the opensandbox_server logger propagate=False,
    # so records must be captured at the module logger itself.
    handler = Capture()
    sweeper_logger = logging.getLogger(
        "opensandbox_server.integrations.idle_pause.sweeper"
    )
    sweeper_logger.addHandler(handler)
    try:
        redis = FakeAsyncRedis()
        candidate = _candidate(policy=_policy())
        executor = FakeExecutor()
        sweeper = _sweeper([candidate], redis, executor)
        await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
            candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
        )
        await sweeper.sweep_once()
    finally:
        sweeper_logger.removeHandler(handler)

    records = [r for r in handler.records if getattr(r, "idlep_event", None) == "pause_issued"]
    assert len(records) == 1
    record = records[0]
    assert record.idlep_sandbox_id == candidate.sandbox_id  # type: ignore[attr-defined]
    assert record.idlep_threshold_seconds == X  # type: ignore[attr-defined]
    assert record.idlep_last_observation_age == "310.0s"  # type: ignore[attr-defined]
    assert record.idlep_tombstoned is False  # type: ignore[attr-defined]


class FailingAcquireLocks:
    """try_acquire raises, as when Redis dies mid-sweep."""

    def __init__(self, redis_client: FakeAsyncRedis):
        self._inner = PauseLockManager(redis_client, lock_ttl_seconds=30)  # type: ignore[arg-type]

    async def try_acquire(self, sandbox_id: str, owner: str) -> bool:
        raise RedisError("connection reset")

    async def release(self, sandbox_id: str, owner: str) -> None:
        await self._inner.release(sandbox_id, owner)


class FailingReleaseLocks:
    """release raises inside the sweeper's finally block."""

    async def try_acquire(self, sandbox_id: str, owner: str) -> bool:
        return True

    async def release(self, sandbox_id: str, owner: str) -> None:
        raise RedisError("connection reset")


@pytest.mark.asyncio
async def test_lock_acquire_redis_error_drops_candidate_without_breaking_sweep():
    redis = FakeAsyncRedis()
    first = _candidate("fsb_a", policy=_policy())
    second = _candidate("fsb_b", policy=_policy())
    executor = FakeExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns1", "ns2"],
        inventory=FakeInventory([first, second]),
        activity=ActivityRegistry(redis, activity_ttl_seconds=1800),  # type: ignore[arg-type]
        locks=FailingAcquireLocks(redis),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )
    for c in (first, second):
        await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
            c.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
        )
    stats = await sweeper.sweep_once()  # must not raise
    assert executor.calls == []
    assert stats.gated == 4  # both candidates, both namespaces


@pytest.mark.asyncio
async def test_lock_release_redis_error_does_not_mask_pause_outcome():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=FakeInventory([candidate]),
        activity=ActivityRegistry(redis, activity_ttl_seconds=1800),  # type: ignore[arg-type]
        locks=FailingReleaseLocks(),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    stats = await sweeper.sweep_once()
    assert stats.paused == 1


@pytest.mark.asyncio
async def test_namespace_resolver_is_reconsulted_every_sweep():
    redis = FakeAsyncRedis()
    tenant_b = _candidate("fsb_b", policy=_policy())
    tenant_b_ns = SandboxCandidate(
        sandbox_id=tenant_b.sandbox_id,
        namespace="ns_b",
        uid=tenant_b.uid,
        generation=tenant_b.generation,
        state=tenant_b.state,
        expires_at=tenant_b.expires_at,
        policy=tenant_b.policy,
    )

    class NamespaceFilteredInventory:
        def snapshot(self, namespace: str) -> list[SandboxCandidate]:
            return [tenant_b_ns] if namespace == "ns_b" else []

    executor = FakeExecutor()
    namespaces: list[list[str]] = [["ns_a"]]
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: namespaces[0],
        inventory=NamespaceFilteredInventory(),
        activity=ActivityRegistry(redis, activity_ttl_seconds=1800),  # type: ignore[arg-type]
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        tenant_b.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    stats_first = await sweeper.sweep_once()
    assert stats_first.candidates == 0  # tenant B not yet known
    namespaces[0] = ["ns_a", "ns_b"]  # tenant added at runtime
    stats_second = await sweeper.sweep_once()
    assert len(executor.calls) == 1
    assert stats_second.paused == 1


class OwnedClientRedis(FakeAsyncRedis):
    def __init__(self):
        super().__init__()
        self.closed = False

    async def aclose(self) -> None:
        self.closed = True


@pytest.mark.asyncio
async def test_start_owns_and_stops_client_it_created(monkeypatch):
    import opensandbox_server.integrations.idle_pause.sweeper as sweeper_module

    fake = OwnedClientRedis()
    monkeypatch.setattr(
        sweeper_module, "connect_idle_pause_redis_from_config", _async_returning(fake)
    )
    sweeper = await sweeper_module.start_idle_pause_sweeper(
        _idle_pause_config(), _fsb_service(), namespace_resolver=lambda: ["ns"]
    )
    assert sweeper is not None
    await sweeper.stop()
    assert fake.closed is True


@pytest.mark.asyncio
async def test_start_does_not_close_caller_supplied_client():
    import opensandbox_server.integrations.idle_pause.sweeper as sweeper_module

    fake = OwnedClientRedis()
    sweeper = await sweeper_module.start_idle_pause_sweeper(
        _idle_pause_config(),
        _fsb_service(),
        namespace_resolver=lambda: ["ns"],
        redis_client=fake,  # type: ignore[arg-type]
    )
    assert sweeper is not None
    await sweeper.stop()
    assert fake.closed is False


@pytest.mark.asyncio
async def test_start_degrades_on_malformed_dsn(monkeypatch):
    import opensandbox_server.integrations.idle_pause.sweeper as sweeper_module

    async def _raise(*args, **kwargs):
        raise ValueError("Redis URL must specify one of the supported schemes")

    monkeypatch.setattr(sweeper_module, "connect_idle_pause_redis_from_config", _raise)
    sweeper = await sweeper_module.start_idle_pause_sweeper(
        _idle_pause_config(), _fsb_service(), namespace_resolver=lambda: ["ns"]
    )
    assert sweeper is None


def _async_returning(value):
    async def _inner(*args, **kwargs):
        return value

    return _inner


def _idle_pause_config(*, sweep_concurrency: int | None = None):
    from opensandbox_server.config import (
        AppConfig,
        AutomationConfig,
        IdlePauseConfig,
        IdlePauseRedisConfig,
        RuntimeConfig,
    )

    extra = {} if sweep_concurrency is None else {"sweep_concurrency": sweep_concurrency}
    return AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="x"),
        automation=AutomationConfig(
            idle_pause=IdlePauseConfig(
                enabled=True,
                redis=IdlePauseRedisConfig(dsn="redis://127.0.0.1:6379/5"),
                **extra,
            )
        ),
    )


@pytest.mark.asyncio
async def test_start_wires_sweep_concurrency_from_config():
    import opensandbox_server.integrations.idle_pause.sweeper as sweeper_module

    fake = OwnedClientRedis()
    default_sweeper = await sweeper_module.start_idle_pause_sweeper(
        _idle_pause_config(),
        _fsb_service(),
        namespace_resolver=lambda: ["ns"],
        redis_client=fake,  # type: ignore[arg-type]
    )
    assert default_sweeper is not None
    assert default_sweeper.max_concurrency == 16
    await default_sweeper.stop()

    custom_sweeper = await sweeper_module.start_idle_pause_sweeper(
        _idle_pause_config(sweep_concurrency=5),
        _fsb_service(),
        namespace_resolver=lambda: ["ns"],
        redis_client=fake,  # type: ignore[arg-type]
    )
    assert custom_sweeper is not None
    assert custom_sweeper.max_concurrency == 5
    await custom_sweeper.stop()


def _fsb_service():
    from opensandbox_server.config import AppConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    return FastSandboxService(
        AppConfig(runtime=RuntimeConfig(type="kubernetes", execd_image="x"))
    )


class NoClearRegistry(FakeSlippingRegistry):
    """clear_tombstone raises (Redis hiccup confined to the clear path)."""

    async def clear_tombstone(self, sandbox_id: str):
        raise RedisError("read-only replica")


@pytest.mark.asyncio
async def test_activity_reappearance_clears_leftover_tombstone():
    """Missing-key period tombstoned, traffic recreated the key: the tombstone
    must not outlive the fresh observation (its age would fake idleness after
    a later eviction)."""
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    # Tombstone from an older missing-key window, aged >= X.
    await redis.set(unknown_tombstone_key(candidate.sandbox_id), NOW_MS - (X + 10) * 1000, ex=3600)
    # Fresh traffic recreated the activity key.
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - 1000)

    stats = await sweeper.sweep_once()

    assert unknown_tombstone_key(candidate.sandbox_id) not in redis.store
    assert executor.calls == []  # fresh activity: not idle
    assert stats.tombstoned == 0


@pytest.mark.asyncio
async def test_stale_activity_clears_tombstone_and_pauses():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = _sweeper([candidate], redis, executor)
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    await redis.set(unknown_tombstone_key(candidate.sandbox_id), NOW_MS - (X + 10) * 1000, ex=3600)
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000)

    stats = await sweeper.sweep_once()

    assert unknown_tombstone_key(candidate.sandbox_id) not in redis.store
    assert len(executor.calls) == 1
    assert stats.paused == 1


@pytest.mark.asyncio
async def test_tombstone_clear_failure_is_fail_safe():
    redis = FakeAsyncRedis()
    candidate = _candidate(policy=_policy())
    executor = FakeExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=FakeInventory([candidate]),
        activity=NoClearRegistry(redis, slip_at_read=False),  # type: ignore[arg-type]
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    await redis.set(unknown_tombstone_key(candidate.sandbox_id), NOW_MS - (X + 10) * 1000, ex=3600)
    await registry.record(candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000)

    stats = await sweeper.sweep_once()  # must not raise

    assert len(executor.calls) == 1  # value-based decision unaffected
    assert stats.paused == 1


def _ingress(route_mode: str) -> IngressConfig:
    address = "*.gw.example.com" if route_mode == "wildcard" else "gw.example.com"
    return IngressConfig(
        mode="gateway",
        gateway=GatewayConfig(
            address=address,
            route=GatewayRouteModeConfig(mode=route_mode),
        ),
        secure_access=SecureAccessConfig(
            active_key="a",
            keys=[SecureAccessKey(key_id="a", key="c2VjcmV0")],
        ),
    )


@pytest.mark.parametrize(
    ("route_mode", "expected"),
    [
        ("header", True),
        ("uri", True),
        # wildcard is a legal gateway mode but build_endpoint cannot route
        # probes there; the prober must stay unbuilt so declared-probe
        # candidates keep the pause-unavailable exemption.
        ("wildcard", False),
    ],
)
def test_prober_build_follows_gateway_route_mode(route_mode, expected):
    app_config = SimpleNamespace(ingress=_ingress(route_mode))
    prober = _build_activity_prober(app_config)  # type: ignore[arg-type]
    assert (prober is not None) is expected


@pytest.mark.parametrize("route_mode", ["header", "uri"])
def test_prober_build_signs_short_lived_f2_endpoint_per_probe(route_mode, monkeypatch):
    from opensandbox_server.services.constants import OPEN_SANDBOX_INGRESS_HEADER

    timestamps = iter([1_700_000_000, 1_700_000_120])
    monkeypatch.setattr(
        "opensandbox_server.integrations.idle_pause.sweeper.time.time",
        lambda: next(timestamps),
    )
    app_config = SimpleNamespace(ingress=_ingress(route_mode))
    prober = _build_activity_prober(app_config)  # type: ignore[arg-type]
    assert prober is not None

    ep1 = prober._endpoint_builder("tenant-a", "fsb-123", 8080)
    ep2 = prober._endpoint_builder("tenant-a", "fsb-123", 8080)

    if route_mode == "header":
        scope1 = (ep1.headers or {})[OPEN_SANDBOX_INGRESS_HEADER]
        scope2 = (ep2.headers or {})[OPEN_SANDBOX_INGRESS_HEADER]
    else:
        assert ep1.endpoint.startswith("gw.example.com/")
        assert ep2.endpoint.startswith("gw.example.com/")
        scope1 = ep1.endpoint.split("/", 1)[1]
        scope2 = ep2.endpoint.split("/", 1)[1]

    assert scope1.startswith("f2.")
    assert scope2.startswith("f2.")
    assert scope1 != scope2
    # f2.<ns>.<id>.<port>.<expires_b36>.<kid>.<mac>
    parts1 = scope1.split(".")
    parts2 = scope2.split(".")
    assert len(parts1) == 7 and len(parts2) == 7
    assert int(parts1[4], 36) == 1_700_000_060
    assert int(parts2[4], 36) == 1_700_000_180


@pytest.mark.parametrize(
    ("route_mode", "probe_gw", "expected_prefix"),
    [
        (
            "header",
            "opensandbox-ingress-gateway.opensandbox-system.svc.cluster.local:80",
            "http://opensandbox-ingress-gateway.opensandbox-system.svc.cluster.local:80/idle-probe",
        ),
        (
            "uri",
            "https://internal-gw.opensandbox-system.svc:8443",
            "https://internal-gw.opensandbox-system.svc:8443/f2.",
        ),
    ],
)
def test_prober_build_uses_probe_gateway_address_override_without_mutating_public_ingress(
    route_mode, probe_gw, expected_prefix
):
    from opensandbox_server.integrations.idle_pause.probe import _probe_target_url

    ingress = _ingress(route_mode)
    app_config = SimpleNamespace(
        ingress=ingress,
        automation=SimpleNamespace(
            idle_pause=SimpleNamespace(probe_gateway_address=probe_gw)
        ),
    )
    prober = _build_activity_prober(app_config)  # type: ignore[arg-type]
    assert prober is not None

    ep = prober._endpoint_builder("tenant-a", "fsb-123", 18099)
    target_url = _probe_target_url(ep, "/idle-probe")
    assert target_url.startswith(expected_prefix)
    if route_mode == "uri":
        assert target_url.endswith("/idle-probe")
    assert ingress.gateway is not None
    assert ingress.gateway.address == "gw.example.com"


@pytest.mark.asyncio
async def test_stop_leaves_injected_prober_open():
    class _OwnedTrackingProber(_StubProber):
        def __init__(self):
            super().__init__([(PROBE_OUTCOME_NOT_ACTIVE, None)])
            self.closed = False

        async def aclose(self) -> None:
            self.closed = True

    redis = FakeAsyncRedis()
    candidate = _probe_candidate()
    executor = FakeExecutor()
    await ActivityRegistry(redis, activity_ttl_seconds=1800).record(  # type: ignore[arg-type]
        candidate.sandbox_id, now_ms=NOW_MS - (X + 10) * 1000
    )
    prober = _OwnedTrackingProber()
    sweeper = _sweeper([candidate], redis, executor, prober=prober)

    await sweeper.sweep_once()
    await sweeper.stop()

    assert len(executor.calls) == 1
    assert prober.closed is False  # injected probers stay their caller's


@pytest.mark.asyncio
@pytest.mark.parametrize("concurrency", [16, 4])
async def test_simulation_multi_tenant_slow_probe_fairness_and_bounded_concurrency(
    concurrency: int,
):
    """
    Deterministic multi-tenant simulation:
    - Tenant A has 32 candidates whose ``activeProbe`` blocks on an ``asyncio.Event``.
    - Tenant B has 8 ready-to-pause ``activeProbe`` candidates.
    - Even when ``concurrency`` is smaller than Tenant A's backlog (e.g., 4 vs 32),
      Tenant B's 8 candidates are probed and paused promptly WITHOUT waiting for
      Tenant A's slow probes to unblock, and peak concurrent in-flight probes never
      exceeds ``concurrency``.
    """
    import asyncio

    probe_spec = ActivityProbe(port=8080, path="/active", timeout_seconds=2)
    policy = _policy(active_probe=probe_spec)
    expires_at = datetime.now(timezone.utc) + timedelta(hours=1)

    tenant_a_candidates = [
        SandboxCandidate(
            sandbox_id=f"fsb_a_{i}",
            namespace="tenant-a",
            uid=f"uid-a-{i}",
            generation=1,
            state="Running",
            expires_at=expires_at,
            policy=policy,
        )
        for i in range(32)
    ]
    tenant_b_candidates = [
        SandboxCandidate(
            sandbox_id=f"fsb_b_{i}",
            namespace="tenant-b",
            uid=f"uid-b-{i}",
            generation=1,
            state="Running",
            expires_at=expires_at,
            policy=policy,
        )
        for i in range(8)
    ]

    class _MultiTenantInventory:
        def snapshot(self, namespace: str) -> list[SandboxCandidate]:
            if namespace == "tenant-a":
                return list(tenant_a_candidates)
            if namespace == "tenant-b":
                return list(tenant_b_candidates)
            return []

    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    for c in tenant_a_candidates + tenant_b_candidates:
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 30) * 1000)

    release_tenant_a = asyncio.Event()
    tenant_b_all_paused = asyncio.Event()

    class _GatedExecutor(FakeExecutor):
        def pause(self, candidate: SandboxCandidate) -> PauseOutcome:
            res = super().pause(candidate)
            if sum(1 for c in self.calls if c.namespace == "tenant-b") == 8:
                tenant_b_all_paused.set()
            return res

    class _MultiTenantProber:
        def __init__(self) -> None:
            self.in_flight = 0
            self.peak_in_flight = 0

        async def probe(self, candidate: SandboxCandidate):
            from opensandbox_server.integrations.idle_pause.probe import ProbeVerdict

            self.in_flight += 1
            self.peak_in_flight = max(self.peak_in_flight, self.in_flight)
            try:
                if candidate.namespace == "tenant-a":
                    await release_tenant_a.wait()
                else:
                    await asyncio.sleep(0)
                return ProbeVerdict(PROBE_OUTCOME_NOT_ACTIVE)
            finally:
                self.in_flight -= 1

        async def aclose(self) -> None:
            pass

    executor = _GatedExecutor()
    prober = _MultiTenantProber()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["tenant-a", "tenant-b"],
        inventory=_MultiTenantInventory(),
        activity=registry,
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
        prober=prober,  # type: ignore[arg-type]
        max_concurrency=concurrency,
    )

    sweep_task = asyncio.create_task(sweeper.sweep_once())
    try:
        # All 8 of Tenant B's candidates finish BEFORE Tenant A's slow probes unblock!
        await asyncio.wait_for(tenant_b_all_paused.wait(), timeout=2.0)
        assert [c.namespace for c in executor.calls] == ["tenant-b"] * 8
        assert prober.peak_in_flight <= concurrency

        # Now unblock Tenant A -> remaining 32 candidates complete cleanly
        release_tenant_a.set()
        stats = await asyncio.wait_for(sweep_task, timeout=2.0)
    finally:
        release_tenant_a.set()
        if not sweep_task.done():
            sweep_task.cancel()
        await sweeper.stop()

    assert stats.paused == 40
    assert len(executor.calls) == 40
    assert prober.peak_in_flight <= concurrency


@pytest.mark.asyncio
async def test_chunked_mget_partial_failure_skips_affected_namespace_fail_safe():
    """
    If any MGET chunk in a large namespace fails (e.g., 2nd chunk of 1,200 candidates),
    the sweeper skips pausing ALL candidates in that namespace (fail-safe: never pauses
    on partial Redis state) while healthy namespaces still proceed.
    """
    expires_at = datetime.now(timezone.utc) + timedelta(hours=1)
    policy = _policy()

    ns_large = [
        SandboxCandidate(
            sandbox_id=f"fsb_large_{i}",
            namespace="ns-large",
            uid=f"uid-l-{i}",
            generation=1,
            state="Running",
            expires_at=expires_at,
            policy=policy,
        )
        for i in range(1200)
    ]
    ns_healthy = [
        SandboxCandidate(
            sandbox_id=f"fsb_ok_{i}",
            namespace="ns-ok",
            uid=f"uid-ok-{i}",
            generation=1,
            state="Running",
            expires_at=expires_at,
            policy=policy,
        )
        for i in range(3)
    ]

    class _TwoNsInventory:
        def snapshot(self, namespace: str) -> list[SandboxCandidate]:
            if namespace == "ns-large":
                return list(ns_large)
            return list(ns_healthy)

    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    for c in ns_large + ns_healthy:
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)

    # Fail on the 2nd MGET call (middle of ns-large's 3 chunks); 3rd MGET (ns-ok) succeeds!
    redis.fail_on_mget_call = 2
    executor = FakeExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns-large", "ns-ok"],
        inventory=_TwoNsInventory(),
        activity=registry,
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
    )

    stats = await sweeper.sweep_once()

    assert [len(b) for b in redis.mget_batches] == [1000, 1000, 6]
    # Zero pauses in ns-large despite chunk 1 succeeding; all 3 in ns-ok paused!
    assert {c.namespace for c in executor.calls} == {"ns-ok"}
    assert stats.paused == 3


def test_sweeper_rejects_invalid_max_concurrency():
    redis = FakeAsyncRedis()
    for invalid in (0, -1, True, False):
        with pytest.raises(ValueError, match="max_concurrency"):
            IdlePauseSweeper(
                namespace_resolver=lambda: ["ns"],
                inventory=FakeInventory([]),
                activity=ActivityRegistry(redis, activity_ttl_seconds=1800),  # type: ignore[arg-type]
                locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
                executor=FakeExecutor(),  # type: ignore[arg-type]
                max_concurrency=invalid,
            )


@pytest.mark.asyncio
async def test_worker_fault_isolation_and_cancellation_cleanup():
    import asyncio

    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    c_boom = _candidate("fsb_boom", policy=_policy())
    c_ok = _candidate("fsb_ok", policy=_policy())
    for c in (c_boom, c_ok):
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)

    class _ExplodingExecutor(FakeExecutor):
        def pause(self, candidate: SandboxCandidate) -> PauseOutcome:
            if candidate.sandbox_id == "fsb_boom":
                raise RuntimeError("unexpected bug")
            return super().pause(candidate)

    executor = _ExplodingExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=FakeInventory([c_boom, c_ok]),
        activity=registry,
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        clock=lambda: NOW_MS,
        max_concurrency=2,
    )
    stats = await sweeper.sweep_once()
    assert stats.failed == 1
    assert stats.paused == 1

    # Cancellation while multiple workers are in-flight cleans up all child tasks
    probe_spec = ActivityProbe(port=8080, path="/active", timeout_seconds=2)
    blocked_candidates = [
        _candidate(f"fsb_cancel_{i}", policy=_policy(active_probe=probe_spec))
        for i in range(4)
    ]
    for c in blocked_candidates:
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)

    started = asyncio.Event()
    never = asyncio.Event()

    class _BlockingProber:
        def __init__(self) -> None:
            self.active_tasks = 0

        async def probe(self, candidate: SandboxCandidate):
            self.active_tasks += 1
            if self.active_tasks >= 2:
                started.set()
            try:
                await never.wait()
            finally:
                self.active_tasks -= 1

        async def aclose(self) -> None:
            pass

    blocking_prober = _BlockingProber()
    cancel_sweeper = _sweeper(
        blocked_candidates, redis, FakeExecutor(), prober=blocking_prober
    )
    task = asyncio.create_task(cancel_sweeper.sweep_once())
    await asyncio.wait_for(started.wait(), timeout=2.0)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert blocking_prober.active_tasks == 0


@pytest.mark.asyncio
async def test_pause_runs_on_dedicated_bounded_executor_and_preserves_contextvars():
    """
    When all ``sweep_concurrency`` pause workers are blocked inside slow sync
    ``PauseSandbox`` RPCs, ``asyncio.to_thread`` callers on the shared default
    executor still execute immediately on non-``idle-pause`` threads, and
    ``contextvars`` propagate cleanly to the dedicated pause pool.
    """
    import asyncio
    import contextvars
    import threading

    trace_marker: contextvars.ContextVar[str] = contextvars.ContextVar(
        "test_idle_pause_ctx_marker", default="unset"
    )
    concurrency = 4
    candidates = [_candidate(f"fsb_iso_{i}", policy=_policy()) for i in range(6)]
    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    for c in candidates:
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 30) * 1000)

    loop = asyncio.get_running_loop()
    all_workers_saturated = asyncio.Event()
    release_pauses = threading.Event()

    class _BlockingPauseExecutor:
        def __init__(self) -> None:
            self._lock = threading.Lock()
            self.in_flight = 0
            self.peak_in_flight = 0
            self.thread_names: list[str] = []
            self.seen_ctx_values: list[str] = []
            self.calls: list[SandboxCandidate] = []

        def pause(self, candidate: SandboxCandidate) -> PauseOutcome:
            tname = threading.current_thread().name
            ctx_val = trace_marker.get()
            with self._lock:
                self.in_flight += 1
                self.peak_in_flight = max(self.peak_in_flight, self.in_flight)
                self.thread_names.append(tname)
                self.seen_ctx_values.append(ctx_val)
                self.calls.append(candidate)
                if self.in_flight == concurrency:
                    loop.call_soon_threadsafe(all_workers_saturated.set)
            try:
                assert release_pauses.wait(timeout=5.0)
                return PauseOutcome.ACCEPTED
            finally:
                with self._lock:
                    self.in_flight -= 1

    executor = _BlockingPauseExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=FakeInventory(candidates),
        activity=registry,
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=15,
        clock=lambda: NOW_MS,
        max_concurrency=concurrency,
    )

    token = trace_marker.set("ctx-propagated-ok")
    try:
        sweep_task = asyncio.create_task(sweeper.sweep_once())
    finally:
        trace_marker.reset(token)

    try:
        await asyncio.wait_for(all_workers_saturated.wait(), timeout=2.0)

        # Shared default executor remains completely responsive while all
        # dedicated idle-pause threads are blocked.
        default_pool_threads = await asyncio.wait_for(
            asyncio.gather(
                *(
                    asyncio.to_thread(lambda: threading.current_thread().name)
                    for _ in range(8)
                )
            ),
            timeout=1.0,
        )
        assert all(not name.startswith("idle-pause") for name in default_pool_threads)

        release_pauses.set()
        stats = await asyncio.wait_for(sweep_task, timeout=2.0)
    finally:
        release_pauses.set()
        if not sweep_task.done():
            sweep_task.cancel()
        await sweeper.stop()

    assert stats.paused == 6
    assert len(executor.calls) == 6
    assert executor.peak_in_flight == concurrency
    assert all(name.startswith("idle-pause") for name in executor.thread_names)
    assert executor.seen_ctx_values == ["ctx-propagated-ok"] * 6


@pytest.mark.asyncio
async def test_pause_pool_lifecycle_lazy_shutdown_and_restart():
    import asyncio

    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    active_candidate = _candidate("fsb_active", policy=_policy())
    await registry.record(active_candidate.sandbox_id, now_ms=NOW_MS - 1000)

    inventory_items: list[SandboxCandidate] = [active_candidate]

    class _MutableInventory:
        def snapshot(self, namespace: str) -> list[SandboxCandidate]:
            return list(inventory_items)

    paused_event = asyncio.Event()
    loop = asyncio.get_running_loop()

    class _SignalingExecutor(FakeExecutor):
        def pause(self, candidate: SandboxCandidate) -> PauseOutcome:
            res = super().pause(candidate)
            loop.call_soon_threadsafe(paused_event.set)
            return res

    executor = _SignalingExecutor()
    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=_MutableInventory(),
        activity=registry,
        locks=PauseLockManager(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=executor,  # type: ignore[arg-type]
        sweep_interval_seconds=60,
        clock=lambda: NOW_MS,
        max_concurrency=3,
    )

    assert sweeper._pause_pool is None

    # Sweep with no pause issued keeps the dedicated pool unallocated.
    await sweeper.sweep_once()
    assert sweeper._pause_pool is None

    # First idle pause lazily creates the bounded pool; stop() shuts it down.
    idle_first = _candidate("fsb_idle_1", policy=_policy())
    await registry.record(idle_first.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)
    inventory_items[:] = [idle_first]

    await sweeper.sweep_once()
    first_pool = sweeper._pause_pool
    assert first_pool is not None
    assert first_pool._max_workers == 3
    assert first_pool._shutdown is False

    await sweeper.stop()
    assert sweeper._pause_pool is None
    assert first_pool._shutdown is True

    # Restarting after stop() allocates a fresh pool cleanly.
    paused_event.clear()
    idle_second = _candidate("fsb_idle_2", policy=_policy())
    await registry.record(idle_second.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)
    inventory_items[:] = [idle_second]

    sweeper.start()
    await asyncio.wait_for(paused_event.wait(), timeout=2.0)
    second_pool = sweeper._pause_pool
    assert second_pool is not None
    assert second_pool is not first_pool
    await sweeper.stop()
    assert sweeper._pause_pool is None
    assert second_pool._shutdown is True
    assert [c.sandbox_id for c in executor.calls] == ["fsb_idle_1", "fsb_idle_2"]


@pytest.mark.asyncio
async def test_stop_shuts_down_pause_pool_even_when_stop_is_cancelled():
    import asyncio

    redis = FakeAsyncRedis()
    registry = ActivityRegistry(redis, activity_ttl_seconds=1800)  # type: ignore[arg-type]
    idle_first = _candidate("fsb_stop_cancel_1", policy=_policy())
    probe_spec = ActivityProbe(port=8080, path="/active", timeout_seconds=2)
    slow_release_candidate = _candidate(
        "fsb_stop_cancel_2", policy=_policy(active_probe=probe_spec)
    )
    for c in (idle_first, slow_release_candidate):
        await registry.record(c.sandbox_id, now_ms=NOW_MS - (X + 20) * 1000)

    inventory_items: list[SandboxCandidate] = [idle_first]

    class _MutableInventory:
        def snapshot(self, namespace: str) -> list[SandboxCandidate]:
            return list(inventory_items)

    probe_entered = asyncio.Event()
    release_entered = asyncio.Event()
    unblock_release = asyncio.Event()

    class _HangingReleaseLocks(PauseLockManager):
        async def release(self, sandbox_id: str, owner: str) -> None:
            if sandbox_id == slow_release_candidate.sandbox_id:
                release_entered.set()
                await unblock_release.wait()
            await super().release(sandbox_id, owner)

    class _BlockingProber:
        async def probe(self, candidate: SandboxCandidate):
            probe_entered.set()
            await asyncio.Event().wait()

        async def aclose(self) -> None:
            pass

    sweeper = IdlePauseSweeper(
        namespace_resolver=lambda: ["ns"],
        inventory=_MutableInventory(),
        activity=registry,
        locks=_HangingReleaseLocks(redis, lock_ttl_seconds=30),  # type: ignore[arg-type]
        executor=FakeExecutor(),  # type: ignore[arg-type]
        sweep_interval_seconds=60,
        clock=lambda: NOW_MS,
        prober=_BlockingProber(),  # type: ignore[arg-type]
        max_concurrency=2,
    )

    # Allocate the dedicated pause pool on an initial pass.
    await sweeper.sweep_once()
    pool = sweeper._pause_pool
    assert pool is not None
    assert pool._shutdown is False

    # Start background loop so _task hangs inside lock release when cancelled.
    inventory_items[:] = [slow_release_candidate]
    sweeper.start()
    await asyncio.wait_for(probe_entered.wait(), timeout=2.0)

    stop_task = asyncio.create_task(sweeper.stop())
    await asyncio.wait_for(release_entered.wait(), timeout=2.0)
    stop_task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await stop_task

    assert sweeper._pause_pool is None
    assert pool._shutdown is True

    unblock_release.set()
    await sweeper.stop()
