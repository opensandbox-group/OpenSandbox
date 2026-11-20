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

import logging
from typing import List, Optional

from fastapi import APIRouter, BackgroundTasks, Body, Header, HTTPException, Query, Request, status
from fastapi.responses import Response

from opensandbox_server.extensions import (
    validate_extensions,
    validate_renew_policy_conflict,
    validate_runtime_init_extension,
)
from opensandbox_server.config import get_config
from opensandbox_server.api.schema import (
    WarmSnapshotRequest,
    SnapshotWarmResponse,
    CreateSnapshotRequest,
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ErrorResponse,
    ListSnapshotsRequest,
    ListSnapshotsResponse,
    ListSandboxesRequest,
    ListSandboxesResponse,
    PaginationRequest,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    ResumeSandboxRequest,
    Sandbox,
    SandboxFilter,
    Snapshot,
    SnapshotFilter,
)
from opensandbox_server.services.composite_service import resolve_public_endpoint
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    OPEN_SANDBOX_INGRESS_HEADER,
    OPEN_SANDBOX_ORIGIN_HEADER,
    SANDBOX_ORIGIN_TEMPLATE,
    SandboxErrorCodes,
)
from opensandbox_server.services.factory import create_sandbox_service
from opensandbox_server.services.helpers import run_create_with_disconnect_rollback
from opensandbox_server.services.lifecycle_history import (
    load_sandbox_for_history_delete,
    renew_with_lifecycle_history,
    schedule_lifecycle_history_create,
    schedule_lifecycle_history_delete,
    schedule_lifecycle_history_metadata,
)
from opensandbox_server.services.snapshot_restore import (
    resolve_sandbox_image_from_request,
    snapshot_restore_inflight,
)
from opensandbox_server.services.snapshot_service import create_snapshot_service
from opensandbox_server.services.validators import (
    normalize_network_policy_actions,
    parse_metadata_query,
)

logger = logging.getLogger(__name__)
router = APIRouter(tags=["Sandboxes"])

sandbox_service = create_sandbox_service()
snapshot_service = create_snapshot_service(sandbox_service)
# React to snapshot status changes so rows converge without waiting on reads
snapshot_service.start_background_sync()



@router.post(
    "/sandboxes",
    response_model=CreateSandboxResponse,
    response_model_exclude_none=True,
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        202: {
            "description": "Sandbox created and provisioned successfully",
            "headers": {
                "Location": {
                    "description": "Canonical resource URL for the newly created sandbox",
                    "schema": {"type": "string", "format": "uri-reference"},
                }
            },
        },
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "Namespace ResourceQuota exhausted — the sandbox was not admitted (KUBERNETES::QUOTA_EXCEEDED)"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        429: {
            "model": ErrorResponse,
            "description": "Pool capacity remained unavailable before the acquisition timeout",
            "headers": {
                "Retry-After": {
                    "description": "Suggested delay in seconds before retrying",
                    "schema": {"type": "integer", "minimum": 1},
                }
            },
        },
        500: {
            "model": ErrorResponse,
            "description": (
                "Server error. With the `agent-sandbox` provider, `KUBERNETES::INVALID_CONFIGURATION` "
                "means Kubernetes rejected a child resource for the current sandbox configuration. "
                "Correct the resource settings or workload template before retrying."
            ),
        },
        503: {"model": ErrorResponse, "description": "Runtime backend or required affinity host is temporarily unavailable"},
    },
)
async def create_sandbox(
    request: CreateSandboxRequest,
    background_tasks: BackgroundTasks,
    response: Response = None,  # type: ignore[assignment]
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
    http_request: Request = None,  # type: ignore[assignment]
) -> CreateSandboxResponse | Response:
    """Create a sandbox from an image, snapshot, template, or configured pool."""
    validate_extensions(request.extensions)
    validate_runtime_init_extension(
        request.extensions,
        template_id=request.template_id,
        snapshot_id=request.snapshot_id,
    )
    validate_renew_policy_conflict(request.lifecycle, request.extensions)
    normalize_network_policy_actions(request.network_policy)

    async def _create() -> CreateSandboxResponse:
        nonlocal request
        with snapshot_restore_inflight(request.snapshot_id, template_id=request.template_id):
            if not (request.template_id or "").strip():
                request = await resolve_sandbox_image_from_request(request)
            return await sandbox_service.create_sandbox(request)

    result = await run_create_with_disconnect_rollback(http_request, sandbox_service, _create)
    if isinstance(result, Response):
        return result
    if response is not None:
        response.headers["Location"] = f"/v1/sandboxes/{result.id}"
    schedule_lifecycle_history_create(background_tasks, request, result)
    return result


@router.get(
    "/sandboxes",
    response_model=ListSandboxesResponse,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Paginated collection of sandboxes"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def list_sandboxes(
    state: Optional[List[str]] = Query(None, description="Filter by lifecycle state. Pass multiple times for OR logic."),
    metadata: Optional[str] = Query(None, description="Arbitrary metadata key-value pairs for filtering (URL encoded)."),
    page: int = Query(1, ge=1, description="Page number for pagination"),
    page_size: int = Query(20, ge=1, le=200, alias="pageSize", description="Number of items per page"),
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> ListSandboxesResponse:
    """
    List sandboxes with optional filtering and pagination.

    List all sandboxes with optional filtering and pagination using query parameters.
    All filter conditions use AND logic. Multiple `state` parameters use OR logic within states.
    """
    metadata_dict = parse_metadata_query(metadata, keep_empty=False)

    request = ListSandboxesRequest(
        filter=SandboxFilter(state=state, metadata=metadata_dict),
        pagination=PaginationRequest(page=page, page_size=page_size),
    )

    logger.debug(f"ListSandboxes: {request.filter}")

    # Delegate to the service layer for filtering and pagination
    return await sandbox_service.list_sandboxes(request)


@router.get(
    "/sandboxes/{sandbox_id}",
    response_model=Sandbox,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Sandbox current state and metadata"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def get_sandbox(
    sandbox_id: str,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Sandbox:
    """
    Fetch a sandbox by id.

    Returns the complete sandbox information including image specification,
    status, metadata, and timestamps.
    """
    # Delegate to the service layer for sandbox lookup
    return await sandbox_service.get_sandbox(sandbox_id)


@router.patch(
    "/sandboxes/{sandbox_id}/metadata",
    response_model=Sandbox,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Metadata patched successfully. Returns the complete sandbox with updated metadata."},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def patch_sandbox_metadata(
    sandbox_id: str,
    background_tasks: BackgroundTasks,
    patch: PatchSandboxMetadataRequest = Body(...),
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Sandbox:
    """
    Patch sandbox metadata via JSON Merge Patch (RFC 7396).
    Non-null adds/replaces, null deletes, absent keeps.
    Docker: concurrent PATCH requests apply one after another, last write wins per key.
    Kubernetes: a PATCH writes back the whole label set it read, with no resourceVersion check,
    so a concurrent PATCH may revert a value another PATCH changed or resurrect a key it deleted;
    a PATCH on an fsb sandbox sends only its own keys, fenced by the sandbox UID and generation.
    """
    return await sandbox_service.patch_sandbox_metadata(sandbox_id, patch)


@router.delete(
    "/sandboxes/{sandbox_id}",
    status_code=status.HTTP_204_NO_CONTENT,
    responses={
        204: {"description": "Sandbox deletion accepted. Runtime cleanup may still be in progress."},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def delete_sandbox(
    sandbox_id: str,
    background_tasks: BackgroundTasks,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Response:
    """
    Delete a sandbox.

    Request sandbox deletion. Runtime cleanup may continue after the response.
    For Kubernetes BatchSandbox workloads, queries report Stopping during cleanup
    and return 404 once the resource is removed.

    A 204 response means deletion was accepted, not that the sandbox's runtime
    execution has terminated: the control object can disappear (and queries
    can start returning 404) while runtime cleanup is still in progress, so a
    404 after deletion must not be read as confirmed termination. There is
    currently no API operation that confirms execution termination; see
    issue #2396.
    """
    # Delegate to the service layer for deletion
    await sandbox_service.delete_sandbox(sandbox_id)
    return Response(status_code=status.HTTP_204_NO_CONTENT)



@router.post(
    "/sandboxes/{sandbox_id}/pause",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        202: {"description": "Pause operation accepted"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
        503: {"model": ErrorResponse, "description": "Runtime backend is temporarily unavailable"},
    },
)
async def pause_sandbox(
    sandbox_id: str,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Response:
    """
    Pause execution while retaining state.

    Pauses a running sandbox while preserving its state.
    Poll GET /sandboxes/{sandboxId} to track state transition through Pausing and eventually Paused.
    """
    # Delegate to the service layer for pause orchestration
    await sandbox_service.pause_sandbox(sandbox_id)
    return Response(status_code=status.HTTP_202_ACCEPTED)


@router.post(
    "/sandboxes/{sandbox_id}/resume",
    status_code=status.HTTP_202_ACCEPTED,
    responses={
        202: {"description": "Resume operation accepted"},
        400: {"model": ErrorResponse, "description": "The request is invalid or an explicit resume timeout is unsupported"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        429: {
            "model": ErrorResponse,
            "description": "Required resume capacity is temporarily exhausted",
            "headers": {
                "Retry-After": {
                    "description": "Suggested delay in seconds before retrying",
                    "schema": {"type": "integer", "minimum": 1},
                }
            },
        },
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
        503: {"model": ErrorResponse, "description": "Runtime backend or required affinity host is temporarily unavailable"},
    },
)
async def resume_sandbox(
    sandbox_id: str,
    request: ResumeSandboxRequest | None = Body(None),
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Response:
    """
    Resume a sandbox.

    Resume execution of a paused sandbox. An explicit retry is also accepted for
    a Kubernetes BatchSandbox in Failed with ResumeFailed=True and no terminal Pod failure.
    Other Failed sandboxes return 409 Conflict.
    Poll GET /sandboxes/{sandboxId} to track progress through Resuming.
    """
    # Delegate to the service layer for resume orchestration
    await sandbox_service.resume_sandbox(sandbox_id)
    return Response(status_code=status.HTTP_202_ACCEPTED)


@router.post(
    "/sandboxes/{sandbox_id}/renew-expiration",
    response_model=RenewSandboxExpirationResponse,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Sandbox expiration updated successfully"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def renew_sandbox_expiration(
    sandbox_id: str,
    request: RenewSandboxExpirationRequest,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> RenewSandboxExpirationResponse:
    """
    Renew sandbox expiration.

    Sets the absolute expiration time of a sandbox to the supplied future timestamp.
    This may shorten, preserve, or extend the current expiration.
    The creation-time limit server.max_sandbox_timeout_seconds does not apply.
    """
    # Delegate to the service layer for expiration updates
    return await sandbox_service.renew_expiration(sandbox_id, request)



@router.post(
    "/sandboxes/{sandbox_id}/snapshots",
    tags=["Snapshots"],
    response_model=Snapshot,
    response_model_exclude_none=True,
    status_code=status.HTTP_201_CREATED,
    responses={
        201: {"description": "Snapshot created synchronously with a terminal state"},
        202: {"description": "VMSnapshot creation accepted; poll GET /snapshots/{snapshotId} for the terminal state"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The operation conflicts with the current state"},
        501: {"model": ErrorResponse, "description": "Snapshot management is not implemented yet"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
def create_snapshot(
    sandbox_id: str,
    response: Response,
    request: Optional[CreateSnapshotRequest] = None,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Snapshot:
    """
    Create a persistent point-in-time snapshot from a sandbox.

    Rootfs snapshots complete synchronously and return 201 with the final
    state. VMSnapshot requests (OSEP-0015) are accepted asynchronously and
    return 202 with state=Creating; poll GET /snapshots/{snapshotId}.
    """
    create_request = request or CreateSnapshotRequest()
    snapshot = snapshot_service.create_snapshot(sandbox_id, create_request)
    response.headers["Location"] = f"/v1/snapshots/{snapshot.id}"
    if snapshot.snapshot_type == "VMSnapshot" and snapshot.status.state == "Creating":
        response.status_code = status.HTTP_202_ACCEPTED
    return snapshot


@router.get(
    "/snapshots",
    tags=["Snapshots"],
    response_model=ListSnapshotsResponse,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Paginated collection of snapshots"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        501: {"model": ErrorResponse, "description": "Snapshot management is not implemented yet"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
def list_snapshots(
    sandbox_id: Optional[str] = Query(None, alias="sandboxId", description="Filter snapshots by source sandbox identifier"),
    name: Optional[str] = Query(None, description="Filter snapshots by exact snapshot name"),
    state: Optional[List[str]] = Query(None, description="Filter by snapshot lifecycle state. Pass multiple times for OR logic."),
    page: int = Query(1, ge=1, description="Page number for pagination"),
    page_size: int = Query(20, ge=1, le=200, alias="pageSize", description="Number of items per page"),
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> ListSnapshotsResponse:
    """
    List snapshots with optional filtering and pagination.
    """
    request = ListSnapshotsRequest(
        filter=SnapshotFilter(sandbox_id=sandbox_id, name=name, state=state),
        pagination=PaginationRequest(page=page, page_size=page_size),
    )
    return snapshot_service.list_snapshots(request)


@router.get(
    "/snapshots/{snapshot_id}",
    tags=["Snapshots"],
    response_model=Snapshot,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Snapshot current state and metadata"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        501: {"model": ErrorResponse, "description": "Snapshot management is not implemented yet"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
def get_snapshot(
    snapshot_id: str,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Snapshot:
    """
    Fetch a snapshot by id.
    """
    return snapshot_service.get_snapshot(snapshot_id)




@router.post('/snapshots/{snapshot_id}/warm', tags=['Snapshots'],
             status_code=status.HTTP_202_ACCEPTED, response_model=SnapshotWarmResponse,
             response_model_exclude_none=True)
def warm_snapshot(snapshot_id: str, request: Optional[WarmSnapshotRequest] = None) -> SnapshotWarmResponse:
    """Accept node-local artifact preparation without starting a sandbox."""
    return snapshot_service.warm_snapshot(snapshot_id, request or WarmSnapshotRequest.model_validate({}))


@router.get('/snapshots/{snapshot_id}/warm', tags=['Snapshots'],
            response_model=SnapshotWarmResponse, response_model_exclude_none=True)
def get_snapshot_warm(snapshot_id: str) -> SnapshotWarmResponse:
    """Return the last agent-observed distribution for this snapshot."""
    return snapshot_service.get_snapshot_warm(snapshot_id)
@router.delete(
    "/snapshots/{snapshot_id}",
    tags=["Snapshots"],
    status_code=status.HTTP_204_NO_CONTENT,
    responses={
        204: {"description": "Snapshot successfully deleted"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        409: {"model": ErrorResponse, "description": "The snapshot is not in a deletable state or is still in use"},
        501: {"model": ErrorResponse, "description": "Snapshot management is not implemented yet"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
def delete_snapshot(
    snapshot_id: str,
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
) -> Response:
    """
    Delete a snapshot by id.
    """
    snapshot_service.delete_snapshot(snapshot_id)
    return Response(status_code=status.HTTP_204_NO_CONTENT)



@router.get(
    "/sandboxes/{sandbox_id}/endpoints/{port}",
    response_model=Endpoint,
    response_model_exclude_none=True,
    responses={
        200: {"description": "Endpoint retrieved successfully"},
        400: {"model": ErrorResponse, "description": "The request was invalid or malformed"},
        401: {"model": ErrorResponse, "description": "Authentication credentials are missing or invalid"},
        403: {"model": ErrorResponse, "description": "The authenticated user lacks permission for this operation"},
        404: {"model": ErrorResponse, "description": "The requested resource does not exist"},
        500: {"model": ErrorResponse, "description": "An unexpected server error occurred"},
    },
)
async def get_sandbox_endpoint(
    request: Request,
    sandbox_id: str,
    port: int,
    use_server_proxy: bool = Query(
        False,
        deprecated=True,
        description=(
            "Deprecated: the server-proxied data path is in maintenance mode "
            "(security and bug fixes only); deploy the ingress gateway for "
            "data-plane traffic. When true, returns a server-proxied URL."
        ),
    ),
    expires: Optional[int] = Query(None, description="Request a signed route token with this Unix epoch second expiration. Requires ingress gateway with secure_access configured."),
    x_request_id: Optional[str] = Header(None, alias="X-Request-ID", description="Unique request identifier for tracing"),
    response: Response = None,  # type: ignore[assignment]
) -> Endpoint:
    """
    Get the public access endpoint URL for accessing a service running on a specific port
    within the sandbox. The service must be listening on the specified port inside
    the sandbox for the endpoint to be available.

    When ``expires`` is provided, the endpoint uses a signed route token (OSEP-0011).
    This requires an ingress gateway configured with secure_access signing keys.
    Invalid or unsupported signed-route expirations are rejected rather than returning
    an unsigned route. Omit ``expires`` for the unsigned/legacy response shape.
    Endpoint resolution does not perform a service health check.
    """
    if use_server_proxy and expires is not None:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "use_server_proxy cannot be combined with expires; "
                    "signed endpoints require the gateway route."
                ),
            },
        )

    # Delegate to the service layer for endpoint resolution
    endpoint = await sandbox_service.get_endpoint(sandbox_id, port, expires=expires)

    if use_server_proxy:
        # Prefer configured external address when available (it is the full
        # external base and may already carry a path prefix).
        eip = (get_config().server.eip or "").strip().rstrip("/")
        if eip:
            base_url = eip
        else:
            # Preserve the mount prefix so shared hosts route proxy traffic to this API.
            mount_prefix = request.url.path.split("/sandboxes/", 1)[0]
            base_url = str(request.base_url).rstrip("/") + mount_prefix
        base_url = base_url.replace("https://", "").replace("http://", "")
        endpoint.endpoint = f"{base_url}/sandboxes/{sandbox_id}/proxy/{port}"
        if endpoint.headers:
            endpoint.headers = {
                key: value
                for key, value in endpoint.headers.items()
                if key.lower() != OPEN_SANDBOX_INGRESS_HEADER.lower()
            } or None

    # Template origin makes clients route egress operations through the control plane.
    if response is not None and sandbox_id.startswith("fsb-"):
        response.headers[OPEN_SANDBOX_ORIGIN_HEADER] = SANDBOX_ORIGIN_TEMPLATE

    return endpoint
