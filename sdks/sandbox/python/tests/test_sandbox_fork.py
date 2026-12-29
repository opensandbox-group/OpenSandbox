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
"""Exercise the fork lifecycle through the existing snapshot and sandbox APIs."""

import asyncio
import json
from contextlib import asynccontextmanager
from datetime import timedelta

import httpx
import pytest

from opensandbox import Sandbox, SandboxFork, SandboxForkSync, SandboxSync
from opensandbox.config import ConnectionConfig, ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxException,
    SandboxReadyTimeoutException,
    SandboxTimeoutException,
)
from opensandbox.models.sandboxes import NetworkPolicy

_CAPTURE = "/v1/sandboxes/source/snapshots"
_SNAPSHOT = "/v1/snapshots/snap"
_RESTORE = "/v1/sandboxes"
_CREATED = "2026-01-01T00:00:00Z"


def _snapshot(state="Ready", status_code=202):
    return httpx.Response(
        status_code,
        json={
            "id": "snap",
            "sandboxId": "source",
            "createdAt": _CREATED,
            "status": {
                "state": state,
                "reason": "capture error" if state == "Failed" else None,
            },
        },
    )


def _branch(index):
    return httpx.Response(
        202,
        json={
            "id": f"branch-{index}",
            "createdAt": _CREATED,
            "entrypoint": ["sh"],
            "status": {"state": "Running"},
        },
    )


@asynccontextmanager
async def _source(sync, handle):
    def respond(request):
        if "/endpoints/" in request.url.path:
            return httpx.Response(200, json={"endpoint": "localhost:44772"})
        if request.url.path == "/ping":
            return httpx.Response(200)
        return handle(request)

    transport = httpx.MockTransport(respond)
    if sync:
        config = ConnectionConfigSync(transport=transport, disable_metrics=True)
        with SandboxSync.connect("source", connection_config=config) as source:
            yield source
    else:
        config = ConnectionConfig(transport=transport, disable_metrics=True)
        async with await Sandbox.connect("source", connection_config=config) as source:
            yield source


@pytest.mark.parametrize(
    "options",
    [
        {"count": 0},
        {"count": True},
        {"max_concurrency": -1},
        {"max_concurrency": 1.2},
        {"ready_timeout": timedelta(0)},
        {"extensions": {"poolRef": "pool"}},
    ],
)
async def test_invalid_arguments_do_not_capture(options):
    def unexpected(request):
        pytest.fail(f"Unexpected request: {request.url}")

    async with _source(False, unexpected) as source:
        with pytest.raises(InvalidArgumentException):
            await source.fork(**options)
    async with _source(True, unexpected) as source:
        with pytest.raises(InvalidArgumentException):
            source.fork(**options)


@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_fork_captures_once_and_preserves_partial_results(sync):
    calls = []
    restores = []

    def handle(request):
        path = request.url.path
        calls.append((request.method, path))
        if path == _CAPTURE:
            assert json.loads(request.content) == {"mode": "rootfsOnly"}
            return _snapshot("Creating")
        if request.method == "GET" and path == _SNAPSHOT:
            return _snapshot(status_code=200)
        if path == _RESTORE:
            restores.append(json.loads(request.content))
            if len(restores) == 2:
                return httpx.Response(
                    400, json={"code": "REJECTED", "message": "rejected"}
                )
            return _branch(len(restores))
        if request.method == "DELETE":
            return httpx.Response(204)
        pytest.fail(f"Unexpected request: {request.url}")

    async with _source(sync, handle) as source:
        options = {
            "count": 3,
            "max_concurrency": 1,
            "timeout": timedelta(minutes=2),
            "mode": "rootfsOnly",
            "secure_access": True,
            "network_policy": NetworkPolicy(defaultAction="deny"),
            "extensions": {"test.option": "enabled"},
        }
        forks = source.fork(**options) if sync else await source.fork(**options)
        assert isinstance(forks, SandboxForkSync if sync else SandboxFork)
        assert forks.snapshot_id == "snap"
        first, failure, last = forks
        assert (first.id, last.id) == ("branch-1", "branch-3")
        assert first.connection_config.transport is source.connection_config.transport
        assert isinstance(failure, SandboxApiException)
        assert failure.status_code == 400
        if sync:
            forks.destroy()
        else:
            await forks.destroy()

    assert (
        calls[:5] == [("POST", _CAPTURE), ("GET", _SNAPSHOT)] + [("POST", _RESTORE)] * 3
    )
    assert len(calls) == 8
    assert set(calls[5:7]) == {("DELETE", f"{_RESTORE}/branch-{i}") for i in (1, 3)}
    assert calls[-1] == ("DELETE", _SNAPSHOT)
    for body in restores:
        assert body["snapshotId"] == "snap"
        assert "image" not in body and "resourceLimits" not in body
        assert body["timeout"] == 120
        assert body["secureAccess"] is True
        assert body["networkPolicy"]["defaultAction"] == "deny"
        assert body["extensions"] == {"test.option": "enabled"}


@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize("state", ["Failed", "Creating"])
async def test_unavailable_snapshot_never_starts_branches(sync, state):
    calls = []

    def handle(request):
        calls.append((request.method, request.url.path))
        if request.method == "DELETE":
            if state == "Creating":
                return httpx.Response(
                    409,
                    json={
                        "code": "SNAPSHOT::INVALID_STATE",
                        "message": "still creating",
                    },
                )
            return httpx.Response(204)
        return _snapshot(state)

    async with _source(sync, handle) as source:
        error = SandboxException if state == "Failed" else SandboxReadyTimeoutException
        message = "capture error" if state == "Failed" else "snapshot snap"
        with pytest.raises(error, match=message):
            if sync:
                source.fork(ready_timeout=timedelta(milliseconds=5))
            else:
                await source.fork(ready_timeout=timedelta(milliseconds=5))
    assert calls == [("POST", _CAPTURE), ("DELETE", _SNAPSHOT)]


async def test_fork_bounds_concurrent_restores_and_returns_request_order():
    active = peak = started = 0
    release_first = asyncio.Event()

    async def handle(request):
        nonlocal active, peak, started
        if request.url.path == _CAPTURE:
            return _snapshot()
        if request.method == "DELETE":
            return httpx.Response(204)
        started += 1
        index = started
        active += 1
        peak = max(peak, active)
        await asyncio.sleep(0)
        if index == 1:
            await asyncio.wait_for(release_first.wait(), timeout=5)
        elif index == 3:
            release_first.set()
        active -= 1
        return _branch(index)

    async with _source(False, handle) as source:
        forks = await source.fork(count=4, max_concurrency=2)
        assert [branch.id for branch in forks] == [f"branch-{i}" for i in range(1, 5)]
        assert peak == 2
        await forks.destroy()


async def test_cancellation_rolls_back_finished_branches():
    started = 0
    waiting = asyncio.Event()
    deleted = []

    async def handle(request):
        nonlocal started
        if request.url.path == _CAPTURE:
            return _snapshot()
        if request.method == "DELETE":
            deleted.append(request.url.path)
            return httpx.Response(204)
        started += 1
        if started == 2:
            waiting.set()
            await asyncio.Future()
        return _branch(started)

    async with _source(False, handle) as source:
        task = asyncio.create_task(source.fork(count=3, max_concurrency=1))
        await asyncio.wait_for(waiting.wait(), timeout=5)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
    assert started == 2
    assert deleted == [f"{_RESTORE}/branch-1", _SNAPSHOT]


async def test_cancellation_waits_for_inflight_restore_rollback(monkeypatch):
    checking_health = asyncio.Event()
    deleted = []

    async def pending_health_check(self):
        checking_health.set()
        await asyncio.Future()

    async def handle(request):
        if request.url.path == _CAPTURE:
            return _snapshot()
        if request.url.path == _RESTORE:
            return _branch(1)
        assert request.method == "DELETE"
        if request.url.path == f"{_RESTORE}/branch-1":
            # The queued restore finishes cancellation before this DELETE returns.
            await asyncio.sleep(0.01)
        deleted.append(request.url.path)
        return httpx.Response(204)

    async with _source(False, handle) as source:
        monkeypatch.setattr(Sandbox, "_probe_health", pending_health_check)
        task = asyncio.create_task(source.fork(2, max_concurrency=1, timeout=None))
        await asyncio.wait_for(checking_health.wait(), timeout=5)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
    assert deleted == [f"{_RESTORE}/branch-1", _SNAPSHOT]


@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(
    "code", ["SNAPSHOT::DELETE_CONFLICT", "SNAPSHOT::INVALID_STATE"]
)
async def test_cleanup_retries_transient_snapshot_conflicts(sync, code):
    deleted = []

    def handle(request):
        if request.url.path == _CAPTURE:
            return _snapshot()
        if request.url.path == _RESTORE:
            return _branch(1)
        assert request.method == "DELETE"
        deleted.append(request.url.path)
        if request.url.path == _SNAPSHOT and deleted.count(_SNAPSHOT) == 1:
            return httpx.Response(409, json={"code": code, "message": "busy"})
        return httpx.Response(204)

    async with _source(sync, handle) as source:
        if sync:
            source.fork().destroy()
        else:
            forks = await source.fork()
            await forks.destroy()
    assert deleted == [f"{_RESTORE}/branch-1", _SNAPSHOT, _SNAPSHOT]


@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(
    ("status", "code", "expected"),
    [
        (409, "SNAPSHOT::DELETE_CONFLICT", SandboxTimeoutException),
        (409, "OTHER_CONFLICT", SandboxApiException),
        (403, "FORBIDDEN", SandboxApiException),
    ],
)
async def test_snapshot_cleanup_respects_deadline_and_error_code(
    sync, status, code, expected
):
    calls = []

    def handle(request):
        calls.append((request.method, request.url.path))
        return httpx.Response(status, json={"code": code, "message": "blocked"})

    # The timeout is shorter than the retry interval, so no second DELETE fits.
    config = ConnectionConfigSync if sync else ConnectionConfig
    connection = config(
        transport=httpx.MockTransport(handle),
        request_timeout=timedelta(milliseconds=50),
    )
    with pytest.raises(expected, match="snapshot snap") as exc:
        if sync:
            SandboxForkSync("snap", (), connection).destroy()
        else:
            await SandboxFork("snap", (), connection).destroy()
    assert calls == [("DELETE", _SNAPSHOT)]
    error = exc.value.__cause__ if expected is SandboxTimeoutException else exc.value
    assert error.error.code == code


@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_cleanup_attempts_all_branches_and_can_retry_after_failure(sync):
    created = 0
    deleted = []

    def handle(request):
        nonlocal created
        if request.url.path == _CAPTURE:
            return _snapshot()
        if request.url.path == _RESTORE:
            created += 1
            return _branch(created)
        deleted.append(request.url.path)
        if len(deleted) == 1:
            return httpx.Response(409, json={"code": "BUSY", "message": "busy"})
        if deleted.count(request.url.path) > 1 and request.url.path != deleted[0]:
            return httpx.Response(404, json={"code": "NOT_FOUND", "message": "gone"})
        return httpx.Response(204)

    async with _source(sync, handle) as source:
        forks = (
            source.fork(2, max_concurrency=1)
            if sync
            else await source.fork(2, max_concurrency=1)
        )
        with pytest.raises(SandboxApiException) as error:
            if sync:
                forks.destroy()
            else:
                await forks.destroy()
        assert error.value.status_code == 409
        assert sorted(deleted) == [f"{_RESTORE}/branch-1", f"{_RESTORE}/branch-2"]
        if sync:
            forks.destroy()
        else:
            await forks.destroy()
        assert deleted[-1] == _SNAPSHOT
