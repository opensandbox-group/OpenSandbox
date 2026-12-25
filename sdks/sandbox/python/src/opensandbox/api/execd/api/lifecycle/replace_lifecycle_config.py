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

import httpx

from ... import errors
from ...client import AuthenticatedClient, Client
from ...models.error_response import ErrorResponse
from ...models.lifecycle_config import LifecycleConfig
from ...types import Response


def _get_kwargs(
    *,
    body: LifecycleConfig,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/lifecycle/config",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Any | ErrorResponse | None:
    if response.status_code == 200:
        response_200 = cast(Any, None)
        return response_200

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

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


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[Any | ErrorResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleConfig,
) -> Response[Any | ErrorResponse]:
    """Replace the lifecycle config

     Replaces the whole lifecycle config of the sandbox, so a hook that is
    omitted is removed. `preStart` takes effect the next time the container
    starts, and `periodic` hooks are rescheduled from the new config.

    The config is saved before it takes effect, so it survives an execd
    restart, where it is loaded in place of the config delivered at
    startup. Nothing changes when it cannot be saved.

    The replacement is remembered for this sandbox alone: a later
    initialization of execd for the same sandbox that omits the lifecycle
    starts from it, while another sandbox starts from its own config. The
    request is refused with `503` until startup has finished, and with
    `401` when execd was initialized for another allocation on the way.

    Args:
        body (LifecycleConfig): Lifecycle config of the sandbox; an omitted hook is not configured

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse]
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
    body: LifecycleConfig,
) -> Any | ErrorResponse | None:
    """Replace the lifecycle config

     Replaces the whole lifecycle config of the sandbox, so a hook that is
    omitted is removed. `preStart` takes effect the next time the container
    starts, and `periodic` hooks are rescheduled from the new config.

    The config is saved before it takes effect, so it survives an execd
    restart, where it is loaded in place of the config delivered at
    startup. Nothing changes when it cannot be saved.

    The replacement is remembered for this sandbox alone: a later
    initialization of execd for the same sandbox that omits the lifecycle
    starts from it, while another sandbox starts from its own config. The
    request is refused with `503` until startup has finished, and with
    `401` when execd was initialized for another allocation on the way.

    Args:
        body (LifecycleConfig): Lifecycle config of the sandbox; an omitted hook is not configured

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse
    """

    return sync_detailed(
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleConfig,
) -> Response[Any | ErrorResponse]:
    """Replace the lifecycle config

     Replaces the whole lifecycle config of the sandbox, so a hook that is
    omitted is removed. `preStart` takes effect the next time the container
    starts, and `periodic` hooks are rescheduled from the new config.

    The config is saved before it takes effect, so it survives an execd
    restart, where it is loaded in place of the config delivered at
    startup. Nothing changes when it cannot be saved.

    The replacement is remembered for this sandbox alone: a later
    initialization of execd for the same sandbox that omits the lifecycle
    starts from it, while another sandbox starts from its own config. The
    request is refused with `503` until startup has finished, and with
    `401` when execd was initialized for another allocation on the way.

    Args:
        body (LifecycleConfig): Lifecycle config of the sandbox; an omitted hook is not configured

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[Any | ErrorResponse]
    """

    kwargs = _get_kwargs(
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: LifecycleConfig,
) -> Any | ErrorResponse | None:
    """Replace the lifecycle config

     Replaces the whole lifecycle config of the sandbox, so a hook that is
    omitted is removed. `preStart` takes effect the next time the container
    starts, and `periodic` hooks are rescheduled from the new config.

    The config is saved before it takes effect, so it survives an execd
    restart, where it is loaded in place of the config delivered at
    startup. Nothing changes when it cannot be saved.

    The replacement is remembered for this sandbox alone: a later
    initialization of execd for the same sandbox that omits the lifecycle
    starts from it, while another sandbox starts from its own config. The
    request is refused with `503` until startup has finished, and with
    `401` when execd was initialized for another allocation on the way.

    Args:
        body (LifecycleConfig): Lifecycle config of the sandbox; an omitted hook is not configured

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Any | ErrorResponse
    """

    return (
        await asyncio_detailed(
            client=client,
            body=body,
        )
    ).parsed
