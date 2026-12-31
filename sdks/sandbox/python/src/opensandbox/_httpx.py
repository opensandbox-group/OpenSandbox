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
"""httpx helpers shared by handwritten SDK adapters.

These helpers preserve user-provided event hooks while appending the SDK's
request hook that strips protected OpenSandbox headers from cross-origin
requests. The SDK hook must run last so user hooks cannot accidentally re-add
protected headers before httpx sends a redirected request.
"""

import logging
from collections.abc import Awaitable, Callable, Iterable, Mapping, Sequence
from typing import Protocol, TypedDict, TypeVar

import httpx

from opensandbox.exceptions import SandboxApiException

SyncEventHook = Callable[..., None]
AsyncEventHook = Callable[..., Awaitable[None]]
SyncEventHooks = Mapping[str, Sequence[SyncEventHook]]
AsyncEventHooks = Mapping[str, Sequence[AsyncEventHook]]

_HookT = TypeVar("_HookT")
_PROTECTED_HEADER_PREFIXES = ("OPEN-SANDBOX-", "OPENSANDBOX-")
# The execd access token is issued per sandbox by endpoint resolution and has
# no OpenSandbox prefix, so it must be matched by name.
_PROTECTED_HEADER_NAMES = frozenset({"X-EXECD-ACCESS-TOKEN"})

_DEFAULT_PORTS = {
    "http": 80,
    "https": 443,
}


class _SyncRedirectConfig(Protocol):
    follow_redirects: bool
    event_hooks: dict[str, list[SyncEventHook]]


class _AsyncRedirectConfig(Protocol):
    follow_redirects: bool
    event_hooks: dict[str, list[AsyncEventHook]]


class SyncRedirectClientOptions(TypedDict):
    """Redirect-related options accepted by ``httpx.Client``."""

    follow_redirects: bool
    event_hooks: dict[str, list[SyncEventHook]]


class AsyncRedirectClientOptions(TypedDict):
    """Redirect-related options accepted by ``httpx.AsyncClient``."""

    follow_redirects: bool
    event_hooks: dict[str, list[AsyncEventHook]]


def _origin(url: httpx.URL) -> tuple[str, str | None, int | None]:
    return (url.scheme, url.host, url.port or _DEFAULT_PORTS.get(url.scheme))


def _is_protected_header(name: str) -> bool:
    upper = name.upper()
    return (
        upper.startswith(_PROTECTED_HEADER_PREFIXES) or upper in _PROTECTED_HEADER_NAMES
    )


def _strip_protected_headers_for_cross_origin_request(
    request: httpx.Request,
    *,
    base_origin: tuple[str, str | None, int | None],
) -> None:
    if _origin(request.url) == base_origin:
        return
    protected_headers = [name for name in request.headers if _is_protected_header(name)]
    for name in protected_headers:
        del request.headers[name]


def _copy_event_hooks(
    event_hooks: Mapping[str, Sequence[_HookT]] | None,
) -> dict[str, list[_HookT]]:
    if event_hooks is None:
        return {}
    return {event: list(hooks) for event, hooks in event_hooks.items()}


_WRITE_REDIRECT = "opensandbox.write_redirect"


def _record_write_redirect(response: httpx.Response) -> None:
    # This relies on httpx running response hooks before _build_redirect_request
    # and propagating request.extensions to the next hop. Check the actual method
    # there, after caller hooks and only if httpx really follows the redirect.
    if response.has_redirect_location and response.request.method not in ("GET", "HEAD"):
        response.request.extensions[_WRITE_REDIRECT] = (
            response.status_code,
            response.request.method,
        )


def _reject_write_downgrade(request: httpx.Request) -> None:
    redirect = request.extensions.pop(_WRITE_REDIRECT, None)
    if redirect and request.method == "GET":
        status, method = redirect
        raise SandboxApiException(
            f"Refusing {status} redirect that would change {method} to GET.",
            status_code=status,
        )


def build_redirect_event_hooks(
    base_url: str,
    event_hooks: SyncEventHooks | None = None,
) -> dict[str, list[SyncEventHook]]:
    """Build sync hooks for SDK clients.

    Existing user hooks are copied and preserved. The SDK request hook is
    appended after user request hooks so protected OpenSandbox headers are
    removed from any request whose origin differs from ``base_url``.
    """
    base_origin = _origin(httpx.URL(base_url))

    def strip_protected_headers(request: httpx.Request) -> None:
        _reject_write_downgrade(request)
        _strip_protected_headers_for_cross_origin_request(
            request, base_origin=base_origin
        )

    hooks = _copy_event_hooks(event_hooks)
    hooks.setdefault("request", []).append(strip_protected_headers)
    hooks.setdefault("response", []).append(_record_write_redirect)
    return hooks


def build_async_redirect_event_hooks(
    base_url: str,
    event_hooks: AsyncEventHooks | None = None,
) -> dict[str, list[AsyncEventHook]]:
    """Build async hooks for SDK clients.

    Existing user hooks are copied and preserved. The SDK request hook is
    appended after user request hooks so protected OpenSandbox headers are
    removed from any request whose origin differs from ``base_url``.
    """
    base_origin = _origin(httpx.URL(base_url))

    async def strip_protected_headers(request: httpx.Request) -> None:
        _reject_write_downgrade(request)
        _strip_protected_headers_for_cross_origin_request(
            request, base_origin=base_origin
        )

    async def record_write_redirect(response: httpx.Response) -> None:
        _record_write_redirect(response)

    hooks = _copy_event_hooks(event_hooks)
    hooks.setdefault("request", []).append(strip_protected_headers)
    hooks.setdefault("response", []).append(record_write_redirect)
    return hooks


def build_redirect_client_options(
    config: _SyncRedirectConfig,
    base_url: str,
    *,
    additional_request_hooks: Sequence[SyncEventHook] = (),
) -> SyncRedirectClientOptions:
    """Build redirect options for a synchronous adapter client."""
    event_hooks = build_redirect_event_hooks(base_url, config.event_hooks)
    event_hooks.setdefault("request", [])[0:0] = additional_request_hooks
    return {
        "follow_redirects": config.follow_redirects,
        "event_hooks": event_hooks,
    }


def build_async_redirect_client_options(
    config: _AsyncRedirectConfig,
    base_url: str,
) -> AsyncRedirectClientOptions:
    """Build redirect options for an asynchronous adapter client."""
    return {
        "follow_redirects": config.follow_redirects,
        "event_hooks": build_async_redirect_event_hooks(base_url, config.event_hooks),
    }


class NonClosingAsyncTransport(httpx.AsyncBaseTransport):
    """Async transport proxy whose ``aclose()`` is a no-op so shared transports stay open."""

    def __init__(self, inner: httpx.AsyncBaseTransport) -> None:
        self._inner = inner

    @property
    def inner(self) -> httpx.AsyncBaseTransport:
        return self._inner

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        return await self._inner.handle_async_request(request)

    async def aclose(self) -> None:
        return None


class NonClosingSyncTransport(httpx.BaseTransport):
    """Sync transport proxy whose ``close()`` is a no-op so shared transports stay open."""

    def __init__(self, inner: httpx.BaseTransport) -> None:
        self._inner = inner

    @property
    def inner(self) -> httpx.BaseTransport:
        return self._inner

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        return self._inner.handle_request(request)

    def close(self) -> None:
        return None


def non_closing_async_transport(
    transport: httpx.AsyncBaseTransport | None,
) -> httpx.AsyncBaseTransport | None:
    """Wrap *transport* so ``AsyncClient.aclose()`` leaves it open (``None`` passes through)."""
    if transport is None or isinstance(transport, NonClosingAsyncTransport):
        return transport
    return NonClosingAsyncTransport(transport)


def non_closing_sync_transport(
    transport: httpx.BaseTransport | None,
) -> httpx.BaseTransport | None:
    """Wrap *transport* so ``Client.close()`` leaves it open (``None`` passes through)."""
    if transport is None or isinstance(transport, NonClosingSyncTransport):
        return transport
    return NonClosingSyncTransport(transport)


async def aclose_services(
    services: Iterable[object], *, log: logging.Logger, context: str
) -> None:
    """Best-effort close of async services exposing ``aclose()``."""
    for service in services:
        aclose = getattr(service, "aclose", None)
        if not callable(aclose):
            continue
        try:
            result = aclose()
            if isinstance(result, Awaitable):
                await result
        except Exception as e:
            log.warning(
                f"Error closing {type(service).__name__} for {context}: {e}",
                exc_info=True,
            )


def close_services(
    services: Iterable[object], *, log: logging.Logger, context: str
) -> None:
    """Best-effort close of sync services exposing ``close()``."""
    for service in services:
        close = getattr(service, "close", None)
        if not callable(close):
            continue
        try:
            close()
        except Exception as e:
            log.warning(
                f"Error closing {type(service).__name__} for {context}: {e}",
                exc_info=True,
            )
