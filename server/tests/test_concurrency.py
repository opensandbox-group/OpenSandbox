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
from unittest.mock import AsyncMock, Mock

import httpx
import pytest
from fastapi import FastAPI
from starlette.responses import PlainTextResponse, StreamingResponse

from opensandbox_server import cli
from opensandbox_server.main import app, app_config
from opensandbox_server.middleware.concurrency import ConcurrencyLimitMiddleware


def test_server_applies_limit_after_uvicorn_dispatch(monkeypatch):
    run = Mock()
    monkeypatch.setattr(sys, "argv", ["opensandbox-server"])
    monkeypatch.setattr(cli, "load_config", lambda: app_config)
    monkeypatch.setattr(cli, "configure_logging", lambda _: {})
    monkeypatch.setattr(cli.uvicorn, "run", run)
    cli.main()

    assert run.call_args.kwargs.get("limit_concurrency") is None
    limits = [
        m.kwargs["limit"] for m in app.user_middleware if m.cls is ConcurrencyLimitMiddleware
    ]
    assert limits == [app_config.server.limit_concurrency]


@pytest.mark.asyncio
async def test_stream_holds_capacity_until_body_finishes():
    started = asyncio.Event()
    finish = asyncio.Event()
    api = FastAPI()
    api.add_middleware(ConcurrencyLimitMiddleware, limit=1)

    @api.get("/stream")
    async def stream():
        async def body():
            yield b"first"
            started.set()
            await finish.wait()
            yield b"last"

        return StreamingResponse(body())

    @api.get("/{path}")
    async def echo(path: str):
        return path

    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=api), base_url="http://test") as client:
        task = asyncio.create_task(client.get("/stream"))
        try:
            await asyncio.wait_for(started.wait(), timeout=5)
            assert (await client.get("/health?probe=ready")).json() == "health"
            assert (await client.get("/version")).json() == "version"
            for path in ("/work", "/healthcheck", "/version/extra", "/docs"):
                response = await client.get(path)
                assert response.status_code == 503
                assert response.text == "Service Unavailable"
                assert response.headers["connection"] == "close"
            assert (await client.post("/health")).status_code == 503
        finally:
            finish.set()
            response = await task
        assert response.content == b"firstlast"
        assert (await client.get("/work")).status_code == 200


@pytest.mark.asyncio
@pytest.mark.parametrize("scope_type", ["http", "websocket"])
async def test_cancelled_request_releases_capacity(scope_type):
    started = asyncio.Event()

    async def hold(scope, receive, send):
        if scope["path"] == "/hold":
            started.set()
            await asyncio.Event().wait()
        else:
            await PlainTextResponse("ok")(scope, receive, send)

    limited = ConcurrencyLimitMiddleware(hold, limit=1)
    scope = {"type": scope_type, "path": "/hold"}
    if scope_type == "http":
        scope["method"] = "GET"
    task = asyncio.create_task(limited(scope, AsyncMock(), AsyncMock()))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=limited), base_url="http://test") as client:
        try:
            await asyncio.wait_for(started.wait(), timeout=5)
            assert (await client.get("/work")).status_code == 503
        finally:
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task
        assert (await client.get("/work")).status_code == 200


@pytest.mark.asyncio
async def test_application_error_releases_capacity():
    async def broken(scope, receive, send):
        raise RuntimeError("failed request")

    limited = ConcurrencyLimitMiddleware(broken, limit=1)
    transport = httpx.ASGITransport(app=limited)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
        for _ in range(2):
            with pytest.raises(RuntimeError, match="failed request"):
                await client.get("/work")
