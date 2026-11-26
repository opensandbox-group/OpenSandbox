# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# Copyright 2026 The OpenSandbox Authors
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

from collections.abc import Iterator
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import os
from threading import Barrier

import psycopg
import pytest
from pydantic import SecretStr

from opensandbox_server.config import (
    AppConfig,
    PostgreSQLStoreConfig,
    RuntimeConfig,
    StoreConfig,
)
from opensandbox_server.api.schema import (
    CreateSnapshotRequest,
    ListSnapshotsRequest,
    PaginationRequest,
    SnapshotFilter,
)
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.repositories.snapshots.postgresql import (
    POSTGRESQL_MIGRATION_TABLE,
    POSTGRESQL_MIGRATION_VERSION,
    PostgreSQLSnapshotRepository,
)
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import PostgreSQLFluxSnapshotService
from tests.test_flux_snapshot_ha import StubFluxRuntime, StubSandboxService

TEST_POSTGRESQL_DSN_ENV_VAR = "OPENSANDBOX_TEST_POSTGRESQL_DSN"


@pytest.fixture(scope="module")
def postgresql_dsn() -> str:
    dsn = os.environ.get(TEST_POSTGRESQL_DSN_ENV_VAR)
    if not dsn:
        pytest.skip(f"{TEST_POSTGRESQL_DSN_ENV_VAR} is not set")
    return dsn


def _repository(dsn: str) -> PostgreSQLSnapshotRepository:
    return PostgreSQLSnapshotRepository(
        dsn,
        min_pool_size=0,
        max_pool_size=4,
        connect_timeout_seconds=5,
        pool_timeout_seconds=5,
    )


def _record(
    snapshot_id: str,
    sandbox_id: str,
    created_at: datetime,
    state: SnapshotState = SnapshotState.CREATING,
) -> SnapshotRecord:
    return SnapshotRecord(
        id=snapshot_id,
        source_sandbox_id=sandbox_id,
        name=f"name-{snapshot_id}",
        description=f"description-{snapshot_id}",
        restore_config=SnapshotRestoreConfig(
            image=f"registry.example.com/snapshots/{snapshot_id}:latest",
            team_id="team-test",
        ),
        status=SnapshotStatusRecord(
            state=state,
            reason=f"reason-{snapshot_id}",
            message=f"message-{snapshot_id}",
            last_transition_at=created_at,
        ),
        created_at=created_at,
        updated_at=created_at,
    )


@pytest.fixture
def clean_snapshots(postgresql_dsn: str) -> Iterator[None]:
    _repository(postgresql_dsn).close()
    with psycopg.connect(postgresql_dsn) as conn:
        conn.execute("TRUNCATE TABLE snapshots")
    yield


def test_postgresql_factory_selects_backend(postgresql_dsn: str, clean_snapshots: None) -> None:
    config = AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"),
        store=StoreConfig(
            type="postgresql",
            postgresql=PostgreSQLStoreConfig(
                dsn=SecretStr(postgresql_dsn),
                min_pool_size=0,
                max_pool_size=2,
            ),
        ),
    )

    repo = create_snapshot_repository(config)
    try:
        assert isinstance(repo, PostgreSQLSnapshotRepository)
    finally:
        repo.close()


def test_postgresql_records_are_shared_across_repository_instances(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    first = _repository(postgresql_dsn)
    second = _repository(postgresql_dsn)
    try:
        record = _record("snap-shared", "sbx-001", datetime.now(timezone.utc))
        first.create(record)

        loaded = second.get(record.id)
        assert loaded is not None
        assert loaded.source_sandbox_id == "sbx-001"
        assert loaded.restore_config.team_id == "team-test"
        page = second.list(SnapshotListQuery(source_sandbox_id="sbx-001"))
        assert [item.id for item in page.items] == [record.id]

        second.delete(record.id, expected_version=loaded.metadata_version)
        assert first.get(record.id) is None
    finally:
        first.close()
        second.close()


def test_flux_services_create_read_and_delete_across_instances(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    first_repo = _repository(postgresql_dsn)
    second_repo = _repository(postgresql_dsn)
    first_runtime = StubFluxRuntime()
    second_runtime = StubFluxRuntime()

    def create_ready(snapshot_id: str, sandbox_id: str) -> SnapshotRuntimeStatus:
        first_runtime.create_calls.append((snapshot_id, sandbox_id))
        return SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="sandboxsched-snapshot-id",
            team_id="team-test",
            reason="snapshot_runtime_ready",
        )

    first_runtime.create_snapshot = create_ready
    first = PostgreSQLFluxSnapshotService(
        first_repo,
        StubSandboxService(),
        first_runtime,
        recovery_interval_seconds=3600,
        recovery_stale_after_seconds=60,
    )
    second = PostgreSQLFluxSnapshotService(
        second_repo,
        StubSandboxService(),
        second_runtime,
        recovery_interval_seconds=3600,
        recovery_stale_after_seconds=60,
    )
    try:
        created = first.create_snapshot("sbx-001", CreateSnapshotRequest(name="shared"))
        loaded = second.get_snapshot(created.id)
        assert loaded.status.state == "Ready"
        assert loaded.image == "sandboxsched-snapshot-id"
        assert loaded.team_id == "team-test"

        page = second.list_snapshots(
            ListSnapshotsRequest(
                filter=SnapshotFilter(sandboxId="sbx-001", state=["Ready"]),
                pagination=PaginationRequest(page=1, pageSize=20),
            )
        )
        assert [item.id for item in page.items] == [created.id]

        second.delete_snapshot(created.id)
        assert second_runtime.delete_calls == [
            (created.id, "sandboxsched-snapshot-id", "team-test")
        ]
        assert first_repo.get(created.id) is None
    finally:
        first.close()
        second.close()
        first_repo.close()
        second_repo.close()


def test_postgresql_compare_and_swap_has_one_winner(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    first = _repository(postgresql_dsn)
    second = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        original = _record("snap-race", "sbx-001", now)
        ready = _record(original.id, original.source_sandbox_id, now, SnapshotState.READY)
        failed = _record(original.id, original.source_sandbox_id, now, SnapshotState.FAILED)
        first.create(original)
        barrier = Barrier(2)

        def update(repo, record):
            barrier.wait(timeout=5)
            return repo.update_if_state(record, SnapshotState.CREATING)

        with ThreadPoolExecutor(max_workers=2) as executor:
            ready_future = executor.submit(update, first, ready)
            failed_future = executor.submit(update, second, failed)
            results = [ready_future.result(), failed_future.result()]

        winners = [result for result in results if result is not None]
        assert len(winners) == 1
        stored = first.get(original.id)
        assert stored is not None
        expected_state = (
            SnapshotState.READY if results[0] is not None else SnapshotState.FAILED
        )
        assert stored.status.state == expected_state
    finally:
        first.close()
        second.close()


def test_postgresql_schema_initialization_is_concurrent_safe(
    postgresql_dsn: str,
    monkeypatch,
) -> None:
    with psycopg.connect(postgresql_dsn) as conn:
        conn.execute("DROP TABLE IF EXISTS snapshots")
        conn.execute(f"DROP TABLE IF EXISTS {POSTGRESQL_MIGRATION_TABLE}")

    barrier = Barrier(2)
    initialize_schema = PostgreSQLSnapshotRepository._initialize_schema

    def initialize_schema_concurrently(repo: PostgreSQLSnapshotRepository) -> None:
        barrier.wait(timeout=5)
        initialize_schema(repo)

    monkeypatch.setattr(
        PostgreSQLSnapshotRepository,
        "_initialize_schema",
        initialize_schema_concurrently,
    )

    repositories: list[PostgreSQLSnapshotRepository] = []
    try:
        with ThreadPoolExecutor(max_workers=2) as executor:
            futures = [executor.submit(_repository, postgresql_dsn) for _ in range(2)]
            repositories.extend(future.result() for future in futures)
        with psycopg.connect(postgresql_dsn) as conn:
            row = conn.execute("SELECT to_regclass('snapshots')").fetchone()
            ledger = conn.execute(
                f"SELECT checksum FROM {POSTGRESQL_MIGRATION_TABLE} WHERE version = %s",
                (POSTGRESQL_MIGRATION_VERSION,),
            ).fetchone()
        assert row is not None
        assert row[0] == "snapshots"
        assert ledger is not None
        assert ledger[0]
    finally:
        for repo in repositories:
            repo.close()


def test_postgresql_auto_migrate_false_verifies_without_ddl(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = PostgreSQLSnapshotRepository(
        postgresql_dsn,
        min_pool_size=0,
        max_pool_size=2,
        auto_migrate=False,
    )
    repository.close()


def test_postgresql_auto_migrate_false_rejects_missing_schema(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    with psycopg.connect(postgresql_dsn) as conn:
        conn.execute("DROP TABLE IF EXISTS snapshots")
        conn.execute(f"DROP TABLE IF EXISTS {POSTGRESQL_MIGRATION_TABLE}")

    with pytest.raises(RuntimeError, match="not migrated"):
        PostgreSQLSnapshotRepository(
            postgresql_dsn,
            min_pool_size=0,
            max_pool_size=2,
            auto_migrate=False,
        )


def test_postgresql_rejects_edited_migration(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    with psycopg.connect(postgresql_dsn) as conn:
        original = conn.execute(
            f"SELECT checksum FROM {POSTGRESQL_MIGRATION_TABLE} WHERE version = %s",
            (POSTGRESQL_MIGRATION_VERSION,),
        ).fetchone()[0]
        conn.execute(
            f"UPDATE {POSTGRESQL_MIGRATION_TABLE} SET checksum = %s WHERE version = %s",
            ("0" * 64, POSTGRESQL_MIGRATION_VERSION),
        )

    try:
        with pytest.raises(RuntimeError, match="checksum mismatch"):
            PostgreSQLSnapshotRepository(
                postgresql_dsn,
                min_pool_size=0,
                max_pool_size=2,
                auto_migrate=True,
            )
    finally:
        with psycopg.connect(postgresql_dsn) as conn:
            conn.execute(
                f"UPDATE {POSTGRESQL_MIGRATION_TABLE} SET checksum = %s WHERE version = %s",
                (original, POSTGRESQL_MIGRATION_VERSION),
            )


def test_postgresql_row_timestamps_are_normalized_to_utc() -> None:
    local_time = datetime(2026, 1, 2, 8, 0, tzinfo=timezone(timedelta(hours=8)))

    record = PostgreSQLSnapshotRepository._row_to_record(
        {
            "id": "snap-timezone",
            "source_sandbox_id": "sbx-001",
            "name": None,
            "description": None,
            "restore_config": {"image": None, "team_id": None},
            "state": SnapshotState.CREATING.value,
            "reason": None,
            "message": None,
            "error_code": None,
            "last_transition_at": local_time,
            "created_at": local_time,
            "updated_at": local_time,
            "metadata_uid": "uid-1",
            "metadata_revision": 1,
        }
    )

    expected = datetime(2026, 1, 2, 0, 0, tzinfo=timezone.utc)
    assert record.status.last_transition_at == expected
    assert record.created_at == expected
    assert record.updated_at == expected
    assert record.created_at.tzinfo is timezone.utc


def test_postgresql_delete_requires_the_current_metadata_version(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        stored = repository.create(_record("snap-cas-delete", "sbx-001", now))
        assert stored.metadata_version is not None

        current = repository.get(stored.id)
        assert current is not None
        stale = repository.update_if_state(
            _record(stored.id, "sbx-001", now, SnapshotState.READY), SnapshotState.CREATING
        )
        assert stale is not None

        refreshed = repository.get(stored.id)
        assert refreshed is not None
        assert refreshed.metadata_version != current.metadata_version
        # The version handed out before the transition no longer applies.
        assert repository.delete(
            stored.id, expected_version=current.metadata_version
        ) is False
        assert repository.get(stored.id) is not None

        assert repository.delete(
            stored.id, expected_version=refreshed.metadata_version
        ) is True
        assert repository.get(stored.id) is None
    finally:
        repository.close()


def test_postgresql_delete_rejects_a_missing_version(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        stored = repository.create(_record("snap-no-version", "sbx-001", now))
        with pytest.raises(ValueError):
            repository.delete(stored.id, expected_version=None)
        assert repository.get(stored.id) is not None
    finally:
        repository.close()


def test_postgresql_restore_references_round_trip(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        ready = repository.create(_record("snap-reference", "sbx-001", now, SnapshotState.READY))
        reference = SnapshotRestoreReference(sandbox_id="sbx-restore", acquired_at=now)

        acquired = repository.acquire_restore_reference(ready.id, reference)
        assert acquired is not None
        assert [item.sandbox_id for item in acquired.active_restore_references] == ["sbx-restore"]
        # The reference is durable, and a second acquire is idempotent.
        reloaded = repository.get(ready.id)
        assert reloaded is not None
        assert [item.sandbox_id for item in reloaded.active_restore_references] == ["sbx-restore"]
        again = repository.acquire_restore_reference(ready.id, reference)
        assert again is not None
        assert again.metadata_version == reloaded.metadata_version

        # A snapshot with a live restore reference cannot be deleted.
        assert repository.delete(
            ready.id, expected_version=again.metadata_version
        ) is False

        released = repository.release_restore_reference(ready.id, "sbx-restore")
        assert released is not None
        assert released.active_restore_references == ()
        assert repository.delete(
            ready.id, expected_version=released.metadata_version
        ) is True
    finally:
        repository.close()


def test_postgresql_acquire_restore_reference_requires_ready_state(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        creating = repository.create(_record("snap-not-ready", "sbx-001", now))
        reference = SnapshotRestoreReference(sandbox_id="sbx-restore", acquired_at=now)
        assert repository.acquire_restore_reference(creating.id, reference) is None
        assert repository.acquire_restore_reference("snap-missing", reference) is None
    finally:
        repository.close()


def test_postgresql_vm_snapshot_fields_round_trip(
    postgresql_dsn: str,
    clean_snapshots: None,
) -> None:
    repository = _repository(postgresql_dsn)
    try:
        now = datetime.now(timezone.utc)
        record = _record("snap-vm", "sbx-001", now)
        record.snapshot_type = SnapshotType.VM_SNAPSHOT
        record.restore_config = SnapshotRestoreConfig(
            image=None,
            team_id="team-test",
            runtime_uid="uid-1234",
            runtime_generation=7,
        )
        stored = repository.create(record)
        reloaded = repository.get(stored.id)
        assert reloaded is not None
        assert reloaded.snapshot_type is SnapshotType.VM_SNAPSHOT
        assert reloaded.restore_config.runtime_uid == "uid-1234"
        assert reloaded.restore_config.runtime_generation == 7
    finally:
        repository.close()
