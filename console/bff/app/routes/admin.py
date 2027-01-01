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
from datetime import datetime, timezone
from typing import Any

from fastapi import APIRouter, Depends, HTTPException, Request, status

from app.config import get_settings
from app.deps import get_session_payload, require_admin_session
from app.lifecycle import LifecycleClient
from app.k8s_platform import probe_platform_deployment
from app.k8s_probe import probe_node_agent
from app.k8s_resources import list_events, list_workloads
from app.monitor_context import sandbox_monitor_response
from app.nodeagent_archive import fetch_archive_logs
from app.query_params import forwarded_query_params, parse_archive_max_bytes, parse_query_int
from app.history import tasks as history_tasks
from app.image_catalog import actor_label
from app.routes.proxy_utils import passthrough_json
from app.routes.admin_proxy import admin_get_sandbox, admin_lifecycle_request
from app.routes.session_keys import api_key_for_tenant_name, tenant_namespace_for_name
from app.snapshot_records import (
    SnapshotRecordError,
    catalog_image_for_ready_snapshot,
    enrich_snapshot_response,
    forget_snapshot_if_deleted,
    remember_created_snapshot,
    split_snapshot_create_body,
)
from app.runtime import aggregate_runtime_stats, attach_runtime_summary
from app.tenants import load_tenants

router = APIRouter(prefix="/admin", tags=["admin"])

# Lifecycle rejects pageSize above 200. The admin list forwards one page per tenant;
# runtime stats walk every page up to this cap.
_UPSTREAM_PAGE_SIZE = 200
_MAX_UPSTREAM_PAGES = 50


def _query_int(raw: str | None, default: int, name: str, *, maximum: int | None = None) -> int:
    if raw is None or raw == "":
        value = default
    else:
        try:
            value = int(raw)
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={"code": "INVALID_QUERY", "message": f"{name} must be an integer"},
            ) from exc
    if value < 1 or (maximum is not None and value > maximum):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={"code": "INVALID_QUERY", "message": f"{name} is out of range"},
        )
    return value


def _upstream_failure(tenant_name: str, exc: HTTPException) -> dict[str, str]:
    detail = exc.detail if isinstance(exc.detail, dict) else {}
    return {
        "tenant": tenant_name,
        "code": str(detail.get("code") or "UPSTREAM_ERROR"),
        "message": str(detail.get("message") or exc.detail),
    }


def _response_failure(tenant_name: str, resp: Any) -> dict[str, str]:
    try:
        body = resp.json()
    except Exception:
        body = {"code": "UPSTREAM_ERROR", "message": resp.text or resp.reason_phrase}
    if not isinstance(body, dict):
        body = {}
    return {
        "tenant": tenant_name,
        "code": str(body.get("code", "UPSTREAM_ERROR")),
        "message": str(body.get("message", resp.reason_phrase)),
    }


def _page_continues(data: dict[str, Any], batch_len: int, page_size: int) -> bool:
    pagination = data.get("pagination")
    if isinstance(pagination, dict) and "hasNextPage" in pagination:
        return bool(pagination["hasNextPage"])
    return batch_len >= page_size


def _selected_tenants(request: Request) -> list[Any]:
    settings = get_settings()
    tenants = load_tenants(settings.tenants_toml_path)
    filter_tenant = request.query_params.get("tenant")
    if filter_tenant:
        api_key_for_tenant_name(filter_tenant)
        tenants = [tenant for tenant in tenants if tenant.name == filter_tenant]
    return tenants


def _enrich_items(
    data: dict[str, Any],
    tenant_name: str,
    namespace: str,
    now: datetime,
) -> list[dict[str, Any]]:
    enriched: list[dict[str, Any]] = []
    for item in data.get("items") or []:
        if not isinstance(item, dict):
            continue
        row = attach_runtime_summary(item, now)
        row["tenant"] = tenant_name
        row["namespace"] = namespace
        enriched.append(row)
    return enriched


@router.get("/tenants")
async def admin_list_tenants(
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    """Names and namespaces only. Tenant API keys stay on the BFF."""
    require_admin_session(payload)
    tenants = load_tenants(get_settings().tenants_toml_path)
    return {
        "items": [{"name": tenant.name, "namespace": tenant.namespace} for tenant in tenants],
    }


@router.get("/sandboxes")
async def admin_list_sandboxes(
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    """One upstream page per tenant.

    ``totalItems`` is the number of rows in this response, not the cross-tenant
    total. ``capped`` is true when any tenant still has another page.
    """
    require_admin_session(payload)
    tenants = _selected_tenants(request)
    query = request.query_params
    page = _query_int(query.get("page"), 1, "page")
    page_size = _query_int(
        query.get("pageSize") or query.get("page_size"),
        20,
        "pageSize",
        maximum=_UPSTREAM_PAGE_SIZE,
    )
    params = forwarded_query_params(request, exclude={"tenant", "page", "pageSize", "page_size"})
    params += [("page", str(page)), ("pageSize", str(page_size))]

    client = LifecycleClient(get_settings())
    now = datetime.now(timezone.utc)

    async def fetch_one(tenant: Any) -> tuple[list[dict[str, Any]], dict[str, str] | None, bool]:
        try:
            resp = await client.request(tenant.api_key, "GET", "/sandboxes", params=params)
        except HTTPException as exc:
            return [], _upstream_failure(tenant.name, exc), False
        if resp.status_code >= 400:
            return [], _response_failure(tenant.name, resp), False
        data = resp.json()
        if not isinstance(data, dict):
            return [], {"tenant": tenant.name, "code": "UPSTREAM_ERROR", "message": "Invalid response"}, False
        batch = data.get("items") or []
        return (
            _enrich_items(data, tenant.name, tenant.namespace, now),
            None,
            _page_continues(data, len(batch) if isinstance(batch, list) else 0, page_size),
        )

    fetched = await asyncio.gather(*[fetch_one(tenant) for tenant in tenants])
    items: list[dict[str, Any]] = []
    errors: list[dict[str, str]] = []
    capped = False
    for tenant_items, error, page_full in fetched:
        items.extend(tenant_items)
        for row in tenant_items:
            history_tasks.schedule_upsert(
                {
                    "role": "admin",
                    "tenant": str(row.get("tenant") or ""),
                    "namespace": str(row.get("namespace") or ""),
                },
                row,
                source="console-admin",
            )
        if error is not None:
            errors.append(error)
        capped = capped or page_full

    return {
        "items": items,
        "pagination": {
            "page": page,
            "pageSize": page_size,
            "totalItems": len(items),
            "totalPages": 1,
            "hasNextPage": capped,
            "capped": capped,
            "tenantErrors": errors,
        },
    }


@router.get("/sandboxes/{sandbox_id}")
async def admin_get_sandbox_route(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await admin_get_sandbox(tenant, sandbox_id)


@router.delete("/sandboxes/{sandbox_id}")
async def admin_delete_sandbox(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    ns = tenant_namespace_for_name(tenant)
    final_sandbox = await admin_get_sandbox(tenant, sandbox_id)
    api_key = api_key_for_tenant_name(tenant)
    params = forwarded_query_params(request, exclude={"tenant"})
    client = LifecycleClient(get_settings())
    resp = await client.request(
        api_key,
        "DELETE",
        f"/sandboxes/{sandbox_id}",
        params=params,
    )
    if resp.status_code < 400:
        history_tasks.schedule_mark_deleted(
            sandbox_id,
            tenant=tenant,
            namespace=ns,
            final_sandbox=final_sandbox if isinstance(final_sandbox, dict) else None,
        )
    return await passthrough_json(resp)


@router.post("/sandboxes/{sandbox_id}/renew-expiration")
async def admin_renew_sandbox(
    sandbox_id: str,
    body: dict[str, Any],
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await admin_lifecycle_request(
        tenant,
        "POST",
        f"/sandboxes/{sandbox_id}/renew-expiration",
        request=request,
        json_body=body,
    )


@router.post("/sandboxes/{sandbox_id}/pause")
async def admin_pause_sandbox(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await admin_lifecycle_request(tenant, "POST", f"/sandboxes/{sandbox_id}/pause", request=request)


@router.post("/sandboxes/{sandbox_id}/resume")
async def admin_resume_sandbox(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await admin_lifecycle_request(tenant, "POST", f"/sandboxes/{sandbox_id}/resume", request=request)


@router.get("/sandboxes/{sandbox_id}/endpoints/{port}")
async def admin_sandbox_endpoint(
    sandbox_id: str,
    port: int,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await admin_lifecycle_request(
        tenant,
        "GET",
        f"/sandboxes/{sandbox_id}/endpoints/{port}",
        request=request,
    )


@router.get("/sandboxes/{sandbox_id}/monitor")
async def admin_sandbox_monitor(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    return await sandbox_monitor_response(
        get_settings(),
        sandbox_id=sandbox_id,
        tenant_name=tenant,
    )


@router.post("/sandboxes/{sandbox_id}/snapshots")
async def admin_create_snapshot(
    sandbox_id: str,
    body: dict[str, Any],
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    try:
        upstream_body, description = split_snapshot_create_body(body)
    except SnapshotRecordError as exc:
        raise HTTPException(
            status_code=exc.status_code,
            detail={"code": exc.code, "message": exc.message},
        ) from exc
    data = await admin_lifecycle_request(
        tenant,
        "POST",
        f"/sandboxes/{sandbox_id}/snapshots",
        request=request,
        json_body=upstream_body,
    )
    if isinstance(data, dict):
        ns = tenant_namespace_for_name(tenant)
        return await asyncio.to_thread(
            remember_created_snapshot,
            data,
            tenant_name=tenant,
            namespace=ns,
            sandbox_id=sandbox_id,
            description=description,
        )
    return data

@router.get("/snapshots")
async def admin_list_snapshots(
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenants = _selected_tenants(request)
    query = request.query_params
    page = _query_int(query.get("page"), 1, "page")
    page_size = _query_int(
        query.get("pageSize") or query.get("page_size"),
        20,
        "pageSize",
        maximum=_UPSTREAM_PAGE_SIZE,
    )
    params = forwarded_query_params(request, exclude={"tenant", "page", "pageSize", "page_size"})
    params += [("page", str(page)), ("pageSize", str(page_size))]

    client = LifecycleClient(get_settings())

    async def fetch_one(tenant: Any) -> tuple[list[dict[str, Any]], dict[str, str] | None, bool]:
        try:
            resp = await client.request(tenant.api_key, "GET", "/snapshots", params=params)
        except HTTPException as exc:
            return [], _upstream_failure(tenant.name, exc), False
        if resp.status_code >= 400:
            return [], _response_failure(tenant.name, resp), False
        data = resp.json()
        if not isinstance(data, dict):
            return [], {"tenant": tenant.name, "code": "UPSTREAM_ERROR", "message": "Invalid response"}, False
        batch = data.get("items") or []
        if not isinstance(batch, list):
            batch = []
        rows: list[dict[str, Any]] = []
        enriched = await asyncio.to_thread(
            enrich_snapshot_response,
            {"items": batch},
            namespace=tenant.namespace,
        )
        for item in enriched.get("items") or []:
            if isinstance(item, dict):
                row = dict(item)
                row["tenant"] = tenant.name
                rows.append(row)
        return rows, None, _page_continues(data, len(batch), page_size)

    fetched = await asyncio.gather(*[fetch_one(tenant) for tenant in tenants])
    items: list[dict[str, Any]] = []
    errors: list[dict[str, str]] = []
    capped = False
    for tenant_items, error, page_full in fetched:
        items.extend(tenant_items)
        if error is not None:
            errors.append(error)
        capped = capped or page_full

    return {
        "items": items,
        "pagination": {
            "page": page,
            "pageSize": page_size,
            "totalItems": len(items),
            "totalPages": 1,
            "hasNextPage": capped,
            "capped": capped,
            "tenantErrors": errors,
        },
    }


@router.get("/snapshots/{snapshot_id}")
async def admin_get_snapshot(
    snapshot_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    data = await admin_lifecycle_request(tenant, "GET", f"/snapshots/{snapshot_id}", request=request)
    if isinstance(data, dict):
        return await asyncio.to_thread(
            enrich_snapshot_response,
            data,
            namespace=tenant_namespace_for_name(tenant),
        )
    return data


@router.post("/snapshots/{snapshot_id}/catalog-image")
async def admin_snapshot_catalog_image(
    snapshot_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    data = await admin_lifecycle_request(tenant, "GET", f"/snapshots/{snapshot_id}", request=request)
    if not isinstance(data, dict):
        return data
    enriched = await asyncio.to_thread(
        enrich_snapshot_response,
        data,
        namespace=tenant_namespace_for_name(tenant),
    )
    try:
        return await asyncio.to_thread(
            catalog_image_for_ready_snapshot,
            enriched,
            actor=actor_label(payload),
            maintainer=tenant,
        )
    except SnapshotRecordError as exc:
        raise HTTPException(status_code=exc.status_code, detail={"code": exc.code, "message": exc.message}) from exc


@router.delete("/snapshots/{snapshot_id}")
async def admin_delete_snapshot(
    snapshot_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    data = await admin_lifecycle_request(tenant, "DELETE", f"/snapshots/{snapshot_id}", request=request)
    await asyncio.to_thread(forget_snapshot_if_deleted, snapshot_id, data)
    return data


@router.get("/k8s/workloads")
async def admin_k8s_workloads(
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    require_admin_session(payload)
    settings = get_settings()
    qp = request.query_params
    limit = parse_query_int(qp.get("limit"), field="limit", default=200, maximum=500)
    return await list_workloads(
        settings,
        tenant=qp.get("tenant"),
        namespace=qp.get("namespace"),
        sandbox_id=qp.get("sandboxId"),
        limit=limit,
    )


@router.get("/k8s/events")
async def admin_k8s_events(
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    require_admin_session(payload)
    settings = get_settings()
    qp = request.query_params
    limit = parse_query_int(qp.get("limit"), field="limit", default=100, maximum=300)
    return await list_events(
        settings,
        tenant=qp.get("tenant"),
        namespace=qp.get("namespace"),
        sandbox_id=qp.get("sandboxId"),
        limit=limit,
    )


@router.get("/stats/runtime")
async def admin_runtime_stats(
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    """Aggregate every sandbox, paging each tenant at the lifecycle maximum."""
    require_admin_session(payload)
    tenants = _selected_tenants(request)
    params = forwarded_query_params(request, exclude={"tenant", "page", "pageSize", "page_size"})
    client = LifecycleClient(get_settings())
    now = datetime.now(timezone.utc)

    async def fetch_all(tenant: Any) -> tuple[list[dict[str, Any]], dict[str, str] | None]:
        collected: list[dict[str, Any]] = []
        for page in range(1, _MAX_UPSTREAM_PAGES + 1):
            page_params = [*params, ("page", str(page)), ("pageSize", str(_UPSTREAM_PAGE_SIZE))]
            try:
                resp = await client.request(tenant.api_key, "GET", "/sandboxes", params=page_params)
            except HTTPException as exc:
                return collected, _upstream_failure(tenant.name, exc)
            if resp.status_code >= 400:
                return collected, _response_failure(tenant.name, resp)
            data = resp.json()
            if not isinstance(data, dict):
                return collected, {
                    "tenant": tenant.name,
                    "code": "UPSTREAM_ERROR",
                    "message": "Invalid response",
                }
            batch = data.get("items") or []
            collected.extend(_enrich_items(data, tenant.name, tenant.namespace, now))
            batch_len = len(batch) if isinstance(batch, list) else 0
            if not _page_continues(data, batch_len, _UPSTREAM_PAGE_SIZE):
                return collected, None
        return collected, {
            "tenant": tenant.name,
            "code": "PAGE_LIMIT",
            "message": "Stopped after the upstream page cap",
        }

    fetched = await asyncio.gather(*[fetch_all(tenant) for tenant in tenants])
    items: list[dict[str, Any]] = []
    errors: list[dict[str, str]] = []
    for tenant_items, error in fetched:
        items.extend(tenant_items)
        if error is not None:
            errors.append(error)
    stats = aggregate_runtime_stats(items, now=now)
    stats["tenantErrors"] = errors
    return stats


def _require_tenant_query(request: Request) -> str:
    tenant = request.query_params.get("tenant")
    if not tenant or not tenant.strip():
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": "TENANT_REQUIRED",
                "message": "Query parameter tenant is required for admin diagnostics",
            },
        )
    return tenant.strip()


@router.get("/sandboxes/{sandbox_id}/diagnostics/logs")
async def admin_sandbox_diagnostic_logs(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    api_key = api_key_for_tenant_name(tenant)
    params = forwarded_query_params(request, exclude={"tenant"})
    client = LifecycleClient(get_settings())
    resp = await client.request(
        api_key,
        "GET",
        f"/sandboxes/{sandbox_id}/diagnostics/logs",
        params=params,
    )
    return await passthrough_json(resp)


@router.get("/sandboxes/{sandbox_id}/diagnostics/events")
async def admin_sandbox_diagnostic_events(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    api_key = api_key_for_tenant_name(tenant)
    params = forwarded_query_params(request, exclude={"tenant"})
    client = LifecycleClient(get_settings())
    resp = await client.request(
        api_key,
        "GET",
        f"/sandboxes/{sandbox_id}/diagnostics/events",
        params=params,
    )
    return await passthrough_json(resp)


@router.get("/platform/summary")
async def admin_platform_summary(
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    require_admin_session(payload)
    client = LifecycleClient(get_settings())
    health: dict[str, Any] | None = None
    version: dict[str, Any] | None = None
    health_error: str | None = None
    version_error: str | None = None
    try:
        health = await client.get_health()
    except Exception as exc:
        health_error = str(exc)
    try:
        version = await client.get_version()
    except Exception as exc:
        version_error = str(exc)

    return {
        "asOf": datetime.now(timezone.utc).isoformat(),
        "server": {
            "health": health,
            "healthError": health_error,
            "version": version,
            "versionError": version_error,
        },
        "components": {
            "ingress": await probe_platform_deployment(
                get_settings(),
                component="ingress",
                deployment_name=get_settings().bff_k8s_ingress_deployment,
            ),
            "controller": await probe_platform_deployment(
                get_settings(),
                component="controller",
                deployment_name=get_settings().bff_k8s_controller_deployment,
            ),
            "nodeAgent": await probe_node_agent(get_settings()),
            "console": {"status": "ok", "note": "BFF session active"},
        },
    }


@router.get("/sandboxes/{sandbox_id}/logs/archive")
async def admin_sandbox_archive_logs(
    sandbox_id: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
):
    require_admin_session(payload)
    tenant = _require_tenant_query(request)
    namespace = tenant_namespace_for_name(tenant)
    settings = get_settings()
    max_bytes = parse_archive_max_bytes(
        request.query_params.get("maxBytes"),
        cap=settings.bff_nodeagent_archive_max_bytes,
    )
    return await fetch_archive_logs(
        settings,
        namespace,
        sandbox_id,
        max_bytes=max_bytes,
    )
