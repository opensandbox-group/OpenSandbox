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

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.lifecycle_run_request import LifecycleRunRequest
from ...models.lifecycle_run_result import LifecycleRunResult
from ...types import Response


def _get_kwargs(
    *,
    body: LifecycleRunRequest,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/lifecycle/run",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | LifecycleRunResult | None:
    if response.status_code == 200:
        response_200 = LifecycleRunResult.from_dict(response.json())

        return response_200

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

    if response.status_code == 504:
        response_504 = LifecycleRunResult.from_dict(response.json())

        return response_504

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[ErrorResponse | LifecycleRunResult]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleRunRequest,
) -> Response[ErrorResponse | LifecycleRunResult]:
    """Run a transition hook

     Runs the hook that the sandbox's lifecycle config holds for `event` and
    waits for it to finish. The lifecycle server calls this before a pause
    (`prePause`) and after a resume (`postResume`). Only these two events
    can be triggered: `preStart`, `preTerminate`, and `periodic` run without
    a request.

    The request names the event only. The command comes from the config
    that execd validated for the current sandbox: the one delivered at
    startup or by the latest `POST /v1/lifecycle/config`.

    The hook's output also goes to the execd logs. `stdout` and `stderr`
    hold at most the last 4 KiB of each. A run that is still going when
    execd is initialized for another allocation is cancelled.

    Args:
        body (LifecycleRunRequest):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | LifecycleRunResult]
    """

    kwargs = _get_kwargs(
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleRunRequest,
) -> ErrorResponse | LifecycleRunResult | None:
    """Run a transition hook

     Runs the hook that the sandbox's lifecycle config holds for `event` and
    waits for it to finish. The lifecycle server calls this before a pause
    (`prePause`) and after a resume (`postResume`). Only these two events
    can be triggered: `preStart`, `preTerminate`, and `periodic` run without
    a request.

    The request names the event only. The command comes from the config
    that execd validated for the current sandbox: the one delivered at
    startup or by the latest `POST /v1/lifecycle/config`.

    The hook's output also goes to the execd logs. `stdout` and `stderr`
    hold at most the last 4 KiB of each. A run that is still going when
    execd is initialized for another allocation is cancelled.

    Args:
        body (LifecycleRunRequest):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | LifecycleRunResult
    """

    return sync_detailed(
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleRunRequest,
) -> Response[ErrorResponse | LifecycleRunResult]:
    """Run a transition hook

     Runs the hook that the sandbox's lifecycle config holds for `event` and
    waits for it to finish. The lifecycle server calls this before a pause
    (`prePause`) and after a resume (`postResume`). Only these two events
    can be triggered: `preStart`, `preTerminate`, and `periodic` run without
    a request.

    The request names the event only. The command comes from the config
    that execd validated for the current sandbox: the one delivered at
    startup or by the latest `POST /v1/lifecycle/config`.

    The hook's output also goes to the execd logs. `stdout` and `stderr`
    hold at most the last 4 KiB of each. A run that is still going when
    execd is initialized for another allocation is cancelled.

    Args:
        body (LifecycleRunRequest):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | LifecycleRunResult]
    """

    kwargs = _get_kwargs(
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleRunRequest,
) -> ErrorResponse | LifecycleRunResult | None:
    """Run a transition hook

     Runs the hook that the sandbox's lifecycle config holds for `event` and
    waits for it to finish. The lifecycle server calls this before a pause
    (`prePause`) and after a resume (`postResume`). Only these two events
    can be triggered: `preStart`, `preTerminate`, and `periodic` run without
    a request.

    The request names the event only. The command comes from the config
    that execd validated for the current sandbox: the one delivered at
    startup or by the latest `POST /v1/lifecycle/config`.

    The hook's output also goes to the execd logs. `stdout` and `stderr`
    hold at most the last 4 KiB of each. A run that is still going when
    execd is initialized for another allocation is cancelled.

    Args:
        body (LifecycleRunRequest):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | LifecycleRunResult
    """

    return (
        await asyncio_detailed(
            client=client,
            body=body,
        )
    ).parsed
