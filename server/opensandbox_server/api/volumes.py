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

from typing import Annotated, Iterator
from urllib.parse import parse_qsl
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Path, Query, Response

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import (
    ClaimName,
    CreateWorkspaceVolumeRequest,
    ListWorkspaceVolumesResponse,
    WorkspaceVolume,
    WorkspaceVolumeDetail,
)
from opensandbox_server.services.docker.workspace_volumes import DockerWorkspaceVolumeService
from opensandbox_server.services.k8s.workspace_volumes import WorkspaceVolumeService

WorkspaceBackend = WorkspaceVolumeService | DockerWorkspaceVolumeService

router = APIRouter(prefix="/volumes", tags=["Volumes"])


def _volume_service() -> Iterator[WorkspaceBackend]:
    service = getattr(lifecycle.sandbox_service, "workspace_volumes", None)
    if service is None:
        raise HTTPException(
            501,
            detail={
                "code": "VOLUME::UNSUPPORTED",
                "message": "This runtime does not support workspace volumes.",
            },
        )
    with service.api_errors():
        yield service


VolumeService = Annotated[WorkspaceBackend, Depends(_volume_service)]
ClaimPath = Annotated[ClaimName, Path(alias="claimName")]


@router.post("", status_code=201)
def create_workspace_volume(
    request: CreateWorkspaceVolumeRequest, service: VolumeService
) -> WorkspaceVolume:
    return service.create(request)


@router.get("")
def list_workspace_volumes(
    service: VolumeService,
    labels: str | None = Query(None),
    page: int = Query(1, ge=1),
    page_size: int = Query(20, ge=1, le=200, alias="pageSize"),
) -> ListWorkspaceVolumesResponse:
    try:
        filters = (
            dict(parse_qsl(labels, keep_blank_values=True, strict_parsing=True)) if labels else {}
        )
    except ValueError as exc:
        raise HTTPException(
            400,
            detail={"code": "VOLUME::INVALID_LABELS", "message": "Expected key=value label pairs."},
        ) from exc
    return service.list(filters, page, page_size)


@router.get("/{claimName}")
def get_workspace_volume(claim_name: ClaimPath, service: VolumeService) -> WorkspaceVolumeDetail:
    return service.get(claim_name)


@router.delete(
    "/{claimName}", status_code=204, responses={202: {"description": "PVC deletion is pending"}}
)
def release_workspace_volume(
    claim_name: ClaimPath, service: VolumeService, uid: UUID | None = None
) -> Response:
    removed = service.release(claim_name, str(uid) if uid is not None else None)
    return Response(status_code=204 if removed else 202)
