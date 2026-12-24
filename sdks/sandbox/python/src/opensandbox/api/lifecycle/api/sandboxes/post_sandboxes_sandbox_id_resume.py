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
from typing import Any, cast
from urllib.parse import quote

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.resume_sandbox_request import ResumeSandboxRequest
from ...types import UNSET, Response, Unset


def _get_kwargs(
    sandbox_id: str,
    *,
    body: ResumeSandboxRequest | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/sandboxes/{sandbox_id}/resume".format(
            sandbox_id=quote(str(sandbox_id), safe=""),
        ),
    }

    if not isinstance(body, Unset):
        _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Any | ErrorResponse | None:
    if response.status_code == 202:
        response_202 = cast(Any, None)
        return response_202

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

    if response.status_code == 403:
        try:
            response_403 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_403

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

    if response.status_code == 429:
        try:
            response_429 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_429

    if response.status_code == 500:
        try:
            response_500 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_500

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


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Any | ErrorResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: ResumeSandboxRequest | Unset = UNSET,
) -> Response[Any | ErrorResponse]:
    """Resume a sandbox

     Resume execution of a paused sandbox. An explicit retry is also accepted
    for a Kubernetes BatchSandbox in Failed when its ResumeFailed condition
    is True and no terminal Pod failure was recorded. Other Failed sandboxes
    return 409 Conflict.
    Poll GET /sandboxes/{sandboxId} to track progress through Resuming.
    If an explicit timeout is unsupported or outside the runtime's resume limits, return 400 without
    resuming the sandbox.

    When the sandbox declares `lifecycle.postResume`, the hook runs after the sandbox thaws and the
    request waits for it. If the hook fails, times out, or cannot be run under `failurePolicy: Abort`,
    the sandbox is paused again and the request returns 409 with code
    `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`.

    Args:
        sandbox_id (str):
        body (ResumeSandboxRequest | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse]
    """

    kwargs = _get_kwargs(
        sandbox_id=sandbox_id,
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: ResumeSandboxRequest | Unset = UNSET,
) -> Any | ErrorResponse | None:
    """Resume a sandbox

     Resume execution of a paused sandbox. An explicit retry is also accepted
    for a Kubernetes BatchSandbox in Failed when its ResumeFailed condition
    is True and no terminal Pod failure was recorded. Other Failed sandboxes
    return 409 Conflict.
    Poll GET /sandboxes/{sandboxId} to track progress through Resuming.
    If an explicit timeout is unsupported or outside the runtime's resume limits, return 400 without
    resuming the sandbox.

    When the sandbox declares `lifecycle.postResume`, the hook runs after the sandbox thaws and the
    request waits for it. If the hook fails, times out, or cannot be run under `failurePolicy: Abort`,
    the sandbox is paused again and the request returns 409 with code
    `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`.

    Args:
        sandbox_id (str):
        body (ResumeSandboxRequest | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse
    """

    return sync_detailed(
        sandbox_id=sandbox_id,
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: ResumeSandboxRequest | Unset = UNSET,
) -> Response[Any | ErrorResponse]:
    """Resume a sandbox

     Resume execution of a paused sandbox. An explicit retry is also accepted
    for a Kubernetes BatchSandbox in Failed when its ResumeFailed condition
    is True and no terminal Pod failure was recorded. Other Failed sandboxes
    return 409 Conflict.
    Poll GET /sandboxes/{sandboxId} to track progress through Resuming.
    If an explicit timeout is unsupported or outside the runtime's resume limits, return 400 without
    resuming the sandbox.

    When the sandbox declares `lifecycle.postResume`, the hook runs after the sandbox thaws and the
    request waits for it. If the hook fails, times out, or cannot be run under `failurePolicy: Abort`,
    the sandbox is paused again and the request returns 409 with code
    `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`.

    Args:
        sandbox_id (str):
        body (ResumeSandboxRequest | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse]
    """

    kwargs = _get_kwargs(
        sandbox_id=sandbox_id,
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: ResumeSandboxRequest | Unset = UNSET,
) -> Any | ErrorResponse | None:
    """Resume a sandbox

     Resume execution of a paused sandbox. An explicit retry is also accepted
    for a Kubernetes BatchSandbox in Failed when its ResumeFailed condition
    is True and no terminal Pod failure was recorded. Other Failed sandboxes
    return 409 Conflict.
    Poll GET /sandboxes/{sandboxId} to track progress through Resuming.
    If an explicit timeout is unsupported or outside the runtime's resume limits, return 400 without
    resuming the sandbox.

    When the sandbox declares `lifecycle.postResume`, the hook runs after the sandbox thaws and the
    request waits for it. If the hook fails, times out, or cannot be run under `failurePolicy: Abort`,
    the sandbox is paused again and the request returns 409 with code
    `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`.

    Args:
        sandbox_id (str):
        body (ResumeSandboxRequest | Unset):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse
    """

    return (
        await asyncio_detailed(
            sandbox_id=sandbox_id,
            client=client,
            body=body,
        )
    ).parsed
