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
import asyncio
import json
from datetime import timedelta

import anyio
import httpx
import pytest

from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxReadyTimeoutException,
)
from opensandbox.sandbox import Sandbox
from opensandbox.sync.sandbox import SandboxSync

CODE = "KUBERNETES::POD_IP_NOT_AVAILABLE"

CREATE_RESPONSE = {
    "id": "sbx-created",
    "status": {"state": "Running"},
    "createdAt": "2026-01-02T03:04:05Z",
    "entrypoint": ["tail", "-f", "/dev/null"],
}


def responder(calls, failures=2, code=CODE, status=404):
    def handle(request):
        calls.append(request.url.path)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.method == "POST":
            return httpx.Response(202, json=CREATE_RESPONSE)
        if request.url.path == "/ping":
            assert request.headers["x-endpoint-token"] == "new"
            return httpx.Response(200)
        port = request.url.path.rsplit("/", 1)[-1]
        port_calls = [p for p in calls if p.endswith(f"/{port}")]
        if len(port_calls) <= failures:
            return httpx.Response(status, json={"code": code, "message": "starting"})
        return httpx.Response(
            200,
            json={
                "endpoint": f"localhost:{port}",
                "headers": {"x-endpoint-token": "new"},
            },
        )

    return handle


def endpoint_calls(calls, port):
    return [p for p in calls if p.endswith(f"/{port}")]


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(("options", "expected"), [
    ({"image": "python:3.11"}, ["tail", "-f", "/dev/null"]),
    ({"snapshot_id": "snap"}, None),
    ({"snapshot_id": "snap", "entrypoint": []}, []),
    ({"snapshot_id": "snap", "entrypoint": ["python", "app.py"]}, ["python", "app.py"]),
], ids=["image-default", "snapshot-omitted", "snapshot-empty", "snapshot-command"])
async def test_create_entrypoint_on_wire(sync, options, expected):
    payloads = []
    respond = responder([], failures=0)

    def handle(request):
        if request.method == "POST":
            payloads.append(json.loads(request.content))
        return respond(request)

    config = ConnectionConfigSync if sync else ConnectionConfig
    connection = config(transport=httpx.MockTransport(handle), disable_metrics=True)
    if sync:
        with SandboxSync.create(connection_config=connection, skip_health_check=True, **options):
            pass
    else:
        async with await Sandbox.create(connection_config=connection, skip_health_check=True, **options):
            pass

    [payload] = payloads
    if expected is None:
        assert "entrypoint" not in payload
    else:
        assert payload["entrypoint"] == expected


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(
    ("options", "expected"),
    [
        ({"snapshot_id": "snap"}, {"cpu": "1", "memory": "2Gi"}),
        ({"snapshot_id": "snap", "inherit_snapshot_resources": True}, None),
        (
            {
                "snapshot_id": "snap",
                "inherit_snapshot_resources": True,
                "resource": {"memory": "4Gi"},
            },
            {"memory": "4Gi"},
        ),
    ],
    ids=["snapshot-default", "snapshot-inherit", "snapshot-partial-override"],
)
async def test_create_snapshot_resource_limits_on_wire(sync, options, expected):
    payloads = []
    respond = responder([], failures=0)

    def handle(request):
        if request.method == "POST":
            payloads.append(json.loads(request.content))
        return respond(request)

    if sync:
        connection = ConnectionConfigSync(transport=httpx.MockTransport(handle), disable_metrics=True)
        with SandboxSync.create(connection_config=connection, skip_health_check=True, **options):
            pass
    else:
        connection = ConnectionConfig(transport=httpx.MockTransport(handle), disable_metrics=True)
        async with await Sandbox.create(connection_config=connection, skip_health_check=True, **options):
            pass

    [payload] = payloads
    assert payload["snapshotId"] == "snap"
    if expected is None:
        assert "resourceLimits" not in payload
    else:
        assert payload["resourceLimits"] == expected


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_create_inherit_snapshot_resources_requires_snapshot_id(sync):
    called = False

    def handle(_request):
        nonlocal called
        called = True
        return httpx.Response(500)

    with pytest.raises(InvalidArgumentException, match="inherit_snapshot_resources requires a snapshot ID"):
        if sync:
            SandboxSync.create(
                extensions={"poolRef": "python-pool"},
                inherit_snapshot_resources=True,
                connection_config=ConnectionConfigSync(transport=httpx.MockTransport(handle), disable_metrics=True),
                skip_health_check=True,
            )
        else:
            await Sandbox.create(
                extensions={"poolRef": "python-pool"},
                inherit_snapshot_resources=True,
                connection_config=ConnectionConfig(transport=httpx.MockTransport(handle), disable_metrics=True),
                skip_health_check=True,
            )
    assert not called


@pytest.mark.asyncio
async def test_async_create_retries_transient_endpoint_unavailability():
    calls = []
    config = ConnectionConfig(
        domain="localhost:8080",
        transport=httpx.MockTransport(responder(calls)),
        disable_metrics=True,
    )
    sb = await Sandbox.create(
        "python:3.11",
        connection_config=config,
        health_check_polling_interval=timedelta(milliseconds=1),
    )
    assert sb.id == "sbx-created"
    assert len(endpoint_calls(calls, 44772)) == 3
    assert len(endpoint_calls(calls, 18080)) == 3
    assert "/ping" in calls
    await sb.close()


def test_sync_create_retries_transient_endpoint_unavailability():
    calls = []
    timeouts = []
    respond = responder(calls)

    def handle(request):
        if request.method == "GET":
            timeouts.append(request.extensions["timeout"]["read"])
        return respond(request)

    config = ConnectionConfigSync(
        domain="localhost:8080",
        transport=httpx.MockTransport(handle),
        disable_metrics=True,
    )
    sb = SandboxSync.create(
        "python:3.11",
        connection_config=config,
        health_check_polling_interval=timedelta(milliseconds=1),
    )
    assert sb.id == "sbx-created"
    assert len(endpoint_calls(calls, 44772)) == 3
    assert len(endpoint_calls(calls, 18080)) == 3
    assert "/ping" in calls
    assert 0 < timeouts[-1] < timeouts[0] <= 30
    sb.close()


@pytest.fixture(params=[False, True], ids=["async", "sync"])
def create(request):
    async def run(handler, **options):
        config_type = ConnectionConfigSync if request.param else ConnectionConfig
        config = config_type(
            domain="localhost:8080",
            transport=httpx.MockTransport(handler),
            disable_metrics=True,
        )
        options = {
            "skip_health_check": True,
            "ready_timeout": timedelta(seconds=1),
            "health_check_polling_interval": timedelta(milliseconds=1),
            **options,
        }
        if request.param:
            SandboxSync.create(
                "python:3.11", connection_config=config, **options
            ).close()
        else:
            sandbox = await Sandbox.create(
                "python:3.11", connection_config=config, **options
            )
            await sandbox.close()

    return run


@pytest.mark.parametrize(
    "code,status", [("SANDBOX_NOT_FOUND", 404), (CODE, 401), (CODE, 403)]
)
@pytest.mark.asyncio
async def test_permanent_endpoint_error_is_returned_without_retry(
    create, code, status
):
    calls = []
    with pytest.raises(SandboxApiException) as caught:
        await create(responder(calls, failures=9999, code=code, status=status))
    assert len(endpoint_calls(calls, 44772)) == 1
    assert caught.value.error.code == code
    # The zombie sandbox created before the failure must be terminated.
    assert calls.count("/v1/sandboxes/sbx-created") == 1


@pytest.mark.asyncio
async def test_endpoint_timeout_preserves_last_error(create, monkeypatch):
    from types import SimpleNamespace

    from opensandbox.internal import readiness

    now = 0.0
    calls = []
    respond = responder(calls, failures=9999)

    def handle(request):
        nonlocal now
        # Drain a fake budget deterministically instead of racing a
        # wall-clock deadline that expires before the first endpoint
        # error is recorded on loaded CI runners.
        if "/endpoints/" in request.url.path:
            now += 10
        return respond(request)

    monkeypatch.setattr(
        readiness,
        "time",
        SimpleNamespace(monotonic=lambda: now, sleep=lambda *_: None),
    )
    with pytest.raises(SandboxReadyTimeoutException) as caught:
        await create(handle, ready_timeout=timedelta(seconds=30))
    assert caught.value.__cause__.error.code == CODE
    assert "/ping" not in calls
    assert calls.count("/v1/sandboxes/sbx-created") == 1


@pytest.mark.asyncio
async def test_skip_health_check_still_awaits_endpoint_publication(create):
    calls = []
    await create(responder(calls))
    assert len(endpoint_calls(calls, 44772)) == 3
    assert len(endpoint_calls(calls, 18080)) == 3
    assert "/ping" not in calls


@pytest.mark.asyncio
async def test_async_shared_budget_bounds_slow_health(monkeypatch):
    from types import SimpleNamespace

    from opensandbox.internal import readiness

    now = 0
    waits = []
    wait = asyncio.wait
    handle = responder([], failures=0)
    monkeypatch.setattr(readiness, "time", SimpleNamespace(monotonic=lambda: now))

    async def observe_wait(tasks, *, timeout):
        nonlocal now
        waits.append(timeout)
        return await wait(tasks, timeout=timeout)

    async def delayed(request):
        nonlocal now
        if request.url.path.endswith("/44772"):
            now += 16
        return handle(request)

    monkeypatch.setattr(asyncio, "wait", observe_wait)
    sb = await Sandbox.create(
        "python:3.11",
        connection_config=ConnectionConfig(
            domain="localhost:8080",
            transport=httpx.MockTransport(delayed),
            disable_metrics=True,
        ),
        ready_timeout=timedelta(seconds=30),
        health_check_polling_interval=timedelta(milliseconds=1),
    )
    await sb.close()
    # Two endpoint requests through the budget, then the health probe receives
    # only the remaining budget (30s - 16s consumed by the execd endpoint).
    assert len(waits) == 3
    assert waits[-1] == 14
    assert all(wait_ <= 30 for wait_ in waits)


@pytest.mark.asyncio
async def test_cancel_during_endpoint_poll_sleep_stops_requests():
    calls = []
    config = ConnectionConfig(
        domain="localhost:8080",
        transport=httpx.MockTransport(responder(calls, failures=9999)),
        disable_metrics=True,
    )
    task = asyncio.create_task(
        Sandbox.create(
            "python:3.11",
            connection_config=config,
            health_check_polling_interval=timedelta(seconds=1),
        )
    )
    while not endpoint_calls(calls, 44772):
        await asyncio.sleep(0)
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    assert len(endpoint_calls(calls, 44772)) == 1


@pytest.mark.asyncio
async def test_async_create_cancels_sibling_endpoint_retry_on_permanent_failure(
    monkeypatch,
):
    from types import SimpleNamespace

    from opensandbox.internal import readiness

    calls = []
    now = 0.0
    monkeypatch.setattr(readiness, "time", SimpleNamespace(monotonic=lambda: now))

    def handle(request):
        nonlocal now
        calls.append(request.url.path)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.method == "POST":
            return httpx.Response(202, json=CREATE_RESPONSE)
        if request.url.path.endswith("/44772"):
            # Fail permanently only once the sibling retry loop is running, so
            # the test exercises cancelling an active poller.
            if len(endpoint_calls(calls, 18080)) >= 1:
                return httpx.Response(403, json={"code": CODE, "message": "denied"})
            return httpx.Response(404, json={"code": CODE, "message": "starting"})
        now += 0.1  # each egress poll drains the fake readiness clock
        return httpx.Response(404, json={"code": CODE, "message": "starting"})

    with pytest.raises(SandboxApiException) as caught:
        await Sandbox.create(
            "python:3.11",
            connection_config=ConnectionConfig(
                domain="localhost:8080",
                transport=httpx.MockTransport(handle),
                disable_metrics=True,
            ),
            ready_timeout=timedelta(seconds=10),
            health_check_polling_interval=timedelta(milliseconds=10),
            skip_health_check=True,
        )
    assert caught.value.status_code == 403
    # Let any leaked sibling coroutine betray itself before asserting.
    await asyncio.sleep(0.2)
    egress = endpoint_calls(calls, 18080)
    # At 0.1s of fake time per poll, spinning to the 10s shared deadline
    # would need ~100 egress requests; a cancelled loop stops after a couple.
    assert 1 <= len(egress) <= 3
    assert now < 10
    # The sibling is joined before create() cleans up: no endpoint request is
    # issued against the sandbox after its deletion.
    assert calls.count("/v1/sandboxes/sbx-created") == 1
    assert max(calls.index(path) for path in egress) < calls.index(
        "/v1/sandboxes/sbx-created"
    )


@pytest.mark.asyncio
async def test_async_create_sibling_cancellation_preserves_original_error():
    calls = []

    def handle(request):
        calls.append(request.url.path)
        if request.method == "DELETE":
            return httpx.Response(204)
        if request.method == "POST":
            return httpx.Response(202, json=CREATE_RESPONSE)
        if request.url.path.endswith("/44772"):
            return httpx.Response(
                403, json={"code": "ACCESS_DENIED", "message": "denied"}
            )
        return httpx.Response(404, json={"code": CODE, "message": "starting"})

    with pytest.raises(SandboxApiException) as caught:
        await Sandbox.create(
            "python:3.11",
            connection_config=ConnectionConfig(
                domain="localhost:8080",
                transport=httpx.MockTransport(handle),
                disable_metrics=True,
            ),
            ready_timeout=timedelta(seconds=10),
            health_check_polling_interval=timedelta(milliseconds=10),
            skip_health_check=True,
        )
    # The permanent execd failure surfaces, not the sibling's CancelledError
    # and not a readiness timeout from awaiting the retrying egress loop.
    assert caught.value.status_code == 403
    assert caught.value.error.code == "ACCESS_DENIED"
    # The sibling was genuinely mid-retry when the failure surfaced.
    assert endpoint_calls(calls, 18080)
    assert calls.count("/v1/sandboxes/sbx-created") == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("owned", [True, False], ids=["sdk-owned", "caller-owned"])
async def test_cancelled_create_rollback_releases_only_owned_transport(monkeypatch, owned):
    rollback_started = asyncio.Event()

    class TrackingTransport(httpx.MockTransport):
        close_calls = 0

        async def aclose(self):
            self.close_calls += 1
            await super().aclose()

    async def respond(request):
        if request.method == "POST" and request.url.path == "/v1/sandboxes":
            return httpx.Response(202, json=CREATE_RESPONSE)
        if request.method == "GET" and "/endpoints/" in request.url.path:
            return httpx.Response(400, json={"code": "TEST", "message": "endpoint unavailable"})
        if request.method == "DELETE" and request.url.path == "/v1/sandboxes/sbx-created":
            rollback_started.set()
            await asyncio.Future()
        raise AssertionError(f"Unexpected request: {request.method} {request.url.path}")

    transport = TrackingTransport(respond)
    if owned:
        monkeypatch.setattr(ConnectionConfig, "new_owned_transport", lambda _self, **_kwargs: transport)
    config = ConnectionConfig(transport=None if owned else transport, disable_metrics=True)
    task = asyncio.create_task(Sandbox.create("python:3.11", connection_config=config))
    try:
        await asyncio.wait_for(rollback_started.wait(), timeout=2)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert transport.close_calls == int(owned)
    finally:
        if not task.done():
            task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        if not transport.close_calls:
            await transport.aclose()


async def _cancel_create_while_waiting_for_endpoints(monkeypatch, delete_response):
    """Cancel Sandbox.create() through an anyio scope, as MCP does for a tool call.

    Returns whether the SDK-owned transport was closed.
    """
    waiting = asyncio.Event()
    closed = asyncio.Event()

    class SlowCloseTransport(httpx.MockTransport):
        async def aclose(self):
            await asyncio.sleep(0)
            closed.set()

    async def respond(request):
        await asyncio.sleep(0)
        if request.method == "POST":
            return httpx.Response(202, json=CREATE_RESPONSE)
        if request.method == "DELETE":
            assert request.url.path == "/v1/sandboxes/sbx-created"
            return await delete_response()
        waiting.set()
        return await asyncio.Future()

    monkeypatch.setattr(
        ConnectionConfig,
        "new_owned_transport",
        lambda _self, **_kwargs: SlowCloseTransport(respond),
    )
    config = ConnectionConfig(disable_metrics=True)
    with anyio.fail_after(5):
        async with anyio.create_task_group() as group:

            async def create():
                await Sandbox.create("python:3.11", connection_config=config)

            group.start_soon(create)
            await waiting.wait()
            group.cancel_scope.cancel()
    return closed.is_set()


@pytest.mark.asyncio
async def test_create_cancelled_by_anyio_scope_kills_sandbox(monkeypatch):
    deleted = []

    async def delete_response():
        deleted.append(True)
        return httpx.Response(204)

    closed = await _cancel_create_while_waiting_for_endpoints(monkeypatch, delete_response)

    assert deleted == [True]
    assert closed


@pytest.mark.asyncio
async def test_create_rollback_gives_up_on_stuck_kill(monkeypatch, caplog):
    monkeypatch.setattr("opensandbox.sandbox._ROLLBACK_TIMEOUT_SECONDS", 0.05)

    async def delete_response():
        return await asyncio.Future()

    closed = await _cancel_create_while_waiting_for_endpoints(monkeypatch, delete_response)

    assert closed
    assert "Failed to clean up sandbox sbx-created" in caplog.text
