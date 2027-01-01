# Copyright 2026 The OpenSandbox Authors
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

"""Best-effort sandbox lifecycle history writes (async, non-blocking for API latency)."""

from __future__ import annotations

import logging
import re
import threading
from concurrent.futures import ThreadPoolExecutor
from contextvars import ContextVar
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, Callable, TypeVar

from fastapi import BackgroundTasks, HTTPException

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    RenewSandboxExpirationResponse,
    ResourceLimits,
    Sandbox,
)
from opensandbox_server.config import get_config
from opensandbox_server.repositories.lifecycle_history.factory import get_lifecycle_history_repository
from opensandbox_server.tenants.context import get_current_tenant

logger = logging.getLogger(__name__)


@dataclass(frozen=True, slots=True)
class LifecycleHistoryShape:
    """Image and resource limits the runtime actually scheduled."""

    image_uri: str | None
    resource_limits: ResourceLimits | None
    artifact_refs: dict[str, str] | None = None


_audit_shape: ContextVar[LifecycleHistoryShape | None] = ContextVar(
    "lifecycle_history_shape",
    default=None,
)


def publish_lifecycle_history_shape(
    *,
    image_uri: str | None,
    resource_limits: ResourceLimits | None,
    artifact_refs: dict[str, str] | None = None,
) -> None:
    """Remember the scheduled shape until the create route records the audit."""
    _audit_shape.set(
        LifecycleHistoryShape(
            image_uri=image_uri,
            resource_limits=resource_limits,
            artifact_refs=artifact_refs,
        )
    )


def take_lifecycle_history_shape() -> LifecycleHistoryShape | None:
    shape = _audit_shape.get()
    _audit_shape.set(None)
    return shape


def shape_from_pool_manifest(pool: dict[str, Any]) -> LifecycleHistoryShape:
    """Read the sandbox container from a Pool CR. Caller limits are not used."""
    template = (pool.get("spec") or {}).get("template") or {}
    spec = template.get("spec") or {}
    containers = spec.get("containers") or []
    container: dict[str, Any] | None = None
    if isinstance(containers, list):
        for item in containers:
            if isinstance(item, dict) and item.get("name") == "sandbox":
                container = item
                break
        if container is None:
            container = next((item for item in containers if isinstance(item, dict)), None)
    image_uri = None
    resource_limits = None
    if isinstance(container, dict):
        raw_image = container.get("image")
        image_uri = str(raw_image) if raw_image else None
        raw_limits = (container.get("resources") or {}).get("limits") or {}
        if isinstance(raw_limits, dict):
            root: dict[str, str] = {}
            if raw_limits.get("cpu") is not None:
                root["cpu"] = str(raw_limits["cpu"])
            if raw_limits.get("memory") is not None:
                root["memory"] = str(raw_limits["memory"])
            if root:
                resource_limits = ResourceLimits(root=root)
    return LifecycleHistoryShape(image_uri=image_uri, resource_limits=resource_limits)


def shape_from_template_spec(
    source_image: str | None,
    resource_limits: dict[str, Any] | None,
    *,
    artifact_refs: dict[str, str] | None = None,
) -> LifecycleHistoryShape:
    """Guest shape baked into a template. Defaults match the template CRD."""
    from opensandbox_server.services.templates.template_service import (
        DEFAULT_MEMORY,
        DEFAULT_VCPU,
    )

    limits = resource_limits or {}
    return LifecycleHistoryShape(
        image_uri=source_image or None,
        resource_limits=ResourceLimits(
            root={
                "cpu": str(limits.get("cpu") or DEFAULT_VCPU),
                "memory": str(limits.get("memory") or DEFAULT_MEMORY),
            }
        ),
        artifact_refs=artifact_refs,
    )


_MEMORY_RE = re.compile(
    r"^(\d+(?:\.\d+)?)\s*(Ki|Mi|Gi|Ti|K|M|G|T)?$",
    re.IGNORECASE,
)


def lifecycle_history_enabled() -> bool:
    cfg = get_config()
    return cfg.store.type == "postgresql" and cfg.store.lifecycle_history.enabled


def _tenant_context() -> tuple[str, str]:
    tenant = get_current_tenant()
    if tenant is not None:
        return tenant.name, tenant.namespace
    cfg = get_config()
    ns = ""
    if cfg.kubernetes is not None and cfg.kubernetes.namespace:
        ns = cfg.kubernetes.namespace
    return "", ns


def _image_uri_from_request(request: CreateSandboxRequest) -> str | None:
    if request.image is not None and request.image.uri:
        return str(request.image.uri)
    return None


def _image_uri_from_sandbox(sandbox: Sandbox | None) -> str | None:
    if sandbox is None or sandbox.image is None:
        return None
    uri = sandbox.image.uri
    return str(uri) if uri else None


def _limits_from_resource_limits(
    limits: ResourceLimits | None,
) -> tuple[str | None, str | None, float | None, float | None]:
    root = limits.root if limits is not None else None
    if not root:
        return None, None, None, None
    cpu = root.get("cpu")
    memory = root.get("memory")
    cpu_s = str(cpu) if cpu is not None else None
    mem_s = str(memory) if memory is not None else None
    return cpu_s, mem_s, _parse_cpu_cores(cpu_s), _parse_memory_gi(mem_s)


def _limits_from_request(request: CreateSandboxRequest) -> tuple[str | None, str | None, float | None, float | None]:
    return _limits_from_resource_limits(request.resource_limits)


def _parse_cpu_cores(value: str | None) -> float | None:
    if not value:
        return None
    raw = value.strip()
    if raw.endswith("m"):
        try:
            return float(raw[:-1]) / 1000.0
        except ValueError:
            return None
    try:
        return float(raw)
    except ValueError:
        return None


def _parse_memory_gi(value: str | None) -> float | None:
    if not value:
        return None
    raw = value.strip()
    # Integer quantities, including a bare byte count, follow parse_memory_limit.
    from opensandbox_server.services.helpers import parse_memory_limit

    nbytes = parse_memory_limit(raw)
    if nbytes is not None:
        return nbytes / (1024**3)
    m = _MEMORY_RE.match(raw)
    if not m:
        return None
    num = float(m.group(1))
    unit = (m.group(2) or "").upper()
    if unit in ("KI", "K"):
        return num * 1024 / (1024**3)
    if unit in ("MI", "M"):
        return num / 1024
    if unit == "":
        return num / (1024**3)
    if unit in ("GI", "G"):
        return num
    if unit in ("TI", "T"):
        return num * 1024
    return num / (1024**3)


def _history_metadata(metadata: dict[str, str] | None) -> dict[str, str] | None:
    """Sandbox metadata is the label map stored on lifecycle history rows."""
    if metadata is None:
        return None
    labels: dict[str, str] = {}
    for key, value in metadata.items():
        if value is None:
            continue
        name = str(key).strip()
        if name:
            labels[name] = str(value)
    return labels


def _ensure_utc(dt: datetime | None) -> datetime | None:
    if dt is None:
        return None
    if dt.tzinfo is None:
        return dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc)


def resolve_history_backend_type(
    request: CreateSandboxRequest,
    sandbox_id: str,
) -> str | None:
    """Derive history backend_type from create routing — no post-create I/O."""
    runtime = get_config().runtime.type.lower()
    if runtime == "docker":
        return "docker"
    if (request.template_id or "").strip():
        return "fast-sandbox"
    snapshot_backend = getattr(request, "resolved_snapshot_backend", None)
    if (request.snapshot_id or "").strip() and snapshot_backend == "fsb":
        return "fast-sandbox"
    if sandbox_id.startswith("fsb-"):
        return "fast-sandbox"
    return "kubernetes"


def load_sandbox_for_history_delete(load: Callable[[], Sandbox]) -> Sandbox | None:
    """Read the pre-delete sandbox only when audit will store it."""
    if not lifecycle_history_enabled():
        return None
    try:
        return load()
    except HTTPException:
        return None
    except Exception:
        logger.warning("lifecycle history pre-delete read failed", exc_info=True)
        return None


def schedule_lifecycle_history_create(
    background_tasks: BackgroundTasks,
    request: CreateSandboxRequest,
    response: CreateSandboxResponse,
) -> None:
    # Always consume a published shape so it cannot leak into a later request.
    shape = take_lifecycle_history_shape()
    if not lifecycle_history_enabled():
        return
    backend_type = resolve_history_backend_type(request, response.id)
    tenant_name, namespace = _tenant_context()
    if shape is not None:
        image_uri = shape.image_uri
        cpu_limit, memory_limit, cpu_cores, memory_gi = _limits_from_resource_limits(
            shape.resource_limits
        )
    else:
        image_uri = _image_uri_from_request(request)
        cpu_limit, memory_limit, cpu_cores, memory_gi = _limits_from_request(request)
    background_tasks.add_task(
        _record_create,
        sandbox_id=response.id,
        tenant_name=tenant_name,
        namespace=namespace,
        state=response.status.state if response.status else None,
        image_uri=image_uri,
        lifecycle_created_at=_ensure_utc(response.created_at),
        expires_at=_ensure_utc(response.expires_at),
        cpu_limit=cpu_limit,
        memory_limit=memory_limit,
        cpu_cores=cpu_cores,
        memory_gi=memory_gi,
        create_request=_provenance_snapshot(
            request,
            resolved_image_uri=image_uri,
            artifact_refs=shape.artifact_refs if shape is not None else None,
        ),
        metadata=_history_metadata(request.metadata or response.metadata),
        backend_type=backend_type,
    )


def schedule_lifecycle_history_metadata(
    background_tasks: BackgroundTasks,
    sandbox: Sandbox,
) -> None:
    """Replace the open history row's label map with the sandbox's current metadata."""
    if not lifecycle_history_enabled():
        return
    labels = _history_metadata(sandbox.metadata) if sandbox.metadata is not None else {}
    background_tasks.add_task(
        _record_metadata,
        sandbox_id=sandbox.id,
        metadata=labels or {},
    )


def schedule_lifecycle_history_delete(
    background_tasks: BackgroundTasks,
    sandbox_id: str,
    final_sandbox: Sandbox | None,
) -> None:
    if not lifecycle_history_enabled():
        return
    tenant_name, namespace = _tenant_context()
    if final_sandbox is not None:
        state = final_sandbox.status.state if final_sandbox.status else None
        background_tasks.add_task(
            _record_delete,
            sandbox_id=sandbox_id,
            tenant_name=tenant_name,
            namespace=namespace,
            final_state=state,
            image_uri=_image_uri_from_sandbox(final_sandbox),
            lifecycle_created_at=_ensure_utc(final_sandbox.created_at),
            expires_at=_ensure_utc(final_sandbox.expires_at),
            metadata=_history_metadata(final_sandbox.metadata),
        )
    else:
        background_tasks.add_task(
            _record_delete,
            sandbox_id=sandbox_id,
            tenant_name=tenant_name,
            namespace=namespace,
            final_state=None,
            image_uri=None,
            lifecycle_created_at=None,
            expires_at=None,
        )


# Expiration writes go through one thread, in the order the changes were applied,
# so the HTTP route never waits on PostgreSQL (OSEP-0029 Goal 4). The expiry
# update is last-write-wins, so only the newest pending deadline per sandbox is
# kept: the backlog is bounded by the number of sandboxes, not changes.
_renew_writer: ThreadPoolExecutor | None = None
_renew_writer_guard = threading.Lock()
_pending_renewals: dict[str, datetime] = {}
# Striped so the lock table stays a fixed size however many sandboxes renew.
_renew_order_locks = tuple(threading.Lock() for _ in range(64))
_ExpirationUpdateResult = TypeVar("_ExpirationUpdateResult")


def _write_pending_renewal(sandbox_id: str) -> None:
    with _renew_writer_guard:
        expires_at = _pending_renewals.pop(sandbox_id, None)
    if expires_at is not None:
        _record_expiration(sandbox_id=sandbox_id, expires_at=expires_at)


def _submit_renew_write(sandbox_id: str, expires_at: datetime) -> None:
    global _renew_writer
    with _renew_writer_guard:
        already_queued = sandbox_id in _pending_renewals
        _pending_renewals[sandbox_id] = expires_at
        if already_queued:
            return
        try:
            if _renew_writer is None:
                _renew_writer = ThreadPoolExecutor(
                    max_workers=1, thread_name_prefix="lifecycle-history-renew"
                )
            _renew_writer.submit(_write_pending_renewal, sandbox_id)
        except Exception:
            _pending_renewals.pop(sandbox_id, None)
            raise


def renew_with_lifecycle_history(
    sandbox_id: str,
    renew: Callable[[], RenewSandboxExpirationResponse],
) -> RenewSandboxExpirationResponse:
    """Run ``renew`` and queue its deadline for lifecycle history (OSEP-0029 R10)."""
    return update_expiration_with_lifecycle_history(
        sandbox_id, renew, lambda result: result.expires_at
    )


def update_expiration_with_lifecycle_history(
    sandbox_id: str,
    update: Callable[[], _ExpirationUpdateResult],
    confirmed_expiration: Callable[[_ExpirationUpdateResult], datetime | None],
) -> _ExpirationUpdateResult:
    """Run a deadline change and asynchronously record any confirmed expiration.

    Expiration changes from resume and renewal share the same lock within this
    process, so the writer observes them in the order they were applied.

    The lock is striped and held across ``update()``, so a slow change can delay
    updates for other sandboxes that hash to the same stripe.
    """
    if not lifecycle_history_enabled():
        return update()
    with _renew_order_locks[hash(sandbox_id) % len(_renew_order_locks)]:
        result = update()
        try:
            expires_at = _ensure_utc(confirmed_expiration(result))
            if expires_at is not None:
                _submit_renew_write(sandbox_id, expires_at)
        except Exception:
            logger.exception(f"could not queue lifecycle history expiration for sandbox {sandbox_id}")
    return result


def drain_lifecycle_history_renewals() -> None:
    """Wait for queued renewal writes and stop the writer; the next renewal starts a new one."""
    global _renew_writer
    with _renew_writer_guard:
        writer, _renew_writer = _renew_writer, None
    if writer is not None:
        writer.shutdown(wait=True)


def record_lifecycle_history_expired(sandbox_id: str, final_sandbox: Sandbox | None) -> None:
    """A runtime removed the sandbox at its TTL, with no DELETE route (OSEP-0029 R10).

    Runs on the runtime's own thread, so there is no tenant context: the row
    keeps the tenant and namespace its create write recorded.
    """
    if not lifecycle_history_enabled():
        return
    _record_delete(
        sandbox_id=sandbox_id,
        tenant_name="",
        namespace="",
        final_state=final_sandbox.status.state if final_sandbox and final_sandbox.status else None,
        image_uri=_image_uri_from_sandbox(final_sandbox),
        lifecycle_created_at=_ensure_utc(final_sandbox.created_at) if final_sandbox else None,
        expires_at=_ensure_utc(final_sandbox.expires_at) if final_sandbox else None,
        metadata=_history_metadata(final_sandbox.metadata) if final_sandbox else None,
    )


def _provenance_snapshot(
    request: CreateSandboxRequest,
    *,
    resolved_image_uri: str | None,
    artifact_refs: dict[str, str] | None = None,
) -> dict[str, Any]:
    template_id = (request.template_id or "").strip()
    snapshot_id = (request.snapshot_id or "").strip()
    pool_ref = ((request.extensions or {}).get("poolRef") or "").strip()
    if snapshot_id:
        kind = "snapshot"
    elif template_id:
        kind = "template"
    elif pool_ref and request.image is None:
        kind = "pool"
    else:
        kind = "image"
    provenance: dict[str, Any] = {"provisioning_kind": kind}
    requested_image = _image_uri_from_request(request)
    if requested_image:
        provenance["requested_image"] = requested_image
    if template_id:
        provenance["template_id"] = template_id
    if snapshot_id:
        provenance["snapshot_id"] = snapshot_id
    if pool_ref:
        provenance["pool_ref"] = pool_ref
    if resolved_image_uri:
        provenance["resolved_image_uri"] = resolved_image_uri
    if artifact_refs:
        provenance["artifact_refs"] = artifact_refs
    return provenance


def _record_create(**fields: Any) -> None:
    try:
        repo = get_lifecycle_history_repository()
        if repo is None:
            return
        repo.upsert_created(**fields)
    except Exception:
        logger.exception(
            f"lifecycle history create failed for sandbox {fields.get('sandbox_id')}"
        )


def _record_metadata(*, sandbox_id: str, metadata: dict[str, str]) -> None:
    try:
        repo = get_lifecycle_history_repository()
        if repo is None:
            return
        repo.update_metadata(sandbox_id, metadata)
    except Exception:
        logger.exception(f"lifecycle history metadata update failed for sandbox {sandbox_id}")


def _record_expiration(*, sandbox_id: str, expires_at: datetime | None) -> None:
    if expires_at is None:
        return
    try:
        repo = get_lifecycle_history_repository()
        if repo is None:
            return
        repo.update_expiration(sandbox_id, expires_at)
    except Exception:
        logger.exception(f"lifecycle history renew update failed for sandbox {sandbox_id}")


def _record_delete(**fields: Any) -> None:
    try:
        repo = get_lifecycle_history_repository()
        if repo is None:
            return
        repo.mark_deleted(**fields)
    except Exception:
        logger.exception(
            f"lifecycle history delete failed for sandbox {fields.get('sandbox_id')}"
        )
