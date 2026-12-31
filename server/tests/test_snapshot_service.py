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
from contextlib import contextmanager, nullcontext
from datetime import datetime, timedelta, timezone
from pathlib import Path
import sqlite3
import threading
from types import SimpleNamespace
import time
from unittest.mock import Mock

import pytest
from docker.errors import APIError, NotFound as DockerNotFound
from fastapi import HTTPException
from requests.exceptions import ReadTimeout

from opensandbox_server.api.schema import (
    CreateSnapshotRequest,
    ListSnapshotsRequest,
    RenewSandboxExpirationRequest,
    SnapshotFilter,
)
from opensandbox_server.config import AppConfig, IngressConfig, RuntimeConfig, ServerConfig
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.constants import (
    SANDBOX_EXPIRES_AT_LABEL,
    SANDBOX_ID_LABEL,
    SandboxErrorCodes,
    SnapshotErrorCodes,
)
from opensandbox_server.services.docker.docker_service import DockerSandboxService
from opensandbox_server.services.docker.metadata import DockerMetadataStore
from opensandbox_server.services.docker.snapshot_runtime import DockerSnapshotRuntime
from opensandbox_server.services.snapshot_models import (
    SnapshotCreateSource,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services import snapshot_service as snapshot_service_module
from opensandbox_server.services.snapshot_repository import SnapshotListQuery, SnapshotListResult
from opensandbox_server.services.snapshot_runtime import (
    SNAPSHOT_CREATE_CONFLICT_REASON,
    SNAPSHOT_PUBLISHING_REASON,
    NoopSnapshotRuntime,
    SnapshotRuntimeStatus,
    SnapshotRuntimeUnsupportedError,
    reject_rootfs_only_mode,
)
from opensandbox_server.services.snapshot_service import (
    PersistedSnapshotService,
    PostgreSQLKubernetesSnapshotService,
    SnapshotService,
    create_snapshot_service,
)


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

    def delete_snapshot(
        self,
        snapshot_id: str,
        image: str | None = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> None:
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

    assert created.status.state == "Creating"
    assert created.status.reason == "snapshot_accepted"
    assert fetched.id == created.id
    assert fetched.sandbox_id == "sbx-001"
    assert runtime.calls == [(created.id, "sbx-001")]


def test_snapshot_service_threads_rootfs_only_mode(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot(
        "sbx-001", CreateSnapshotRequest(name="workspace-state", mode="rootfsOnly")
    )
    fetched = service.get_snapshot(created.id)

    assert created.mode == "rootfsOnly"
    assert fetched.mode == "rootfsOnly"
    assert runtime.preflight_modes == ["rootfsOnly"]
    assert runtime.create_modes == ["rootfsOnly"]


def test_snapshot_service_defaults_response_mode_to_full(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=StubSnapshotRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest())

    assert created.mode == "full"
    # Legacy rows (persisted before the mode column) read back as full too:
    # the repository stores mode as NULL for full snapshots.
    fetched = service.get_snapshot(created.id)
    assert fetched.mode == "full"


def test_snapshot_service_rejects_rootfs_only_for_unsupported_runtime(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")

    class RootfsOnlyRejectingRuntime(StubSnapshotRuntime):
        def preflight_create_snapshot(
            self,
            sandbox_id: str,
            *,
            namespace: str | None = None,
            mode: str | None = None,
        ) -> None:
            reject_rootfs_only_mode("the stub backend is full-only", mode)

    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=RootfsOnlyRejectingRuntime(),
        snapshot_executor=ImmediateExecutor(),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(mode="rootfsOnly"))

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == SnapshotErrorCodes.UNSUPPORTED_RUNTIME
    # Nothing was persisted: the rejection happened in preflight.
    assert service.list_snapshots(ListSnapshotsRequest()).pagination.total_items == 0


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

    assert created.status.state == "Creating"
    assert created.status.reason == "snapshot_accepted"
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

    assert created.status.state == "Creating"
    assert created.status.reason == "snapshot_accepted"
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

    assert created.status.state == "Creating"
    assert stored is not None
    assert stored.status.state == SnapshotState.FAILED
    assert stored.status.reason == "snapshot_runtime_missing_result"


class WatchableStubSnapshotRuntime(StubSnapshotRuntime):
    """Stub with a change stream (k8s-like) for background-sync tests."""

    def __init__(self) -> None:
        super().__init__()
        self.watch_callbacks: list = []
        self.watched_namespaces: list[list] = []
        self.closed = False

    def start_status_watch(self, on_change, namespaces=()) -> None:
        self.watch_callbacks.append(on_change)
        self.watched_namespaces.append(list(namespaces))

    def close(self) -> None:
        self.closed = True


class SynchronousStubSnapshotRuntime(WatchableStubSnapshotRuntime):
    """k8s/fsb-like stub: a fast, idempotent submit with a change stream."""

    def __init__(self) -> None:
        super().__init__()
        self.create_result = SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_submitted",
        )

    def supports_synchronous_create(self) -> bool:
        return True


def test_get_snapshot_converges_creating_row_from_runtime(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    record = _snapshot_record("snap-sync", SnapshotState.CREATING)
    repo.create(record)
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="registry/sandbox:snap",
    )

    fetched = service.get_snapshot(record.id)

    stored = repo.get(record.id)
    assert fetched.status.state == "Ready"
    assert stored is not None
    assert stored.status.state == SnapshotState.READY
    assert stored.restore_config.image == "registry/sandbox:snap"


def test_list_snapshots_converges_creating_rows_from_runtime(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    record = _snapshot_record("snap-sync-list", SnapshotState.CREATING)
    repo.create(record)
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED,
        reason="CommitJobFailed",
        message="commit job failed",
    )

    response = service.list_snapshots(
        ListSnapshotsRequest(filter=SnapshotFilter(), pagination=None)
    )

    stored = repo.get(record.id)
    assert response.items[0].status.state == "Failed"
    assert stored is not None
    assert stored.status.state == SnapshotState.FAILED


def test_synchronous_create_submits_runtime_before_persisting(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )
    rows_seen_by_runtime: list[object] = []

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
        rows_seen_by_runtime.append(repo.get(snapshot_id))
        runtime.calls.append((snapshot_id, sandbox_id))
        return runtime.create_result

    runtime.create_snapshot = create_snapshot

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="sync-submit"))

    assert rows_seen_by_runtime == [None]
    assert executor.submitted == []
    stored = repo.get(created.id)
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert created.status.reason == "snapshot_accepted"

    runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
        state=SnapshotState.CREATING,
        reason="snapshot_runtime_in_progress",
    )
    assert service.get_snapshot(created.id).status.state == "Creating"

    runtime.inspect_status_by_snapshot_id[created.id] = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="registry/sandbox:snap",
    )
    assert service.get_snapshot(created.id).status.state == "Ready"


def test_synchronous_create_failure_returns_error_without_persisting(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
        runtime.calls.append((snapshot_id, sandbox_id))
        return SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason="snapshot_runtime_create_failed",
            message="Failed to create fsb snapshot.",
        )

    runtime.create_snapshot = create_snapshot

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="sync-fail"))

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_CREATE_FAILED"
    assert service.list_snapshots(ListSnapshotsRequest()).pagination.total_items == 0
    assert runtime.delete_calls == []
    assert executor.submitted == []


def test_synchronous_create_conflict_returns_409_without_persisting(tmp_path) -> None:
    """A re-entry fence rejection (e.g. fsb FAILED_PRECONDITION) is a 409, not 500."""
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )

    def create_snapshot(snapshot_id: str, sandbox_id: str, **kwargs):
        runtime.calls.append((snapshot_id, sandbox_id))
        return SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason=SNAPSHOT_CREATE_CONFLICT_REASON,
            message=(
                "Failed to create fsb snapshot osb-snap-2: "
                'FastPathError(code=FAILED_PRECONDITION, message=Sandbox already '
                'has snapshot "osb-snap-1")'
            ),
        )

    runtime.create_snapshot = create_snapshot

    with pytest.raises(HTTPException) as exc_info:
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="sync-conflict"))

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::RUNTIME_CREATE_CONFLICT"
    assert "already has snapshot" in exc_info.value.detail["message"]
    assert service.list_snapshots(ListSnapshotsRequest()).pagination.total_items == 0
    assert runtime.delete_calls == []
    assert executor.submitted == []


def test_synchronous_create_cleans_up_runtime_object_when_persist_fails(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = SynchronousStubSnapshotRuntime()
    executor = CapturingExecutor()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=executor,
        recover_unfinished_snapshots=False,
    )

    def crash_create(record: SnapshotRecord):
        raise RuntimeError("simulated metadata persist crash")

    repo.create = crash_create

    with pytest.raises(RuntimeError, match="simulated metadata persist crash"):
        service.create_snapshot("sbx-001", CreateSnapshotRequest(name="orphan-cleanup"))

    assert len(runtime.calls) == 1
    assert [delete_call[0] for delete_call in runtime.delete_calls] == [
        runtime.calls[0][0],
    ]
    assert executor.submitted == []


def test_background_sync_converges_creating_row_on_runtime_event(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    record = _snapshot_record("snap-watch", SnapshotState.CREATING)
    record.namespace = "tenant-a"
    repo.create(record)
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="registry/sandbox:snap",
    )

    service.start_background_sync()
    assert runtime.watch_callbacks, "watchable runtimes must receive the callback"
    assert runtime.watched_namespaces == [["tenant-a"]]
    runtime.watch_callbacks[0](record.id, "tenant-a")

    stored = repo.get(record.id)
    assert stored is not None
    assert stored.status.state == SnapshotState.READY
    assert stored.restore_config.image == "registry/sandbox:snap"


def test_background_sync_ignores_rows_that_are_not_creating(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    record = _snapshot_record("snap-ready", SnapshotState.READY, image="registry/keep:1")
    repo.create(record)
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.FAILED,
        reason="should_not_be_applied",
    )

    service.start_background_sync()
    runtime.watch_callbacks[0](record.id, None)

    stored = repo.get(record.id)
    assert stored is not None
    assert stored.status.state == SnapshotState.READY
    assert stored.restore_config.image == "registry/keep:1"


@pytest.mark.parametrize("complete_first", [False, True])
def test_start_background_sync_watches_only_active_namespaces(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, complete_first: bool
) -> None:
    monkeypatch.setattr(snapshot_service_module, "SNAPSHOT_RECOVERY_PAGE_SIZE", 2)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    created_at = datetime.now(timezone.utc)
    for snapshot_id, state, namespace in (
        ("snap-3", SnapshotState.CREATING, "tenant-a"),
        ("snap-2", SnapshotState.CREATING, "tenant-a"),
        # Keep tenant-b's only row on page two so completing snap-3 makes offset 2 skip it.
        ("snap-1", SnapshotState.DELETING, "tenant-b"),
        ("snap-4", SnapshotState.READY, "tenant-c"),
        ("snap-5", SnapshotState.READY, "tenant-d"),
    ):
        record = _snapshot_record(snapshot_id, state)
        record.created_at = created_at
        record.namespace = namespace
        if snapshot_id == "snap-4":
            record.status.reason = SNAPSHOT_PUBLISHING_REASON
        repo.create(record)

    list_snapshots = repo.list

    def list_and_complete(query: SnapshotListQuery) -> SnapshotListResult:
        result = list_snapshots(query)
        if complete_first and result.items and result.items[0].id == "snap-3":
            done = repo.get("snap-3")
            assert done is not None
            done.status = SnapshotStatusRecord(state=SnapshotState.READY)
            repo.update(done)
        return result

    monkeypatch.setattr(repo, "list", list_and_complete)
    service.start_background_sync()

    assert len(runtime.watched_namespaces) == 1
    assert sorted(runtime.watched_namespaces[0]) == ["tenant-a", "tenant-b", "tenant-c"]


def test_start_background_sync_without_watch_support_is_noop(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )

    service.start_background_sync()

    assert runtime.calls == []


def test_read_time_sync_skips_runtimes_without_change_stream(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=CapturingExecutor(),
        recover_unfinished_snapshots=False,
    )
    record = _snapshot_record("snap-inline", SnapshotState.CREATING)
    repo.create(record)
    runtime.inspect_status_by_snapshot_id[record.id] = SnapshotRuntimeStatus(
        state=SnapshotState.READY,
        image="registry/must_not_be_used:snap",
    )

    fetched = service.get_snapshot(record.id)

    stored = repo.get(record.id)
    assert fetched.status.state == "Creating"
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING


def test_service_close_stops_runtime_change_stream(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = WatchableStubSnapshotRuntime()
    service = PersistedSnapshotService(
        repo,
        StubSandboxService(),
        snapshot_runtime=runtime,
        snapshot_executor=ImmediateExecutor(),
        recover_unfinished_snapshots=False,
    )

    service.close()

    assert runtime.closed is True


def test_recover_unfinished_snapshot_reschedules_creating_runtime_status_without_progress(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    record = _snapshot_record("snap-in-progress", SnapshotState.CREATING)
    repo.create(record)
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

    created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="checkpoint"))
    with pytest.raises(HTTPException) as exc_info:
        service.delete_snapshot(created.id)

    stored = repo.get(created.id)

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::INVALID_STATE"
    assert stored is not None
    assert stored.status.state == SnapshotState.CREATING
    assert runtime.delete_calls == []
    assert len(executor.submitted) == 1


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

    def delete_snapshot(snapshot_id: str, image: str | None = None, **kwargs) -> None:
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
    repo.create(record)

    def delete_snapshot(snapshot_id: str, image: str | None = None, **kwargs) -> None:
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
    repo.create(record)

    original_delete = repo.delete

    def crash_delete(snapshot_id: str) -> None:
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
    repo.delete(created.id)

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


@pytest.mark.parametrize("wrapped", [False, True], ids=["direct", "wrapped-default-service"])
def test_create_snapshot_service_wires_docker_lifecycle_lock(
    tmp_path,
    monkeypatch,
    wrapped: bool,
) -> None:
    repository = SQLiteSnapshotRepository(tmp_path / f"wire-{wrapped}.db")
    config = AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"),
        ingress=IngressConfig(mode="direct"),
    )

    def lock_factory(_sandbox_id: str):
        return nullcontext()

    docker_svc = SimpleNamespace(
        docker_client=object(),
        _sandbox_lifecycle_lock=lock_factory,
    )
    sandbox_service = (
        SimpleNamespace(default_service=docker_svc) if wrapped else docker_svc
    )

    monkeypatch.setattr(snapshot_service_module, "get_config", lambda: config)
    monkeypatch.setattr(snapshot_service_module, "get_snapshot_repository", lambda: repository)

    service = create_snapshot_service(sandbox_service)
    try:
        assert isinstance(service, PersistedSnapshotService)
        assert isinstance(service._snapshot_runtime, DockerSnapshotRuntime)
        assert service._snapshot_runtime._lifecycle_lock is lock_factory
    finally:
        service.close()
        repository.close()


class _FakeDockerContainer:
    """Stateful fake Docker container that models ``docker commit`` pausing it."""

    def __init__(
        self,
        sandbox_id: str,
        *,
        paused: bool = False,
        expires_at: datetime | None = None,
        on_commit_entered: threading.Event | None = None,
        commit_release: threading.Event | None = None,
        client_containers: dict[str, "_FakeDockerContainer"] | None = None,
    ) -> None:
        self.sandbox_id = sandbox_id
        self.id = f"ctr-{sandbox_id}"
        self.name = f"sandbox-{sandbox_id}"
        self._state_lock = threading.Lock()
        self._on_commit_entered = on_commit_entered
        self._commit_release = commit_release
        self._client_containers = client_containers
        self.commits: list[tuple[str, str]] = []
        self.pause_calls = 0
        self.unpause_calls = 0
        self.kill_calls = 0
        self.remove_calls = 0
        self.removed = False
        expiry = expires_at or (datetime.now(timezone.utc) + timedelta(minutes=30))
        self.attrs = {
            "Id": self.id,
            "Name": f"/{self.name}",
            "Created": datetime.now(timezone.utc).isoformat(),
            "HostConfig": {"Runtime": "runc"},
            "Config": {
                "Image": "busybox:latest",
                "Env": [],
                "Labels": {
                    SANDBOX_ID_LABEL: sandbox_id,
                    SANDBOX_EXPIRES_AT_LABEL: expiry.isoformat(),
                },
            },
            "State": {
                "Running": True,
                "Paused": paused,
                "Status": "paused" if paused else "running",
                "StartedAt": datetime.now(timezone.utc).isoformat(),
            },
        }

    def diff(self):
        return []

    def commit(self, *, repository: str, tag: str) -> None:
        with self._state_lock:
            if self.removed:
                raise DockerNotFound(f"container {self.name} removed")
            was_paused = self.attrs["State"]["Paused"]
            # Real ``docker commit`` freezes the container while capturing its diff.
            self.attrs["State"]["Paused"] = True
            self.attrs["State"]["Status"] = "paused"
        try:
            if self._on_commit_entered is not None:
                self._on_commit_entered.set()
            if self._commit_release is not None:
                assert self._commit_release.wait(5), "timed out waiting to release commit"
            with self._state_lock:
                if self.removed:
                    raise DockerNotFound(f"container {self.name} removed mid-commit")
                self.commits.append((repository, tag))
        finally:
            with self._state_lock:
                if not self.removed:
                    self.attrs["State"]["Paused"] = was_paused
                    self.attrs["State"]["Status"] = "paused" if was_paused else "running"

    def pause(self) -> None:
        with self._state_lock:
            self.pause_calls += 1
            self.attrs["State"]["Paused"] = True
            self.attrs["State"]["Status"] = "paused"

    def unpause(self) -> None:
        with self._state_lock:
            self.unpause_calls += 1
            self.attrs["State"]["Paused"] = False
            self.attrs["State"]["Status"] = "running"

    def kill(self) -> None:
        with self._state_lock:
            self.kill_calls += 1
            self.attrs["State"]["Running"] = False
            self.attrs["State"]["Paused"] = False
            self.attrs["State"]["Status"] = "exited"

    def remove(self, *, force: bool = False) -> None:
        del force
        with self._state_lock:
            self.remove_calls += 1
            self.removed = True
            if self._client_containers is not None:
                self._client_containers.pop(self.sandbox_id, None)


class _FakeDockerContainersAPI:
    def __init__(self, containers: dict[str, _FakeDockerContainer]) -> None:
        self._containers = containers

    def get(self, name: str) -> _FakeDockerContainer:
        for container in list(self._containers.values()):
            if container.name == name or container.id == name:
                return container
        raise DockerNotFound(f"No such container: {name}")

    def list(self, *, all: bool = False, filters: dict | None = None):
        del all
        label_filter = (filters or {}).get("label")
        matched: list[_FakeDockerContainer] = []
        for container in list(self._containers.values()):
            labels = container.attrs["Config"]["Labels"]
            if label_filter is None:
                matched.append(container)
            elif isinstance(label_filter, str) and "=" in label_filter:
                key, val = label_filter.split("=", 1)
                if labels.get(key) == val:
                    matched.append(container)
        return matched


class _LifecycleLockProbe:
    """Thin probe around ``DockerSandboxService._sandbox_lifecycle_lock``.

    Preserves the real ``threading.Lock`` mutual exclusion while letting tests
    deterministically observe when a contender hits an already-held lock.
    """

    def __init__(self, docker_service: DockerSandboxService) -> None:
        self._docker_service = docker_service
        self._orig_lifecycle_lock = docker_service._sandbox_lifecycle_lock
        self._cond = threading.Condition()
        self._contended_ids: set[str] = set()
        self._acquired_counts: dict[str, int] = {}

    @contextmanager
    def __call__(self, sandbox_id: str):
        with self._docker_service._lifecycle_locks_guard:
            lock = self._docker_service._lifecycle_locks.get(sandbox_id)
        if lock is not None and lock.locked():
            with self._cond:
                self._contended_ids.add(sandbox_id)
                self._cond.notify_all()
        with self._orig_lifecycle_lock(sandbox_id):
            with self._cond:
                self._acquired_counts[sandbox_id] = self._acquired_counts.get(sandbox_id, 0) + 1
                self._cond.notify_all()
            yield

    def wait_contended(self, sandbox_id: str, *, timeout: float = 2.0) -> bool:
        deadline = time.monotonic() + timeout
        with self._cond:
            while sandbox_id not in self._contended_ids:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                self._cond.wait(timeout=remaining)
            return True

    def acquired_count(self, sandbox_id: str) -> int:
        with self._cond:
            return self._acquired_counts.get(sandbox_id, 0)


def _make_docker_snapshot_stack(tmp_path, monkeypatch, containers: dict[str, _FakeDockerContainer]):
    config = AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"),
        ingress=IngressConfig(mode="direct"),
    )

    def _missing_volume(name: str):
        raise DockerNotFound(f"No such volume: {name}")

    fake_client = SimpleNamespace(
        containers=_FakeDockerContainersAPI(containers),
        info=lambda: {"Runtimes": {"runc": {"path": "runc"}}},
        api=SimpleNamespace(timeout=60, inspect_volume=_missing_volume),
    )
    docker_service = DockerSandboxService(config=config)
    docker_service.docker_client = fake_client
    docker_service._metadata_store = DockerMetadataStore(root=tmp_path / "metadata")
    lock_probe = _LifecycleLockProbe(docker_service)
    monkeypatch.setattr(docker_service, "_sandbox_lifecycle_lock", lock_probe)

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    monkeypatch.setattr(snapshot_service_module, "get_config", lambda: config)
    monkeypatch.setattr(snapshot_service_module, "get_snapshot_repository", lambda: repo)
    snapshot_service = create_snapshot_service(docker_service)
    return docker_service, snapshot_service, repo, lock_probe


def _wait_snapshot_terminal(
    snapshot_service: SnapshotService, snapshot_id: str, timeout: float = 5.0
):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        snap = snapshot_service.get_snapshot(snapshot_id)
        if snap.status.state != SnapshotState.CREATING.value:
            return snap
        time.sleep(0.01)
    raise AssertionError(f"Snapshot {snapshot_id} did not reach a terminal state within {timeout}s")


def test_docker_snapshot_commit_serializes_concurrent_pause(tmp_path, monkeypatch) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    container = _FakeDockerContainer(
        "sbx-pause",
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    containers["sbx-pause"] = container
    docker_service, snapshot_service, repo, lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    try:
        created = snapshot_service.create_snapshot("sbx-pause", CreateSnapshotRequest())
        assert commit_entered.wait(5), "snapshot worker did not enter commit"

        contender_error: list[BaseException] = []

        def run_pause() -> None:
            try:
                docker_service.pause_sandbox("sbx-pause")
            except BaseException as exc:  # noqa: BLE001
                contender_error.append(exc)

        thread = threading.Thread(target=run_pause)
        thread.start()
        assert lock_probe.wait_contended("sbx-pause", timeout=2.0), (
            "pause_sandbox did not block on the per-sandbox lifecycle lock"
        )
        assert lock_probe.acquired_count("sbx-pause") == 1
        assert thread.is_alive()
        assert container.pause_calls == 0

        commit_release.set()
        thread.join(timeout=5)
        assert not thread.is_alive()
        assert lock_probe.acquired_count("sbx-pause") == 2
        assert contender_error == []
        assert container.pause_calls == 1
        assert container.attrs["State"]["Paused"] is True

        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()


def test_docker_snapshot_commit_serializes_concurrent_resume_on_running_sandbox(
    tmp_path, monkeypatch
) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    container = _FakeDockerContainer(
        "sbx-resume-running",
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    containers["sbx-resume-running"] = container
    docker_service, snapshot_service, repo, lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    try:
        created = snapshot_service.create_snapshot("sbx-resume-running", CreateSnapshotRequest())
        assert commit_entered.wait(5)

        contender_error: list[BaseException] = []

        def run_resume() -> None:
            try:
                docker_service.resume_sandbox("sbx-resume-running")
            except BaseException as exc:  # noqa: BLE001
                contender_error.append(exc)

        thread = threading.Thread(target=run_resume)
        thread.start()
        assert lock_probe.wait_contended("sbx-resume-running", timeout=2.0), (
            "resume_sandbox did not block on the per-sandbox lifecycle lock"
        )
        assert lock_probe.acquired_count("sbx-resume-running") == 1
        assert thread.is_alive()
        assert container.unpause_calls == 0

        commit_release.set()
        thread.join(timeout=5)
        assert not thread.is_alive()
        assert lock_probe.acquired_count("sbx-resume-running") == 2
        assert len(contender_error) == 1
        exc = contender_error[0]
        assert isinstance(exc, HTTPException)
        assert exc.status_code == 409
        assert exc.detail["code"] == SandboxErrorCodes.SANDBOX_NOT_PAUSED
        assert container.unpause_calls == 0

        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()


def test_docker_snapshot_commit_serializes_concurrent_delete(tmp_path, monkeypatch) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    container = _FakeDockerContainer(
        "sbx-delete",
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    containers["sbx-delete"] = container
    docker_service, snapshot_service, repo, lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    try:
        created = snapshot_service.create_snapshot("sbx-delete", CreateSnapshotRequest())
        assert commit_entered.wait(5)

        contender_error: list[BaseException] = []

        def run_delete() -> None:
            try:
                docker_service.delete_sandbox("sbx-delete")
            except BaseException as exc:  # noqa: BLE001
                contender_error.append(exc)

        thread = threading.Thread(target=run_delete)
        thread.start()
        assert lock_probe.wait_contended("sbx-delete", timeout=2.0), (
            "delete_sandbox did not block on the per-sandbox lifecycle lock"
        )
        assert lock_probe.acquired_count("sbx-delete") == 1
        assert thread.is_alive()
        assert container.kill_calls == 0
        assert container.remove_calls == 0

        commit_release.set()
        thread.join(timeout=5)
        assert not thread.is_alive()
        assert lock_probe.acquired_count("sbx-delete") == 2
        assert contender_error == []
        assert container.kill_calls == 1
        assert container.remove_calls == 1
        assert "sbx-delete" not in containers

        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()


@pytest.mark.parametrize("operation", ["renew", "expire"])
def test_docker_snapshot_commit_serializes_concurrent_renew_and_expiry(
    tmp_path, monkeypatch, operation: str
) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    initial_expiry = (
        datetime.now(timezone.utc) - timedelta(seconds=10)
        if operation == "expire"
        else datetime.now(timezone.utc) + timedelta(minutes=10)
    )
    container = _FakeDockerContainer(
        f"sbx-{operation}",
        expires_at=initial_expiry,
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    sandbox_id = f"sbx-{operation}"
    containers[sandbox_id] = container
    docker_service, snapshot_service, repo, lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    renewed_expiry = datetime.now(timezone.utc) + timedelta(hours=2)
    try:
        created = snapshot_service.create_snapshot(sandbox_id, CreateSnapshotRequest())
        assert commit_entered.wait(5)

        contender_error: list[BaseException] = []

        def run_contender() -> None:
            try:
                if operation == "renew":
                    docker_service.renew_expiration(
                        sandbox_id, RenewSandboxExpirationRequest(expiresAt=renewed_expiry)
                    )
                else:
                    docker_service._expire_sandbox(sandbox_id)
            except BaseException as exc:  # noqa: BLE001
                contender_error.append(exc)

        thread = threading.Thread(target=run_contender)
        thread.start()
        assert lock_probe.wait_contended(sandbox_id, timeout=2.0), (
            f"{operation} did not block on the per-sandbox lifecycle lock"
        )
        assert lock_probe.acquired_count(sandbox_id) == 1
        assert thread.is_alive()
        if operation == "expire":
            assert container.remove_calls == 0
        else:
            assert docker_service._metadata_store.get_expiration(sandbox_id) is None

        commit_release.set()
        thread.join(timeout=5)
        assert not thread.is_alive()
        assert lock_probe.acquired_count(sandbox_id) == 2
        assert contender_error == []

        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value

        if operation == "renew":
            assert (
                docker_service._metadata_store.get_expiration(sandbox_id)
                == renewed_expiry.isoformat()
            )
        else:
            assert container.remove_calls == 1
            assert sandbox_id not in containers
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()


def test_docker_snapshot_commit_lock_is_isolated_per_sandbox(tmp_path, monkeypatch) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    containers["sbx-a"] = _FakeDockerContainer(
        "sbx-a",
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    containers["sbx-b"] = _FakeDockerContainer(
        "sbx-b",
        client_containers=containers,
    )
    docker_service, snapshot_service, repo, _lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    try:
        created = snapshot_service.create_snapshot("sbx-a", CreateSnapshotRequest())
        assert commit_entered.wait(5)

        # Lifecycle operations on sandbox-b must not block while sandbox-a commits.
        docker_service.pause_sandbox("sbx-b")
        assert containers["sbx-b"].pause_calls == 1
        docker_service.delete_sandbox("sbx-b")
        assert "sbx-b" not in containers

        commit_release.set()
        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()


def test_docker_snapshot_commit_on_paused_sandbox_serializes_concurrent_resume(
    tmp_path, monkeypatch
) -> None:
    commit_entered, commit_release = threading.Event(), threading.Event()
    containers: dict[str, _FakeDockerContainer] = {}
    container = _FakeDockerContainer(
        "sbx-paused",
        paused=True,
        on_commit_entered=commit_entered,
        commit_release=commit_release,
        client_containers=containers,
    )
    containers["sbx-paused"] = container
    docker_service, snapshot_service, repo, lock_probe = _make_docker_snapshot_stack(
        tmp_path, monkeypatch, containers
    )

    try:
        created = snapshot_service.create_snapshot("sbx-paused", CreateSnapshotRequest())
        assert commit_entered.wait(5)

        contender_error: list[BaseException] = []

        def run_resume() -> None:
            try:
                docker_service.resume_sandbox("sbx-paused")
            except BaseException as exc:  # noqa: BLE001
                contender_error.append(exc)

        thread = threading.Thread(target=run_resume)
        thread.start()
        assert lock_probe.wait_contended("sbx-paused", timeout=2.0), (
            "resume_sandbox did not block on the per-sandbox lifecycle lock"
        )
        assert lock_probe.acquired_count("sbx-paused") == 1
        assert thread.is_alive()
        assert container.unpause_calls == 0

        commit_release.set()
        thread.join(timeout=5)
        assert not thread.is_alive()
        assert lock_probe.acquired_count("sbx-paused") == 2
        assert contender_error == []
        assert container.unpause_calls == 1
        assert container.attrs["State"]["Paused"] is False

        final = _wait_snapshot_terminal(snapshot_service, created.id)
        assert final.status.state == SnapshotState.READY.value
    finally:
        commit_release.set()
        snapshot_service.close()
        docker_service.close()
        repo.close()

