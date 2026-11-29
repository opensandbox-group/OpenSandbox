#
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

from http import HTTPStatus
from typing import Any
from urllib.parse import quote

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.request_validation_error_response import RequestValidationErrorResponse
from ...models.workspace_volume_detail import WorkspaceVolumeDetail
from ...types import Response


def _get_kwargs(
    claim_name: str,
) -> dict[str, Any]:
    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/volumes/{claim_name}".format(
            claim_name=quote(str(claim_name), safe=""),
        ),
    }

    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail | None:
    if response.status_code == 200:
        response_200 = WorkspaceVolumeDetail.from_dict(response.json())

        return response_200

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

    if response.status_code == 401:
        try:
            response_401 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_401

    if response.status_code == 404:
        try:
            response_404 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_404

    if response.status_code == 422:
        response_422 = RequestValidationErrorResponse.from_dict(response.json())

        return response_422

    if response.status_code == 501:
        try:
            response_501 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_501

    if response.status_code == 503:
        try:
            response_503 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_503

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    claim_name: str,
    *,
    client: AuthenticatedClient | Client,
) -> Response[ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail]:
    """Inspect a workspace volume and its caller-visible sandbox references

    Args:
        claim_name (str):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail]
    """

    kwargs = _get_kwargs(
        claim_name=claim_name,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    claim_name: str,
    *,
    client: AuthenticatedClient | Client,
) -> ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail | None:
    """Inspect a workspace volume and its caller-visible sandbox references

    Args:
        claim_name (str):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail
    """

    return sync_detailed(
        claim_name=claim_name,
        client=client,
    ).parsed


async def asyncio_detailed(
    claim_name: str,
    *,
    client: AuthenticatedClient | Client,
) -> Response[ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail]:
    """Inspect a workspace volume and its caller-visible sandbox references

    Args:
        claim_name (str):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail]
    """

    kwargs = _get_kwargs(
        claim_name=claim_name,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    claim_name: str,
    *,
    client: AuthenticatedClient | Client,
) -> ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail | None:
    """Inspect a workspace volume and its caller-visible sandbox references

    Args:
        claim_name (str):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | RequestValidationErrorResponse | WorkspaceVolumeDetail
    """

    return (
        await asyncio_detailed(
            claim_name=claim_name,
            client=client,
        )
    ).parsed
