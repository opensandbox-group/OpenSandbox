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

#
# Copyright 2026 Alibaba Group Holding Ltd.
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
#

from http import HTTPStatus
from typing import Any
from urllib.parse import quote

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.post_snapshots_snapshot_id_warm_response_422 import PostSnapshotsSnapshotIdWarmResponse422
from ...models.snapshot_warm_response import SnapshotWarmResponse
from ...models.warm_snapshot_request import WarmSnapshotRequest
from ...types import UNSET, Response, Unset


def _get_kwargs(
    snapshot_id: str,
    *,
    body: WarmSnapshotRequest | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/snapshots/{snapshot_id}/warm".format(
            snapshot_id=quote(str(snapshot_id), safe=""),
        ),
    }

    if not isinstance(body, Unset):
        _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse | None:
    if response.status_code == 202:
        response_202 = SnapshotWarmResponse.from_dict(response.json())

        return response_202

    if response.status_code == 400:
        response_400 = ErrorResponse.from_dict(response.json())

        return response_400

    if response.status_code == 401:
        response_401 = ErrorResponse.from_dict(response.json())

        return response_401

    if response.status_code == 403:
        response_403 = ErrorResponse.from_dict(response.json())

        return response_403

    if response.status_code == 404:
        response_404 = ErrorResponse.from_dict(response.json())

        return response_404

    if response.status_code == 409:
        response_409 = ErrorResponse.from_dict(response.json())

        return response_409

    if response.status_code == 422:
        response_422 = PostSnapshotsSnapshotIdWarmResponse422.from_dict(response.json())

        return response_422

    if response.status_code == 501:
        response_501 = ErrorResponse.from_dict(response.json())

        return response_501

    if response.status_code == 503:
        response_503 = ErrorResponse.from_dict(response.json())

        return response_503

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    snapshot_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: WarmSnapshotRequest | Unset = UNSET,
) -> Response[ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse]:
    """Prepare VM snapshot artifacts on selected nodes

     Requires a Ready, non-deleting VMSnapshot bound to its original runtime
    CR UID and generation. Select targetNodes or equality-based nodeSelector;
    omitting both returns 400. Validate all nodes before writes.
    Nodes must be Ready and labeled opensandbox.io/runtime=kata-firecracker.
    Node-local storage supports only the recorded source node.
    Repeated requests preserve an existing matching mapping. A Failed attempt
    is deleted with ownership preconditions and returns 409 until cleanup
    finishes; retry afterward to create a fresh attempt. Warming never starts
    a Pod, container, task or VM.

    Args:
        snapshot_id (str):
        body (WarmSnapshotRequest | Unset): Select explicit nodes or equality labels; omitting
            both returns 400.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse]
    """

    kwargs = _get_kwargs(
        snapshot_id=snapshot_id,
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    snapshot_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: WarmSnapshotRequest | Unset = UNSET,
) -> ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse | None:
    """Prepare VM snapshot artifacts on selected nodes

     Requires a Ready, non-deleting VMSnapshot bound to its original runtime
    CR UID and generation. Select targetNodes or equality-based nodeSelector;
    omitting both returns 400. Validate all nodes before writes.
    Nodes must be Ready and labeled opensandbox.io/runtime=kata-firecracker.
    Node-local storage supports only the recorded source node.
    Repeated requests preserve an existing matching mapping. A Failed attempt
    is deleted with ownership preconditions and returns 409 until cleanup
    finishes; retry afterward to create a fresh attempt. Warming never starts
    a Pod, container, task or VM.

    Args:
        snapshot_id (str):
        body (WarmSnapshotRequest | Unset): Select explicit nodes or equality labels; omitting
            both returns 400.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse
    """

    return sync_detailed(
        snapshot_id=snapshot_id,
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    snapshot_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: WarmSnapshotRequest | Unset = UNSET,
) -> Response[ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse]:
    """Prepare VM snapshot artifacts on selected nodes

     Requires a Ready, non-deleting VMSnapshot bound to its original runtime
    CR UID and generation. Select targetNodes or equality-based nodeSelector;
    omitting both returns 400. Validate all nodes before writes.
    Nodes must be Ready and labeled opensandbox.io/runtime=kata-firecracker.
    Node-local storage supports only the recorded source node.
    Repeated requests preserve an existing matching mapping. A Failed attempt
    is deleted with ownership preconditions and returns 409 until cleanup
    finishes; retry afterward to create a fresh attempt. Warming never starts
    a Pod, container, task or VM.

    Args:
        snapshot_id (str):
        body (WarmSnapshotRequest | Unset): Select explicit nodes or equality labels; omitting
            both returns 400.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse]
    """

    kwargs = _get_kwargs(
        snapshot_id=snapshot_id,
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    snapshot_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: WarmSnapshotRequest | Unset = UNSET,
) -> ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse | None:
    """Prepare VM snapshot artifacts on selected nodes

     Requires a Ready, non-deleting VMSnapshot bound to its original runtime
    CR UID and generation. Select targetNodes or equality-based nodeSelector;
    omitting both returns 400. Validate all nodes before writes.
    Nodes must be Ready and labeled opensandbox.io/runtime=kata-firecracker.
    Node-local storage supports only the recorded source node.
    Repeated requests preserve an existing matching mapping. A Failed attempt
    is deleted with ownership preconditions and returns 409 until cleanup
    finishes; retry afterward to create a fresh attempt. Warming never starts
    a Pod, container, task or VM.

    Args:
        snapshot_id (str):
        body (WarmSnapshotRequest | Unset): Select explicit nodes or equality labels; omitting
            both returns 400.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PostSnapshotsSnapshotIdWarmResponse422 | SnapshotWarmResponse
    """

    return (
        await asyncio_detailed(
            snapshot_id=snapshot_id,
            client=client,
            body=body,
        )
    ).parsed
