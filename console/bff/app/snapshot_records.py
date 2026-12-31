# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Console-owned snapshot remark and image address.

The lifecycle snapshot image is filled only after the commit succeeds. The
console records the remark and the default image address at create time so
the snapshot list can show them immediately.
"""

from __future__ import annotations

import json
import logging
from typing import Any

from fastapi.responses import Response

from app.config import get_settings
from app.history.store import history_connection, history_pool_available

logger = logging.getLogger(__name__)

_MAX_DESCRIPTION = 2000


class SnapshotRecordError(Exception):
    def __init__(self, message: str, status_code: int = 400, code: str = "INVALID_SNAPSHOT") -> None:
        super().__init__(message)
        self.message = message
        self.status_code = status_code
        self.code = code


def split_snapshot_create_body(body: dict[str, Any] | None) -> tuple[dict[str, Any], str]:
    """Lifecycle accepts only ``name`` and ``mode``; keep console remarks in BFF storage."""
    description = description_from_body(body)
    upstream: dict[str, Any] = {}
    if body:
        if body.get("name") is not None:
            upstream["name"] = body["name"]
        if body.get("mode") is not None:
            upstream["mode"] = body["mode"]
    return upstream, description


def description_from_body(body: dict[str, Any] | None) -> str:
    if not body or "description" not in body or body.get("description") is None:
        return ""
    raw = body.get("description")
    if not isinstance(raw, str):
        raise SnapshotRecordError("备注必须是文本")
    text = raw.strip()
    if len(text) > _MAX_DESCRIPTION:
        raise SnapshotRecordError("备注不能超过 2000 个字符")
    return text


def snapshot_image_uri(registry: str, namespace: str, sandbox_id: str) -> str:
    """Default snapshot image: ``<registry>:<namespace>-<sandbox id>``."""
    prefix = registry.strip().rstrip("/")
    ns = namespace.strip()
    sandbox = sandbox_id.strip()
    if not prefix or not ns or not sandbox:
        return ""
    return f"{prefix}:{ns}-{sandbox}"


def save_snapshot_record(
    *,
    snapshot_id: str,
    tenant_name: str,
    namespace: str,
    sandbox_id: str,
    description: str,
    image_uri: str,
) -> bool:
    if not snapshot_id or not history_pool_available():
        if snapshot_id and not history_pool_available():
            logger.warning("snapshot record %s was not stored: history database is disabled", snapshot_id)
        return False
    with history_connection() as conn:
        conn.execute(
            """
            INSERT INTO console_sandbox_snapshots (
                snapshot_id, tenant_name, namespace, sandbox_id, description, image_uri
            ) VALUES (%s, %s, %s, %s, %s, %s)
            ON CONFLICT (snapshot_id) DO UPDATE SET
                tenant_name = EXCLUDED.tenant_name,
                namespace = EXCLUDED.namespace,
                sandbox_id = EXCLUDED.sandbox_id,
                description = EXCLUDED.description,
                image_uri = EXCLUDED.image_uri
            """,
            (snapshot_id, tenant_name, namespace, sandbox_id, description, image_uri),
        )
    return True


def load_snapshot_records(snapshot_ids: list[str]) -> dict[str, dict[str, Any]]:
    ids = [item for item in snapshot_ids if item]
    if not ids or not history_pool_available():
        return {}
    with history_connection() as conn:
        rows = conn.execute(
            """
            SELECT snapshot_id, tenant_name, namespace, sandbox_id, description, image_uri
            FROM console_sandbox_snapshots
            WHERE snapshot_id = ANY(%s)
            """,
            (ids,),
        ).fetchall()
    return {str(row["snapshot_id"]): dict(row) for row in rows}


def forget_snapshot_if_deleted(snapshot_id: str, result: Any) -> None:
    """Drop the console row after the lifecycle delete is accepted."""
    if isinstance(result, Response):
        if result.status_code < 400:
            delete_snapshot_record(snapshot_id)
        return
    delete_snapshot_record(snapshot_id)


def delete_snapshot_record(snapshot_id: str) -> None:
    if not snapshot_id or not history_pool_available():
        return
    with history_connection() as conn:
        conn.execute(
            "DELETE FROM console_sandbox_snapshots WHERE snapshot_id = %s",
            (snapshot_id,),
        )


def backfill_snapshot_image(
    *,
    snapshot_id: str,
    tenant_name: str,
    namespace: str,
    sandbox_id: str,
    image_uri: str,
    stored: dict[str, Any] | None,
) -> None:
    """Fill an empty console image address once the commit has produced one."""
    image = image_uri.strip()
    if not snapshot_id or not image or not history_pool_available():
        return
    if stored and str(stored.get("image_uri") or "").strip():
        return
    try:
        if stored:
            with history_connection() as conn:
                conn.execute(
                    """
                    UPDATE console_sandbox_snapshots
                    SET image_uri = %s
                    WHERE snapshot_id = %s AND image_uri = ''
                    """,
                    (image, snapshot_id),
                )
            return
        if not tenant_name or not namespace or not sandbox_id:
            return
        save_snapshot_record(
            snapshot_id=snapshot_id,
            tenant_name=tenant_name,
            namespace=namespace,
            sandbox_id=sandbox_id,
            description="",
            image_uri=image,
        )
    except Exception:
        logger.warning("Failed to backfill snapshot image %s", snapshot_id, exc_info=True)


def load_snapshot_restore_images(snapshot_ids: list[str]) -> dict[str, str]:
    """Read the image the lifecycle server stored after a successful commit.

    The public snapshot response does not include that address. It lives in the
    shared ``snapshots.restore_config`` row.
    """
    ids = [item for item in snapshot_ids if item]
    if not ids or not history_pool_available():
        return {}
    try:
        with history_connection() as conn:
            rows = conn.execute(
                """
                SELECT id, restore_config
                FROM snapshots
                WHERE id = ANY(%s)
                """,
                (ids,),
            ).fetchall()
    except Exception:
        logger.warning("Failed to read snapshot restore images", exc_info=True)
        return {}
    images: dict[str, str] = {}
    for row in rows:
        raw = row.get("restore_config")
        if isinstance(raw, str):
            try:
                raw = json.loads(raw)
            except json.JSONDecodeError:
                continue
        if not isinstance(raw, dict):
            continue
        image = raw.get("image")
        if isinstance(image, str) and image.strip():
            images[str(row.get("id") or "")] = image.strip()
    images.pop("", None)
    return images


def apply_snapshot_view(
    item: dict[str, Any],
    *,
    stored: dict[str, Any] | None,
    registry: str,
    namespace: str,
    restore_image: str = "",
) -> dict[str, Any]:
    row = stored or {}
    description = str(row.get("description") or "").strip()
    if description:
        item["description"] = description
    sandbox_id = str(row.get("sandbox_id") or item.get("sandboxId") or item.get("sourceSandboxId") or item.get("sandbox_id") or "").strip()
    ns = str(row.get("namespace") or namespace or "").strip()
    image = (
        restore_image.strip()
        or str(row.get("image_uri") or "").strip()
        or snapshot_image_uri(registry, ns, sandbox_id)
    )
    if image:
        item["image"] = image
    if sandbox_id and not item.get("sandboxId"):
        item["sandboxId"] = sandbox_id
    return item


def remember_created_snapshot(
    snapshot: Any,
    *,
    tenant_name: str,
    namespace: str,
    sandbox_id: str,
    description: str,
) -> Any:
    if not isinstance(snapshot, dict):
        return snapshot
    snapshot_id = str(snapshot.get("id") or "").strip()
    registry = get_settings().bff_snapshot_image_registry
    image_uri = snapshot_image_uri(registry, namespace, sandbox_id)
    if snapshot_id:
        try:
            save_snapshot_record(
                snapshot_id=snapshot_id,
                tenant_name=tenant_name,
                namespace=namespace,
                sandbox_id=sandbox_id,
                description=description,
                image_uri=image_uri,
            )
        except Exception:
            logger.exception("Failed to store snapshot record %s", snapshot_id)
    return apply_snapshot_view(
        snapshot,
        stored={
            "description": description,
            "namespace": namespace,
            "sandbox_id": sandbox_id,
            "image_uri": image_uri,
        },
        registry=registry,
        namespace=namespace,
    )


def enrich_snapshot_response(
    data: Any,
    *,
    namespace: str = "",
    namespaces_by_tenant: dict[str, str] | None = None,
) -> Any:
    if not isinstance(data, dict):
        return data
    registry = get_settings().bff_snapshot_image_registry
    if isinstance(data.get("items"), list):
        items = [item for item in data["items"] if isinstance(item, dict)]
        snapshot_ids = [str(item.get("id") or "") for item in items]
        stored = load_snapshot_records(snapshot_ids)
        restore_images = load_snapshot_restore_images(snapshot_ids)
        for item in items:
            tenant = str(item.get("tenant") or "")
            item_namespace = namespace
            if namespaces_by_tenant and tenant:
                item_namespace = namespaces_by_tenant.get(tenant, item_namespace)
            snapshot_id = str(item.get("id") or "")
            row = stored.get(snapshot_id)
            apply_snapshot_view(
                item,
                stored=row,
                registry=registry,
                namespace=item_namespace,
                restore_image=restore_images.get(snapshot_id, ""),
            )
            backfill_snapshot_image(
                snapshot_id=snapshot_id,
                tenant_name=tenant or str((row or {}).get("tenant_name") or ""),
                namespace=item_namespace or str((row or {}).get("namespace") or ""),
                sandbox_id=str(item.get("sandboxId") or (row or {}).get("sandbox_id") or ""),
                image_uri=str(item.get("image") or ""),
                stored=row,
            )
        return data
    if data.get("id"):
        snapshot_id = str(data["id"])
        stored = load_snapshot_records([snapshot_id])
        restore_images = load_snapshot_restore_images([snapshot_id])
        row = stored.get(snapshot_id)
        apply_snapshot_view(
            data,
            stored=row,
            registry=registry,
            namespace=namespace,
            restore_image=restore_images.get(snapshot_id, ""),
        )
        backfill_snapshot_image(
            snapshot_id=snapshot_id,
            tenant_name=str(data.get("tenant") or (row or {}).get("tenant_name") or ""),
            namespace=namespace or str((row or {}).get("namespace") or ""),
            sandbox_id=str(data.get("sandboxId") or (row or {}).get("sandbox_id") or ""),
            image_uri=str(data.get("image") or ""),
            stored=row,
        )
    return data


def catalog_image_for_ready_snapshot(snapshot: dict[str, Any], *, actor: str, maintainer: str) -> dict[str, Any]:
    """Bind a Ready snapshot image to a catalog row that stays off the shared image list."""
    from app.image_catalog import ImageCatalogError, ensure_unlisted_image

    status = snapshot.get("status") if isinstance(snapshot.get("status"), dict) else {}
    if str(status.get("state") or "") != "Ready":
        raise SnapshotRecordError("快照完成后才能预热", 409, "SNAPSHOT_NOT_READY")
    image = str(snapshot.get("image") or "").strip()
    if not image:
        raise SnapshotRecordError("这张快照还没有镜像地址", 400, "SNAPSHOT_IMAGE_MISSING")
    tag = image.rsplit(":", 1)[-1] if ":" in image else image
    try:
        return ensure_unlisted_image(
            image,
            (tag or "快照镜像")[:80],
            maintainer,
            actor,
            owner_tenant=maintainer,
        )
    except ImageCatalogError as exc:
        raise SnapshotRecordError(exc.message, exc.status_code, exc.code) from exc
