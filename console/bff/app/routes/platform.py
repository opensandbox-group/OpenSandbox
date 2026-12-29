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

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request, Response, status
from app.config import Settings, get_settings
from app.deps import get_session_payload, require_admin_session, require_tenant_session
from app.grafana_proxy import (
    grafana_app_url,
    grafana_proxy_allowed_for_role,
    grafana_response_headers,
    rewrite_grafana_payload,
    strip_incoming_auth_proxy_headers,
    tenant_grafana_ds_query_allowed,
)
from app.routes.session_keys import tenant_namespace_for_name
from app.monitor_context import sandbox_monitor_response
from app.platform_settings import get_platform_settings, save_platform_settings
from app.prometheus_ssrf import validate_prometheus_base_url

router = APIRouter(tags=["platform"])
admin_router = APIRouter(prefix="/admin/platform", tags=["admin-platform"])
_grafana_http_client: httpx.AsyncClient | None = None


def _get_grafana_http_client() -> httpx.AsyncClient:
    global _grafana_http_client
    if _grafana_http_client is None or _grafana_http_client.is_closed:
        _grafana_http_client = httpx.AsyncClient(follow_redirects=False, timeout=120.0)
    return _grafana_http_client


@admin_router.get("/settings")
async def get_settings_admin(payload: dict = Depends(get_session_payload)) -> dict[str, Any]:
    require_admin_session(payload)
    return get_platform_settings(get_settings())


@admin_router.patch("/settings")
async def patch_settings_admin(
    body: dict[str, Any],
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    require_admin_session(payload)
    settings = get_settings()
    try:
        return save_platform_settings(settings, body)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={"code": "INVALID_SETTINGS", "message": str(exc)},
        ) from exc
    except RuntimeError as exc:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail={"code": "SETTINGS_READ_ONLY", "message": str(exc)},
        ) from exc


@router.get("/sandboxes/{sandbox_id}/monitor")
async def tenant_sandbox_monitor(
    sandbox_id: str,
    payload: dict = Depends(get_session_payload),
) -> dict[str, Any]:
    require_tenant_session(payload)
    tenant_name = str(payload.get("tenant"))
    return await sandbox_monitor_response(
        get_settings(),
        sandbox_id=sandbox_id,
        tenant_name=tenant_name,
    )


def _grafana_upstream_base(settings: Settings) -> str:
    cfg = get_platform_settings(settings)
    base = str(cfg.get("baseUrl") or "").rstrip("/")
    if not base:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail={"code": "GRAFANA_NOT_CONFIGURED", "message": "Grafana baseUrl is not set"},
        )
    return base


def _auth_proxy_headers(settings: Settings, payload: dict) -> dict[str, str]:
    cfg = get_platform_settings(settings)
    if not cfg.get("authProxyEnabled"):
        return {}
    header = str(cfg.get("authProxyUserHeader") or "X-WEBAUTH-USER")
    role = payload.get("role")
    if role == "admin":
        user = "console-admin"
    elif role == "tenant":
        user = f"tenant-{payload.get('tenant')}"
    else:
        user = "console-user"
    return {header: user}


async def _proxy_grafana(
    request: Request,
    path: str,
    payload: dict,
    *,
    body: bytes,
) -> Response:
    settings = get_settings()
    cfg = get_platform_settings(settings)
    if cfg.get("embedMode") != "proxy":
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={"code": "PROXY_DISABLED", "message": "Grafana embedMode is not proxy"},
        )
    upstream = _grafana_upstream_base(settings)
    try:
        upstream = validate_prometheus_base_url(
            upstream,
            allow_internal=settings.bff_prometheus_allow_internal,
        )
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={"code": "INVALID_GRAFANA_URL", "message": str(exc)},
        ) from exc
    query = request.url.query
    target = f"{upstream}/{path.lstrip('/')}"
    if query:
        target = f"{target}?{query}"

    dropped_request_headers = {
        "host",
        "cookie",
        "content-length",
        "authorization",
        "accept-encoding",
    }
    headers = {k: v for k, v in request.headers.items() if k.lower() not in dropped_request_headers}
    proxy_header = str(cfg.get("authProxyUserHeader") or "X-WEBAUTH-USER")
    headers = strip_incoming_auth_proxy_headers(headers, proxy_header)
    headers.update(_auth_proxy_headers(settings, payload))

    client = _get_grafana_http_client()
    upstream_resp = await client.request(
        request.method,
        target,
        headers=headers,
        content=body,
    )

    content_type = upstream_resp.headers.get("content-type")
    body = rewrite_grafana_payload(
        upstream_resp.content,
        content_type,
        upstream_base=upstream,
        app_url=grafana_app_url(dict(request.headers)),
    )
    return Response(
        content=body,
        status_code=upstream_resp.status_code,
        headers=grafana_response_headers(list(upstream_resp.headers.items()), upstream),
        media_type=content_type,
    )


@router.api_route("/grafana/{path:path}", methods=["GET", "HEAD", "POST"])
async def grafana_proxy(
    path: str,
    request: Request,
    payload: dict = Depends(get_session_payload),
) -> Response:
    role = payload.get("role")
    if role not in ("tenant", "admin"):
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail={"code": "FORBIDDEN", "message": "Valid session required for Grafana proxy"},
        )
    role_str = str(role or "")
    if not grafana_proxy_allowed_for_role(path, request.method, role_str):
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail={"code": "FORBIDDEN", "message": "Grafana path is not allowed"},
        )
    body = await request.body()
    normalized = path.strip("/")
    if role_str == "tenant" and request.method.upper() == "POST" and (
        normalized == "api/ds/query" or normalized.startswith("api/ds/query/")
    ):
        tenant_name = str(payload.get("tenant") or "")
        namespace = tenant_namespace_for_name(tenant_name)
        if not tenant_grafana_ds_query_allowed(body, namespace):
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail={
                    "code": "FORBIDDEN",
                    "message": "Grafana queries must stay within the tenant namespace",
                },
            )
    return await _proxy_grafana(request, path, payload, body=body)
