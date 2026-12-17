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
from uuid import UUID

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.isolated_replace_content_body import IsolatedReplaceContentBody
from ...models.isolated_replace_content_response_200 import IsolatedReplaceContentResponse200
from ...types import UNSET, Response, Unset


def _get_kwargs(
    session_id: UUID,
    *,
    body: IsolatedReplaceContentBody,
    verbose: bool | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    params: dict[str, Any] = {}

    params["verbose"] = verbose

    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/isolated/session/{session_id}/files/replace".format(
            session_id=quote(str(session_id), safe=""),
        ),
        "params": params,
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | IsolatedReplaceContentResponse200 | None:
    if response.status_code == 200:
        if not response.content:
            return None
        response_200 = IsolatedReplaceContentResponse200.from_dict(response.json())

        return response_200

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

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
) -> Response[ErrorResponse | IsolatedReplaceContentResponse200]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedReplaceContentBody,
    verbose: bool | Unset = UNSET,
) -> Response[ErrorResponse | IsolatedReplaceContentResponse200]:
    """Replace file content

    Args:
        session_id (UUID):
        verbose (bool | Unset):
        body (IsolatedReplaceContentBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | IsolatedReplaceContentResponse200]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        body=body,
        verbose=verbose,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedReplaceContentBody,
    verbose: bool | Unset = UNSET,
) -> ErrorResponse | IsolatedReplaceContentResponse200 | None:
    """Replace file content

    Args:
        session_id (UUID):
        verbose (bool | Unset):
        body (IsolatedReplaceContentBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | IsolatedReplaceContentResponse200
    """

    return sync_detailed(
        session_id=session_id,
        client=client,
        body=body,
        verbose=verbose,
    ).parsed


async def asyncio_detailed(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedReplaceContentBody,
    verbose: bool | Unset = UNSET,
) -> Response[ErrorResponse | IsolatedReplaceContentResponse200]:
    """Replace file content

    Args:
        session_id (UUID):
        verbose (bool | Unset):
        body (IsolatedReplaceContentBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | IsolatedReplaceContentResponse200]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        body=body,
        verbose=verbose,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedReplaceContentBody,
    verbose: bool | Unset = UNSET,
) -> ErrorResponse | IsolatedReplaceContentResponse200 | None:
    """Replace file content

    Args:
        session_id (UUID):
        verbose (bool | Unset):
        body (IsolatedReplaceContentBody):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | IsolatedReplaceContentResponse200
    """

    return (
        await asyncio_detailed(
            session_id=session_id,
            client=client,
            body=body,
            verbose=verbose,
        )
    ).parsed
