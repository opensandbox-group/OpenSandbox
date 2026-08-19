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

from contextlib import contextmanager
from threading import Lock
from typing import Callable, Iterator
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
# Tracks restores between DB READY check and runtime intent creation so
# concurrent DELETE /snapshots/{id} cannot delete the remote manifest mid-create.
_INFLIGHT_RESTORES_LOCK = Lock()
_INFLIGHT_SNAPSHOT_RESTORES: dict[str, int] = {}


@contextmanager
def snapshot_restore_inflight(
    snapshot_id: str | None,
    *,
    template_id: str | None = None,
) -> Iterator[None]:
    normalized = "" if (template_id or "").strip() else (snapshot_id or "").strip()
    if not normalized:
        yield
        return
    with _INFLIGHT_RESTORES_LOCK:
        _INFLIGHT_SNAPSHOT_RESTORES[normalized] = (
            _INFLIGHT_SNAPSHOT_RESTORES.get(normalized, 0) + 1
        )
    try:
        yield
    finally:
        with _INFLIGHT_RESTORES_LOCK:
            remaining = _INFLIGHT_SNAPSHOT_RESTORES.get(normalized, 1) - 1
            if remaining <= 0:
                _INFLIGHT_SNAPSHOT_RESTORES.pop(normalized, None)
            else:
                _INFLIGHT_SNAPSHOT_RESTORES[normalized] = remaining


def has_inflight_snapshot_restore(snapshot_id: str) -> bool:
    normalized = (snapshot_id or "").strip()
    if not normalized:
        return False
    with _INFLIGHT_RESTORES_LOCK:
        return _INFLIGHT_SNAPSHOT_RESTORES.get(normalized, 0) > 0
_SNAPSHOT_REVALIDATORS: WeakKeyDictionary[SnapshotRepository, SnapshotRevalidator] = (
    WeakKeyDictionary()
)


def register_snapshot_revalidator(
    repository: SnapshotRepository,
    revalidator: SnapshotRevalidator,
) -> None:
    try:
        _SNAPSHOT_REVALIDATORS[repository] = revalidator
    except TypeError:
        return


def unregister_snapshot_revalidator(
    repository: SnapshotRepository,
    revalidator: SnapshotRevalidator,
) -> None:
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
    if request._resolved_snapshot_backend == "fsb":
        if snapshot.restore_config.runtime_envs is not None:
            request._resolved_snapshot_runtime_envs = dict(snapshot.restore_config.runtime_envs)
        request._resolved_snapshot_execd_auth_enabled = snapshot.restore_config.execd_auth_enabled
    request._resolved_snapshot_manifest_ref = (
        (snapshot.restore_config.manifest_ref or "").strip() or None
    )
    request._resolved_snapshot_artifact_digest = (
        (snapshot.restore_config.artifact_digest or "").strip() or None
    )
    if not request.entrypoint:
        request.entrypoint = list(DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT)
    # Inject team_id from the snapshot record into extensions so the flux
    # service can add it to Pod annotations. The scheduler needs it as the
    # team_id query parameter for TemplateManager.ResolveSnapshot.
    if snapshot.restore_config.team_id:
        if request.extensions is None:
            request.extensions = {}
        request.extensions["e2b.dev/team-id"] = snapshot.restore_config.team_id
    return request


__all__ = [
    "DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT",
    "get_snapshot_revalidator",
    "has_inflight_snapshot_restore",
    "register_snapshot_revalidator",
    "resolve_sandbox_image_from_request",
    "snapshot_restore_inflight",
    "unregister_snapshot_revalidator",
]
