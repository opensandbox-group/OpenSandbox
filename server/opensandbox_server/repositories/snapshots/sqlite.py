# Copyright 2025 The OpenSandbox Authors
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
SQLite-backed snapshot repository.
"""

from __future__ import annotations

from collections.abc import Iterator
from contextlib import contextmanager
from datetime import datetime, timezone
import json
from pathlib import Path
import sqlite3

from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_repository import (
    SnapshotListQuery,
    SnapshotListResult,
)

SQLITE_BUSY_TIMEOUT_MS = 5000

_SNAPSHOT_TABLE_COLUMNS = """
    id TEXT PRIMARY KEY,
    source_sandbox_id TEXT NOT NULL,
    namespace TEXT DEFAULT NULL,
    name TEXT,
    description TEXT,
    mode TEXT,
    restore_config TEXT NOT NULL,
    state TEXT NOT NULL,
    reason TEXT,
    message TEXT,
    last_transition_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
"""


class SQLiteSnapshotRepository:
    """
    File-backed repository for persisted snapshot records.
    """

    def __init__(self, db_path: str | Path) -> None:
        self._db_path = Path(db_path).expanduser()
        self._db_path.parent.mkdir(parents=True, exist_ok=True)
        self._initialize_schema()

    @property
    def db_path(self) -> Path:
        return self._db_path

    def create(self, record: SnapshotRecord) -> SnapshotRecord:
        with self._connection() as conn:
            conn.execute(
                """
                INSERT INTO snapshots (
                    id,
                    source_sandbox_id,
                    namespace,
                    name,
                    description,
                    mode,
                    restore_config,
                    state,
                    reason,
                    message,
                    last_transition_at,
                    created_at,
                    updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                self._to_db_tuple(record),
            )
        return record

    def get(self, snapshot_id: str) -> SnapshotRecord | None:
        with self._connection() as conn:
            row = conn.execute(
                """
                SELECT
                    id,
                    source_sandbox_id,
                    namespace,
                    name,
                    description,
                    mode,
                    restore_config,
                    state,
                    reason,
                    message,
                    last_transition_at,
                    created_at,
                    updated_at
                FROM snapshots
                WHERE id = ?
                """,
                (snapshot_id,),
            ).fetchone()
        return self._row_to_record(row) if row is not None else None

    def list(self, query: SnapshotListQuery) -> SnapshotListResult:
        clauses: list[str] = []
        params: list[object] = []

        if query.namespace is not None:
            clauses.append("namespace = ?")
            params.append(query.namespace)

        if query.source_sandbox_id:
            clauses.append("source_sandbox_id = ?")
            params.append(query.source_sandbox_id)

        if query.name is not None:
            clauses.append("name = ?")
            params.append(query.name)

        if query.states:
            clauses.append(f"state IN ({', '.join('?' for _ in query.states)})")
            params.extend(query.states)

        if query.reason is not None:
            clauses.append("reason = ?")
            params.append(query.reason)

        if query.after_created_at is not None and query.after_id is not None:
            after_created_at = self._datetime_to_str(query.after_created_at)
            clauses.append("(created_at < ? OR (created_at = ? AND id < ?))")
            params.extend([after_created_at, after_created_at, query.after_id])

        where_clause = f"WHERE {' AND '.join(clauses)}" if clauses else ""
        page = max(query.page, 1)
        page_size = max(query.page_size, 1)
        offset = (page - 1) * page_size

        with self._connection() as conn:
            total_items = conn.execute(
                f"SELECT COUNT(*) FROM snapshots {where_clause}",
                tuple(params),
            ).fetchone()[0]
            rows = conn.execute(
                f"""
                SELECT
                    id,
                    source_sandbox_id,
                    namespace,
                    name,
                    description,
                    mode,
                    restore_config,
                    state,
                    reason,
                    message,
                    last_transition_at,
                    created_at,
                    updated_at
                FROM snapshots
                {where_clause}
                ORDER BY created_at DESC, id DESC
                LIMIT ? OFFSET ?
                """,
                tuple([*params, page_size, offset]),
            ).fetchall()

        return SnapshotListResult(
            items=[self._row_to_record(row) for row in rows],
            total_items=total_items,
        )

    def update(self, record: SnapshotRecord) -> SnapshotRecord:
        with self._connection() as conn:
            conn.execute(
                """
                UPDATE snapshots
                SET
                    source_sandbox_id = ?,
                    namespace = ?,
                    name = ?,
                    description = ?,
                    mode = ?,
                    restore_config = ?,
                    state = ?,
                    reason = ?,
                    message = ?,
                    last_transition_at = ?,
                    created_at = ?,
                    updated_at = ?
                WHERE id = ?
                """,
                self._to_update_tuple(record) + (record.id,),
            )
        return record

    def update_if_state(
        self,
        record: SnapshotRecord,
        expected_state: SnapshotState,
        *,
        expected_reason: str | None = None,
    ) -> bool:
        where_clause = "WHERE id = ? AND state = ?"
        where_params: tuple[object, ...] = (record.id, expected_state.value)
        if expected_reason is not None:
            where_clause += " AND reason = ?"
            where_params += (expected_reason,)
        with self._connection() as conn:
            cursor = conn.execute(
                f"""
                UPDATE snapshots
                SET
                    source_sandbox_id = ?,
                    namespace = ?,
                    name = ?,
                    description = ?,
                    mode = ?,
                    restore_config = ?,
                    state = ?,
                    reason = ?,
                    message = ?,
                    last_transition_at = ?,
                    created_at = ?,
                    updated_at = ?
                {where_clause}
                """,
                self._to_update_tuple(record) + where_params,
            )
            return cursor.rowcount == 1

    def delete(self, snapshot_id: str) -> None:
        with self._connection() as conn:
            conn.execute("DELETE FROM snapshots WHERE id = ?", (snapshot_id,))

    def close(self) -> None:
        """SQLite connections are scoped to individual operations."""

    def _initialize_schema(self) -> None:
        with self._connection() as conn:
            # Serialize schema inspection and keep table replacement and index creation atomic.
            conn.execute("BEGIN IMMEDIATE")
            self._recover_interrupted_rebuild(conn)
            conn.execute(f"CREATE TABLE IF NOT EXISTS snapshots ({_SNAPSHOT_TABLE_COLUMNS})")
            self._migrate_add_namespace(conn)
            self._migrate_add_mode(conn)
            self._migrate_namespace_nullable(conn)
            conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_snapshots_source_sandbox_id "
                "ON snapshots(source_sandbox_id)"
            )
            conn.execute("CREATE INDEX IF NOT EXISTS idx_snapshots_state ON snapshots(state)")
            conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_snapshots_created_at ON snapshots(created_at DESC)"
            )
            conn.execute(
                "CREATE INDEX IF NOT EXISTS idx_snapshots_name_namespace ON snapshots(name, namespace)"
            )

    @staticmethod
    def _recover_interrupted_rebuild(conn: sqlite3.Connection) -> None:
        """Recover staging tables left by versions that committed each rebuild step."""
        tables = {
            row["name"]
            for row in conn.execute(
                "SELECT name FROM sqlite_master WHERE type = 'table' "
                "AND name IN ('snapshots', 'snapshots_new')"
            )
        }
        if "snapshots_new" not in tables:
            return
        if "snapshots" in tables:
            if conn.execute("SELECT 1 FROM snapshots_new LIMIT 1").fetchone() is None:
                conn.execute("DROP TABLE snapshots_new")
                return
            if conn.execute("SELECT 1 FROM snapshots LIMIT 1").fetchone() is not None:
                raise sqlite3.DatabaseError(
                    "snapshots and snapshots_new both contain rows after an interrupted migration. "
                    "Back up the database and reconcile the two tables before restarting."
                )
            conn.execute("DROP TABLE snapshots")
        conn.execute("ALTER TABLE snapshots_new RENAME TO snapshots")

    @staticmethod
    def _migrate_add_namespace(conn: sqlite3.Connection) -> None:
        """Add namespace column if missing (added for multi-tenant isolation)."""
        rows = conn.execute("PRAGMA table_info(snapshots)").fetchall()
        columns = {row["name"] for row in rows}
        if "namespace" not in columns:
            conn.execute("ALTER TABLE snapshots ADD COLUMN namespace TEXT DEFAULT NULL")

    @staticmethod
    def _migrate_add_mode(conn: sqlite3.Connection) -> None:
        """Add mode column if missing (snapshot artifact class, rootfs-only support)."""
        rows = conn.execute("PRAGMA table_info(snapshots)").fetchall()
        columns = {row["name"] for row in rows}
        if "mode" not in columns:
            conn.execute("ALTER TABLE snapshots ADD COLUMN mode TEXT")

    @staticmethod
    def _migrate_namespace_nullable(conn: sqlite3.Connection) -> None:
        """Convert namespace from NOT NULL to nullable for non-tenant mode."""
        rows = conn.execute("PRAGMA table_info(snapshots)").fetchall()
        if not any(row["name"] == "namespace" and row["notnull"] for row in rows):
            return

        conn.execute(f"CREATE TABLE snapshots_new ({_SNAPSHOT_TABLE_COLUMNS})")
        columns = (
            "id, source_sandbox_id, namespace, name, description, mode, restore_config, "
            "state, reason, message, last_transition_at, created_at, updated_at"
        )
        conn.execute(f"INSERT INTO snapshots_new ({columns}) SELECT {columns} FROM snapshots")
        conn.execute("DROP TABLE snapshots")
        conn.execute("ALTER TABLE snapshots_new RENAME TO snapshots")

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

    def _to_db_tuple(self, record: SnapshotRecord) -> tuple[object, ...]:
        return (
            record.id,
            record.source_sandbox_id,
            record.namespace,
            record.name,
            record.description,
            record.mode,
            json.dumps(record.restore_config.to_dict(), sort_keys=True),
            record.status.state.value,
            record.status.reason,
            record.status.message,
            self._datetime_to_str(record.status.last_transition_at),
            self._datetime_to_str(record.created_at),
            self._datetime_to_str(record.updated_at),
        )

    def _to_update_tuple(self, record: SnapshotRecord) -> tuple[object, ...]:
        """Column values in UPDATE SET order (no leading id)."""
        return self._to_db_tuple(record)[1:]

    @staticmethod
    def _datetime_to_str(value: datetime | None) -> str | None:
        if value is None:
            return None
        utc_val = (
            value.astimezone(timezone.utc)
            if value.tzinfo is not None
            else value.replace(tzinfo=timezone.utc)
        )
        return utc_val.isoformat(timespec="microseconds")

    @staticmethod
    def _row_to_record(row: sqlite3.Row) -> SnapshotRecord:
        restore_config = json.loads(row["restore_config"])
        created_at = SQLiteSnapshotRepository._str_to_datetime(row["created_at"])
        updated_at = SQLiteSnapshotRepository._str_to_datetime(row["updated_at"])
        assert created_at is not None and updated_at is not None
        return SnapshotRecord(
            id=row["id"],
            source_sandbox_id=row["source_sandbox_id"],
            namespace=row["namespace"],
            name=row["name"],
            description=row["description"],
            mode=row["mode"],
            restore_config=SnapshotRestoreConfig.from_dict(restore_config),
            status=SnapshotStatusRecord(
                state=SnapshotState(row["state"]),
                reason=row["reason"],
                message=row["message"],
                last_transition_at=SQLiteSnapshotRepository._str_to_datetime(
                    row["last_transition_at"]
                ),
            ),
            created_at=created_at,
            updated_at=updated_at,
        )

    @staticmethod
    def _str_to_datetime(value: str | None) -> datetime | None:
        if value is None:
            return None
        parsed = datetime.fromisoformat(value)
        return parsed if parsed.tzinfo is not None else parsed.replace(tzinfo=timezone.utc)


__all__ = [
    "SQLiteSnapshotRepository",
    "SQLITE_BUSY_TIMEOUT_MS",
]
