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

"""HTTP client for the Sandswap gateway human API.

The server only drives SandFS lifecycle through this control-plane API; the
agent API that executes commands is spoken by the external sandswap-adapter.
"""

from __future__ import annotations

import logging
import os
from typing import Any, Iterator, Optional, Tuple

import httpx

logger = logging.getLogger(__name__)

_LIST_PAGE_SIZE = 1000


class SandswapApiError(Exception):
    """A Sandswap gateway failure carrying the public error contract."""

    def __init__(
        self,
        status_code: int,
        message: str,
        *,
        error_code: Optional[str] = None,
    ) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.message = message
        self.error_code = error_code


class SandswapNotFoundError(SandswapApiError):
    """The named SandFS does not exist (or belongs to another agent)."""

    def __init__(self, message: str = "Sandbox not found.") -> None:
        super().__init__(404, message, error_code="NOT_FOUND")


class SandswapGatewayClient:
    """Synchronous client for ``/human/sandfs*`` and health probes."""

    def __init__(
        self,
        base_url: str,
        *,
        token: Optional[str] = None,
        ca_cert_file: Optional[str] = None,
        timeout_seconds: float = 60.0,
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        headers = {"Accept": "application/json"}
        if token:
            headers["Authorization"] = f"Bearer {token}"
        self._client = httpx.Client(
            base_url=base_url.rstrip("/"),
            headers=headers,
            timeout=timeout_seconds,
            verify=ca_cert_file or True,
            transport=transport,
        )

    @classmethod
    def from_config(
        cls,
        config,
        *,
        transport: Optional[httpx.BaseTransport] = None,
    ) -> "SandswapGatewayClient":
        return cls(
            config.gateway_url,
            token=_read_token_file(config.human_api_token_file),
            ca_cert_file=config.ca_cert_file,
            timeout_seconds=config.create_timeout_seconds,
            transport=transport,
        )

    def _request(
        self,
        method: str,
        path: str,
        *,
        params: Optional[dict[str, Any]] = None,
        json: Optional[dict[str, Any]] = None,
        ok: Tuple[int, ...] = (200,),
    ) -> httpx.Response:
        try:
            response = self._client.request(method, path, params=params, json=json)
        except httpx.HTTPError as exc:
            raise SandswapApiError(
                503,
                f"Sandswap gateway is unreachable: {exc}",
                error_code="GATEWAY_UNREACHABLE",
            ) from exc
        if response.status_code not in ok:
            try:
                payload = response.json()
            except ValueError:
                payload = None
            message = _error_message(payload) or response.text.strip() or response.reason_phrase
            if response.status_code == 404:
                raise SandswapNotFoundError(message)
            raise SandswapApiError(
                response.status_code, message, error_code=_error_code(payload)
            )
        return response

    def check_ready(self) -> None:
        """Raise unless the gateway identity store is loaded (``GET /ready``)."""
        self._request("GET", "/ready")

    def create_sandfs(self, body: dict[str, Any]) -> dict[str, Any]:
        response = self._request("POST", "/human/sandfs", json=body, ok=(201,))
        return response.json()

    def get_sandfs(self, sandfs_id: str) -> dict[str, Any]:
        response = self._request("GET", f"/human/sandfs/{sandfs_id}")
        return response.json()

    def list_sandfs(
        self, *, limit: int = _LIST_PAGE_SIZE, cursor: Optional[str] = None
    ) -> tuple[list[dict[str, Any]], Optional[str]]:
        params: dict[str, Any] = {"limit": limit}
        if cursor:
            params["cursor"] = cursor
        response = self._request("GET", "/human/sandfs", params=params)
        payload = response.json()
        items = payload.get("items") if isinstance(payload, dict) else None
        next_cursor = payload.get("next_cursor") if isinstance(payload, dict) else None
        return (items or [], next_cursor if isinstance(next_cursor, str) and next_cursor else None)

    def iter_all_sandfs(self) -> Iterator[dict[str, Any]]:
        """Walk the cursor-paged fleet listing; records deleted mid-walk are skipped upstream."""
        cursor: Optional[str] = None
        while True:
            items, cursor = self.list_sandfs(cursor=cursor)
            yield from items
            if cursor is None:
                return

    def delete_sandfs(self, sandfs_id: str) -> None:
        self._request("DELETE", f"/human/sandfs/{sandfs_id}", ok=(204,))

    def close(self) -> None:
        self._client.close()


def _read_token_file(path: Optional[str]) -> Optional[str]:
    if not path:
        return None
    with open(os.path.expanduser(path), encoding="utf-8") as handle:
        return handle.read().strip()


def _error_code(payload: Any) -> Optional[str]:
    if isinstance(payload, dict):
        code = payload.get("error_code")
        if isinstance(code, str) and code:
            return code
    return None


def _error_message(payload: Any) -> str:
    if isinstance(payload, dict):
        error = payload.get("error")
        if isinstance(error, str) and error.strip():
            return error.strip()
    return ""
