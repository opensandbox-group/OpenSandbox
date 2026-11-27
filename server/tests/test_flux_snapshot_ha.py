# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# Copyright 2025 The OpenSandbox Authors
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

from dataclasses import replace
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

from opensandbox_server.api.schema import CreateSnapshotRequest
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import (
    PersistedSnapshotService,
    PostgreSQLFluxSnapshotService,
    create_snapshot_service,
)


class StubSandboxService:
    @staticmethod
    def get_sandbox(sandbox_id: str):
        return {"id": sandbox_id, "status": {"state": "Running"}}


class NoopThread:
    def __init__(self, *args, **kwargs) -> None:
        pass

    def start(self) -> None:
        pass

    def join(self) -> None:
        pass


class StubFluxRuntime:
    def __init__(self) -> None:
        self.create_calls: list[tuple[str, str]] = []
        self.delete_calls: list[tuple[str, str | None, str | None]] = []

    def supports_create_snapshot(self) -> bool:
        return True

    def supports_synchronous_create(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def create_snapshot(self, snapshot_id: str, sandbox_id: str):
        self.create_calls.append((snapshot_id, sandbox_id))
        return SnapshotRuntimeStatus(state=SnapshotState.CREATING)

    def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
        if image:
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=image,
                team_id="team-test",
                reason="snapshot_recovery_ready",
            )
        return SnapshotRuntimeStatus(state=SnapshotState.CREATING)

    def get_snapshot_status(self, snapshot_id: str):
        return self.inspect_snapshot(snapshot_id)

    def delete_snapshot(
        self,
        snapshot_id: str,
        image: str | None = None,
        team_id: str | None = None,
    ) -> None:
        self.delete_calls.append((snapshot_id, image, team_id))


def _record(
    snapshot_id: str,
    state: SnapshotState,
    *,
    updated_at: datetime,
    image: str | None = None,
    team_id: str | None = None,
) -> SnapshotRecord:
    return SnapshotRecord(
        id=snapshot_id,
        source_sandbox_id="sbx-001",
        restore_config=SnapshotRestoreConfig(image=image, team_id=team_id),
        status=SnapshotStatusRecord(
            state=state,
            reason="snapshot_accepted",
            last_transition_at=updated_at,
        ),
        created_at=updated_at,
        updated_at=updated_at,
    )


def _service(
    repo: SQLiteSnapshotRepository,
    runtime: StubFluxRuntime,
    *,
    stale_after: float = 60.0,
    interval: float = 3600.0,
) -> PostgreSQLFluxSnapshotService:
    return PostgreSQLFluxSnapshotService(
        repo,
        StubSandboxService(),
        runtime,
        recovery_interval_seconds=interval,
        recovery_stale_after_seconds=stale_after,
    )


def test_flux_recovery_leaves_fresh_creating_record_untouched(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record("snap-fresh", SnapshotState.CREATING, updated_at=datetime.now(timezone.utc))
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.CREATING
        assert runtime.create_calls == []
    finally:
        service.close()
        repo.close()


def test_flux_recovery_fails_stale_record_without_replaying_create(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-stale", SnapshotState.CREATING, updated_at=old)
    repo.create(record)
    service = _service(repo, runtime, stale_after=60.0, interval=0.01)
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.FAILED
        assert stored.status.reason == "snapshot_recovery_timeout"
        assert runtime.create_calls == []
    finally:
        service.close()
        repo.close()


def test_flux_recovery_waits_for_acknowledged_backend_create(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    class PendingRuntime(StubFluxRuntime):
        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_accepted",
            )

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = PendingRuntime()
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-accepted", SnapshotState.CREATING, updated_at=old)
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.CREATING
        assert runtime.create_calls == []
    finally:
        service.close()
        repo.close()


def test_flux_recovery_recovers_record_with_known_image(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-known-image",
        SnapshotState.CREATING,
        updated_at=datetime.now(timezone.utc),
        image="snapshot-image",
        team_id="team-test",
    )
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "snapshot-image"
        assert runtime.create_calls == []
    finally:
        service.close()
        repo.close()


def test_flux_recovery_forwards_team_id_when_deleting(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-delete",
        SnapshotState.DELETING,
        updated_at=datetime.now(timezone.utc),
        image="snapshot-image",
        team_id="team-test",
    )
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        assert runtime.delete_calls == [(record.id, "snapshot-image", "team-test")]
        assert repo.get(record.id) is None
    finally:
        service.close()
        repo.close()


def test_late_ready_response_adopts_artifact_after_recovery_timeout(tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-late-ready",
        SnapshotState.FAILED,
        updated_at=datetime.now(timezone.utc),
    )
    record.status.reason = "snapshot_recovery_timeout"
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="late-image",
                team_id="team-test",
            ),
        )
        assert runtime.delete_calls == []
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "late-image"
        assert stored.restore_config.team_id == "team-test"
    finally:
        service.close()
        repo.close()


def test_flux_recovery_adopts_ready_backend_result_without_local_image(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    class RecoverableRuntime(StubFluxRuntime):
        def __init__(self) -> None:
            super().__init__()
            self.inspect_calls: list[tuple[str, str | None]] = []

        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            self.inspect_calls.append((snapshot_id, image))
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="backend-image",
                team_id="team-test",
                reason="snapshot_recovery_ready",
            )

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = RecoverableRuntime()
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-backend-ready", SnapshotState.CREATING, updated_at=old)
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "backend-image"
        assert runtime.inspect_calls == [(record.id, None)]
        assert runtime.create_calls == []
    finally:
        service.close()
        repo.close()


def test_late_ready_adopts_artifact_when_recovery_wins_cas_race(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-late-cas-race",
        SnapshotState.CREATING,
        updated_at=datetime.now(timezone.utc),
    )
    repo.create(record)
    record = repo.get(record.id)
    original_update_if_state = repo.update_if_state
    raced = False

    def recovery_wins_before_completion(updated, expected_state) -> bool:
        nonlocal raced
        if raced:
            return original_update_if_state(updated, expected_state)
        raced = True
        timed_out = replace(
            repo.get(record.id),
            status=SnapshotStatusRecord(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_timeout",
                last_transition_at=datetime.now(timezone.utc),
            ),
            updated_at=datetime.now(timezone.utc),
        )
        assert original_update_if_state(timed_out, expected_state)
        return False

    monkeypatch.setattr(repo, "update_if_state", recovery_wins_before_completion)
    service = _service(repo, runtime)
    try:
        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="late-image",
                team_id="team-test",
            ),
        )
        assert runtime.delete_calls == []
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "late-image"
    finally:
        service.close()
        repo.close()


def test_flux_recovery_promotes_timed_out_row_when_backend_ready(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-late-recovery", SnapshotState.FAILED, updated_at=old)
    record.status.reason = "snapshot_recovery_timeout"
    repo.create(record)

    class LateReadyRuntime(StubFluxRuntime):
        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            assert image is None
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="backend-late-image",
                team_id="team-test",
                reason="snapshot_runtime_ready",
            )

    service = _service(repo, LateReadyRuntime())
    try:
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "backend-late-image"
    finally:
        service.close()
        repo.close()


def test_late_ready_preserves_retryable_delete_when_cleanup_fails(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-late-delete-failure",
        SnapshotState.DELETING,
        updated_at=datetime.now(timezone.utc),
    )
    repo.create(record)
    record = repo.get(record.id)

    def fail_delete(snapshot_id, image=None, team_id=None) -> None:
        runtime.delete_calls.append((snapshot_id, image, team_id))
        raise RuntimeError("template manager unavailable")

    monkeypatch.setattr(runtime, "delete_snapshot", fail_delete)
    service = _service(repo, runtime)
    try:
        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="late-image",
                team_id="team-test",
            ),
        )
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.DELETING
        assert stored.restore_config.image == "late-image"
        assert stored.restore_config.team_id == "team-test"
        assert runtime.delete_calls == [(record.id, "late-image", "team-test")]
    finally:
        service.close()
        repo.close()


def test_transient_lookup_failure_does_not_block_later_recovery(tmp_path, monkeypatch) -> None:
    class FlakyRuntime(StubFluxRuntime):
        def __init__(self) -> None:
            super().__init__()
            self.lookup_attempts = 0

        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            self.lookup_attempts += 1
            if self.lookup_attempts == 1:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.CREATING,
                    reason="snapshot_recovery_lookup_unavailable",
                )
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="backend-image",
                team_id="team-test",
            )

    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = FlakyRuntime()
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-transient-lookup", SnapshotState.CREATING, updated_at=old)
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service.recover_unfinished_snapshots()
        pending = repo.get(record.id)
        assert pending is not None
        assert pending.status.state == SnapshotState.CREATING
        service.recover_unfinished_snapshots()
        stored = repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "backend-image"
        assert runtime.lookup_attempts == 2
    finally:
        service.close()
        repo.close()


def test_late_ready_still_cleans_when_preservation_row_is_deleted(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-preservation-delete-race",
        SnapshotState.DELETING,
        updated_at=datetime.now(timezone.utc),
    )
    repo.create(record)
    record = repo.get(record.id)

    def delete_before_preservation(updated, expected_state) -> bool:
        repo.delete(record.id, expected_version=record.metadata_version)
        return False

    monkeypatch.setattr(repo, "update_if_state", delete_before_preservation)
    service = _service(repo, runtime)
    try:
        service._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="late-image",
                team_id="team-test",
            ),
        )
        assert runtime.delete_calls == [(record.id, "late-image", "team-test")]
        assert repo.get(record.id) is None
    finally:
        service.close()
        repo.close()


def test_ambiguous_create_failure_keeps_acknowledged_operation_recoverable(tmp_path, monkeypatch) -> None:
    class AmbiguousRuntime(StubFluxRuntime):
        def create_snapshot(self, snapshot_id: str, sandbox_id: str):
            super().create_snapshot(snapshot_id, sandbox_id)
            raise RuntimeError("connection lost after backend acceptance")

        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_accepted",
            )

    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = AmbiguousRuntime()
    service = _service(repo, runtime)
    try:
        created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="ambiguous"))
        assert created.status.state == SnapshotState.CREATING.value
        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.CREATING
        assert runtime.create_calls == [(created.id, "sbx-001")]
    finally:
        service.close()
        repo.close()


def test_not_found_during_ambiguous_create_remains_recoverable(tmp_path, monkeypatch) -> None:
    class NotFoundThenReadyRuntime(StubFluxRuntime):
        def create_snapshot(self, snapshot_id: str, sandbox_id: str):
            super().create_snapshot(snapshot_id, sandbox_id)
            raise RuntimeError("connection lost before result publication")

        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            if not hasattr(self, "_published"):
                self._published = True
                return SnapshotRuntimeStatus(
                    state=SnapshotState.CREATING,
                    reason="snapshot_recovery_not_found",
                )
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image="published-image",
                team_id="team-test",
            )

    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = NotFoundThenReadyRuntime()
    service = _service(repo, runtime)
    try:
        created = service.create_snapshot("sbx-001", CreateSnapshotRequest(name="not-found-then-ready"))
        assert created.status.state == SnapshotState.CREATING.value
        service.recover_unfinished_snapshots()
        stored = repo.get(created.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.READY
        assert stored.restore_config.image == "published-image"
    finally:
        service.close()
        repo.close()


def test_late_failed_response_deletes_backend_metadata_without_image(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime = StubFluxRuntime()
    record = _record(
        "snap-late-failed-without-image",
        SnapshotState.DELETING,
        updated_at=datetime.now(timezone.utc),
    )
    repo.create(record)
    service = _service(repo, runtime)
    try:
        service._complete_snapshot(record, SnapshotRuntimeStatus(state=SnapshotState.FAILED))
        assert runtime.delete_calls == [(record.id, None, None)]
        assert repo.get(record.id) is None
    finally:
        service.close()
        repo.close()


def test_two_flux_services_do_not_duplicate_snapshot_creation(tmp_path) -> None:
    db_path = tmp_path / "shared.db"
    first_repo = SQLiteSnapshotRepository(db_path)
    second_repo = SQLiteSnapshotRepository(db_path)
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    record = _record("snap-shared-stale", SnapshotState.CREATING, updated_at=old)
    first_repo.create(record)
    first_runtime = StubFluxRuntime()
    second_runtime = StubFluxRuntime()
    first = _service(first_repo, first_runtime)
    second = _service(second_repo, second_runtime)
    try:
        first.recover_unfinished_snapshots()
        second.recover_unfinished_snapshots()
        stored = second_repo.get(record.id)
        assert stored is not None
        assert stored.status.state == SnapshotState.FAILED
        assert first_runtime.create_calls == []
        assert second_runtime.create_calls == []
    finally:
        first.close()
        second.close()
        first_repo.close()
        second_repo.close()


def test_factory_selects_flux_postgresql_service(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "factory.db")
    runtime = StubFluxRuntime()
    config = SimpleNamespace(
        store=SimpleNamespace(
            type="postgresql",
            postgresql=SimpleNamespace(snapshot_recovery_interval_seconds=15.0),
        ),
        runtime=SimpleNamespace(type="flux"),
        flux_sandbox=SimpleNamespace(timeout_seconds=20.0),
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.get_config",
        lambda: config,
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.create_snapshot_repository",
        lambda: repo,
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.create_snapshot_runtime",
        lambda *args, **kwargs: runtime,
    )

    class NoopThread:
        def __init__(self, *args, **kwargs) -> None:
            pass

        def start(self) -> None:
            pass

        def join(self) -> None:
            pass

    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    service = create_snapshot_service(StubSandboxService())
    try:
        assert isinstance(service, PostgreSQLFluxSnapshotService)
        assert service._recovery_stale_after_seconds == 60.0
    finally:
        service.close()
        repo.close()


def test_factory_keeps_default_persisted_service(monkeypatch, tmp_path) -> None:
    repo = SQLiteSnapshotRepository(tmp_path / "factory.db")
    runtime = StubFluxRuntime()
    config = SimpleNamespace(
        store=SimpleNamespace(type="sqlite"),
        runtime=SimpleNamespace(type="flux"),
        flux_sandbox=SimpleNamespace(timeout_seconds=20.0),
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.get_config",
        lambda: config,
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.create_snapshot_repository",
        lambda: repo,
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_service.create_snapshot_runtime",
        lambda *args, **kwargs: runtime,
    )
    service = create_snapshot_service(StubSandboxService())
    try:
        assert isinstance(service, PersistedSnapshotService)
        assert not isinstance(service, PostgreSQLFluxSnapshotService)
    finally:
        service.close()
        repo.close()


def test_flux_recovery_pages_timed_out_rows_without_skipping(tmp_path, monkeypatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.snapshot_service.Thread", NoopThread)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    old = datetime.now(timezone.utc) - timedelta(seconds=120)
    for index in range(205):
        record = _record(f"snap-timeout-{index:03d}", SnapshotState.FAILED, updated_at=old)
        record.status.reason = "snapshot_recovery_timeout"
        repo.create(record)

    class AllReadyRuntime(StubFluxRuntime):
        def inspect_snapshot(self, snapshot_id: str, image: str | None = None) -> SnapshotRuntimeStatus:
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=f"backend-{snapshot_id}",
                reason="snapshot_runtime_ready",
            )

    service = _service(repo, AllReadyRuntime())
    try:
        service.recover_unfinished_snapshots()
        for index in range(205):
            stored = repo.get(f"snap-timeout-{index:03d}")
            assert stored is not None
            assert stored.status.state == SnapshotState.READY
            assert stored.restore_config.image == f"backend-snap-timeout-{index:03d}"
    finally:
        service.close()
        repo.close()
