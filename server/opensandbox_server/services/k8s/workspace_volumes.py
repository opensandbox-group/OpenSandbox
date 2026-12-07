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

from collections.abc import Callable
from contextlib import contextmanager
from typing import Any, Iterator

from fastapi import HTTPException
from kubernetes.client.exceptions import ApiException

from opensandbox_server.api.schema import (
    CreateWorkspaceVolumeRequest,
    ListWorkspaceVolumesResponse,
    WorkspaceVolume,
    WorkspaceVolumeDetail,
)
from opensandbox_server.services.constants import (
    RESERVED_LABEL_PREFIX,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_TENANT_LABEL,
)
from opensandbox_server.services.helpers import build_pagination_info
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.client import (
    K8sClient,
    OPENSANDBOX_API_GROUP,
    OPENSANDBOX_API_VERSION,
    POOL_PLURAL,
)
from opensandbox_server.services.k8s.volume_helper import (
    batch_claim_names,
    build_pvc,
    pool_claim_refs,
    template_claim_names,
)
from opensandbox_server.services.validators import ensure_metadata_labels
from opensandbox_server.tenants.context import get_current_tenant


def _error(status: int, code: str, message: str) -> HTTPException:
    return HTTPException(status, detail={"code": f"VOLUME::{code}", "message": message})


@contextmanager
def volume_api_errors() -> Iterator[None]:
    try:
        yield
    except ApiException as exc:
        if exc.status == 409:
            raise _error(409, "CONFLICT", "The claim already exists or has changed.") from exc
        if exc.status in (400, 422):
            raise _error(
                400, "INVALID_REQUEST", "Kubernetes rejected the volume parameters."
            ) from exc
        raise _error(503, "UNAVAILABLE", "Kubernetes volume operations are unavailable.") from exc


def _tenant_name() -> str | None:
    tenant = get_current_tenant()
    return tenant.name if tenant else None


def workspace_mount_uid(pvc: Any) -> str | None:
    labels = pvc.metadata.labels or {}
    if labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "workspace":
        return None
    if labels.get(SANDBOX_TENANT_LABEL) != _tenant_name():
        raise _error(404, "NOT_FOUND", "Workspace volume not found.")
    if pvc.metadata.deletion_timestamp:
        raise _error(409, "DELETING", "The workspace volume is being released.")
    return pvc.metadata.uid


def _summary(pvc: Any) -> WorkspaceVolume:
    meta = pvc.metadata
    return WorkspaceVolume(
        claim_name=meta.name,
        uid=meta.uid,
        volume_name=pvc.spec.volume_name,
        labels={k: v for k, v in meta.labels.items() if not k.startswith(RESERVED_LABEL_PREFIX)},
        phase=getattr(pvc.status, "phase", None) or "Pending",
        deletion_pending=meta.deletion_timestamp is not None,
    )


class WorkspaceVolumeService:
    api_errors = staticmethod(volume_api_errors)

    def __init__(self, client: K8sClient, resolve_namespace: Callable[[], str], default_size: str):
        self.client = client
        self.resolve_namespace = resolve_namespace
        self.default_size = default_size

    def create(self, request: CreateWorkspaceVolumeRequest) -> WorkspaceVolume:
        ensure_metadata_labels(request.labels)
        labels = {**request.labels, SANDBOX_MANAGED_VOLUMES_LABEL: "workspace"}
        tenant = _tenant_name()
        if tenant is not None:
            labels[SANDBOX_TENANT_LABEL] = tenant
        if self._pool_references_claim(request.claim_name):
            raise _error(409, "IN_USE", "A shared Pool already references this claim name.")
        pvc = build_pvc(self.resolve_namespace(), request, self.default_size, labels)
        return _summary(self.client.create_pvc(self.resolve_namespace(), pvc))

    def list(
        self, labels: dict[str, str], page: int, page_size: int
    ) -> ListWorkspaceVolumesResponse:
        ensure_metadata_labels(labels)
        tenant = _tenant_name()
        selector = [
            f"{SANDBOX_MANAGED_VOLUMES_LABEL}=workspace",
            f"{SANDBOX_TENANT_LABEL}={tenant}"
            if tenant is not None
            else f"!{SANDBOX_TENANT_LABEL}",
        ]
        selector.extend(f"{key}={value}" for key, value in labels.items())
        pvcs = self.client.list_pvcs(self.resolve_namespace(), ",".join(selector))
        pvcs.sort(key=lambda pvc: pvc.metadata.name)
        start = (page - 1) * page_size
        return ListWorkspaceVolumesResponse(
            items=[_summary(pvc) for pvc in pvcs[start : start + page_size]],
            pagination=build_pagination_info(page, page_size, len(pvcs)),
        )

    def _owned(self, claim_name: str) -> Any:
        pvc = self.client.get_pvc(self.resolve_namespace(), claim_name)
        if pvc is not None:
            labels = pvc.metadata.labels or {}
            if (
                labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) != "workspace"
                or labels.get(SANDBOX_TENANT_LABEL) != _tenant_name()
            ):
                raise _error(404, "NOT_FOUND", "Workspace volume not found.")
        return pvc

    def _pool_references_claim(self, claim_name: str) -> bool:
        namespace = self.resolve_namespace()
        pools = self.client.list_custom_objects(
            OPENSANDBOX_API_GROUP,
            OPENSANDBOX_API_VERSION,
            namespace,
            POOL_PLURAL,
            fresh=True,
        )
        for pool in pools:
            spec = pool.get("spec") or {}
            if (namespace, claim_name) in pool_claim_refs(spec.get("template") or {}, namespace):
                return True
        return False

    def _references(self, claim_name: str) -> Iterator[dict]:
        from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

        # A pending or paused sandbox may have no Pod. Consult the API server,
        # since an informer can still be catching up to a successful mount.
        for provider in (BatchSandboxProvider, AgentSandboxProvider):
            workloads = self.client.list_custom_objects(
                provider.group,
                provider.version,
                self.resolve_namespace(),
                provider.plural,
                fresh=True,
            )
            for workload in workloads:
                spec = workload.get("spec") or {}
                names = (
                    batch_claim_names(spec) if provider is BatchSandboxProvider
                    else template_claim_names(spec.get("podTemplate") or {})
                )
                if claim_name in names:
                    yield workload["metadata"].get("labels") or {}
        for pod in self.client.list_pods(self.resolve_namespace()):
            if any(
                v.persistent_volume_claim and v.persistent_volume_claim.claim_name == claim_name
                for v in pod.spec.volumes or []
            ):
                yield pod.metadata.labels or {}

    def get(self, claim_name: str) -> WorkspaceVolumeDetail:
        pvc = self._owned(claim_name)
        if pvc is None:
            raise _error(404, "NOT_FOUND", "Workspace volume not found.")
        tenant = _tenant_name()
        ids = {
            labels[SANDBOX_ID_LABEL]
            for labels in self._references(claim_name)
            if labels.get(SANDBOX_ID_LABEL) and labels.get(SANDBOX_TENANT_LABEL) == tenant
        }
        return WorkspaceVolumeDetail(**_summary(pvc).model_dump(), sandbox_ids=sorted(ids))

    def release(self, claim_name: str, expected_uid: str | None) -> bool:
        """Return True once the requested PVC is absent."""
        pvc = self._owned(claim_name)
        if pvc is None:
            return True
        meta = pvc.metadata
        if expected_uid is not None and expected_uid != meta.uid:
            raise _error(409, "UID_MISMATCH", "The volume UID has changed.")
        if meta.deletion_timestamp:
            return False
        if (
            self._pool_references_claim(claim_name)
            or next(self._references(claim_name), None) is not None
        ):
            raise _error(409, "IN_USE", "A Pool, sandbox or Pod still references this volume.")
        self.client.delete_pvc(
            self.resolve_namespace(),
            claim_name,
            uid=meta.uid,
            resource_version=meta.resource_version,
        )
        current = self.client.get_pvc(self.resolve_namespace(), claim_name)
        if current is not None and current.metadata.uid != meta.uid:
            raise _error(409, "UID_MISMATCH", "The volume UID has changed.")
        return current is None

    def confirm_mounts(self, claims: dict[str, str], sandbox_id: str) -> None:
        # Publish the new reference after its CR exists. Concurrent release
        # either observes the CR or loses its PVC resourceVersion precondition.
        for name, uid in claims.items():
            try:
                pvc = self.client.patch_pvc(
                    self.resolve_namespace(),
                    name,
                    {
                        "metadata": {
                            "uid": uid,
                            "annotations": {"opensandbox.io/last-workspace-mount": sandbox_id},
                        }
                    },
                )
            except ApiException as exc:
                if exc.status in (404, 409, 422):
                    raise _error(409, "CONFLICT", "Workspace changed while mounting it.") from exc
                raise
            if workspace_mount_uid(pvc) != uid:
                raise _error(409, "CONFLICT", "Workspace changed while mounting it.")
