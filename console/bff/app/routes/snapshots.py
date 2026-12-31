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
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Request

from app.config import get_settings
from app.deps import get_session_payload, require_tenant_session
from app.image_catalog import actor_label
from app.lifecycle import LifecycleClient
from app.query_params import forwarded_query_params
from app.routes.proxy_utils import passthrough_json
from app.routes.session_keys import tenant_api_key, tenant_namespace_for_session
from app.snapshot_records import (
    SnapshotRecordError,
    catalog_image_for_ready_snapshot,
    enrich_snapshot_response,
    forget_snapshot_if_deleted,
)

router = APIRouter(prefix="/snapshots", tags=["snapshots"])


@router.get("")
async def list_snapshots(
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> Any:
    require_tenant_session(payload)
    client = LifecycleClient(get_settings())
    resp = await client.request(
        tenant_api_key(payload),
        "GET",
        "/snapshots",
        params=forwarded_query_params(request),
    )
    data = await passthrough_json(resp)
    if isinstance(data, dict):
        return await asyncio.to_thread(
            enrich_snapshot_response,
            data,
            namespace=tenant_namespace_for_session(payload),
        )
    return data


@router.get("/{snapshot_id}")
async def get_snapshot(
    snapshot_id: str,
    payload: dict = Depends(get_session_payload),
) -> Any:
    require_tenant_session(payload)
    client = LifecycleClient(get_settings())
    resp = await client.request(tenant_api_key(payload), "GET", f"/snapshots/{snapshot_id}")
    data = await passthrough_json(resp)
    if isinstance(data, dict):
        return await asyncio.to_thread(
            enrich_snapshot_response,
            data,
            namespace=tenant_namespace_for_session(payload),
        )
    return data


@router.post("/{snapshot_id}/catalog-image")
async def snapshot_catalog_image(
    snapshot_id: str,
    payload: dict = Depends(get_session_payload),
) -> Any:
    require_tenant_session(payload)
    client = LifecycleClient(get_settings())
    resp = await client.request(tenant_api_key(payload), "GET", f"/snapshots/{snapshot_id}")
    data = await passthrough_json(resp)
    if not isinstance(data, dict):
        return data
    enriched = await asyncio.to_thread(
        enrich_snapshot_response,
        data,
        namespace=tenant_namespace_for_session(payload),
    )
    try:
        return await asyncio.to_thread(
            catalog_image_for_ready_snapshot,
            enriched,
            actor=actor_label(payload),
            maintainer=str(payload.get("tenant") or ""),
        )
    except SnapshotRecordError as exc:
        raise HTTPException(status_code=exc.status_code, detail={"code": exc.code, "message": exc.message}) from exc


@router.delete("/{snapshot_id}")
async def delete_snapshot(
    snapshot_id: str,
    payload: dict = Depends(get_session_payload),
) -> Any:
    require_tenant_session(payload)
    client = LifecycleClient(get_settings())
    resp = await client.request(tenant_api_key(payload), "DELETE", f"/snapshots/{snapshot_id}")
    data = await passthrough_json(resp)
    await asyncio.to_thread(forget_snapshot_if_deleted, snapshot_id, data)
    return data
