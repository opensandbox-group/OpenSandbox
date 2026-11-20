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
from dataclasses import replace
from datetime import datetime
from pathlib import Path
import sqlite3
from typing import overload
from uuid import uuid4

from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
    SnapshotVersion,
    SnapshotSubmission,
    SnapshotSubmissionPhase,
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
        version = SnapshotVersion(str(uuid4()), "1")
        persisted = replace(record, metadata_version=version)
        with self._connect() as conn:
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
                    error_code,
                    last_transition_at,
                    created_at,
                    updated_at,
                    metadata_uid,
                    metadata_revision
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                (*self._to_db_tuple(persisted), version.uid, 1),
            )
        return persisted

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
                    error_code,
                    last_transition_at,
                    created_at,
                    updated_at,
                    metadata_uid,
                    metadata_revision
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
                    error_code,
                    last_transition_at,
                    created_at,
                    updated_at,
                    metadata_uid,
                    metadata_revision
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

    def update(self, record: SnapshotRecord) -> SnapshotRecord | None:
        return self._update(record)

    def update_if_state(
        self, record: SnapshotRecord, expected_state: SnapshotState,
    ) -> SnapshotRecord | None:
        return self._update(record, expected_state)

    @staticmethod
    def _require_version(version: SnapshotVersion | None) -> SnapshotVersion:
        if version is None or not version.uid or not version.revision.isdecimal() or int(version.revision) < 1:
            raise ValueError("A persisted metadata version is required")
        return version

    def _update(
        self, record: SnapshotRecord, expected_state: SnapshotState | None = None,
    ) -> SnapshotRecord | None:
        version = self._require_version(record.metadata_version)
        state_clause = " AND state = ?" if expected_state is not None else ""
        params = (
            *self._to_db_tuple(record)[1:],
            record.id, version.uid, int(version.revision),
            *((expected_state.value,) if expected_state is not None else ()),
        )
        with self._connect() as conn:
            cursor = conn.execute(
                f"""
                UPDATE snapshots SET
                    source_sandbox_id = ?, name = ?, description = ?, restore_config = ?,
                    state = ?, reason = ?, message = ?, error_code = ?,
                    last_transition_at = ?, created_at = ?, updated_at = ?,
                    metadata_revision = metadata_revision + 1
                WHERE id = ? AND metadata_uid = ? AND metadata_revision = ?{state_clause}
                """,
                params,
            )
            if cursor.rowcount != 1:
                return None
        return replace(record, metadata_version=SnapshotVersion(version.uid, str(int(version.revision) + 1)))

    def delete(self, snapshot_id: str, *, expected_version: SnapshotVersion | None) -> bool:
        version = self._require_version(expected_version)
        with self._connect() as conn:
            # Keep the missing check in the same write transaction as the delete.
            conn.execute("BEGIN IMMEDIATE")
            row = conn.execute(
                "SELECT restore_config, metadata_uid, metadata_revision FROM snapshots WHERE id = ?",
                (snapshot_id,),
            ).fetchone()
            if row is not None:
                restore_config = json.loads(row["restore_config"])
                if restore_config.get("active_restore_references"):
                    return False
            cursor = conn.execute(
                "DELETE FROM snapshots WHERE id = ? AND metadata_uid = ? AND metadata_revision = ?",
                (snapshot_id, version.uid, int(version.revision)),
            )
            return cursor.rowcount == 1 or conn.execute(
                "SELECT 1 FROM snapshots WHERE id = ?", (snapshot_id,),
            ).fetchone() is None

    def close(self) -> None:
        """SQLite connections are scoped to individual operations."""

    def _initialize_schema(self) -> None:
        with self._connect() as conn:
            conn.executescript(
                """
                CREATE TABLE IF NOT EXISTS snapshots (
                    id TEXT PRIMARY KEY,
                    source_sandbox_id TEXT NOT NULL,
                    name TEXT,
                    description TEXT,
                    restore_config TEXT NOT NULL,
                    state TEXT NOT NULL,
                    reason TEXT,
                    message TEXT,
                    error_code TEXT,
                    last_transition_at TEXT,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                );

                CREATE INDEX IF NOT EXISTS idx_snapshots_source_sandbox_id
                    ON snapshots(source_sandbox_id);

                CREATE INDEX IF NOT EXISTS idx_snapshots_state
                    ON snapshots(state);

                CREATE INDEX IF NOT EXISTS idx_snapshots_created_at
                    ON snapshots(created_at DESC);
                """
            )
            conn.execute("BEGIN IMMEDIATE")
            columns = {
                row[1]
                for row in conn.execute("PRAGMA table_info(snapshots)").fetchall()
            }
            if "error_code" not in columns:
                conn.execute("ALTER TABLE snapshots ADD COLUMN error_code TEXT")
            if "metadata_uid" not in columns:
                conn.execute("ALTER TABLE snapshots ADD COLUMN metadata_uid TEXT")
            if "metadata_revision" not in columns:
                conn.execute("ALTER TABLE snapshots ADD COLUMN metadata_revision INTEGER NOT NULL DEFAULT 1")
            for row in conn.execute("SELECT id FROM snapshots WHERE metadata_uid IS NULL").fetchall():
                conn.execute("UPDATE snapshots SET metadata_uid = ? WHERE id = ?", (str(uuid4()), row["id"]))


    def _connect(self) -> sqlite3.Connection:
        conn = sqlite3.connect(self._db_path)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute(f"PRAGMA busy_timeout={SQLITE_BUSY_TIMEOUT_MS}")
        conn.row_factory = sqlite3.Row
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
            json.dumps(
                {
                    "snapshot_type": record.snapshot_type.value,
                    "active_restore_references": [
                        {
                            "sandbox_id": reference.sandbox_id,
                            "acquired_at": self._datetime_to_str(reference.acquired_at),
                        }
                        for reference in record.active_restore_references
                    ],
                    "submission": ({
                        "token": record.submission.token,
                        "runtime_name": record.submission.runtime_name,
                        "deadline": record.submission.deadline.isoformat(),
                        "phase": record.submission.phase.value,
                    } if record.submission else None),
                    **self._restore_config_to_dict(record.restore_config),
                },
                sort_keys=True,
            ),
            record.status.state.value,
            record.status.reason,
            record.status.message,
            record.status.error_code,
            self._datetime_to_str(record.status.last_transition_at),
            self._datetime_to_str(record.created_at),
            self._datetime_to_str(record.updated_at),
        )

    @staticmethod
    def _restore_config_to_dict(config: SnapshotRestoreConfig) -> dict[str, object]:
        artifact = config.artifact
        return {
            "image": config.image,
            "team_id": config.team_id,
            "artifact_uri": artifact.uri if artifact else None,
            "archive_sha256": artifact.digest if artifact else None,
            "artifact_size_bytes": artifact.size_bytes if artifact else None,
            "runtime_fingerprint": config.runtime_fingerprint,
            "resources": config.resources,
            "runtime_class_name": config.runtime_class_name,
            "runtime_uid": config.runtime_uid,
            "runtime_generation": config.runtime_generation,
        }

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
            submission=(SnapshotSubmission(
                token=submission["token"], runtime_name=submission["runtime_name"],
                deadline=datetime.fromisoformat(submission["deadline"]),
                phase=SnapshotSubmissionPhase(submission["phase"]),
            ) if submission else None),
            id=row["id"],
            source_sandbox_id=row["source_sandbox_id"],
            namespace=row["namespace"],
            name=row["name"],
            description=row["description"],
            snapshot_type=SnapshotType(restore_config.get("snapshot_type", SnapshotType.ROOTFS.value)),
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
                error_code=row["error_code"] if "error_code" in row.keys() else None,
                last_transition_at=SQLiteSnapshotRepository._str_to_datetime(row["last_transition_at"]),
            ),
            created_at=created_at,
            updated_at=updated_at,
        )

    def acquire_restore_reference(
        self, snapshot_id: str, reference: SnapshotRestoreReference
    ) -> SnapshotRecord | None:
        with self._connect() as conn:
            conn.execute("BEGIN IMMEDIATE")
            row = conn.execute("SELECT * FROM snapshots WHERE id = ?", (snapshot_id,)).fetchone()
            if row is None:
                return None
            current = self._row_to_record(row)
            if current.status.state is not SnapshotState.READY:
                return None
            if any(item.sandbox_id == reference.sandbox_id for item in current.active_restore_references):
                return current
            updated = replace(
                current,
                active_restore_references=(*current.active_restore_references, reference),
                updated_at=datetime.now(current.updated_at.tzinfo),
            )
            values = self._to_db_tuple(updated)
            cursor = conn.execute(
                """
                UPDATE snapshots SET restore_config = ?, updated_at = ?, metadata_revision = metadata_revision + 1
                WHERE id = ? AND metadata_uid = ? AND metadata_revision = ?
                """,
                (values[4], values[11], current.id, current.metadata_version.uid, int(current.metadata_version.revision)),
            )
            if cursor.rowcount != 1:
                return None
            return replace(updated, metadata_version=SnapshotVersion(
                current.metadata_version.uid, str(int(current.metadata_version.revision) + 1)
            ))

    def release_restore_reference(
        self, snapshot_id: str, sandbox_id: str
    ) -> SnapshotRecord | None:
        with self._connect() as conn:
            conn.execute("BEGIN IMMEDIATE")
            row = conn.execute("SELECT * FROM snapshots WHERE id = ?", (snapshot_id,)).fetchone()
            if row is None:
                return None
            current = self._row_to_record(row)
            references = tuple(
                item for item in current.active_restore_references if item.sandbox_id != sandbox_id
            )
            if len(references) == len(current.active_restore_references):
                return current
            updated = replace(
                current,
                active_restore_references=references,
                updated_at=datetime.now(current.updated_at.tzinfo),
            )
            values = self._to_db_tuple(updated)
            cursor = conn.execute(
                """
                UPDATE snapshots SET restore_config = ?, updated_at = ?, metadata_revision = metadata_revision + 1
                WHERE id = ? AND metadata_uid = ? AND metadata_revision = ?
                """,
                (values[4], values[11], current.id, current.metadata_version.uid, int(current.metadata_version.revision)),
            )
            if cursor.rowcount != 1:
                return None
            return replace(updated, metadata_version=SnapshotVersion(
                current.metadata_version.uid, str(int(current.metadata_version.revision) + 1)
            ))

    @staticmethod
    @overload
    def _str_to_datetime(value: str) -> datetime: ...

    @staticmethod
    @overload
    def _str_to_datetime(value: None) -> None: ...

    @staticmethod
    def _str_to_datetime(value: str | None) -> datetime | None:
        return datetime.fromisoformat(value) if value is not None else None


__all__ = [
    "SQLiteSnapshotRepository",
    "SQLITE_BUSY_TIMEOUT_MS",
]
