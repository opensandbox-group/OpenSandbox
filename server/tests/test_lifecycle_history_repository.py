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

import os
from datetime import datetime, timedelta, timezone

import psycopg
import pytest

from opensandbox_server.repositories.lifecycle_history.postgresql import (
    PostgreSQLLifecycleHistoryRepository,
)

TEST_POSTGRESQL_DSN_ENV_VAR = "OPENSANDBOX_TEST_POSTGRESQL_DSN"
_HISTORY_TABLE = "sandbox_lifecycle_history"


@pytest.fixture(scope="module")
def postgresql_dsn() -> str:
    dsn = os.environ.get(TEST_POSTGRESQL_DSN_ENV_VAR)
    if not dsn:
        pytest.skip(f"{TEST_POSTGRESQL_DSN_ENV_VAR} is not set")
    return dsn


def _truncate_history(dsn: str) -> None:
    # Schema is created by the repository. A fresh CI database has no table yet.
    repo = PostgreSQLLifecycleHistoryRepository(dsn, min_pool_size=1, max_pool_size=1)
    try:
        with psycopg.connect(dsn) as conn:
            conn.execute(f"TRUNCATE TABLE {_HISTORY_TABLE}")
    finally:
        repo.close()


def _fetch_row(dsn: str, sandbox_id: str) -> dict | None:
    with psycopg.connect(dsn, row_factory=psycopg.rows.dict_row) as conn:
        row = conn.execute(
            f"SELECT * FROM {_HISTORY_TABLE} WHERE sandbox_id = %s",
            (sandbox_id,),
        ).fetchone()
        return dict(row) if row else None


def _repo(dsn: str) -> PostgreSQLLifecycleHistoryRepository:
    return PostgreSQLLifecycleHistoryRepository(dsn, min_pool_size=1, max_pool_size=2)


def test_late_create_audit_does_not_revive_terminated_row(
    postgresql_dsn: str,
) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-late-create-race"
        created = datetime(2026, 1, 1, 12, 0, 0, tzinfo=timezone.utc)
        expires = created + timedelta(hours=1)

        repo.mark_deleted(
            sandbox_id,
            tenant_name="t1",
            namespace="ns1",
            final_state="Terminated",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=expires,
        )
        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t1",
            namespace="ns1",
            state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=expires,
        )

        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["state"] == "Terminated"
        assert row["deleted_at"] is not None
    finally:
        repo.close()


def test_create_then_delete_records_terminal_state(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-create-delete"
        created = datetime(2026, 2, 1, 8, 0, 0, tzinfo=timezone.utc)
        expires = created + timedelta(hours=2)

        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t2",
            namespace="ns2",
            state="Pending",
            image_uri="img:2",
            lifecycle_created_at=created,
            expires_at=expires,
        )
        repo.mark_deleted(
            sandbox_id,
            tenant_name="t2",
            namespace="ns2",
            final_state="Failed",
            image_uri="img:2",
            lifecycle_created_at=created,
            expires_at=expires,
        )

        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["state"] == "Failed"
        assert row["deleted_at"] is not None
    finally:
        repo.close()


def test_upsert_created_preserves_expires_at_when_incoming_null(
    postgresql_dsn: str,
) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-expires-coalesce"
        created = datetime(2026, 3, 1, 9, 0, 0, tzinfo=timezone.utc)
        expires = created + timedelta(hours=3)

        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t3",
            namespace="ns3",
            state="Running",
            image_uri="img:3",
            lifecycle_created_at=created,
            expires_at=expires,
        )
        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t3",
            namespace="ns3",
            state="Running",
            image_uri="img:3",
            lifecycle_created_at=created,
            expires_at=None,
        )

        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["expires_at"] == expires
    finally:
        repo.close()


def test_upsert_created_stores_metadata_labels(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-metadata-labels"
        created = datetime(2026, 4, 1, 9, 0, 0, tzinfo=timezone.utc)
        labels = {"env": "prod", "app": "zpert"}

        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t4",
            namespace="ns4",
            state="Running",
            image_uri="img:4",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
            metadata=labels,
        )
        repo.mark_deleted(
            sandbox_id,
            tenant_name="t4",
            namespace="ns4",
            final_state="Terminated",
            image_uri="img:4",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
        )

        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["metadata"] == labels
    finally:
        repo.close()


def test_delete_insert_keeps_failed_state_and_duration(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-delete-first"
        created = datetime.now(timezone.utc) - timedelta(seconds=90)
        repo.mark_deleted(
            sandbox_id,
            tenant_name="t5",
            namespace="ns5",
            final_state="Failed",
            image_uri="img:5",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
            metadata={"final": "yes"},
        )
        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["state"] == "Failed"
        assert row["wall_clock_seconds"] is not None
        assert 80 <= row["wall_clock_seconds"] <= 120
    finally:
        repo.close()


def test_late_create_keeps_terminal_metadata(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        sandbox_id = "sbx-late-metadata"
        created = datetime(2026, 5, 1, 9, 0, 0, tzinfo=timezone.utc)
        repo.mark_deleted(
            sandbox_id,
            tenant_name="t6",
            namespace="ns6",
            final_state="Terminated",
            image_uri="img:6",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
            metadata={"final": "yes"},
        )
        repo.upsert_created(
            sandbox_id=sandbox_id,
            tenant_name="t6",
            namespace="ns6",
            state="Running",
            image_uri="img:6",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
            metadata={"stale": "create"},
        )
        row = _fetch_row(postgresql_dsn, sandbox_id)
        assert row is not None
        assert row["state"] == "Terminated"
        assert row["metadata"] == {"final": "yes"}
    finally:
        repo.close()


def test_update_expiration_moves_deadline_of_open_row(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        created = datetime(2026, 4, 1, 8, 0, 0, tzinfo=timezone.utc)
        repo.upsert_created(
            sandbox_id="sbx-renewed",
            tenant_name="t",
            namespace="ns",
            state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
        )
        renewed = created + timedelta(hours=5)
        repo.update_expiration("sbx-renewed", renewed)

        row = _fetch_row(postgresql_dsn, "sbx-renewed")
        assert row["expires_at"] == renewed
        assert row["tenant_name"] == "t"
        assert row["ended_at"] is None
    finally:
        repo.close()


def test_update_expiration_leaves_ended_row_alone(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        created = datetime(2026, 4, 1, 8, 0, 0, tzinfo=timezone.utc)
        deadline = created + timedelta(hours=1)
        repo.mark_deleted(
            "sbx-ended",
            tenant_name="t",
            namespace="ns",
            final_state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=deadline,
        )
        repo.update_expiration("sbx-ended", created + timedelta(hours=9))

        assert _fetch_row(postgresql_dsn, "sbx-ended")["expires_at"] == deadline
    finally:
        repo.close()


def test_update_expiration_before_create_lands_is_kept(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        renewed = datetime(2026, 4, 1, 12, 0, 0, tzinfo=timezone.utc)
        repo.update_expiration("sbx-early", renewed)

        row = _fetch_row(postgresql_dsn, "sbx-early")
        assert row["expires_at"] == renewed
        assert row["ended_at"] is None

        # The create write lands afterwards with the create-time deadline.
        created = datetime(2026, 4, 1, 10, 0, 0, tzinfo=timezone.utc)
        repo.upsert_created(
            sandbox_id="sbx-early",
            tenant_name="t1",
            namespace="ns1",
            state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=datetime(2026, 4, 1, 11, 0, 0, tzinfo=timezone.utc),
        )
        row = _fetch_row(postgresql_dsn, "sbx-early")
        assert row["expires_at"] == renewed
        assert row["lifecycle_created_at"] == created
        assert row["image_uri"] == "img:1"
    finally:
        repo.close()


def test_late_create_after_renew_and_delete_keeps_final_deadline(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        created = datetime(2026, 4, 1, 10, 0, 0, tzinfo=timezone.utc)
        renewed = datetime(2026, 4, 1, 12, 0, 0, tzinfo=timezone.utc)
        repo.update_expiration("sbx-renew-end", renewed)
        repo.mark_deleted(
            "sbx-renew-end",
            tenant_name="t1",
            namespace="ns1",
            final_state="Terminated",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=renewed,
        )

        # The create write was queued first but lands last, with the create-time deadline.
        repo.upsert_created(
            sandbox_id="sbx-renew-end",
            tenant_name="t1",
            namespace="ns1",
            state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=datetime(2026, 4, 1, 11, 0, 0, tzinfo=timezone.utc),
        )
        row = _fetch_row(postgresql_dsn, "sbx-renew-end")
        assert row["expires_at"] == renewed
        assert row["state"] == "Terminated"
        assert row["deleted_at"] is not None
    finally:
        repo.close()


def test_expiry_end_then_late_delete_keeps_first_end(postgresql_dsn: str) -> None:
    _truncate_history(postgresql_dsn)
    repo = _repo(postgresql_dsn)
    try:
        created = datetime(2026, 4, 1, 8, 0, 0, tzinfo=timezone.utc)
        repo.upsert_created(
            sandbox_id="sbx-twice",
            tenant_name="t",
            namespace="ns",
            state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
        )
        # The TTL timer ends it without tenant context; the row keeps its tenant.
        repo.mark_deleted(
            "sbx-twice",
            tenant_name="",
            namespace="",
            final_state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
        )
        first = _fetch_row(postgresql_dsn, "sbx-twice")
        repo.mark_deleted(
            "sbx-twice",
            tenant_name="t",
            namespace="ns",
            final_state="Running",
            image_uri="img:1",
            lifecycle_created_at=created,
            expires_at=created + timedelta(hours=1),
        )
        second = _fetch_row(postgresql_dsn, "sbx-twice")
        assert first["tenant_name"] == "t"
        assert second["ended_at"] == first["ended_at"]
    finally:
        repo.close()
