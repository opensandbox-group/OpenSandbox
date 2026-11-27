# Copyright 2025 Alibaba Group Holding Ltd.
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

from concurrent.futures import Future
from types import SimpleNamespace
from threading import Event

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSnapshotRequest, ListSnapshotsRequest, SnapshotFilter
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.services.snapshot_runtime import (
    NoopSnapshotRuntime,
    SnapshotCreateSpec,
    SnapshotRuntimeStatus,
)
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.snapshot_fixtures import status_from_record, vm_restore_config


def test_ready_vm_reconcile_preserves_last_transition_time(tmp_path):
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    from datetime import datetime, timezone

    transitioned = datetime(2026, 11, 1, tzinfo=timezone.utc)
    record = SnapshotRecord(
        id="ready-stable", source_sandbox_id="source-001",
        snapshot_type=SnapshotType.VM_SNAPSHOT, restore_config=vm_restore_config(),
        status=SnapshotStatusRecord(state=SnapshotState.READY, last_transition_at=transitioned),
    )
    record = repo.create(record)
    runtime = StubSnapshotRuntime()
    runtime.inspect_status_by_snapshot_id[record.id] = status_from_record(record)
    service = PersistedSnapshotService(repo, StubSandboxService(), runtime)
    try:
        service.reconcile_vm_snapshots_once()
        assert repo.get(record.id).status.last_transition_at == transitioned
    finally:
        service.close()


class StubSandboxService:
    @staticmethod
    def get_sandbox(sandbox_id: str):
        if sandbox_id == "missing":
            raise HTTPException(
                status_code=404,
                detail={"code": "SANDBOX::NOT_FOUND", "message": f"Sandbox {sandbox_id} not found"},
        )
        return {
            "id": sandbox_id,
            "status": {
                "state": "Running",
            },
        }


class ImmediateExecutor:
    def __init__(self) -> None:
        self.shutdown_called = False

    def submit(self, fn, *args, **kwargs) -> Future:
        future = Future()
        try:
            future.set_result(fn(*args, **kwargs))
        except Exception as exc:  # noqa: BLE001
            future.set_exception(exc)
        return future

    def shutdown(self, wait: bool = True) -> None:
        self.shutdown_called = True


class CapturingExecutor:
    def __init__(self) -> None:
        self.submitted: list[tuple[object, tuple, dict]] = []
        self.shutdown_called = False
        self.shutdown_wait = None

    def submit(self, fn, *args, **kwargs) -> Future:
        self.submitted.append((fn, args, kwargs))
        return Future()

    def shutdown(self, wait: bool = True) -> None:
        self.shutdown_called = True
        self.shutdown_wait = wait


class StubSnapshotRuntime:
    def __init__(self) -> None:
        self.calls: list[tuple[str, str]] = []
        self.delete_calls: list[tuple[str, str | None]] = []
        self.inspect_status_by_snapshot_id: dict[str, SnapshotRuntimeStatus] = {}

    def supports_create_snapshot(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def create_snapshot(self, snapshot_id: str, sandbox_id: str):
        self.calls.append((snapshot_id, sandbox_id))
        return None

    def get_snapshot_status(self, snapshot_id: str):
        return None

    def delete_snapshot(self, snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
        self.delete_calls.append((snapshot_id, image))

    def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
        return self.inspect_status_by_snapshot_id.get(
            snapshot_id,
            SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_missing_image",
                message="Snapshot creation was interrupted and no snapshot image was found.",
            ),
        )


def _snapshot_record(
    snapshot_id: str,
    state: SnapshotState,
    *,
    image: str | None = None,
) -> SnapshotRecord:
    return SnapshotRecord(
        id=snapshot_id,
        source_sandbox_id="sbx-001",
        restore_config=SnapshotRestoreConfig(image=image),
        status=SnapshotStatusRecord(state=state),
    )


def test_snapshot_service_persists_create_and_get(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint-before-import"))
    fetched = service.get_snapshot(created.id)

    assert created.status.state == "Failed"
    assert created.status.reason == "snapshot_runtime_missing_result"
    assert fetched.id == created.id
    assert fetched.sandbox_id == "sbx-001"
    assert runtime.calls == [(created.id, "sbx-001")]


def test_snapshot_service_uses_sync_service_behind_async_adapter(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="registry/sandbox:checkpoint",
        )

    runtime.create_snapshot = create_snapshot
    sandbox_service = AsyncSandboxServiceAdapter(StubSandboxService())
    service = PersistedSnapshotService(
        repo,
        sandbox_service,
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    assert created.status.state == "Ready"
    assert created.image == "registry/sandbox:checkpoint"
    assert runtime.calls == [(created.id, "sbx-001")]


def test_snapshot_service_rejects_create_when_source_sandbox_not_running(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    sandbox_service = SimpleNamespace(
        get_sandbox=lambda sandbox_id: SimpleNamespace(
            id=sandbox_id,
            status=SimpleNamespace(state="Paused"),
        )
    )
    service = PersistedSnapshotService(
        repo,
        sandbox_service,
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::INVALID_SOURCE_STATE"
    assert runtime.calls == []


def test_snapshot_service_rejects_create_when_source_sandbox_state_missing(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    sandbox_service = SimpleNamespace(
        get_sandbox=lambda sandbox_id: SimpleNamespace(id=sandbox_id)
    )
    service = PersistedSnapshotService(
        repo,
        sandbox_service,
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::INVALID_SOURCE_STATE"
    assert runtime.calls == []


def test_snapshot_service_marks_snapshot_ready_from_worker(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    ready_status = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return ready_status

    runtime.create_snapshot = create_snapshot

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint-before-import"))
    stored = repo.get(created.id)

    assert created.status.state == "Ready"
    assert created.image == "opensandbox-snapshots:snap-ready"
    assert stored is not None
    assert stored.status.state == SnapshotState.READY
    assert stored.restore_config.image == "opensandbox-snapshots:snap-ready"


def test_snapshot_service_marks_snapshot_failed_from_worker(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    failed_status = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED,
        reason="snapshot_runtime_timeout",
        message="Docker snapshot creation timed out after 45 seconds.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return failed_status

    runtime.create_snapshot = create_snapshot

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint-before-import"))
    stored = repo.get(created.id)

    assert created.status.state == "Failed"
    assert stored is not None
    assert stored.status.state == SnapshotState.FAILED
    assert stored.status.reason == "snapshot_runtime_timeout"


def test_snapshot_service_marks_snapshot_failed_when_worker_returns_none(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint-before-import"))
    stored = repo.get(created.id)

    assert created.status.state == "Failed"
    assert stored is not None
    assert stored.status.state == SnapshotState.FAILED
    assert stored.status.reason == "snapshot_runtime_missing_result"


class VMSnapshotRuntimeStub:
    """Runtime that accepts VM snapshot submissions without waiting for a terminal phase."""

    def __init__(self, accepted_status: SnapshotRuntimeStatus | None = None) -> None:
        self.create_specs: list[SnapshotCreateSpec | None] = []
        self.inspect_calls: list[str] = []
        self.delete_calls: list[tuple[str, str | None]] = []
        self.inspect_status_by_snapshot_id: dict[str, SnapshotRuntimeStatus] = {}
        self._accepted_status = accepted_status or SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            runtime_uid="synthetic-cr-uid", runtime_generation=1,
            reason="snapshot_runtime_in_progress",
            message="Kubernetes SandboxSnapshot phase is Committing.",
        )

    def supports_create_snapshot(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        spec: SnapshotCreateSpec | None = None,
    ) -> SnapshotRuntimeStatus:
        self.create_specs.append(spec)
        return self._accepted_status

    def get_snapshot_status(self, snapshot_id: str):
        return None

    def delete_snapshot(self, snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
        self.delete_calls.append((snapshot_id, image))

    def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
        self.inspect_calls.append(snapshot_id)
        return self.inspect_status_by_snapshot_id.get(snapshot_id, self._accepted_status)


def _vm_ready_runtime_status() -> SnapshotRuntimeStatus:
    return SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        runtime_uid="synthetic-cr-uid", runtime_generation=1,
        reason="snapshot_runtime_ready",
        message="Kubernetes snapshot artifact uploaded.",
        artifact=SnapshotArtifact(
            uri="s3://bucket/vm-snapshots/osb-snap-x/archive.tar",
            digest="sha256:deadbeef",
            size_bytes=4096,
        ),
        runtime_fingerprint={"runtimeClassName": "kata-firecracker", "kataCommit": "abc123"},
        resources={"cpu": 2000, "memory": 4096},
        runtime_class_name="kata-firecracker",
    )


def test_snapshot_service_vm_create_returns_creating_without_terminal_wait(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(name="vm-checkpoint", snapshotType="VMSnapshot"),
    )

    assert created.status.state == "Creating"
    assert created.status.reason == "snapshot_accepted"
    assert created.snapshot_type == "VMSnapshot"
    assert created.image is None
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.snapshot_type is SnapshotType.VM_SNAPSHOT
    assert stored.status.state is SnapshotState.CREATING
    # The runtime received the typed create spec (source sandbox + policy).
    assert runtime.create_specs == [
        SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name=None,
        )
    ]


def test_snapshot_service_adopts_runtime_classification_when_type_is_omitted(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub(
        accepted_status=SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_uid="synthetic-cr-uid",
            runtime_generation=1,
            reason="snapshot_runtime_in_progress",
        )
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest())

    assert created.snapshot_type == "VMSnapshot"
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.snapshot_type is SnapshotType.VM_SNAPSHOT


def test_snapshot_service_vm_create_persists_runtime_failure(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub(
        accepted_status=SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason="snapshot_runtime_conflict",
            message="Kubernetes SandboxSnapshot already exists for a different source sandbox.",
            error_code="CAPABILITY_NOT_SUPPORTED",
        )
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(snapshotType="VMSnapshot"),
    )

    assert created.status.state == "Failed"
    assert created.status.error_code == "CAPABILITY_NOT_SUPPORTED"
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state is SnapshotState.FAILED
    assert stored.status.error_code == "CAPABILITY_NOT_SUPPORTED"


def test_snapshot_service_vm_get_reconciles_terminal_cr_state_into_sqlite(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )
    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(snapshotType="VMSnapshot"),
    )
    runtime.inspect_status_by_snapshot_id[created.id] = _vm_ready_runtime_status()

    fetched = service.get_snapshot(created.id)

    assert fetched.status.state == "Ready"
    assert fetched.artifact is not None
    assert fetched.artifact.uri == "s3://bucket/vm-snapshots/osb-snap-x/archive.tar"
    assert fetched.artifact.digest == "sha256:deadbeef"
    assert fetched.artifact.size_bytes == 4096
    assert fetched.runtime_fingerprint == {"runtimeClassName": "kata-firecracker", "kataCommit": "abc123"}
    assert fetched.runtime_class_name == "kata-firecracker"

    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state is SnapshotState.READY
    assert stored.restore_config.artifact is not None
    assert stored.restore_config.artifact.uri == "s3://bucket/vm-snapshots/osb-snap-x/archive.tar"
    assert stored.restore_config.runtime_fingerprint == {
        "runtimeClassName": "kata-firecracker",
        "kataCommit": "abc123",
    }
    assert stored.restore_config.runtime_class_name == "kata-firecracker"


def test_snapshot_service_vm_get_reconciles_failed_cr_with_stable_error_code(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )
    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(snapshotType="VMSnapshot"),
    )
    runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED,
        reason="CHECKPOINT_TIMEOUT",
        message="checkpoint timed out after 15m",
        error_code="CHECKPOINT_TIMEOUT",
    )

    fetched = service.get_snapshot(created.id)

    assert fetched.status.state == "Failed"
    assert fetched.status.error_code == "CHECKPOINT_TIMEOUT"
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state is SnapshotState.FAILED
    assert stored.status.error_code == "CHECKPOINT_TIMEOUT"


def test_snapshot_service_vm_get_keeps_creating_state_without_persisted_transition(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )
    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(snapshotType="VMSnapshot"),
    )
    # The runtime still reports CREATING; GET must not flip the record state.
    runtime.inspect_calls.clear()

    fetched = service.get_snapshot(created.id)

    assert fetched.status.state == "Creating"
    assert runtime.inspect_calls == [created.id]
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state is SnapshotState.CREATING


def test_list_eventually_reflects_cr_terminal_without_get(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = VMSnapshotRuntimeStub()
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor())
    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(snapshotType="VMSnapshot"))
    runtime.inspect_status_by_snapshot_id[created.id] = _vm_ready_runtime_status()

    service.reconcile_vm_snapshots_once()

    listed = service.list_snapshots(ListSnapshotsRequest(filter=SnapshotFilter(state=["Ready"])))
    assert [item.id for item in listed.items] == [created.id]
    assert listed.items[0].status.state == "Ready"


def test_vm_reconcile_preserves_transient_read_failure(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("vm-creating", SnapshotState.CREATING)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record = repo.create(record)
    runtime = VMSnapshotRuntimeStub()

    def inspect(*args, **kwargs):
        raise RuntimeError("temporary API failure")

    runtime.inspect_snapshot = inspect
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor())

    assert repo.get(record.id).status.state is SnapshotState.CREATING
    service.close()


def test_delete_waits_until_runtime_confirms_cr_absent(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("vm-ready", SnapshotState.READY)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record = repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.delete_snapshot = lambda *args, **kwargs: False
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor())

    with pytest.raises(HTTPException) as exc_info:
        service.delete_snapshot(record.id)

    assert exc_info.value.status_code == 409
    assert repo.get(record.id).status.state is SnapshotState.DELETING
    runtime.delete_snapshot = lambda *args, **kwargs: True
    service.delete_snapshot(record.id)
    assert repo.get(record.id) is None


def test_reconcile_deleting_does_not_wait_for_finalizers(tmp_path) -> None:
    from tests.snapshot_fixtures import vm_snapshot_cr
    from tests.test_k8s_snapshot_runtime import FakeK8sClient
    from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime, build_public_snapshot_name

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("vm-background-delete", SnapshotState.DELETING)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record.restore_config = vm_restore_config()
    record = repo.create(record)
    client = FakeK8sClient()
    name = build_public_snapshot_name(record.id)
    client.objects[name] = vm_snapshot_cr(record)
    client.objects[name]["metadata"]["deletionTimestamp"] = "2026-11-25T00:00:00Z"
    runtime = KubernetesSnapshotRuntime(client, namespace="default")
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False,
    )
    try:
        from unittest.mock import patch

        with patch("opensandbox_server.services.k8s.snapshot_runtime.time.sleep") as sleep:
            sleep.side_effect = lambda _: client.objects.pop(name)
            service.reconcile_vm_snapshots_once()
        assert repo.get(record.id).status.state is SnapshotState.DELETING

        del client.objects[name]
        service.reconcile_vm_snapshots_once()
        assert repo.get(record.id) is None
    finally:
        service.close()


def test_shutdown_stops_periodic_vm_reconcile(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("vm-background", SnapshotState.CREATING)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record.restore_config = vm_restore_config()
    record = repo.create(record)
    inspected = Event()
    runtime = VMSnapshotRuntimeStub()

    def inspect(snapshot_id, **kwargs):
        runtime.inspect_calls.append(snapshot_id)
        inspected.set()
        return _vm_ready_runtime_status()

    runtime.inspect_snapshot = inspect
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor(),
        recover_unfinished_snapshots=False, reconcile_interval_seconds=0.01,
    )
    service.start_reconcile()
    assert inspected.wait(2), "background worker did not inspect the CR"
    service.close()
    assert repo.get(record.id).status.state is SnapshotState.READY
    inspected.clear()
    assert not inspected.wait(0.04), "reconcile continued after shutdown"


def test_vm_reconcile_each_pass_is_bounded_and_resumes(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    for i in range(201):
        record = _snapshot_record(f"vm-{i}", SnapshotState.CREATING)
        record.snapshot_type = SnapshotType.VM_SNAPSHOT
        record.restore_config = vm_restore_config()
        record = repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.inspect_status_by_snapshot_id["vm-0"] = _vm_ready_runtime_status()
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor(),
        recover_unfinished_snapshots=False,
    )

    service.reconcile_vm_snapshots_once()
    assert len(runtime.inspect_calls) == 200
    assert repo.get("vm-0").status.state is SnapshotState.CREATING
    service.reconcile_vm_snapshots_once()
    assert repo.get("vm-0").status.state is SnapshotState.READY


def test_vm_late_result_cannot_remove_pending_deletion_record(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("vm-delete-pending", SnapshotState.DELETING)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record = repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.delete_snapshot = lambda *args, **kwargs: False
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor(),
        recover_unfinished_snapshots=False,
    )

    service._complete_snapshot(record, _vm_ready_runtime_status())

    assert repo.get(record.id).status.state is SnapshotState.DELETING


def test_snapshot_service_recover_unfinished_vm_snapshot_from_creating(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("snap-vm-creating", SnapshotState.CREATING)
    record.snapshot_type = SnapshotType.VM_SNAPSHOT
    record.restore_config = vm_restore_config()
    record = repo.create(record)
    runtime = VMSnapshotRuntimeStub()
    runtime.inspect_status_by_snapshot_id[record.id] = _vm_ready_runtime_status()

    # Constructing the service runs recover_unfinished_snapshots; the VM record
    # in CREATING is reconciled from the CR terminal state into SQLite.
    PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    recovered = repo.get(record.id)
    assert recovered is not None
    assert recovered.status.state is SnapshotState.READY
    assert recovered.snapshot_type is SnapshotType.VM_SNAPSHOT
    assert recovered.restore_config.artifact is not None
    assert recovered.restore_config.artifact.uri == "s3://bucket/vm-snapshots/osb-snap-x/archive.tar"


def test_snapshot_service_vm_reconcile_does_not_touch_terminal_records(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    ready_record = _snapshot_record(
        "snap-vm-ready",
        SnapshotState.READY,
        image="registry/sandbox:snap",
    )
    repo.create(ready_record)
    runtime = VMSnapshotRuntimeStub()

    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
        recover_unfinished_snapshots=False,
    )
    fetched = service.get_snapshot("snap-vm-ready")

    # Terminal records are served from SQLite; the runtime is not consulted.
    assert runtime.inspect_calls == []
    assert fetched.id == "snap-vm-ready"


def test_snapshot_service_rootfs_create_keeps_synchronous_terminal_state(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    ready_status = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str, spec=None):
        runtime.calls.append((snapshot_id, sandbox_id))
        assert spec is None
        return ready_status

    runtime.create_snapshot = create_snapshot
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    # Rootfs path is unchanged: terminal state + image in the same request.
    assert created.status.state == "Ready"
    assert created.image == "opensandbox-snapshots:snap-ready"
    assert created.snapshot_type == "Rootfs"


def test_recover_unfinished_snapshot_reschedules_creating_runtime_status_without_progress(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("snap-in-progress", SnapshotState.CREATING)
    record = repo.create(record)
    runtime = StubSnapshotRuntime()
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_in_progress",
        message="Snapshot is still being committed.",
    )
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )

    progressed = service._recover_unfinished_snapshot(record)

    stored = repo.get(record.id)
    assert progressed is False
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert len(executor.submitted) == 1


def test_snapshot_service_lists_and_deletes_records(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    first = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="first"))
    second = service.create_snapshot("sbx-002", CreateSnapshotRequest(name="second"))

    page = service.list_snapshots(
        ListSnapshotsRequest(
            filter=SnapshotFilter(sandboxId="sbx-001"),
        )
    )

    assert page.pagination.total_items == 1
    assert [item.id for item in page.items] == [first.id]

    second_record = repo.get(second.id)
    assert second_record is not None
    second_record.status = SnapshotStatusRecord(state=SnapshotState.FAILED)
    repo.update(second_record)

    service.delete_snapshot(second.id)
    assert runtime.delete_calls == [(second.id, None)]
    with pytest.raises(HTTPException) as exc_info:
        service.get_snapshot(second.id)
    assert exc_info.value.status_code == 404


def test_snapshot_service_rejects_delete_while_creating(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
    )

    # Simulate a snapshot that is still CREATING (e.g. interrupted during server
    # restart recovery). The sync create path no longer returns CREATING, so we
    # seed the record directly to exercise the delete-while-creating guard.
    record = _snapshot_record("snap-creating", SnapshotState.CREATING)
    record = repo.create(record)

    with pytest.raises(HTTPException) as exc_info:
        service.delete_snapshot("snap-creating")

    stored = repo.get("snap-creating")

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::INVALID_STATE"
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert runtime.delete_calls == []
    assert len(executor.submitted) == 0


def test_snapshot_service_deletes_runtime_artifact_before_metadata(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    ready_status = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return ready_status

    def delete_snapshot(snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
        stored = repo.get(snapshot_id)
        assert stored is not None
        assert stored.status.state == SnapshotState.DELETING
        runtime.delete_calls.append((snapshot_id, image))

    runtime.create_snapshot = create_snapshot
    runtime.delete_snapshot = delete_snapshot
    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    service.delete_snapshot(created.id)

    assert runtime.delete_calls == [(created.id, "opensandbox-snapshots:snap-ready")]
    assert repo.get(created.id) is None


def test_snapshot_service_propagates_snapshot_delete_conflict(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
    )

    record = _snapshot_record(
        "snap-in-use",
        SnapshotState.READY,
        image="opensandbox-snapshots:snap-in-use",
    )
    record = repo.create(record)

    def delete_snapshot(snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
        raise HTTPException(
            status_code=409,
            detail={
                "code": "SNAPSHOT::DELETE_CONFLICT",
                "message": "snapshot image cannot be deleted due to a conflict",
            },
        )

    runtime.delete_snapshot = delete_snapshot

    with pytest.raises(HTTPException) as exc_info:
        service.delete_snapshot("snap-in-use")

    stored = repo.get("snap-in-use")
    assert exc_info.value.status_code == 409
    assert stored is not None
    assert stored.status.state == SnapshotState.DELETING


def test_snapshot_service_recovers_delete_after_runtime_cleanup_succeeds(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    record = _snapshot_record(
        "snap-delete-crash",
        SnapshotState.READY,
        image="opensandbox-snapshots:snap-delete-crash",
    )
    record = repo.create(record)

    original_delete = repo.delete

    def crash_delete(snapshot_id: str, *, expected_version) -> bool:
        raise RuntimeError("simulated metadata delete crash")

    repo.delete = crash_delete
    with pytest.raises(RuntimeError, match="simulated metadata delete crash"):
        service.delete_snapshot("snap-delete-crash")

    stored = repo.get("snap-delete-crash")
    assert stored is not None
    assert stored.status.state == SnapshotState.DELETING
    assert runtime.delete_calls == [("snap-delete-crash", "opensandbox-snapshots:snap-delete-crash")]

    repo.delete = original_delete
    recovery_runtime = StubSnapshotRuntime()
    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=recovery_runtime)

    assert recovery_runtime.delete_calls == [("snap-delete-crash", "opensandbox-snapshots:snap-delete-crash")]
    assert repo.get("snap-delete-crash") is None


def test_snapshot_service_deletes_failed_snapshot_without_image(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
    )

    # A FAILED snapshot never persisted an image (the runtime only reports
    # one on success). Deleting it must drop the metadata record without
    # requiring an addressable runtime artifact.
    record = _snapshot_record("snap-failed", SnapshotState.FAILED)
    record = repo.create(record)

    service.delete_snapshot("snap-failed")

    assert repo.get("snap-failed") is None
    assert runtime.delete_calls == [("snap-failed", None)]


def test_snapshot_service_recovers_stuck_deleting_snapshot_without_image(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()

    # Simulate a snapshot stuck in Deleting after a runtime delete failure
    # on a record that never had an image.
    record = _snapshot_record("snap-stuck", SnapshotState.DELETING)
    record = repo.create(record)

    # The constructor runs recover_unfinished_snapshots; the stuck record
    # must be cleared instead of being retried forever.
    PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    assert repo.get("snap-stuck") is None
    assert runtime.delete_calls == [("snap-stuck", None)]


def test_snapshot_service_worker_cleans_up_snapshot_deleted_during_creation(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
    )

    ready_status = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return ready_status

    runtime.create_snapshot = create_snapshot
    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))
    repo.delete(created.id, expected_version=repo.get(created.id).metadata_version)

    service._create_snapshot_worker(_snapshot_record(created.id, SnapshotState.CREATING))

    assert runtime.delete_calls == [(created.id, "opensandbox-snapshots:snap-ready")]
    assert repo.get(created.id) is None


def test_snapshot_service_worker_does_not_overwrite_transitioned_snapshot(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
    )

    ready_status = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str):
        runtime.calls.append((snapshot_id, sandbox_id))
        return ready_status

    runtime.create_snapshot = create_snapshot
    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    failed_record = repo.get(created.id)
    assert failed_record is not None
    failed_record.status = SnapshotStatusRecord(
        state=SnapshotState.FAILED,
        reason="external_transition",
        message="Snapshot was transitioned by another worker.",
    )
    failed_record.restore_config = SnapshotRestoreConfig(image=None)
    repo.update(failed_record)

    service._create_snapshot_worker(_snapshot_record(created.id, SnapshotState.CREATING))

    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state == SnapshotState.FAILED
    assert stored.status.reason == "external_transition"
    assert stored.restore_config.image is None


def test_snapshot_service_close_shuts_down_executor(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=executor,
    )

    service.close()

    assert executor.shutdown_called is True
    assert executor.shutdown_wait is True


def test_snapshot_service_propagates_missing_sandbox(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, StubSandboxService())

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("missing", CreateSnapshotRequest())

    assert exc_info.value.status_code == 404


def test_snapshot_service_returns_501_when_runtime_is_not_supported(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=NoopSnapshotRuntime())

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest())

    assert exc_info.value.status_code == 501
    assert exc_info.value.detail["code"] == "SNAPSHOT::NOT_IMPLEMENTED"


def test_snapshot_service_recovers_creating_snapshot_with_existing_artifact(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(_snapshot_record("snap-ready", SnapshotState.CREATING))
    runtime = StubSnapshotRuntime()
    runtime.inspect_status_by_snapshot_id["snap-ready"] = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_recovery_ready",
        message="Recovered snapshot image after server restart.",
    )

    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)

    recovered = repo.get("snap-ready")
    assert recovered is not None
    assert recovered.status.state == SnapshotState.READY
    assert recovered.restore_config.image == "opensandbox-snapshots:snap-ready"


def test_snapshot_service_recovers_creating_snapshot_without_artifact(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(_snapshot_record("snap-missing", SnapshotState.CREATING))
    runtime = StubSnapshotRuntime()

    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)

    recovered = repo.get("snap-missing")
    assert recovered is not None
    assert recovered.status.state == SnapshotState.FAILED
    assert recovered.status.reason == "snapshot_recovery_missing_image"


def test_snapshot_service_recovers_deleting_snapshot(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(
        _snapshot_record(
            "snap-delete",
            SnapshotState.DELETING,
            image="opensandbox-snapshots:snap-delete",
        )
    )
    runtime = StubSnapshotRuntime()

    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)

    assert runtime.delete_calls == [("snap-delete", "opensandbox-snapshots:snap-delete")]
    assert repo.get("snap-delete") is None
