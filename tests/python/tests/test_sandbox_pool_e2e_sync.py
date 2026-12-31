#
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
#
"""Real-container smoke coverage for the synchronous Python SandboxPoolSync facade.

Exhaustive pool state-machine coverage runs in fast SDK unit tests
(sdks/sandbox/python/tests/test_*pool*.py) and in the primary async pool E2E
suite (test_sandbox_pool_e2e_async.py).
"""

from __future__ import annotations

import os
import time
import uuid
from collections.abc import Callable
from datetime import timedelta

import pytest
from opensandbox import SandboxManagerSync, SandboxSync
from opensandbox.exceptions import PoolEmptyException
from opensandbox.models.sandboxes import SandboxFilter
from opensandbox.pool import (
    AcquirePolicy,
    InMemoryPoolStateStore,
    PoolCreationSpec,
    PoolState,
    PoolStateStore,
    SandboxPoolSync,
)
from opensandbox.pool_redis import RedisPoolStateStore

from tests.base_e2e_test import (
    create_connection_config_sync,
    get_e2e_sandbox_resource,
    get_sandbox_image,
)

RECONCILE_INTERVAL = timedelta(seconds=1)
PRIMARY_LOCK_TTL = timedelta(seconds=4)
DRAIN_TIMEOUT = timedelta(seconds=30)
AWAIT_TIMEOUT = timedelta(minutes=2)


@pytest.mark.e2e
class TestSandboxPoolSingleNodeE2ESync:
    """Single-node in-memory SandboxPoolSync real-container smoke test."""

    def setup_method(self) -> None:
        self.tag = _tag("py-pool")
        self.pool_name = f"pool-{self.tag}"
        self.store = InMemoryPoolStateStore()
        self.manager = SandboxManagerSync.create(create_connection_config_sync())
        self.borrowed: list[SandboxSync] = []
        self.pool = _create_pool(
            pool_name=self.pool_name,
            owner_id=f"owner-{self.tag}",
            state_store=self.store,
            tag=self.tag,
            max_idle=1,
        )
        self.pool.start()

    def teardown_method(self) -> None:
        _cleanup_borrowed(self.borrowed)
        _cleanup_pool(self.pool)
        _cleanup_tagged_sandboxes(self.manager, self.tag)
        self.manager.close()

    @pytest.mark.timeout(240)
    def test_warmup_acquire_resize_and_direct_create(self) -> None:
        _eventually(
            "pool becomes healthy with warm idle",
            lambda: self.pool.snapshot().state == PoolState.HEALTHY
            and self.pool.snapshot().idle_count >= 1,
        )

        sandbox = self.pool.acquire(timedelta(minutes=5), AcquirePolicy.FAIL_FAST)
        self.borrowed.append(sandbox)
        assert sandbox.is_healthy()

        result = sandbox.commands.run("echo py-pool-basic-ok")
        assert result.error is None
        assert result.logs.stdout[0].text == "py-pool-basic-ok\n"

        self.pool.resize(0)
        self.pool.release_all_idle()
        _eventually(
            "idle drains after resize zero",
            lambda: self.pool.snapshot().idle_count == 0,
        )

        with pytest.raises(PoolEmptyException):
            self.pool.acquire(timedelta(minutes=5), AcquirePolicy.FAIL_FAST)

        direct = self.pool.acquire(timedelta(minutes=5), AcquirePolicy.DIRECT_CREATE)
        self.borrowed.append(direct)
        assert direct.is_healthy()


@pytest.mark.e2e
class TestSandboxPoolRedisDistributedE2ESync:
    """Redis-backed multi-node SandboxPoolSync real-container smoke test."""

    def setup_method(self) -> None:
        redis_url = os.getenv("OPENSANDBOX_TEST_REDIS_URL")
        if not redis_url:
            pytest.skip(
                "Set OPENSANDBOX_TEST_REDIS_URL to run Redis-backed pool E2E tests"
            )
        redis_module = pytest.importorskip("redis")
        self.redis = redis_module.Redis.from_url(redis_url, decode_responses=True)
        self.key_prefix = f"opensandbox:e2e:{uuid.uuid4()}"
        self.manager = SandboxManagerSync.create(create_connection_config_sync())
        self.borrowed: list[SandboxSync] = []
        self.pools: list[SandboxPoolSync] = []
        self.tag = _tag("py-pool-redis")

    def teardown_method(self) -> None:
        _cleanup_borrowed(self.borrowed)
        for pool in self.pools:
            _cleanup_pool(pool)
        _cleanup_tagged_sandboxes(self.manager, self.tag)
        self.manager.close()
        for key in self.redis.scan_iter(f"{self.key_prefix}:*"):
            self.redis.delete(key)
        self.redis.close()

    @pytest.mark.timeout(300)
    def test_redis_cross_node_acquire_and_shared_resize(self) -> None:
        pool_name = f"redis-pool-{self.tag}"
        store_a = RedisPoolStateStore(self.redis, self.key_prefix)
        store_b = RedisPoolStateStore(self.redis, self.key_prefix)
        pool_a = _create_pool(pool_name, f"owner-a-{self.tag}", store_a, self.tag, 1)
        pool_b = _create_pool(pool_name, f"owner-b-{self.tag}", store_b, self.tag, 1)
        self.pools.extend([pool_a, pool_b])

        pool_a.start()
        pool_b.start()
        _eventually("Redis pool warms", lambda: pool_a.snapshot().idle_count >= 1)

        sandbox = pool_b.acquire(timedelta(minutes=5), AcquirePolicy.FAIL_FAST)
        self.borrowed.append(sandbox)
        assert sandbox.is_healthy()
        result = sandbox.commands.run("echo py-redis-dist-ok")
        assert result.error is None

        pool_b.resize(0)
        _eventually(
            "Redis idle drains after shared resize",
            lambda: pool_a.snapshot().idle_count == 0,
        )
        time.sleep(RECONCILE_INTERVAL.total_seconds() * 2)
        assert pool_a.snapshot().idle_count == 0


def _create_pool(
    pool_name: str,
    owner_id: str,
    state_store: PoolStateStore,
    tag: str,
    max_idle: int,
) -> SandboxPoolSync:
    return SandboxPoolSync(
        pool_name=pool_name,
        owner_id=owner_id,
        max_idle=max_idle,
        warmup_create_qps=10,
        warmup_concurrency=1,
        state_store=state_store,
        connection_config=create_connection_config_sync(),
        creation_spec=PoolCreationSpec(
            image=get_sandbox_image(),
            entrypoint=["tail", "-f", "/dev/null"],
            metadata={"tag": tag, "suite": "sandbox-pool-python-e2e"},
            env={
                "E2E_TEST": "true",
                "EXECD_API_GRACE_SHUTDOWN": "3s",
                "EXECD_JUPYTER_IDLE_POLL_INTERVAL": "1s",
            },
            resource=get_e2e_sandbox_resource(),
        ),
        primary_lock_ttl=PRIMARY_LOCK_TTL,
        drain_timeout=DRAIN_TIMEOUT,
        warmup_ready_timeout=timedelta(seconds=60),
        acquire_ready_timeout=timedelta(seconds=60),
    )


def _eventually(
    description: str,
    condition: Callable[[], bool],
    timeout: timedelta = AWAIT_TIMEOUT,
    interval: timedelta = timedelta(seconds=1),
) -> None:
    deadline = time.monotonic() + timeout.total_seconds()
    last_error: BaseException | None = None
    while time.monotonic() < deadline:
        try:
            if condition():
                return
        except BaseException as exc:
            last_error = exc
        time.sleep(interval.total_seconds())
    if last_error is not None:
        raise AssertionError(f"Timed out waiting for {description}") from last_error
    raise AssertionError(f"Timed out waiting for {description}")


def _cleanup_pool(pool: SandboxPoolSync) -> None:
    try:
        pool.resize(0)
    except Exception:
        pass
    try:
        pool.release_all_idle()
    except Exception:
        pass
    try:
        pool.shutdown(False)
    except Exception:
        pass


def _cleanup_borrowed(sandboxes: list[SandboxSync]) -> None:
    for sandbox in sandboxes:
        try:
            sandbox.kill()
        except Exception:
            pass
        try:
            sandbox.close()
        except Exception:
            pass
    sandboxes.clear()


def _cleanup_tagged_sandboxes(manager: SandboxManagerSync, tag: str) -> None:
    for _ in range(5):
        try:
            infos = manager.list_sandbox_infos(
                SandboxFilter(metadata={"tag": tag}, page_size=50)
            )
            if not infos.sandbox_infos:
                return
            for info in infos.sandbox_infos:
                try:
                    manager.kill_sandbox(info.id)
                except Exception:
                    pass
        except Exception:
            return


def _tag(prefix: str) -> str:
    return f"{prefix}-{uuid.uuid4().hex[:8]}"
