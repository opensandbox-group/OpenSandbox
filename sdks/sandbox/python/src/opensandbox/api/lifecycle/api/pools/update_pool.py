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
from ...models.pool_response import PoolResponse
from ...models.update_pool_request import UpdatePoolRequest
from ...types import Response


def _get_kwargs(
    pool_name: str,
    *,
    body: UpdatePoolRequest,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "put",
        "url": "/pools/{pool_name}".format(
            pool_name=quote(str(pool_name), safe=""),
        ),
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | PoolResponse | None:
    if response.status_code == 200:
        response_200 = PoolResponse.from_dict(response.json())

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

    if response.status_code == 500:
        try:
            response_500 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_500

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
) -> Response[ErrorResponse | PoolResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    pool_name: str,
    *,
    client: AuthenticatedClient | Client,
    body: UpdatePoolRequest,
) -> Response[ErrorResponse | PoolResponse]:
    """Update pool capacity configuration

     Updates `capacitySpec` (`bufferMax`, `bufferMin`, `poolMax`, `poolMin`)
    of an existing pool. Updating the pod template requires recreating the pool.

    Args:
        pool_name (str):
        body (UpdatePoolRequest): Request to update an existing pool's capacity configuration.
            Only
            capacity settings can be updated after pool creation; updating the pod
            template requires recreating the pool. `capacitySpec.bufferMin` must not
            exceed `capacitySpec.bufferMax`.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PoolResponse]
    """

    kwargs = _get_kwargs(
        pool_name=pool_name,
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    pool_name: str,
    *,
    client: AuthenticatedClient | Client,
    body: UpdatePoolRequest,
) -> ErrorResponse | PoolResponse | None:
    """Update pool capacity configuration

     Updates `capacitySpec` (`bufferMax`, `bufferMin`, `poolMax`, `poolMin`)
    of an existing pool. Updating the pod template requires recreating the pool.

    Args:
        pool_name (str):
        body (UpdatePoolRequest): Request to update an existing pool's capacity configuration.
            Only
            capacity settings can be updated after pool creation; updating the pod
            template requires recreating the pool. `capacitySpec.bufferMin` must not
            exceed `capacitySpec.bufferMax`.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PoolResponse
    """

    return sync_detailed(
        pool_name=pool_name,
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    pool_name: str,
    *,
    client: AuthenticatedClient | Client,
    body: UpdatePoolRequest,
) -> Response[ErrorResponse | PoolResponse]:
    """Update pool capacity configuration

     Updates `capacitySpec` (`bufferMax`, `bufferMin`, `poolMax`, `poolMin`)
    of an existing pool. Updating the pod template requires recreating the pool.

    Args:
        pool_name (str):
        body (UpdatePoolRequest): Request to update an existing pool's capacity configuration.
            Only
            capacity settings can be updated after pool creation; updating the pod
            template requires recreating the pool. `capacitySpec.bufferMin` must not
            exceed `capacitySpec.bufferMax`.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PoolResponse]
    """

    kwargs = _get_kwargs(
        pool_name=pool_name,
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    pool_name: str,
    *,
    client: AuthenticatedClient | Client,
    body: UpdatePoolRequest,
) -> ErrorResponse | PoolResponse | None:
    """Update pool capacity configuration

     Updates `capacitySpec` (`bufferMax`, `bufferMin`, `poolMax`, `poolMin`)
    of an existing pool. Updating the pod template requires recreating the pool.

    Args:
        pool_name (str):
        body (UpdatePoolRequest): Request to update an existing pool's capacity configuration.
            Only
            capacity settings can be updated after pool creation; updating the pod
            template requires recreating the pool. `capacitySpec.bufferMin` must not
            exceed `capacitySpec.bufferMax`.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PoolResponse
    """

    return (
        await asyncio_detailed(
            pool_name=pool_name,
            client=client,
            body=body,
        )
    ).parsed
