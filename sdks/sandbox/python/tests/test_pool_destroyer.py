#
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
#
"""Regression tests for the OSEP-0005 unclaimed-sandbox cleanup hook (sandbox_destroyer)."""

from __future__ import annotations

import asyncio
import gc
import logging
import threading
import time
import weakref
from collections.abc import Awaitable, Callable
from concurrent.futures import Future
from datetime import timedelta
from typing import Any

import pytest

import opensandbox
from opensandbox import pool as pool_mod
from opensandbox._pool_destroyer import _INFLIGHT_ASYNC_DESTROYER_TASKS
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    PoolDestroyedException,
    PoolDestroyIncompleteException,
    PoolNotRunningException,
    PoolStateStoreUnavailableException,
    SandboxApiException,
    SandboxReadyTimeoutException,
)
from opensandbox.models.sandboxes import SandboxCreateResponse, SandboxEndpoint
from opensandbox.pool import (
    AcquirePolicy,
    AsyncPooledSandboxDestroyer,
    InMemoryAsyncPoolStateStore,
    InMemoryPoolStateStore,
    PoolCreationSpec,
    PoolDestroyOptions,
    PoolDestroyState,
    PooledSandboxCreateContext,
    PooledSandboxDestroyContext,
    PooledSandboxDestroyer,
    PooledSandboxDestroyReason,
    PooledSandboxKillOutcome,
    PoolLifecycleState,
    PoolState,
    SandboxPoolAsync,
    SandboxPoolManagerAsync,
    SandboxPoolManagerSync,
    SandboxPoolSync,
)
from opensandbox.sandbox import Sandbox
from opensandbox.sync.sandbox import SandboxSync


def _wait_until(predicate: Callable[[], bool], timeout: float = 3.0) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.01)
    raise AssertionError("Condition did not become true before timeout")


async def _async_wait_until(
    predicate: Callable[[], bool | Awaitable[bool]], timeout: float = 3.0
) -> None:
    deadline = asyncio.get_running_loop().time() + timeout
    while asyncio.get_running_loop().time() < deadline:
        result = predicate()
        if isinstance(result, bool):
            if result:
                return
        elif await result:
            return
        await asyncio.sleep(0.01)
    raise AssertionError("Async condition did not become true before timeout")


def _assert_order(events: list[str], *sequence: str) -> None:
    index = -1
    for item in sequence:
        try:
            pos = events.index(item, index + 1)
        except ValueError as exc:
            raise AssertionError(f"Missing {item!r} after index {index} in {events}") from exc
        index = pos


def _seed_sync(
    store: InMemoryPoolStateStore, pool_name: str, ttl_seconds: float, *sandbox_ids: str
) -> None:
    store.set_idle_entry_ttl(pool_name, timedelta(seconds=ttl_seconds))
    for sandbox_id in sandbox_ids:
        store.put_idle(pool_name, sandbox_id)


async def _seed_async(
    store: InMemoryAsyncPoolStateStore,
    pool_name: str,
    ttl_seconds: float,
    *sandbox_ids: str,
) -> None:
    await store.set_idle_entry_ttl(pool_name, timedelta(seconds=ttl_seconds))
    for sandbox_id in sandbox_ids:
        await store.put_idle(pool_name, sandbox_id)


class _FakeSyncSandbox:
    def __init__(
        self,
        sandbox_id: str,
        *,
        events: list[str],
        healthy: bool = True,
        renew_error: Exception | None = None,
        kill_error: Exception | None = None,
    ) -> None:
        self.id = sandbox_id
        self._events = events
        self._healthy = healthy
        self._renew_error = renew_error
        self._kill_error = kill_error
        self.closed = False

    def is_healthy(self) -> bool:
        return self._healthy

    def renew(self, _timeout: timedelta) -> None:
        if self._renew_error is not None:
            raise self._renew_error

    def kill(self) -> None:
        self._events.append(f"kill:{self.id}")
        if self._kill_error is not None:
            raise self._kill_error

    def close(self) -> None:
        self.closed = True
        self._events.append(f"close:{self.id}")


class _FakeSyncManager:
    def __init__(
        self,
        *,
        events: list[str],
        kill_errors: dict[str, Exception] | None = None,
    ) -> None:
        self._events = events
        self._kill_errors = kill_errors or {}
        self.killed: list[str] = []
        self.closed = False

    def kill_sandbox(self, sandbox_id: str) -> None:
        self.killed.append(sandbox_id)
        self._events.append(f"kill:{sandbox_id}")
        if sandbox_id in self._kill_errors:
            raise self._kill_errors[sandbox_id]

    def close(self) -> None:
        self.closed = True


class _FakeAsyncSandbox:
    def __init__(
        self,
        sandbox_id: str,
        *,
        events: list[str],
        healthy: bool = True,
        renew_error: Exception | None = None,
        kill_error: Exception | None = None,
    ) -> None:
        self.id = sandbox_id
        self._events = events
        self._healthy = healthy
        self._renew_error = renew_error
        self._kill_error = kill_error
        self.closed = False

    async def is_healthy(self) -> bool:
        return self._healthy

    async def renew(self, _timeout: timedelta) -> None:
        if self._renew_error is not None:
            raise self._renew_error

    async def kill(self) -> None:
        self._events.append(f"kill:{self.id}")
        if self._kill_error is not None:
            raise self._kill_error

    async def close(self) -> None:
        self.closed = True
        self._events.append(f"close:{self.id}")


class _FakeAsyncManager:
    def __init__(
        self,
        *,
        events: list[str],
        kill_errors: dict[str, Exception] | None = None,
        hang_ids: set[str] | None = None,
    ) -> None:
        self._events = events
        self._kill_errors = kill_errors or {}
        self._hang_ids = hang_ids or set()
        self.killed: list[str] = []
        self.closed = False

    async def kill_sandbox(self, sandbox_id: str) -> None:
        if sandbox_id in self._hang_ids:
            await asyncio.Future()
        self.killed.append(sandbox_id)
        self._events.append(f"kill:{sandbox_id}")
        if sandbox_id in self._kill_errors:
            raise self._kill_errors[sandbox_id]

    async def close(self) -> None:
        self.closed = True


async def _return_async(value: Any) -> Any:
    return value


def test_public_exports_expose_pool_destroyer_types() -> None:
    expected_names = (
        "PooledSandboxDestroyReason",
        "PooledSandboxKillOutcome",
        "PooledSandboxDestroyContext",
        "PooledSandboxDestroyer",
        "AsyncPooledSandboxDestroyer",
    )
    for name in expected_names:
        assert name in opensandbox.__all__
        assert name in pool_mod.__all__
        assert hasattr(opensandbox, name)
        assert hasattr(pool_mod, name)

    assert [reason.value for reason in PooledSandboxDestroyReason] == [
        "RECONCILE_EXPIRED",
        "RECONCILE_EXCESS",
        "ACQUIRE_STALE",
        "ACQUIRE_UNHEALTHY",
        "ACQUIRE_ROLLBACK",
        "WARMUP_ROLLBACK",
        "RELEASE_ALL_IDLE",
        "POOL_DESTROY",
    ]
    assert [outcome.value for outcome in PooledSandboxKillOutcome] == [
        "KILLED",
        "NOT_FOUND",
        "FAILED",
    ]
    assert PooledSandboxDestroyer is not None
    assert AsyncPooledSandboxDestroyer is not None


def test_sync_pool_reconcile_acquire_release_and_destroy_reasons_and_ordering() -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []
    lock = threading.Lock()

    def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            events.append(f"destroyer:{ctx.sandbox_id}")
            calls.append(ctx)

    # 1) RECONCILE_EXPIRED + RECONCILE_EXCESS (ID-only, kill before destroyer)
    rec_store = InMemoryPoolStateStore()
    rec_manager = _FakeSyncManager(events=events)
    rec_pool = SandboxPoolSync(
        pool_name="rec-sync",
        owner_id="owner-sync",
        max_idle=1,
        idle_timeout=timedelta(seconds=600),
        acquire_min_remaining_ttl=timedelta(seconds=60),
        state_store=rec_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: rec_manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=destroyer,
    )
    _seed_sync(rec_store, "rec-sync", 30, "exp-1")
    _seed_sync(rec_store, "rec-sync", 600, "exc-1", "keep-1")
    rec_pool.start()
    try:
        _wait_until(lambda: len(calls) == 2)
    finally:
        rec_pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c for c in calls}
    assert by_id["exp-1"] == PooledSandboxDestroyContext(
        pool_name="rec-sync",
        owner_id="owner-sync",
        sandbox_id="exp-1",
        reason=PooledSandboxDestroyReason.RECONCILE_EXPIRED,
        kill_outcome=PooledSandboxKillOutcome.KILLED,
        sandbox=None,
    )
    assert by_id["exc-1"] == PooledSandboxDestroyContext(
        pool_name="rec-sync",
        owner_id="owner-sync",
        sandbox_id="exc-1",
        reason=PooledSandboxDestroyReason.RECONCILE_EXCESS,
        kill_outcome=PooledSandboxKillOutcome.KILLED,
        sandbox=None,
    )
    _assert_order(events, "kill:exp-1", "destroyer:exp-1")
    _assert_order(events, "kill:exc-1", "destroyer:exc-1")

    # 2) ACQUIRE_STALE + ACQUIRE_UNHEALTHY (including auth error) + acquired excluded
    events.clear()
    calls.clear()
    acq_store = InMemoryPoolStateStore()
    acq_manager = _FakeSyncManager(events=events)

    class _SyncFactory:
        @staticmethod
        def connect(sandbox_id: str, **_kwargs: Any) -> _FakeSyncSandbox:
            if sandbox_id == "bad-conn":
                raise RuntimeError("connect failed")
            if sandbox_id == "bad-auth":
                raise SandboxApiException(message="unauthorized", status_code=401)
            return _FakeSyncSandbox(sandbox_id, events=events)

    acq_pool = SandboxPoolSync(
        pool_name="acq-sync",
        owner_id="owner-sync",
        max_idle=0,
        idle_timeout=timedelta(seconds=600),
        acquire_min_remaining_ttl=timedelta(seconds=60),
        max_acquire_retries=3,
        state_store=acq_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: acq_manager,  # type: ignore[arg-type,return-value]
        sandbox_factory=_SyncFactory,  # type: ignore[arg-type]
        sandbox_destroyer=destroyer,
    )
    acq_pool.start()
    try:
        _seed_sync(acq_store, "acq-sync", 30, "stale-1")
        _seed_sync(acq_store, "acq-sync", 600, "bad-conn", "good-1")
        sbx = acq_pool.acquire(policy=AcquirePolicy.RETRY_NEXT_IDLE)
        assert sbx.id == "good-1"
        sbx.close()
        _wait_until(lambda: len(calls) == 2)

        _seed_sync(acq_store, "acq-sync", 30, "stale-auth")
        _seed_sync(acq_store, "acq-sync", 600, "bad-auth")
        with pytest.raises(SandboxApiException):
            acq_pool.acquire(policy=AcquirePolicy.RETRY_NEXT_IDLE)
        _wait_until(lambda: len(calls) == 4)
    finally:
        acq_pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c for c in calls}
    assert by_id["stale-1"].reason is PooledSandboxDestroyReason.ACQUIRE_STALE
    assert by_id["stale-1"].sandbox is None
    assert by_id["bad-conn"].reason is PooledSandboxDestroyReason.ACQUIRE_UNHEALTHY
    assert by_id["bad-conn"].sandbox is None
    assert by_id["stale-auth"].reason is PooledSandboxDestroyReason.ACQUIRE_STALE
    assert by_id["bad-auth"].reason is PooledSandboxDestroyReason.ACQUIRE_UNHEALTHY
    assert "good-1" not in by_id
    for sid in ("stale-1", "bad-conn", "stale-auth", "bad-auth"):
        _assert_order(events, f"kill:{sid}", f"destroyer:{sid}")

    # 3) RELEASE_ALL_IDLE (serial + parallel) + POOL_DESTROY
    events.clear()
    calls.clear()
    dr_store = InMemoryPoolStateStore()
    dr_manager = _FakeSyncManager(events=events)
    dr_pool = SandboxPoolSync(
        pool_name="dr-sync",
        owner_id="owner-sync",
        max_idle=0,
        state_store=dr_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: dr_manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=destroyer,
    )
    dr_pool.start()
    try:
        _seed_sync(dr_store, "dr-sync", 600, "rel-1")
        assert dr_pool.release_all_idle() == 1
        _seed_sync(dr_store, "dr-sync", 600, "rel-2", "rel-3")
        assert dr_pool.release_all_idle_parallel(max_workers=2) == 2
        _wait_until(lambda: len(calls) == 3)
    finally:
        dr_pool.shutdown(graceful=False)

    assert {c.sandbox_id for c in calls} == {"rel-1", "rel-2", "rel-3"}
    assert all(
        c.reason is PooledSandboxDestroyReason.RELEASE_ALL_IDLE and c.sandbox is None
        for c in calls
    )

    _seed_sync(dr_store, "mgr-sync", 600, "d-1", "d-2")
    pool_manager = SandboxPoolManagerSync(
        state_store=dr_store,
        owner_id="mgr-owner",
        sandbox_manager_factory=lambda _cfg: dr_manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=destroyer,
    )
    res = pool_manager.destroy("mgr-sync")
    assert res.state is PoolDestroyState.DESTROYED
    assert res.killed_idle_count == 2
    _wait_until(lambda: len(calls) == 5)
    mgr_calls = {c.sandbox_id: c for c in calls[3:]}
    for sid in ("d-1", "d-2"):
        assert mgr_calls[sid] == PooledSandboxDestroyContext(
            pool_name="mgr-sync",
            owner_id="mgr-owner",
            sandbox_id=sid,
            reason=PooledSandboxDestroyReason.POOL_DESTROY,
            kill_outcome=PooledSandboxKillOutcome.KILLED,
            sandbox=None,
        )
        _assert_order(events, f"kill:{sid}", f"destroyer:{sid}")


def test_sync_pool_acquire_and_warmup_rollbacks_attach_local_handle_once() -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []
    lock = threading.Lock()

    def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            events.append(f"destroyer:{ctx.sandbox_id}")
            calls.append(ctx)

    # ACQUIRE_ROLLBACK: idle renew failure, idle namespace destroyed, direct-create renew failure, retired run
    created: list[_FakeSyncSandbox] = []
    store = InMemoryPoolStateStore()
    manager = _FakeSyncManager(events=events)
    connect_sandboxes: dict[str, _FakeSyncSandbox] = {}

    class _SyncFactory:
        @staticmethod
        def connect(sandbox_id: str, **_kwargs: Any) -> _FakeSyncSandbox:
            sbx = _FakeSyncSandbox(
                sandbox_id,
                events=events,
                renew_error=(
                    RuntimeError("renew failed") if sandbox_id == "rb-renew" else None
                ),
            )
            connect_sandboxes[sandbox_id] = sbx
            return sbx

    def creator(_ctx: PooledSandboxCreateContext) -> Any:
        sid = f"dc-{len(created) + 1}"
        sbx = _FakeSyncSandbox(
            sid,
            events=events,
            renew_error=RuntimeError("dc renew failed") if sid == "dc-1" else None,
        )
        created.append(sbx)
        return sbx

    pool = SandboxPoolSync(
        pool_name="rb-sync",
        owner_id="owner-rb",
        max_idle=0,
        state_store=store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: manager,  # type: ignore[arg-type,return-value]
        sandbox_factory=_SyncFactory,  # type: ignore[arg-type]
        sandbox_creator=creator,
        sandbox_destroyer=destroyer,
    )
    pool.start()
    try:
        store.put_idle("rb-sync", "rb-renew")
        with pytest.raises(RuntimeError, match="renew failed"):
            pool.acquire(
                sandbox_timeout=timedelta(seconds=60),
                policy=AcquirePolicy.FAIL_FAST,
            )
        with pytest.raises(RuntimeError, match="dc renew failed"):
            pool.acquire(
                sandbox_timeout=timedelta(seconds=60),
                policy=AcquirePolicy.DIRECT_CREATE,
            )

        # Idle connect succeeds, then namespace becomes DESTROYING before handoff
        store.put_idle("rb-sync", "rb-fenced")
        orig_get_destroy = store.get_destroy_state
        destroy_checks = 0

        def fence_on_post_check(pool_name: str) -> PoolDestroyState:
            nonlocal destroy_checks
            destroy_checks += 1
            if destroy_checks >= 2:
                return PoolDestroyState.DESTROYING
            return orig_get_destroy(pool_name)

        store.get_destroy_state = fence_on_post_check  # type: ignore[method-assign]
        with pytest.raises(PoolDestroyedException):
            pool.acquire(policy=AcquirePolicy.FAIL_FAST)
        store.get_destroy_state = orig_get_destroy  # type: ignore[method-assign]

        _wait_until(lambda: len(calls) == 3)
    finally:
        pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c for c in calls}
    assert by_id["rb-renew"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["rb-renew"].sandbox is connect_sandboxes["rb-renew"]
    assert connect_sandboxes["rb-renew"].closed
    assert by_id["dc-1"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["dc-1"].sandbox is created[0]
    assert created[0].closed
    assert by_id["rb-fenced"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["rb-fenced"].sandbox is connect_sandboxes["rb-fenced"]
    assert events.count("kill:rb-fenced") == 1
    assert [c.sandbox_id for c in calls].count("rb-fenced") == 1

    # WARMUP_ROLLBACK: preparer failure, leadership lost, namespace destroyed (single kill!), late cancelled create
    events.clear()
    calls.clear()
    wb_created: list[_FakeSyncSandbox] = []
    wb_store = InMemoryPoolStateStore()

    def wb_creator(_ctx: PooledSandboxCreateContext) -> Any:
        sid = f"warm-{len(wb_created) + 1}"
        sbx = _FakeSyncSandbox(sid, events=events, healthy=(sid != "warm-1"))
        wb_created.append(sbx)
        return sbx

    def preparer(sbx: Any) -> None:
        if sbx.id == "warm-2":
            raise RuntimeError("prep boom")

    wb_pool = SandboxPoolSync(
        pool_name="wb-sync",
        owner_id="owner-wb",
        max_idle=3,
        warmup_create_qps=3,
        warmup_ready_timeout=timedelta(milliseconds=30),
        warmup_health_check_polling_interval=timedelta(milliseconds=5),
        warmup_sandbox_preparer=preparer,
        state_store=wb_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=events),  # type: ignore[arg-type,return-value]
        sandbox_creator=wb_creator,
        sandbox_destroyer=destroyer,
    )
    wb_pool.start()
    try:
        _wait_until(
            lambda: len(calls) >= 2 and wb_pool.snapshot().idle_count >= 1,
            timeout=5.0,
        )
    finally:
        wb_pool.shutdown(graceful=False)

    wb_by_id = {c.sandbox_id: c for c in calls}
    assert wb_by_id["warm-1"].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
    assert wb_by_id["warm-1"].sandbox is wb_created[0]
    assert wb_by_id["warm-2"].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
    assert wb_by_id["warm-2"].sandbox is wb_created[1]
    assert "warm-3" not in wb_by_id
    for sid in ("warm-1", "warm-2"):
        _assert_order(events, f"kill:{sid}", f"destroyer:{sid}")

    # Late cancelled warmup create callback notifies WARMUP_ROLLBACK with local handle
    late_events: list[str] = []
    late_calls: list[PooledSandboxDestroyContext] = []
    late_manager = _FakeSyncManager(events=late_events)
    late_pool = SandboxPoolSync(
        pool_name="late-sync",
        owner_id="owner-late",
        max_idle=0,
        state_store=InMemoryPoolStateStore(),
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: late_manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=lambda ctx: (
            late_events.append(f"destroyer:{ctx.sandbox_id}"),
            late_calls.append(ctx),
        )
        and None,
    )
    late_sbx = _FakeSyncSandbox("late-1", events=late_events)
    fut: Future[Any] = Future()
    fut.set_result(late_sbx)
    late_pool._cleanup_cancelled_warmup_create(fut)
    _wait_until(lambda: len(late_calls) == 1)
    assert late_calls[0] == PooledSandboxDestroyContext(
        pool_name="late-sync",
        owner_id="owner-late",
        sandbox_id="late-1",
        reason=PooledSandboxDestroyReason.WARMUP_ROLLBACK,
        kill_outcome=PooledSandboxKillOutcome.KILLED,
        sandbox=late_sbx,  # type: ignore[arg-type]
    )
    assert late_sbx.closed
    _assert_order(late_events, "kill:late-1", "destroyer:late-1")


def test_sync_pool_warmup_namespace_destroyed_notifies_once() -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []
    store = InMemoryPoolStateStore()
    orig_get_destroy = store.get_destroy_state
    created: list[_FakeSyncSandbox] = []

    def creator(_ctx: PooledSandboxCreateContext) -> Any:
        sbx = _FakeSyncSandbox("warm-fenced", events=events)
        created.append(sbx)
        return sbx

    renew_called = False

    def preparer(_sbx: Any) -> None:
        nonlocal renew_called
        renew_called = True

    def gated_destroy_state(pool_name: str) -> PoolDestroyState:
        if renew_called:
            return PoolDestroyState.DESTROYING
        return orig_get_destroy(pool_name)

    store.get_destroy_state = gated_destroy_state  # type: ignore[method-assign]
    pool = SandboxPoolSync(
        pool_name="wf-sync",
        owner_id="owner-wf",
        max_idle=1,
        warmup_skip_health_check=True,
        warmup_sandbox_preparer=preparer,
        state_store=store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=events),  # type: ignore[arg-type,return-value]
        sandbox_creator=creator,
        sandbox_destroyer=lambda ctx: calls.append(ctx),
    )
    pool.start()
    try:
        _wait_until(lambda: len(calls) >= 1 and bool(created) and created[0].closed)
    finally:
        pool.shutdown(graceful=False)

    assert events.count("kill:warm-fenced") == 1
    assert len(calls) == 1
    assert calls[0].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
    assert calls[0].sandbox is created[0]


def test_sync_kill_outcome_classification_and_manager_init_failure() -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []
    lock = threading.Lock()

    def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            events.append(f"destroyer:{ctx.sandbox_id}")
            calls.append(ctx)

    err_404 = SandboxApiException(message="not found", status_code=404)
    err_503 = SandboxApiException(message="unavailable", status_code=503)
    err_net = RuntimeError("network down")
    kill_errors = {
        "id-404": err_404,
        "id-503": err_503,
        "id-net": err_net,
        "m-404": err_404,
        "m-503": err_503,
        "m-net": err_net,
    }

    store = InMemoryPoolStateStore()
    manager = _FakeSyncManager(events=events, kill_errors=kill_errors)
    pool = SandboxPoolSync(
        pool_name="ko-sync",
        owner_id="owner-ko",
        max_idle=0,
        state_store=store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=destroyer,
    )
    pool.start()
    try:
        _seed_sync(store, "ko-sync", 600, "id-ok", "id-404", "id-503", "id-net")
        assert pool.release_all_idle() == 4
        _wait_until(lambda: len(calls) == 4)
    finally:
        pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c.kill_outcome for c in calls}
    assert by_id == {
        "id-ok": PooledSandboxKillOutcome.KILLED,
        "id-404": PooledSandboxKillOutcome.NOT_FOUND,
        "id-503": PooledSandboxKillOutcome.FAILED,
        "id-net": PooledSandboxKillOutcome.FAILED,
    }

    # Manager destroy: drained=4, killed=1, outcomes classified accurately
    calls.clear()
    _seed_sync(store, "mko-sync", 600, "m-ok", "m-404", "m-503", "m-net")
    pool_mgr = SandboxPoolManagerSync(
        state_store=store,
        owner_id="mgr-ko",
        sandbox_manager_factory=lambda _cfg: manager,  # type: ignore[arg-type,return-value]
        sandbox_destroyer=destroyer,
    )
    res = pool_mgr.destroy("mko-sync")
    assert res.state is PoolDestroyState.DESTROYED
    assert res.drained_idle_count == 4
    assert res.killed_idle_count == 1
    _wait_until(lambda: len(calls) == 4)
    assert {c.sandbox_id: c.kill_outcome for c in calls} == {
        "m-ok": PooledSandboxKillOutcome.KILLED,
        "m-404": PooledSandboxKillOutcome.NOT_FOUND,
        "m-503": PooledSandboxKillOutcome.FAILED,
        "m-net": PooledSandboxKillOutcome.FAILED,
    }

    # Temporary manager init failure on stopped pool (both serial & parallel release_all_idle) -> FAILED
    calls.clear()

    def broken_factory(_cfg: Any) -> Any:
        raise RuntimeError("manager init boom")

    broken_store = InMemoryPoolStateStore()
    broken_pool = SandboxPoolSync(
        pool_name="bm-sync",
        owner_id="owner-bm",
        max_idle=0,
        state_store=broken_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=broken_factory,
        sandbox_destroyer=destroyer,
    )
    broken_store.put_idle("bm-sync", "orphan-1")
    assert broken_pool.release_all_idle() == 1
    broken_store.put_idle("bm-sync", "orphan-2")
    assert broken_pool.release_all_idle_parallel(max_workers=2) == 1
    _wait_until(lambda: len(calls) == 2)
    assert {c.sandbox_id: c.kill_outcome for c in calls} == {
        "orphan-1": PooledSandboxKillOutcome.FAILED,
        "orphan-2": PooledSandboxKillOutcome.FAILED,
    }

    # Local rollback kill outcomes: KILLED, NOT_FOUND, FAILED
    def _assert_local_rollback_outcome(
        kill_err: Exception | None,
        expected: PooledSandboxKillOutcome,
    ) -> None:
        local_calls: list[PooledSandboxDestroyContext] = []
        local_events: list[str] = []
        sbx = _FakeSyncSandbox(
            "local-1",
            events=local_events,
            renew_error=RuntimeError("orig renew"),
            kill_error=kill_err,
        )
        local_pool = SandboxPoolSync(
            pool_name="loc-sync",
            owner_id="owner-loc",
            max_idle=0,
            state_store=InMemoryPoolStateStore(),
            connection_config=ConnectionConfigSync(),
            creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
            sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=local_events),  # type: ignore[arg-type,return-value]
            sandbox_creator=lambda _ctx: sbx,  # type: ignore[arg-type,return-value]
            sandbox_destroyer=lambda ctx: local_calls.append(ctx),
        )
        local_pool.start()
        try:
            with pytest.raises(RuntimeError, match="orig renew"):
                local_pool.acquire(
                    sandbox_timeout=timedelta(seconds=30),
                    policy=AcquirePolicy.DIRECT_CREATE,
                )
            _wait_until(lambda: len(local_calls) == 1)
        finally:
            local_pool.shutdown(graceful=False)
        assert local_calls[0].kill_outcome is expected
        assert local_calls[0].sandbox is sbx
        assert sbx.closed

    for kill_err, expected in (
        (None, PooledSandboxKillOutcome.KILLED),
        (err_404, PooledSandboxKillOutcome.NOT_FOUND),
        (err_503, PooledSandboxKillOutcome.FAILED),
        (err_net, PooledSandboxKillOutcome.FAILED),
    ):
        _assert_local_rollback_outcome(kill_err, expected)


def test_sync_destroyer_exception_and_hang_isolation(
    caplog: pytest.LogCaptureFixture,
) -> None:
    # 1) Raising callback is logged and never masks original errors or degrades pool
    raised_ids: list[str] = []
    lock = threading.Lock()

    def failing_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            raised_ids.append(ctx.sandbox_id)
        raise RuntimeError(f"destroyer boom:{ctx.sandbox_id}")

    events: list[str] = []
    store = InMemoryPoolStateStore()
    manager = _FakeSyncManager(events=events)
    bad_sbx = _FakeSyncSandbox(
        "dc-err", events=events, renew_error=RuntimeError("original renew boom")
    )

    with caplog.at_level(logging.WARNING, logger="opensandbox._pool_destroyer"):
        pool = SandboxPoolSync(
            pool_name="iso-sync",
            owner_id="owner-iso",
            max_idle=0,
            state_store=store,
            connection_config=ConnectionConfigSync(),
            creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
            sandbox_manager_factory=lambda _cfg: manager,  # type: ignore[arg-type,return-value]
            sandbox_creator=lambda _ctx: bad_sbx,  # type: ignore[arg-type,return-value]
            sandbox_destroyer=failing_destroyer,
        )
        _seed_sync(store, "iso-sync", 600, "exc-err")
        pool.start()
        try:
            _wait_until(lambda: "exc-err" in raised_ids)
            assert pool.snapshot().state is PoolState.HEALTHY
            assert pool.snapshot().failure_count == 0
            with pytest.raises(RuntimeError, match="original renew boom"):
                pool.acquire(
                    sandbox_timeout=timedelta(seconds=60),
                    policy=AcquirePolicy.DIRECT_CREATE,
                )
            _wait_until(lambda: "dc-err" in raised_ids)
        finally:
            pool.shutdown(graceful=True)
        assert pool.snapshot().lifecycle_state is PoolLifecycleState.STOPPED

    assert any(
        "Pooled sandbox destroyer failed" in rec.message for rec in caplog.records
    )

    # 2) Blocked/hanging callback never blocks acquire, release_all_idle, shutdown, or destroy
    release_gate = threading.Event()
    hung_ids: list[str] = []

    def hanging_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            hung_ids.append(ctx.sandbox_id)
        release_gate.wait(timeout=10.0)

    try:
        h_store = InMemoryPoolStateStore()
        h_manager = _FakeSyncManager(events=[])
        h_sbx = _FakeSyncSandbox(
            "hang-dc", events=[], renew_error=RuntimeError("renew fail")
        )
        h_pool = SandboxPoolSync(
            pool_name="hang-sync",
            owner_id="owner-hang",
            max_idle=0,
            drain_timeout=timedelta(seconds=1),
            state_store=h_store,
            connection_config=ConnectionConfigSync(),
            creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
            sandbox_manager_factory=lambda _cfg: h_manager,  # type: ignore[arg-type,return-value]
            sandbox_creator=lambda _ctx: h_sbx,  # type: ignore[arg-type,return-value]
            sandbox_destroyer=hanging_destroyer,
        )
        h_pool.start()
        _seed_sync(h_store, "hang-sync", 600, "hang-rel")
        started = time.monotonic()
        assert h_pool.release_all_idle() == 1
        with pytest.raises(RuntimeError, match="renew fail"):
            h_pool.acquire(
                sandbox_timeout=timedelta(seconds=30),
                policy=AcquirePolicy.DIRECT_CREATE,
            )
        assert h_sbx.closed
        h_pool.shutdown(graceful=True)
        assert time.monotonic() - started < 1.0
        assert h_pool.snapshot().lifecycle_state is PoolLifecycleState.STOPPED

        m_store = InMemoryPoolStateStore()
        _seed_sync(m_store, "hang-mgr", 600, "m-1", "m-2")
        mgr = SandboxPoolManagerSync(
            state_store=m_store,
            owner_id="mgr-hang",
            sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=[]),  # type: ignore[arg-type,return-value]
            sandbox_destroyer=hanging_destroyer,
        )
        t0 = time.monotonic()
        res = mgr.destroy(
            "hang-mgr", PoolDestroyOptions(drain_timeout=timedelta(milliseconds=200))
        )
        assert res.state is PoolDestroyState.DESTROYED
        assert res.killed_idle_count == 2
        assert time.monotonic() - t0 < 0.2
        _wait_until(lambda: {"hang-rel", "hang-dc", "m-1", "m-2"}.issubset(hung_ids))
    finally:
        release_gate.set()


def test_sync_default_sandbox_create_rollback_notifies_without_double_delete(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []

    class _FakeSandboxesService:
        def create_sandbox(self, **_kwargs: Any) -> SandboxCreateResponse:
            return SandboxCreateResponse(id="created-fail-1")

        def get_sandbox_endpoint(self, *_args: Any, **_kwargs: Any) -> SandboxEndpoint:
            raise SandboxReadyTimeoutException("endpoint timed out")

        def kill_sandbox(self, sandbox_id: str) -> None:
            events.append(f"kill:{sandbox_id}")

        def close(self) -> None:
            return None

    class _FakeFactory:
        def __init__(self, _config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self) -> _FakeSandboxesService:
            return _FakeSandboxesService()

    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FakeFactory)

    pool = SandboxPoolSync(
        pool_name="create-rb-sync",
        owner_id="owner-crb",
        max_idle=0,
        acquire_ready_timeout=timedelta(milliseconds=20),
        acquire_health_check_polling_interval=timedelta(milliseconds=5),
        state_store=InMemoryPoolStateStore(),
        connection_config=ConnectionConfigSync(disable_metrics=True),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=events),  # type: ignore[arg-type,return-value]
        sandbox_factory=SandboxSync,
        sandbox_destroyer=lambda ctx: (
            events.append(f"destroyer:{ctx.sandbox_id}"),
            calls.append(ctx),
        )
        and None,
    )
    pool.start()
    try:
        with pytest.raises(SandboxReadyTimeoutException):
            pool.acquire(policy=AcquirePolicy.DIRECT_CREATE)
        _wait_until(lambda: len(calls) == 1)
    finally:
        pool.shutdown(graceful=False)

    assert events.count("kill:created-fail-1") == 1
    assert calls[0] == PooledSandboxDestroyContext(
        pool_name="create-rb-sync",
        owner_id="owner-crb",
        sandbox_id="created-fail-1",
        reason=PooledSandboxDestroyReason.ACQUIRE_ROLLBACK,
        kill_outcome=PooledSandboxKillOutcome.KILLED,
        sandbox=None,
    )
    _assert_order(events, "kill:created-fail-1", "destroyer:created-fail-1")


@pytest.mark.asyncio
async def test_async_pool_all_discard_reasons_ordering_and_handles() -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []

    async def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        events.append(f"destroyer:{ctx.sandbox_id}")
        calls.append(ctx)

    # 1) RECONCILE_EXPIRED + RECONCILE_EXCESS
    rec_store = InMemoryAsyncPoolStateStore()
    rec_manager = _FakeAsyncManager(events=events)
    rec_pool = SandboxPoolAsync(
        pool_name="rec-async",
        owner_id="owner-async",
        max_idle=1,
        idle_timeout=timedelta(seconds=600),
        acquire_min_remaining_ttl=timedelta(seconds=60),
        state_store=rec_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(rec_manager),
        sandbox_destroyer=destroyer,
    )
    await _seed_async(rec_store, "rec-async", 30, "exp-1")
    await _seed_async(rec_store, "rec-async", 600, "exc-1", "keep-1")
    await rec_pool.start()
    try:
        await _async_wait_until(lambda: len(calls) == 2)
    finally:
        await rec_pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c for c in calls}
    assert by_id["exp-1"].reason is PooledSandboxDestroyReason.RECONCILE_EXPIRED
    assert by_id["exp-1"].sandbox is None
    assert by_id["exc-1"].reason is PooledSandboxDestroyReason.RECONCILE_EXCESS
    assert by_id["exc-1"].sandbox is None
    _assert_order(events, "kill:exp-1", "destroyer:exp-1")
    _assert_order(events, "kill:exc-1", "destroyer:exc-1")

    # 2) ACQUIRE_STALE + ACQUIRE_UNHEALTHY + ACQUIRE_ROLLBACK (connect cancel, renew fail, direct-create)
    events.clear()
    calls.clear()
    acq_store = InMemoryAsyncPoolStateStore()
    acq_manager = _FakeAsyncManager(events=events)
    cancel_started = asyncio.Event()
    connect_sandboxes: dict[str, _FakeAsyncSandbox] = {}

    class _AsyncFactory:
        @staticmethod
        async def connect(sandbox_id: str, **_kwargs: Any) -> _FakeAsyncSandbox:
            if sandbox_id == "bad-conn":
                raise RuntimeError("connect failed")
            if sandbox_id == "cancel-conn":
                cancel_started.set()
                await asyncio.Future()
            sbx = _FakeAsyncSandbox(
                sandbox_id,
                events=events,
                renew_error=(
                    RuntimeError("renew failed") if sandbox_id == "rb-renew" else None
                ),
            )
            connect_sandboxes[sandbox_id] = sbx
            return sbx

    dc_created: list[_FakeAsyncSandbox] = []

    async def dc_creator(_ctx: PooledSandboxCreateContext) -> Any:
        sbx = _FakeAsyncSandbox(
            f"dc-{len(dc_created) + 1}",
            events=events,
            renew_error=RuntimeError("dc renew failed"),
        )
        dc_created.append(sbx)
        return sbx

    acq_pool = SandboxPoolAsync(
        pool_name="acq-async",
        owner_id="owner-async",
        max_idle=0,
        idle_timeout=timedelta(seconds=600),
        acquire_min_remaining_ttl=timedelta(seconds=60),
        max_acquire_retries=3,
        state_store=acq_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(acq_manager),
        sandbox_factory=_AsyncFactory,  # type: ignore[arg-type]
        sandbox_creator=dc_creator,
        sandbox_destroyer=destroyer,
    )
    await acq_pool.start()
    try:
        await _seed_async(acq_store, "acq-async", 30, "stale-1")
        await _seed_async(acq_store, "acq-async", 600, "bad-conn", "good-1")
        sbx = await acq_pool.acquire(policy=AcquirePolicy.RETRY_NEXT_IDLE)
        assert sbx.id == "good-1"
        await sbx.close()
        await _async_wait_until(lambda: len(calls) == 2)

        # Caller cancellation during connect -> ACQUIRE_ROLLBACK (and pending stale -> ACQUIRE_STALE)
        await _seed_async(acq_store, "acq-async", 30, "stale-cancel")
        await _seed_async(acq_store, "acq-async", 600, "cancel-conn")
        task = asyncio.create_task(acq_pool.acquire(policy=AcquirePolicy.FAIL_FAST))
        await cancel_started.wait()
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        await _async_wait_until(lambda: len(calls) == 4)

        # Idle renew failure -> ACQUIRE_ROLLBACK with local handle
        await _seed_async(acq_store, "acq-async", 600, "rb-renew")
        with pytest.raises(RuntimeError, match="renew failed"):
            await acq_pool.acquire(
                sandbox_timeout=timedelta(seconds=60),
                policy=AcquirePolicy.FAIL_FAST,
            )
        # Direct create renew failure -> ACQUIRE_ROLLBACK with local handle
        with pytest.raises(RuntimeError, match="dc renew failed"):
            await acq_pool.acquire(
                sandbox_timeout=timedelta(seconds=60),
                policy=AcquirePolicy.DIRECT_CREATE,
            )
        await _async_wait_until(lambda: len(calls) == 6)
    finally:
        await acq_pool.shutdown(graceful=False)

    by_id = {c.sandbox_id: c for c in calls}
    assert by_id["stale-1"].reason is PooledSandboxDestroyReason.ACQUIRE_STALE
    assert by_id["bad-conn"].reason is PooledSandboxDestroyReason.ACQUIRE_UNHEALTHY
    assert by_id["stale-cancel"].reason is PooledSandboxDestroyReason.ACQUIRE_STALE
    assert by_id["cancel-conn"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["rb-renew"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["rb-renew"].sandbox is connect_sandboxes["rb-renew"]
    assert by_id["dc-1"].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert by_id["dc-1"].sandbox is dc_created[0]
    assert "good-1" not in by_id
    for sid in ("stale-1", "bad-conn", "stale-cancel", "cancel-conn", "rb-renew", "dc-1"):
        _assert_order(events, f"kill:{sid}", f"destroyer:{sid}")

    # 3) WARMUP_ROLLBACK (readiness + preparer + lost lock + put_idle error)
    events.clear()
    calls.clear()
    wb_created: list[_FakeAsyncSandbox] = []

    async def wb_creator(_ctx: PooledSandboxCreateContext) -> Any:
        sid = f"warm-{len(wb_created) + 1}"
        sbx = _FakeAsyncSandbox(sid, events=events, healthy=(sid != "warm-1"))
        wb_created.append(sbx)
        return sbx

    async def wb_preparer(sbx: Any) -> None:
        if sbx.id == "warm-2":
            raise RuntimeError("async prep boom")

    wb_pool = SandboxPoolAsync(
        pool_name="wb-async",
        owner_id="owner-wb",
        max_idle=3,
        warmup_create_qps=3,
        warmup_ready_timeout=timedelta(milliseconds=30),
        warmup_health_check_polling_interval=timedelta(milliseconds=5),
        warmup_sandbox_preparer=wb_preparer,
        state_store=InMemoryAsyncPoolStateStore(),
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(_FakeAsyncManager(events=events)),
        sandbox_creator=wb_creator,
        sandbox_destroyer=destroyer,
    )
    await wb_pool.start()
    try:
        await _async_wait_until(
            lambda: len(calls) == 2 and len(wb_created) == 3,
            timeout=3.0,
        )
        await _async_wait_until(
            async_idle_check(wb_pool, 1),
            timeout=3.0,
        )
    finally:
        await wb_pool.shutdown(graceful=False)

    wb_by_id = {c.sandbox_id: c for c in calls}
    assert wb_by_id["warm-1"].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
    assert wb_by_id["warm-1"].sandbox is wb_created[0]
    assert wb_by_id["warm-2"].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
    assert wb_by_id["warm-2"].sandbox is wb_created[1]
    assert "warm-3" not in wb_by_id

    # 4) RELEASE_ALL_IDLE + POOL_DESTROY + drain timeout guard
    events.clear()
    calls.clear()
    dr_store = InMemoryAsyncPoolStateStore()
    dr_manager = _FakeAsyncManager(events=events)
    dr_pool = SandboxPoolAsync(
        pool_name="dr-async",
        owner_id="owner-dr",
        max_idle=0,
        state_store=dr_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(dr_manager),
        sandbox_destroyer=destroyer,
    )
    await dr_pool.start()
    try:
        await _seed_async(dr_store, "dr-async", 600, "r-1")
        assert await dr_pool.release_all_idle() == 1
        await _seed_async(dr_store, "dr-async", 600, "r-2", "r-3")
        assert await dr_pool.release_all_idle_parallel(max_workers=2) == 2
        await _async_wait_until(lambda: len(calls) == 3)
    finally:
        await dr_pool.shutdown(graceful=False)

    assert all(
        c.reason is PooledSandboxDestroyReason.RELEASE_ALL_IDLE and c.sandbox is None
        for c in calls
    )

    await _seed_async(dr_store, "mg-async", 600, "d-1", "d-2")
    pool_mgr = SandboxPoolManagerAsync(
        state_store=dr_store,
        owner_id="mgr-async",
        sandbox_manager_factory=lambda _cfg: _return_async(dr_manager),
        sandbox_destroyer=destroyer,
    )
    res = await pool_mgr.destroy("mg-async")
    assert res.state is PoolDestroyState.DESTROYED
    assert res.killed_idle_count == 2
    await _async_wait_until(lambda: len(calls) == 5)
    assert all(
        c.reason is PooledSandboxDestroyReason.POOL_DESTROY and c.sandbox is None
        for c in calls[3:]
    )

    # In-flight kill hanging past drain_timeout aborts immediately without invoking destroyer
    await dr_store.put_idle("st-async", "slow-kill")
    slow_mgr = SandboxPoolManagerAsync(
        state_store=dr_store,
        owner_id="mgr-slow",
        sandbox_manager_factory=lambda _cfg: _return_async(
            _FakeAsyncManager(events=[], hang_ids={"slow-kill"})
        ),
        sandbox_destroyer=destroyer,
    )
    t0 = asyncio.get_running_loop().time()
    with pytest.raises(PoolDestroyIncompleteException):
        await slow_mgr.destroy(
            "st-async", PoolDestroyOptions(drain_timeout=timedelta(milliseconds=30))
        )
    assert asyncio.get_running_loop().time() - t0 < 0.3
    await asyncio.sleep(0.02)
    assert len(calls) == 5


def async_idle_check(pool: SandboxPoolAsync, expected: int) -> Callable[[], Awaitable[bool]]:
    async def _check() -> bool:
        return (await pool.snapshot()).idle_count == expected

    return _check


@pytest.mark.asyncio
async def test_async_kill_outcome_isolation_and_never_settling_destroyer(
    caplog: pytest.LogCaptureFixture,
) -> None:
    err_404 = SandboxApiException(message="not found", status_code=404)
    err_503 = SandboxApiException(message="unavailable", status_code=503)
    err_net = RuntimeError("network down")
    kill_errors = {"id-404": err_404, "id-503": err_503, "id-net": err_net}

    calls: list[PooledSandboxDestroyContext] = []

    async def record_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        calls.append(ctx)

    store = InMemoryAsyncPoolStateStore()
    manager = _FakeAsyncManager(events=[], kill_errors=kill_errors)
    pool = SandboxPoolAsync(
        pool_name="ko-async",
        owner_id="owner-ko",
        max_idle=0,
        state_store=store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(manager),
        sandbox_destroyer=record_destroyer,
    )
    await pool.start()
    try:
        await _seed_async(store, "ko-async", 600, "id-ok", "id-404", "id-503", "id-net")
        assert await pool.release_all_idle() == 4
        await _async_wait_until(lambda: len(calls) == 4)
    finally:
        await pool.shutdown(graceful=False)

    assert {c.sandbox_id: c.kill_outcome for c in calls} == {
        "id-ok": PooledSandboxKillOutcome.KILLED,
        "id-404": PooledSandboxKillOutcome.NOT_FOUND,
        "id-503": PooledSandboxKillOutcome.FAILED,
        "id-net": PooledSandboxKillOutcome.FAILED,
    }

    # Temporary manager init failure on stopped async pool -> FAILED
    calls.clear()

    async def broken_factory(_cfg: ConnectionConfig) -> Any:
        raise RuntimeError("async manager init boom")

    bm_store = InMemoryAsyncPoolStateStore()
    bm_pool = SandboxPoolAsync(
        pool_name="bm-async",
        owner_id="owner-bm",
        max_idle=0,
        state_store=bm_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=broken_factory,
        sandbox_destroyer=record_destroyer,
    )
    await bm_store.put_idle("bm-async", "orphan-1")
    assert await bm_pool.release_all_idle() == 1
    await bm_store.put_idle("bm-async", "orphan-2")
    assert await bm_pool.release_all_idle_parallel(max_workers=2) == 1
    await _async_wait_until(lambda: len(calls) == 2)
    assert {c.sandbox_id: c.kill_outcome for c in calls} == {
        "orphan-1": PooledSandboxKillOutcome.FAILED,
        "orphan-2": PooledSandboxKillOutcome.FAILED,
    }

    # Sync-throw AND async-raise destroyers are isolated and logged without masking original errors
    async def _assert_async_isolation(mode: str) -> None:
        seen: list[str] = []

        def make_bad(current_mode: str) -> AsyncPooledSandboxDestroyer:
            if current_mode == "sync-throw":

                def _sync_bad(ctx: PooledSandboxDestroyContext) -> None:
                    seen.append(ctx.sandbox_id)
                    raise RuntimeError(f"sync boom:{ctx.sandbox_id}")

                return _sync_bad

            async def _async_bad(ctx: PooledSandboxDestroyContext) -> None:
                seen.append(ctx.sandbox_id)
                raise RuntimeError(f"async boom:{ctx.sandbox_id}")

            return _async_bad

        err_store = InMemoryAsyncPoolStateStore()
        dc_sbx = _FakeAsyncSandbox(
            f"dc-{mode}", events=[], renew_error=RuntimeError("orig async renew")
        )
        with caplog.at_level(logging.WARNING, logger="opensandbox._pool_destroyer"):
            err_pool = SandboxPoolAsync(
                pool_name=f"iso-{mode}",
                owner_id="owner-iso",
                max_idle=0,
                state_store=err_store,
                connection_config=ConnectionConfig(),
                creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
                sandbox_manager_factory=lambda _cfg: _return_async(
                    _FakeAsyncManager(events=[])
                ),
                sandbox_creator=lambda _ctx: _return_async(dc_sbx),
                sandbox_destroyer=make_bad(mode),
            )
            await err_pool.start()
            try:
                await _seed_async(err_store, f"iso-{mode}", 600, f"rel-{mode}")
                assert await err_pool.release_all_idle() == 1
                with pytest.raises(RuntimeError, match="orig async renew"):
                    await err_pool.acquire(
                        sandbox_timeout=timedelta(seconds=60),
                        policy=AcquirePolicy.DIRECT_CREATE,
                    )
                await _async_wait_until(
                    lambda: {f"rel-{mode}", f"dc-{mode}"}.issubset(seen)
                )
            finally:
                await err_pool.shutdown(graceful=True)

            # Store error in release_all_idle_parallel still surfaces even when destroyer raises
            class _FailingTakeStore(InMemoryAsyncPoolStateStore):
                def __init__(self) -> None:
                    super().__init__()
                    self._calls = 0

                async def try_take_idle(self, pool_name: str) -> str | None:
                    self._calls += 1
                    if self._calls == 1:
                        return await super().try_take_idle(pool_name)
                    raise PoolStateStoreUnavailableException("try_take_idle failed")

            fs = _FailingTakeStore()
            await fs.put_idle(f"fs-{mode}", f"fs-id-{mode}")
            fs_pool = SandboxPoolAsync(
                pool_name=f"fs-{mode}",
                owner_id="owner-fs",
                max_idle=0,
                state_store=fs,
                connection_config=ConnectionConfig(),
                creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
                sandbox_manager_factory=lambda _cfg: _return_async(
                    _FakeAsyncManager(events=[])
                ),
                sandbox_destroyer=make_bad(mode),
            )
            with pytest.raises(PoolStateStoreUnavailableException):
                await fs_pool.release_all_idle_parallel()

    for mode in ("sync-throw", "async-raise"):
        await _assert_async_isolation(mode)

    # Async pool manager destroy kill_outcome classification (KILLED / NOT_FOUND / FAILED)
    mgr_calls: list[PooledSandboxDestroyContext] = []

    async def record_mgr_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        mgr_calls.append(ctx)

    mgr_store = InMemoryAsyncPoolStateStore()
    await _seed_async(mgr_store, "mko-async", 600, "m-ok", "m-404", "m-503", "m-net")
    mgr_res = await SandboxPoolManagerAsync(
        state_store=mgr_store,
        owner_id="mgr-ko-async",
        sandbox_manager_factory=lambda _cfg: _return_async(
            _FakeAsyncManager(
                events=[],
                kill_errors={"m-404": err_404, "m-503": err_503, "m-net": err_net},
            )
        ),
        sandbox_destroyer=record_mgr_destroyer,
    ).destroy("mko-async")
    assert mgr_res.state is PoolDestroyState.DESTROYED
    assert mgr_res.drained_idle_count == 4
    assert mgr_res.killed_idle_count == 1
    await _async_wait_until(lambda: len(mgr_calls) == 4)
    assert {c.sandbox_id: c.kill_outcome for c in mgr_calls} == {
        "m-ok": PooledSandboxKillOutcome.KILLED,
        "m-404": PooledSandboxKillOutcome.NOT_FOUND,
        "m-503": PooledSandboxKillOutcome.FAILED,
        "m-net": PooledSandboxKillOutcome.FAILED,
    }

    assert any(
        "Pooled sandbox destroyer failed" in rec.message for rec in caplog.records
    )

    # Never-settling async destroyer never blocks reconcile, release_all_idle, acquire, close, shutdown, or destroy
    hung: list[PooledSandboxDestroyContext] = []

    async def hang_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        hung.append(ctx)
        await asyncio.Future()

    h_events: list[str] = []
    h_store = InMemoryAsyncPoolStateStore()
    h_sbx = _FakeAsyncSandbox(
        "hang-dc", events=h_events, renew_error=RuntimeError("renew fail")
    )
    h_pool = SandboxPoolAsync(
        pool_name="hang-async",
        owner_id="owner-hang",
        max_idle=0,
        drain_timeout=timedelta(seconds=1),
        state_store=h_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(_FakeAsyncManager(events=h_events)),
        sandbox_creator=lambda _ctx: _return_async(h_sbx),
        sandbox_destroyer=hang_destroyer,
    )
    await h_pool.start()
    await _seed_async(h_store, "hang-async", 600, "hang-rel")
    t0 = asyncio.get_running_loop().time()
    assert await asyncio.wait_for(h_pool.release_all_idle(), timeout=0.5) == 1
    with pytest.raises(RuntimeError, match="renew fail"):
        await asyncio.wait_for(
            h_pool.acquire(
                sandbox_timeout=timedelta(seconds=30),
                policy=AcquirePolicy.DIRECT_CREATE,
            ),
            timeout=0.5,
        )
    assert h_sbx.closed
    _assert_order(h_events, "kill:hang-dc", "close:hang-dc")
    await asyncio.wait_for(h_pool.shutdown(graceful=True), timeout=0.5)
    assert asyncio.get_running_loop().time() - t0 < 0.5
    assert (await h_pool.snapshot()).lifecycle_state is PoolLifecycleState.STOPPED

    m_store = InMemoryAsyncPoolStateStore()
    await _seed_async(m_store, "hang-mgr", 600, "m-1", "m-2")
    mgr = SandboxPoolManagerAsync(
        state_store=m_store,
        owner_id="mgr-hang",
        sandbox_manager_factory=lambda _cfg: _return_async(_FakeAsyncManager(events=[])),
        sandbox_destroyer=hang_destroyer,
    )
    t1 = asyncio.get_running_loop().time()
    res = await asyncio.wait_for(
        mgr.destroy(
            "hang-mgr", PoolDestroyOptions(drain_timeout=timedelta(milliseconds=200))
        ),
        timeout=0.5,
    )
    assert res.state is PoolDestroyState.DESTROYED
    assert res.killed_idle_count == 2
    assert asyncio.get_running_loop().time() - t1 < 0.18
    await _async_wait_until(
        lambda: {"hang-rel", "hang-dc", "m-1", "m-2"}.issubset(
            {c.sandbox_id for c in hung}
        )
    )


@pytest.mark.asyncio
async def test_async_default_sandbox_create_rollback_notifies_without_double_delete(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []

    class _FakeSandboxesService:
        async def create_sandbox(self, **_kwargs: Any) -> SandboxCreateResponse:
            return SandboxCreateResponse(id="async-created-fail-1")

        async def get_sandbox_endpoint(
            self, *_args: Any, **_kwargs: Any
        ) -> SandboxEndpoint:
            raise SandboxReadyTimeoutException("endpoint timed out")

        async def kill_sandbox(self, sandbox_id: str) -> None:
            events.append(f"kill:{sandbox_id}")

        async def aclose(self) -> None:
            return None

    class _FakeFactory:
        def __init__(self, _config: ConnectionConfig) -> None:
            pass

        def create_sandbox_service(self) -> _FakeSandboxesService:
            return _FakeSandboxesService()

    monkeypatch.setattr("opensandbox.sandbox.AdapterFactory", _FakeFactory)

    async def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        events.append(f"destroyer:{ctx.sandbox_id}")
        calls.append(ctx)

    pool = SandboxPoolAsync(
        pool_name="create-rb-async",
        owner_id="owner-crb",
        max_idle=0,
        acquire_ready_timeout=timedelta(milliseconds=20),
        acquire_health_check_polling_interval=timedelta(milliseconds=5),
        state_store=InMemoryAsyncPoolStateStore(),
        connection_config=ConnectionConfig(disable_metrics=True),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(_FakeAsyncManager(events=events)),
        sandbox_factory=Sandbox,
        sandbox_destroyer=destroyer,
    )
    await pool.start()
    try:
        with pytest.raises(SandboxReadyTimeoutException):
            await pool.acquire(policy=AcquirePolicy.DIRECT_CREATE)
        await _async_wait_until(lambda: len(calls) == 1)
    finally:
        await pool.shutdown(graceful=False)

    assert events.count("kill:async-created-fail-1") == 1
    assert calls[0] == PooledSandboxDestroyContext(
        pool_name="create-rb-async",
        owner_id="owner-crb",
        sandbox_id="async-created-fail-1",
        reason=PooledSandboxDestroyReason.ACQUIRE_ROLLBACK,
        kill_outcome=PooledSandboxKillOutcome.KILLED,
        sandbox=None,
    )
    _assert_order(events, "kill:async-created-fail-1", "destroyer:async-created-fail-1")


@pytest.mark.asyncio
async def test_async_retired_run_and_warmup_commit_failures_notify_once() -> None:
    # 1) Retired run after idle connect -> ACQUIRE_ROLLBACK with local handle
    events: list[str] = []
    calls: list[PooledSandboxDestroyContext] = []
    connect_started = asyncio.Event()
    connect_gate = asyncio.Event()
    connected: list[_FakeAsyncSandbox] = []

    class _GatedConnectFactory:
        @staticmethod
        async def connect(sandbox_id: str, **_kwargs: Any) -> _FakeAsyncSandbox:
            connect_started.set()
            await connect_gate.wait()
            sbx = _FakeAsyncSandbox(sandbox_id, events=events)
            connected.append(sbx)
            return sbx

    async def destroyer(ctx: PooledSandboxDestroyContext) -> None:
        events.append(f"destroyer:{ctx.sandbox_id}")
        calls.append(ctx)

    store = InMemoryAsyncPoolStateStore()
    pool = SandboxPoolAsync(
        pool_name="retired-async",
        owner_id="owner-ret",
        max_idle=0,
        state_store=store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(_FakeAsyncManager(events=events)),
        sandbox_factory=_GatedConnectFactory,  # type: ignore[arg-type]
        sandbox_destroyer=destroyer,
    )
    await pool.start()
    await store.put_idle("retired-async", "rb-retired")
    acquire_task = asyncio.create_task(pool.acquire(policy=AcquirePolicy.FAIL_FAST))
    await connect_started.wait()
    await pool.shutdown(graceful=False)
    connect_gate.set()
    with pytest.raises(PoolNotRunningException):
        await acquire_task
    await _async_wait_until(lambda: len(calls) == 1)
    assert calls[0].reason is PooledSandboxDestroyReason.ACQUIRE_ROLLBACK
    assert calls[0].sandbox is connected[0]
    assert connected[0].closed
    _assert_order(events, "kill:rb-retired", "destroyer:rb-retired")

    # 2) Warmup leadership loss & put_idle failure -> WARMUP_ROLLBACK once each
    for mode in ("lost-lock", "put-idle-error"):
        wb_calls: list[PooledSandboxDestroyContext] = []
        wb_created: list[_FakeAsyncSandbox] = []
        wb_store = InMemoryAsyncPoolStateStore()
        if mode == "lost-lock":
            renew_calls = 0
            orig_renew = wb_store.renew_primary_lock

            async def _fail_commit_renew(
                pool_name: str,
                owner_id: str,
                ttl: timedelta,
                *,
                _orig: Any = orig_renew,
            ) -> bool:
                nonlocal renew_calls
                renew_calls += 1
                if renew_calls >= 2:
                    return False
                return bool(await _orig(pool_name, owner_id, ttl))

            wb_store.renew_primary_lock = _fail_commit_renew  # type: ignore[method-assign]
        else:

            async def _fail_put_idle(_pool_name: str, _sandbox_id: str) -> None:
                raise PoolStateStoreUnavailableException("put_idle failed")

            wb_store.put_idle = _fail_put_idle  # type: ignore[method-assign]

        async def _make_wb(
            _ctx: PooledSandboxCreateContext,
            *,
            _created: list[_FakeAsyncSandbox] = wb_created,
        ) -> Any:
            sbx = _FakeAsyncSandbox(f"wb-{len(_created) + 1}", events=[])
            _created.append(sbx)
            return sbx

        async def _rec_wb(
            ctx: PooledSandboxDestroyContext,
            *,
            _calls: list[PooledSandboxDestroyContext] = wb_calls,
        ) -> None:
            _calls.append(ctx)

        wb_pool = SandboxPoolAsync(
            pool_name=f"wb-{mode}",
            owner_id="owner-wb-mode",
            max_idle=1,
            warmup_skip_health_check=True,
            state_store=wb_store,
            connection_config=ConnectionConfig(),
            creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
            sandbox_manager_factory=lambda _cfg: _return_async(
                _FakeAsyncManager(events=[])
            ),
            sandbox_creator=_make_wb,
            sandbox_destroyer=_rec_wb,
        )
        await wb_pool.start()
        try:
            await _async_wait_until(
                lambda _calls=wb_calls: len(_calls) >= 1,  # type: ignore[misc]
                timeout=3.0,
            )
        finally:
            await wb_pool.shutdown(graceful=False)
        assert wb_calls[0].reason is PooledSandboxDestroyReason.WARMUP_ROLLBACK
        assert wb_calls[0].sandbox is wb_created[0]
        assert sum(1 for c in wb_calls if c.sandbox_id == "wb-1") == 1


@pytest.mark.asyncio
async def test_async_detached_destroyer_survives_shutdown_gc_and_logs_post_close_failure(
    caplog: pytest.LogCaptureFixture,
) -> None:
    gate = asyncio.Event()
    entered: list[str] = []
    completed: list[str] = []
    cancelled: list[str] = []
    loop_errors: list[dict[str, Any]] = []

    loop = asyncio.get_running_loop()
    previous_handler = loop.get_exception_handler()
    loop.set_exception_handler(lambda _loop, context: loop_errors.append(context))

    async def gated_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        entered.append(ctx.sandbox_id)
        try:
            await gate.wait()
        except asyncio.CancelledError:
            cancelled.append(ctx.sandbox_id)
            raise
        if ctx.sandbox_id.endswith("-fail"):
            raise RuntimeError(f"post-close failure:{ctx.sandbox_id}")
        completed.append(ctx.sandbox_id)

    try:
        with caplog.at_level(logging.WARNING, logger="opensandbox._pool_destroyer"):
            # 1) Pool closed (graceful=False) and GC'd while detached tasks are still awaiting
            store = InMemoryAsyncPoolStateStore()
            pool = SandboxPoolAsync(
                pool_name="post-close-async",
                owner_id="owner-post-close",
                max_idle=0,
                state_store=store,
                connection_config=ConnectionConfig(),
                creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
                sandbox_manager_factory=lambda _cfg: _return_async(
                    _FakeAsyncManager(events=[])
                ),
                sandbox_destroyer=gated_destroyer,
            )
            pool_ref = weakref.ref(pool)
            await pool.start()
            await _seed_async(store, "post-close-async", 600, "pool-ok", "pool-fail")
            assert await pool.release_all_idle() == 2
            await _async_wait_until(lambda: {"pool-ok", "pool-fail"}.issubset(entered))

            await pool.shutdown(graceful=False)
            del pool

            # 2) Ephemeral SandboxPoolManagerAsync disposed immediately after destroy()
            mgr_store = InMemoryAsyncPoolStateStore()
            await _seed_async(mgr_store, "post-close-mgr", 600, "mgr-fail")
            mgr = SandboxPoolManagerAsync(
                state_store=mgr_store,
                owner_id="mgr-post-close",
                sandbox_manager_factory=lambda _cfg: _return_async(
                    _FakeAsyncManager(events=[])
                ),
                sandbox_destroyer=gated_destroyer,
            )
            mgr_ref = weakref.ref(mgr)
            res = await mgr.destroy("post-close-mgr")
            assert res.state is PoolDestroyState.DESTROYED
            del mgr

            await _async_wait_until(lambda: "mgr-fail" in entered)
            gc.collect()
            await asyncio.sleep(0)
            assert pool_ref() is None
            assert mgr_ref() is None

            # Module-level strong references keep all 3 tasks alive until completion
            in_flight = [
                t
                for t in _INFLIGHT_ASYNC_DESTROYER_TASKS
                if t.get_name()
                in (
                    "sandbox-pool-destroyer-post-close-async",
                    "sandbox-pool-destroyer-post-close-mgr",
                )
            ]
            assert len(in_flight) == 3
            assert all(not t.cancelled() and not t.done() for t in in_flight)

            gate.set()
            await asyncio.gather(*in_flight)

            assert cancelled == []
            assert completed == ["pool-ok"]
            assert all(t not in _INFLIGHT_ASYNC_DESTROYER_TASKS for t in in_flight)
            warning_messages = [rec.message for rec in caplog.records]
            assert any(
                "Pooled sandbox destroyer failed" in msg and "pool-fail" in msg
                for msg in warning_messages
            )
            assert any(
                "Pooled sandbox destroyer failed" in msg and "mgr-fail" in msg
                for msg in warning_messages
            )
            assert loop_errors == []
    finally:
        gate.set()
        loop.set_exception_handler(previous_handler)


def test_sync_detached_destroyer_survives_shutdown_gc_and_logs_post_close_failure(
    caplog: pytest.LogCaptureFixture,
) -> None:
    gate = threading.Event()
    entered: list[str] = []
    completed: list[str] = []
    lock = threading.Lock()

    def gated_destroyer(ctx: PooledSandboxDestroyContext) -> None:
        with lock:
            entered.append(ctx.sandbox_id)
        gate.wait(timeout=5.0)
        if ctx.sandbox_id.endswith("-fail"):
            raise RuntimeError(f"post-close sync failure:{ctx.sandbox_id}")
        with lock:
            completed.append(ctx.sandbox_id)

    try:
        with caplog.at_level(logging.WARNING, logger="opensandbox._pool_destroyer"):
            store = InMemoryPoolStateStore()
            pool = SandboxPoolSync(
                pool_name="post-close-sync",
                owner_id="owner-post-close-sync",
                max_idle=0,
                state_store=store,
                connection_config=ConnectionConfigSync(),
                creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
                sandbox_manager_factory=lambda _cfg: _FakeSyncManager(events=[]),  # type: ignore[arg-type,return-value]
                sandbox_destroyer=gated_destroyer,
            )
            pool_ref = weakref.ref(pool)
            pool.start()
            _seed_sync(store, "post-close-sync", 600, "sync-ok", "sync-fail")
            assert pool.release_all_idle() == 2
            _wait_until(lambda: {"sync-ok", "sync-fail"}.issubset(entered))

            pool.shutdown(graceful=False)
            del pool
            gc.collect()
            assert pool_ref() is None

            gate.set()
            _wait_until(
                lambda: "sync-ok" in completed
                and any(
                    "Pooled sandbox destroyer failed" in rec.message
                    and "sync-fail" in rec.message
                    for rec in caplog.records
                )
            )
    finally:
        gate.set()


@pytest.mark.asyncio
async def test_omitting_sandbox_destroyer_preserves_backward_compatibility() -> None:
    s_store = InMemoryPoolStateStore()
    s_mgr = _FakeSyncManager(events=[])
    s_pool = SandboxPoolSync(
        pool_name="compat-sync",
        max_idle=0,
        state_store=s_store,
        connection_config=ConnectionConfigSync(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: s_mgr,  # type: ignore[arg-type,return-value]
    )
    s_pool.start()
    try:
        _seed_sync(s_store, "compat-sync", 600, "s-1")
        assert s_pool.release_all_idle() == 1
    finally:
        s_pool.shutdown(graceful=False)
    _seed_sync(s_store, "compat-sync-m", 600, "sm-1")
    s_res = SandboxPoolManagerSync(
        state_store=s_store,
        sandbox_manager_factory=lambda _cfg: s_mgr,  # type: ignore[arg-type,return-value]
    ).destroy("compat-sync-m")
    assert s_res.state is PoolDestroyState.DESTROYED
    assert s_res.killed_idle_count == 1

    a_store = InMemoryAsyncPoolStateStore()
    a_mgr = _FakeAsyncManager(events=[])
    a_pool = SandboxPoolAsync(
        pool_name="compat-async",
        max_idle=0,
        state_store=a_store,
        connection_config=ConnectionConfig(),
        creation_spec=PoolCreationSpec(image="ubuntu:22.04"),
        sandbox_manager_factory=lambda _cfg: _return_async(a_mgr),
    )
    await a_pool.start()
    try:
        await _seed_async(a_store, "compat-async", 600, "a-1")
        assert await a_pool.release_all_idle() == 1
    finally:
        await a_pool.shutdown(graceful=False)
    await _seed_async(a_store, "compat-async-m", 600, "am-1")
    a_res = await SandboxPoolManagerAsync(
        state_store=a_store,
        sandbox_manager_factory=lambda _cfg: _return_async(a_mgr),
    ).destroy("compat-async-m")
    assert a_res.state is PoolDestroyState.DESTROYED
    assert a_res.killed_idle_count == 1
