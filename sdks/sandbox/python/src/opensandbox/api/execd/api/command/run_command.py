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
from ...models.run_command_request import RunCommandRequest
from ...models.server_stream_event import ServerStreamEvent
from ...types import UNSET, Response, Unset


def _get_kwargs(
    *,
    body: RunCommandRequest,
    idempotency_key: str | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}
    if not isinstance(idempotency_key, Unset):
        headers["Idempotency-Key"] = idempotency_key

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/command",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | ServerStreamEvent | None:
    if response.status_code == 200:
        response_200 = ServerStreamEvent.from_dict(response.text)

        return response_200

    if response.status_code == 400:
        try:
            response_400 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_400

    if response.status_code == 409:
        try:
            response_409 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_409

    if response.status_code == 422:
        try:
            response_422 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_422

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
) -> Response[ErrorResponse | ServerStreamEvent]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: RunCommandRequest,
    idempotency_key: str | Unset = UNSET,
) -> Response[ErrorResponse | ServerStreamEvent]:
    r"""Execute shell command or native argv

     Executes shell text (`command`) or native arguments (`argv`) and streams output using SSE; supply
    exactly one input mode.
    The command can run in foreground or background mode. The response includes stdout, stderr,
    execution status, and completion events.
    In foreground mode, stdout and stderr event text preserves the original line endings
    (`\n`, `\r`, or `\r\n`). Concatenate text from each stream's events to recover its output;
    the final event may contain an unterminated fragment.
    A line longer than 16 MiB is split across several events, and only the last of them
    ends with the line ending.
    Optionally specify `timeout` (milliseconds) to enforce a maximum runtime; the server will
    terminate the process when the timeout is reached. You can also pass `uid`/`gid` to run
    with specific user/group IDs, and `envs` to inject environment variables.
    Background commands accept an optional `Idempotency-Key` header. A retry with the same key and
    the same request body starts no second process: the response replays the `init` event with the
    original command ID and an `execution_complete` event, and sets `Idempotency-Key-Replayed: true`.
    A key expires together with the record of the command it started.

    Args:
        idempotency_key (str | Unset):
        body (RunCommandRequest): Execute exactly one of command (shell text) or argv (native
            arguments).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | ServerStreamEvent]
    """

    kwargs = _get_kwargs(
        body=body,
        idempotency_key=idempotency_key,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    *,
    client: AuthenticatedClient | Client,
    body: RunCommandRequest,
    idempotency_key: str | Unset = UNSET,
) -> ErrorResponse | ServerStreamEvent | None:
    r"""Execute shell command or native argv

     Executes shell text (`command`) or native arguments (`argv`) and streams output using SSE; supply
    exactly one input mode.
    The command can run in foreground or background mode. The response includes stdout, stderr,
    execution status, and completion events.
    In foreground mode, stdout and stderr event text preserves the original line endings
    (`\n`, `\r`, or `\r\n`). Concatenate text from each stream's events to recover its output;
    the final event may contain an unterminated fragment.
    A line longer than 16 MiB is split across several events, and only the last of them
    ends with the line ending.
    Optionally specify `timeout` (milliseconds) to enforce a maximum runtime; the server will
    terminate the process when the timeout is reached. You can also pass `uid`/`gid` to run
    with specific user/group IDs, and `envs` to inject environment variables.
    Background commands accept an optional `Idempotency-Key` header. A retry with the same key and
    the same request body starts no second process: the response replays the `init` event with the
    original command ID and an `execution_complete` event, and sets `Idempotency-Key-Replayed: true`.
    A key expires together with the record of the command it started.

    Args:
        idempotency_key (str | Unset):
        body (RunCommandRequest): Execute exactly one of command (shell text) or argv (native
            arguments).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | ServerStreamEvent
    """

    return sync_detailed(
        client=client,
        body=body,
        idempotency_key=idempotency_key,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: RunCommandRequest,
    idempotency_key: str | Unset = UNSET,
) -> Response[ErrorResponse | ServerStreamEvent]:
    r"""Execute shell command or native argv

     Executes shell text (`command`) or native arguments (`argv`) and streams output using SSE; supply
    exactly one input mode.
    The command can run in foreground or background mode. The response includes stdout, stderr,
    execution status, and completion events.
    In foreground mode, stdout and stderr event text preserves the original line endings
    (`\n`, `\r`, or `\r\n`). Concatenate text from each stream's events to recover its output;
    the final event may contain an unterminated fragment.
    A line longer than 16 MiB is split across several events, and only the last of them
    ends with the line ending.
    Optionally specify `timeout` (milliseconds) to enforce a maximum runtime; the server will
    terminate the process when the timeout is reached. You can also pass `uid`/`gid` to run
    with specific user/group IDs, and `envs` to inject environment variables.
    Background commands accept an optional `Idempotency-Key` header. A retry with the same key and
    the same request body starts no second process: the response replays the `init` event with the
    original command ID and an `execution_complete` event, and sets `Idempotency-Key-Replayed: true`.
    A key expires together with the record of the command it started.

    Args:
        idempotency_key (str | Unset):
        body (RunCommandRequest): Execute exactly one of command (shell text) or argv (native
            arguments).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | ServerStreamEvent]
    """

    kwargs = _get_kwargs(
        body=body,
        idempotency_key=idempotency_key,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: RunCommandRequest,
    idempotency_key: str | Unset = UNSET,
) -> ErrorResponse | ServerStreamEvent | None:
    r"""Execute shell command or native argv

     Executes shell text (`command`) or native arguments (`argv`) and streams output using SSE; supply
    exactly one input mode.
    The command can run in foreground or background mode. The response includes stdout, stderr,
    execution status, and completion events.
    In foreground mode, stdout and stderr event text preserves the original line endings
    (`\n`, `\r`, or `\r\n`). Concatenate text from each stream's events to recover its output;
    the final event may contain an unterminated fragment.
    A line longer than 16 MiB is split across several events, and only the last of them
    ends with the line ending.
    Optionally specify `timeout` (milliseconds) to enforce a maximum runtime; the server will
    terminate the process when the timeout is reached. You can also pass `uid`/`gid` to run
    with specific user/group IDs, and `envs` to inject environment variables.
    Background commands accept an optional `Idempotency-Key` header. A retry with the same key and
    the same request body starts no second process: the response replays the `init` event with the
    original command ID and an `execution_complete` event, and sets `Idempotency-Key-Replayed: true`.
    A key expires together with the record of the command it started.

    Args:
        idempotency_key (str | Unset):
        body (RunCommandRequest): Execute exactly one of command (shell text) or argv (native
            arguments).

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | ServerStreamEvent
    """

    return (
        await asyncio_detailed(
            client=client,
            body=body,
            idempotency_key=idempotency_key,
        )
    ).parsed
