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

# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

from datetime import datetime, timezone
import os
import subprocess
import sys

import pytest

from opensandbox_server.repositories.snapshots.migrate import (
    migrate_sqlite_snapshots_to_postgresql,
)
from opensandbox_server.repositories.snapshots.postgresql import PostgreSQLSnapshotRepository
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)

TEST_POSTGRESQL_DSN_ENV_VAR = "OPENSANDBOX_TEST_POSTGRESQL_DSN"


@pytest.fixture(scope="module")
def postgresql_dsn() -> str:
    dsn = os.environ.get(TEST_POSTGRESQL_DSN_ENV_VAR)
    if not dsn:
        pytest.skip(f"{TEST_POSTGRESQL_DSN_ENV_VAR} is not set")
    return dsn


def test_snapshot_package_import_does_not_create_a_service_cycle() -> None:
    subprocess.run(
        [
            sys.executable,
            "-c",
            "from opensandbox_server.repositories.snapshots import SQLiteSnapshotRepository; "
            "from opensandbox_server.repositories.snapshots.migrate import "
            "migrate_sqlite_snapshots_to_postgresql",
        ],
        check=True,
    )


def test_migration_requires_existing_sqlite_database(tmp_path) -> None:
    with pytest.raises(FileNotFoundError):
        migrate_sqlite_snapshots_to_postgresql(
            tmp_path / "missing.db",
            "postgresql://unused",
            dry_run=True,
        )


def test_sqlite_snapshots_can_be_migrated_and_replayed(
    tmp_path,
    postgresql_dsn: str,
) -> None:
    source = SQLiteSnapshotRepository(tmp_path / "opensandbox.db")
    now = datetime.now(timezone.utc)
    source.create(
        SnapshotRecord(
            id="snap-migrate",
            source_sandbox_id="sbx-001",
            name="checkpoint",
            description="multi-instance migration",
            restore_config=SnapshotRestoreConfig(
                image="registry.example.com/snapshots/snap-migrate:latest",
                team_id="team-test",
            ),
            status=SnapshotStatusRecord(
                state=SnapshotState.READY,
                reason="snapshot_ready",
                message="ready",
                last_transition_at=now,
            ),
            created_at=now,
            updated_at=now,
        )
    )
    source.close()
    target = PostgreSQLSnapshotRepository(postgresql_dsn, min_pool_size=0)
    try:
        existing = target.get("snap-migrate")
        if existing is not None:
            target.delete("snap-migrate", expected_version=existing.metadata_version)
    finally:
        target.close()

    dry_run = migrate_sqlite_snapshots_to_postgresql(
        tmp_path / "opensandbox.db",
        postgresql_dsn,
        dry_run=True,
    )
    assert dry_run.total == 1
    assert dry_run.migrated == 1
    assert dry_run.skipped == 0

    first = migrate_sqlite_snapshots_to_postgresql(tmp_path / "opensandbox.db", postgresql_dsn)
    second = migrate_sqlite_snapshots_to_postgresql(tmp_path / "opensandbox.db", postgresql_dsn)
    assert first.migrated == 1
    assert second.migrated == 0
    assert second.skipped == 1

    target = PostgreSQLSnapshotRepository(postgresql_dsn, min_pool_size=0)
    try:
        record = target.get("snap-migrate")
        assert record is not None
        assert record.source_sandbox_id == "sbx-001"
        assert record.status.state == SnapshotState.READY
        assert record.restore_config.image == "registry.example.com/snapshots/snap-migrate:latest"
        assert record.restore_config.team_id == "team-test"
    finally:
        target.close()
