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

"""One-shot migration of snapshot records from SQLite to PostgreSQL."""

from __future__ import annotations

import json
import sqlite3
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any
from uuid import uuid4

from opensandbox_server.repositories.snapshots.postgresql import migrate_database

DEFAULT_SQLITE_SNAPSHOT_PATH = Path.home() / ".opensandbox" / "opensandbox.db"

_SNAPSHOT_TABLE_COLUMNS = (
    "id",
    "source_sandbox_id",
    "name",
    "description",
    "restore_config",
    "state",
    "reason",
    "message",
    "last_transition_at",
    "created_at",
    "updated_at",
)

_INSERT_SNAPSHOT = """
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
        %(last_transition_at)s,
        %(created_at)s,
        %(updated_at)s,
        %(metadata_uid)s,
        1
    )
    ON CONFLICT (id) DO NOTHING
    RETURNING id
"""


@dataclass(slots=True)
class SnapshotMigrationResult:
    """Counts for a completed SQLite-to-PostgreSQL migration run."""

    total: int
    migrated: int
    skipped: int
    dry_run: bool


def migrate_sqlite_snapshots_to_postgresql(
    sqlite_path: str | Path,
    postgresql_dsn: str,
    *,
    dry_run: bool = False,
) -> SnapshotMigrationResult:
    """Copy snapshot records from SQLite into PostgreSQL without modifying the source."""
    source_path = Path(sqlite_path).expanduser()
    if not source_path.is_file():
        raise FileNotFoundError(f"SQLite snapshot database not found: {source_path}")

    records = _read_sqlite_snapshots_read_only(source_path)
    if dry_run:
        existing_ids = _read_postgresql_snapshot_ids(postgresql_dsn)
        migrated = sum(1 for record in records if record["id"] not in existing_ids)
    else:
        migrated = _write_postgresql_snapshots(postgresql_dsn, records)

    return SnapshotMigrationResult(
        total=len(records),
        migrated=migrated,
        skipped=len(records) - migrated,
        dry_run=dry_run,
    )


def _read_sqlite_snapshots_read_only(db_path: Path) -> list[dict[str, Any]]:
    """Read every snapshot row without initializing or modifying the source schema."""
    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    conn.row_factory = sqlite3.Row
    try:
        table_info = conn.execute("PRAGMA table_info(snapshots)").fetchall()
        columns = {row["name"] for row in table_info}
        if not columns:
            return []
        selected = [column for column in _SNAPSHOT_TABLE_COLUMNS if column in columns]
        rows = conn.execute(
            f"SELECT {', '.join(selected)} FROM snapshots ORDER BY created_at DESC, id DESC"
        ).fetchall()
        records: list[dict[str, Any]] = []
        for row in rows:
            values = {column: row[column] for column in selected}
            for column in _SNAPSHOT_TABLE_COLUMNS:
                values.setdefault(column, None)
            records.append(values)
        return records
    finally:
        conn.close()


def _read_postgresql_snapshot_ids(dsn: str) -> set[str]:
    """Return existing target ids without creating or altering the schema."""
    import psycopg

    with psycopg.connect(dsn) as conn:
        row = conn.execute("SELECT to_regclass('snapshots')").fetchone()
        if row is None or row[0] is None:
            return set()
        ids = conn.execute("SELECT id FROM snapshots").fetchall()
        return {item[0] for item in ids}


def _write_postgresql_snapshots(dsn: str, records: list[dict[str, Any]]) -> int:
    """Ensure the target schema exists and insert records in one transaction."""
    import psycopg
    from psycopg.types.json import Jsonb

    # Reuse the versioned migration path so the target gets the same
    # snapshots table, indexes and migration ledger as the server.
    migrate_database(dsn)

    migrated = 0
    with psycopg.connect(dsn) as conn:
        for record in records:
            params = {
                **record,
                "restore_config": Jsonb(json.loads(record["restore_config"])),
                "last_transition_at": _normalize_datetime(record["last_transition_at"]),
                "created_at": _require_datetime(record["created_at"]),
                "updated_at": _require_datetime(record["updated_at"]),
                # Each imported row starts its own compare-and-swap lineage.
                "metadata_uid": str(uuid4()),
            }
            if conn.execute(_INSERT_SNAPSHOT, params).fetchone() is not None:
                migrated += 1
    return migrated


def _normalize_datetime(value: str | None) -> datetime | None:
    if value is None:
        return None
    result = datetime.fromisoformat(value)
    if result.tzinfo is None:
        return result.replace(tzinfo=timezone.utc)
    return result.astimezone(timezone.utc)


def _require_datetime(value: str | None) -> datetime:
    result = _normalize_datetime(value)
    if result is None:
        raise ValueError("snapshot row is missing a required timestamp")
    return result


__all__ = [
    "DEFAULT_SQLITE_SNAPSHOT_PATH",
    "SnapshotMigrationResult",
    "migrate_sqlite_snapshots_to_postgresql",
]
