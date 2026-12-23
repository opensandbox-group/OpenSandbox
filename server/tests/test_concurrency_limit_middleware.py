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
import sys
from unittest.mock import MagicMock

import httpx
import pytest
from fastapi import FastAPI, Response

from opensandbox_server import cli
from opensandbox_server.config import AppConfig, RuntimeConfig, ServerConfig
from opensandbox_server.middleware.concurrency_limit import (
    CONCURRENCY_LIMIT_ERROR_CODE,
    ConcurrencyLimitMiddleware,
)
from opensandbox_server.middleware.date_header import DateHeaderMiddleware
from opensandbox_server.middleware.http_metrics import HttpMetricsMiddleware
from opensandbox_server.middleware.request_id import RequestIdMiddleware


def _build_test_app(limit: int | None):
    entered = asyncio.Event()
    release = asyncio.Event()
    in_handler = 0

    class _DateFastAPI(FastAPI):
        def build_middleware_stack(self):
            return DateHeaderMiddleware(super().build_middleware_stack())

    app = _DateFastAPI()
    if limit is not None:
        app.add_middleware(ConcurrencyLimitMiddleware, limit=limit)
    app.add_middleware(HttpMetricsMiddleware)

    @app.get("/health")
    async def health():
        return {"status": "healthy"}

    @app.get("/version")
    async def version():
        return {"version": "0.1.0-test"}

    @app.get("/health-extra")
    async def health_extra():
        return {"ok": True}

    @app.get("/slow")
    async def slow():
        nonlocal in_handler
        in_handler += 1
        if limit is None or in_handler >= limit:
            entered.set()
        try:
            await release.wait()
            return {"ok": True}
        finally:
            in_handler -= 1

    @app.patch("/update")
    async def update():
        return Response(status_code=503, headers={"Retry-After": "15"})

    @app.get("/boom")
    async def boom():
        raise RuntimeError("boom")

    return app, entered, release


@pytest.mark.asyncio
async def test_concurrency_limit_exempts_health_and_version_when_saturated():
    app, entered, release = _build_test_app(limit=2)
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        slow_tasks = [
            asyncio.create_task(client.get("/slow")),
            asyncio.create_task(client.get("/slow")),
        ]
        await asyncio.wait_for(entered.wait(), timeout=2.0)

        # /update also returns 503, but its own Retry-After is 15 seconds once admitted.
        rejected = await client.patch("/update")
        assert rejected.status_code == 503
        assert rejected.json()["code"] == CONCURRENCY_LIMIT_ERROR_CODE
        assert "date" in rejected.headers
        assert rejected.headers["retry-after"] == "1"

        # Prefix-similar routes must NOT bypass the concurrency limit.
        spoofed = await client.get("/health-extra")
        assert spoofed.status_code == 503
        assert spoofed.json()["code"] == CONCURRENCY_LIMIT_ERROR_CODE

        # Health and version probes stay exempt even while saturated.
        health_resp = await client.get("/health")
        assert health_resp.status_code == 200
        assert health_resp.json() == {"status": "healthy"}

        version_resp = await client.get("/version")
        assert version_resp.status_code == 200
        assert version_resp.json() == {"version": "0.1.0-test"}

        release.set()
        results = await asyncio.gather(*slow_tasks)
        assert [r.status_code for r in results] == [200, 200]

        # Slots are released after completion.
        follow_up = await client.get("/slow")
        assert follow_up.status_code == 200
        assert "retry-after" not in follow_up.headers

        # An admitted handler can return its own backoff policy.
        downstream = await client.patch("/update")
        assert downstream.status_code == 503
        assert downstream.headers["retry-after"] == "15"


@pytest.mark.asyncio
async def test_concurrency_limit_releases_slot_on_handler_exception():
    app, _, release = _build_test_app(limit=1)
    release.set()
    transport = httpx.ASGITransport(app=app, raise_app_exceptions=False)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        boom_resp = await client.get("/boom")
        assert boom_resp.status_code == 500

        follow_up = await client.get("/slow")
        assert follow_up.status_code == 200


@pytest.mark.asyncio
async def test_concurrency_limit_none_disables_cap():
    app, _, release = _build_test_app(limit=None)
    app.add_middleware(ConcurrencyLimitMiddleware, limit=None)
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        tasks = [asyncio.create_task(client.get("/slow")) for _ in range(5)]
        await asyncio.sleep(0.05)
        release.set()
        results = await asyncio.gather(*tasks)
        assert [r.status_code for r in results] == [200] * 5


@pytest.mark.asyncio
async def test_concurrency_limit_503_recorded_by_http_metrics(monkeypatch):
    recorded: list[dict] = []
    monkeypatch.setattr(
        "opensandbox_server.middleware.http_metrics.record_http_request_duration",
        lambda **kwargs: recorded.append(kwargs),
    )

    app, entered, release = _build_test_app(limit=1)
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        first = asyncio.create_task(client.get("/slow"))
        await asyncio.wait_for(entered.wait(), timeout=2.0)

        rejected = await client.get("/slow")
        assert rejected.status_code == 503
        assert any(
            m["status_code"] == 503 and m["method"] == "GET" and m["route"] == "unknown"
            for m in recorded
        )

        release.set()
        assert (await first).status_code == 200


def test_cli_main_does_not_pass_limit_concurrency_to_uvicorn(monkeypatch):
    cfg = AppConfig(
        server=ServerConfig(limit_concurrency=1024),
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:latest"),
    )
    run_mock = MagicMock()
    monkeypatch.setattr(cli, "load_config", lambda: cfg)
    monkeypatch.setattr(cli, "configure_logging", lambda _log: {"version": 1})
    monkeypatch.setattr(cli.uvicorn, "run", run_mock)
    monkeypatch.setattr(sys, "argv", ["opensandbox-server"])

    cli.main()

    run_mock.assert_called_once()
    assert "limit_concurrency" not in run_mock.call_args.kwargs


def test_app_wires_concurrency_limit_middleware_between_metrics_and_request_id():
    from opensandbox_server.main import app, app_config

    if app_config.server.limit_concurrency is None:
        pytest.skip("default test config disables limit_concurrency")

    classes: list[object] = [m.cls for m in app.user_middleware]
    assert HttpMetricsMiddleware in classes
    assert ConcurrencyLimitMiddleware in classes
    assert RequestIdMiddleware in classes
    # user_middleware is stored outermost-first in Starlette (index 0 runs first).
    assert classes.index(HttpMetricsMiddleware) < classes.index(ConcurrencyLimitMiddleware)
    assert classes.index(ConcurrencyLimitMiddleware) < classes.index(RequestIdMiddleware)
