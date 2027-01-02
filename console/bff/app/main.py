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

from __future__ import annotations

import asyncio
from contextlib import asynccontextmanager

import httpx
from fastapi import FastAPI
from fastapi.middleware.cors import CORSMiddleware

from app.config import get_settings
from app.history import reconcile
from app.history.store import close_history_pool, init_history_pool
from app.image_catalog import init_image_catalog
from app.lifecycle import LifecycleClient, bind_http_client
from app.origin import OriginCheckMiddleware
from app.platform_settings import init_platform_settings
from app.routes import admin, auth, build_contexts, history, images, platform, pools, sandboxes, shell, snapshots

_history_poll_task: asyncio.Task[None] | None = None


def _validate_config() -> None:
    settings = get_settings()
    if not settings.tenants_toml_path:
        raise RuntimeError("TENANTS_TOML_PATH is required")
    if not settings.bff_session_secret or not settings.bff_admin_token:
        raise RuntimeError("BFF_SESSION_SECRET and BFF_ADMIN_TOKEN are required")
    # Reject wildcard CORS before the process serves credentialed cookies.
    _ = settings.cors_origins_list


@asynccontextmanager
async def lifespan(_app: FastAPI):
    global _history_poll_task
    _validate_config()
    settings = get_settings()
    init_history_pool(settings)
    init_platform_settings(settings)
    init_image_catalog(settings)
    client = httpx.AsyncClient(timeout=settings.bff_http_timeout_seconds)
    bind_http_client(client)
    _history_poll_task = asyncio.create_task(reconcile.poll_forever(settings))
    try:
        yield
    finally:
        if _history_poll_task is not None:
            _history_poll_task.cancel()
            try:
                await _history_poll_task
            except asyncio.CancelledError:
                pass
            _history_poll_task = None
        bind_http_client(None)
        await client.aclose()
        close_history_pool()


app = FastAPI(title="OpenSandbox Console BFF", version="0.1.0", lifespan=lifespan)


@app.get("/health")
async def health() -> dict[str, str]:
    return {"status": "ok"}


@app.get("/api/version")
async def version() -> dict:
    client = LifecycleClient(get_settings())
    return await client.get_version()


settings = get_settings()
app.add_middleware(OriginCheckMiddleware)
app.add_middleware(
    CORSMiddleware,
    allow_origins=settings.cors_origins_list,
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

api = FastAPI()
api.include_router(auth.router)
api.include_router(sandboxes.router)
api.include_router(shell.router)
api.include_router(snapshots.router)
api.include_router(pools.router)
api.include_router(admin.router)
api.include_router(history.router)
api.include_router(images.router)
api.include_router(build_contexts.router)
api.include_router(platform.router)
api.include_router(platform.admin_router)
app.mount("/api", api)
