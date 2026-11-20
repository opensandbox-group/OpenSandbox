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

"""
Snapshot service orchestration for server-managed snapshot resources.

Fast, idempotent-submit runtimes (Kubernetes CR create, fsb submit) create
the runtime object before the snapshot row is persisted; slow runtimes
(Docker commit) persist first and create via the async worker pool.

Status converges asynchronously, mirroring the template catalog pattern:
a runtime status watch (when available) reacts to terminal transitions and
updates rows directly, and every read re-checks non-terminal rows against the
runtime so convergence never depends on the watch alone. Runtimes without a
change stream (Docker) complete inline as before.
"""

from __future__ import annotations

from abc import ABC, abstractmethod
from concurrent.futures import Future, ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from dataclasses import replace
import logging
from threading import Event, Lock, Thread
import time
from uuid import uuid4
from threading import Event, Lock, Thread

from fastapi import HTTPException, status

from opensandbox_server.api.schema import (
    CreateSnapshotRequest,
    ListSnapshotsRequest,
    ListSnapshotsResponse,
    Snapshot,
    SnapshotArtifactInfo,
    SnapshotStatus,
    WarmSnapshotRequest,
    SnapshotWarmResponse,
)
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.services.constants import SnapshotErrorCodes
from opensandbox_server.services.helpers import build_pagination_info
from opensandbox_server.services.snapshot_runtime import (
    SNAPSHOT_CREATE_CONFLICT_REASON,
    SNAPSHOT_CREATE_SOURCE_UID_MISMATCH_REASON,
    SNAPSHOT_MODE_FULL,
    SNAPSHOT_MODE_ROOTFS_ONLY,
    SNAPSHOT_PUBLISHING_REASON,
    NoopSnapshotRuntime,
    SnapshotCreateSpec,
    SnapshotRuntime,
    SnapshotRuntimePreflightError,
    SnapshotRuntimeStatus,
    SnapshotSubmissionIdentity,
    SnapshotRuntimeUnavailable,
)
from opensandbox_server.services.snapshot_runtime_factory import create_snapshot_runtime
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_repository import (
    SnapshotListQuery,
    SnapshotRepository,
)
from opensandbox_server.services.snapshot_submission import reconcile_submission

logger = logging.getLogger(__name__)
SNAPSHOT_RECOVERY_PAGE_SIZE = 200
SNAPSHOT_WORKER_MAX_WORKERS = 2
SNAPSHOT_RECONCILE_INTERVAL_SECONDS = 5.0


class SnapshotService(ABC):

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

    def warm_snapshot(self, snapshot_id: str, request: WarmSnapshotRequest) -> SnapshotWarmResponse:
        raise HTTPException(status_code=501, detail={"code": "CAPABILITY_NOT_SUPPORTED", "message": "Snapshot prewarming is unavailable."})

    def get_snapshot_warm(self, snapshot_id: str) -> SnapshotWarmResponse:
        raise HTTPException(status_code=501, detail={"code": "CAPABILITY_NOT_SUPPORTED", "message": "Snapshot prewarming is unavailable."})

    def close(self) -> None:
        """
        Release resources owned by the snapshot service.
        """

    def start_reconcile(self) -> None:
        """Start optional background runtime reconciliation."""


class PersistedSnapshotService(SnapshotService):
    """
    Snapshot service backed by the configured repository.
    """

    _preserve_deleting_on_cleanup_failure = False

    def __init__(
        self,
        snapshot_repository: SnapshotRepository,
        sandbox_service,
        snapshot_runtime: SnapshotRuntime | None = None,
        snapshot_executor=None,
        *,
        recover_unfinished_snapshots: bool = True,
        reconcile_interval_seconds: float = SNAPSHOT_RECONCILE_INTERVAL_SECONDS,
    ) -> None:
        self._snapshot_repository = snapshot_repository
        # Snapshot routes and recovery use synchronous runtime calls. The
        # lifecycle factory wraps Docker/Kubernetes for async API handlers.
        self._sandbox_service = (
            sandbox_service.inner
            if isinstance(sandbox_service, AsyncSandboxServiceAdapter)
            else sandbox_service
        )
        self._snapshot_runtime = snapshot_runtime or NoopSnapshotRuntime()
        if reconcile_interval_seconds <= 0:
            raise ValueError("reconcile_interval_seconds must be positive")
        self._reconcile_interval_seconds = reconcile_interval_seconds
        self._reconcile_stop = Event()
        self._reconcile_lock = Lock()
        self._submissions_lock = Lock()
        self._submitting_snapshots: set[str] = set()
        self._reconcile_thread = None
        self._reconcile_page = 1
        self._snapshot_executor = snapshot_executor or ThreadPoolExecutor(
            max_workers=SNAPSHOT_WORKER_MAX_WORKERS,
            thread_name_prefix="snapshot-create",
        )
        self._inflight_snapshot_ids: set[str] = set()
        self._active_create_rpc_ids: set[str] = set()
        self._retiring_cr_ids: set[str] = set()
        self._active_delete_counts: dict[str, int] = {}
        self._inflight_lock = Lock()
        self._pending_worker_results: dict[str, SnapshotRuntimeStatus] = {}
        register_snapshot_revalidator(self._snapshot_repository, self.sync_snapshot_record)
        if recover_unfinished_snapshots:
            self.recover_unfinished_snapshots()

    def warm_snapshot(self, snapshot_id: str, request: WarmSnapshotRequest) -> SnapshotWarmResponse:
        from opensandbox_server.services.snapshot_warm import public_warm
        return SnapshotWarmResponse.model_validate(public_warm(self, snapshot_id, request))

    def get_snapshot_warm(self, snapshot_id: str) -> SnapshotWarmResponse:
        from opensandbox_server.services.snapshot_warm import public_warm
        return SnapshotWarmResponse.model_validate(public_warm(self, snapshot_id))

    def create_snapshot(self, sandbox_id: str, request: CreateSnapshotRequest) -> Snapshot:
        # FluxSandboxService.get_sandbox is async; use get_sandbox_sync if available
        # (for use in sync ThreadPoolExecutor contexts).
        get_sandbox_sync = getattr(self._sandbox_service, "get_sandbox_sync", None)
        if get_sandbox_sync is not None:
            sandbox = get_sandbox_sync(sandbox_id)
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

        snapshot_type = self._resolve_snapshot_type(request)
        create_spec = (
            SnapshotCreateSpec(snapshot_type=snapshot_type)
            if snapshot_type is not None
            else None
        )

        now = datetime.now(timezone.utc)
        record = SnapshotRecord(
            id=str(uuid4()),
            source_sandbox_id=sandbox_id,
            namespace=namespace,
            name=request.name,
            snapshot_type=snapshot_type or SnapshotType.ROOTFS,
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
        prepare_submission = getattr(self._snapshot_runtime, "prepare_snapshot_submission", None)
        if callable(prepare_submission):
            record = replace(record, submission=prepare_submission(
                record.id, deadline=now + timedelta(minutes=15),
            ))
        with self._submissions_lock:
            self._submitting_snapshots.add(record.id)
        try:
            record = self._snapshot_repository.create(record)
            return self._submit_snapshot(record, create_spec)
        finally:
            with self._submissions_lock:
                self._submitting_snapshots.discard(record.id)

    def _submit_snapshot(self, record: SnapshotRecord, create_spec: SnapshotCreateSpec | None) -> Snapshot:

        if record.submission is not None:
            if record.metadata_version is None:
                raise ValueError("Submission requires a persisted metadata version")
            create_spec = replace(
                create_spec or SnapshotCreateSpec(snapshot_type=record.snapshot_type),
                submission_identity=SnapshotSubmissionIdentity(
                    metadata_uid=record.metadata_version.uid, token=record.submission.token,
                    runtime_name=record.submission.runtime_name,
                ),
            )

        # Create the snapshot synchronously so the response carries the final
        # state and image (the runtime returns a terminal SnapshotRuntimeStatus).
        # ``spec`` is only forwarded for typed (VM) requests so Rootfs runtimes
        # keep their original two-argument contract.
        create_kwargs = {"spec": create_spec} if create_spec is not None else {}
        try:
            runtime_status = self._snapshot_runtime.create_snapshot(
                record.id,
                record.source_sandbox_id,
                **create_kwargs,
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

        self._complete_snapshot(record, runtime_status, allow_initial_identity=True)

        # Re-read the record to return the persisted final state with image.
        final_record = self._snapshot_repository.get(record.id)
        if final_record is None:
            final_record = record
        elif final_record.submission is not None:
            final_record = self._reconcile_vm_snapshot(final_record) or final_record
        return self._to_snapshot_response(final_record)

    def _create_snapshot_synchronously(self, record: SnapshotRecord) -> SnapshotRecord:
        """Create the runtime object first, then persist the row."""
        try:
            runtime_status = self._snapshot_runtime.create_snapshot(
                record.id,
                record.source_sandbox_id,
                namespace=record.namespace,
                mode=record.mode,
            )
        except Exception as exc:  # noqa: BLE001 - surfaced to the caller
            logger.exception(
                f"Failed to create snapshot {record.id} from sandbox "
                f"{record.source_sandbox_id}: {exc}"
            )
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SnapshotErrorCodes.RUNTIME_CREATE_FAILED,
                    "message": f"Failed to create snapshot runtime object: {exc}",
                },
            ) from exc

        if runtime_status is None or runtime_status.state == SnapshotState.FAILED:
            reason = runtime_status.reason if runtime_status is not None else None
            message = (
                runtime_status.message
                if runtime_status is not None
                else "Snapshot runtime did not accept the creation."
            )
            if reason == SNAPSHOT_CREATE_CONFLICT_REASON:
                # Re-entry fence: the source sandbox is already held by
                # another snapshot's dump window. Nothing was persisted.
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": SnapshotErrorCodes.RUNTIME_CREATE_CONFLICT,
                        "message": message,
                    },
                )
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SnapshotErrorCodes.RUNTIME_CREATE_FAILED,
                    "message": (
                        f"Snapshot runtime rejected creation ({reason}): {message}"
                        if reason
                        else f"Snapshot runtime rejected creation: {message}"
                    ),
                },
            )

        if runtime_status.resource_limits:
            record.restore_config.limits = dict(runtime_status.resource_limits)
        if runtime_status.runtime_envs is not None:
            record.restore_config.runtime_envs = dict(runtime_status.runtime_envs)
        record.restore_config.execd_auth_enabled = runtime_status.execd_auth_enabled
        if runtime_status.pool_ref:
            record.restore_config.pool_ref = runtime_status.pool_ref
        record.restore_config.create_source = runtime_status.create_source
        if runtime_status.state == SnapshotState.READY:
            built = self._build_runtime_status_record(record, runtime_status)
            if built is None or built.status.state == SnapshotState.FAILED:
                reason = built.status.reason if built is not None else None
                message = (
                    built.status.message
                    if built is not None
                    else "Runtime reported Ready with an invalid snapshot payload."
                )
                try:
                    self._invoke_runtime_delete_snapshot(
                        record.id,
                        image=runtime_status.image,
                        namespace=record.namespace,
                        source_sandbox_id=record.source_sandbox_id,
                        restore_config=record.restore_config,
                    )
                except Exception as cleanup_exc:  # noqa: BLE001 - best effort
                    logger.warning(
                        f"Failed to clean up invalid runtime snapshot {record.id}: {cleanup_exc}",
                        exc_info=True,
                    )
                raise HTTPException(
                    status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                    detail={
                        "code": SnapshotErrorCodes.RUNTIME_CREATE_FAILED,
                        "message": (
                            f"Snapshot runtime rejected creation ({reason}): {message}"
                            if reason
                            else f"Snapshot runtime rejected creation: {message}"
                        ),
                    },
                )
            record = built

        try:
            self._snapshot_repository.create(record)
        except Exception as exc:
            logger.warning(
                f"Failed to persist snapshot {record.id} after runtime creation: {exc}",
                exc_info=True,
            )
            try:
                self._invoke_runtime_delete_snapshot(
                    record.id,
                    image=record.restore_config.image,
                    namespace=record.namespace,
                    source_sandbox_id=record.source_sandbox_id,
                    restore_config=record.restore_config,
                )
            except Exception as cleanup_exc:  # noqa: BLE001 - best effort
                logger.warning(
                    f"Failed to clean up orphaned runtime snapshot {record.id} "
                    f"after persist failure: {cleanup_exc}",
                    exc_info=True,
                )
            raise
        self._retire_runtime_snapshot_cr(record)
        return record

    def list_snapshots(self, request: ListSnapshotsRequest) -> ListSnapshotsResponse:
        pagination = request.pagination or self._default_pagination()
        tenant = get_current_tenant()
        result = self._snapshot_repository.list(
            SnapshotListQuery(
                page=pagination.page,
                page_size=pagination.page_size,
                source_sandbox_id=request.filter.sandbox_id,
                name=request.filter.name,
                states=request.filter.state or [],
                namespace=tenant.namespace if tenant else None,
            )
        )

        page_items = list(result.items)
        self._sync_creating_records(page_items)
        if request.filter.state:
            # Convergence may have moved rows out of the requested states
            # after the repository filtered them; reapply the state filter
            # so callers never see a row outside the requested states.
            # Pagination totals reflect the repository read and settle on
            # the next request (same eventual consistency as the template
            # catalog).
            wanted_states = set(request.filter.state)
            page_items = [item for item in page_items if item.status.state.value in wanted_states]
        return ListSnapshotsResponse(
            items=[self._to_snapshot_response(
                (self._reconcile_vm_snapshot(item) or item) if item.submission is not None else item
            ) for item in result.items],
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

        # VM snapshots are accepted asynchronously: the SandboxSnapshot CR is
        # authoritative, so a CREATING record is reconciled against the CR on
        # read (OSEP-0015 §5). Rootfs records are terminal by the time they are
        # persisted and are served straight from SQLite.
        if (record.submission is not None or record.snapshot_type is SnapshotType.VM_SNAPSHOT) and record.status.state in (SnapshotState.CREATING, SnapshotState.READY):
            record = self._reconcile_vm_snapshot(record) or record

        return self._to_snapshot_response(record)

    def delete_snapshot(self, snapshot_id: str) -> None:
        with self._track_active_delete(snapshot_id):
            self._delete_snapshot(snapshot_id)

    def _delete_snapshot(self, snapshot_id: str) -> None:
        record = self._snapshot_repository.get(snapshot_id)
        if record is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": "SNAPSHOT::NOT_FOUND",
                    "message": f"Snapshot {snapshot_id} not found",
                },
            )
        self._verify_tenant_access(record)
        record = self._retry_worker_result(record)

        if self._is_publishing_ready(record):
            record = self._sync_creating_record(record)
            if self._is_publishing_ready(record):
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": "SNAPSHOT::INVALID_STATE",
                        "message": (
                            f"Snapshot {snapshot_id} is still publishing remote "
                            "artifacts and cannot be deleted"
                        ),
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

        if record.active_restore_references:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": "SNAPSHOT::RESTORE_IN_USE",
                    "message": f"Snapshot {snapshot_id} is in use by an active restore and cannot be deleted",
                },
            )

        if record.status.state != SnapshotState.DELETING:
            record, won_cas = self._mark_snapshot_deleting(record)
            if record is None:
                return

        # team_id is an E2B/flux-specific parameter; only the FluxSnapshotRuntime
        # accepts it. Docker/K8s runtimes keep the original delete_snapshot
        # signature and would raise TypeError if team_id were passed. We
        # conditionally pass it via kwargs only when it is set.
        kwargs = {"image": record.restore_config.image}
        if record.snapshot_type is SnapshotType.VM_SNAPSHOT or record.submission is not None:
            # An explicit empty expectation still requires identity checking,
            # even if a replacement CR now advertises itself as Rootfs.
            kwargs["expected_uid"] = record.restore_config.runtime_uid or ""
        if record.restore_config.team_id:
            kwargs["team_id"] = record.restore_config.team_id
        try:
            deleted = self._snapshot_runtime.delete_snapshot(
                snapshot_id,
                **kwargs,
            )
        except SnapshotRuntimeUnavailable as exc:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": "SNAPSHOT::RUNTIME_UNAVAILABLE",
                    "message": str(exc),
                },
            ) from exc
        if deleted is False:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": "SNAPSHOT::INVALID_STATE", "message": "Snapshot deletion is still in progress; retry after cleanup completes."},
            )
        if not self._snapshot_repository.delete(snapshot_id, expected_version=record.metadata_version):
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": "SNAPSHOT::INVALID_STATE", "message": "Snapshot metadata changed during cleanup; retry reconciliation."},
            )

    def sync_snapshot_record(self, record: SnapshotRecord) -> SnapshotRecord:
        return self._sync_creating_record(record)

    def close(self) -> None:
        """
        Stop accepting new snapshot work and wait for in-flight workers.
        """
        self._reconcile_stop.set()
        if self._reconcile_thread is not None:
            self._reconcile_thread.join()
        self._snapshot_executor.shutdown(wait=True)

    def start_reconcile(self) -> None:
        if self._reconcile_thread is not None or self._reconcile_stop.is_set():
            return
        self._reconcile_thread = Thread(target=self._run_reconcile, name="vm-snapshot-reconcile", daemon=True)
        self._reconcile_thread.start()

    def _run_reconcile(self) -> None:
        while not self._reconcile_stop.is_set():
            try:
                self.reconcile_vm_snapshots_once()
            except Exception:
                logger.exception("VM snapshot reconciliation pass failed; retrying later")
            if self._reconcile_stop.wait(self._reconcile_interval_seconds):
                return

    @staticmethod
    def _default_restore_config():
        return SnapshotRestoreConfig(image=None)

    @staticmethod
    def _resolve_snapshot_type(request: CreateSnapshotRequest) -> SnapshotType | None:
        """Normalize the requested snapshot type; None keeps the legacy default."""
        if request.snapshot_type is None:
            return None
        return SnapshotType(request.snapshot_type)

    def _reconcile_vm_snapshot(self, record: SnapshotRecord) -> SnapshotRecord | None:
        """
        Refresh a CREATING VM snapshot record from the authoritative runtime CR.

        Terminal CR states are persisted back to SQLite; a still-CREATING CR
        leaves the record untouched (the response reflects the current view
        without a state transition). Returns None when reconciliation could not
        produce an updated record.
        """
        if record.submission is not None:
            return reconcile_submission(
                record, self._snapshot_repository, self._snapshot_runtime, self._build_runtime_status_record,
            )
        with self._submissions_lock:
            if record.id in self._submitting_snapshots:
                return None
        try:
            runtime_status = self._snapshot_runtime.inspect_snapshot(
                record.id,
                image=record.restore_config.image,
            )
        except Exception as exc:  # noqa: BLE001
            logger.warning(
                "Failed to reconcile VM snapshot %s: %s",
                record.id,
                exc,
                exc_info=True,
            )
            return None

        if runtime_status.reason == "snapshot_runtime_inspect_failed":
            return None

        if runtime_status.state is SnapshotState.DELETING:
            now = datetime.now(timezone.utc)
            updated = replace(record, status=SnapshotStatusRecord(
                state=SnapshotState.DELETING, reason=runtime_status.reason or "snapshot_runtime_deleting",
                message=runtime_status.message, last_transition_at=now,
            ), updated_at=now)
        else:
            updated = self._build_runtime_status_record(record, runtime_status)
        if updated is not None:
            if updated.status.state is record.status.state:
                updated.status.last_transition_at = record.status.last_transition_at
            self._snapshot_repository.update_if_state(updated, record.status.state)
        return self._snapshot_repository.get(record.id)

    def reconcile_vm_snapshots_once(self) -> None:
        """Refresh VM metadata in finite pages; never resubmit checkpoints."""
        if not self._reconcile_lock.acquire(blocking=False):
            return
        try:
            page = self._reconcile_page
            result = self._snapshot_repository.list(SnapshotListQuery(page=page, page_size=SNAPSHOT_RECOVERY_PAGE_SIZE))
            for record in result.items:
                if self._reconcile_stop.is_set():
                    return
                if record.snapshot_type is SnapshotType.VM_SNAPSHOT or record.submission is not None:
                    if record.status.state in (SnapshotState.CREATING, SnapshotState.READY):
                        self._reconcile_vm_snapshot(record)
                    elif record.status.state is SnapshotState.DELETING:
                        self._recover_unfinished_snapshot(record)
            self._reconcile_page = page + 1 if page * SNAPSHOT_RECOVERY_PAGE_SIZE < result.total_items else 1
        finally:
            self._reconcile_lock.release()

    @staticmethod
    def _default_pagination():
        from opensandbox_server.api.schema import PaginationRequest

        return PaginationRequest(page=1, pageSize=20)

    @staticmethod
    def _get_tenant_namespace() -> str | None:
        tenant = get_current_tenant()
        return tenant.namespace if tenant else None

    @staticmethod
    def _verify_tenant_access(record: SnapshotRecord) -> None:
        tenant = get_current_tenant()
        if tenant is None:
            return
        if record.namespace is None or record.namespace != tenant.namespace:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={
                    "code": "SNAPSHOT::NOT_FOUND",
                    "message": f"Snapshot {record.id} not found",
                },
            )

    def _mark_snapshot_deleting(
        self, record: SnapshotRecord
    ) -> tuple[SnapshotRecord | None, bool]:
        """Move the row to Deleting.

        Returns the Deleting row (None when the row is gone) and whether this
        call made the transition rather than finding another request's.
        """
        now = datetime.now(timezone.utc)
        deleting_record = SnapshotRecord(
            id=record.id,
            metadata_version=record.metadata_version,
            active_restore_references=record.active_restore_references,
            submission=record.submission,
            source_sandbox_id=record.source_sandbox_id,
            namespace=record.namespace,
            name=record.name,
            description=record.description,
            snapshot_type=record.snapshot_type,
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
        persisted = self._snapshot_repository.update_if_state(
            deleting_record,
            record.status.state,
        )
        if persisted is not None:
            return persisted

        current_record = self._snapshot_repository.get(record.id)
        if current_record is None:
            return None

        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": "SNAPSHOT::INVALID_STATE",
                "message": f"Snapshot {record.id} changed state and cannot be deleted",
            },
        )

    def _restore_snapshot_state(self, deleting: SnapshotRecord, previous: SnapshotRecord) -> None:
        """Undo _mark_snapshot_deleting for a delete the runtime rejected."""
        restored = replace(previous, updated_at=datetime.now(timezone.utc))
        # Only called by the request that made the Deleting transition, and
        # nothing else moves a row out of Deleting (a finished delete removes it),
        # so matching on the state cannot overwrite another request's write.
        if not self._snapshot_repository.update_if_state(restored, SnapshotState.DELETING):
            logger.warning(
                f"Snapshot {deleting.id} was removed before its rejected delete was rolled back"
            )

    def _create_snapshot_worker(self, record: SnapshotRecord) -> None:
        try:
            runtime_status = self._snapshot_runtime.create_snapshot(
                record.id,
                record.source_sandbox_id,
                namespace=record.namespace,
                mode=record.mode,
                create_source=record.restore_config.create_source,
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception(
                f"Failed to create snapshot {record.id} from sandbox "
                f"{record.source_sandbox_id}: {exc}"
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

        try:
            self._complete_snapshot(record, runtime_status)
        except Exception:
            if (
                getattr(self._snapshot_runtime, "start_status_watch", None) is None
                and runtime_status.state in (SnapshotState.READY, SnapshotState.FAILED)
            ):
                with self._inflight_lock:
                    # Bound memory if writes keep failing and clients never poll.
                    pending = self._pending_worker_results
                    if len(pending) >= MAX_PENDING_WORKER_RESULTS:
                        oldest = next(iter(pending))
                        del pending[oldest]
                        logger.warning(f"Snapshot {oldest} deferred to startup recovery")
                    pending[record.id] = runtime_status
            raise

    def _retry_worker_result(self, record: SnapshotRecord) -> SnapshotRecord:
        with self._inflight_lock:
            result = self._pending_worker_results.get(record.id)
        if result is None:
            return record
        if record.status.state == SnapshotState.CREATING:
            updated = self._build_runtime_status_record(record, result)
            if updated is not None:
                try:
                    # Another reader may already have persisted or deleted it.
                    # Replaying _complete_snapshot could repeat artifact cleanup.
                    self._snapshot_repository.update_if_state(updated, SnapshotState.CREATING)
                except Exception as exc:  # noqa: BLE001
                    logger.warning(f"Could not persist snapshot {record.id}: {exc}")
                    return record
                record = self._snapshot_repository.get(record.id) or record
        with self._inflight_lock:
            self._pending_worker_results.pop(record.id, None)
        return record

    def _log_worker_failure(self, future: Future) -> None:
        try:
            future.result()
        except Exception as exc:  # noqa: BLE001
            logger.exception(f"Snapshot worker exited unexpectedly: {exc}")

    def _submit_snapshot_worker(self, record: SnapshotRecord) -> None:
        with self._inflight_lock:
            if record.id in self._inflight_snapshot_ids:
                return
            self._inflight_snapshot_ids.add(record.id)

        def run_tracked_worker() -> None:
            try:
                self._create_snapshot_worker(record)
            finally:
                with self._inflight_lock:
                    self._inflight_snapshot_ids.discard(record.id)

        try:
            future = self._snapshot_executor.submit(run_tracked_worker)
        except BaseException:
            with self._inflight_lock:
                self._inflight_snapshot_ids.discard(record.id)
            raise
        future.add_done_callback(self._log_worker_failure)

    def _complete_snapshot(
        self, record: SnapshotRecord, runtime_status, *, allow_initial_identity: bool = False,
    ) -> None:
        current_record = self._snapshot_repository.get(record.id)
        if current_record is None:
            self._cleanup_runtime_artifact(
                record.id,
                runtime_status.image,
                record.namespace,
                record.source_sandbox_id,
                restore_config=record.restore_config,
            )
            return

        # A fresh read must not adopt another writer's revision or a same-ID
        # replacement. The task carries the version it actually observed.
        if record.metadata_version is None or current_record.metadata_version != record.metadata_version:
            return
        if record.submission is not None:
            reconcile_submission(
                record, self._snapshot_repository, self._snapshot_runtime,
                self._build_runtime_status_record, observed=runtime_status,
            )
            return

        if current_record.status.state == SnapshotState.DELETING:
            if current_record.snapshot_type is SnapshotType.VM_SNAPSHOT:
                self._recover_unfinished_snapshot(current_record)
                return
            self._cleanup_runtime_artifact(current_record.id, runtime_status.image)
            self._snapshot_repository.delete(current_record.id, expected_version=record.metadata_version)
            return

        if not self._needs_runtime_convergence(current_record):
            return
        if (
            self._is_publishing_ready(current_record)
            and runtime_status.state == SnapshotState.READY
            and runtime_status.reason == SNAPSHOT_PUBLISHING_REASON
        ):
            return

        updated = self._build_runtime_status_record(
            current_record, runtime_status, allow_initial_identity=allow_initial_identity,
        )
        if updated is None:
            return

        expected_reason = (
            SNAPSHOT_PUBLISHING_REASON
            if self._is_publishing_ready(current_record)
            else None
        )
        updated_applied = self._snapshot_repository.update_if_state(
            updated,
            current_record.status.state,
            expected_reason=expected_reason,
        )
        if not updated_applied:
            logger.info(
                f"Snapshot {current_record.id} was already transitioned before "
                "worker completion; skipping update"
            )
            return
        self._retire_runtime_snapshot_cr(updated)

    def recover_unfinished_snapshots(self) -> None:
        # Walk every unfinished row once with a (created_at, id) keyset cursor.
        # Offset pages are not stable here: recovery itself (inline retries,
        # completed deletes, publishing convergence) and concurrent workers move
        # rows out of the filter mid-scan, which shifts later rows onto pages
        # that were already read.
        for states, reason in self._unfinished_query_filters():
            after: SnapshotRecord | None = None
            while True:
                result = self._snapshot_repository.list(
                    SnapshotListQuery(
                        page=1,
                        page_size=SNAPSHOT_RECOVERY_PAGE_SIZE,
                        states=states,
                        reason=reason,
                        after_created_at=after.created_at if after is not None else None,
                        after_id=after.id if after is not None else None,
                    )
                )
            )
            if not result.items:
                return

            progressed = False
            for record in result.items:
                try:
                    progressed = self._recover_unfinished_snapshot(record) or progressed
                except Exception as exc:  # noqa: BLE001
                    logger.warning(
                        "Failed to recover unfinished snapshot %s: %s",
                        record.id,
                        exc,
                        exc_info=True,
                    )
                    if record.snapshot_type is SnapshotType.VM_SNAPSHOT:
                        # An unavailable CR API says nothing about checkpoint
                        # completion. Preserve state and retry on the next pass.
                        continue
                    failed_status = SnapshotRuntimeStatus(
                        state=SnapshotState.FAILED,
                        reason="snapshot_recovery_failed",
                        message=f"Failed to recover unfinished snapshot: {exc}",
                    )
                    self._complete_snapshot(record, failed_status)
                    progressed = True

            if not progressed:
                return

    def _recover_unfinished_snapshot(self, record: SnapshotRecord) -> bool:
        if record.submission is not None and record.status.state is SnapshotState.CREATING:
            observed = self._reconcile_vm_snapshot(record)
            return observed is not None and observed.metadata_version != record.metadata_version
        if record.status.state == SnapshotState.CREATING:
            if self._worker_in_flight(record.id):
                return False
            runtime_status = self._observe_runtime(record)
            if runtime_status is None:
                # A failed lookup cannot tell us whether Docker already committed the image.
                return False
            if runtime_status.state == SnapshotState.CREATING:
                if record.snapshot_type is SnapshotType.VM_SNAPSHOT:
                    # The VM CR is the authoritative in-flight task; do not
                    # resubmit creation (idempotent create would only re-check
                    # the same CR). The next GET/periodic reconcile picks up
                    # the terminal phase.
                    self._complete_snapshot(record, runtime_status)
                    return False
                future = self._snapshot_executor.submit(
                    self._create_snapshot_worker,
                    record,
                )
                future.add_done_callback(self._log_worker_failure)
                return False
            if (
                runtime_status.state == SnapshotState.DELETING
                and record.snapshot_type is SnapshotType.VM_SNAPSHOT
            ):
                now = datetime.now(timezone.utc)
                updated = SnapshotRecord(
                    id=record.id,
                    metadata_version=record.metadata_version,
                    active_restore_references=record.active_restore_references,
                    submission=record.submission,
                    source_sandbox_id=record.source_sandbox_id,
                    name=record.name,
                    description=record.description,
                    snapshot_type=record.snapshot_type,
                    restore_config=record.restore_config,
                    status=SnapshotStatusRecord(
                        state=SnapshotState.DELETING,
                        reason=runtime_status.reason or "snapshot_runtime_deleting",
                        message=runtime_status.message,
                        last_transition_at=now,
                    ),
                    created_at=record.created_at,
                    updated_at=now,
                )
                self._snapshot_repository.update_if_state(updated, SnapshotState.CREATING)
                return True
            self._complete_snapshot(record, runtime_status)
            return True

        if record.status.state == SnapshotState.DELETING:
            if record.active_restore_references:
                return False
            try:
                deleted = self._snapshot_runtime.delete_snapshot(
                    record.id,
                    image=record.restore_config.image,
                    **({"expected_uid": record.restore_config.runtime_uid or ""} if record.snapshot_type is SnapshotType.VM_SNAPSHOT or record.submission is not None else {}),
                )
                if deleted is False:
                    return False
            except Exception as exc:  # noqa: BLE001
                logger.warning(
                    f"Failed to recover deleting snapshot {current_record.id}: {exc}",
                    exc_info=True,
                )
                return False

            return self._snapshot_repository.delete(record.id, expected_version=record.metadata_version)

        return False

    def _resubmit_snapshot_creation(self, record: SnapshotRecord) -> None:
        """Retry creation inline for sync runtimes; Docker goes back through the pool."""
        if self._snapshot_runtime.supports_synchronous_create():
            with self._inflight_lock:
                if (
                    record.id in self._active_create_rpc_ids
                    or record.id in self._retiring_cr_ids
                ):
                    return
                self._active_create_rpc_ids.add(record.id)
            ran_worker = False
            try:
                current = self._snapshot_repository.get(record.id)
                if current is not None and current.status.state == SnapshotState.CREATING:
                    ran_worker = True
                    self._create_snapshot_worker(current)
            except Exception as exc:  # noqa: BLE001 - retried on the next pass
                logger.warning(
                    f"Inline snapshot create retry failed for {record.id}: {exc}",
                    exc_info=True,
                )
            finally:
                with self._inflight_lock:
                    self._active_create_rpc_ids.discard(record.id)
            if ran_worker and (latest := self._snapshot_repository.get(record.id)) is not None:
                self._retire_runtime_snapshot_cr(latest)
            return
        self._submit_snapshot_worker(record)

    def _build_runtime_status_record(
        self,
        record: SnapshotRecord,
        runtime_status,
        *,
        allow_initial_identity: bool = False,
    ) -> SnapshotRecord | None:
        now = datetime.now(timezone.utc)
        if runtime_status.snapshot_type is not None and runtime_status.snapshot_type is not record.snapshot_type:
            record = replace(record, snapshot_type=runtime_status.snapshot_type)
        config = record.restore_config
        if record.snapshot_type is SnapshotType.VM_SNAPSHOT:
            # Only the result of this process's create call may bind a CR.
            # A later same-name lookup cannot prove it is the accepted CR.
            if (
                allow_initial_identity
                and not config.runtime_uid
                and runtime_status.runtime_uid
                and type(runtime_status.runtime_generation) is int
                and runtime_status.runtime_generation > 0
            ):
                config = replace(
                    config, runtime_uid=runtime_status.runtime_uid,
                    runtime_generation=runtime_status.runtime_generation,
                )
            if runtime_status.state is not SnapshotState.FAILED and (
                not config.runtime_uid
                or type(config.runtime_generation) is not int
                or config.runtime_generation <= 0
            ):
                runtime_status = SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED, reason="RUNTIME_INCOMPATIBLE", error_code="RUNTIME_INCOMPATIBLE",
                    message="VM snapshot CR identity was not persisted with the accepted snapshot.",
                )
            elif config.runtime_uid and (
                (runtime_status.runtime_uid and runtime_status.runtime_uid != config.runtime_uid)
                or (runtime_status.runtime_generation is not None and runtime_status.runtime_generation != config.runtime_generation)
                or (runtime_status.state is SnapshotState.READY and not runtime_status.runtime_uid)
            ):
                runtime_status = SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED, reason="RUNTIME_INCOMPATIBLE", error_code="RUNTIME_INCOMPATIBLE",
                    message="VM snapshot CR identity or generation changed; refusing to adopt it.",
                )
            if runtime_status.state is SnapshotState.CREATING:
                return replace(record, restore_config=config, updated_at=now)
        if runtime_status.state == SnapshotState.READY:
            if not runtime_status.image and not runtime_status.artifact:
                return SnapshotRecord(
                    id=record.id,
                    metadata_version=record.metadata_version,
                    active_restore_references=record.active_restore_references,
                    submission=record.submission,
                    source_sandbox_id=record.source_sandbox_id,
                    namespace=record.namespace,
                    name=record.name,
                    description=record.description,
                    snapshot_type=record.snapshot_type,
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

            # Older protobuf backends silently drop mode, so rootfsOnly requires explicit artifact confirmation.
            # Legacy/full requests may still treat an unconfirmed mode as full.
            if (
                normalize_snapshot_mode(record.mode) == SNAPSHOT_MODE_ROOTFS_ONLY
                and normalize_snapshot_mode(runtime_status.mode)
                != SNAPSHOT_MODE_ROOTFS_ONLY
            ):
                reported = runtime_status.mode or "full"
                return SnapshotRecord(
                    id=record.id,
                    source_sandbox_id=record.source_sandbox_id,
                    namespace=record.namespace,
                    name=record.name,
                    description=record.description,
                    mode=record.mode,
                    restore_config=record.restore_config,
                    status=SnapshotStatusRecord(
                        state=SnapshotState.FAILED,
                        reason="snapshot_mode_unconfirmed",
                        message=(
                            "The snapshot backend reported "
                            f"'{reported}' artifacts for a rootfsOnly "
                            "request instead of confirming a rootfs-only "
                            "artifact. The fast-sandbox deployment likely "
                            "predates rootfs-only snapshot support; upgrade "
                            "it before requesting mode=rootfsOnly."
                        ),
                        last_transition_at=now,
                    ),
                    created_at=record.created_at,
                    updated_at=now,
                )

            effective_mode = runtime_status.mode or record.mode
            is_bound_full = (
                record.restore_config.create_source is not None
                and normalize_snapshot_mode(effective_mode) != SNAPSHOT_MODE_ROOTFS_ONLY
            )
            return SnapshotRecord(
                id=record.id,
                metadata_version=record.metadata_version,
                active_restore_references=record.active_restore_references,
                submission=record.submission,
                source_sandbox_id=record.source_sandbox_id,
                namespace=record.namespace,
                name=record.name,
                description=record.description,
                snapshot_type=record.snapshot_type,
                restore_config=SnapshotRestoreConfig(
                    image=runtime_status.image,
                    team_id=runtime_status.team_id,
                    artifact=runtime_status.artifact,
                    runtime_fingerprint=runtime_status.runtime_fingerprint,
                    resources=runtime_status.resources,
                    runtime_class_name=runtime_status.runtime_class_name,
                    runtime_uid=runtime_status.runtime_uid,
                    runtime_generation=runtime_status.runtime_generation,
                ),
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
            if runtime_status.reason == SNAPSHOT_CREATE_SOURCE_UID_MISMATCH_REASON:
                # A replay can be rejected after an earlier attempt stores an
                # intent. Let inspection converge the existing record.
                return None
            return SnapshotRecord(
                id=record.id,
                metadata_version=record.metadata_version,
                active_restore_references=record.active_restore_references,
                submission=record.submission,
                source_sandbox_id=record.source_sandbox_id,
                namespace=record.namespace,
                name=record.name,
                description=record.description,
                snapshot_type=record.snapshot_type,
                restore_config=config,
                status=SnapshotStatusRecord(
                    state=SnapshotState.FAILED,
                    reason=runtime_status.reason,
                    message=runtime_status.message,
                    error_code=runtime_status.error_code,
                    last_transition_at=now,
                ),
                created_at=record.created_at,
                updated_at=now,
            )

        return None

    def _invoke_runtime_delete_snapshot(
        self,
        snapshot_id: str,
        *,
        image: str | None,
        namespace: str | None,
        source_sandbox_id: str | None,
        restore_config: SnapshotRestoreConfig | None = None,
    ) -> None:
        invoke_snapshot_runtime_delete(
            self._snapshot_runtime,
            snapshot_id,
            image=image,
            namespace=namespace,
            source_sandbox_id=source_sandbox_id,
            restore_config=restore_config,
        )

    def _retire_runtime_snapshot_cr(self, record: SnapshotRecord) -> None:
        if (
            record.status.state != SnapshotState.READY
            or record.status.reason == SNAPSHOT_PUBLISHING_REASON
        ):
            return
        retire = getattr(self._snapshot_runtime, "retire_snapshot_cr", None)
        if retire is None:
            return
        with self._inflight_lock:
            if (
                record.id in self._active_create_rpc_ids
                or record.id in self._retiring_cr_ids
            ):
                return
            self._retiring_cr_ids.add(record.id)
        try:
            retire(
                record.id,
                namespace=record.namespace,
                source_sandbox_id=record.source_sandbox_id,
                restore_config=record.restore_config,
                mode=record.mode,
            )
        except Exception as exc:  # noqa: BLE001 - 24h CR TTL remains as fallback
            logger.warning(
                f"Best-effort runtime CR retirement failed for snapshot {record.id}: {exc}",
                exc_info=True,
            )
        finally:
            with self._inflight_lock:
                self._retiring_cr_ids.discard(record.id)

    def _cleanup_runtime_artifact(
        self,
        snapshot_id: str,
        image: str | None,
        namespace: str | None = "default",
        source_sandbox_id: str | None = None,
        *,
        restore_config: SnapshotRestoreConfig | None = None,
    ) -> bool:
        if not image:
            return False

        try:
            self._invoke_runtime_delete_snapshot(
                snapshot_id,
                image=image,
                namespace=namespace,
                source_sandbox_id=source_sandbox_id,
                restore_config=restore_config,
            )
            return True
        except Exception as exc:  # noqa: BLE001
            logger.warning(
                f"Failed to cleanup snapshot artifact for {snapshot_id}: {exc}",
                exc_info=True,
            )
            return False

    def _ensure_source_sandbox_state(
        self,
        sandbox_id: str,
        sandbox,
        *,
        namespace: str | None = None,
    ) -> None:
        state = self._sandbox_state(sandbox)
        if state is not None and is_snapshot_source_state_supported(
            self._snapshot_runtime,
            sandbox_id,
            state,
            namespace=namespace,
        ):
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
        artifact = record.restore_config.artifact
        return Snapshot(
            id=record.id,
            sandbox_id=record.source_sandbox_id,
            name=record.name,
            snapshotType=record.snapshot_type.value,
            image=record.restore_config.image,
            artifact=(
                SnapshotArtifactInfo(
                    uri=artifact.uri,
                    digest=artifact.digest,
                    sizeBytes=artifact.size_bytes,
                )
                if artifact
                else None
            ),
            runtimeFingerprint=record.restore_config.runtime_fingerprint,
            runtimeClassName=record.restore_config.runtime_class_name,
            teamId=record.restore_config.team_id,
            status=SnapshotStatus(
                state=record.status.state.value,
                reason=record.status.reason,
                message=record.status.message,
                errorCode=record.status.error_code,
                lastTransitionAt=record.status.last_transition_at,
            ),
            created_at=record.created_at,
        )


class PostgreSQLKubernetesSnapshotService(PersistedSnapshotService):
    """Periodic unfinished-operation recovery for PostgreSQL + Kubernetes only."""

    _preserve_deleting_on_cleanup_failure = True

    def __init__(
        self,
        snapshot_repository: SnapshotRepository,
        sandbox_service,
        snapshot_runtime: SnapshotRuntime,
        *,
        recovery_interval_seconds: float,
        snapshot_executor=None,
    ) -> None:
        if recovery_interval_seconds <= 0:
            raise ValueError("recovery_interval_seconds must be greater than zero")
        self._recovery_interval_seconds = recovery_interval_seconds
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
            name="postgresql-kubernetes-snapshot-recovery",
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
                    f"PostgreSQL Kubernetes snapshot recovery scan failed: {exc}",
                    exc_info=True,
                )
            self._recovery_stop.wait(self._recovery_interval_seconds)


def create_snapshot_service(sandbox_service) -> SnapshotService:
    active_config = get_config()
    default_svc = getattr(sandbox_service, "default_service", sandbox_service)
    snapshot_runtime: SnapshotRuntime = create_snapshot_runtime(
        active_config,
        docker_client=getattr(default_svc, "docker_client", None),
        k8s_client=getattr(default_svc, "k8s_client", None),
    )

    if (
        active_config.store.type == "postgresql"
        and active_config.runtime.type == "kubernetes"
    ):
        return PostgreSQLKubernetesSnapshotService(
            snapshot_repository=get_snapshot_repository(),
            sandbox_service=sandbox_service,
            snapshot_runtime=snapshot_runtime,
            recovery_interval_seconds=(
                active_config.store.postgresql.snapshot_recovery_interval_seconds
            ),
        )

    return PersistedSnapshotService(
        snapshot_repository=get_snapshot_repository(),
        sandbox_service=sandbox_service,
        snapshot_runtime=snapshot_runtime,
    )


__all__ = [
    "SnapshotService",
    "PersistedSnapshotService",
    "PostgreSQLKubernetesSnapshotService",
    "create_snapshot_service",
    "SNAPSHOT_WORKER_MAX_WORKERS",
]
