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

"""Control-plane identity regressions; synthetic CRs are not live VM evidence."""

from dataclasses import replace
from unittest.mock import MagicMock

import pytest
from fastapi import HTTPException
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import CreateSandboxRequest, CreateSnapshotRequest, ResourceLimits
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime, build_public_snapshot_name
from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotState, SnapshotStatusRecord, SnapshotType
from opensandbox_server.services.snapshot_restore import resolve_sandbox_image_from_request
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.snapshot_fixtures import status_from_record, vm_restore_config, vm_snapshot_cr
from tests.test_k8s_snapshot_runtime import FakeK8sClient
from tests.test_snapshot_service import StubSandboxService, VMSnapshotRuntimeStub


def bound_record():
    return SnapshotRecord(
        id="bound-vm", source_sandbox_id="source-001", snapshot_type=SnapshotType.VM_SNAPSHOT,
        restore_config=replace(vm_restore_config(), runtime_uid="original-uid", runtime_generation=1),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )


def test_sqlite_roundtrips_vm_cr_identity(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    repo.create(record)
    # Reopen to prove these fields survive process/repository reconstruction.
    restored = SQLiteSnapshotRepository(repo.db_path).get(record.id)
    assert restored.restore_config.runtime_uid == "original-uid"
    assert restored.restore_config.runtime_generation == 1


def test_vm_create_persists_identity_before_checkpoint_completes(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub(accepted_status=SnapshotRuntimeStatus(
        state=SnapshotState.CREATING, runtime_uid="original-uid", runtime_generation=1,
    ))
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        result = service.create_snapshot("source-001", CreateSnapshotRequest(snapshotType="VMSnapshot"))
        stored = repo.get(result.id)
        assert stored.status.state is SnapshotState.CREATING
        assert stored.restore_config.runtime_uid == "original-uid"
        assert stored.restore_config.runtime_generation == 1
    finally:
        service.close()


def test_reconcile_does_not_fail_request_before_cr_submission(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)

    def submit(snapshot_id, sandbox_id, spec=None):
        # The background pass interleaves after SQLite insert, before API create.
        runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
            state=SnapshotState.FAILED, reason="snapshot_recovery_missing_snapshot",
        )
        service.reconcile_vm_snapshots_once()
        return SnapshotRuntimeStatus(
            state=SnapshotState.CREATING, runtime_uid="original-uid", runtime_generation=1,
        )

    runtime.create_snapshot = submit
    try:
        result = service.create_snapshot("source-001", CreateSnapshotRequest(snapshotType="VMSnapshot"))
        assert repo.get(result.id).status.state is SnapshotState.CREATING
    finally:
        service.close()


def test_failed_vm_create_keeps_created_cr_identity_for_cleanup(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub(accepted_status=SnapshotRuntimeStatus(
        state=SnapshotState.FAILED, runtime_uid="original-uid", runtime_generation=1,
    ))
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        result = service.create_snapshot("source-001", CreateSnapshotRequest(snapshotType="VMSnapshot"))
        assert repo.get(result.id).restore_config.runtime_uid == "original-uid"
    finally:
        service.close()


def test_legacy_vm_without_saved_identity_cannot_restore(tmp_path, monkeypatch):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    record.restore_config.runtime_uid = None
    record.restore_config.runtime_generation = None
    repo.create(record)
    monkeypatch.setattr("opensandbox_server.services.snapshot_restore.create_snapshot_repository", lambda: repo)
    runtime = MagicMock()
    runtime.inspect_snapshot.return_value = replace(status_from_record(record), runtime_uid="original-uid", runtime_generation=1)
    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            CreateSandboxRequest(snapshotId=record.id, resourceLimits=ResourceLimits(root={})),
            runtime_type="kubernetes", vm_snapshot_restore_enabled=True, snapshot_runtime=runtime,
        )
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"


@pytest.mark.parametrize("observed_state", [SnapshotState.READY, SnapshotState.CREATING])
@pytest.mark.parametrize("stored_state", [SnapshotState.READY, SnapshotState.CREATING])
def test_reconcile_does_not_bind_identity_for_legacy_vm(tmp_path, observed_state, stored_state):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    record.restore_config.runtime_uid = None
    record.restore_config.runtime_generation = None
    record.status.state = stored_state
    repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.inspect_status_by_snapshot_id[record.id] = replace(
        status_from_record(record), state=observed_state, runtime_uid="replacement-uid", runtime_generation=1,
    )
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        service.reconcile_vm_snapshots_once()
        stored = repo.get(record.id)
        assert stored.status.state is SnapshotState.FAILED
        assert stored.status.error_code == "RUNTIME_INCOMPATIBLE"
        assert stored.restore_config.runtime_uid is None
    finally:
        service.close()


def test_vm_create_accepts_immediate_ready_with_created_cr_identity(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub(accepted_status=status_from_record(bound_record()))
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        result = service.create_snapshot("source-001", CreateSnapshotRequest(snapshotType="VMSnapshot"))
        stored = repo.get(result.id)
        assert stored.status.state is SnapshotState.READY
        assert stored.restore_config.runtime_uid == "original-uid"
        assert stored.restore_config.runtime_generation == 1
    finally:
        service.close()


def test_reconcile_creating_replacement_cannot_overwrite_saved_identity(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    record.status.state = SnapshotState.CREATING
    repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.inspect_status_by_snapshot_id[record.id] = replace(
        status_from_record(record), runtime_uid="replacement-uid",
    )
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        stored = repo.get(record.id)
        assert stored.status.state is SnapshotState.FAILED
        assert stored.restore_config.runtime_uid == "original-uid"
    finally:
        service.close()


@pytest.mark.parametrize("changed", [
    {"runtime_uid": "replacement-uid"}, {"runtime_generation": 2},
])
def test_restore_rejects_recreated_or_changed_cr(tmp_path, monkeypatch, changed):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    repo.create(record)
    monkeypatch.setattr("opensandbox_server.services.snapshot_restore.create_snapshot_repository", lambda: repo)
    runtime = MagicMock()
    runtime.inspect_snapshot.return_value = replace(status_from_record(record), **changed)
    with pytest.raises(HTTPException) as exc_info:
        resolve_sandbox_image_from_request(
            CreateSandboxRequest(snapshotId=record.id, resourceLimits=ResourceLimits(root={})),
            runtime_type="kubernetes", vm_snapshot_restore_enabled=True, snapshot_runtime=runtime,
        )
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_INCOMPATIBLE"


def test_reconcile_does_not_adopt_replacement_cr(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.inspect_status_by_snapshot_id[record.id] = replace(status_from_record(record), runtime_uid="replacement-uid")
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        service.reconcile_vm_snapshots_once()
        stored = repo.get(record.id)
        assert stored.status.state is SnapshotState.FAILED
        assert stored.status.error_code == "RUNTIME_INCOMPATIBLE"
        assert stored.restore_config.runtime_uid == "original-uid"
    finally:
        service.close()


def test_delete_refuses_replacement_cr_without_sending_delete():
    record = bound_record()
    client = FakeK8sClient()
    cr = vm_snapshot_cr(record)
    cr["metadata"]["uid"] = "replacement-uid"
    client.objects[build_public_snapshot_name(record.id)] = cr
    runtime = KubernetesSnapshotRuntime(client, namespace="test")
    with pytest.raises(RuntimeError, match="identity"):
        runtime.delete_snapshot(record.id, expected_uid="original-uid")
    assert not client.deleted


@pytest.mark.parametrize(
    ("record_uid", "replacement_uid", "resource_version"),
    [(None, "replacement-uid", "17"), ("original-uid", "replacement-uid", "17"), ("original-uid", "original-uid", None)],
)
def test_delete_route_returns_conflict_for_unverified_cr_identity(
    client, tmp_path, monkeypatch, auth_headers, record_uid, replacement_uid, resource_version,
):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = bound_record()
    record.restore_config.runtime_uid = record_uid
    repo.create(record)
    k8s = FakeK8sClient()
    cr = vm_snapshot_cr(bound_record())
    if replacement_uid != record_uid:
        cr["spec"]["policy"]["type"] = "Rootfs"
    cr["metadata"].update(uid=replacement_uid, resourceVersion=resource_version)
    k8s.objects[build_public_snapshot_name(record.id)] = cr
    runtime = KubernetesSnapshotRuntime(k8s, namespace="test")
    service = PersistedSnapshotService(
        repo, StubSandboxService(), runtime, recover_unfinished_snapshots=False,
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)
    try:
        http = TestClient(client.app, raise_server_exceptions=False)
        response = http.delete(f"/v1/snapshots/{record.id}", headers=auth_headers)
        assert response.status_code == 409
        assert response.json()["code"] == "SNAPSHOT::DELETE_CONFLICT"
        assert not k8s.deleted
        assert repo.get(record.id).restore_config.runtime_uid == record_uid
    finally:
        service.close()


def test_delete_uses_uid_and_resource_version_preconditions(monkeypatch):
    record = bound_record()
    cr = vm_snapshot_cr(record)
    cr["metadata"].update(uid="original-uid", resourceVersion="17")
    client = K8sClient.__new__(K8sClient)
    client._write_limiter = None
    client._read_limiter = None
    monkeypatch.setattr(client, "_lookup_informer", lambda *args: None)
    api = MagicMock()
    api.get_namespaced_custom_object.side_effect = [cr, None]
    monkeypatch.setattr(client, "get_custom_objects_api", lambda: api)
    runtime = KubernetesSnapshotRuntime(client, namespace="test")
    assert runtime.delete_snapshot(record.id, expected_uid="original-uid") is True
    kwargs = api.delete_namespaced_custom_object.call_args.kwargs
    assert kwargs["body"]["preconditions"] == {"uid": "original-uid", "resourceVersion": "17"}
