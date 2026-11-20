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

Two restore contracts live here:

- Rootfs snapshots keep the legacy image-backed resolution: the persisted
  snapshot image is injected into ``request.image``.
- VM snapshots (OSEP-0015) resolve to a *restore marker context* only. The
  request keeps ``image=None``; the ``restoreFromSnapshot`` marker on the new
  BatchSandbox carries the restore contract, and the controller-side restore
  branch owns the lifecycle. This module never fabricates an OCI image for a
  VM snapshot.
"""

from __future__ import annotations

import json
import logging
import re
from dataclasses import replace
from datetime import datetime, timezone
from typing import NoReturn, cast

from fastapi import HTTPException, status
from starlette.concurrency import run_in_threadpool

from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
from opensandbox_server.repositories.snapshots.factory import create_snapshot_repository
from opensandbox_server.services.constants import SnapshotErrorCodes
from opensandbox_server.services.helpers import parse_memory_limit, parse_nano_cpus
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotType,
)
from opensandbox_server.services.constants import (
    SNAPSHOT_RESTORE_RUNTIME_GENERATION_EXTENSION,
    SNAPSHOT_RESTORE_RUNTIME_UID_EXTENSION,
)
from opensandbox_server.services.snapshot_runtime_factory import create_snapshot_runtime

logger = logging.getLogger(__name__)

DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT = ["tail", "-f", "/dev/null"]
DEFAULT_VM_SNAPSHOT_IMAGE_PREFIX = "osb-vm-snap/"

# Frozen resource units (OSEP-0015 §8): CPU in millicores, memory in MiB.
_MIB = 1024 * 1024


def is_vm_snapshot_restore_request(request: CreateSandboxRequest) -> bool:
    return bool(
        (request.snapshot_id or "").strip()
        and request.extensions
        and request.extensions.get("snapshotType") == SnapshotType.VM_SNAPSHOT.value
    )


def acquire_snapshot_restore_reference(
    snapshot_id: str,
    sandbox_id: str,
    *,
    snapshot_repository=None,
) -> SnapshotRecord:
    """Acquire a durable reference before creating a VM restore workload."""
    repository = snapshot_repository or create_snapshot_repository()
    reference = SnapshotRestoreReference(
        sandbox_id=sandbox_id,
        acquired_at=datetime.now(timezone.utc),
    )
    for _ in range(8):
        current = repository.get(snapshot_id)
        if current is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail={"code": SnapshotErrorCodes.SNAPSHOT_NOT_FOUND, "message": f"Snapshot {snapshot_id} not found"},
            )
        if current.status.state is not SnapshotState.READY:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": "SNAPSHOT::NOT_READY", "message": f"Snapshot {snapshot_id} is not ready for restore."},
            )
        if any(item.sandbox_id == sandbox_id for item in current.active_restore_references):
            return current
        acquired = repository.acquire_restore_reference(snapshot_id, reference)
        if acquired is not None:
            return acquired
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail={"code": "SNAPSHOT::RESTORE_REFERENCE_CONFLICT", "message": "Snapshot metadata changed while acquiring the restore reference; retry."},
    )


def release_snapshot_restore_reference(
    snapshot_id: str,
    sandbox_id: str,
    *,
    snapshot_repository=None,
) -> bool:
    """Release a durable restore reference after the workload is gone."""
    repository = snapshot_repository or create_snapshot_repository()
    for _ in range(8):
        current = repository.get(snapshot_id)
        if current is None:
            return True
        if not any(item.sandbox_id == sandbox_id for item in current.active_restore_references):
            return True
        released = repository.release_restore_reference(snapshot_id, sandbox_id)
        if released is not None:
            return True
    return False


def ensure_vm_snapshot_restore_supported(runtime_type: str, enabled: bool) -> None:
    """Reject VM restore until an explicit runtime integration gate is enabled."""
    if runtime_type != "kubernetes" or not enabled:
        raise HTTPException(
            status_code=status.HTTP_501_NOT_IMPLEMENTED,
            detail={
                "code": SnapshotErrorCodes.CAPABILITY_NOT_SUPPORTED,
                "message": (
                    "VMSnapshot restore requires the Kubernetes BatchSandbox "
                    "runtime integration and an explicit feature gate."
                ),
            },
        )


def _raise_runtime_incompatible(message: str) -> NoReturn:
    raise HTTPException(
        status_code=status.HTTP_400_BAD_REQUEST,
        detail={
            "code": SnapshotErrorCodes.RUNTIME_INCOMPATIBLE,
            "message": message,
        },
    )


def _raise_invalid_parameter(message: str) -> NoReturn:
    raise HTTPException(
        status_code=status.HTTP_400_BAD_REQUEST,
        detail={
            "code": "SANDBOX::INVALID_PARAMETER",
            "message": message,
        },
    )


def _normalize_cpu_millicores(raw) -> int | None:
    """CPU quantity → millicores; None when unset or unparseable."""
    if raw is None:
        return None
    nano = parse_nano_cpus(str(raw))
    if nano is None or nano <= 0 or nano % 1_000_000:
        return None
    return nano // 1_000_000


def _normalize_memory_mib(raw) -> int | None:
    """Memory quantity → MiB; None when unset or unparseable."""
    if raw is None:
        return None
    total_bytes = parse_memory_limit(str(raw))
    if total_bytes is None or total_bytes <= 0 or total_bytes % _MIB:
        return None
    return total_bytes // _MIB


def _frozen_int(resource_values: dict | None, key: str) -> int | None:
    if not isinstance(resource_values, dict) or not resource_values:
        return None
    raw = resource_values.get(key)
    if isinstance(raw, bool) or not isinstance(raw, (str, int)):
        return None
    if not re.fullmatch(r"[1-9][0-9]*", str(raw)):
        return None
    return int(raw)


def _ensure_vm_restore_metadata(config: SnapshotRestoreConfig) -> None:
    """Reject incomplete checkpoint metadata before inheritance or admission."""
    if _frozen_int(config.resources, "cpu") is None or _frozen_int(config.resources, "memory") is None:
        _raise_runtime_incompatible("VM snapshot metadata must freeze positive integer cpu (millicores) and memory (MiB).")
    fingerprint = config.runtime_fingerprint
    required = (
        "runtimeClassName", "kataCommit", "kataPatchSetDigest", "firecrackerVersion",
        "guestKernelDigest", "guestRootfsDigest", "kataAgentDigest", "containerdVersion",
        "runtimeConfigDigest", "cpuFeatureSet",
    )
    if not isinstance(fingerprint, dict) or any(
        not isinstance(fingerprint.get(key), str) or not fingerprint[key].strip()
        for key in required
    ):
        _raise_runtime_incompatible("VM snapshot metadata must contain the complete measured runtime fingerprint.")
    if not config.runtime_class_name or config.runtime_class_name != fingerprint["runtimeClassName"]:
        _raise_runtime_incompatible("VM snapshot metadata must contain a matching frozen runtime class.")
    artifact = config.artifact
    if (
        artifact is None
        or not artifact.uri.strip()
        or not re.fullmatch(r"sha256:[0-9a-f]{64}", artifact.digest or "")
        or type(artifact.size_bytes) is not int
        or artifact.size_bytes <= 0
    ):
        _raise_runtime_incompatible("VM snapshot metadata must contain an archive URI, SHA-256 digest and positive size.")


def _format_cpu(millicores: int) -> str:
    if millicores % 1000 == 0:
        return str(millicores // 1000)
    return f"{millicores}m"


def _format_memory(mib: int) -> str:
    if mib % 1024 == 0:
        return f"{mib // 1024}Gi"
    return f"{mib}Mi"


def _ensure_vm_restore_resources(
    request: CreateSandboxRequest,
    restore_config: SnapshotRestoreConfig,
) -> None:
    """
    Enforce the frozen CPU/memory contract (OSEP-0015 §8).

    Explicit caller values must equal the checkpoint-frozen values exactly —
    a vmstate restore cannot resize the VM. Values the caller omitted are
    inherited from the frozen template so the restored VM matches the
    checkpoint layout. A key that is present but unparseable is a stable
    parameter error: it must never fail-open into inheritance, which would
    silently resize the restored VM.
    """
    frozen_cpu = _frozen_int(restore_config.resources, "cpu")
    frozen_memory = _frozen_int(restore_config.resources, "memory")
    limits = dict(request.resource_limits.root or {}) if request.resource_limits else {}

    caller_cpu = _normalize_cpu_millicores(limits.get("cpu"))
    if "cpu" in limits and caller_cpu is None:
        _raise_invalid_parameter(
            f"resourceLimits.root.cpu '{limits['cpu']}' is not a valid CPU quantity; "
            "VM snapshot restore requires either a valid CPU value matching the "
            "snapshot or no CPU value at all."
        )
    if caller_cpu is not None and frozen_cpu is not None and caller_cpu != frozen_cpu:
        _raise_runtime_incompatible(
            f"Snapshot cpu is frozen at {_format_cpu(frozen_cpu)} "
            f"but the request asked for {limits['cpu']}; VM snapshot restore "
            "cannot resize the checkpointed VM."
        )
    caller_memory = _normalize_memory_mib(limits.get("memory"))
    if "memory" in limits and caller_memory is None:
        _raise_invalid_parameter(
            f"resourceLimits.root.memory '{limits['memory']}' is not a valid memory quantity; "
            "VM snapshot restore requires either a memory value matching the "
            "snapshot or no memory value at all."
        )
    if caller_memory is not None and frozen_memory is not None and caller_memory != frozen_memory:
        _raise_runtime_incompatible(
            f"Snapshot memory is frozen at {_format_memory(frozen_memory)} "
            f"but the request asked for {limits['memory']}; VM snapshot restore "
            "cannot resize the checkpointed VM."
        )

    # Inherit frozen values the caller did not provide.
    if frozen_cpu is not None and caller_cpu is None:
        limits["cpu"] = _format_cpu(frozen_cpu)
    if frozen_memory is not None and caller_memory is None:
        limits["memory"] = _format_memory(frozen_memory)
    if limits:
        # Snapshot requests require resourceLimits in schema validation.
        cast(ResourceLimits, request.resource_limits).root = limits


def _caller_runtime_fingerprint(request: CreateSandboxRequest) -> dict | None:
    """Parse extensions['runtimeFingerprint'] (JSON object); malformed input is
    a stable parameter error — it must never silently skip the fingerprint gate."""
    extensions = request.extensions or {}
    raw = extensions.get("runtimeFingerprint")
    if not raw:
        return None
    try:
        parsed = json.loads(raw)
    except (TypeError, ValueError):
        _raise_invalid_parameter(
            "extensions.runtimeFingerprint must be a JSON object of the expected "
            "runtime fingerprint; the provided value is not valid JSON."
        )
    if not isinstance(parsed, dict):
        _raise_invalid_parameter(
            "extensions.runtimeFingerprint must be a JSON object of the expected "
            "runtime fingerprint; the provided value is not an object."
        )
    return parsed


def _ensure_vm_restore_fingerprint(
    request: CreateSandboxRequest,
    restore_config: SnapshotRestoreConfig,
) -> None:
    """
    Runtime fingerprint equality is a hard scheduling gate (OSEP-0015 §10).

    When the caller supplies an expected fingerprint it must equal the frozen
    fingerprint with the *same key set*: a subset would let the caller skip
    gating on the fields it omitted, and extra keys mean the fingerprints
    simply differ. A mismatch must not degrade into a cold start or a
    cross-version restore.
    """
    frozen = restore_config.runtime_fingerprint
    expected = _caller_runtime_fingerprint(request)
    if not frozen or not expected:
        return
    missing = sorted(set(frozen) - set(expected))
    if missing:
        _raise_runtime_incompatible(
            f"Runtime fingerprint mismatch: snapshot froze keys {sorted(frozen)} "
            f"but the request expected {sorted(expected)} (missing {missing})."
        )
    extra = sorted(set(expected) - set(frozen))
    if extra:
        _raise_runtime_incompatible(
            f"Runtime fingerprint mismatch: snapshot froze keys {sorted(frozen)} "
            f"but the request expected {sorted(expected)} (unexpected {extra})."
        )
    for key, value in expected.items():
        if str(frozen.get(key)) != str(value):
            _raise_runtime_incompatible(
                f"Runtime fingerprint mismatch for '{key}': snapshot froze "
                f"'{frozen.get(key)}' but the request expected '{value}'."
            )


def _resolve_vm_snapshot_restore(
    request: CreateSandboxRequest,
    snapshot: SnapshotRecord,
    *,
    runtime_type: str,
    vm_snapshot_restore_enabled: bool,
) -> CreateSandboxRequest:
    """
    Resolve a VM snapshot restore request to its marker context.

    Unlike the Rootfs resolver this never fills ``request.image``: the restore
    contract travels on the BatchSandbox ``restoreFromSnapshot`` marker and the
    controller restore branch owns the lifecycle. Only control-plane validation
    (state gate, frozen resource equality, fingerprint gate) happens here.
    """
    ensure_vm_snapshot_restore_supported(runtime_type, vm_snapshot_restore_enabled)

    if request.entrypoint or request.env:
        _raise_invalid_parameter("VM snapshot restore preserves the captured process and cannot override entrypoint or env.")
    _ensure_vm_restore_metadata(snapshot.restore_config)
    # The metadata check above requires a nonempty runtime class.
    runtime_class = cast(str, snapshot.restore_config.runtime_class_name)
    if request.extensions is not None and "runtimeClassName" in request.extensions:
        if request.extensions["runtimeClassName"] != runtime_class:
            _raise_runtime_incompatible("Requested runtime class does not match the frozen VM snapshot runtime class.")
    _ensure_vm_restore_resources(request, snapshot.restore_config)
    _ensure_vm_restore_fingerprint(request, snapshot.restore_config)

    request.image = None
    request.snapshot_id = snapshot.id
    if request.extensions is None:
        request.extensions = {}
    request.extensions["snapshotType"] = SnapshotType.VM_SNAPSHOT.value
    request.extensions["runtimeClassName"] = runtime_class
    request.extensions[SNAPSHOT_RESTORE_RUNTIME_UID_EXTENSION] = cast(str, snapshot.restore_config.runtime_uid)
    request.extensions[SNAPSHOT_RESTORE_RUNTIME_GENERATION_EXTENSION] = str(snapshot.restore_config.runtime_generation)
    if not request.entrypoint:
        request.entrypoint = list(DEFAULT_SNAPSHOT_RESTORE_ENTRYPOINT)
    return request


def _resolve_rootfs_restore(
    request: CreateSandboxRequest,
    snapshot: SnapshotRecord,
) -> CreateSandboxRequest:
    """Legacy Rootfs image-backed resolution (unchanged contract)."""
    restore_image = (snapshot.restore_config.image or "").strip()
    if not restore_image:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail={
                "code": "SNAPSHOT::INVALID_RESTORE_CONFIG",
                "message": f"Snapshot {snapshot.id} does not have a restorable image.",
            },
        )

    request.image = ImageSpec(uri=restore_image, auth=None)
    request.snapshot_id = snapshot.id
    # The persisted snapshot type is authoritative. Do not let a caller
    # supplied extension upgrade a Rootfs snapshot into the VM restore path.
    if request.extensions is not None:
        request.extensions.pop("snapshotType", None)
    return request


def resolve_sandbox_image_from_request(
    request: CreateSandboxRequest,
    *,
    runtime_type: str = "",
    vm_snapshot_restore_enabled: bool = False,
    snapshot_runtime=None,
) -> CreateSandboxRequest:
    """
    Normalize a sandbox create request from a snapshot.

    Rootfs snapshots resolve to an effective image-backed request. VM
    snapshots resolve to a restore marker context (``request.image`` stays
    None) validated against the frozen checkpoint metadata.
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
                "code": SnapshotErrorCodes.SNAPSHOT_NOT_FOUND,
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
        try:
            runtime = snapshot_runtime or create_snapshot_runtime()
            current = runtime.inspect_snapshot(snapshot.id)
        except Exception as exc:
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={"code": "SNAPSHOT::RUNTIME_UNAVAILABLE", "message": "Unable to verify the VM snapshot CR; retry the request."},
            ) from exc
        if current.reason == "snapshot_runtime_inspect_failed":
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={"code": "SNAPSHOT::RUNTIME_UNAVAILABLE", "message": "Unable to verify the VM snapshot CR; retry the request."},
            )
        if current.error_code == "RUNTIME_INCOMPATIBLE":
            _raise_runtime_incompatible(current.message or "VM snapshot runtime metadata is incompatible.")
        if current.state is not SnapshotState.READY:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={"code": "SNAPSHOT::NOT_READY", "message": f"Snapshot {snapshot_id} is not ready in the authoritative runtime."},
            )
        if current.source_sandbox_id != snapshot.source_sandbox_id:
            _raise_runtime_incompatible("VM snapshot CR source does not match the persisted snapshot metadata.")
        config = snapshot.restore_config
        if (
            not config.runtime_uid
            or type(config.runtime_generation) is not int
            or config.runtime_generation <= 0
            or current.runtime_uid != config.runtime_uid
            or current.runtime_generation != config.runtime_generation
        ):
            _raise_runtime_incompatible("VM snapshot CR identity or generation does not match the accepted snapshot.")
        snapshot = replace(snapshot, restore_config=SnapshotRestoreConfig(
            artifact=current.artifact, runtime_fingerprint=current.runtime_fingerprint,
            resources=current.resources, runtime_class_name=current.runtime_class_name,
            runtime_uid=current.runtime_uid, runtime_generation=current.runtime_generation,
        ))
        request = _resolve_vm_snapshot_restore(
            request,
            snapshot,
            runtime_type=runtime_type,
            vm_snapshot_restore_enabled=vm_snapshot_restore_enabled,
        )
    else:
        request = _resolve_rootfs_restore(request, snapshot)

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
    "ensure_vm_snapshot_restore_supported",
    "resolve_sandbox_image_from_request",
    "is_vm_snapshot_restore_request",
    "acquire_snapshot_restore_reference",
    "release_snapshot_restore_reference",
]
