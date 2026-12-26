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

from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Request, status

from app.config import get_settings
from app.deps import get_session_payload, require_admin_session
from app.lifecycle import LifecycleClient
from app.query_params import forwarded_query_params
from app.routes.proxy_utils import passthrough_json
from app.tenants import TenantRecord, get_tenant_by_name

router = APIRouter(prefix="/pools", tags=["pools"])


def _pool_tenant(tenant: str, namespace: str, payload: dict = Depends(get_session_payload)) -> TenantRecord:
    require_admin_session(payload)
    record = get_tenant_by_name(get_settings().tenants_toml_path, tenant)
    if record is None or record.namespace != namespace:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={"code": "POOL_TENANT_CHANGED", "message": "Tenant configuration changed. Reload the Pools page."},
        )
    return record


async def _pool_proxy(tenant: TenantRecord, method: str, path: str, **kwargs: Any) -> Any:
    client = LifecycleClient(get_settings())
    for api_key in tenant.api_keys or (tenant.api_key,):
        resp = await client.request(api_key, method, path, **kwargs)
        if resp.status_code not in (401, 403):
            return await passthrough_json(resp)
    raise HTTPException(
        status_code=status.HTTP_403_FORBIDDEN,
        detail={"code": "POOL_TENANT_FORBIDDEN", "message": "The lifecycle server rejected this tenant's keys."},
    )


@router.get("")
async def list_pools(
    request: Request,
    tenant: TenantRecord = Depends(_pool_tenant),
) -> Any:
    params = forwarded_query_params(request, exclude={"tenant", "namespace"})
    return await _pool_proxy(tenant, "GET", "/pools", params=params)


@router.post("")
async def create_pool(
    body: dict[str, Any],
    tenant: TenantRecord = Depends(_pool_tenant),
) -> Any:
    return await _pool_proxy(tenant, "POST", "/pools", json_body=body)


@router.get("/{pool_name}")
async def get_pool(
    pool_name: str,
    tenant: TenantRecord = Depends(_pool_tenant),
) -> Any:
    return await _pool_proxy(tenant, "GET", f"/pools/{pool_name}")


@router.put("/{pool_name}")
async def update_pool(
    pool_name: str,
    body: dict[str, Any],
    tenant: TenantRecord = Depends(_pool_tenant),
) -> Any:
    return await _pool_proxy(tenant, "PUT", f"/pools/{pool_name}", json_body=body)


@router.delete("/{pool_name}")
async def delete_pool(
    pool_name: str,
    tenant: TenantRecord = Depends(_pool_tenant),
) -> Any:
    return await _pool_proxy(tenant, "DELETE", f"/pools/{pool_name}")
