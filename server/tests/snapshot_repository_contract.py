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

"""Shared behavioral contract for snapshot repository implementations."""

from datetime import datetime, timedelta, timezone

import pytest

from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_repository import (
    SnapshotListQuery,
    SnapshotRepository,
)


def snapshot_record(
    snapshot_id: str,
    sandbox_id: str,
    created_at: datetime,
    state: SnapshotState = SnapshotState.CREATING,
    *,
    namespace: str | None = None,
    mode: str | None = None,
) -> SnapshotRecord:
    return SnapshotRecord(
        id=snapshot_id,
        source_sandbox_id=sandbox_id,
        namespace=namespace,
        name=f"name-{snapshot_id}",
        description=f"description-{snapshot_id}",
        mode=mode,
        restore_config=SnapshotRestoreConfig(
            image=f"registry.example.com/snapshots/{snapshot_id}:latest"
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


class SnapshotRepositoryContract:
    """Tests inherited by every concrete snapshot repository backend."""

    @pytest.fixture
    def repository(self) -> SnapshotRepository:
        raise NotImplementedError

    def test_persists_and_fetches_records(self, repository: SnapshotRepository) -> None:
        record = snapshot_record(
            "snap-001",
            "sbx-001",
            datetime.now(timezone.utc),
            namespace="tenant-a",
        )

        repository.create(record)
        loaded = repository.get(record.id)

        assert loaded is not None
        assert loaded.id == record.id
        assert loaded.source_sandbox_id == record.source_sandbox_id
        assert loaded.namespace == "tenant-a"
        assert loaded.name == record.name
        assert loaded.description == record.description
        assert loaded.restore_config.image == record.restore_config.image
        assert loaded.status == record.status
        assert loaded.created_at == record.created_at
        assert loaded.updated_at == record.updated_at
        assert repository.get("missing") is None

    @pytest.mark.parametrize("envs", [None, {}, {"UNICODE": "你好 café", "EMPTY": ""}])
    @pytest.mark.parametrize("auth_enabled", [False, True])
    def test_runtime_config_roundtrip(
        self, repository: SnapshotRepository, envs, auth_enabled
    ) -> None:
        record = snapshot_record("snap-runtime-config", "fsb-source", datetime.now(timezone.utc))
        record.restore_config = SnapshotRestoreConfig(
            backend="fsb", runtime_envs=envs, execd_auth_enabled=auth_enabled
        )
        repository.create(record)
        assert repository.get(record.id).restore_config == record.restore_config
        assert repository.list(SnapshotListQuery(page=1, page_size=10)).items[0].restore_config == record.restore_config

        record.status.state = SnapshotState.READY
        record.restore_config.image = "snapshot-template"
        assert repository.update_if_state(record, SnapshotState.CREATING)
        assert repository.get(record.id).restore_config == record.restore_config
        record.name = "updated"
        repository.update(record)
        assert repository.get(record.id).restore_config == record.restore_config

    def test_lists_and_updates_records(self, repository: SnapshotRepository) -> None:
        now = datetime.now(timezone.utc)
        first = snapshot_record("snap-001", "sbx-001", now, namespace="tenant-a")
        second = snapshot_record(
            "snap-002",
            "sbx-001",
            now + timedelta(seconds=1),
            SnapshotState.READY,
            namespace="tenant-a",
        )
        third = snapshot_record(
            "snap-003",
            "sbx-002",
            now + timedelta(seconds=2),
            SnapshotState.FAILED,
            namespace="tenant-b",
        )
        for record in (first, second, third):
            repository.create(record)

        page = repository.list(
            SnapshotListQuery(
                page=1,
                page_size=10,
                source_sandbox_id="sbx-001",
                name="name-snap-002",
                states=[SnapshotState.READY.value],
                namespace="tenant-a",
            )
        )
        assert page.total_items == 1
        assert [item.id for item in page.items] == ["snap-002"]

        tenant_b = repository.list(SnapshotListQuery(page=1, page_size=10, namespace="tenant-b"))
        assert tenant_b.total_items == 1
        assert [item.id for item in tenant_b.items] == ["snap-003"]

        partial_name = repository.list(SnapshotListQuery(page=1, page_size=10, name="name-snap"))
        assert partial_name.total_items == 0
        assert partial_name.items == []

        ordered = repository.list(SnapshotListQuery(page=1, page_size=2))
        assert ordered.total_items == 3
        assert [item.id for item in ordered.items] == ["snap-003", "snap-002"]

        second_page = repository.list(SnapshotListQuery(page=2, page_size=2))
        assert second_page.total_items == 3
        assert [item.id for item in second_page.items] == ["snap-001"]

        updated = snapshot_record(
            first.id,
            first.source_sandbox_id,
            first.created_at,
            SnapshotState.READY,
            namespace=first.namespace,
        )
        updated.restore_config.image = "registry.example.com/snapshots/snap-001:v2"
        updated.updated_at = now + timedelta(seconds=3)
        repository.update(updated)

        loaded = repository.get(first.id)
        assert loaded is not None
        assert loaded.status.state == SnapshotState.READY
        assert loaded.restore_config.image == "registry.example.com/snapshots/snap-001:v2"

    def test_list_keyset_cursor_resumes_after_last_row(
        self, repository: SnapshotRepository
    ) -> None:
        now = datetime.now(timezone.utc)
        # snap-002 and snap-003 share created_at, so id breaks the tie.
        for snapshot_id, offset in (
            ("snap-001", 0),
            ("snap-002", 1),
            ("snap-003", 1),
            ("snap-004", 2),
            ("snap-005", 3),
        ):
            repository.create(
                snapshot_record(snapshot_id, "sbx-001", now + timedelta(seconds=offset))
            )

        first_page = repository.list(SnapshotListQuery(page=1, page_size=2))
        assert [item.id for item in first_page.items] == ["snap-005", "snap-004"]

        # A row that already sorted before the cursor stops matching the state
        # filter; with an offset the next page would skip snap-003.
        done = snapshot_record(
            "snap-005", "sbx-001", now + timedelta(seconds=3), SnapshotState.READY
        )
        repository.update(done)

        last = first_page.items[-1]
        second_page = repository.list(
            SnapshotListQuery(
                page=1,
                page_size=2,
                states=[SnapshotState.CREATING.value],
                after_created_at=last.created_at,
                after_id=last.id,
            )
        )
        assert [item.id for item in second_page.items] == ["snap-003", "snap-002"]

        last = second_page.items[-1]
        third_page = repository.list(
            SnapshotListQuery(
                page=1,
                page_size=2,
                states=[SnapshotState.CREATING.value],
                after_created_at=last.created_at,
                after_id=last.id,
            )
        )
        assert [item.id for item in third_page.items] == ["snap-001"]

    def test_reason_filter_and_expected_reason_cas(
        self, repository: SnapshotRepository
    ) -> None:
        now = datetime.now(timezone.utc)
        pub = snapshot_record("snap-pub", "sbx-001", now, SnapshotState.READY)
        pub.status.reason = "snapshot_runtime_publishing"
        done = snapshot_record("snap-done", "sbx-001", now + timedelta(seconds=1), SnapshotState.READY)
        done.status.reason = "snapshot_runtime_ready"
        repository.create(pub)
        repository.create(done)

        matched = repository.list(
            SnapshotListQuery(states=[SnapshotState.READY.value], reason="snapshot_runtime_publishing")
        )
        assert [item.id for item in matched.items] == ["snap-pub"]

        promoted = snapshot_record(pub.id, pub.source_sandbox_id, pub.created_at, SnapshotState.READY)
        promoted.status.reason = "snapshot_runtime_ready"
        stale = snapshot_record(pub.id, pub.source_sandbox_id, pub.created_at, SnapshotState.FAILED)
        assert repository.update_if_state(promoted, SnapshotState.READY, expected_reason="snapshot_runtime_publishing") is True
        assert repository.update_if_state(stale, SnapshotState.READY, expected_reason="snapshot_runtime_publishing") is False
        loaded = repository.get(pub.id)
        assert loaded is not None and loaded.status.state == SnapshotState.READY and loaded.status.reason == "snapshot_runtime_ready"

    def test_compare_and_swap_and_delete(self, repository: SnapshotRepository) -> None:
        now = datetime.now(timezone.utc)
        original = snapshot_record("snap-001", "sbx-001", now)
        repository.create(original)

        ready = snapshot_record(
            original.id,
            original.source_sandbox_id,
            original.created_at,
            SnapshotState.READY,
        )
        failed = snapshot_record(
            original.id,
            original.source_sandbox_id,
            original.created_at,
            SnapshotState.FAILED,
        )
        ready.restore_config.image = "registry.example.com/snapshots/snap-001:cas"

        assert repository.update_if_state(ready, SnapshotState.CREATING) is True
        assert repository.update_if_state(failed, SnapshotState.CREATING) is False
        loaded = repository.get(original.id)
        assert loaded is not None
        assert loaded.status.state == SnapshotState.READY
        assert loaded.restore_config.image == "registry.example.com/snapshots/snap-001:cas"

        repository.delete(original.id)
        repository.delete(original.id)
        assert repository.get(original.id) is None

    def test_persists_and_updates_fsb_artifact_metadata(
        self, repository: SnapshotRepository
    ) -> None:
        now = datetime.now(timezone.utc)
        creating = snapshot_record(
            "snap-fsb-001",
            "fsb-sbx-001",
            now,
            namespace="tenant-a",
            mode="rootfsOnly",
        )
        creating.restore_config = SnapshotRestoreConfig(
            image=None,
            backend="fsb",
            limits={"cpu": "1", "memory": "2Gi"},
            pool_ref="pool-fc",
        )
        repository.create(creating)

        loaded_creating = repository.get(creating.id)
        assert loaded_creating is not None
        assert loaded_creating.restore_config.pool_ref == "pool-fc"
        assert loaded_creating.restore_config.manifest_ref is None

        ready = snapshot_record(
            creating.id,
            creating.source_sandbox_id,
            creating.created_at,
            SnapshotState.READY,
            namespace="tenant-a",
            mode="rootfsOnly",
        )
        ready.restore_config = SnapshotRestoreConfig(
            image="oci://registry.example.com/snapshots/demo@sha256:" + "b" * 64,
            backend="fsb",
            limits={"cpu": "1", "memory": "2Gi"},
            manifest_ref="oci://registry.example.com/snapshots/demo@sha256:" + "b" * 64,
            artifact_digest="b" * 64,
            fsb_snapshot_id="fsb-snap-pair-123",
            pool_ref="pool-fc",
        )
        assert repository.update_if_state(ready, SnapshotState.CREATING) is True

        loaded_ready = repository.get(creating.id)
        assert loaded_ready is not None
        assert loaded_ready.restore_config == ready.restore_config
