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

"""
SQLite-backed fsb template repository.

The store is the source of truth for the public template catalog; the
SandboxTemplate CRD is only the execution projection, so losing this table
means re-creating templates, not losing running sandboxes.
"""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
import json
from datetime import datetime, timezone
from pathlib import Path
import sqlite3

from opensandbox_server.services.templates.template_models import (
    FastSandboxTemplateListQuery,
    FastSandboxTemplateListResult,
    FastSandboxTemplatePhase,
    FastSandboxTemplateRecord,
)

SQLITE_BUSY_TIMEOUT_MS = 5000


class SQLiteFastSandboxTemplateRepository:
    """File-backed repository for persisted fsb template rows."""

    def __init__(self, db_path: str | Path) -> None:
        self._db_path = Path(db_path).expanduser()
        self._db_path.parent.mkdir(parents=True, exist_ok=True)
        self._initialize_schema()

    @property
    def db_path(self) -> Path:
        return self._db_path

    def create(self, record: FastSandboxTemplateRecord) -> FastSandboxTemplateRecord:
        with self._connection() as conn:
            conn.execute(
                """
                INSERT INTO templates (
                    template_id, namespace, crd_name, spec_json, metadata_json,
                    source_image, publish, format, phase, manifest_ref, message,
                    created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                self._to_db_tuple(record),
            )
        return record

    def get(self, template_id: str, namespace: str) -> FastSandboxTemplateRecord | None:
        with self._connection() as conn:
            row = conn.execute(
                self._select_sql() + " WHERE template_id = ? AND namespace = ?",
                (template_id, namespace),
            ).fetchone()
        return self._row_to_record(row) if row is not None else None

    def get_by_crd_name(self, namespace: str, crd_name: str) -> FastSandboxTemplateRecord | None:
        with self._connection() as conn:
            row = conn.execute(
                self._select_sql() + " WHERE namespace = ? AND crd_name = ?",
                (namespace, crd_name),
            ).fetchone()
        return self._row_to_record(row) if row is not None else None

    def list(self, query: FastSandboxTemplateListQuery) -> FastSandboxTemplateListResult:
        clauses = ["namespace = ?"]
        params: list[object] = [query.namespace]
        if query.metadata:
            # AND semantics over json_each; correctness over index speed at
            # the expected template-catalog scale. Keys are compared as plain
            # values rather than built into a JSON path, so any key, including
            # app.example.com/team or one with quotes, matches literally.
            for key, value in query.metadata.items():
                clauses.append(
                    "EXISTS (SELECT 1 FROM json_each(metadata_json) WHERE key = ? AND value = ?)"
                )
                params.extend([key, value])
        where_clause = f"WHERE {' AND '.join(clauses)}"
        page = max(query.page, 1)
        page_size = max(query.page_size, 1)
        offset = (page - 1) * page_size

        with self._connection() as conn:
            total_items = conn.execute(
                f"SELECT COUNT(*) FROM templates {where_clause}",
                tuple(params),
            ).fetchone()[0]
            rows = conn.execute(
                self._select_sql()
                + f" {where_clause} ORDER BY created_at DESC, template_id DESC LIMIT ? OFFSET ?",
                tuple([*params, page_size, offset]),
            ).fetchall()
        return FastSandboxTemplateListResult(
            items=[self._row_to_record(row) for row in rows],
            total_items=total_items,
        )

    def namespaces(self) -> list[str]:
        """Distinct namespaces that own template rows (watch reactor scope)."""
        with self._connection() as conn:
            rows = conn.execute(
                "SELECT DISTINCT namespace FROM templates ORDER BY namespace"
            ).fetchall()
        return [row["namespace"] for row in rows]

    def update_status(
        self,
        template_id: str,
        namespace: str,
        *,
        phase: FastSandboxTemplatePhase,
        manifest_ref: str | None,
        message: str | None,
    ) -> bool:
        with self._connection() as conn:
            cursor = conn.execute(
                """
                UPDATE templates
                SET phase = ?, manifest_ref = ?, message = ?, updated_at = ?
                WHERE template_id = ? AND namespace = ?
                """,
                (
                    phase.value,
                    manifest_ref,
                    message,
                    _now_iso(),
                    template_id,
                    namespace,
                ),
            )
            return cursor.rowcount == 1

    def delete(self, template_id: str, namespace: str) -> None:
        with self._connection() as conn:
            conn.execute(
                "DELETE FROM templates WHERE template_id = ? AND namespace = ?",
                (template_id, namespace),
            )

    def close(self) -> None:
        """SQLite connections are scoped to individual operations."""

    def _initialize_schema(self) -> None:
        with self._connection() as conn:
            conn.executescript(
                """
                CREATE TABLE IF NOT EXISTS templates (
                    template_id      TEXT PRIMARY KEY,
                    namespace        TEXT NOT NULL,
                    crd_name         TEXT NOT NULL,
                    spec_json        TEXT NOT NULL,
                    metadata_json    TEXT NOT NULL DEFAULT '{}',
                    source_image     TEXT NOT NULL,
                    publish          TEXT NOT NULL,
                    format           TEXT NOT NULL DEFAULT 'overlaybd',
                    phase            TEXT NOT NULL,
                    manifest_ref     TEXT,
                    message          TEXT,
                    created_at       TEXT NOT NULL,
                    updated_at       TEXT NOT NULL,
                    UNIQUE (namespace, crd_name)
                );

                CREATE INDEX IF NOT EXISTS idx_templates_namespace
                    ON templates(namespace);

                CREATE INDEX IF NOT EXISTS idx_templates_phase
                    ON templates(phase);

                CREATE INDEX IF NOT EXISTS idx_templates_created_at
                    ON templates(created_at DESC);
                """
            )

    def _connect(self) -> sqlite3.Connection:
        conn = sqlite3.connect(self._db_path)
        try:
            conn.execute("PRAGMA journal_mode=WAL")
            conn.execute(f"PRAGMA busy_timeout={SQLITE_BUSY_TIMEOUT_MS}")
            conn.row_factory = sqlite3.Row
        # Also close on interrupts during setup, such as KeyboardInterrupt.
        except BaseException:
            conn.close()
            raise
        return conn

    @contextmanager
    def _connection(self) -> Iterator[sqlite3.Connection]:
        conn = self._connect()
        try:
            with conn:
                yield conn
        finally:
            conn.close()

    @staticmethod
    def _select_sql() -> str:
        return """
            SELECT
                template_id, namespace, crd_name, spec_json, metadata_json,
                source_image, publish, format, phase, manifest_ref, message,
                created_at, updated_at
            FROM templates
        """

    @staticmethod
    def _to_db_tuple(record: FastSandboxTemplateRecord) -> tuple[object, ...]:
        now = _now_iso()
        return (
            record.template_id,
            record.namespace,
            record.crd_name,
            json.dumps(record.spec, sort_keys=True),
            json.dumps(record.metadata, sort_keys=True),
            record.source_image,
            record.publish,
            str(record.spec.get("format", "overlaybd")),
            record.phase.value,
            record.manifest_ref,
            record.message,
            _iso(record.created_at) or now,
            _iso(record.updated_at) or now,
        )

    @staticmethod
    def _row_to_record(row: sqlite3.Row) -> FastSandboxTemplateRecord:
        spec = json.loads(row["spec_json"])
        spec["format"] = row["format"]
        return FastSandboxTemplateRecord(
            template_id=row["template_id"],
            namespace=row["namespace"],
            crd_name=row["crd_name"],
            spec=spec,
            metadata=json.loads(row["metadata_json"]),
            phase=FastSandboxTemplatePhase(row["phase"]),
            manifest_ref=row["manifest_ref"],
            message=row["message"],
            created_at=_parse(row["created_at"]),
            updated_at=_parse(row["updated_at"]),
        )


def _now_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="microseconds")


def _iso(value: datetime | None) -> str | None:
    if value is None:
        return None
    utc_val = (
        value.astimezone(timezone.utc)
        if value.tzinfo is not None
        else value.replace(tzinfo=timezone.utc)
    )
    return utc_val.isoformat(timespec="microseconds")


def _parse(value: str | None) -> datetime | None:
    if value is None:
        return None
    parsed = datetime.fromisoformat(value)
    return parsed if parsed.tzinfo is not None else parsed.replace(tzinfo=timezone.utc)


__all__ = [
    "SQLITE_BUSY_TIMEOUT_MS",
    "SQLiteFastSandboxTemplateRepository",
]
