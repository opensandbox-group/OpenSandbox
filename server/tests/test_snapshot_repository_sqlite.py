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

from datetime import datetime, timedelta
import sqlite3

import pytest

from opensandbox_server.repositories.snapshots import factory as factory_module
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.repositories.snapshots.sqlite import (
    SQLITE_BUSY_TIMEOUT_MS,
    SQLiteSnapshotRepository,
)
from opensandbox_server.config import AppConfig, RuntimeConfig, StoreConfig
from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery


class TestSQLiteSnapshotRepositoryContract(SnapshotRepositoryContract):
    @pytest.fixture
    def repository(self, tmp_path) -> SQLiteSnapshotRepository:
        return SQLiteSnapshotRepository(tmp_path / "snapshots.db")


def test_legacy_restore_config_defaults_without_schema_changes(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _record("snap-001", "sbx-001", datetime.utcnow())

    record = repo.create(record)
    loaded = repo.get("snap-001")

    assert loaded is not None
    assert loaded.id == "snap-001"
    assert loaded.source_sandbox_id == "sbx-001"
    assert loaded.restore_config.image == record.restore_config.image
    assert loaded.status.state == SnapshotState.CREATING


def test_sqlite_snapshot_repository_enables_wal_and_busy_timeout(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")

    with repo._connect() as conn:
        journal_mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
        busy_timeout = conn.execute("PRAGMA busy_timeout").fetchone()[0]

    assert journal_mode.lower() == "wal"
    assert busy_timeout == SQLITE_BUSY_TIMEOUT_MS


@pytest.fixture
def legacy_snapshot_db(tmp_path):
    db_path = tmp_path / "legacy-snapshots.db"
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            """
            CREATE TABLE snapshots (
                id TEXT PRIMARY KEY,
                source_sandbox_id TEXT NOT NULL,
                name TEXT,
                description TEXT,
                restore_config TEXT NOT NULL,
                state TEXT NOT NULL,
                reason TEXT,
                message TEXT,
                last_transition_at TEXT,
                created_at TEXT NOT NULL,
                updated_at TEXT NOT NULL
            )
            """
        )

    first = repo.create(first)
    second = repo.create(second)
    third = repo.create(third)

    page = repo.list(
        SnapshotListQuery(page=1, page_size=10, source_sandbox_id="sbx-001", states=["Ready"])
    )

    assert page.total_items == 1
    assert [item.id for item in page.items] == ["snap-002"]

    updated = SnapshotRecord(
        id=first.id,
        metadata_version=first.metadata_version,
        source_sandbox_id=first.source_sandbox_id,
        name=first.name,
        description=first.description,
        restore_config=SnapshotRestoreConfig(image="registry.example.com/snapshots/snap-001:v2"),
        status=SnapshotStatusRecord(
            state=SnapshotState.READY,
            reason="snapshot_ready",
            message="Snapshot is ready.",
            last_transition_at=now + timedelta(seconds=3),
        ),
        created_at=first.created_at,
        updated_at=now + timedelta(seconds=3),
    )
    repo.update(updated)

    loaded = repo.get("snap-001")
    assert loaded is not None
    assert loaded.status.state == SnapshotState.READY
    assert loaded.restore_config.image == "registry.example.com/snapshots/snap-001:v2"


def test_sqlite_snapshot_repository_update_if_state_is_atomic(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    now = datetime.utcnow()
    original = _record("snap-001", "sbx-001", now, state=SnapshotState.CREATING)
    original = repo.create(original)

    ready = SnapshotRecord(
        id=original.id,
        metadata_version=original.metadata_version,
        source_sandbox_id=original.source_sandbox_id,
        name=original.name,
        description=original.description,
        restore_config=SnapshotRestoreConfig(image="opensandbox-snapshots:snap-001"),
        status=SnapshotStatusRecord(
            state=SnapshotState.READY,
            reason="snapshot_ready",
            message="Snapshot is ready.",
            last_transition_at=now + timedelta(seconds=1),
        ),
        created_at=original.created_at,
        updated_at=now + timedelta(seconds=1),
    )
    failed = SnapshotRecord(
        id=original.id,
        metadata_version=original.metadata_version,
        source_sandbox_id=original.source_sandbox_id,
        name=original.name,
        description=original.description,
        restore_config=original.restore_config,
        status=SnapshotStatusRecord(
            state=SnapshotState.FAILED,
            reason="snapshot_failed",
            message="Snapshot failed.",
            last_transition_at=now + timedelta(seconds=2),
        ),
        created_at=original.created_at,
        updated_at=now + timedelta(seconds=2),
    )

    assert repo.update_if_state(ready, SnapshotState.CREATING) is not None
    assert repo.update_if_state(failed, SnapshotState.CREATING) is None


@pytest.mark.parametrize("mode", [None, "rootfsOnly"], ids=["pre-mode", "stored-mode"])
def test_interrupted_namespace_migration_rolls_back_and_can_be_retried(
    legacy_snapshot_db, mode
) -> None:
    with sqlite3.connect(legacy_snapshot_db) as conn:
        conn.execute("ALTER TABLE snapshots ADD COLUMN namespace TEXT NOT NULL DEFAULT ''")
        conn.execute("UPDATE snapshots SET namespace = 'tenant-a'")
        if mode is not None:
            conn.execute("ALTER TABLE snapshots ADD COLUMN mode TEXT")
            conn.execute("UPDATE snapshots SET mode = ?", (mode,))

    def deny_staging_rename(action, _database, table, _schema, _trigger):
        if action == sqlite3.SQLITE_ALTER_TABLE and table == "snapshots_new":
            return sqlite3.SQLITE_DENY
        return sqlite3.SQLITE_OK

    class FailOnRename(SQLiteSnapshotRepository):
        def _connect(self):
            conn = super()._connect()
            conn.set_authorizer(deny_staging_rename)
            return conn

    with pytest.raises(sqlite3.DatabaseError, match="not authorized"):
        FailOnRename(legacy_snapshot_db)

    with sqlite3.connect(legacy_snapshot_db) as conn:
        assert conn.execute("SELECT id, namespace FROM snapshots").fetchall() == [
            ("snap-old", "tenant-a")
        ]
        assert (
            conn.execute("SELECT name FROM sqlite_master WHERE name = 'snapshots_new'").fetchone()
            is None
        )

    repo = SQLiteSnapshotRepository(legacy_snapshot_db)
    record = repo.get("snap-old")
    assert record is not None and record.namespace == "tenant-a"
    assert record.mode == mode
    with repo._connect() as conn:
        namespace = next(
            row
            for row in conn.execute("PRAGMA table_info(snapshots)")
            if row["name"] == "namespace"
        )
        assert not namespace["notnull"]
        indexes = {row["name"] for row in conn.execute("PRAGMA index_list(snapshots)")}
        assert {
            "idx_snapshots_source_sandbox_id",
            "idx_snapshots_state",
            "idx_snapshots_created_at",
            "idx_snapshots_name_namespace",
        } <= indexes
    assert SQLiteSnapshotRepository(legacy_snapshot_db).get(record.id) == record


@pytest.fixture
def interrupted_snapshot_db(legacy_snapshot_db):
    with sqlite3.connect(legacy_snapshot_db) as conn:
        conn.execute("ALTER TABLE snapshots ADD COLUMN namespace TEXT DEFAULT NULL")
        (schema,) = conn.execute(
            "SELECT sql FROM sqlite_master WHERE name = 'snapshots'"
        ).fetchone()
        conn.execute("ALTER TABLE snapshots RENAME TO snapshots_new")
    return legacy_snapshot_db, schema


def test_retries_rebuild_with_empty_staging_table(legacy_snapshot_db) -> None:
    with sqlite3.connect(legacy_snapshot_db) as conn:
        conn.execute("ALTER TABLE snapshots ADD COLUMN namespace TEXT NOT NULL DEFAULT ''")
        conn.execute("CREATE TABLE snapshots_new AS SELECT * FROM snapshots WHERE 0")

    repo = SQLiteSnapshotRepository(legacy_snapshot_db)
    record = repo.get("snap-old")
    assert record is not None and record.source_sandbox_id == "sbx-old"


@pytest.mark.parametrize(
    "recreated_catalog", [False, True], ids=["missing-catalog", "empty-catalog"]
)
def test_recovers_rows_left_in_staging_by_older_versions(
    interrupted_snapshot_db, recreated_catalog
) -> None:
    db_path, schema = interrupted_snapshot_db
    if recreated_catalog:
        with sqlite3.connect(db_path) as conn:
            conn.execute(schema)

    repo = SQLiteSnapshotRepository(db_path)
    record = repo.get("snap-old")
    assert record is not None and record.source_sandbox_id == "sbx-old"
    with repo._connect() as conn:
        assert (
            conn.execute("SELECT name FROM sqlite_master WHERE name = 'snapshots_new'").fetchone()
            is None
        )


def test_preserves_both_catalogs_when_both_contain_rows(interrupted_snapshot_db) -> None:
    db_path, schema = interrupted_snapshot_db
    with sqlite3.connect(db_path) as conn:
        conn.execute(schema)
        conn.execute("INSERT INTO snapshots SELECT * FROM snapshots_new")
        conn.execute("UPDATE snapshots SET id = 'snap-after-restart'")

    with pytest.raises(sqlite3.DatabaseError, match="both contain"):
        SQLiteSnapshotRepository(db_path)
    with sqlite3.connect(db_path) as conn:
        assert conn.execute("SELECT id FROM snapshots").fetchall() == [("snap-after-restart",)]
        assert conn.execute("SELECT id FROM snapshots_new").fetchall() == [("snap-old",)]


def test_sqlite_snapshot_repository_round_trips_vm_metadata_and_updates_atomically(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    now = datetime.utcnow()
    record = SnapshotRecord(
        id="snap-vm-001",
        source_sandbox_id="sbx-vm-001",
        snapshot_type=SnapshotType.VM_SNAPSHOT,
        restore_config=SnapshotRestoreConfig(
            runtime_class_name="kata-fc",
            artifact=SnapshotArtifact(
                uri="s3://snapshots/snap-vm-001",
                digest="sha256:abc123",
                size_bytes=4096,
            ),
            runtime_fingerprint={"kata": "4.1.0"},
            resources={"cpu": "2", "memory": "4Gi"},
        ),
        status=SnapshotStatusRecord(
            state=SnapshotState.CREATING,
            error_code="CHECKPOINT_TIMEOUT",
        ),
        created_at=now,
        updated_at=now,
    )
    record = repo.create(record)

    loaded = repo.get(record.id)
    assert loaded is not None
    assert loaded.snapshot_type is SnapshotType.VM_SNAPSHOT
    assert loaded.restore_config.artifact is not None
    assert loaded.restore_config.artifact.size_bytes == 4096
    assert loaded.restore_config.runtime_fingerprint == {"kata": "4.1.0"}
    assert loaded.restore_config.resources == {"cpu": "2", "memory": "4Gi"}
    assert loaded.status.error_code == "CHECKPOINT_TIMEOUT"

    ready = SnapshotRecord(
        id=record.id,
        metadata_version=record.metadata_version,
        source_sandbox_id=record.source_sandbox_id,
        snapshot_type=record.snapshot_type,
        restore_config=record.restore_config,
        status=SnapshotStatusRecord(state=SnapshotState.READY),
        created_at=record.created_at,
        updated_at=now + timedelta(seconds=1),
    )
    assert repo.update_if_state(ready, SnapshotState.CREATING) is not None
    loaded = repo.get(record.id)
    assert loaded is not None
    assert loaded.restore_config.artifact is not None
    assert loaded.restore_config.artifact.digest == "sha256:abc123"


def test_sqlite_snapshot_repository_reads_legacy_schema_and_metadata(tmp_path) -> None:
    db_path = tmp_path / "legacy.db"
    with sqlite3.connect(db_path) as conn:
        conn.execute(
            """
            CREATE TABLE snapshots (
                id TEXT PRIMARY KEY,
                source_sandbox_id TEXT NOT NULL,
                name TEXT,
                description TEXT,
                restore_config TEXT NOT NULL,
                state TEXT NOT NULL,
                reason TEXT,
                message TEXT,
                last_transition_at TEXT,
                created_at TEXT NOT NULL,
                updated_at TEXT NOT NULL
            )
            """
        )
        conn.execute(
            """
            INSERT INTO snapshots VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            (
                "legacy-001",
                "sbx-legacy",
                None,
                None,
                '{"image":"registry/legacy:snap","team_id":"team-1"}',
                "Ready",
                None,
                None,
                None,
                "2026-01-01T00:00:00",
                "2026-01-01T00:00:00",
            ),
        )

    repo = SQLiteSnapshotRepository(db_path)
    loaded = repo.get("legacy-001")
    assert loaded is not None
    assert loaded.snapshot_type is SnapshotType.ROOTFS
    assert loaded.restore_config.image == "registry/legacy:snap"
    assert loaded.restore_config.artifact is None
    assert loaded.status.error_code is None


def test_snapshot_repository_factory_defaults_to_sqlite(tmp_path) -> None:
    db_path = tmp_path / "factory-snapshots.db"
    config = AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"),
        store=StoreConfig(path=str(db_path)),
    )

    repo = create_snapshot_repository(config)

    assert isinstance(repo, SQLiteSnapshotRepository)
    assert repo.db_path == db_path


def test_snapshot_repository_factory_reuses_process_repository(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "shared-snapshots.db")
    factory_calls = 0

    def create_repository() -> SQLiteSnapshotRepository:
        nonlocal factory_calls
        factory_calls += 1
        return repo

    factory_module.get_snapshot_repository.cache_clear()
    monkeypatch.setattr(factory_module, "create_snapshot_repository", create_repository)

    try:
        assert factory_module.get_snapshot_repository() is repo
        assert factory_module.get_snapshot_repository() is repo
        assert factory_calls == 1
    finally:
        factory_module.get_snapshot_repository.cache_clear()


def test_snapshot_repository_factory_closes_and_discards_process_repository(
    monkeypatch, tmp_path
) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "shared-snapshots.db")
    close_calls = 0
    factory_calls = 0

    def close_repository() -> None:
        nonlocal close_calls
        close_calls += 1

    def create_repository() -> SQLiteSnapshotRepository:
        nonlocal factory_calls
        factory_calls += 1
        return repo

    monkeypatch.setattr(repo, "close", close_repository)
    monkeypatch.setattr(factory_module, "create_snapshot_repository", create_repository)
    factory_module.get_snapshot_repository.cache_clear()

    try:
        factory_module.get_snapshot_repository()
        factory_module.close_snapshot_repository()
        factory_module.get_snapshot_repository()

        assert close_calls == 1
        assert factory_calls == 2
    finally:
        factory_module.get_snapshot_repository.cache_clear()
