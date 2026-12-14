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
"""Regression tests for httpx client and transport cleanup across Sandbox and SandboxManager."""

from __future__ import annotations

import inspect
from datetime import timedelta
from typing import Any

import httpx
import pytest

from opensandbox._httpx import (
    NonClosingAsyncTransport,
    NonClosingSyncTransport,
    non_closing_async_transport,
    non_closing_sync_transport,
)
from opensandbox.adapters.factory import AdapterFactory
from opensandbox.config import ConnectionConfig
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxInternalException,
    SandboxReadyTimeoutException,
)
from opensandbox.manager import SandboxManager
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedWorkspaceSpec,
)
from opensandbox.sandbox import Sandbox
from opensandbox.sync.adapters.factory import AdapterFactorySync
from opensandbox.sync.manager import SandboxManagerSync
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.transport import RetryAsyncTransport, RetryPolicy, RetrySyncTransport

SANDBOX_ID = "sbx-lifecycle-test"
SESSION_ID = "12345678-1234-5678-1234-567812345678"
CREATE_BODY = {
    "id": SANDBOX_ID,
    "status": {"state": "Running"},
    "createdAt": "2026-01-02T03:04:05Z",
    "entrypoint": ["tail", "-f", "/dev/null"],
}
INFO_BODY = {
    **CREATE_BODY,
    "image": {"uri": "python:3.11"},
    "expiresAt": "2026-01-02T04:04:05Z",
}


class _CountingAsyncTransport(httpx.AsyncBaseTransport):
    def __init__(self, handler: Any) -> None:
        self._handler, self.close_count, self.requests = handler, 0, []

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        if self.close_count > 0:
            raise RuntimeError("transport already closed")
        self.requests.append((request.method, request.url.path))
        return self._handler(request)

    async def aclose(self) -> None:
        self.close_count += 1


class _CountingSyncTransport(httpx.BaseTransport):
    def __init__(self, handler: Any) -> None:
        self._handler, self.close_count, self.requests = handler, 0, []

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        if self.close_count > 0:
            raise RuntimeError("transport already closed")
        self.requests.append((request.method, request.url.path))
        return self._handler(request)

    def close(self) -> None:
        self.close_count += 1


def _handler(
    *,
    fail_create: bool = False,
    fail_endpoint: bool = False,
    fail_resume: bool = False,
    fail_ping: bool = False,
    fail_session_delete_once: bool = False,
) -> Any:
    err = {"code": "INVALID", "message": "failed"}
    session_delete_failures = 1 if fail_session_delete_once else 0

    def handle(req: httpx.Request) -> httpx.Response:
        nonlocal session_delete_failures
        path, method = req.url.path, req.method
        if method == "POST" and path.endswith("/sandboxes"):
            return httpx.Response(400, json=err) if fail_create else httpx.Response(202, json=CREATE_BODY)
        if method == "POST" and path.endswith("/resume"):
            return httpx.Response(400, json=err) if fail_resume else httpx.Response(202)
        if method == "DELETE" and path == f"/v1/isolated/session/{SESSION_ID}":
            if session_delete_failures > 0:
                session_delete_failures -= 1
                return httpx.Response(503, json={"code": "UNAVAILABLE", "message": "try again"})
            return httpx.Response(204)
        if method == "DELETE" and f"/sandboxes/{SANDBOX_ID}" in path:
            return httpx.Response(204)
        if method == "GET" and path == f"/v1/isolated/session/{SESSION_ID}/files/download":
            return httpx.Response(200, content=b"still-alive")
        if method == "GET" and path.endswith(f"/sandboxes/{SANDBOX_ID}"):
            return httpx.Response(200, json=INFO_BODY)
        if method == "GET" and "/endpoints/" in path:
            if fail_endpoint:
                return httpx.Response(400, json=err)
            return httpx.Response(200, json={"endpoint": f"localhost:{path.rsplit('/', 1)[-1]}", "headers": {}})
        if path == "/ping":
            return httpx.Response(503 if fail_ping else 200)
        if method == "POST" and path == "/v1/isolated/session":
            return httpx.Response(201, json={"session_id": SESSION_ID, "created_at": "2026-01-02T03:04:05Z"})
        return httpx.Response(200, json={})

    return handle


async def _run(value: Any) -> Any:
    return await value if inspect.isawaitable(value) else value


def _env(sync: bool) -> tuple[Any, Any, Any, Any, Any, Any]:
    if sync:
        return SandboxSync, SandboxManagerSync, ConnectionConfigSync, AdapterFactorySync, _CountingSyncTransport, RetrySyncTransport
    return Sandbox, SandboxManager, ConnectionConfig, AdapterFactory, _CountingAsyncTransport, RetryAsyncTransport


def _track_clients(monkeypatch: pytest.MonkeyPatch, sync: bool) -> list[Any]:
    client_cls = httpx.Client if sync else httpx.AsyncClient
    created: list[Any] = []
    orig_init = client_cls.__init__

    def spy_init(self: Any, *args: Any, **kwargs: Any) -> None:
        orig_init(self, *args, **kwargs)
        created.append(self)

    monkeypatch.setattr(client_cls, "__init__", spy_init)
    return created


def _patch_owned(
    monkeypatch: pytest.MonkeyPatch, sync: bool, *, wrap_retry: bool = True, **handler_kw: Any
) -> Any:
    _, _, cfg_cls, _, transport_cls, retry_cls = _env(sync)
    inner = transport_cls(_handler(**handler_kw))
    monkeypatch.setattr(
        cfg_cls,
        "new_owned_transport",
        lambda self, **_kw: retry_cls(inner, self.retry_policy, owns_inner=True) if wrap_retry else inner,
    )
    return inner


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_non_closing_transport_proxy(sync: bool) -> None:
    wrap_fn = non_closing_sync_transport if sync else non_closing_async_transport
    proxy_cls = NonClosingSyncTransport if sync else NonClosingAsyncTransport
    client_cls = httpx.Client if sync else httpx.AsyncClient
    transport_cls = _CountingSyncTransport if sync else _CountingAsyncTransport

    assert wrap_fn(None) is None
    inner = transport_cls(lambda _req: httpx.Response(200, text="ok"))
    wrapped = wrap_fn(inner)
    assert isinstance(wrapped, proxy_cls)
    assert wrapped.inner is inner
    assert wrap_fn(wrapped) is wrapped

    client = client_cls(transport=wrapped)
    assert (await _run(client.get("http://example.test/ping"))).status_code == 200
    assert not client.is_closed
    await _run(client.close() if sync else client.aclose())
    assert client.is_closed
    assert inner.close_count == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_sandbox_close_owned_and_shared_transport(
    monkeypatch: pytest.MonkeyPatch, sync: bool
) -> None:
    sb_cls, _, cfg_cls, _, transport_cls, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    inner = _patch_owned(monkeypatch, sync)

    sb = await _run(sb_cls.create(image="python:3.11", connection_config=cfg_cls(protocol="http", disable_metrics=True)))
    assert len(created) == 10 and all(not c.is_closed for c in created)
    await _run(sb.close())
    assert all(c.is_closed for c in created) and inner.close_count == 1
    await _run(sb.close())  # idempotent

    # Caller-supplied shared transport stays open and usable across sandboxes.
    shared = transport_cls(_handler())
    cfg = cfg_cls(protocol="http", transport=shared, disable_metrics=True)
    sb1 = await _run(sb_cls.create(image="python:3.11", connection_config=cfg))
    sb1_clients = created[10:]
    assert len(sb1_clients) == 10
    await _run(sb1.close())
    assert all(c.is_closed for c in sb1_clients) and shared.close_count == 0

    sb2 = await _run(sb_cls.create(image="python:3.11", connection_config=cfg))
    assert await _run(sb2.is_healthy()) is True
    await _run(sb2.close())
    assert all(c.is_closed for c in created) and shared.close_count == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_sandbox_template_connect_resume_and_derived_adapters_closed(
    monkeypatch: pytest.MonkeyPatch, sync: bool
) -> None:
    sb_cls, _, cfg_cls, _, transport_cls, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    shared = transport_cls(_handler())
    cfg = cfg_cls(protocol="http", transport=shared, disable_metrics=True)

    sb_tpl = await _run(sb_cls.create_from_template("tpl-1", timeout=timedelta(minutes=5), connection_config=cfg))
    sb_conn = await _run(sb_cls.connect(SANDBOX_ID, connection_config=cfg))
    sb_res = await _run(sb_cls.resume(SANDBOX_ID, connection_config=cfg))

    id_fs = sb_conn.files_with_identity(1000, 1000)
    req = CreateIsolatedSessionRequest(workspace=IsolatedWorkspaceSpec(path="/tmp"))
    s_del = await _run(sb_conn.isolation.create(req))
    del_fs = s_del.files
    await _run(s_del.delete())
    assert del_fs._httpx_client.is_closed

    s_kept = await _run(sb_conn.isolation.create(req))
    kept_fs = s_kept.files
    assert not kept_fs._httpx_client.is_closed and not id_fs._httpx_client.is_closed

    for sb in (sb_tpl, sb_conn, sb_res):
        await _run(sb.close())
    assert all(c.is_closed for c in created)
    assert id_fs._httpx_client.is_closed and kept_fs._httpx_client.is_closed
    assert shared.close_count == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_isolated_session_failed_delete_preserves_cached_files_client(
    monkeypatch: pytest.MonkeyPatch, sync: bool
) -> None:
    sb_cls, _, cfg_cls, _, transport_cls, _ = _env(sync)
    shared = transport_cls(_handler(fail_session_delete_once=True))
    cfg = cfg_cls(
        protocol="http",
        transport=shared,
        retry_policy=RetryPolicy.disabled(),
        disable_metrics=True,
    )
    sb = await _run(sb_cls.connect(SANDBOX_ID, connection_config=cfg))
    session = await _run(
        sb.isolation.create(CreateIsolatedSessionRequest(workspace=IsolatedWorkspaceSpec(path="/tmp")))
    )
    files = session.files

    with pytest.raises(SandboxApiException):
        await _run(session.delete())

    # Remote session is still alive, so cached files adapter must stay open and usable.
    assert session.files is files
    assert not files._httpx_client.is_closed
    assert await _run(session.files.read_bytes("/tmp/a.txt")) == b"still-alive"

    # Subsequent successful delete closes the cached filesystem client without closing transport.
    await _run(session.delete())
    assert files._httpx_client.is_closed
    assert shared.close_count == 0
    await _run(sb.close())
    assert shared.close_count == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize("method", ["create", "connect", "resume"])
async def test_sandbox_late_factory_failure_closes_previously_created_clients(
    monkeypatch: pytest.MonkeyPatch, sync: bool, method: str
) -> None:
    sb_cls, _, cfg_cls, factory_cls, _, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    inner = _patch_owned(monkeypatch, sync)
    monkeypatch.setattr(
        factory_cls,
        "create_diagnostics_service",
        lambda self: (_ for _ in ()).throw(RuntimeError("diag boom")),
    )
    cfg = cfg_cls(protocol="http", retry_policy=RetryPolicy.disabled(), disable_metrics=True)

    with pytest.raises(SandboxInternalException, match="diag boom"):
        if method == "create":
            await _run(sb_cls.create(image="python:3.11", connection_config=cfg))
        else:
            await _run(getattr(sb_cls, method)(SANDBOX_ID, connection_config=cfg))

    # sandbox (1) + egress (1) + filesystem (1) + command (2) + health (1) + metrics (1) = 7
    assert len(created) == 7
    assert all(c.is_closed for c in created)
    assert inner.close_count == 1
    assert any(m == "DELETE" for m, _ in inner.requests) is (method == "create")


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize(
    ("phase", "expected_clients", "expect_kill"),
    [("create", 1, False), ("endpoint", 1, True), ("ready", 10, True)],
)
async def test_sandbox_create_failure_closes_clients_and_owned_transport(
    monkeypatch: pytest.MonkeyPatch, sync: bool, phase: str, expected_clients: int, expect_kill: bool
) -> None:
    sb_cls, _, cfg_cls, _, _, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    inner = _patch_owned(
        monkeypatch, sync, fail_create=(phase == "create"), fail_endpoint=(phase == "endpoint"), fail_ping=(phase == "ready")
    )
    cfg = cfg_cls(protocol="http", retry_policy=RetryPolicy.disabled(), disable_metrics=True)
    exc_cls = SandboxReadyTimeoutException if phase == "ready" else SandboxApiException
    with pytest.raises(exc_cls):
        await _run(
            sb_cls.create(
                image="python:3.11",
                connection_config=cfg,
                ready_timeout=timedelta(milliseconds=50),
                health_check_polling_interval=timedelta(milliseconds=10),
            )
        )
    assert len(created) == expected_clients and all(c.is_closed for c in created)
    assert inner.close_count == 1
    assert any(method == "DELETE" for method, _ in inner.requests) is expect_kill


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
@pytest.mark.parametrize("method", ["connect", "resume"])
@pytest.mark.parametrize("phase", ["early", "ready"])
async def test_sandbox_connect_resume_failure_closes_clients(
    monkeypatch: pytest.MonkeyPatch, sync: bool, method: str, phase: str
) -> None:
    sb_cls, _, cfg_cls, _, transport_cls, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    shared = transport_cls(
        _handler(
            fail_endpoint=(method == "connect" and phase == "early"),
            fail_resume=(method == "resume" and phase == "early"),
            fail_ping=(phase == "ready"),
        )
    )
    cfg = cfg_cls(protocol="http", transport=shared, retry_policy=RetryPolicy.disabled(), disable_metrics=True)
    exc_cls = SandboxReadyTimeoutException if phase == "ready" else SandboxApiException
    timeout_kw = "connect_timeout" if method == "connect" else "resume_timeout"
    with pytest.raises(exc_cls):
        await _run(
            getattr(sb_cls, method)(
                SANDBOX_ID,
                connection_config=cfg,
                **{timeout_kw: timedelta(milliseconds=50)},
                health_check_polling_interval=timedelta(milliseconds=10),
            )
        )
    assert len(created) == (1 if phase == "early" else 10)
    assert all(c.is_closed for c in created) and shared.close_count == 0


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_sandbox_validation_and_close_fault_tolerance(
    monkeypatch: pytest.MonkeyPatch, sync: bool
) -> None:
    sb_cls, _, cfg_cls, _, _, _ = _env(sync)
    monkeypatch.setattr(cfg_cls, "new_owned_transport", lambda self, **_kw: (_ for _ in ()).throw(AssertionError("leaked")))
    with pytest.raises(InvalidArgumentException):
        await _run(sb_cls.create(image="python:3.11", inherit_snapshot_resources=True))

    created = _track_clients(monkeypatch, sync)
    inner = _patch_owned(monkeypatch, sync, wrap_retry=False)
    sb = await _run(sb_cls.create(image="python:3.11", connection_config=cfg_cls(protocol="http", disable_metrics=True)))
    if sync:
        monkeypatch.setattr(sb._health_service, "close", lambda: (_ for _ in ()).throw(RuntimeError("boom")))
    else:
        async def _boom() -> None:
            raise RuntimeError("boom")
        monkeypatch.setattr(sb._health_service, "aclose", _boom)

    await _run(sb.close())
    assert sum(1 for c in created if c.is_closed) == len(created) - 1
    assert inner.close_count == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("sync", [False, True], ids=["async", "sync"])
async def test_manager_close_and_create_failure(
    monkeypatch: pytest.MonkeyPatch, sync: bool
) -> None:
    _, mgr_cls, cfg_cls, factory_cls, transport_cls, _ = _env(sync)
    created = _track_clients(monkeypatch, sync)
    inner = _patch_owned(monkeypatch, sync)

    mgr = await _run(mgr_cls.create(cfg_cls(protocol="http")))
    assert len(created) == 2 and all(not c.is_closed for c in created)
    await _run(mgr.close())
    assert all(c.is_closed for c in created) and inner.close_count == 1

    # Caller-supplied shared transport stays open and reusable.
    shared = transport_cls(_handler())
    cfg = cfg_cls(protocol="http", transport=shared)
    mgr1 = await _run(mgr_cls.create(cfg))
    await _run(mgr1.close())
    assert shared.close_count == 0
    mgr2 = await _run(mgr_cls.create(cfg))
    assert (await _run(mgr2.get_sandbox_info(SANDBOX_ID))).id == SANDBOX_ID
    await _run(mgr2.close())
    assert all(c.is_closed for c in created) and shared.close_count == 0

    # Partial creation failure closes already-created adapter and owned transport.
    inner2 = _patch_owned(monkeypatch, sync, wrap_retry=False)
    monkeypatch.setattr(
        factory_cls, "create_diagnostics_service", lambda self: (_ for _ in ()).throw(RuntimeError("diag boom"))
    )
    before = len(created)
    with pytest.raises(RuntimeError, match="diag boom"):
        await _run(mgr_cls.create(cfg_cls(protocol="http")))
    assert len(created) == before + 1 and created[-1].is_closed and inner2.close_count == 1
