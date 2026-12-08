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
Helpers for resolving sandbox create requests from snapshots.
"""

from __future__ import annotations

from typing import Callable
from weakref import WeakKeyDictionary

from fastapi import HTTPException, status
from starlette.concurrency import run_in_threadpool

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec
from opensandbox_server.repositories.snapshots.factory import get_snapshot_repository
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.snapshot_models import SnapshotRecord, SnapshotState
from opensandbox_server.services.snapshot_repository import SnapshotRepository
from opensandbox_server.services.snapshot_runtime import SNAPSHOT_PUBLISHING_REASON
from opensandbox_server.tenants.context import get_current_tenant

DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT = ["tail", "-f", "/dev/null"]

SnapshotRevalidator = Callable[[SnapshotRecord], SnapshotRecord]
# Map each SnapshotRepository instance to the PersistedSnapshotService
# convergence callback owning its runtime, so isolated test repositories never
# cross-talk with the process-wide lifecycle service.
_SNAPSHOT_REVALIDATORS: WeakKeyDictionary[SnapshotRepository, SnapshotRevalidator] = (
    WeakKeyDictionary()
)


def register_snapshot_revalidator(
    repository: SnapshotRepository,
    revalidator: SnapshotRevalidator,
) -> None:
    """Bind a runtime revalidation hook to ``repository`` for restore-time sync."""
    try:
        _SNAPSHOT_REVALIDATORS[repository] = revalidator
    except TypeError:
        return


def unregister_snapshot_revalidator(
    repository: SnapshotRepository,
    revalidator: SnapshotRevalidator,
) -> None:
    """Remove ``revalidator`` if it is still the active hook for ``repository``."""
    try:
        if _SNAPSHOT_REVALIDATORS.get(repository) == revalidator:
            _SNAPSHOT_REVALIDATORS.pop(repository, None)
    except TypeError:
        return


def get_snapshot_revalidator(
    repository: SnapshotRepository,
) -> SnapshotRevalidator | None:
    try:
        return _SNAPSHOT_REVALIDATORS.get(repository)
    except TypeError:
        return None


async def resolve_sandbox_image_from_request(
    request: CreateSandboxRequest,
    *,
    revalidate_snapshot: SnapshotRevalidator | None = None,
) -> CreateSandboxRequest:
    """
    Normalize a sandbox create request to an effective image-backed request.

    When `snapshotId` is used, this resolves the snapshot from server
    persistence and injects `request.image` from `restore_config.image`, and
    records the owning backend so composite routing can dispatch the create.
    Requests without a snapshotId (image-backed, pool-only, template-mode)
    pass through unchanged: image-or-snapshotId validity is the schema
    validator's job.
    """

    if (request.template_id or "").strip():
        # Template mode fixes the workload shape; nothing to resolve.
        return request

    if not (request.snapshot_id or "").strip():
        # Image-backed and pool-only (extensions.poolRef) creates have no
        # snapshot to resolve; the schema validator owns their validation.
        return request

    has_image = request.image is not None and bool(request.image.uri.strip())
    if has_image:
        return request

    snapshot_id = (request.snapshot_id or "").strip()

    snapshot_repository = get_snapshot_repository()
    snapshot = await run_in_threadpool(snapshot_repository.get, snapshot_id)
    if snapshot is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={
                "code": "SNAPSHOT::NOT_FOUND",
                "message": f"Snapshot {snapshot_id} not found",
            },
        )

    tenant = get_current_tenant()
    if tenant is not None and (snapshot.namespace is None or snapshot.namespace != tenant.namespace):
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={
                "code": "SNAPSHOT::NOT_FOUND",
                "message": f"Snapshot {snapshot_id} not found",
            },
        )

    if (
        snapshot.status.state == SnapshotState.READY
        and snapshot.status.reason == SNAPSHOT_PUBLISHING_REASON
    ):
        revalidator = revalidate_snapshot or get_snapshot_revalidator(snapshot_repository)
        if revalidator is not None:
            snapshot = await run_in_threadpool(revalidator, snapshot)

    if snapshot.status.state != SnapshotState.READY:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": "SNAPSHOT::NOT_READY",
                "message": f"Snapshot {snapshot_id} is not ready for restore.",
            },
        )

    restore_image = (snapshot.restore_config.image or "").strip()
    if not restore_image:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": "SNAPSHOT::INVALID_RESTORE_CONFIG",
                "message": f"Snapshot {snapshot_id} does not have a restorable image.",
            },
        )

    request.image = ImageSpec(uri=restore_image)
    request.snapshot_id = snapshot_id
    request._resolved_snapshot_backend = (snapshot.restore_config.backend or "").strip() or None
    request._resolved_rootfs_only = (
        request._resolved_snapshot_backend == "fsb" and snapshot.mode == "rootfsOnly"
    )
    if request.resource_limits is None and not request._resolved_rootfs_only:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "resourceLimits required for this snapshot",
            },
        )
    if snapshot.restore_config.limits:
        request._resolved_snapshot_limits = dict(snapshot.restore_config.limits)
    if not request.entrypoint:
        request.entrypoint = list(DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT)
    return request


__all__ = [
    "DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT",
    "get_snapshot_revalidator",
    "register_snapshot_revalidator",
    "resolve_sandbox_image_from_request",
    "unregister_snapshot_revalidator",
]
