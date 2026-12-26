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
from io import BytesIO
from typing import Any, cast

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...types import UNSET, File, Response, Unset


def _get_kwargs(
    *,
    path: str,
    literal: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    limit: int | Unset = UNSET,
    range_: str | Unset = UNSET,
    if_range: str | Unset = UNSET,
    if_modified_since: str | Unset = UNSET,
    if_unmodified_since: str | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}
    if not isinstance(range_, Unset):
        headers["Range"] = range_

    if not isinstance(if_range, Unset):
        headers["If-Range"] = if_range

    if not isinstance(if_modified_since, Unset):
        headers["If-Modified-Since"] = if_modified_since

    if not isinstance(if_unmodified_since, Unset):
        headers["If-Unmodified-Since"] = if_unmodified_since

    params: dict[str, Any] = {}

    params["path"] = path

    params["literal"] = literal

    params["offset"] = offset

    params["limit"] = limit

    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}

    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/files/download",
        "params": params,
    }

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Any | ErrorResponse | File | None:
    if response.status_code == 200:
        response_200 = File(payload=BytesIO(response.content))

        return response_200

    if response.status_code == 206:
        response_206 = File(payload=BytesIO(response.content))

        return response_206

    if response.status_code == 304:
        response_304 = cast(Any, None)
        return response_304

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

    if response.status_code == 404:
        try:
            response_404 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_404

    if response.status_code == 412:
        response_412 = cast(Any, None)
        return response_412

    if response.status_code == 416:
        try:
            response_416 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_416

    if response.status_code == 500:
        try:
            response_500 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_500

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[Any | ErrorResponse | File]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    path: str,
    literal: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    limit: int | Unset = UNSET,
    range_: str | Unset = UNSET,
    if_range: str | Unset = UNSET,
    if_modified_since: str | Unset = UNSET,
    if_unmodified_since: str | Unset = UNSET,
) -> Response[Any | ErrorResponse | File]:
    """Download file from sandbox

     Downloads a file from the specified path within the sandbox. Supports HTTP
    range requests for resumable downloads and partial content retrieval.
    Returns file as octet-stream with appropriate headers.

    When offset/limit query parameters are provided, the endpoint performs
    line-based reading and returns text/plain content instead. Line-based
    parameters are mutually exclusive with the Range header.

    Args:
        path (str):
        literal (bool | Unset):
        offset (int | Unset):
        limit (int | Unset):
        range_ (str | Unset):
        if_range (str | Unset):
        if_modified_since (str | Unset):
        if_unmodified_since (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse | File]
    """

    kwargs = _get_kwargs(
        path=path,
        literal=literal,
        offset=offset,
        limit=limit,
        range_=range_,
        if_range=if_range,
        if_modified_since=if_modified_since,
        if_unmodified_since=if_unmodified_since,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    *,
    client: AuthenticatedClient | Client,
    path: str,
    literal: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    limit: int | Unset = UNSET,
    range_: str | Unset = UNSET,
    if_range: str | Unset = UNSET,
    if_modified_since: str | Unset = UNSET,
    if_unmodified_since: str | Unset = UNSET,
) -> Any | ErrorResponse | File | None:
    """Download file from sandbox

     Downloads a file from the specified path within the sandbox. Supports HTTP
    range requests for resumable downloads and partial content retrieval.
    Returns file as octet-stream with appropriate headers.

    When offset/limit query parameters are provided, the endpoint performs
    line-based reading and returns text/plain content instead. Line-based
    parameters are mutually exclusive with the Range header.

    Args:
        path (str):
        literal (bool | Unset):
        offset (int | Unset):
        limit (int | Unset):
        range_ (str | Unset):
        if_range (str | Unset):
        if_modified_since (str | Unset):
        if_unmodified_since (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse | File
    """

    return sync_detailed(
        client=client,
        path=path,
        literal=literal,
        offset=offset,
        limit=limit,
        range_=range_,
        if_range=if_range,
        if_modified_since=if_modified_since,
        if_unmodified_since=if_unmodified_since,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    path: str,
    literal: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    limit: int | Unset = UNSET,
    range_: str | Unset = UNSET,
    if_range: str | Unset = UNSET,
    if_modified_since: str | Unset = UNSET,
    if_unmodified_since: str | Unset = UNSET,
) -> Response[Any | ErrorResponse | File]:
    """Download file from sandbox

     Downloads a file from the specified path within the sandbox. Supports HTTP
    range requests for resumable downloads and partial content retrieval.
    Returns file as octet-stream with appropriate headers.

    When offset/limit query parameters are provided, the endpoint performs
    line-based reading and returns text/plain content instead. Line-based
    parameters are mutually exclusive with the Range header.

    Args:
        path (str):
        literal (bool | Unset):
        offset (int | Unset):
        limit (int | Unset):
        range_ (str | Unset):
        if_range (str | Unset):
        if_modified_since (str | Unset):
        if_unmodified_since (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse | File]
    """

    kwargs = _get_kwargs(
        path=path,
        literal=literal,
        offset=offset,
        limit=limit,
        range_=range_,
        if_range=if_range,
        if_modified_since=if_modified_since,
        if_unmodified_since=if_unmodified_since,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    path: str,
    literal: bool | Unset = UNSET,
    offset: int | Unset = UNSET,
    limit: int | Unset = UNSET,
    range_: str | Unset = UNSET,
    if_range: str | Unset = UNSET,
    if_modified_since: str | Unset = UNSET,
    if_unmodified_since: str | Unset = UNSET,
) -> Any | ErrorResponse | File | None:
    """Download file from sandbox

     Downloads a file from the specified path within the sandbox. Supports HTTP
    range requests for resumable downloads and partial content retrieval.
    Returns file as octet-stream with appropriate headers.

    When offset/limit query parameters are provided, the endpoint performs
    line-based reading and returns text/plain content instead. Line-based
    parameters are mutually exclusive with the Range header.

    Args:
        path (str):
        literal (bool | Unset):
        offset (int | Unset):
        limit (int | Unset):
        range_ (str | Unset):
        if_range (str | Unset):
        if_modified_since (str | Unset):
        if_unmodified_since (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse | File
    """

    return (
        await asyncio_detailed(
            client=client,
            path=path,
            literal=literal,
            offset=offset,
            limit=limit,
            range_=range_,
            if_range=if_range,
            if_modified_since=if_modified_since,
            if_unmodified_since=if_unmodified_since,
        )
    ).parsed
