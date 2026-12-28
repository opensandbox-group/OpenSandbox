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

"""
API routes for fsb template management.

Templates declare fast-sandbox golden-image builds; the server persists the
catalog, projects each row onto a SandboxTemplate CRD, and reports the
asynchronous build status. Available on the kubernetes runtime.
"""

import threading
from typing import Optional

from fastapi import APIRouter, Query, status
from fastapi.exceptions import HTTPException
from fastapi.responses import Response

from opensandbox_server.api.schema import (
    CreateFsbTemplateRequest,
    ErrorResponse,
    FsbTemplate,
    ListFsbTemplatesResponse,
)
from opensandbox_server.config import get_config
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.helpers import build_pagination_info
from opensandbox_server.services.templates.template_service import (
    FastSandboxTemplateService,
    template_to_response,
)
from opensandbox_server.services.validators import parse_metadata_query

router = APIRouter(tags=["Templates"])

_TEMPLATE_NOT_K8S_DETAIL = {
    "code": SandboxErrorCodes.FSB_UNSUPPORTED,
    "message": "Template management requires the kubernetes runtime.",
}

_service: Optional[FastSandboxTemplateService] = None
_service_lock = threading.Lock()


def _get_template_service() -> FastSandboxTemplateService:
    """Lazily resolve the template service, raising 501 for non-Kubernetes runtimes.

    Reuses the FastSandboxService template service when active so routes and
    template-based sandbox creation share one K8s informer set and DB pool.
    """
    global _service
    if _service is not None:
        return _service
    config = get_config()
    if config.runtime.type == "docker" or config.kubernetes is None:
        raise HTTPException(
            status_code=status.HTTP_501_NOT_IMPLEMENTED,
            detail=_TEMPLATE_NOT_K8S_DETAIL,
        )

    from opensandbox_server.api import lifecycle as lifecycle_api
    from opensandbox_server.services.composite_service import CompositeSandboxService
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    active_sandbox_service = getattr(lifecycle_api, "sandbox_service", None)
    fsb_service: Optional[FastSandboxService] = None
    if isinstance(active_sandbox_service, CompositeSandboxService):
        fsb_service = active_sandbox_service.fsb_service
    elif isinstance(active_sandbox_service, FastSandboxService):
        fsb_service = active_sandbox_service
    if fsb_service is not None and getattr(fsb_service, "_app_config", None) is config:
        return fsb_service.resolve_template_service()

    with _service_lock:
        if _service is None:
            svc = FastSandboxTemplateService(config)
            # The watch is the only CR->DB phase path; reads trust the DB.
            svc.start_background_sync()
            _service = svc
        return _service


def close_template_service() -> None:
    global _service
    with _service_lock:
        svc = _service
        _service = None
    if svc is not None:
        svc.close()


@router.post(
    "/templates",
    response_model=FsbTemplate,
    response_model_exclude_none=True,
    status_code=status.HTTP_201_CREATED,
    responses={
        201: {"description": "Template build accepted; phase starts at Pending"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        409: {"model": ErrorResponse, "description": "A template build with the same name already exists"},
        501: {"model": ErrorResponse, "description": "Template management is not supported in this runtime"},
        503: {"model": ErrorResponse, "description": "SandboxTemplate CRDs are temporarily unavailable"},
    },
)
def create_template(request: CreateFsbTemplateRequest) -> FsbTemplate:
    """
    Create a fsb template (golden-image build).

    The build runs asynchronously in fast-sandbox: the response carries
    ``status.phase: Pending``; poll ``GET /templates/{templateId}`` until
    ``Succeeded`` (or ``Failed``). Only ``Succeeded`` templates can be used
    for template-based sandbox creation. Kernel, execd and guest init are
    server-side build inputs supplied from the ``[kubernetes]`` configuration.
    """
    record = _get_template_service().create_template(request)
    return template_to_response(record)


@router.get(
    "/templates",
    response_model=ListFsbTemplatesResponse,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Paginated collection of templates"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        501: {"model": ErrorResponse, "description": "Template management is not supported in this runtime"},
    },
)
def list_templates(
    page: int = Query(1, ge=1, description="Page number"),
    page_size: int = Query(20, ge=1, le=200, alias="pageSize", description="Items per page"),
    metadata: Optional[str] = Query(
        None,
        description="Metadata filter as URL-encoded key-value pairs with AND logic (e.g. project%3DApollo%26env%3Dprod)",
    ),
) -> ListFsbTemplatesResponse:
    """
    List the current tenant's templates.

    Results are scoped to the tenant's fast-sandbox namespace; other
    tenants' templates are never returned.
    """
    metadata_filter = parse_metadata_query(metadata, keep_empty=True)
    items, total_items = _get_template_service().list_templates(
        metadata=metadata_filter,
        page=page,
        page_size=page_size,
    )
    return ListFsbTemplatesResponse(
        items=[template_to_response(record) for record in items],
        pagination=build_pagination_info(page, page_size, total_items),
    )


@router.get(
    "/templates/{template_id}",
    response_model=FsbTemplate,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Template status and artifact references"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        404: {"model": ErrorResponse, "description": "Unknown template for this tenant"},
        501: {"model": ErrorResponse, "description": "Template management is not supported in this runtime"},
    },
)
def get_template(template_id: str) -> FsbTemplate:
    """Return the catalog's watcher-synchronized template state."""
    record = _get_template_service().get_template(template_id)
    return template_to_response(record)


@router.delete(
    "/templates/{template_id}",
    status_code=status.HTTP_204_NO_CONTENT,
    responses={
        204: {"description": "Template deleted; running sandboxes are unaffected"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        404: {"model": ErrorResponse, "description": "Unknown template for this tenant"},
        501: {"model": ErrorResponse, "description": "Template management is not supported in this runtime"},
    },
)
def delete_template(template_id: str) -> Response:
    """
    Delete a template.

    Removes the catalog row and the SandboxTemplate CRD. Sandboxes already
    created from the template are unaffected: their Sandbox CRs hold their
    own artifact references.
    """
    _get_template_service().delete_template(template_id)
    return Response(status_code=status.HTTP_204_NO_CONTENT)
