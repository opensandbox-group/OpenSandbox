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

import asyncio
import gc
import threading
import time

import httpx
import pytest

from opensandbox.adapters.endpoint_cache import AsyncEndpointCache, EndpointCache
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sandbox import Sandbox
from opensandbox.sync.sandbox import SandboxSync


def _ep(addr: str) -> SandboxEndpoint:
    return SandboxEndpoint(endpoint=addr, headers={})


@pytest.mark.parametrize("cache_type", [EndpointCache, AsyncEndpointCache])
@pytest.mark.parametrize("replace", [False, True])
def test_cache_entries_are_isolated(
    cache_type: type[EndpointCache] | type[AsyncEndpointCache], replace: bool
) -> None:
    cache = cache_type(maxsize=10, ttl=60.0)
    key = ("sb-1", 8080, False)
    if replace:
        cache.put(key, _ep("old"))
    original = SandboxEndpoint(
        endpoint="host:8080", headers={"X-Route": "original"}, origin="origin"
    )
    cache.put(key, original)
    original.endpoint = "caller:8080"
    original.headers["X-Route"] = "caller"
    original.origin = "caller"

    for _ in range(2):
        result = cache.get(key)
        assert result == SandboxEndpoint(
            endpoint="host:8080", headers={"X-Route": "original"}, origin="origin"
        )
        result.endpoint = "changed:8080"
        result.headers.clear()
        result.origin = "changed"


@pytest.mark.parametrize("action", ["pause", "kill"])
def test_sync_endpoint_fetched_during_lifecycle_request_is_invalidated(
    action: str,
) -> None:
    accepted = False

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal accepted
        if request.method == "GET":
            if accepted:
                return httpx.Response(404, json={"code": "Gone", "message": "gone"})
            return httpx.Response(200, json={"endpoint": "old:8080"})

        # Resolve the endpoint after the initial invalidation but before acceptance.
        assert sandbox.get_endpoint(8080).endpoint == "old:8080"
        accepted = True
        return httpx.Response(202 if action == "pause" else 204)

    config = ConnectionConfigSync(transport=httpx.MockTransport(handle))
    with SandboxSync.connect(
        "sb", connection_config=config, skip_health_check=True
    ) as sandbox:
        assert sandbox.get_endpoint(8080).endpoint == "old:8080"
        getattr(sandbox, action)()
        with pytest.raises(SandboxApiException) as caught:
            sandbox.get_endpoint(8080)
        assert caught.value.status_code == 404


@pytest.mark.asyncio
@pytest.mark.parametrize("action", ["pause", "kill"])
async def test_async_endpoint_fetched_during_lifecycle_request_is_invalidated(
    action: str,
) -> None:
    accepted = False

    async def handle(request: httpx.Request) -> httpx.Response:
        nonlocal accepted
        if request.method == "GET":
            if accepted:
                return httpx.Response(404, json={"code": "Gone", "message": "gone"})
            return httpx.Response(200, json={"endpoint": "old:8080"})

        assert (await sandbox.get_endpoint(8080)).endpoint == "old:8080"
        accepted = True
        return httpx.Response(202 if action == "pause" else 204)

    config = ConnectionConfig(transport=httpx.MockTransport(handle))
    async with await Sandbox.connect(
        "sb", connection_config=config, skip_health_check=True
    ) as sandbox:
        assert (await sandbox.get_endpoint(8080)).endpoint == "old:8080"
        await getattr(sandbox, action)()
        with pytest.raises(SandboxApiException) as caught:
            await sandbox.get_endpoint(8080)
        assert caught.value.status_code == 404


@pytest.mark.asyncio
@pytest.mark.parametrize("action", ["pause", "kill"])
async def test_late_endpoint_response_cannot_repopulate_cache(action: str) -> None:
    lifecycle_started = asyncio.Event()
    lookup_started = asyncio.Event()
    lifecycle_finished = asyncio.Event()

    async def handle(request: httpx.Request) -> httpx.Response:
        if request.method != "GET":
            lifecycle_started.set()
            await lookup_started.wait()
            return httpx.Response(202 if action == "pause" else 204)

        if lifecycle_finished.is_set():
            return httpx.Response(404, json={"code": "Gone", "message": "gone"})
        if lifecycle_started.is_set():
            lookup_started.set()
            await lifecycle_finished.wait()
        return httpx.Response(200, json={"endpoint": "old:8080"})

    config = ConnectionConfig(transport=httpx.MockTransport(handle))
    async with await Sandbox.connect(
        "sb", connection_config=config, skip_health_check=True
    ) as sandbox:

        async def change_state() -> None:
            await getattr(sandbox, action)()
            lifecycle_finished.set()

        async def lookup_during_request() -> SandboxEndpoint:
            await lifecycle_started.wait()
            return await sandbox.get_endpoint(8080)

        _, late = await asyncio.wait_for(
            asyncio.gather(change_state(), lookup_during_request()), timeout=2
        )
        assert late.endpoint == "old:8080"
        with pytest.raises(SandboxApiException) as caught:
            await sandbox.get_endpoint(8080)
        assert caught.value.status_code == 404


class TestEndpointCacheSync:
    def test_get_put(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        assert c.get(key) is None
        c.put(key, _ep("localhost:8080"))
        assert c.get(key) is not None
        assert c.get(key).endpoint == "localhost:8080"

    def test_ttl_expiry(self):
        c = EndpointCache(maxsize=10, ttl=0.05)
        key = ("sb-1", 8080, False)
        c.put(key, _ep("localhost:8080"))
        assert c.get(key) is not None
        time.sleep(0.06)
        assert c.get(key) is None

    def test_lru_eviction(self):
        c = EndpointCache(maxsize=3, ttl=60.0)
        for i in range(3):
            c.put((f"sb-{i}", 8080, False), _ep(f"host-{i}:8080"))

        # Access sb-0 to make it recently used
        c.get(("sb-0", 8080, False))
        # Insert 4th, should evict sb-1
        c.put(("sb-3", 8080, False), _ep("host-3:8080"))

        assert c.get(("sb-1", 8080, False)) is None
        assert c.get(("sb-0", 8080, False)) is not None

    def test_invalidate(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        c.put(("sb-1", 8080, False), _ep("a"))
        c.put(("sb-1", 18080, False), _ep("b"))
        c.put(("sb-2", 8080, False), _ep("c"))
        c.invalidate("sb-1")
        assert c.get(("sb-1", 8080, False)) is None
        assert c.get(("sb-1", 18080, False)) is None
        assert c.get(("sb-2", 8080, False)) is not None

    def test_get_or_fetch_dedup(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        fetch_count = [0]

        def fetch():
            fetch_count[0] += 1
            time.sleep(0.05)
            return _ep("result")

        threads = []
        results = []

        def worker():
            results.append(c.get_or_fetch(key, fetch))

        for _ in range(5):
            t = threading.Thread(target=worker)
            threads.append(t)
            t.start()
        for t in threads:
            t.join()

        assert fetch_count[0] == 1
        assert all(r.endpoint == "result" for r in results)
        for result in results:
            assert result == _ep("result")
            result.endpoint = "caller"
            result.headers["X-Route"] = "caller"
        assert c.get(key) == _ep("result")

    def test_get_or_fetch_cache_hit(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        c.put(key, _ep("cached"))
        fetch_count = [0]

        def fetch():
            fetch_count[0] += 1
            return _ep("fetched")

        result = c.get_or_fetch(key, fetch)
        assert result.endpoint == "cached"
        assert fetch_count[0] == 0
        result.endpoint = "caller"
        result.headers["X-Route"] = "caller"
        assert c.get_or_fetch(key, fetch) == _ep("cached")

    @pytest.mark.parametrize("other_cached", [False, True])
    def test_unrelated_invalidation_preserves_inflight_cache_fill(self, other_cached):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        other_key = ("sb-2", 8080, False)
        if other_cached:
            c.put(other_key, _ep("other"))
        calls = 0

        def fetch():
            nonlocal calls
            calls += 1
            # Invalidation happens after this key's fetch has registered inflight.
            c.invalidate("sb-2")
            return _ep("result")

        assert c.get_or_fetch(key, fetch) == _ep("result")
        assert c.get(key) == _ep("result")
        assert c.get_or_fetch(key, fetch) == _ep("result")
        assert calls == 1
        assert c.get(other_key) is None

    def test_invalidated_fetch_cannot_overwrite_completed_replacement(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)

        def fetch():
            c.invalidate("sb-1")
            assert c.get_or_fetch(key, lambda: _ep("new")) == _ep("new")
            return _ep("old")

        assert c.get_or_fetch(key, fetch) == _ep("old")
        assert c.get(key) == _ep("new")

    def test_invalidate_does_not_remove_replacement_inflight(self):
        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        first_started = threading.Event()
        release_first = threading.Event()
        second_started = threading.Event()
        release_second = threading.Event()
        fetch_count = 0
        fetch_count_lock = threading.Lock()
        first_result = []
        second_result = []

        def fetch():
            nonlocal fetch_count
            with fetch_count_lock:
                fetch_count += 1
                call = fetch_count
            if call == 1:
                first_started.set()
                assert release_first.wait(timeout=2)
                return _ep("first")
            if call == 2:
                second_started.set()
                assert release_second.wait(timeout=2)
                return _ep("second")
            raise AssertionError("unexpected duplicate fetch")

        first_thread = threading.Thread(
            target=lambda: first_result.append(c.get_or_fetch(key, fetch))
        )
        second_thread = None
        try:
            first_thread.start()
            assert first_started.wait(timeout=2)
            with c._lock:
                first_inflight = c._inflight[key]

            c.invalidate("sb-1")
            second_thread = threading.Thread(
                target=lambda: second_result.append(c.get_or_fetch(key, fetch))
            )
            second_thread.start()
            assert second_started.wait(timeout=2)
            with c._lock:
                second_inflight = c._inflight[key]
            assert second_inflight is not first_inflight

            release_first.set()
            first_thread.join(timeout=2)
            assert not first_thread.is_alive()
            with c._lock:
                assert c._inflight.get(key) is second_inflight

            assert c.get(key) is None

            release_second.set()
            second_thread.join(timeout=2)
            assert not second_thread.is_alive()
            assert [result.endpoint for result in first_result] == ["first"]
            assert [result.endpoint for result in second_result] == ["second"]
            assert fetch_count == 2
            assert c.get(key) == _ep("second")
        finally:
            release_first.set()
            release_second.set()
            first_thread.join(timeout=2)
            if second_thread is not None:
                second_thread.join(timeout=2)

    def test_get_or_fetch_propagates_base_exception_to_waiters(self):
        class _AbortSignal(BaseException):
            pass

        c = EndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        owner_started = threading.Event()
        release_owner = threading.Event()
        fetch_calls = 0
        fetch_calls_lock = threading.Lock()
        owner_error: list[BaseException] = []
        waiter1_started = threading.Event()
        waiter1_done = threading.Event()
        waiter1_error: list[BaseException] = []
        waiter2_started = threading.Event()
        waiter2_done = threading.Event()
        waiter2_error: list[BaseException] = []

        def fetch() -> SandboxEndpoint:
            nonlocal fetch_calls
            with fetch_calls_lock:
                fetch_calls += 1
            owner_started.set()
            assert release_owner.wait(timeout=5)
            raise _AbortSignal("owner aborted")

        def fail_if_waiter_fetches() -> SandboxEndpoint:
            raise AssertionError("coalesced waiter should not invoke fetch")

        def run_owner() -> None:
            try:
                c.get_or_fetch(key, fetch)
            except BaseException as exc:
                owner_error.append(exc)

        def run_waiter(
            started: threading.Event,
            done: threading.Event,
            errors: list[BaseException],
        ) -> None:
            started.set()
            try:
                c.get_or_fetch(key, fail_if_waiter_fetches)
            except BaseException as exc:
                errors.append(exc)
            finally:
                done.set()

        owner_thread = threading.Thread(target=run_owner)
        waiter1_thread = threading.Thread(
            target=run_waiter,
            args=(waiter1_started, waiter1_done, waiter1_error),
        )
        waiter2_thread = threading.Thread(
            target=run_waiter,
            args=(waiter2_started, waiter2_done, waiter2_error),
        )
        try:
            owner_thread.start()
            assert owner_started.wait(timeout=5)

            waiter1_thread.start()
            waiter2_thread.start()
            assert waiter1_started.wait(timeout=5)
            assert waiter2_started.wait(timeout=5)
            assert not waiter1_done.wait(timeout=0.05)
            assert not waiter2_done.wait(timeout=0.05)

            release_owner.set()
            for thread in (owner_thread, waiter1_thread, waiter2_thread):
                thread.join(timeout=5)
                assert not thread.is_alive()
        finally:
            release_owner.set()
            for thread in (owner_thread, waiter1_thread, waiter2_thread):
                if thread.is_alive():
                    thread.join(timeout=5)

        assert fetch_calls == 1
        assert len(owner_error) == 1
        assert isinstance(owner_error[0], _AbortSignal)
        assert len(waiter1_error) == 1
        assert waiter1_error[0] is owner_error[0]
        assert len(waiter2_error) == 1
        assert waiter2_error[0] is owner_error[0]
        assert c.get(key) is None

        # A caller entering after the failure sees no poisoned inflight entry.
        recovery_calls = 0

        def fetch_recovered() -> SandboxEndpoint:
            nonlocal recovery_calls
            recovery_calls += 1
            return _ep("recovered")

        assert c.get_or_fetch(key, fetch_recovered) == _ep("recovered")
        assert recovery_calls == 1
        assert c.get(key) == _ep("recovered")


class TestAsyncEndpointCache:
    @pytest.mark.asyncio
    async def test_get_put(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        assert c.get(key) is None
        c.put(key, _ep("localhost:8080"))
        assert c.get(key).endpoint == "localhost:8080"

    @pytest.mark.asyncio
    async def test_ttl_expiry(self):
        c = AsyncEndpointCache(maxsize=10, ttl=0.05)
        key = ("sb-1", 8080, False)
        c.put(key, _ep("localhost:8080"))
        assert c.get(key) is not None
        await asyncio.sleep(0.06)
        assert c.get(key) is None

    @pytest.mark.asyncio
    async def test_lru_eviction(self):
        c = AsyncEndpointCache(maxsize=3, ttl=60.0)
        for i in range(3):
            c.put((f"sb-{i}", 8080, False), _ep(f"host-{i}:8080"))
        c.get(("sb-0", 8080, False))
        c.put(("sb-3", 8080, False), _ep("host-3:8080"))
        assert c.get(("sb-1", 8080, False)) is None
        assert c.get(("sb-0", 8080, False)) is not None

    @pytest.mark.asyncio
    async def test_invalidate(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        c.put(("sb-1", 8080, False), _ep("a"))
        c.put(("sb-1", 18080, False), _ep("b"))
        c.put(("sb-2", 8080, False), _ep("c"))
        c.invalidate("sb-1")
        assert c.get(("sb-1", 8080, False)) is None
        assert c.get(("sb-2", 8080, False)) is not None

    @pytest.mark.asyncio
    async def test_get_or_fetch_dedup(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        fetch_count = [0]

        async def fetch():
            fetch_count[0] += 1
            await asyncio.sleep(0.05)
            return _ep("result")

        results = await asyncio.gather(*[c.get_or_fetch(key, fetch) for _ in range(5)])
        assert fetch_count[0] == 1
        assert all(r.endpoint == "result" for r in results)
        for result in results:
            assert result == _ep("result")
            result.endpoint = "caller"
            result.headers["X-Route"] = "caller"
        assert await c.get_or_fetch(key, fetch) == _ep("result")

    @pytest.mark.asyncio
    async def test_get_or_fetch_error(self, caplog):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)

        async def fetch():
            raise RuntimeError("network error")

        with caplog.at_level("ERROR", logger="asyncio"):
            with pytest.raises(RuntimeError, match="network error"):
                await c.get_or_fetch(key, fetch)
            await asyncio.sleep(0)
            gc.collect()
            await asyncio.sleep(0)

        assert not [
            record
            for record in caplog.records
            if "Future exception was never retrieved" in record.getMessage()
        ]

        # Cache should not be populated on error
        assert c.get(key) is None
        assert not [r for r in caplog.records if r.levelname == "ERROR"]

    @pytest.mark.asyncio
    async def test_owner_cancellation_does_not_cancel_waiters(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        first_started = asyncio.Event()
        fetch_count = 0

        async def fetch():
            nonlocal fetch_count
            fetch_count += 1
            if fetch_count == 1:
                first_started.set()
                await asyncio.Event().wait()
            return _ep("result")

        owner = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.wait_for(first_started.wait(), timeout=2)
        waiter = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.sleep(0)

        owner.cancel()
        with pytest.raises(asyncio.CancelledError):
            await owner

        assert await asyncio.wait_for(waiter, timeout=2) == _ep("result")
        assert fetch_count == 2
        assert c.get(key) == _ep("result")

    @pytest.mark.asyncio
    async def test_owner_cancellation_without_waiters_is_not_logged(self, caplog):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        started = asyncio.Event()

        async def fetch():
            started.set()
            await asyncio.Event().wait()
            return _ep("never")

        with caplog.at_level("ERROR", logger="asyncio"):
            owner = asyncio.create_task(c.get_or_fetch(key, fetch))
            await asyncio.wait_for(started.wait(), timeout=2)
            owner.cancel()
            with pytest.raises(asyncio.CancelledError):
                await owner
            await asyncio.sleep(0)
            gc.collect()
            await asyncio.sleep(0)

        assert not [r for r in caplog.records if r.levelname == "ERROR"]
        assert key not in c._inflight

    @pytest.mark.asyncio
    async def test_waiter_cancellation_does_not_cancel_owner(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        started = asyncio.Event()
        release = asyncio.Event()

        async def fetch():
            started.set()
            await release.wait()
            return _ep("result")

        owner = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.wait_for(started.wait(), timeout=2)
        waiter = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.sleep(0)

        waiter.cancel()
        with pytest.raises(asyncio.CancelledError):
            await waiter

        release.set()
        assert await owner == _ep("result")

    @pytest.mark.asyncio
    @pytest.mark.parametrize("other_cached", [False, True])
    async def test_unrelated_invalidation_preserves_inflight_cache_fill(
        self, other_cached
    ):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        other_key = ("sb-2", 8080, False)
        if other_cached:
            c.put(other_key, _ep("other"))
        calls = 0

        async def fetch():
            nonlocal calls
            calls += 1
            c.invalidate("sb-2")
            return _ep("result")

        assert await c.get_or_fetch(key, fetch) == _ep("result")
        assert c.get(key) == _ep("result")
        assert await c.get_or_fetch(key, fetch) == _ep("result")
        assert calls == 1
        assert c.get(other_key) is None

    @pytest.mark.asyncio
    async def test_invalidated_fetch_cannot_overwrite_completed_replacement(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)

        async def replacement():
            return _ep("new")

        async def fetch():
            c.invalidate("sb-1")
            assert await c.get_or_fetch(key, replacement) == _ep("new")
            return _ep("old")

        assert await c.get_or_fetch(key, fetch) == _ep("old")
        assert c.get(key) == _ep("new")

    @pytest.mark.asyncio
    async def test_invalidate_does_not_remove_replacement_inflight(self):
        c = AsyncEndpointCache(maxsize=10, ttl=60.0)
        key = ("sb-1", 8080, False)
        first_started = asyncio.Event()
        release_first = asyncio.Event()
        second_started = asyncio.Event()
        release_second = asyncio.Event()
        fetch_count = 0

        async def fetch():
            nonlocal fetch_count
            fetch_count += 1
            if fetch_count == 1:
                first_started.set()
                await release_first.wait()
                return _ep("first")
            if fetch_count == 2:
                second_started.set()
                await release_second.wait()
                return _ep("second")
            raise AssertionError("unexpected duplicate fetch")

        first_task = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.wait_for(first_started.wait(), timeout=2)
        first_inflight = c._inflight[key]

        c.invalidate("sb-1")
        second_task = asyncio.create_task(c.get_or_fetch(key, fetch))
        await asyncio.wait_for(second_started.wait(), timeout=2)
        second_inflight = c._inflight[key]
        assert second_inflight is not first_inflight

        release_first.set()
        assert await first_task == _ep("first")
        assert c._inflight.get(key) is second_inflight

        assert c.get(key) is None

        release_second.set()
        assert await second_task == _ep("second")
        assert fetch_count == 2
        assert c.get(key) == _ep("second")
