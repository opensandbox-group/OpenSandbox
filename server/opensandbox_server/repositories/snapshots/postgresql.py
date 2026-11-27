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
from dataclasses import replace
from datetime import datetime, timezone
import hashlib
from typing import TYPE_CHECKING, Any, overload

if TYPE_CHECKING:
    from typing_extensions import LiteralString
from uuid import uuid4

from psycopg import sql
from psycopg.rows import dict_row
from psycopg.types.json import Jsonb
from psycopg_pool import ConnectionPool

from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotSubmission,
    SnapshotSubmissionPhase,
    SnapshotType,
    SnapshotVersion,
)
from opensandbox_server.services.snapshot_repository import (
    SnapshotListQuery,
    SnapshotListResult,
)

POSTGRESQL_SCHEMA_LOCK_NAME = "opensandbox-server-snapshot-schema"
POSTGRESQL_MIGRATION_TABLE = "opensandbox_schema_migrations"

_SNAPSHOT_MIGRATION_STATEMENTS: tuple[LiteralString, ...] = (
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

# The record CAS columns live in their own frozen migration so databases that
# already recorded 0001 keep a matching checksum and only replay the additions.
_SNAPSHOT_CAS_MIGRATION_STATEMENTS: tuple[LiteralString, ...] = (
    """
    ALTER TABLE snapshots ADD COLUMN IF NOT EXISTS error_code TEXT
    """,
    """
    ALTER TABLE snapshots ADD COLUMN IF NOT EXISTS metadata_uid TEXT
    """,
    """
    ALTER TABLE snapshots ADD COLUMN IF NOT EXISTS metadata_revision INTEGER NOT NULL DEFAULT 1
    """,
    """
    CREATE INDEX IF NOT EXISTS idx_snapshots_metadata
        ON snapshots(metadata_uid, metadata_revision)
    """,
)

_SNAPSHOT_MIGRATIONS: tuple[tuple[str, tuple[LiteralString, ...]], ...] = (
    ("0001_snapshots", _SNAPSHOT_MIGRATION_STATEMENTS),
    ("0002_snapshot_record_cas", _SNAPSHOT_CAS_MIGRATION_STATEMENTS),
)

POSTGRESQL_MIGRATION_VERSION = _SNAPSHOT_MIGRATIONS[-1][0]

_SNAPSHOT_MIGRATION_SQL = "\n".join(_SNAPSHOT_MIGRATION_STATEMENTS)

_SNAPSHOT_MIGRATION_CHECKSUM = hashlib.sha256(
    _SNAPSHOT_MIGRATION_SQL.encode("utf-8")
).hexdigest()

_MIGRATION_CHECKSUMS = {
    version: hashlib.sha256("\n".join(statements).encode("utf-8")).hexdigest()
    for version, statements in _SNAPSHOT_MIGRATIONS
}

_SELECT_COLUMNS = """
    id,
    source_sandbox_id,
    name,
    description,
    restore_config,
    state,
    reason,
    message,
    error_code,
    last_transition_at,
    created_at,
    updated_at,
    metadata_uid,
    metadata_revision
"""

_UPDATE_COLUMNS = """
    source_sandbox_id = %(source_sandbox_id)s,
    name = %(name)s,
    description = %(description)s,
    restore_config = %(restore_config)s,
    state = %(state)s,
    reason = %(reason)s,
    message = %(message)s,
    error_code = %(error_code)s,
    last_transition_at = %(last_transition_at)s,
    created_at = %(created_at)s,
    updated_at = %(updated_at)s,
    metadata_revision = metadata_revision + 1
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
        version = SnapshotVersion(str(uuid4()), "1")
        persisted = replace(record, metadata_version=version)
        params = self._to_db_params(persisted)
        params["metadata_uid"] = version.uid
        params["metadata_revision"] = 1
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
                    error_code,
                    last_transition_at,
                    created_at,
                    updated_at,
                    metadata_uid,
                    metadata_revision
                ) VALUES (
                    %(id)s,
                    %(source_sandbox_id)s,
                    %(name)s,
                    %(description)s,
                    %(restore_config)s,
                    %(state)s,
                    %(reason)s,
                    %(message)s,
                    %(error_code)s,
                    %(last_transition_at)s,
                    %(created_at)s,
                    %(updated_at)s,
                    %(metadata_uid)s,
                    %(metadata_revision)s
                )
                """,
                params,
            )
        return persisted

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

    def update(self, record: SnapshotRecord) -> SnapshotRecord | None:
        version = self._require_version(record.metadata_version)
        params = self._to_db_params(record)
        params["expected_uid"] = version.uid
        params["expected_revision"] = int(version.revision)
        with self._pool.connection() as conn:
            row = conn.execute(
                f"""
                UPDATE snapshots
                SET {_UPDATE_COLUMNS}
                WHERE id = %(id)s
                  AND metadata_uid = %(expected_uid)s
                  AND metadata_revision = %(expected_revision)s
                RETURNING metadata_revision
                """,
                params,
            ).fetchone()
        if row is None:
            return None
        return replace(
            record,
            metadata_version=SnapshotVersion(version.uid, str(row["metadata_revision"])),
        )

    def update_if_state(
        self,
        record: SnapshotRecord,
        expected_state: SnapshotState,
    ) -> SnapshotRecord | None:
        version = record.metadata_version
        params = self._to_db_params(record)
        params["expected_state"] = expected_state.value
        clause = "id = %(id)s AND state = %(expected_state)s"
        if version is not None:
            validated = self._require_version(version)
            params["expected_uid"] = validated.uid
            params["expected_revision"] = int(validated.revision)
            clause += (
                " AND metadata_uid = %(expected_uid)s"
                " AND metadata_revision = %(expected_revision)s"
            )
        with self._pool.connection() as conn:
            row = conn.execute(
                f"""
                UPDATE snapshots
                SET {_UPDATE_COLUMNS}
                WHERE {clause}
                RETURNING metadata_uid, metadata_revision
                """,
                params,
            ).fetchone()
        if row is None:
            return None
        return replace(
            record,
            metadata_version=SnapshotVersion(
                row["metadata_uid"], str(row["metadata_revision"])
            ),
        )

    def delete(self, snapshot_id: str, *, expected_version: SnapshotVersion | None) -> bool:
        version = self._require_version(expected_version)
        with self._pool.connection() as conn:
            # The reference guard and the versioned delete share one transaction so
            # a concurrent restore cannot attach to a row this call removes.
            row = conn.execute(
                "SELECT restore_config FROM snapshots WHERE id = %s FOR UPDATE",
                (snapshot_id,),
            ).fetchone()
            if row is not None:
                restore_config = row["restore_config"] or {}
                if restore_config.get("active_restore_references"):
                    return False
            deleted = conn.execute(
                """
                DELETE FROM snapshots
                WHERE id = %s AND metadata_uid = %s AND metadata_revision = %s
                RETURNING id
                """,
                (snapshot_id, version.uid, int(version.revision)),
            ).fetchone()
            if deleted is not None:
                return True
            remaining = conn.execute(
                "SELECT 1 FROM snapshots WHERE id = %s", (snapshot_id,)
            ).fetchone()
        return remaining is None

    @staticmethod
    def _require_version(version: SnapshotVersion | None) -> SnapshotVersion:
        if (
            version is None
            or not version.uid
            or not version.revision.isdecimal()
            or int(version.revision) < 1
        ):
            raise ValueError("A persisted metadata version is required")
        return version

    def acquire_restore_reference(
        self, snapshot_id: str, reference: SnapshotRestoreReference
    ) -> SnapshotRecord | None:
        with self._pool.connection() as conn:
            row = conn.execute(
                f"SELECT {_SELECT_COLUMNS} FROM snapshots WHERE id = %s FOR UPDATE",
                (snapshot_id,),
            ).fetchone()
            if row is None:
                return None
            current = self._row_to_record(row)
            if current.status.state is not SnapshotState.READY:
                return None
            if any(
                item.sandbox_id == reference.sandbox_id
                for item in current.active_restore_references
            ):
                return current
            updated = replace(
                current,
                active_restore_references=(*current.active_restore_references, reference),
                updated_at=datetime.now(current.updated_at.tzinfo),
            )
            return self._write_references(conn, current, updated)

    def release_restore_reference(
        self, snapshot_id: str, sandbox_id: str
    ) -> SnapshotRecord | None:
        with self._pool.connection() as conn:
            row = conn.execute(
                f"SELECT {_SELECT_COLUMNS} FROM snapshots WHERE id = %s FOR UPDATE",
                (snapshot_id,),
            ).fetchone()
            if row is None:
                return None
            current = self._row_to_record(row)
            references = tuple(
                item
                for item in current.active_restore_references
                if item.sandbox_id != sandbox_id
            )
            if len(references) == len(current.active_restore_references):
                return current
            updated = replace(
                current,
                active_restore_references=references,
                updated_at=datetime.now(current.updated_at.tzinfo),
            )
            return self._write_references(conn, current, updated)

    def _write_references(self, conn, current: SnapshotRecord, updated: SnapshotRecord) -> SnapshotRecord | None:
        """Persist a reference-only change under the row's current version."""
        version = self._require_version(current.metadata_version)
        params = self._to_db_params(updated)
        params["expected_uid"] = version.uid
        params["expected_revision"] = int(version.revision)
        row = conn.execute(
            """
            UPDATE snapshots
            SET restore_config = %(restore_config)s,
                updated_at = %(updated_at)s,
                metadata_revision = metadata_revision + 1
            WHERE id = %(id)s
              AND metadata_uid = %(expected_uid)s
              AND metadata_revision = %(expected_revision)s
            RETURNING metadata_revision
            """,
            params,
        ).fetchone()
        if row is None:
            return None
        return replace(
            updated,
            metadata_version=SnapshotVersion(version.uid, str(row["metadata_revision"])),
        )

    def close(self) -> None:
        self._pool.close()

    def _initialize_schema(self) -> None:
        """Apply the frozen snapshot migrations and record their checksums.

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
            applied: set[str] = set()
            for version, statements in _SNAPSHOT_MIGRATIONS:
                expected = _MIGRATION_CHECKSUMS[version]
                row = conn.execute(
                    sql.SQL("SELECT checksum FROM {} WHERE version = %s").format(ledger),
                    (version,),
                ).fetchone()
                if row is None:
                    for statement in statements:
                        conn.execute(statement)
                    conn.execute(
                        sql.SQL(
                            "INSERT INTO {} (version, checksum) VALUES (%s, %s) "
                            "ON CONFLICT DO NOTHING"
                        ).format(ledger),
                        (version, expected),
                    )
                    applied.add(version)
                elif not row["checksum"]:
                    conn.execute(
                        sql.SQL("UPDATE {} SET checksum = %s WHERE version = %s").format(ledger),
                        (expected, version),
                    )
                elif row["checksum"] != expected:
                    raise RuntimeError(
                        "OpenSandbox snapshot migration "
                        f"{version} checksum mismatch: "
                        f"applied={row['checksum']} binary={expected}; "
                        "frozen migrations must not be edited"
                    )
            if "0002_snapshot_record_cas" in applied:
                self._backfill_metadata_version(conn)

    @staticmethod
    def _backfill_metadata_version(conn) -> None:
        """Give rows created before the CAS migration their own version."""
        rows = conn.execute(
            "SELECT id FROM snapshots WHERE metadata_uid IS NULL"
        ).fetchall()
        for row in rows:
            conn.execute(
                "UPDATE snapshots SET metadata_uid = %s WHERE id = %s AND metadata_uid IS NULL",
                (str(uuid4()), row["id"]),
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
            for version, _statements in _SNAPSHOT_MIGRATIONS:
                expected = _MIGRATION_CHECKSUMS[version]
                row = conn.execute(
                    sql.SQL("SELECT checksum FROM {} WHERE version = %s").format(ledger),
                    (version,),
                ).fetchone()
                if row is None:
                    raise RuntimeError(
                        "OpenSandbox snapshot migration "
                        f"{version} is not recorded; run "
                        "'opensandbox-server migrate-db'"
                    )
                if row["checksum"] != expected:
                    raise RuntimeError(
                        "OpenSandbox snapshot migration "
                        f"{version} checksum mismatch: "
                        f"applied={row['checksum']} binary={expected}"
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
            "restore_config": Jsonb(PostgreSQLSnapshotRepository._config_blob(record)),
            "state": record.status.state.value,
            "reason": record.status.reason,
            "message": record.status.message,
            "error_code": record.status.error_code,
            "last_transition_at": PostgreSQLSnapshotRepository._normalize_datetime(
                record.status.last_transition_at
            ),
            "created_at": PostgreSQLSnapshotRepository._normalize_datetime(record.created_at),
            "updated_at": PostgreSQLSnapshotRepository._normalize_datetime(record.updated_at),
        }

    @staticmethod
    def _config_blob(record: SnapshotRecord) -> dict[str, Any]:
        """Serialize the whole record payload into the single JSONB column.

        The SQLite backend stores the snapshot type, restore references and the
        in-flight submission alongside the restore configuration; PostgreSQL
        mirrors that shape so both backends round-trip identical records.
        """
        artifact = record.restore_config.artifact
        return {
            "snapshot_type": record.snapshot_type.value,
            "active_restore_references": [
                {
                    "sandbox_id": reference.sandbox_id,
                    "acquired_at": PostgreSQLSnapshotRepository._normalize_datetime(
                        reference.acquired_at
                    ).isoformat(),
                }
                for reference in record.active_restore_references
            ],
            "submission": (
                {
                    "token": record.submission.token,
                    "runtime_name": record.submission.runtime_name,
                    "deadline": PostgreSQLSnapshotRepository._normalize_datetime(
                        record.submission.deadline
                    ).isoformat(),
                    "phase": record.submission.phase.value,
                }
                if record.submission
                else None
            ),
            "image": record.restore_config.image,
            "team_id": record.restore_config.team_id,
            "artifact_uri": artifact.uri if artifact else None,
            "archive_sha256": artifact.digest if artifact else None,
            "artifact_size_bytes": artifact.size_bytes if artifact else None,
            "runtime_fingerprint": record.restore_config.runtime_fingerprint,
            "resources": record.restore_config.resources,
            "runtime_class_name": record.restore_config.runtime_class_name,
            "runtime_uid": record.restore_config.runtime_uid,
            "runtime_generation": record.restore_config.runtime_generation,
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
        restore_config = row["restore_config"] or {}
        submission = restore_config.get("submission")
        return SnapshotRecord(
            metadata_version=SnapshotVersion(row["metadata_uid"], str(row["metadata_revision"])),
            active_restore_references=tuple(
                SnapshotRestoreReference(
                    sandbox_id=item["sandbox_id"],
                    acquired_at=datetime.fromisoformat(item["acquired_at"]),
                )
                for item in restore_config.get("active_restore_references", [])
            ),
            submission=(
                SnapshotSubmission(
                    token=submission["token"],
                    runtime_name=submission["runtime_name"],
                    deadline=datetime.fromisoformat(submission["deadline"]),
                    phase=SnapshotSubmissionPhase(submission["phase"]),
                )
                if submission
                else None
            ),
            id=row["id"],
            source_sandbox_id=row["source_sandbox_id"],
            name=row["name"],
            description=row["description"],
            snapshot_type=SnapshotType(
                restore_config.get("snapshot_type", SnapshotType.ROOTFS.value)
            ),
            restore_config=SnapshotRestoreConfig(
                image=restore_config.get("image"),
                team_id=restore_config.get("team_id"),
                artifact=(
                    SnapshotArtifact(
                        uri=restore_config["artifact_uri"],
                        digest=restore_config.get("archive_sha256"),
                        size_bytes=restore_config.get("artifact_size_bytes"),
                    )
                    if restore_config.get("artifact_uri")
                    else None
                ),
                runtime_fingerprint=restore_config.get("runtime_fingerprint"),
                resources=restore_config.get("resources"),
                runtime_class_name=restore_config.get("runtime_class_name"),
                runtime_uid=restore_config.get("runtime_uid"),
                runtime_generation=restore_config.get("runtime_generation"),
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState(row["state"]),
                reason=row["reason"],
                message=row["message"],
                error_code=row.get("error_code"),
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
