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

"""
Snapshot service orchestration for server-managed snapshot resources.

The preferred path is to persist the snapshot record and, when supported by the
runtime, complete snapshot creation inline so the repository reaches a terminal
state within the request lifecycle.
"""

from __future__ import annotations

from abc import ABC, abstractmethod
from concurrent.futures import Future, ThreadPoolExecutor
from datetime import datetime, timezone
import logging
from math import ceil
from threading import Event, Thread
from uuid import uuid4

from fastapi import HTTPException, status

from opensandbox_server.api.schema import (
    CreateSnapshotRequest,
    ListSnapshotsRequest,
    ListSnapshotsResponse,
    PaginationInfo,
    Snapshot,
    SnapshotStatus,
)
from opensandbox_server.config import get_config
from opensandbox_server.repositories.snapshots.factory import get_snapshot_repository
from opensandbox_server.services.constants import SnapshotErrorCodes
from opensandbox_server.services.snapshot_runtime import (
    NoopSnapshotRuntime,
    SnapshotRuntime,
    SnapshotRuntimeStatus,
)
from opensandbox_server.services.snapshot_runtime_factory import create_snapshot_runtime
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

logger = logging.getLogger(__name__)
SNAPSHOT_RECOVERY_PAGE_SIZE = 200
SNAPSHOT_WORKER_MAX_WORKERS = 2


class SnapshotService(ABC):
    """
    Abstract service interface for snapshot lifecycle operations.
    """

    @abstractmethod
    def create_snapshot(self, sandbox_id: str, request: CreateSnapshotRequest) -> Snapshot:
        pass

    @abstractmethod
    def list_snapshots(self, request: ListSnapshotsRequest) -> ListSnapshotsResponse:
        pass

    @abstractmethod
    def get_snapshot(self, snapshot_id: str) -> Snapshot:
        pass

    @abstractmethod
    def delete_snapshot(self, snapshot_id: str) -> None:
        pass

    def close(self) -> None:
        """
        Release resources owned by the snapshot service.
        """


class PersistedSnapshotService(SnapshotService):
    """
    Snapshot service backed by the configured repository.
    """

    def __init__(
        self,
        snapshot_repository: SnapshotRepository,
        sandbox_service,
        snapshot_runtime: SnapshotRuntime | None = None,
        snapshot_executor=None,
        *,
        recover_unfinished_snapshots: bool = True,
    ) -> None:
        self._snapshot_repository = snapshot_repository
        self._sandbox_service = sandbox_service
        self._snapshot_runtime = snapshot_runtime or NoopSnapshotRuntime()
        self._snapshot_executor = snapshot_executor or ThreadPoolExecutor(
            max_workers=SNAPSHOT_WORKER_MAX_WORKERS,
            thread_name_prefix="snapshot-create",
        )
        if recover_unfinished_snapshots:
            self.recover_unfinished_snapshots()

    def create_snapshot(self, sandbox_id: str, request: CreateSnapshotRequest) -> Snapshot:
        # FluxSandboxService.get_sandbox is async; use get_sandbox_sync if available
        # (for use in sync ThreadPoolExecutor contexts).
        if hasattr(self._sandbox_service, 'get_sandbox_sync'):
            sandbox = self._sandbox_service.get_sandbox_sync(sandbox_id)
        else:
            sandbox = self._sandbox_service.get_sandbox(sandbox_id)
        self._ensure_source_sandbox_running(sandbox)

        if not self._snapshot_runtime.supports_create_snapshot():
            raise HTTPException(
                status_code=status.HTTP_501_NOT_IMPLEMENTED,
                detail={
                    "code": "SNAPSHOT::NOT_IMPLEMENTED",
                    "message": self._snapshot_runtime.create_snapshot_unsupported_message(),
                },
            )

        now = datetime.now(timezone.utc)
        record = SnapshotRecord(
            id=str(uuid4()),
            source_sandbox_id=sandbox_id,
            name=request.name,
            restore_config=self._default_restore_config(),
            status=SnapshotStatusRecord(
                state=SnapshotState.CREATING,
                reason="snapshot_accepted",
                message="Snapshot creation accepted.",
                last_transition_at=now,
            ),
            created_at=now,
            updated_at=now,
        )
        self._snapshot_repository.create(record)

        # Create the snapshot synchronously so the response carries the final
        # state and image (the runtime returns a terminal SnapshotRuntimeStatus).
        try:
            runtime_status = self._snapshot_runtime.create_snapshot(
                record.id,
                record.source_sandbox_id,
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception(
                "Failed to create snapshot %s from sandbox %s: %s",
                record.id,
                record.source_sandbox_id,
                exc,
            )
            runtime_status = SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_failed",
                message=str(exc),
            )

        if runtime_status is None:
            runtime_status = SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_missing_result",
                message="Snapshot runtime did not return a final status.",
            )

        if runtime_status.state == SnapshotState.FAILED and runtime_status.reason == "snapshot_runtime_failed":
            runtime_status = self._inspect_runtime_failure(record, runtime_status)

        self._complete_snapshot(record, runtime_status)

        # Re-read the record to return the persisted final state with image.
        final_record = self._snapshot_repository.get(record.id)
        if final_record is None:
            final_record = record
        return self._to_snapshot_response(final_record)

    def _inspect_runtime_failure(
        self,
        record: SnapshotRecord,
        failure: SnapshotRuntimeStatus,
    ) -> SnapshotRuntimeStatus:
        return failure

    def _should_reconcile_late_ready(self, record: SnapshotRecord) -> bool:
        return record.status.reason == "snapshot_recovery_timeout"

    def _should_delete_without_image(self) -> bool:
        return False

    def list_snapshots(self, request: ListSnapshotsRequest) -> ListSnapshotsResponse:
        pagination = request.pagination or self._default_pagination()
        result = self._snapshot_repository.list(
            SnapshotListQuery(
                page=pagination.page,
                page_size=pagination.page_size,
                source_sandbox_id=request.filter.sandbox_id,
                states=request.filter.state or [],
            )
        )

        total_pages = ceil(result.total_items / pagination.page_size) if result.total_items > 0 else 0
        return ListSnapshotsResponse(
            items=[self._to_snapshot_response(item) for item in result.items],
            pagination=PaginationInfo(
                page=pagination.page,
                pageSize=pagination.page_size,
                totalItems=result.total_items,
                totalPages=total_pages,
                hasNextPage=pagination.page < total_pages,
            ),
        )

    def get_snapshot(self, snapshot_id: str) -> Snapshot:
        record = self._snapshot_repository.get(snapshot_id)
        if record is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": "SNAPSHOT::NOT_FOUND",
                    "message": f"Snapshot {snapshot_id} not found",
                },
            )
        return self._to_snapshot_response(record)

    def delete_snapshot(self, snapshot_id: str) -> None:
        record = self._snapshot_repository.get(snapshot_id)
        if record is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": "SNAPSHOT::NOT_FOUND",
                    "message": f"Snapshot {snapshot_id} not found",
                },
            )

        if record.status.state == SnapshotState.CREATING:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": "SNAPSHOT::INVALID_STATE",
                    "message": f"Snapshot {snapshot_id} is still being created and cannot be deleted",
                },
            )

        if record.status.state != SnapshotState.DELETING:
            record = self._mark_snapshot_deleting(record)
            if record is None:
                return

        # team_id is an E2B/flux-specific parameter; only the FluxSnapshotRuntime
        # accepts it. Docker/K8s runtimes keep the original delete_snapshot
        # signature and would raise TypeError if team_id were passed. We
        # conditionally pass it via kwargs only when it is set.
        kwargs = {"image": record.restore_config.image}
        if record.restore_config.team_id:
            kwargs["team_id"] = record.restore_config.team_id
        self._snapshot_runtime.delete_snapshot(
            snapshot_id,
            **kwargs,
        )
        self._snapshot_repository.delete(snapshot_id)

    def close(self) -> None:
        """
        Stop accepting new snapshot work and wait for in-flight workers.
        """
        self._snapshot_executor.shutdown(wait=True)

    @staticmethod
    def _default_restore_config():
        return SnapshotRestoreConfig(image=None)

    @staticmethod
    def _default_pagination():
        from opensandbox_server.api.schema import PaginationRequest

        return PaginationRequest()

    def _mark_snapshot_deleting(self, record: SnapshotRecord) -> SnapshotRecord | None:
        now = datetime.now(timezone.utc)
        deleting_record = SnapshotRecord(
            id=record.id,
            source_sandbox_id=record.source_sandbox_id,
            name=record.name,
            description=record.description,
            restore_config=record.restore_config,
            status=SnapshotStatusRecord(
                state=SnapshotState.DELETING,
                reason="snapshot_delete_requested",
                message="Snapshot deletion requested.",
                last_transition_at=now,
            ),
            created_at=record.created_at,
            updated_at=now,
        )
        if self._snapshot_repository.update_if_state(
            deleting_record,
            record.status.state,
        ):
            return deleting_record

        current_record = self._snapshot_repository.get(record.id)
        if current_record is None:
            return None
        if current_record.status.state == SnapshotState.DELETING:
            return current_record

        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": "SNAPSHOT::INVALID_STATE",
                "message": f"Snapshot {record.id} changed state and cannot be deleted",
            },
        )

    def _create_snapshot_worker(self, record: SnapshotRecord) -> None:
        try:
            runtime_status = self._snapshot_runtime.create_snapshot(
                record.id,
                record.source_sandbox_id,
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception(
                "Failed to create snapshot %s from sandbox %s: %s",
                record.id,
                record.source_sandbox_id,
                exc,
            )
            runtime_status = SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_failed",
                message=str(exc),
            )
            self._complete_snapshot(record, runtime_status)
            return

        if runtime_status is None:
            runtime_status = SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_missing_result",
                message="Snapshot runtime did not return a final status.",
            )

        self._complete_snapshot(record, runtime_status)

    def _log_worker_failure(self, future: Future) -> None:
        try:
            future.result()
        except Exception as exc:  # noqa: BLE001
            logger.exception("Snapshot worker exited unexpectedly: %s", exc)

    def _complete_snapshot(self, record: SnapshotRecord, runtime_status) -> None:
        current_record = self._snapshot_repository.get(record.id)
        if current_record is None:
            self._cleanup_runtime_artifact(
                record.id,
                runtime_status.image,
                team_id=runtime_status.team_id,
            )
            return

        if current_record.status.state == SnapshotState.CREATING:
            updated = self._build_runtime_status_record(current_record, runtime_status)
            if updated is None:
                return

            updated_applied = self._snapshot_repository.update_if_state(
                updated,
                SnapshotState.CREATING,
            )
            if updated_applied:
                return

            # Recovery or deletion may have won between the first read and the
            # CAS. Re-read before deciding what to do with a late artifact;
            # skipping this second read leaks the image carried by this result.
            logger.info(
                "Snapshot %s was already transitioned before worker completion; reconciling late result",
                current_record.id,
            )
            current_record = self._snapshot_repository.get(record.id)
            if current_record is None:
                self._cleanup_runtime_artifact(
                    record.id,
                    runtime_status.image,
                    team_id=runtime_status.team_id,
                )
                return

        is_late_ready_after_failure = (
            current_record.status.state == SnapshotState.FAILED
            and runtime_status.state == SnapshotState.READY
            and self._should_reconcile_late_ready(current_record)
        )
        if is_late_ready_after_failure:
            # The runtime produced a real artifact after the local recovery
            # row timed out. Adopt the result instead of deleting it: deleting
            # turns a successful backend snapshot into an orphan and loses the
            # only handle the caller could reuse.
            updated = self._build_runtime_status_record(current_record, runtime_status)
            if updated is not None and self._snapshot_repository.update_if_state(
                updated,
                SnapshotState.FAILED,
            ):
                logger.info(
                    "Snapshot %s adopted a late Ready result after recovery timeout",
                    current_record.id,
                )
                return
            # A concurrent writer changed the row. Re-read: another worker may
            # have adopted the artifact already (READY), or deletion may own it.
            current_record = self._snapshot_repository.get(record.id)
            if current_record is None:
                self._cleanup_runtime_artifact(
                    record.id,
                    runtime_status.image,
                    team_id=runtime_status.team_id,
                )
                return
            if current_record.status.state != SnapshotState.DELETING:
                return

        if current_record.status.state != SnapshotState.DELETING:
            return

        current_record = self._preserve_runtime_artifact(current_record, runtime_status)
        if current_record is None:
            return

        cleaned = self._cleanup_runtime_artifact(
            current_record.id,
            runtime_status.image or current_record.restore_config.image,
            team_id=current_record.restore_config.team_id or runtime_status.team_id,
        )
        if cleaned and current_record.status.state == SnapshotState.DELETING:
            self._snapshot_repository.delete(current_record.id)

    def _preserve_runtime_artifact(
        self,
        record: SnapshotRecord,
        runtime_status,
    ) -> SnapshotRecord | None:
        current = record
        for _ in range(3):
            image = runtime_status.image or current.restore_config.image
            team_id = current.restore_config.team_id or runtime_status.team_id
            if not image:
                return current
            if current.restore_config.image == image and current.restore_config.team_id == team_id:
                return current

            updated = SnapshotRecord(
                id=current.id,
                source_sandbox_id=current.source_sandbox_id,
                name=current.name,
                description=current.description,
                restore_config=SnapshotRestoreConfig(image=image, team_id=team_id),
                status=current.status,
                created_at=current.created_at,
                updated_at=datetime.now(timezone.utc),
            )
            if self._snapshot_repository.update_if_state(updated, current.status.state):
                return updated

            latest = self._snapshot_repository.get(record.id)
            if latest is None:
                # Another replica removed the metadata, but this response still
                # carries the artifact handle and must not skip cleanup.
                return updated
            if latest.status.state == SnapshotState.READY:
                # Another worker adopted the artifact for normal use.
                return None
            if latest.status.state not in {SnapshotState.DELETING, SnapshotState.FAILED}:
                return None
            current = latest

        return current

    def recover_unfinished_snapshots(self) -> None:
        # Collect the whole non-terminal set before changing any row. Offset
        # pagination while adopting/deleting shifts later rows into an earlier
        # page and skips them; transitions after collection cannot skip a row.
        records = []
        page = 1
        while True:
            result = self._snapshot_repository.list(
                SnapshotListQuery(
                    page=page,
                    page_size=SNAPSHOT_RECOVERY_PAGE_SIZE,
                    states=[SnapshotState.CREATING.value, SnapshotState.DELETING.value],
                )
            )
            records.extend(result.items)
            if len(result.items) < SNAPSHOT_RECOVERY_PAGE_SIZE:
                break
            page += 1

        for record in records:
            try:
                self._recover_unfinished_snapshot(record)
            except Exception as exc:  # noqa: BLE001
                logger.warning(
                    "Failed to recover unfinished snapshot %s: %s",
                    record.id,
                    exc,
                    exc_info=True,
                )
                failed_status = SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_recovery_failed",
                    message=f"Failed to recover unfinished snapshot: {exc}",
                )
                self._complete_snapshot(record, failed_status)

    def _recover_unfinished_snapshot(self, record: SnapshotRecord) -> bool:
        if record.status.state == SnapshotState.CREATING:
            runtime_status = self._snapshot_runtime.inspect_snapshot(
                record.id,
                image=record.restore_config.image,
            )
            if runtime_status.state == SnapshotState.CREATING:
                future = self._snapshot_executor.submit(
                    self._create_snapshot_worker,
                    record,
                )
                future.add_done_callback(self._log_worker_failure)
                return False
            self._complete_snapshot(record, runtime_status)
            return True

        if record.status.state == SnapshotState.DELETING:
            try:
                kwargs = {"image": record.restore_config.image}
                if record.restore_config.team_id:
                    kwargs["team_id"] = record.restore_config.team_id
                self._snapshot_runtime.delete_snapshot(record.id, **kwargs)
            except Exception as exc:  # noqa: BLE001
                logger.warning(
                    "Failed to recover deleting snapshot %s: %s",
                    record.id,
                    exc,
                    exc_info=True,
                )
                return False

            self._snapshot_repository.delete(record.id)
            return True

        return False

    def _build_runtime_status_record(
        self,
        record: SnapshotRecord,
        runtime_status,
    ) -> SnapshotRecord | None:
        now = datetime.now(timezone.utc)
        if runtime_status.state == SnapshotState.READY:
            if not runtime_status.image:
                return SnapshotRecord(
                    id=record.id,
                    source_sandbox_id=record.source_sandbox_id,
                    name=record.name,
                    description=record.description,
                    restore_config=record.restore_config,
                    status=SnapshotStatusRecord(
                        state=SnapshotState.FAILED,
                        reason="snapshot_runtime_missing_image",
                        message="Runtime reported Ready without a snapshot image.",
                        last_transition_at=now,
                    ),
                    created_at=record.created_at,
                    updated_at=now,
                )

            return SnapshotRecord(
                id=record.id,
                source_sandbox_id=record.source_sandbox_id,
                name=record.name,
                description=record.description,
                restore_config=SnapshotRestoreConfig(image=runtime_status.image, team_id=runtime_status.team_id),
                status=SnapshotStatusRecord(
                    state=SnapshotState.READY,
                    reason=runtime_status.reason,
                    message=runtime_status.message,
                    last_transition_at=now,
                ),
                created_at=record.created_at,
                updated_at=now,
            )

        if runtime_status.state == SnapshotState.FAILED:
            return SnapshotRecord(
                id=record.id,
                source_sandbox_id=record.source_sandbox_id,
                name=record.name,
                description=record.description,
                restore_config=SnapshotRestoreConfig(
                    image=runtime_status.image or record.restore_config.image,
                    team_id=runtime_status.team_id or record.restore_config.team_id,
                ),
                status=SnapshotStatusRecord(
                    state=SnapshotState.FAILED,
                    reason=runtime_status.reason,
                    message=runtime_status.message,
                    last_transition_at=now,
                ),
                created_at=record.created_at,
                updated_at=now,
            )

        return None

    def _cleanup_runtime_artifact(
        self,
        snapshot_id: str,
        image: str | None,
        *,
        team_id: str | None = None,
    ) -> bool:
        if not image and not self._should_delete_without_image():
            return True

        try:
            kwargs = {"image": image}
            if team_id:
                kwargs["team_id"] = team_id
            self._snapshot_runtime.delete_snapshot(snapshot_id, **kwargs)
        except Exception as exc:  # noqa: BLE001
            logger.warning(
                "Failed to cleanup snapshot artifact for %s: %s",
                snapshot_id,
                exc,
                exc_info=True,
            )
            return False
        return True

    @staticmethod
    def _ensure_source_sandbox_running(sandbox) -> None:
        state = PersistedSnapshotService._sandbox_state(sandbox)
        if state == "Running":
            return

        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": SnapshotErrorCodes.INVALID_SOURCE_STATE,
                "message": "Snapshot can only be created from a Running sandbox.",
            },
        )

    @staticmethod
    def _sandbox_state(sandbox) -> str | None:
        if isinstance(sandbox, dict):
            status_value = sandbox.get("status")
            if isinstance(status_value, dict):
                return status_value.get("state")
            return getattr(status_value, "state", None)

        status_value = getattr(sandbox, "status", None)
        if isinstance(status_value, dict):
            return status_value.get("state")
        return getattr(status_value, "state", None)

    @staticmethod
    def _to_snapshot_response(record: SnapshotRecord) -> Snapshot:
        return Snapshot(
            id=record.id,
            sandboxId=record.source_sandbox_id,
            name=record.name,
            image=record.restore_config.image,
            teamId=record.restore_config.team_id,
            status=SnapshotStatus(
                state=record.status.state.value,
                reason=record.status.reason,
                message=record.status.message,
                lastTransitionAt=record.status.last_transition_at,
            ),
            createdAt=record.created_at,
        )


class PostgreSQLFluxSnapshotService(PersistedSnapshotService):
    """Recover Flux snapshots through their caller-owned snapshot UUID.

    Fresh records are left alone while the owning request is in flight. Once a
    record is stale, SandboxSched is queried before failing it: a completed
    result is adopted without replaying creation, acknowledged operations and
    transient lookup errors remain pending, and missing or unsupported results
    keep the original fail-closed timeout behavior.
    """

    def __init__(
        self,
        snapshot_repository: SnapshotRepository,
        sandbox_service,
        snapshot_runtime: SnapshotRuntime,
        *,
        recovery_interval_seconds: float,
        recovery_stale_after_seconds: float,
        snapshot_executor=None,
    ) -> None:
        if recovery_interval_seconds <= 0:
            raise ValueError("recovery_interval_seconds must be greater than zero")
        if recovery_stale_after_seconds <= 0:
            raise ValueError("recovery_stale_after_seconds must be greater than zero")
        self._recovery_interval_seconds = recovery_interval_seconds
        self._recovery_stale_after_seconds = recovery_stale_after_seconds
        self._recovery_stop = Event()
        super().__init__(
            snapshot_repository,
            sandbox_service,
            snapshot_runtime=snapshot_runtime,
            snapshot_executor=snapshot_executor,
            recover_unfinished_snapshots=False,
        )
        self._recovery_thread = Thread(
            target=self._run_recovery_loop,
            name="postgresql-flux-snapshot-recovery",
            daemon=True,
        )
        self._recovery_thread.start()

    def close(self) -> None:
        self._recovery_stop.set()
        self._recovery_thread.join()
        super().close()

    def _run_recovery_loop(self) -> None:
        while not self._recovery_stop.is_set():
            try:
                self.recover_unfinished_snapshots()
            except Exception as exc:  # noqa: BLE001
                logger.warning(
                    "PostgreSQL Flux snapshot recovery scan failed: %s",
                    exc,
                    exc_info=True,
                )
            self._recovery_stop.wait(self._recovery_interval_seconds)

    def _should_reconcile_late_ready(self, record: SnapshotRecord) -> bool:
        return True

    def _should_delete_without_image(self) -> bool:
        return True

    def _inspect_runtime_failure(
        self,
        record: SnapshotRecord,
        failure: SnapshotRuntimeStatus,
    ) -> SnapshotRuntimeStatus:
        try:
            inspected = self._snapshot_runtime.inspect_snapshot(record.id)
        except Exception:  # noqa: BLE001
            logger.warning("Unable to inspect failed Flux create %s", record.id, exc_info=True)
            return failure
        if inspected.state in {SnapshotState.READY, SnapshotState.FAILED}:
            return inspected
        if inspected.reason in {
            "snapshot_accepted",
            "snapshot_recovery_lookup_unavailable",
            "snapshot_recovery_not_found",
        }:
            return inspected
        return failure

    def recover_unfinished_snapshots(self) -> None:
        super().recover_unfinished_snapshots()
        self._recover_timed_out_snapshots()

    def _recover_timed_out_snapshots(self) -> None:
        """Adopt a backend Ready that arrived after a local recovery timeout.

        A timeout is a local verdict, not proof that SandboxSched failed. Scan
        only rows carrying that reason and promote a confirmed backend Ready;
        every other FAILED reason stays terminal.
        """
        records = []
        page = 1
        while True:
            result = self._snapshot_repository.list(
                SnapshotListQuery(
                    page=page,
                    page_size=SNAPSHOT_RECOVERY_PAGE_SIZE,
                    states=[SnapshotState.FAILED.value],
                    reasons=["snapshot_recovery_timeout"],
                )
            )
            records.extend(result.items)
            if len(result.items) < SNAPSHOT_RECOVERY_PAGE_SIZE:
                break
            page += 1

        for record in records:
            try:
                runtime_status = self._snapshot_runtime.inspect_snapshot(record.id)
            except Exception:  # noqa: BLE001
                logger.warning(
                    "Unable to inspect timed-out Flux snapshot %s",
                    record.id,
                    exc_info=True,
                )
                continue
            if runtime_status.state == SnapshotState.READY and runtime_status.image:
                self._complete_snapshot(record, runtime_status)

    def _recover_unfinished_snapshot(self, record: SnapshotRecord) -> bool:
        if record.status.state != SnapshotState.CREATING:
            return super()._recover_unfinished_snapshot(record)

        runtime_status = self._snapshot_runtime.inspect_snapshot(
            record.id,
            image=record.restore_config.image,
        )
        if runtime_status.state != SnapshotState.CREATING:
            self._complete_snapshot(record, runtime_status)
            return True

        updated_at = record.updated_at
        if updated_at.tzinfo is None:
            updated_at = updated_at.replace(tzinfo=timezone.utc)
        age_seconds = (datetime.now(timezone.utc) - updated_at).total_seconds()
        if age_seconds < self._recovery_stale_after_seconds:
            return False
        if runtime_status.reason in {"snapshot_accepted", "snapshot_recovery_lookup_unavailable"}:
            # An acknowledged operation publishes its terminal result through
            # SandboxSched. A transient lookup failure is retried as well;
            # neither is evidence that the backend result is permanently lost.
            return False

        self._complete_snapshot(
            record,
            SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_timeout",
                message=(
                    "Snapshot creation did not publish a completed backend result within "
                    "the Flux recovery window. It was not retried automatically; "
                    "retry the snapshot request."
                ),
            ),
        )
        return True


def create_snapshot_service(sandbox_service) -> SnapshotService:
    """
    Build the default persisted snapshot service.
    """
    active_config = get_config()
    snapshot_runtime: SnapshotRuntime = create_snapshot_runtime(
        active_config,
        docker_client=getattr(sandbox_service, "docker_client", None),
    )
    repository = get_snapshot_repository()

    if active_config.store.type == "postgresql" and active_config.runtime.type == "flux":
        flux_timeout_seconds = (
            active_config.flux_sandbox.timeout_seconds
            if active_config.flux_sandbox is not None
            else 15.0
        )
        return PostgreSQLFluxSnapshotService(
            snapshot_repository=repository,
            sandbox_service=sandbox_service,
            snapshot_runtime=snapshot_runtime,
            recovery_interval_seconds=(
                active_config.store.postgresql.snapshot_recovery_interval_seconds
            ),
            recovery_stale_after_seconds=max(60.0, flux_timeout_seconds * 2),
        )

    return PersistedSnapshotService(
        snapshot_repository=repository,
        sandbox_service=sandbox_service,
        snapshot_runtime=snapshot_runtime,
    )


__all__ = [
    "SnapshotService",
    "PersistedSnapshotService",
    "PostgreSQLFluxSnapshotService",
    "create_snapshot_service",
    "SNAPSHOT_WORKER_MAX_WORKERS",
]
