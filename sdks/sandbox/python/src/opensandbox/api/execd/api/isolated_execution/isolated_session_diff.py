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
from typing import Any
from urllib.parse import quote
from uuid import UUID

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...types import UNSET, File, Response, Unset


def _get_kwargs(
    session_id: UUID,
    *,
    path: str | Unset = UNSET,
) -> dict[str, Any]:
    params: dict[str, Any] = {}

    params["path"] = path

    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}

    _kwargs: dict[str, Any] = {
        "method": "get",
        "url": "/v1/isolated/session/{session_id}/diff".format(
            session_id=quote(str(session_id), safe=""),
        ),
        "params": params,
    }

    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | File | None:
    if response.status_code == 200:
        response_200 = File(payload=BytesIO(response.content))

        return response_200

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

    if response.status_code == 409:
        try:
            response_409 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_409

    if response.status_code == 413:
        try:
            response_413 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_413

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
) -> Response[ErrorResponse | File]:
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
    path: str | Unset = UNSET,
) -> Response[ErrorResponse | File]:
    """Download persisted overlay upper diff as tar.gz

     Streams an OCI-compatible `.tar.gz` archive of a persisted overlay
    mount's copy-on-write upper directory. Archive entry paths are
    deterministic POSIX paths relative to the selected overlay's mount
    path (never leading `/`). Kernel `0/0` character-device whiteouts are
    emitted as standard `.wh.<name>` entries, and opaque directories emit
    `.wh..wh..opq` immediately after their directory entry. Internal execd
    staging and background-run control files are excluded.

    Args:
        session_id (UUID):
        path (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | File]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        path=path,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
) -> ErrorResponse | File | None:
    """Download persisted overlay upper diff as tar.gz

     Streams an OCI-compatible `.tar.gz` archive of a persisted overlay
    mount's copy-on-write upper directory. Archive entry paths are
    deterministic POSIX paths relative to the selected overlay's mount
    path (never leading `/`). Kernel `0/0` character-device whiteouts are
    emitted as standard `.wh.<name>` entries, and opaque directories emit
    `.wh..wh..opq` immediately after their directory entry. Internal execd
    staging and background-run control files are excluded.

    Args:
        session_id (UUID):
        path (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | File
    """

    return sync_detailed(
        session_id=session_id,
        client=client,
        path=path,
    ).parsed


async def asyncio_detailed(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
) -> Response[ErrorResponse | File]:
    """Download persisted overlay upper diff as tar.gz

     Streams an OCI-compatible `.tar.gz` archive of a persisted overlay
    mount's copy-on-write upper directory. Archive entry paths are
    deterministic POSIX paths relative to the selected overlay's mount
    path (never leading `/`). Kernel `0/0` character-device whiteouts are
    emitted as standard `.wh.<name>` entries, and opaque directories emit
    `.wh..wh..opq` immediately after their directory entry. Internal execd
    staging and background-run control files are excluded.

    Args:
        session_id (UUID):
        path (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | File]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        path=path,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    path: str | Unset = UNSET,
) -> ErrorResponse | File | None:
    """Download persisted overlay upper diff as tar.gz

     Streams an OCI-compatible `.tar.gz` archive of a persisted overlay
    mount's copy-on-write upper directory. Archive entry paths are
    deterministic POSIX paths relative to the selected overlay's mount
    path (never leading `/`). Kernel `0/0` character-device whiteouts are
    emitted as standard `.wh.<name>` entries, and opaque directories emit
    `.wh..wh..opq` immediately after their directory entry. Internal execd
    staging and background-run control files are excluded.

    Args:
        session_id (UUID):
        path (str | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | File
    """

    return (
        await asyncio_detailed(
            session_id=session_id,
            client=client,
            path=path,
        )
    ).parsed
