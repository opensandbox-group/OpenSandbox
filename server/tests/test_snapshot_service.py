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

from concurrent.futures import Future
import sqlite3
import threading
from types import SimpleNamespace
from threading import Event

import pytest
from docker.errors import APIError
from fastapi import HTTPException
from requests.exceptions import ReadTimeout

from opensandbox_server.api.schema import CreateSnapshotRequest, ListSnapshotsRequest, SnapshotFilter
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.docker.snapshot_runtime import DockerSnapshotRuntime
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
        self.create_result: SnapshotRuntimeStatus | None = None
        self.supported_source_states = {"Running"}
        self.source_state_checks: list[tuple[str, str, str | None]] = []
        self.preflight_modes: list[str | None] = []
        self.create_modes: list[str | None] = []

    def supports_create_snapshot(self) -> bool:
        return True

    def supports_snapshot_source_state(
        self,
        sandbox_id: str,
        state: str,
        *,
        namespace: str | None = None,
    ) -> bool:
        self.source_state_checks.append((sandbox_id, state, namespace))
        return state in self.supported_source_states

    def supports_synchronous_create(self) -> bool:
        return False

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        self.preflight_modes.append(mode)
        return None

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
        create_source: SnapshotCreateSource | None = None,
    ):
        self.calls.append((snapshot_id, sandbox_id))
        self.create_modes.append(mode)
        return self.create_result

    def get_snapshot_status(self, snapshot_id: str):
        return None

    def delete_snapshot(self, snapshot_id: str, image: str | None = None, team_id: str | None = None) -> None:
        self.delete_calls.append((snapshot_id, image))

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: str | None = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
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


def test_snapshot_service_accepts_paused_source_when_runtime_supports_it(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.supported_source_states.add("Paused")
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

    created = service.create_snapshot(
        "sbx-001",
        CreateSnapshotRequest(name="paused-checkpoint"),
    )

    assert created.status.state == "Creating"
    assert runtime.source_state_checks == [("sbx-001", "Paused", None)]
    assert runtime.calls == [(created.id, "sbx-001")]


def test_snapshot_service_rejects_unsupported_runtime_before_persisting(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    executor = CapturingExecutor()

    def reject_preflight(
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        raise SnapshotRuntimeUnsupportedError(
            "gVisor RuntimeClass handler 'runsc' does not support rootfs snapshots."
        )

    runtime.preflight_create_snapshot = reject_preflight
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
    )

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::UNSUPPORTED_RUNTIME"
    assert service.list_snapshots(ListSnapshotsRequest()).pagination.total_items == 0
    assert executor.submitted == []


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


def test_snapshot_service_ready_convergence_adopts_runtime_confirmed_mode(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="oci://reg.example.com/snap/files@sha256:abc",
        reason="snapshot_runtime_ready",
        message="fsb snapshot OCI artifacts published successfully.",
        backend="fsb",
        mode="rootfsOnly",
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot(
        "sbx-001", CreateSnapshotRequest(mode="rootfsOnly")
    )
    fetched = service.get_snapshot(created.id)

    assert created.mode == "rootfsOnly"
    assert fetched.status.state == "Ready"
    assert fetched.mode == "rootfsOnly"


def test_snapshot_service_ready_convergence_falls_back_to_requested_mode(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    # Runtime that cannot report a mode (legacy backend): the persisted
    # request mode stays authoritative for full/legacy requests.
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:snap-ready",
        reason="snapshot_runtime_ready",
        message="Docker snapshot image created successfully.",
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest())
    fetched = service.get_snapshot(created.id)

    assert fetched.status.state == "Ready"
    assert fetched.mode == "full"


@pytest.mark.parametrize("confirmed_mode", [None, "full"])
def test_snapshot_service_fails_unconfirmed_rootfs_only_artifacts(
    tmp_path, confirmed_mode
) -> None:
    # A backend that predates the mode field silently captures Full
    # artifacts and reports no mode (or, on a partially new backend, an
    # explicit full confirmation). A rootfs-only request must never publish
    # that as Ready: the server is the compatibility boundary across
    # fast-sandbox versions.
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="oci://reg.example.com/snap/files@sha256:abc",
        reason="snapshot_runtime_ready",
        message="fsb snapshot OCI artifacts published successfully.",
        backend="fsb",
        mode=confirmed_mode,
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot(
        "sbx-001", CreateSnapshotRequest(mode="rootfsOnly")
    )
    fetched = service.get_snapshot(created.id)

    assert fetched.status.state == "Failed"
    assert fetched.status.reason == "snapshot_mode_unconfirmed"
    assert "rootfs-only" in (fetched.status.message or "")
    assert "upgrade" in (fetched.status.message or "")


@pytest.mark.parametrize("operation", ["get", "list", "delete", "failed", "race"])
def test_retry_worker_result_after_metadata_write_failure(tmp_path, monkeypatch, operation) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED if operation == "failed" else SnapshotState.READY,
        image=None if operation == "failed" else "registry:committed",
        reason="commit_failed" if operation == "failed" else "commit_ready",
    )
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=ImmediateExecutor()
    )
    try:
        with monkeypatch.context() as patch:
            patch.setattr(repo, "update_if_state", Mock(side_effect=OSError("write unavailable")))
            created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="test"))
            assert service.get_snapshot(created.id).status.state == "Creating"

        if operation == "race":
            stale = repo.get(created.id)
            assert stale is not None
            winner = _snapshot_record(created.id, SnapshotState.READY, image="registry:other")
            repo.update(winner)
            assert service.sync_snapshot_record(stale).restore_config.image == "registry:other"
            assert runtime.delete_calls == []
        elif operation == "delete":
            service.delete_snapshot(created.id)
            assert runtime.delete_calls == [(created.id, "registry:committed")]
            assert repo.get(created.id) is None
        else:
            if operation == "list":
                service.list_snapshots(ListSnapshotsRequest())
            else:
                service.get_snapshot(created.id)
            stored = repo.get(created.id)
            assert stored is not None
            assert stored.status.state == runtime.create_result.state
            assert stored.status.reason == runtime.create_result.reason
            assert stored.restore_config.image == runtime.create_result.image
        assert runtime.calls == [(created.id, "sbx-001")]
        assert not service._pending_worker_results
    finally:
        service.close()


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

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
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

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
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


@pytest.mark.parametrize("persistent", [False, True])
def test_recovery_keeps_snapshot_retryable_when_write_is_locked(
    tmp_path, monkeypatch, persistent
) -> None:
    path = tmp_path / "snapshots.db"
    repo = SQLiteSnapshotRepository(path)
    runtime = StubSnapshotRuntime()
    for snapshot_id in ("snap-a", "snap-b"):
        repo.create(_snapshot_record(snapshot_id, SnapshotState.CREATING))
        runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
            state=SnapshotState.READY, image=f"registry/test:{snapshot_id}"
        )

    # Hold a real writer lock for the first CAS or the entire recovery pass.
    monkeypatch.setattr(
        "opensandbox_server.repositories.snapshots.sqlite.SQLITE_BUSY_TIMEOUT_MS", 0
    )
    update = repo.update_if_state
    blocked = []

    def locked_update(record, *args, **kwargs):
        try:
            return update(record, *args, **kwargs)
        except sqlite3.OperationalError:
            blocked.append(record.id)
            if not persistent:
                writer.rollback()
            raise

    monkeypatch.setattr(repo, "update_if_state", locked_update)
    with sqlite3.connect(path) as writer:
        writer.execute("BEGIN IMMEDIATE")
        service = PersistedSnapshotService(
            repo, StubSandboxService(), snapshot_runtime=runtime
        )

    assert len(blocked) == (2 if persistent else 1)
    pending = repo.get(blocked[0])
    assert pending is not None and pending.status.state == SnapshotState.CREATING
    if not persistent:
        other = ({"snap-a", "snap-b"} - set(blocked)).pop()
        completed = repo.get(other)
        assert completed is not None and completed.status.state == SnapshotState.READY

    service.recover_unfinished_snapshots()
    for snapshot_id in ("snap-a", "snap-b"):
        stored = repo.get(snapshot_id)
        assert stored is not None and stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == f"registry/test:{snapshot_id}"
    assert runtime.calls == []
    assert runtime.delete_calls == []


def test_recovery_does_not_repeat_runtime_delete_on_metadata_error(tmp_path, monkeypatch) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(_snapshot_record("snap-delete", SnapshotState.DELETING, image="registry:test"))
    runtime = StubSnapshotRuntime()
    with monkeypatch.context() as patch:
        patch.setattr(repo, "delete", Mock(side_effect=sqlite3.OperationalError("busy")))
        service = PersistedSnapshotService(
            repo, StubSandboxService(), snapshot_runtime=runtime
        )

    assert runtime.delete_calls == [("snap-delete", "registry:test")]
    pending = repo.get("snap-delete")
    assert pending is not None and pending.status.state == SnapshotState.DELETING
    service.recover_unfinished_snapshots()
    assert repo.get("snap-delete") is None


def test_recovery_resubmits_unfinished_snapshots_beyond_first_page(
    tmp_path, monkeypatch
) -> None:
    monkeypatch.setattr(snapshot_service_module, "SNAPSHOT_RECOVERY_PAGE_SIZE", 2)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    snapshot_ids = [f"snap-{index}" for index in range(5)]
    for snapshot_id in snapshot_ids:
        repo.create(_snapshot_record(snapshot_id, SnapshotState.CREATING))
        runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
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
    )

    assert service._inflight_snapshot_ids == set(snapshot_ids)
    assert len(executor.submitted) == len(snapshot_ids)


def test_recovery_converges_later_pages_when_first_page_is_stuck(
    tmp_path, monkeypatch
) -> None:
    monkeypatch.setattr(snapshot_service_module, "SNAPSHOT_RECOVERY_PAGE_SIZE", 2)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    for index in range(6):
        snapshot_id = f"snap-{index}"
        repo.create(_snapshot_record(snapshot_id, SnapshotState.CREATING))
        if index % 2:
            runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=f"opensandbox-snapshots:{snapshot_id}",
                reason="snapshot_recovery_ready",
                message="Recovered snapshot image after server restart.",
            )
        else:
            runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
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
    )

    states = {f"snap-{index}": repo.get(f"snap-{index}").status.state for index in range(6)}
    assert states == {
        "snap-0": SnapshotState.CREATING,
        "snap-1": SnapshotState.READY,
        "snap-2": SnapshotState.CREATING,
        "snap-3": SnapshotState.READY,
        "snap-4": SnapshotState.CREATING,
        "snap-5": SnapshotState.READY,
    }
    assert service._inflight_snapshot_ids == {"snap-0", "snap-2", "snap-4"}
    assert len(executor.submitted) == 3


def test_recovery_visits_rows_shifted_by_inline_completion(tmp_path, monkeypatch) -> None:
    # Synchronous runtimes retry creation inline, so a row can leave the
    # Creating/Deleting filter mid-scan. Offset paging then shifts later rows
    # onto pages that were already read; every row must still be visited.
    monkeypatch.setattr(snapshot_service_module, "SNAPSHOT_RECOVERY_PAGE_SIZE", 2)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.supports_synchronous_create = lambda: True
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="opensandbox-snapshots:recovered",
        reason="snapshot_ready",
        message="Snapshot committed on retry.",
    )
    snapshot_ids = [f"snap-{index}" for index in range(5)]
    for snapshot_id in snapshot_ids:
        repo.create(_snapshot_record(snapshot_id, SnapshotState.CREATING))
        runtime.inspect_status_by_snapshot_id[snapshot_id] = SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_in_progress",
            message="Snapshot is still being committed.",
        )

    PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
    )

    assert sorted(snapshot_id for snapshot_id, _ in runtime.calls) == snapshot_ids
    assert {repo.get(snapshot_id).status.state for snapshot_id in snapshot_ids} == {
        SnapshotState.READY
    }


def test_recovery_visits_rows_shifted_by_concurrent_completion(tmp_path, monkeypatch) -> None:
    # A worker from another thread or replica can finish an already-visited
    # row while recovery is still scanning; that must not skip unvisited rows.
    monkeypatch.setattr(snapshot_service_module, "SNAPSHOT_RECOVERY_PAGE_SIZE", 2)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    snapshot_ids = [f"snap-{index}" for index in range(5)]
    for snapshot_id in snapshot_ids:
        repo.create(_snapshot_record(snapshot_id, SnapshotState.CREATING))
    inspected: list[str] = []

    class ConcurrentlyCompletingRuntime(StubSnapshotRuntime):
        def inspect_snapshot(
            self, snapshot_id, image=None, *, namespace=None, source_sandbox_id=None
        ):
            inspected.append(snapshot_id)
            if snapshot_id == "snap-3":
                done = repo.get("snap-4")
                done.status = SnapshotStatusRecord(state=SnapshotState.READY)
                done.restore_config = SnapshotRestoreConfig(image="opensandbox-snapshots:snap-4")
                repo.update(done)
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_in_progress",
                message="Snapshot is still being committed.",
            )

    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=ConcurrentlyCompletingRuntime(),
        snapshot_executor=executor,
    )

    assert sorted(inspected) == snapshot_ids
    assert service._inflight_snapshot_ids == set(snapshot_ids)
    assert len(executor.submitted) == len(snapshot_ids)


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

    named_page = service.list_snapshots(
        ListSnapshotsRequest(filter=SnapshotFilter(name="second"))
    )
    assert named_page.pagination.total_items == 1
    assert [item.id for item in named_page.items] == [second.id]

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

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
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
    # The delete was rejected: the snapshot stays restorable.
    assert stored.status.state == SnapshotState.READY
    assert stored.status.reason == record.status.reason


def test_snapshot_service_rejected_delete_is_not_replayed_by_recovery(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)
    repo.create(
        _snapshot_record("snap-in-use", SnapshotState.READY, image="opensandbox-snapshots:snap-in-use")
    )

    def conflict(snapshot_id: str, image: str | None = None, **kwargs) -> None:
        runtime.delete_calls.append((snapshot_id, image))
        raise HTTPException(
            status_code=409,
            detail={"code": "SNAPSHOT::DELETE_CONFLICT", "message": "in use"},
        )

    runtime.delete_snapshot = conflict
    with pytest.raises(HTTPException):
        service.delete_snapshot("snap-in-use")

    # A later startup must not finish the delete the client was told failed.
    recovery_runtime = StubSnapshotRuntime()
    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=recovery_runtime)

    assert recovery_runtime.delete_calls == []
    stored = repo.get("snap-in-use")
    assert stored is not None
    assert stored.status.state == SnapshotState.READY


def test_snapshot_service_rejected_delete_keeps_row_found_deleting(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)
    repo.create(
        _snapshot_record("snap-deleting", SnapshotState.DELETING, image="opensandbox-snapshots:snap-deleting")
    )

    def conflict(snapshot_id: str, image: str | None = None, **kwargs) -> None:
        raise HTTPException(
            status_code=409,
            detail={"code": "SNAPSHOT::DELETE_CONFLICT", "message": "in use"},
        )

    runtime.delete_snapshot = conflict
    with pytest.raises(HTTPException):
        service.delete_snapshot("snap-deleting")

    # This request did not mark the row, so the pending delete stays for recovery.
    stored = repo.get("snap-deleting")
    assert stored is not None
    assert stored.status.state == SnapshotState.DELETING


class _InterleavedDeleteRepository(SQLiteSnapshotRepository):
    """Holds two DELETE threads, "winner" and "loser", in a fixed interleaving."""

    def __init__(self, db_path) -> None:
        super().__init__(db_path)
        self.both_read = threading.Barrier(2, timeout=10)
        self.winner_marked = threading.Event()
        self.cas_results: list[tuple[str, bool]] = []
        self._read_once: set[str] = set()

    def get(self, snapshot_id: str):
        record = super().get(snapshot_id)
        name = threading.current_thread().name
        if name in ("winner", "loser") and name not in self._read_once:
            self._read_once.add(name)
            self.both_read.wait()
        return record

    def update_if_state(
        self,
        record,
        expected_state,
        *,
        expected_reason: str | None = None,
    ) -> bool:
        name = threading.current_thread().name
        if name == "loser":
            assert self.winner_marked.wait(timeout=10)
        updated = super().update_if_state(
            record, expected_state, expected_reason=expected_reason
        )
        if name in ("winner", "loser") and record.status.state == SnapshotState.DELETING:
            self.cas_results.append((name, updated))
        if name == "winner":
            self.winner_marked.set()
        return updated


def test_snapshot_service_losing_delete_does_not_roll_back_concurrent_delete(tmp_path) -> None:
    # Two overlapping DELETEs both read the snapshot as Ready. "winner" moves it
    # to Deleting; "loser" loses that compare-and-set and goes on with the
    # winner's Deleting row. The runtime rejects the loser's delete with 409 and
    # then fails the winner's for another reason. The row must stay Deleting so
    # recovery finishes the winner's delete.
    repo = _InterleavedDeleteRepository(tmp_path / "snapshots.db")
    image = "opensandbox-snapshots:snap-race"
    repo.create(_snapshot_record("snap-race", SnapshotState.READY, image=image))
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=runtime)
    loser_done = threading.Event()

    def delete_snapshot(snapshot_id: str, image: str | None = None, **kwargs) -> None:
        if threading.current_thread().name == "loser":
            raise HTTPException(
                status_code=409,
                detail={
                    "code": "SNAPSHOT::DELETE_CONFLICT",
                    "message": "snapshot image cannot be deleted due to a conflict",
                },
            )
        assert loser_done.wait(timeout=10)
        raise RuntimeError("IMAGE_REMOVE_ERROR: Docker daemon unavailable")

    runtime.delete_snapshot = delete_snapshot
    results: dict[str, BaseException | None] = {}

    def run(name: str) -> None:
        try:
            service.delete_snapshot("snap-race")
            results[name] = None
        except Exception as exc:  # noqa: BLE001 - the outcome is asserted below
            results[name] = exc
        finally:
            if name == "loser":
                loser_done.set()

    threads = [threading.Thread(target=run, args=(name,), name=name) for name in ("winner", "loser")]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join(timeout=10)
        assert not thread.is_alive()

    assert repo.cas_results == [("winner", True), ("loser", False)]
    loser_error = results["loser"]
    assert isinstance(loser_error, HTTPException)
    assert loser_error.status_code == 409
    assert isinstance(results["winner"], RuntimeError)
    stored = repo.get("snap-race")
    assert stored is not None
    assert stored.status.state == SnapshotState.DELETING

    recovery_runtime = StubSnapshotRuntime()
    PersistedSnapshotService(repo, StubSandboxService(), snapshot_runtime=recovery_runtime)

    assert recovery_runtime.delete_calls == [("snap-race", image)]
    assert repo.get("snap-race") is None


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

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
        runtime.calls.append((snapshot_id, sandbox_id))
        return ready_status

    runtime.create_snapshot = create_snapshot
    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))
    repo.delete(created.id, expected_version=repo.get(created.id).metadata_version)

    service._create_snapshot_worker(_snapshot_record(created.id, SnapshotState.CREATING))

    assert runtime.delete_calls == [(created.id, "opensandbox-snapshots:snap-ready")]
    assert repo.get(created.id) is None


def test_postgresql_kubernetes_worker_preserves_deleting_row_without_artifact(
    tmp_path,
) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=60,
    )
    service._recovery_stop.set()
    service._recovery_thread.join()
    try:
        record = _snapshot_record("snap-delete-recovery", SnapshotState.DELETING)
        repo.create(record)

        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_timeout",
                message="Snapshot creation is still recoverable.",
            ),
        )

        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.DELETING
        assert runtime.delete_calls == []
    finally:
        service.close()


def test_postgresql_kubernetes_worker_preserves_deleting_row_on_cleanup_failure(
    tmp_path,
) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()

    def fail_delete(*args, **kwargs) -> None:
        raise RuntimeError("temporary Kubernetes delete failure")

    runtime.delete_snapshot = fail_delete
    service = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=60,
    )
    service._recovery_stop.set()
    service._recovery_thread.join()
    try:
        record = _snapshot_record(
            "snap-delete-retry",
            SnapshotState.DELETING,
            image="registry/sandbox:snapshot",
        )
        repo.create(record)

        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="registry/sandbox:snapshot",
                reason="snapshot_runtime_ready",
                message="Snapshot image is ready.",
            ),
        )

        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.DELETING
    finally:
        service.close()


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

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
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


def test_postgresql_kubernetes_recovery_does_not_queue_duplicate_local_workers(
    tmp_path,
) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    repo.create(_snapshot_record("snap-inflight", SnapshotState.CREATING))
    runtime = StubSnapshotRuntime()
    runtime.inspect_status_by_snapshot_id["snap-inflight"] = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_in_progress",
        message="Snapshot is still running.",
    )
    executor = CapturingExecutor()
    service = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=0.01,
        snapshot_executor=executor,
    )
    try:
        deadline = time.monotonic() + 1
        while not executor.submitted and time.monotonic() < deadline:
            time.sleep(0.01)

        service.recover_unfinished_snapshots()
        service.recover_unfinished_snapshots()

        assert len(executor.submitted) == 1
    finally:
        service.close()


def test_postgresql_kubernetes_recovery_waits_for_pending_worker(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=60,
        snapshot_executor=executor,
    )
    service._recovery_stop.set()
    service._recovery_thread.join()
    try:
        # The worker is queued but has not run, so the runtime has no snapshot
        # yet and reports it as missing (FAILED), as Docker does.
        created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="queued"))

        service.recover_unfinished_snapshots()

        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.CREATING
        assert len(executor.submitted) == 1

        # Once the worker has submitted the snapshot, recovery converges again.
        worker, args, kwargs = executor.submitted[0]
        runtime.create_result = SnapshotRuntimeStatus(state=SnapshotState.CREATING)
        worker(*args, **kwargs)
        runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="registry/sandbox:snap",
        )

        service.recover_unfinished_snapshots()

        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
    finally:
        service.close()


def test_recovery_retries_synchronous_create_inline_without_worker(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("snap-sync-retry", SnapshotState.CREATING)
    repo.create(record)
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_in_progress",
    )

    progressed = service._recover_unfinished_snapshot(record)

    assert progressed is False
    stored = repo.get(record.id)
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert executor.submitted == []
    assert runtime.calls == [(record.id, "sbx-001")]


def test_ha_recovery_converges_fsb_snapshot_without_failed_mapping(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    creator = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=60,
        snapshot_executor=CapturingExecutor(),
    )
    creator._recovery_stop.set()
    creator._recovery_thread.join()
    try:
        created = creator.create_snapshot("fsb-001", CreateSnapshotRequest(name="fsb-ha"))
        assert created.status.state == "Creating"
    finally:
        creator.close()

    # The intent already exists behind the readable row, so a peer replica
    # recovers the row without mapping it to Failed.
    runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_in_progress",
    )
    peer_executor = CapturingExecutor()
    peer = PostgreSQLKubernetesSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        recovery_interval_seconds=60,
        snapshot_executor=peer_executor,
    )
    peer._recovery_stop.set()
    peer._recovery_thread.join()
    try:
        calls_before_peer_recovery = len(runtime.calls)
        peer.recover_unfinished_snapshots()

        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.CREATING
        assert peer_executor.submitted == []
        # The peer resubmitted the idempotent intent inline.
        assert runtime.calls[calls_before_peer_recovery] == (created.id, "fsb-001")

        runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="fsb-osb-snap-target",
            backend="fsb",
        )
        peer.recover_unfinished_snapshots()

        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "fsb-osb-snap-target"
    finally:
        peer.close()


@pytest.mark.parametrize(
    ("store_type", "runtime_type", "expected_type"),
    [
        ("postgresql", "kubernetes", PostgreSQLKubernetesSnapshotService),
        ("sqlite", "kubernetes", PersistedSnapshotService),
        ("postgresql", "docker", PersistedSnapshotService),
    ],
)
def test_snapshot_service_factory_limits_ha_to_postgresql_kubernetes(
    tmp_path,
    monkeypatch,
    store_type,
    runtime_type,
    expected_type,
) -> None:
    repository = SQLiteSnapshotRepository(tmp_path / f"{store_type}-{runtime_type}.db")
    config = SimpleNamespace(
        store=SimpleNamespace(
            type=store_type,
            postgresql=SimpleNamespace(snapshot_recovery_interval_seconds=1),
        ),
        runtime=SimpleNamespace(type=runtime_type),
    )
    monkeypatch.setattr(snapshot_service_module, "get_config", lambda: config)
    monkeypatch.setattr(snapshot_service_module, "get_snapshot_repository", lambda: repository)
    monkeypatch.setattr(
        snapshot_service_module,
        "create_snapshot_runtime",
        lambda *args, **kwargs: StubSnapshotRuntime(),
    )

    service = create_snapshot_service(StubSandboxService())
    try:
        assert type(service) is expected_type
    finally:
        service.close()
        repository.close()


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


@pytest.mark.parametrize(
    "error",
    [
        APIError("Service unavailable", response=Mock(status_code=503)),
        ReadTimeout("Docker read timed out"),
    ],
    ids=["503", "read-timeout"],
)
def test_docker_recovery_rechecks_image_after_inspect_error(tmp_path, error) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("snap-retry", SnapshotState.CREATING)
    repo.create(record)
    client = Mock()
    client.images.get.side_effect = [error, object()]
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=DockerSnapshotRuntime(client),
        snapshot_executor=executor,
    )

    assert repo.get(record.id) == record
    assert executor.submitted == []

    service.recover_unfinished_snapshots()

    recovered = repo.get(record.id)
    assert recovered is not None
    assert recovered.status.state == SnapshotState.READY
    assert recovered.restore_config.image == "opensandbox-snapshots:snap-retry"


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


def test_snapshot_service_accepts_fsb_source_sandbox(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo, StubSandboxService(), snapshot_runtime=runtime, snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )

    created = service.create_snapshot("fsb-001", CreateSnapshotRequest(name="fsb-checkpoint"))

    stored = repo.get(created.id)
    assert created.status.state == "Creating"
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert stored.source_sandbox_id == "fsb-001"
    assert runtime.calls == [(created.id, "fsb-001")]
    assert executor.submitted == []


def test_list_snapshots_reapplies_state_filter_after_convergence(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    converged = _snapshot_record("snap-was-creating", SnapshotState.CREATING)
    repo.create(converged)
    runtime.inspect_status_by_snapshot_id[converged.id] = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED,
        reason="CommitJobFailed",
        message="commit job failed",
    )

    response = service.list_snapshots(
        ListSnapshotsRequest(
            filter=SnapshotFilter(state=["Creating"]),
            pagination=None,
        )
    )

    # The row converged out of Creating during read-time sync; it must not
    # leak into a Creating-filtered page.
    assert response.items == []

    ready = service.list_snapshots(
        ListSnapshotsRequest(
            filter=SnapshotFilter(state=["Failed"]),
            pagination=None,
        )
    )
    assert [item.id for item in ready.items] == [converged.id]
    assert ready.items[0].status.state == "Failed"


@pytest.mark.parametrize("envs", [None, {}, {"UNICODE": "你好", "EMPTY": ""}])
@pytest.mark.parametrize("auth_enabled", [False, True])
def test_snapshot_service_persists_recorded_limits_on_sync_create(
    tmp_path, envs, auth_enabled
) -> None:
    envs = dict(envs) if envs is not None else None
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    runtime.supports_synchronous_create = lambda: True
    runtime.create_result = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_submitted",
        backend="fsb",
        resource_limits={"cpu": "2", "memory": "1Gi"},
        runtime_envs=envs,
        execd_auth_enabled=auth_enabled,
    )
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("fsb-001", CreateSnapshotRequest(name="with-limits"))

    stored = repo.get(created.id)
    assert stored.restore_config.limits == {"cpu": "2", "memory": "1Gi"}
    assert stored.restore_config.runtime_envs == envs
    assert stored.restore_config.execd_auth_enabled is auth_enabled
    if envs is not None:
        envs["AFTER_CAPTURE"] = "not persisted"
        assert "AFTER_CAPTURE" not in repo.get(created.id).restore_config.runtime_envs


@pytest.mark.parametrize("envs", [None, {}, {"UNICODE": "你好", "EMPTY": ""}])
@pytest.mark.parametrize("auth_enabled", [False, True])
def test_snapshot_service_ready_convergence_preserves_recorded_limits(
    tmp_path, envs, auth_enabled
) -> None:
    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )
    record = SnapshotRecord(
        id="snap-limits",
        source_sandbox_id="fsb-001",
        restore_config=snapshot_service_module.SnapshotRestoreConfig(
            image=None, backend="fsb", limits={"cpu": "2", "memory": "1Gi"},
            runtime_envs=envs, execd_auth_enabled=auth_enabled,
        ),
        status=SnapshotStatusRecord(state=SnapshotState.CREATING),
    )

    converged = service._build_runtime_status_record(
        record,
        SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="registry.example.com/fsb/snap:index",
            backend="fsb",
        ),
    )

    assert converged.restore_config.limits == {"cpu": "2", "memory": "1Gi"}
    assert converged.restore_config.image == "registry.example.com/fsb/snap:index"
    assert converged.restore_config.runtime_envs == envs
    assert converged.restore_config.execd_auth_enabled is auth_enabled


@pytest.mark.parametrize("captured_envs", [None, {}, {"ORIGINAL": "captured"}])
def test_ready_runtime_status_does_not_replace_captured_config(tmp_path, captured_envs) -> None:
    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )
    record = SnapshotRecord(
        id="snap-config", source_sandbox_id="fsb-source",
        restore_config=SnapshotRestoreConfig(runtime_envs=captured_envs),
    )
    converged = service._build_runtime_status_record(
        record,
        SnapshotRuntimeStatus(
            state=SnapshotState.READY, image="snapshot-template",
            runtime_envs={"OTHER": "runtime"}, execd_auth_enabled=True,
        ),
    )
    assert converged.restore_config.runtime_envs == captured_envs
    assert converged.restore_config.execd_auth_enabled is False


def test_snapshot_service_ready_fill_recovers_dropped_limits(tmp_path) -> None:
    """A transient source read failure at creation loses the limits; the
    terminal transition must fill them from the retried inspect."""
    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )
    record = SnapshotRecord(
        id="snap-dropped",
        source_sandbox_id="fsb-001",
        restore_config=snapshot_service_module.SnapshotRestoreConfig(
            image=None, backend="fsb"
        ),
        status=SnapshotStatusRecord(state=SnapshotState.CREATING),
    )

    converged = service._build_runtime_status_record(
        record,
        SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="registry.example.com/fsb/snap:index",
            backend="fsb",
            resource_limits={"cpu": "2", "memory": "1Gi"},
        ),
    )

    assert converged.restore_config.limits == {"cpu": "2", "memory": "1Gi"}


def test_snapshot_service_ready_keeps_persisted_limits_over_status(tmp_path) -> None:
    service = PersistedSnapshotService(
        SQLiteSnapshotRepository(tmp_path / "snapshots.db"),
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )
    record = SnapshotRecord(
        id="snap-kept",
        source_sandbox_id="fsb-001",
        restore_config=snapshot_service_module.SnapshotRestoreConfig(
            image=None, backend="fsb", limits={"cpu": "4", "memory": "2Gi"}
        ),
        status=SnapshotStatusRecord(state=SnapshotState.CREATING),
    )

    converged = service._build_runtime_status_record(
        record,
        SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image="registry.example.com/fsb/snap:index",
            backend="fsb",
            resource_limits={"cpu": "1", "memory": "512Mi"},
        ),
    )

    assert converged.restore_config.limits == {"cpu": "4", "memory": "2Gi"}
