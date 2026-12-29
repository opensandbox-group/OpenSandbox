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

"""Restore claims must remain fenced against deletion and status refreshes."""

from dataclasses import replace
from datetime import datetime, timezone

import pytest
from fastapi import HTTPException

from opensandbox_server.repositories.snapshots.kubernetes import KubernetesSnapshotRepository
from opensandbox_server.repositories.snapshots.kubernetes_api import KubernetesSnapshotAPI
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_restore import acquire_snapshot_restore_reference
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.snapshot_fixtures import status_from_record, vm_restore_config
from tests.test_snapshot_repository_kubernetes import RawAPI
from tests.test_snapshot_service import StubSandboxService, StubSnapshotRuntime


@pytest.fixture(params=["sqlite", "kubernetes"])
def stores(request, tmp_path):
    if request.param == "sqlite":
        first = SQLiteSnapshotRepository(tmp_path / "metadata.db")
        second = SQLiteSnapshotRepository(first.db_path)
    else:
        raw = RawAPI()
        first = KubernetesSnapshotRepository(KubernetesSnapshotAPI(raw, "metadata-test"))
        second = KubernetesSnapshotRepository(KubernetesSnapshotAPI(raw, "metadata-test"))
    return first, second


def ready_record():
    return SnapshotRecord(
        id="protected", source_sandbox_id="source",
        snapshot_type=SnapshotType.VM_SNAPSHOT,
        restore_config=vm_restore_config(),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )


@pytest.mark.parametrize("state", [SnapshotState.CREATING, SnapshotState.DELETING, SnapshotState.FAILED])
@pytest.mark.parametrize("existing", [False, True])
def test_nonready_record_cannot_acknowledge_a_restore_claim(stores, state, existing):
    repo, _ = stores
    reference = SnapshotRestoreReference("consumer-a", datetime.now(timezone.utc))
    saved = repo.create(replace(
        ready_record(), status=SnapshotStatusRecord(state=state),
        active_restore_references=(reference,) if existing else (),
    ))
    assert repo.acquire_restore_reference(saved.id, reference) is None
    assert repo.get(saved.id) == saved


def test_delete_transition_between_ready_check_and_claim_prevents_restore(stores, monkeypatch):
    repo, competitor = stores
    saved = repo.create(ready_record())
    get = repo.get
    observations = []

    def read_then_delete(snapshot_id):
        current = get(snapshot_id)
        if not observations:
            observations.append(current.status.state)
            assert competitor.update_if_state(
                replace(current, status=SnapshotStatusRecord(state=SnapshotState.DELETING)),
                SnapshotState.READY,
            ) is not None
        return current

    monkeypatch.setattr(repo, "get", read_then_delete)
    with pytest.raises(HTTPException) as caught:
        acquire_snapshot_restore_reference(saved.id, "consumer-a", snapshot_repository=repo)
    assert caught.value.status_code == 409
    assert observations == [SnapshotState.READY]
    current = competitor.get(saved.id)
    assert current.status.state is SnapshotState.DELETING
    assert current.active_restore_references == ()


@pytest.mark.parametrize("outcome", ["ready", "missing-image", "failed"])
def test_runtime_reconcile_preserves_all_references_and_delete_protection(stores, outcome):
    repo, _ = stores
    references = (
        SnapshotRestoreReference("consumer-a", datetime(2026, 11, 20, tzinfo=timezone.utc)),
        SnapshotRestoreReference("consumer-b", datetime(2026, 11, 20, 1, tzinfo=timezone.utc)),
    )
    saved = repo.create(replace(ready_record(), active_restore_references=references))
    runtime = StubSnapshotRuntime()
    observed = status_from_record(saved)
    if outcome == "missing-image":
        observed = replace(observed, image=None, artifact=None)
    elif outcome == "failed":
        observed = SnapshotRuntimeStatus(state=SnapshotState.FAILED, reason="runtime-failed")
    runtime.inspect_status_by_snapshot_id[saved.id] = observed
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime, recover_unfinished_snapshots=False)
    try:
        service.reconcile_vm_snapshots_once()
        current = repo.get(saved.id)
        assert current.active_restore_references == references
        assert current.status.state is (SnapshotState.READY if outcome == "ready" else SnapshotState.FAILED)
        with pytest.raises(HTTPException) as caught:
            service.delete_snapshot(saved.id)
        assert caught.value.status_code == 409
        assert runtime.delete_calls == []
    finally:
        service.close()


def test_recovery_never_cleans_a_deleting_record_with_references(stores):
    repo, _ = stores
    references = (SnapshotRestoreReference("consumer-a", datetime.now(timezone.utc)),)
    saved = repo.create(replace(
        ready_record(), status=SnapshotStatusRecord(state=SnapshotState.DELETING),
        active_restore_references=references,
    ))
    runtime = StubSnapshotRuntime()
    def cleanup(snapshot_id, **_kwargs):
        runtime.delete_calls.append(snapshot_id)
        return True
    runtime.delete_snapshot = cleanup
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime, recover_unfinished_snapshots=False)
    try:
        service.reconcile_vm_snapshots_once()
        assert runtime.delete_calls == []
        assert repo.get(saved.id) == saved
    finally:
        service.close()


def test_reference_lifecycle_preserves_both_consumers_until_individual_release(stores):
    repo, other = stores
    saved = repo.create(ready_record())
    a = SnapshotRestoreReference("consumer-a", datetime.now(timezone.utc))
    b = SnapshotRestoreReference("consumer-b", datetime.now(timezone.utc))
    one = repo.acquire_restore_reference(saved.id, a)
    assert repo.acquire_restore_reference(saved.id, a) == one
    both = other.acquire_restore_reference(saved.id, b)
    assert both.active_restore_references == (a, b)
    assert repo.update(replace(one, name="stale")) is None
    ordinary = repo.update(replace(both, name="refreshed"))
    assert ordinary.active_restore_references == (a, b)
    assert not other.delete(saved.id, expected_version=ordinary.metadata_version)
    remaining = repo.release_restore_reference(saved.id, a.sandbox_id)
    assert remaining.active_restore_references == (b,)
    assert not other.delete(saved.id, expected_version=remaining.metadata_version)
    released = other.release_restore_reference(saved.id, b.sandbox_id)
    assert released.active_restore_references == ()
    assert repo.delete(saved.id, expected_version=released.metadata_version)
