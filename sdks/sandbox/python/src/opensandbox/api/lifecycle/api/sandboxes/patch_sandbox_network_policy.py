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
from ...models.network_rule import NetworkRule
from ...models.policy_status_response import PolicyStatusResponse
from ...types import UNSET, Response, Unset


def _get_kwargs(
    sandbox_id: str,
    *,
    body: list[NetworkRule],
    drop_established: bool | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    params: dict[str, Any] = {}

    params["dropEstablished"] = drop_established

    params = {k: v for k, v in params.items() if v is not UNSET and v is not None}

    _kwargs: dict[str, Any] = {
        "method": "patch",
        "url": "/sandboxes/{sandbox_id}/networkpolicy".format(
            sandbox_id=quote(str(sandbox_id), safe=""),
        ),
        "params": params,
    }

    _kwargs["json"] = []
    for body_item_data in body:
        body_item = body_item_data.to_dict()
        _kwargs["json"].append(body_item)

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | PolicyStatusResponse | str | None:
    if response.status_code == 200:
        response_200 = PolicyStatusResponse.from_dict(response.json())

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

    if response.status_code == 500:
        try:
            response_500 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_500

    if response.status_code == 501:
        response_501 = response.text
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
) -> Response[ErrorResponse | PolicyStatusResponse | str]:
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
    body: list[NetworkRule],
    drop_established: bool | Unset = UNSET,
) -> Response[ErrorResponse | PolicyStatusResponse | str]:
    """Patch sandbox network policy rules

     Merges egress rules into the current policy using the same semantics
    as the sandbox-side egress service PATCH endpoint: incoming rules
    take priority over existing rules with the same target and replace
    them in place; within one patch payload, the first rule for a target
    wins; existing rules for other targets and the current defaultAction
    are preserved. Fsb composes the merge server-side (relay GET → merge
    → relay PUT carrying the read revision) — a concurrent writer wins
    and the stale merge is a 409. Other backends proxy the sandbox-side
    egress service.

    Args:
        sandbox_id (str):
        drop_established (bool | Unset):
        body (list[NetworkRule]):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PolicyStatusResponse | str]
    """

    kwargs = _get_kwargs(
        sandbox_id=sandbox_id,
        body=body,
        drop_established=drop_established,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: list[NetworkRule],
    drop_established: bool | Unset = UNSET,
) -> ErrorResponse | PolicyStatusResponse | str | None:
    """Patch sandbox network policy rules

     Merges egress rules into the current policy using the same semantics
    as the sandbox-side egress service PATCH endpoint: incoming rules
    take priority over existing rules with the same target and replace
    them in place; within one patch payload, the first rule for a target
    wins; existing rules for other targets and the current defaultAction
    are preserved. Fsb composes the merge server-side (relay GET → merge
    → relay PUT carrying the read revision) — a concurrent writer wins
    and the stale merge is a 409. Other backends proxy the sandbox-side
    egress service.

    Args:
        sandbox_id (str):
        drop_established (bool | Unset):
        body (list[NetworkRule]):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PolicyStatusResponse | str
    """

    return sync_detailed(
        sandbox_id=sandbox_id,
        client=client,
        body=body,
        drop_established=drop_established,
    ).parsed


async def asyncio_detailed(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: list[NetworkRule],
    drop_established: bool | Unset = UNSET,
) -> Response[ErrorResponse | PolicyStatusResponse | str]:
    """Patch sandbox network policy rules

     Merges egress rules into the current policy using the same semantics
    as the sandbox-side egress service PATCH endpoint: incoming rules
    take priority over existing rules with the same target and replace
    them in place; within one patch payload, the first rule for a target
    wins; existing rules for other targets and the current defaultAction
    are preserved. Fsb composes the merge server-side (relay GET → merge
    → relay PUT carrying the read revision) — a concurrent writer wins
    and the stale merge is a 409. Other backends proxy the sandbox-side
    egress service.

    Args:
        sandbox_id (str):
        drop_established (bool | Unset):
        body (list[NetworkRule]):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | PolicyStatusResponse | str]
    """

    kwargs = _get_kwargs(
        sandbox_id=sandbox_id,
        body=body,
        drop_established=drop_established,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    sandbox_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: list[NetworkRule],
    drop_established: bool | Unset = UNSET,
) -> ErrorResponse | PolicyStatusResponse | str | None:
    """Patch sandbox network policy rules

     Merges egress rules into the current policy using the same semantics
    as the sandbox-side egress service PATCH endpoint: incoming rules
    take priority over existing rules with the same target and replace
    them in place; within one patch payload, the first rule for a target
    wins; existing rules for other targets and the current defaultAction
    are preserved. Fsb composes the merge server-side (relay GET → merge
    → relay PUT carrying the read revision) — a concurrent writer wins
    and the stale merge is a 409. Other backends proxy the sandbox-side
    egress service.

    Args:
        sandbox_id (str):
        drop_established (bool | Unset):
        body (list[NetworkRule]):

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | PolicyStatusResponse | str
    """

    return (
        await asyncio_detailed(
            sandbox_id=sandbox_id,
            client=client,
            body=body,
            drop_established=drop_established,
        )
    ).parsed
