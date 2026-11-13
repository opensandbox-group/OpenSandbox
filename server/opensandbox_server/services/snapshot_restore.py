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
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.services.snapshot_models import SnapshotState, SnapshotType

DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT = ["tail", "-f", "/dev/null"]
DEFAULT_VM_SNAPSHOT_IMAGE_PREFIX = "osb-vm-snap/"

SnapshotRevalidator = Callable[[SnapshotRecord], SnapshotRecord]
# Tracks restores between DB READY check and runtime intent creation so
# concurrent DELETE /snapshots/{id} cannot delete the remote manifest mid-create.
_INFLIGHT_RESTORES_LOCK = Lock()
_INFLIGHT_SNAPSHOT_RESTORES: dict[str, int] = {}

def ensure_vm_snapshot_restore_supported(runtime_type: str, enabled: bool) -> None:
    """Reject VM restore until an explicit runtime integration gate is enabled."""
    if runtime_type != "kubernetes" or not enabled:
        raise HTTPException(
            status_code=status.HTTP_501_NOT_IMPLEMENTED,
            detail={
                "code": "SNAPSHOT::CAPABILITY_NOT_SUPPORTED",
                "message": (
                    "VMSnapshot restore requires the Kubernetes BatchSandbox "
                    "runtime integration and an explicit feature gate."
                ),
            },
        )


def resolve_sandbox_image_from_request(
    request: CreateSandboxRequest,
    *,
    runtime_type: str = "",
    vm_snapshot_restore_enabled: bool = False,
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

    if snapshot.snapshot_type is SnapshotType.VM_SNAPSHOT:
        ensure_vm_snapshot_restore_supported(runtime_type, vm_snapshot_restore_enabled)
        # The image is only a CRI placeholder until controller/runtime
        # integration is implemented; it must never be treated as an OCI image.
        request.image = ImageSpec(uri=f"{DEFAULT_VM_SNAPSHOT_IMAGE_PREFIX}{snapshot_id}")
        request.snapshot_id = snapshot_id
        if request.extensions is None:
            request.extensions = {}
        request.extensions["snapshotType"] = SnapshotType.VM_SNAPSHOT.value
    else:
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
        # The persisted snapshot type is authoritative. Do not let a caller
        # supplied extension upgrade a Rootfs snapshot into the VM restore path.
        if request.extensions is not None:
            request.extensions.pop("snapshotType", None)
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
    "DEFAULT_VM_SNAPSHOT_IMAGE_PREFIX",
    "VM_SNAPSHOT_RESTORE_ENV",
    "ensure_vm_snapshot_restore_supported",
    "resolve_sandbox_image_from_request",
    "snapshot_restore_inflight",
    "unregister_snapshot_revalidator",
]
