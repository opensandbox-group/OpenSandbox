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

"""Service interleavings must preserve the caller's metadata identity."""

from dataclasses import replace
from datetime import datetime, timezone

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSnapshotRequest
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.test_snapshot_service import StubSandboxService, StubSnapshotRuntime


def test_service_create_receives_repository_version_and_persists_completion(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    runtime = StubSnapshotRuntime()
    runtime.create_snapshot = lambda *_args, **_kwargs: SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="old:image",
    )
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        response = service.create_snapshot("source", CreateSnapshotRequest())
        stored = repo.get(response.id)
        assert response.status.state == "Ready"
        assert stored.metadata_version.revision == "2"
        assert "metadata_version" not in response.model_dump()
    finally:
        service.close()


def test_late_completion_cannot_adopt_recreated_metadata_identity(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    old = repo.create(SnapshotRecord(id="same-id", source_sandbox_id="source"))
    assert repo.delete(old.id, expected_version=old.metadata_version)
    replacement = repo.create(SnapshotRecord(id=old.id, source_sandbox_id="different-source"))
    service = PersistedSnapshotService(
        repo, StubSandboxService(), recover_unfinished_snapshots=False
    )
    try:
        service._complete_snapshot(
            old, SnapshotRuntimeStatus(state=SnapshotState.READY, image="old:image")
        )
        assert repo.get(old.id) == replacement
    finally:
        service.close()


def test_late_completion_cannot_adopt_newer_same_state_revision(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    old = repo.create(SnapshotRecord(id="same-id", source_sandbox_id="source"))
    newer = repo.update(replace(old, name="newer metadata"))
    service = PersistedSnapshotService(
        repo, StubSandboxService(), recover_unfinished_snapshots=False
    )
    try:
        service._complete_snapshot(
            old, SnapshotRuntimeStatus(state=SnapshotState.READY, image="old:image")
        )
        assert repo.get(old.id) == newer
    finally:
        service.close()


def test_delete_does_not_remove_replacement_created_during_runtime_cleanup(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(
        SnapshotRecord(
            id="same-id",
            source_sandbox_id="source",
            status=SnapshotStatusRecord(state=SnapshotState.FAILED),
        )
    )
    runtime = StubSnapshotRuntime()

    def cleanup(*_args, **_kwargs):
        deleting = repo.get(saved.id)
        assert deleting.status.state is SnapshotState.DELETING
        assert repo.delete(saved.id, expected_version=deleting.metadata_version)
        repo.create(SnapshotRecord(id=saved.id, source_sandbox_id="replacement"))
        return True

    runtime.delete_snapshot = cleanup
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        with pytest.raises(HTTPException) as caught:
            service.delete_snapshot(saved.id)
        assert caught.value.status_code == 409
        assert repo.get(saved.id).source_sandbox_id == "replacement"
    finally:
        service.close()


def test_delete_rejects_snapshot_with_active_restore_reference_before_cleanup(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "metadata.db")
    saved = repo.create(
        SnapshotRecord(
            id="in-use",
            source_sandbox_id="source",
            status=SnapshotStatusRecord(state=SnapshotState.READY),
            active_restore_references=(
                SnapshotRestoreReference("sandbox-1", datetime.now(timezone.utc)),
            ),
        )
    )
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        with pytest.raises(HTTPException) as caught:
            service.delete_snapshot(saved.id)
        assert caught.value.status_code == 409
        assert repo.get(saved.id).status.state is SnapshotState.READY
        assert runtime.delete_calls == []
    finally:
        service.close()
