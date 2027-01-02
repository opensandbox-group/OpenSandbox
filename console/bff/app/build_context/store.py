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

import json
from datetime import datetime, timezone
from typing import Any

from app.history import store as history_store


def _iso_timestamp(value: Any) -> str | None:
    if isinstance(value, datetime):
        if value.tzinfo is None:
            return value.replace(tzinfo=timezone.utc).isoformat()
        return value.isoformat()
    return None


def _row_api(row: dict[str, Any]) -> dict[str, Any]:
    manifest = row.get("manifest")
    if isinstance(manifest, str):
        try:
            manifest = json.loads(manifest)
        except json.JSONDecodeError:
            manifest = {}
    if not isinstance(manifest, dict):
        manifest = {}
    return {
        "id": row["id"],
        "tenantId": row["tenant_id"],
        "displayName": row["display_name"],
        "buildVersion": str(manifest.get("buildVersion") or ""),
        "remark": str(manifest.get("remark") or ""),
        "status": row["status"],
        "manifest": manifest,
        "dockerfilePath": row.get("dockerfile_path") or "Dockerfile",
        "tarOssKey": row.get("tar_oss_key"),
        "tarSha256": row.get("tar_sha256"),
        "tarSizeBytes": row.get("tar_size_bytes"),
        "createdBy": row.get("created_by") or "",
        "updatedBy": row.get("updated_by") or "",
        "createdAt": _iso_timestamp(row.get("created_at")),
        "updatedAt": _iso_timestamp(row.get("updated_at")),
    }


def list_contexts(tenant_id: str) -> list[dict[str, Any]]:
    pool = history_store._pool
    if pool is None:
        return []
    with pool.connection() as conn:
        rows = conn.execute(
            """
            SELECT * FROM console_sandbox_build_context
            WHERE tenant_id = %s
            ORDER BY updated_at DESC, display_name ASC
            """,
            (tenant_id,),
        ).fetchall()
    items = [_row_api(row) for row in rows]
    _attach_latest_builds(tenant_id, items)
    return items


def list_all_contexts() -> list[dict[str, Any]]:
    pool = history_store._pool
    if pool is None:
        return []
    with pool.connection() as conn:
        rows = conn.execute(
            """
            SELECT * FROM console_sandbox_build_context
            ORDER BY updated_at DESC, display_name ASC
            """
        ).fetchall()
    items = [_row_api(row) for row in rows]
    grouped: dict[str, list[dict[str, Any]]] = {}
    for item in items:
        grouped.setdefault(str(item["tenantId"]), []).append(item)
    for tenant_id, group in grouped.items():
        _attach_latest_builds(tenant_id, group)
    return items


def get_context(tenant_id: str, context_id: str) -> dict[str, Any] | None:
    pool = history_store._pool
    if pool is None:
        return None
    with pool.connection() as conn:
        row = conn.execute(
            """
            SELECT * FROM console_sandbox_build_context
            WHERE tenant_id = %s AND id = %s
            """,
            (tenant_id, context_id),
        ).fetchone()
    if row is None:
        return None
    item = _row_api(row)
    _attach_latest_builds(tenant_id, [item])
    return item


def insert_context(row: dict[str, Any]) -> dict[str, Any]:
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")
    with pool.connection() as conn:
        saved = conn.execute(
            """
            INSERT INTO console_sandbox_build_context (
                id, tenant_id, display_name, status, manifest, dockerfile_path,
                created_by, updated_by
            )
            VALUES (%s, %s, %s, %s, %s::jsonb, %s, %s, %s)
            RETURNING *
            """,
            (
                row["id"],
                row["tenantId"],
                row["displayName"],
                row.get("status", "draft"),
                json.dumps(row.get("manifest") or {}),
                row.get("dockerfilePath", "Dockerfile"),
                row.get("createdBy", ""),
                row.get("updatedBy", ""),
            ),
        ).fetchone()
    return _row_api(saved)


def update_context(
    tenant_id: str,
    context_id: str,
    *,
    display_name: str | None = None,
    dockerfile_path: str | None = None,
    manifest: dict[str, Any] | None = None,
    status: str | None = None,
    tar_oss_key: str | None = None,
    tar_sha256: str | None = None,
    tar_size_bytes: int | None = None,
    updated_by: str = "",
    clear_tar: bool = False,
) -> dict[str, Any] | None:
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")

    fields: list[str] = ["updated_by = %s", "updated_at = NOW()"]
    values: list[Any] = [updated_by]

    if display_name is not None:
        fields.append("display_name = %s")
        values.append(display_name)
    if dockerfile_path is not None:
        fields.append("dockerfile_path = %s")
        values.append(dockerfile_path)
    if manifest is not None:
        fields.append("manifest = %s::jsonb")
        values.append(json.dumps(manifest))
    if status is not None:
        fields.append("status = %s")
        values.append(status)
    if clear_tar:
        fields.extend(["tar_oss_key = NULL", "tar_sha256 = NULL", "tar_size_bytes = NULL"])
    elif tar_oss_key is not None:
        fields.append("tar_oss_key = %s")
        values.append(tar_oss_key)
        fields.append("tar_sha256 = %s")
        values.append(tar_sha256)
        fields.append("tar_size_bytes = %s")
        values.append(tar_size_bytes)

    values.extend([tenant_id, context_id])
    sql = f"""
        UPDATE console_sandbox_build_context
        SET {", ".join(fields)}
        WHERE tenant_id = %s AND id = %s
        RETURNING *
    """
    with pool.connection() as conn:
        saved = conn.execute(sql, tuple(values)).fetchone()
    if saved is None:
        return None
    return _row_api(saved)


def mutate_context_manifest(
    tenant_id: str,
    context_id: str,
    mutator: Any,
    *,
    display_name: str | None = None,
    dockerfile_path: str | None = None,
    updated_by: str = "",
    clear_tar: bool = True,
) -> dict[str, Any] | None:
    """Atomically read-modify-write ``manifest`` under a ``FOR UPDATE`` row lock."""
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")
    with pool.connection() as conn:
        with conn.transaction():
            row = conn.execute(
                """
                SELECT * FROM console_sandbox_build_context
                WHERE tenant_id = %s AND id = %s
                FOR UPDATE
                """,
                (tenant_id, context_id),
            ).fetchone()
            if row is None:
                return None
            current_manifest = row.get("manifest")
            if isinstance(current_manifest, str):
                current_manifest = json.loads(current_manifest)
            next_manifest = mutator(dict(current_manifest or {}))
            fields = ["manifest = %s::jsonb", "updated_by = %s", "updated_at = NOW()"]
            values: list[Any] = [json.dumps(next_manifest), updated_by]
            if display_name is not None:
                fields.append("display_name = %s")
                values.append(display_name)
            if dockerfile_path is not None:
                fields.append("dockerfile_path = %s")
                values.append(dockerfile_path)
            if clear_tar:
                fields.extend(["tar_oss_key = NULL", "tar_sha256 = NULL", "tar_size_bytes = NULL"])
            values.extend([tenant_id, context_id])
            saved = conn.execute(
                f"""
                UPDATE console_sandbox_build_context
                SET {", ".join(fields)}
                WHERE tenant_id = %s AND id = %s
                RETURNING *
                """,
                tuple(values),
            ).fetchone()
    return _row_api(saved) if saved is not None else None


def _job_api(row: dict[str, Any]) -> dict[str, Any]:
    return {
        "taskId": row["task_id"],
        "imageName": row["image_name"],
        "basicStruct": row["basic_struct"],
        "status": row["status"],
        "message": row.get("message") or "",
        "submittedBy": row.get("submitted_by") or "",
        "createdAt": _iso_timestamp(row.get("created_at")),
        "finishedAt": _iso_timestamp(row.get("finished_at")),
    }


def _attach_latest_builds(tenant_id: str, items: list[dict[str, Any]]) -> None:
    if not items:
        return
    jobs = latest_jobs(tenant_id, [str(item["id"]) for item in items])
    for item in items:
        item["latestBuild"] = jobs.get(str(item["id"]))


def latest_jobs(tenant_id: str, context_ids: list[str]) -> dict[str, dict[str, Any]]:
    if not context_ids:
        return {}
    pool = history_store._pool
    if pool is None:
        return {}
    with pool.connection() as conn:
        rows = conn.execute(
            """
            SELECT DISTINCT ON (context_id) *
            FROM console_sandbox_build_job
            WHERE tenant_id = %s AND context_id = ANY(%s)
            ORDER BY context_id, created_at DESC
            """,
            (tenant_id, context_ids),
        ).fetchall()
    return {str(row["context_id"]): _job_api(row) for row in rows}


def find_building_job(tenant_id: str, context_id: str) -> dict[str, Any] | None:
    pool = history_store._pool
    if pool is None:
        return None
    with pool.connection() as conn:
        row = conn.execute(
            """
            SELECT * FROM console_sandbox_build_job
            WHERE tenant_id = %s AND context_id = %s AND status = 'building'
            LIMIT 1
            """,
            (tenant_id, context_id),
        ).fetchone()
    if row is None:
        return None
    return _job_api(row)


def insert_job(
    *,
    task_id: str,
    tenant_id: str,
    context_id: str,
    image_name: str,
    basic_struct: str,
    status: str,
    message: str,
    tar_sha256: str,
    submitted_by: str,
) -> dict[str, Any]:
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")
    with pool.connection() as conn:
        saved = conn.execute(
            """
            INSERT INTO console_sandbox_build_job (
                task_id, tenant_id, context_id, image_name, basic_struct,
                status, message, tar_sha256, submitted_by
            )
            VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)
            RETURNING *
            """,
            (
                task_id,
                tenant_id,
                context_id,
                image_name,
                basic_struct,
                status,
                message,
                tar_sha256,
                submitted_by,
            ),
        ).fetchone()
    return _job_api(saved)


def assign_builder_task(*, reserved_task_id: str, task_id: str, tar_sha256: str) -> bool:
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")
    with pool.connection() as conn:
        updated = conn.execute(
            """
            UPDATE console_sandbox_build_job
            SET task_id = %s, tar_sha256 = %s
            WHERE task_id = %s AND status = 'building'
            """,
            (task_id, tar_sha256, reserved_task_id),
        )
    return updated.rowcount > 0


def release_building_job(*, task_id: str, tenant_id: str, context_id: str) -> None:
    pool = history_store._pool
    if pool is None:
        return
    with pool.connection() as conn:
        conn.execute(
            """
            DELETE FROM console_sandbox_build_job
            WHERE task_id = %s AND tenant_id = %s AND context_id = %s AND status = 'building'
            """,
            (task_id, tenant_id, context_id),
        )


def get_job(tenant_id: str, context_id: str, task_id: str) -> dict[str, Any] | None:
    pool = history_store._pool
    if pool is None:
        return None
    with pool.connection() as conn:
        row = conn.execute(
            """
            SELECT * FROM console_sandbox_build_job
            WHERE tenant_id = %s AND context_id = %s AND task_id = %s
            """,
            (tenant_id, context_id, task_id),
        ).fetchone()
    if row is None:
        return None
    return _job_api(row)


def finish_job_if_building(
    *,
    tenant_id: str,
    context_id: str,
    task_id: str,
    status: str,
    message: str,
) -> bool:
    pool = history_store._pool
    if pool is None:
        return False
    with pool.connection() as conn:
        updated = conn.execute(
            """
            UPDATE console_sandbox_build_job
            SET status = %s, message = %s, finished_at = NOW()
            WHERE tenant_id = %s AND context_id = %s AND task_id = %s AND status = 'building'
            """,
            (status, message, tenant_id, context_id, task_id),
        )
    return updated.rowcount > 0


def delete_context(tenant_id: str, context_id: str) -> bool:
    pool = history_store._pool
    if pool is None:
        raise RuntimeError("History pool not initialized")
    with pool.connection() as conn:
        conn.execute(
            """
            DELETE FROM console_sandbox_build_job
            WHERE tenant_id = %s AND context_id = %s
            """,
            (tenant_id, context_id),
        )
        deleted = conn.execute(
            """
            DELETE FROM console_sandbox_build_context
            WHERE tenant_id = %s AND id = %s
            RETURNING id
            """,
            (tenant_id, context_id),
        ).fetchone()
    return deleted is not None
