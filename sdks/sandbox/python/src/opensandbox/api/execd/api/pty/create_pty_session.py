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
from ...models.create_pty_session_request import CreatePtySessionRequest
from ...models.create_pty_session_response import CreatePtySessionResponse
from ...models.error_response import ErrorResponse
from ...types import UNSET, Response, Unset


def _get_kwargs(
    *,
    body: CreatePtySessionRequest | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/pty",
    }

    if not isinstance(body, Unset):
        _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> CreatePtySessionResponse | ErrorResponse | None:
    if response.status_code == 201:
        response_201 = CreatePtySessionResponse.from_dict(response.json())

        return response_201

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

    if response.status_code == 501:
        try:
            response_501 = ErrorResponse.from_dict(response.json())
        except (ValueError, TypeError, KeyError):
            return None

        return response_501

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[CreatePtySessionResponse | ErrorResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreatePtySessionRequest | Unset = UNSET,
) -> Response[CreatePtySessionResponse | ErrorResponse]:
    r"""Create interactive PTY session

     Allocates a new interactive shell session record and returns its `session_id` (`201 Created`).
    The underlying shell process (`bash --noprofile --norc` when available, falling back to `sh`)
    starts lazily when the first read/write holder opens the WebSocket endpoint
    `GET /pty/{sessionId}/ws`. Supported on Unix/Linux/macOS only (`501 NOT_SUPPORTED` on Windows).

    ### WebSocket Streaming Endpoint (`GET /pty/{sessionId}/ws`)
    Upgrade to WebSocket using subprotocol `opensandbox-pty`. Browser clients that cannot attach
    the `X-EXECD-ACCESS-TOKEN` HTTP header may present the token as an additional subprotocol entry
    `base64url.bearer.execd.opensandbox.<token>` (strict unpadded base64url, RFC 4648 §5) alongside
    `opensandbox-pty`. When `X-EXECD-ACCESS-TOKEN` is present as an HTTP header, the header takes
    precedence.

    **Query parameters**:
    - `pty`: Set `pty=0` to launch plain stdin/stdout/stderr pipes instead of a PTY (default PTY mode
    sets `TERM=xterm-256color` when `TERM` is unset or empty).
    - `since`: Non-negative byte offset into the bounded replay buffer (`output_offset` from `GET
    /pty/{sessionId}`) to replay retained output on connect/reconnect.
    - `takeover`: Set `takeover=1` on a holder connection to evict the active holder with WebSocket
    close code `4001` (`TAKEN_OVER`) instead of failing pre-upgrade with HTTP `409 Conflict`
    (`ALREADY_CONNECTED`).
    - `mode`: Set `mode=viewer` to attach a concurrent read-only viewer (requires a running shell,
    otherwise HTTP `409 Conflict` `VIEWER_REQUIRES_RUNNING_SESSION`).

    **Binary WebSocket frames** (1-byte type prefix):
    - `0x00` + raw stdin bytes (client -> server, holder only)
    - `0x01` + raw stdout bytes (server -> client, holder)
    - `0x02` + raw stderr bytes (server -> client, holder in pipe mode `pty=0`)
    - `0x03` + 8-byte big-endian signed `int64` byte offset + raw replay bytes (server -> client,
    initial snapshot on holder and all replay/live chunks on viewers)

    **JSON text control frames**:
    - Client -> server: `{\"type\":\"resize\",\"cols\":120,\"rows\":40}`,
    `{\"type\":\"signal\",\"signal\":\"SIGINT\"}` (`SIGINT`, `SIGTERM`, `SIGKILL`, `SIGQUIT`, `SIGHUP`),
    `{\"type\":\"ping\"}`, and debug fallback `{\"type\":\"stdin\",\"data\":\"...\"}` (mutating frames
    on a viewer return `READ_ONLY` and close after 5 violations).
    - Server -> client: `{\"type\":\"connected\",\"session_id\":\"...\",\"mode\":\"pty\"|\"pipe\",\"role
    \":\"holder\"|\"viewer\"}`, `{\"type\":\"pong\",\"timestamp\":...}`,
    `{\"type\":\"exit\",\"exit_code\":0}`, and `{\"type\":\"error\",\"code\":\"...\",\"error\":\"...\"}`
    (`SESSION_GONE`, `START_FAILED`, `STDIN_WRITE_FAILED`, `INVALID_FRAME`, `ALREADY_CONNECTED`,
    `TAKEN_OVER`, `READ_ONLY`, `VIEWER_REQUIRES_RUNNING_SESSION`, `RUNTIME_ERROR`).

    Args:
        body (CreatePtySessionRequest | Unset): Request to create an interactive PTY or pipe shell
            session (optional body; empty treated as defaults)

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[CreatePtySessionResponse | ErrorResponse]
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
    body: CreatePtySessionRequest | Unset = UNSET,
) -> CreatePtySessionResponse | ErrorResponse | None:
    r"""Create interactive PTY session

     Allocates a new interactive shell session record and returns its `session_id` (`201 Created`).
    The underlying shell process (`bash --noprofile --norc` when available, falling back to `sh`)
    starts lazily when the first read/write holder opens the WebSocket endpoint
    `GET /pty/{sessionId}/ws`. Supported on Unix/Linux/macOS only (`501 NOT_SUPPORTED` on Windows).

    ### WebSocket Streaming Endpoint (`GET /pty/{sessionId}/ws`)
    Upgrade to WebSocket using subprotocol `opensandbox-pty`. Browser clients that cannot attach
    the `X-EXECD-ACCESS-TOKEN` HTTP header may present the token as an additional subprotocol entry
    `base64url.bearer.execd.opensandbox.<token>` (strict unpadded base64url, RFC 4648 §5) alongside
    `opensandbox-pty`. When `X-EXECD-ACCESS-TOKEN` is present as an HTTP header, the header takes
    precedence.

    **Query parameters**:
    - `pty`: Set `pty=0` to launch plain stdin/stdout/stderr pipes instead of a PTY (default PTY mode
    sets `TERM=xterm-256color` when `TERM` is unset or empty).
    - `since`: Non-negative byte offset into the bounded replay buffer (`output_offset` from `GET
    /pty/{sessionId}`) to replay retained output on connect/reconnect.
    - `takeover`: Set `takeover=1` on a holder connection to evict the active holder with WebSocket
    close code `4001` (`TAKEN_OVER`) instead of failing pre-upgrade with HTTP `409 Conflict`
    (`ALREADY_CONNECTED`).
    - `mode`: Set `mode=viewer` to attach a concurrent read-only viewer (requires a running shell,
    otherwise HTTP `409 Conflict` `VIEWER_REQUIRES_RUNNING_SESSION`).

    **Binary WebSocket frames** (1-byte type prefix):
    - `0x00` + raw stdin bytes (client -> server, holder only)
    - `0x01` + raw stdout bytes (server -> client, holder)
    - `0x02` + raw stderr bytes (server -> client, holder in pipe mode `pty=0`)
    - `0x03` + 8-byte big-endian signed `int64` byte offset + raw replay bytes (server -> client,
    initial snapshot on holder and all replay/live chunks on viewers)

    **JSON text control frames**:
    - Client -> server: `{\"type\":\"resize\",\"cols\":120,\"rows\":40}`,
    `{\"type\":\"signal\",\"signal\":\"SIGINT\"}` (`SIGINT`, `SIGTERM`, `SIGKILL`, `SIGQUIT`, `SIGHUP`),
    `{\"type\":\"ping\"}`, and debug fallback `{\"type\":\"stdin\",\"data\":\"...\"}` (mutating frames
    on a viewer return `READ_ONLY` and close after 5 violations).
    - Server -> client: `{\"type\":\"connected\",\"session_id\":\"...\",\"mode\":\"pty\"|\"pipe\",\"role
    \":\"holder\"|\"viewer\"}`, `{\"type\":\"pong\",\"timestamp\":...}`,
    `{\"type\":\"exit\",\"exit_code\":0}`, and `{\"type\":\"error\",\"code\":\"...\",\"error\":\"...\"}`
    (`SESSION_GONE`, `START_FAILED`, `STDIN_WRITE_FAILED`, `INVALID_FRAME`, `ALREADY_CONNECTED`,
    `TAKEN_OVER`, `READ_ONLY`, `VIEWER_REQUIRES_RUNNING_SESSION`, `RUNTIME_ERROR`).

    Args:
        body (CreatePtySessionRequest | Unset): Request to create an interactive PTY or pipe shell
            session (optional body; empty treated as defaults)

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        CreatePtySessionResponse | ErrorResponse
    """

    return sync_detailed(
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreatePtySessionRequest | Unset = UNSET,
) -> Response[CreatePtySessionResponse | ErrorResponse]:
    r"""Create interactive PTY session

     Allocates a new interactive shell session record and returns its `session_id` (`201 Created`).
    The underlying shell process (`bash --noprofile --norc` when available, falling back to `sh`)
    starts lazily when the first read/write holder opens the WebSocket endpoint
    `GET /pty/{sessionId}/ws`. Supported on Unix/Linux/macOS only (`501 NOT_SUPPORTED` on Windows).

    ### WebSocket Streaming Endpoint (`GET /pty/{sessionId}/ws`)
    Upgrade to WebSocket using subprotocol `opensandbox-pty`. Browser clients that cannot attach
    the `X-EXECD-ACCESS-TOKEN` HTTP header may present the token as an additional subprotocol entry
    `base64url.bearer.execd.opensandbox.<token>` (strict unpadded base64url, RFC 4648 §5) alongside
    `opensandbox-pty`. When `X-EXECD-ACCESS-TOKEN` is present as an HTTP header, the header takes
    precedence.

    **Query parameters**:
    - `pty`: Set `pty=0` to launch plain stdin/stdout/stderr pipes instead of a PTY (default PTY mode
    sets `TERM=xterm-256color` when `TERM` is unset or empty).
    - `since`: Non-negative byte offset into the bounded replay buffer (`output_offset` from `GET
    /pty/{sessionId}`) to replay retained output on connect/reconnect.
    - `takeover`: Set `takeover=1` on a holder connection to evict the active holder with WebSocket
    close code `4001` (`TAKEN_OVER`) instead of failing pre-upgrade with HTTP `409 Conflict`
    (`ALREADY_CONNECTED`).
    - `mode`: Set `mode=viewer` to attach a concurrent read-only viewer (requires a running shell,
    otherwise HTTP `409 Conflict` `VIEWER_REQUIRES_RUNNING_SESSION`).

    **Binary WebSocket frames** (1-byte type prefix):
    - `0x00` + raw stdin bytes (client -> server, holder only)
    - `0x01` + raw stdout bytes (server -> client, holder)
    - `0x02` + raw stderr bytes (server -> client, holder in pipe mode `pty=0`)
    - `0x03` + 8-byte big-endian signed `int64` byte offset + raw replay bytes (server -> client,
    initial snapshot on holder and all replay/live chunks on viewers)

    **JSON text control frames**:
    - Client -> server: `{\"type\":\"resize\",\"cols\":120,\"rows\":40}`,
    `{\"type\":\"signal\",\"signal\":\"SIGINT\"}` (`SIGINT`, `SIGTERM`, `SIGKILL`, `SIGQUIT`, `SIGHUP`),
    `{\"type\":\"ping\"}`, and debug fallback `{\"type\":\"stdin\",\"data\":\"...\"}` (mutating frames
    on a viewer return `READ_ONLY` and close after 5 violations).
    - Server -> client: `{\"type\":\"connected\",\"session_id\":\"...\",\"mode\":\"pty\"|\"pipe\",\"role
    \":\"holder\"|\"viewer\"}`, `{\"type\":\"pong\",\"timestamp\":...}`,
    `{\"type\":\"exit\",\"exit_code\":0}`, and `{\"type\":\"error\",\"code\":\"...\",\"error\":\"...\"}`
    (`SESSION_GONE`, `START_FAILED`, `STDIN_WRITE_FAILED`, `INVALID_FRAME`, `ALREADY_CONNECTED`,
    `TAKEN_OVER`, `READ_ONLY`, `VIEWER_REQUIRES_RUNNING_SESSION`, `RUNTIME_ERROR`).

    Args:
        body (CreatePtySessionRequest | Unset): Request to create an interactive PTY or pipe shell
            session (optional body; empty treated as defaults)

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[CreatePtySessionResponse | ErrorResponse]
    """

    kwargs = _get_kwargs(
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: CreatePtySessionRequest | Unset = UNSET,
) -> CreatePtySessionResponse | ErrorResponse | None:
    r"""Create interactive PTY session

     Allocates a new interactive shell session record and returns its `session_id` (`201 Created`).
    The underlying shell process (`bash --noprofile --norc` when available, falling back to `sh`)
    starts lazily when the first read/write holder opens the WebSocket endpoint
    `GET /pty/{sessionId}/ws`. Supported on Unix/Linux/macOS only (`501 NOT_SUPPORTED` on Windows).

    ### WebSocket Streaming Endpoint (`GET /pty/{sessionId}/ws`)
    Upgrade to WebSocket using subprotocol `opensandbox-pty`. Browser clients that cannot attach
    the `X-EXECD-ACCESS-TOKEN` HTTP header may present the token as an additional subprotocol entry
    `base64url.bearer.execd.opensandbox.<token>` (strict unpadded base64url, RFC 4648 §5) alongside
    `opensandbox-pty`. When `X-EXECD-ACCESS-TOKEN` is present as an HTTP header, the header takes
    precedence.

    **Query parameters**:
    - `pty`: Set `pty=0` to launch plain stdin/stdout/stderr pipes instead of a PTY (default PTY mode
    sets `TERM=xterm-256color` when `TERM` is unset or empty).
    - `since`: Non-negative byte offset into the bounded replay buffer (`output_offset` from `GET
    /pty/{sessionId}`) to replay retained output on connect/reconnect.
    - `takeover`: Set `takeover=1` on a holder connection to evict the active holder with WebSocket
    close code `4001` (`TAKEN_OVER`) instead of failing pre-upgrade with HTTP `409 Conflict`
    (`ALREADY_CONNECTED`).
    - `mode`: Set `mode=viewer` to attach a concurrent read-only viewer (requires a running shell,
    otherwise HTTP `409 Conflict` `VIEWER_REQUIRES_RUNNING_SESSION`).

    **Binary WebSocket frames** (1-byte type prefix):
    - `0x00` + raw stdin bytes (client -> server, holder only)
    - `0x01` + raw stdout bytes (server -> client, holder)
    - `0x02` + raw stderr bytes (server -> client, holder in pipe mode `pty=0`)
    - `0x03` + 8-byte big-endian signed `int64` byte offset + raw replay bytes (server -> client,
    initial snapshot on holder and all replay/live chunks on viewers)

    **JSON text control frames**:
    - Client -> server: `{\"type\":\"resize\",\"cols\":120,\"rows\":40}`,
    `{\"type\":\"signal\",\"signal\":\"SIGINT\"}` (`SIGINT`, `SIGTERM`, `SIGKILL`, `SIGQUIT`, `SIGHUP`),
    `{\"type\":\"ping\"}`, and debug fallback `{\"type\":\"stdin\",\"data\":\"...\"}` (mutating frames
    on a viewer return `READ_ONLY` and close after 5 violations).
    - Server -> client: `{\"type\":\"connected\",\"session_id\":\"...\",\"mode\":\"pty\"|\"pipe\",\"role
    \":\"holder\"|\"viewer\"}`, `{\"type\":\"pong\",\"timestamp\":...}`,
    `{\"type\":\"exit\",\"exit_code\":0}`, and `{\"type\":\"error\",\"code\":\"...\",\"error\":\"...\"}`
    (`SESSION_GONE`, `START_FAILED`, `STDIN_WRITE_FAILED`, `INVALID_FRAME`, `ALREADY_CONNECTED`,
    `TAKEN_OVER`, `READ_ONLY`, `VIEWER_REQUIRES_RUNNING_SESSION`, `RUNTIME_ERROR`).

    Args:
        body (CreatePtySessionRequest | Unset): Request to create an interactive PTY or pipe shell
            session (optional body; empty treated as defaults)

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        CreatePtySessionResponse | ErrorResponse
    """

    return (
        await asyncio_detailed(
            client=client,
            body=body,
        )
    ).parsed
