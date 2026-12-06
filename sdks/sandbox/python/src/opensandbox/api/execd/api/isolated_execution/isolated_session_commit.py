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
from ...models.isolated_commit_request import IsolatedCommitRequest
from ...models.isolated_commit_response import IsolatedCommitResponse
from ...types import UNSET, Response, Unset


def _get_kwargs(
    session_id: UUID,
    *,
    body: IsolatedCommitRequest | Unset = UNSET,
) -> dict[str, Any]:
    headers: dict[str, Any] = {}

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/v1/isolated/session/{session_id}/commit".format(
            session_id=quote(str(session_id), safe=""),
        ),
    }

    if not isinstance(body, Unset):
        _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs


def _parse_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> ErrorResponse | IsolatedCommitResponse | None:
    if response.status_code == 200:
        response_200 = IsolatedCommitResponse.from_dict(response.json())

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


def _build_response(
    *, client: AuthenticatedClient | Client, response: httpx.Response
) -> Response[ErrorResponse | IsolatedCommitResponse]:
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
    body: IsolatedCommitRequest | Unset = UNSET,
) -> Response[ErrorResponse | IsolatedCommitResponse]:
    """Commit persisted overlay upper changes into lower mounts

     Merges changes from the session's persisted overlay upper
    directories back into their lower workspace mounts in shallow-to-deep
    mount order (for example `/` before `/workspace`), applying both kernel
    overlayfs (`0/0` char-device whiteouts and `overlay.opaque` xattrs) and
    userspace files-API (`.wh.*`) deletion semantics without following
    symlinks in upper or lower layers. Internal execd staging and
    background-run control files are excluded.

    All target overlays, upper entries, and nested submount ancestry are
    pre-validated before any lower write begins, and each individual regular
    file or symlink is installed via a sibling staged temp entry plus atomic
    `renameat` (never leaving a half-written file). Whole-tree and
    multi-overlay merges are not transactional across entries: if a
    mid-merge filesystem error (such as `ENOSPC` or an I/O failure)
    interrupts the commit, earlier entries/overlays remain applied in the
    lower mount(s) while all upper directories stay intact (`upper_reset`
    never runs on error) so the caller can remediate the error and retry
    `commit` idempotently.

    When `reset_upper_after` is `true`, committed upper and work
    directories are cleared only after all selected overlays finish merging,
    and an active session's bubblewrap shell is restarted cleanly over a
    fresh overlay mount on top of the newly committed lower directory
    (in-memory shell variables reset while the `session_id` remains active).

    Args:
        session_id (UUID):
        body (IsolatedCommitRequest | Unset): Options for committing persisted overlay upper
            directories into their lower mounts

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | IsolatedCommitResponse]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        body=body,
    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)


def sync(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedCommitRequest | Unset = UNSET,
) -> ErrorResponse | IsolatedCommitResponse | None:
    """Commit persisted overlay upper changes into lower mounts

     Merges changes from the session's persisted overlay upper
    directories back into their lower workspace mounts in shallow-to-deep
    mount order (for example `/` before `/workspace`), applying both kernel
    overlayfs (`0/0` char-device whiteouts and `overlay.opaque` xattrs) and
    userspace files-API (`.wh.*`) deletion semantics without following
    symlinks in upper or lower layers. Internal execd staging and
    background-run control files are excluded.

    All target overlays, upper entries, and nested submount ancestry are
    pre-validated before any lower write begins, and each individual regular
    file or symlink is installed via a sibling staged temp entry plus atomic
    `renameat` (never leaving a half-written file). Whole-tree and
    multi-overlay merges are not transactional across entries: if a
    mid-merge filesystem error (such as `ENOSPC` or an I/O failure)
    interrupts the commit, earlier entries/overlays remain applied in the
    lower mount(s) while all upper directories stay intact (`upper_reset`
    never runs on error) so the caller can remediate the error and retry
    `commit` idempotently.

    When `reset_upper_after` is `true`, committed upper and work
    directories are cleared only after all selected overlays finish merging,
    and an active session's bubblewrap shell is restarted cleanly over a
    fresh overlay mount on top of the newly committed lower directory
    (in-memory shell variables reset while the `session_id` remains active).

    Args:
        session_id (UUID):
        body (IsolatedCommitRequest | Unset): Options for committing persisted overlay upper
            directories into their lower mounts

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | IsolatedCommitResponse
    """

    return sync_detailed(
        session_id=session_id,
        client=client,
        body=body,
    ).parsed


async def asyncio_detailed(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedCommitRequest | Unset = UNSET,
) -> Response[ErrorResponse | IsolatedCommitResponse]:
    """Commit persisted overlay upper changes into lower mounts

     Merges changes from the session's persisted overlay upper
    directories back into their lower workspace mounts in shallow-to-deep
    mount order (for example `/` before `/workspace`), applying both kernel
    overlayfs (`0/0` char-device whiteouts and `overlay.opaque` xattrs) and
    userspace files-API (`.wh.*`) deletion semantics without following
    symlinks in upper or lower layers. Internal execd staging and
    background-run control files are excluded.

    All target overlays, upper entries, and nested submount ancestry are
    pre-validated before any lower write begins, and each individual regular
    file or symlink is installed via a sibling staged temp entry plus atomic
    `renameat` (never leaving a half-written file). Whole-tree and
    multi-overlay merges are not transactional across entries: if a
    mid-merge filesystem error (such as `ENOSPC` or an I/O failure)
    interrupts the commit, earlier entries/overlays remain applied in the
    lower mount(s) while all upper directories stay intact (`upper_reset`
    never runs on error) so the caller can remediate the error and retry
    `commit` idempotently.

    When `reset_upper_after` is `true`, committed upper and work
    directories are cleared only after all selected overlays finish merging,
    and an active session's bubblewrap shell is restarted cleanly over a
    fresh overlay mount on top of the newly committed lower directory
    (in-memory shell variables reset while the `session_id` remains active).

    Args:
        session_id (UUID):
        body (IsolatedCommitRequest | Unset): Options for committing persisted overlay upper
            directories into their lower mounts

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ErrorResponse | IsolatedCommitResponse]
    """

    kwargs = _get_kwargs(
        session_id=session_id,
        body=body,
    )

    response = await client.get_async_httpx_client().request(**kwargs)

    return _build_response(client=client, response=response)


async def asyncio(
    session_id: UUID,
    *,
    client: AuthenticatedClient | Client,
    body: IsolatedCommitRequest | Unset = UNSET,
) -> ErrorResponse | IsolatedCommitResponse | None:
    """Commit persisted overlay upper changes into lower mounts

     Merges changes from the session's persisted overlay upper
    directories back into their lower workspace mounts in shallow-to-deep
    mount order (for example `/` before `/workspace`), applying both kernel
    overlayfs (`0/0` char-device whiteouts and `overlay.opaque` xattrs) and
    userspace files-API (`.wh.*`) deletion semantics without following
    symlinks in upper or lower layers. Internal execd staging and
    background-run control files are excluded.

    All target overlays, upper entries, and nested submount ancestry are
    pre-validated before any lower write begins, and each individual regular
    file or symlink is installed via a sibling staged temp entry plus atomic
    `renameat` (never leaving a half-written file). Whole-tree and
    multi-overlay merges are not transactional across entries: if a
    mid-merge filesystem error (such as `ENOSPC` or an I/O failure)
    interrupts the commit, earlier entries/overlays remain applied in the
    lower mount(s) while all upper directories stay intact (`upper_reset`
    never runs on error) so the caller can remediate the error and retry
    `commit` idempotently.

    When `reset_upper_after` is `true`, committed upper and work
    directories are cleared only after all selected overlays finish merging,
    and an active session's bubblewrap shell is restarted cleanly over a
    fresh overlay mount on top of the newly committed lower directory
    (in-memory shell variables reset while the `session_id` remains active).

    Args:
        session_id (UUID):
        body (IsolatedCommitRequest | Unset): Options for committing persisted overlay upper
            directories into their lower mounts

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ErrorResponse | IsolatedCommitResponse
    """

    return (
        await asyncio_detailed(
            session_id=session_id,
            client=client,
            body=body,
        )
    ).parsed
