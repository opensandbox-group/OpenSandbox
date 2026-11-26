# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# Copyright 2026 Alibaba Group Holding Ltd.
# Copyright 2026 The OpenSandbox Authors
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

"""PostgreSQL-backed snapshot repository."""

from __future__ import annotations

from collections.abc import Mapping
from datetime import datetime, timezone
import hashlib
from typing import Any, overload

from psycopg import sql
from psycopg.rows import dict_row
from psycopg.types.json import Jsonb
from psycopg_pool import ConnectionPool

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

POSTGRESQL_SCHEMA_LOCK_NAME = "opensandbox-server-snapshot-schema"
POSTGRESQL_MIGRATION_TABLE = "opensandbox_schema_migrations"
POSTGRESQL_MIGRATION_VERSION = "0001_snapshots"

_SNAPSHOT_MIGRATION_STATEMENTS = (
    """
    CREATE TABLE IF NOT EXISTS snapshots (
        id TEXT PRIMARY KEY,
        source_sandbox_id TEXT NOT NULL,
        name TEXT,
        description TEXT,
        restore_config JSONB NOT NULL,
        state TEXT NOT NULL,
        reason TEXT,
        message TEXT,
        last_transition_at TIMESTAMPTZ,
        created_at TIMESTAMPTZ NOT NULL,
        updated_at TIMESTAMPTZ NOT NULL
    )
    """,
    """
    CREATE INDEX IF NOT EXISTS idx_snapshots_source_sandbox_id
        ON snapshots(source_sandbox_id)
    """,
    """
    CREATE INDEX IF NOT EXISTS idx_snapshots_state
        ON snapshots(state)
    """,
    """
    CREATE INDEX IF NOT EXISTS idx_snapshots_created_at
        ON snapshots(created_at DESC)
    """,
)

_SNAPSHOT_MIGRATION_SQL = "\n".join(_SNAPSHOT_MIGRATION_STATEMENTS)

_SNAPSHOT_MIGRATION_CHECKSUM = hashlib.sha256(
    _SNAPSHOT_MIGRATION_SQL.encode("utf-8")
).hexdigest()

_SELECT_COLUMNS = """
    id,
    source_sandbox_id,
    name,
    description,
    restore_config,
    state,
    reason,
    message,
    last_transition_at,
    created_at,
    updated_at
"""

_UPDATE_COLUMNS = """
    source_sandbox_id = %(source_sandbox_id)s,
    name = %(name)s,
    description = %(description)s,
    restore_config = %(restore_config)s,
    state = %(state)s,
    reason = %(reason)s,
    message = %(message)s,
    last_transition_at = %(last_transition_at)s,
    created_at = %(created_at)s,
    updated_at = %(updated_at)s
"""


class PostgreSQLSnapshotRepository:
    """Connection-pooled PostgreSQL repository for persisted snapshot records."""

    def __init__(
        self,
        dsn: str,
        *,
        min_pool_size: int = 1,
        max_pool_size: int = 10,
        connect_timeout_seconds: int = 5,
        pool_timeout_seconds: float = 5.0,
        auto_migrate: bool = True,
    ) -> None:
        self._pool = ConnectionPool(
            conninfo=dsn,
            min_size=min_pool_size,
            max_size=max_pool_size,
            timeout=pool_timeout_seconds,
            kwargs={
                "connect_timeout": connect_timeout_seconds,
                "row_factory": dict_row,
            },
            open=False,
        )
        try:
            self._pool.open(wait=True, timeout=connect_timeout_seconds)
            if auto_migrate:
                self._initialize_schema()
            else:
                self._verify_schema()
        except BaseException:
            self._pool.close()
            raise

    def create(self, record: SnapshotRecord) -> SnapshotRecord:
        with self._pool.connection() as conn:
            conn.execute(
                """
                INSERT INTO snapshots (
                    id,
                    source_sandbox_id,
                    name,
                    description,
                    restore_config,
                    state,
                    reason,
                    message,
                    last_transition_at,
                    created_at,
                    updated_at
                ) VALUES (
                    %(id)s,
                    %(source_sandbox_id)s,
                    %(name)s,
                    %(description)s,
                    %(restore_config)s,
                    %(state)s,
                    %(reason)s,
                    %(message)s,
                    %(last_transition_at)s,
                    %(created_at)s,
                    %(updated_at)s
                )
                """,
                self._to_db_params(record),
            )
        return record

    def get(self, snapshot_id: str) -> SnapshotRecord | None:
        with self._pool.connection() as conn:
            row = conn.execute(
                f"SELECT {_SELECT_COLUMNS} FROM snapshots WHERE id = %s",
                (snapshot_id,),
            ).fetchone()
        return self._row_to_record(row) if row is not None else None

    def list(self, query: SnapshotListQuery) -> SnapshotListResult:
        clauses: list[sql.SQL] = []
        params: dict[str, Any] = {}

        if query.source_sandbox_id:
            clauses.append(sql.SQL("source_sandbox_id = %(source_sandbox_id)s"))
            params["source_sandbox_id"] = query.source_sandbox_id
        if query.states:
            clauses.append(sql.SQL("state = ANY(%(states)s)"))
            params["states"] = query.states
        if query.reasons:
            clauses.append(sql.SQL("reason = ANY(%(reasons)s)"))
            params["reasons"] = query.reasons

        where_sql = (
            sql.SQL("WHERE {}").format(sql.SQL(" AND ").join(clauses)) if clauses else sql.SQL("")
        )
        page = max(query.page, 1)
        page_size = max(query.page_size, 1)
        params["page_size"] = page_size
        params["offset"] = (page - 1) * page_size

        with self._pool.connection() as conn:
            total_row = conn.execute(
                sql.SQL("SELECT COUNT(*) AS total_items FROM snapshots {}").format(where_sql),
                params,
            ).fetchone()
            rows = conn.execute(
                sql.SQL("""
                SELECT {}
                FROM snapshots
                {}
                ORDER BY created_at DESC, id DESC
                LIMIT %(page_size)s OFFSET %(offset)s
                """).format(sql.SQL(_SELECT_COLUMNS), where_sql),
                params,
            ).fetchall()

        return SnapshotListResult(
            items=[self._row_to_record(row) for row in rows],
            total_items=int(total_row["total_items"]) if total_row is not None else 0,
        )

    def update(self, record: SnapshotRecord) -> SnapshotRecord:
        with self._pool.connection() as conn:
            conn.execute(
                f"""
                UPDATE snapshots
                SET {_UPDATE_COLUMNS}
                WHERE id = %(id)s
                """,
                self._to_db_params(record),
            )
        return record

    def update_if_state(
        self,
        record: SnapshotRecord,
        expected_state: SnapshotState,
    ) -> bool:
        params = self._to_db_params(record)
        params["expected_state"] = expected_state.value
        with self._pool.connection() as conn:
            row = conn.execute(
                f"""
                UPDATE snapshots
                SET {_UPDATE_COLUMNS}
                WHERE id = %(id)s AND state = %(expected_state)s
                RETURNING id
                """,
                params,
            ).fetchone()
        return row is not None

    def delete(self, snapshot_id: str) -> None:
        with self._pool.connection() as conn:
            conn.execute("DELETE FROM snapshots WHERE id = %s", (snapshot_id,))

    def close(self) -> None:
        self._pool.close()

    def _initialize_schema(self) -> None:
        """Apply the frozen snapshot migration and record its checksum.

        The advisory lock serializes concurrent server replicas. Existing
        deployments that predate the ledger are adopted by replaying the
        idempotent DDL once and recording the checksum.
        """
        ledger = sql.Identifier(POSTGRESQL_MIGRATION_TABLE)
        with self._pool.connection() as conn:
            conn.execute(
                "SELECT pg_advisory_xact_lock(hashtext(%s))",
                (POSTGRESQL_SCHEMA_LOCK_NAME,),
            )
            conn.execute(
                sql.SQL(
                    "CREATE TABLE IF NOT EXISTS {} ("
                    "version TEXT PRIMARY KEY, "
                    "checksum TEXT NOT NULL, "
                    "applied_at TIMESTAMPTZ NOT NULL DEFAULT now()"
                    ")"
                ).format(ledger)
            )
            row = conn.execute(
                sql.SQL("SELECT checksum FROM {} WHERE version = %s").format(ledger),
                (POSTGRESQL_MIGRATION_VERSION,),
            ).fetchone()
            if row is None:
                for statement in _SNAPSHOT_MIGRATION_STATEMENTS:
                    conn.execute(statement)
                conn.execute(
                    sql.SQL(
                        "INSERT INTO {} (version, checksum) VALUES (%s, %s) "
                        "ON CONFLICT DO NOTHING"
                    ).format(ledger),
                    (POSTGRESQL_MIGRATION_VERSION, _SNAPSHOT_MIGRATION_CHECKSUM),
                )
            elif not row["checksum"]:
                conn.execute(
                    sql.SQL("UPDATE {} SET checksum = %s WHERE version = %s").format(ledger),
                    (_SNAPSHOT_MIGRATION_CHECKSUM, POSTGRESQL_MIGRATION_VERSION),
                )
            elif row["checksum"] != _SNAPSHOT_MIGRATION_CHECKSUM:
                raise RuntimeError(
                    "OpenSandbox snapshot migration "
                    f"{POSTGRESQL_MIGRATION_VERSION} checksum mismatch: "
                    f"applied={row['checksum']} binary={_SNAPSHOT_MIGRATION_CHECKSUM}; "
                    "frozen migrations must not be edited"
                )

    def _verify_schema(self) -> None:
        """Read-only schema check used when store.postgresql.auto_migrate=false."""
        ledger = sql.Identifier(POSTGRESQL_MIGRATION_TABLE)
        with self._pool.connection() as conn:
            ledger_row = conn.execute(
                "SELECT to_regclass(%s) IS NOT NULL AS present",
                (POSTGRESQL_MIGRATION_TABLE,),
            ).fetchone()
            if ledger_row is None or not ledger_row["present"]:
                raise RuntimeError(
                    "OpenSandbox snapshot schema is not migrated "
                    f"(missing {POSTGRESQL_MIGRATION_TABLE}); run "
                    "'opensandbox-server migrate-db' or enable auto_migrate"
                )
            row = conn.execute(
                sql.SQL("SELECT checksum FROM {} WHERE version = %s").format(ledger),
                (POSTGRESQL_MIGRATION_VERSION,),
            ).fetchone()
            if row is None:
                raise RuntimeError(
                    "OpenSandbox snapshot migration "
                    f"{POSTGRESQL_MIGRATION_VERSION} is not recorded; run "
                    "'opensandbox-server migrate-db'"
                )
            if row["checksum"] != _SNAPSHOT_MIGRATION_CHECKSUM:
                raise RuntimeError(
                    "OpenSandbox snapshot migration "
                    f"{POSTGRESQL_MIGRATION_VERSION} checksum mismatch: "
                    f"applied={row['checksum']} binary={_SNAPSHOT_MIGRATION_CHECKSUM}"
                )
            table_row = conn.execute(
                "SELECT to_regclass(%s) IS NOT NULL AS present",
                ("snapshots",),
            ).fetchone()
            if table_row is None or not table_row["present"]:
                raise RuntimeError(
                    "OpenSandbox snapshot table 'snapshots' is missing; run "
                    "'opensandbox-server migrate-db'"
                )

    @staticmethod
    def _to_db_params(record: SnapshotRecord) -> dict[str, Any]:
        return {
            "id": record.id,
            "source_sandbox_id": record.source_sandbox_id,
            "name": record.name,
            "description": record.description,
            "restore_config": Jsonb({
                "image": record.restore_config.image,
                "team_id": record.restore_config.team_id,
            }),
            "state": record.status.state.value,
            "reason": record.status.reason,
            "message": record.status.message,
            "last_transition_at": PostgreSQLSnapshotRepository._normalize_datetime(
                record.status.last_transition_at
            ),
            "created_at": PostgreSQLSnapshotRepository._normalize_datetime(record.created_at),
            "updated_at": PostgreSQLSnapshotRepository._normalize_datetime(record.updated_at),
        }

    @staticmethod
    @overload
    def _normalize_datetime(value: None) -> None: ...

    @staticmethod
    @overload
    def _normalize_datetime(value: datetime) -> datetime: ...

    @staticmethod
    def _normalize_datetime(value: datetime | None) -> datetime | None:
        if value is None:
            return None
        if value.tzinfo is None:
            return value.replace(tzinfo=timezone.utc)
        return value.astimezone(timezone.utc)

    @staticmethod
    def _row_to_record(row: Mapping[str, Any]) -> SnapshotRecord:
        restore_config = row["restore_config"]
        return SnapshotRecord(
            id=row["id"],
            source_sandbox_id=row["source_sandbox_id"],
            name=row["name"],
            description=row["description"],
            restore_config=SnapshotRestoreConfig(
                image=restore_config.get("image"),
                team_id=restore_config.get("team_id"),
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState(row["state"]),
                reason=row["reason"],
                message=row["message"],
                last_transition_at=PostgreSQLSnapshotRepository._normalize_datetime(
                    row["last_transition_at"]
                ),
            ),
            created_at=PostgreSQLSnapshotRepository._normalize_datetime(row["created_at"]),
            updated_at=PostgreSQLSnapshotRepository._normalize_datetime(row["updated_at"]),
        )


def migrate_database(dsn: str) -> None:
    """Apply the snapshot schema migration and exit.

    Used by `opensandbox-server migrate-db`, typically from a deployment
    init container with a DDL-capable DSN.
    """
    repository = PostgreSQLSnapshotRepository(
        dsn,
        min_pool_size=0,
        max_pool_size=2,
        auto_migrate=True,
    )
    repository.close()


def verify_database(dsn: str) -> None:
    """Verify the snapshot schema without performing DDL.

    Used by `opensandbox-server verify-db` and by the server when
    store.postgresql.auto_migrate=false.
    """
    repository = PostgreSQLSnapshotRepository(
        dsn,
        min_pool_size=0,
        max_pool_size=2,
        auto_migrate=False,
    )
    repository.close()


__all__ = [
    "POSTGRESQL_MIGRATION_TABLE",
    "POSTGRESQL_MIGRATION_VERSION",
    "POSTGRESQL_SCHEMA_LOCK_NAME",
    "PostgreSQLSnapshotRepository",
    "migrate_database",
    "verify_database",
]
