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

from _thread import LockType
from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from threading import Lock
from uuid import uuid4
from weakref import WeakValueDictionary

from docker import APIClient
from docker.errors import APIError, DockerException, NotFound
from fastapi import HTTPException
from requests.exceptions import RequestException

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
)
from opensandbox_server.services.helpers import build_pagination_info
from opensandbox_server.services.validators import ensure_metadata_labels

WORKSPACE_UID_LABEL = "opensandbox.io/workspace-uid"
_CREATION_TOKEN_LABEL = "opensandbox.io/volume-creation-token"
# A task label such as com.docker.volume.anonymous must remain application
# metadata; publishing it verbatim can change how Docker treats the volume.
TASK_LABEL_PREFIX = f"{RESERVED_LABEL_PREFIX}task-label."


def provisioning_labels(retained: bool) -> dict[str, str]:
    # Docker create_volume can return an existing volume. The token identifies
    # the winning creator even when two sandbox requests race for the same name.
    return {
        SANDBOX_MANAGED_VOLUMES_LABEL: "server",
        (WORKSPACE_UID_LABEL if retained else _CREATION_TOKEN_LABEL): str(uuid4()),
    }


def _error(status: int, code: str, message: str) -> HTTPException:
    return HTTPException(status, detail={"code": f"VOLUME::{code}", "message": message})


def _is_workspace(volume: dict) -> bool:
    labels = volume.get("Labels") or {}
    return labels.get(SANDBOX_MANAGED_VOLUMES_LABEL) == "server" and bool(
        labels.get(WORKSPACE_UID_LABEL)
    )


def _summary(volume: dict) -> WorkspaceVolume:
    labels = volume["Labels"]
    return WorkspaceVolume(
        claim_name=volume["Name"],
        uid=labels[WORKSPACE_UID_LABEL],
        labels={
            k.removeprefix(TASK_LABEL_PREFIX): v
            for k, v in labels.items()
            if k.startswith(TASK_LABEL_PREFIX)
        },
        volume_name=volume["Name"],
        phase="Bound",
        deletion_pending=False,
    )


@dataclass
class _ClaimUse:
    lock: LockType = field(default_factory=Lock)
    pending: set[str] = field(default_factory=set)


class DockerWorkspaceVolumeService:
    def __init__(self, api: APIClient):
        self.api = api
        self._guard = Lock()
        self._claims: WeakValueDictionary[str, _ClaimUse] = WeakValueDictionary()

    @staticmethod
    @contextmanager
    def api_errors() -> Iterator[None]:
        try:
            yield
        except APIError as exc:
            if exc.status_code == 409:
                raise _error(409, "CONFLICT", "Docker reports a volume conflict.") from exc
            if exc.status_code == 400:
                raise _error(
                    400, "INVALID_REQUEST", "Docker rejected the volume parameters."
                ) from exc
            raise _error(503, "UNAVAILABLE", "Docker volume operations are unavailable.") from exc
        except (DockerException, RequestException) as exc:
            raise _error(503, "UNAVAILABLE", "Docker volume operations are unavailable.") from exc

    def _use(self, name: str) -> _ClaimUse:
        with self._guard:
            use = self._claims.get(name)
            if use is None:
                use = _ClaimUse()
                self._claims[name] = use
            return use

    @contextmanager
    def volume_change(self, name: str) -> Iterator[None]:
        use = self._use(name)
        with use.lock:
            yield

    @contextmanager
    def mounting(self, names: set[str], sandbox_id: str) -> Iterator[None]:
        # Docker has no reference until container creation; subPath is a bind
        # mount even afterwards. Publish pending uses before inspecting volumes.
        uses = [self._use(name) for name in names]
        try:
            for use in uses:
                with use.lock:
                    use.pending.add(sandbox_id)
            yield
        finally:
            for use in uses:
                with use.lock:
                    use.pending.discard(sandbox_id)

    def create(self, request: CreateWorkspaceVolumeRequest) -> WorkspaceVolume:
        ensure_metadata_labels(request.labels)
        labels = provisioning_labels(retained=True)
        labels.update({f"{TASK_LABEL_PREFIX}{k}": v for k, v in request.labels.items()})
        with self.volume_change(request.claim_name):
            volume = self.api.create_volume(name=request.claim_name, labels=labels)
            if (volume.get("Labels") or {}).get(WORKSPACE_UID_LABEL) != labels[WORKSPACE_UID_LABEL]:
                raise _error(409, "CONFLICT", "The volume name already exists.")
            return _summary(volume)

    def list(
        self, labels: dict[str, str], page: int, page_size: int
    ) -> ListWorkspaceVolumesResponse:
        ensure_metadata_labels(labels)
        selector = [
            WORKSPACE_UID_LABEL,
            *(f"{TASK_LABEL_PREFIX}{k}={v}" for k, v in labels.items()),
        ]
        volumes = self.api.volumes(filters={"label": selector})["Volumes"] or []
        items = sorted((v for v in volumes if _is_workspace(v)), key=lambda v: v["Name"])
        start = (page - 1) * page_size
        return ListWorkspaceVolumesResponse(
            items=[_summary(v) for v in items[start : start + page_size]],
            pagination=build_pagination_info(page, page_size, len(items)),
        )

    def _owned(self, name: str) -> dict | None:
        try:
            volume = self.api.inspect_volume(name)
        except NotFound:
            return None
        if not _is_workspace(volume):
            raise _error(404, "NOT_FOUND", "Workspace volume not found.")
        return volume

    def _references(self, volume: dict) -> Iterator[dict]:
        mountpoint = volume["Mountpoint"].rstrip("/")
        for container in self.api.containers(all=True):
            for mount in container["Mounts"]:
                if mount["Type"] == "volume" and mount.get("Name") == volume["Name"]:
                    yield container
                    break
                if mount["Type"] == "bind" and mountpoint:
                    source = mount["Source"]
                    if source == mountpoint or source.startswith(mountpoint + "/"):
                        yield container
                        break

    def get(self, claim_name: str) -> WorkspaceVolumeDetail:
        use = self._use(claim_name)
        with use.lock:
            volume = self._owned(claim_name)
            if volume is None:
                raise _error(404, "NOT_FOUND", "Workspace volume not found.")
            ids = set(use.pending)
            for container in self._references(volume):
                sandbox_id = (container.get("Labels") or {}).get(SANDBOX_ID_LABEL)
                if sandbox_id:
                    ids.add(sandbox_id)
            return WorkspaceVolumeDetail(**_summary(volume).model_dump(), sandbox_ids=sorted(ids))

    def release(self, claim_name: str, expected_uid: str | None) -> bool:
        use = self._use(claim_name)
        with use.lock:
            volume = self._owned(claim_name)
            if volume is None:
                return True
            if expected_uid is not None and expected_uid != volume["Labels"][WORKSPACE_UID_LABEL]:
                raise _error(409, "UID_MISMATCH", "The volume UID has changed.")
            if use.pending or next(self._references(volume), None) is not None:
                raise _error(409, "IN_USE", "A sandbox or container still references this volume.")
            try:
                self.api.remove_volume(claim_name)
            except NotFound:
                pass
            return True
