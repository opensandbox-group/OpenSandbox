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
from ...models.create_sandbox_request import CreateSandboxRequest
from ...models.create_sandbox_response import CreateSandboxResponse
from ...models.error_response import ErrorResponse
from ...types import Response


def _get_kwargs(
    *,
    body: CreateSandboxRequest,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/sandboxes",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> CreateSandboxResponse | ErrorResponse | None:
    if response.status_code == 202:
        data = response.json()
        if "entrypoint" not in data:
            # Older servers omit an inherited entrypoint in a successful pool allocation.
            from json import loads

            request = loads(response.request.content)
            if (
                request.get("extensions", {}).get("poolRef", "").strip()
                and request.keys().isdisjoint(("image", "snapshotId", "templateId", "entrypoint"))
            ):
                data["entrypoint"] = []
        response_202 = CreateSandboxResponse.from_dict(data)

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

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[CreateSandboxResponse | ErrorResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSandboxRequest,
) -> Response[CreateSandboxResponse | ErrorResponse]:
    r"""Create a sandbox

     Creates a new sandbox from a container image, restores one from a
    persistent sandbox snapshot, or allocates one from a pre-configured
    Pool, with optional resource limits, environment variables, and metadata.

    Standard mode requires exactly one startup source:
    - `image` to provision directly from a container image.
    - `snapshotId` to restore from a previously created snapshot.

    Pool mode uses `extensions.poolRef` to select the pre-created Pod and
    schedules a per-allocation task; `image` and `snapshotId` are not
    required.

    When `image` is provided, `entrypoint` is required. When `snapshotId` is
    provided, `entrypoint` is optional. If omitted, the server defaults the
    sandbox entrypoint to `[\"tail\", \"-f\", \"/dev/null\"]`.

    ## Authentication

    API Key authentication is required via:
    - `OPEN-SANDBOX-API-KEY: <api-key>` header

    Args:
        body (CreateSandboxRequest): Request to create a new sandbox from either a container
            image, a snapshot,
            or a pre-configured pool (via `extensions.poolRef`).

            **Standard mode**: Exactly one of `image` or `snapshotId` must be provided,
            and `resourceLimits` is required except for an FSB RootfsOnly snapshot restore.

            When `image` is provided, `entrypoint` is required. When `snapshotId` is
            provided, `entrypoint` is optional. If omitted, the server defaults the
            sandbox entrypoint to `["tail", "-f", "/dev/null"]`.

            **Pool mode**: When `extensions.poolRef` is set, the sandbox is created from
            a pre-configured on-demand Pool. In this case `image` and `resourceLimits`
            are optional and defined by the Pool CRD template. `entrypoint` is also
            optional; when omitted, the server creates a per-allocation task using
            `['tail', '-f', '/dev/null']`. The Pool must run task-executor and provide
            bootstrap plus execd.
            `networkPolicy` is supported for DNS-mode pools with authenticated claim binding,
            non-restarting pods and Delete recycling. The optional `extensions.poolEgressToken`
            supplies a fresh 32-byte lowercase hex claim credential; otherwise the server
            generates one. Claim binding must complete before task execution.
            `snapshotId`, `platform`, `volumes`, and
            `credentialProxy.enabled` must not be provided together with `poolRef`.

            **Note**: API Key authentication is required via the `OPEN-SANDBOX-API-KEY` header.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[CreateSandboxResponse | ErrorResponse]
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
    body: CreateSandboxRequest,
) -> CreateSandboxResponse | ErrorResponse | None:
    r"""Create a sandbox

     Creates a new sandbox from a container image, restores one from a
    persistent sandbox snapshot, or allocates one from a pre-configured
    Pool, with optional resource limits, environment variables, and metadata.

    Standard mode requires exactly one startup source:
    - `image` to provision directly from a container image.
    - `snapshotId` to restore from a previously created snapshot.

    Pool mode uses `extensions.poolRef` to select the pre-created Pod and
    schedules a per-allocation task; `image` and `snapshotId` are not
    required.

    When `image` is provided, `entrypoint` is required. When `snapshotId` is
    provided, `entrypoint` is optional. If omitted, the server defaults the
    sandbox entrypoint to `[\"tail\", \"-f\", \"/dev/null\"]`.

    ## Authentication

    API Key authentication is required via:
    - `OPEN-SANDBOX-API-KEY: <api-key>` header

    Args:
        body (CreateSandboxRequest): Request to create a new sandbox from either a container
            image, a snapshot,
            or a pre-configured pool (via `extensions.poolRef`).

            **Standard mode**: Exactly one of `image` or `snapshotId` must be provided,
            and `resourceLimits` is required except for an FSB RootfsOnly snapshot restore.

            When `image` is provided, `entrypoint` is required. When `snapshotId` is
            provided, `entrypoint` is optional. If omitted, the server defaults the
            sandbox entrypoint to `["tail", "-f", "/dev/null"]`.

            **Pool mode**: When `extensions.poolRef` is set, the sandbox is created from
            a pre-configured on-demand Pool. In this case `image` and `resourceLimits`
            are optional and defined by the Pool CRD template. `entrypoint` is also
            optional; when omitted, the server creates a per-allocation task using
            `['tail', '-f', '/dev/null']`. The Pool must run task-executor and provide
            bootstrap plus execd.
            `networkPolicy` is supported for DNS-mode pools with authenticated claim binding,
            non-restarting pods and Delete recycling. The optional `extensions.poolEgressToken`
            supplies a fresh 32-byte lowercase hex claim credential; otherwise the server
            generates one. Claim binding must complete before task execution.
            `snapshotId`, `platform`, `volumes`, and
            `credentialProxy.enabled` must not be provided together with `poolRef`.

            **Note**: API Key authentication is required via the `OPEN-SANDBOX-API-KEY` header.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        CreateSandboxResponse | ErrorResponse
    """

    return sync_detailed(
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSandboxRequest,
) -> Response[CreateSandboxResponse | ErrorResponse]:
    r"""Create a sandbox

     Creates a new sandbox from a container image, restores one from a
    persistent sandbox snapshot, or allocates one from a pre-configured
    Pool, with optional resource limits, environment variables, and metadata.

    Standard mode requires exactly one startup source:
    - `image` to provision directly from a container image.
    - `snapshotId` to restore from a previously created snapshot.

    Pool mode uses `extensions.poolRef` to select the pre-created Pod and
    schedules a per-allocation task; `image` and `snapshotId` are not
    required.

    When `image` is provided, `entrypoint` is required. When `snapshotId` is
    provided, `entrypoint` is optional. If omitted, the server defaults the
    sandbox entrypoint to `[\"tail\", \"-f\", \"/dev/null\"]`.

    ## Authentication

    API Key authentication is required via:
    - `OPEN-SANDBOX-API-KEY: <api-key>` header

    Args:
        body (CreateSandboxRequest): Request to create a new sandbox from either a container
            image, a snapshot,
            or a pre-configured pool (via `extensions.poolRef`).

            **Standard mode**: Exactly one of `image` or `snapshotId` must be provided,
            and `resourceLimits` is required except for an FSB RootfsOnly snapshot restore.

            When `image` is provided, `entrypoint` is required. When `snapshotId` is
            provided, `entrypoint` is optional. If omitted, the server defaults the
            sandbox entrypoint to `["tail", "-f", "/dev/null"]`.

            **Pool mode**: When `extensions.poolRef` is set, the sandbox is created from
            a pre-configured on-demand Pool. In this case `image` and `resourceLimits`
            are optional and defined by the Pool CRD template. `entrypoint` is also
            optional; when omitted, the server creates a per-allocation task using
            `['tail', '-f', '/dev/null']`. The Pool must run task-executor and provide
            bootstrap plus execd.
            `networkPolicy` is supported for DNS-mode pools with authenticated claim binding,
            non-restarting pods and Delete recycling. The optional `extensions.poolEgressToken`
            supplies a fresh 32-byte lowercase hex claim credential; otherwise the server
            generates one. Claim binding must complete before task execution.
            `snapshotId`, `platform`, `volumes`, and
            `credentialProxy.enabled` must not be provided together with `poolRef`.

            **Note**: API Key authentication is required via the `OPEN-SANDBOX-API-KEY` header.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[CreateSandboxResponse | ErrorResponse]
    """

    kwargs = _get_kwargs(
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: CreateSandboxRequest,
) -> CreateSandboxResponse | ErrorResponse | None:
    r"""Create a sandbox

     Creates a new sandbox from a container image, restores one from a
    persistent sandbox snapshot, or allocates one from a pre-configured
    Pool, with optional resource limits, environment variables, and metadata.

    Standard mode requires exactly one startup source:
    - `image` to provision directly from a container image.
    - `snapshotId` to restore from a previously created snapshot.

    Pool mode uses `extensions.poolRef` to select the pre-created Pod and
    schedules a per-allocation task; `image` and `snapshotId` are not
    required.

    When `image` is provided, `entrypoint` is required. When `snapshotId` is
    provided, `entrypoint` is optional. If omitted, the server defaults the
    sandbox entrypoint to `[\"tail\", \"-f\", \"/dev/null\"]`.

    ## Authentication

    API Key authentication is required via:
    - `OPEN-SANDBOX-API-KEY: <api-key>` header

    Args:
        body (CreateSandboxRequest): Request to create a new sandbox from either a container
            image, a snapshot,
            or a pre-configured pool (via `extensions.poolRef`).

            **Standard mode**: Exactly one of `image` or `snapshotId` must be provided,
            and `resourceLimits` is required except for an FSB RootfsOnly snapshot restore.

            When `image` is provided, `entrypoint` is required. When `snapshotId` is
            provided, `entrypoint` is optional. If omitted, the server defaults the
            sandbox entrypoint to `["tail", "-f", "/dev/null"]`.

            **Pool mode**: When `extensions.poolRef` is set, the sandbox is created from
            a pre-configured on-demand Pool. In this case `image` and `resourceLimits`
            are optional and defined by the Pool CRD template. `entrypoint` is also
            optional; when omitted, the server creates a per-allocation task using
            `['tail', '-f', '/dev/null']`. The Pool must run task-executor and provide
            bootstrap plus execd.
            `networkPolicy` is supported for DNS-mode pools with authenticated claim binding,
            non-restarting pods and Delete recycling. The optional `extensions.poolEgressToken`
            supplies a fresh 32-byte lowercase hex claim credential; otherwise the server
            generates one. Claim binding must complete before task execution.
            `snapshotId`, `platform`, `volumes`, and
            `credentialProxy.enabled` must not be provided together with `poolRef`.

            **Note**: API Key authentication is required via the `OPEN-SANDBOX-API-KEY` header.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        CreateSandboxResponse | ErrorResponse
    """

    return (
        await asyncio_detailed(
            client=client,
            body=body,
        )
    ).parsed
