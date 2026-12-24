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
import logging
from datetime import datetime, timezone
from typing import Any

from app.config import Settings
from app.history import store
from app.lifecycle import LifecycleClient
from app.runtime import attach_runtime_summary
from app.tenants import TenantRecord, load_tenants

logger = logging.getLogger(__name__)

_MAX_PAGES = 10
_PAGE_SIZE = 200


async def _live_sandboxes_for_tenant(
    settings: Settings,
    tenant: TenantRecord,
) -> tuple[list[dict[str, Any]] | None, bool, datetime]:
    """Paginated Lifecycle list for one tenant.

    Returns ``(items, scan_complete, scan_started_at)``. ``items`` is ``None`` when
    upstream failed. When the page cap is hit while more pages remain,
    ``scan_complete`` is false and callers must not treat missing IDs as terminated.
    """
    client = LifecycleClient(settings)
    items: list[dict[str, Any]] = []
    page = 1
    scan_complete = True
    scan_started_at = datetime.now(timezone.utc)
    while page <= _MAX_PAGES:
        resp = await client.request(
            tenant.api_key,
            "GET",
            "/sandboxes",
            params={"page": page, "pageSize": _PAGE_SIZE},
        )
        if resp.status_code >= 400:
            logger.warning(
                "history reconcile skipped for tenant %s: lifecycle %s",
                tenant.name,
                resp.status_code,
            )
            return None, True, scan_started_at
        try:
            data = resp.json()
        except Exception:
            return None, True, scan_started_at
        if not isinstance(data, dict):
            return None, True, scan_started_at
        for item in data.get("items") or []:
            if isinstance(item, dict) and item.get("id"):
                items.append(item)
        pagination = data.get("pagination") or {}
        if not pagination.get("hasNextPage"):
            break
        page += 1
    else:
        if pagination.get("hasNextPage"):
            scan_complete = False
            logger.warning(
                "history reconcile truncated live scan for tenant %s after %s pages",
                tenant.name,
                _MAX_PAGES,
            )
    return items, scan_complete, scan_started_at


def _sync_tenant_history(
    settings: Settings,
    tenant: TenantRecord,
    live_items: list[dict[str, Any]],
    *,
    scan_complete: bool,
    scan_started_at: datetime,
) -> None:
    store.claim_blank_tenant_rows(
        settings,
        tenant_name=tenant.name,
        namespace=tenant.namespace,
    )
    live_ids: set[str] = set()
    for item in live_items:
        sid = item.get("id")
        if not sid:
            continue
        live_ids.add(str(sid))
        enriched = attach_runtime_summary(item)
        store.upsert_from_sandbox(
            settings,
            tenant_name=tenant.name,
            namespace=tenant.namespace,
            sandbox=enriched,
            source="lifecycle-reconcile",
        )
    if scan_complete:
        store.mark_missing_as_terminated(
            settings,
            tenant_name=tenant.name,
            live_sandbox_ids=live_ids,
            reconcile_started_at=scan_started_at,
        )


async def poll_forever(settings: Settings) -> None:
    """Reconcile every tenant on a fixed interval. History page reads do not call this."""
    interval = settings.bff_history_reconcile_interval_seconds
    if not settings.bff_history_enabled or interval <= 0:
        return
    while True:
        try:
            tenants = load_tenants(settings.tenants_toml_path)
            await sync_with_lifecycle(settings, tenants=tenants)
            logger.info("history reconcile poll finished for %s tenants", len(tenants))
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("history reconcile poll failed")
        await asyncio.sleep(interval)


async def sync_with_lifecycle(
    settings: Settings,
    *,
    tenants: list[TenantRecord],
) -> None:
    """Upsert live Lifecycle sandboxes into history, then close rows no longer listed."""
    if not settings.bff_history_enabled:
        return

    async def _one(tenant: TenantRecord) -> None:
        live_items, scan_complete, scan_started_at = await _live_sandboxes_for_tenant(
            settings, tenant
        )
        if live_items is None:
            return
        await asyncio.to_thread(
            _sync_tenant_history,
            settings,
            tenant,
            live_items,
            scan_complete=scan_complete,
            scan_started_at=scan_started_at,
        )

    await asyncio.gather(*[_one(t) for t in tenants])


def tenants_for_reconcile(
    settings: Settings,
    payload: dict[str, Any],
    tenant_filter: str | None,
) -> list[TenantRecord]:
    all_tenants = load_tenants(settings.tenants_toml_path)
    if payload.get("role") == "admin":
        if tenant_filter:
            return [t for t in all_tenants if t.name == tenant_filter]
        return all_tenants
    name = str(payload.get("tenant") or "")
    return [t for t in all_tenants if t.name == name]
