# Copyright 2025 The OpenSandbox Authors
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

"""
HTTP and WebSocket proxy routes for reaching services inside sandboxes via the lifecycle API.

DEPRECATED — maintenance mode. The server-proxied data path couples data-plane
traffic to the control-plane server; it receives no new features and is maintained
for security fixes and bug fixes only. Deploy the ingress gateway and route
data-plane traffic through it instead.
"""

import asyncio
import hmac
import logging
from collections.abc import AsyncIterator, Mapping
from typing import Optional
from urllib.parse import quote, unquote, urlsplit

import anyio
import httpx
import websockets
from fastapi import APIRouter, Request, WebSocket, status
from fastapi.exceptions import HTTPException
from fastapi.responses import JSONResponse, Response, StreamingResponse
from starlette.types import Receive, Scope, Send
from starlette.websockets import WebSocketDisconnect
from websockets.asyncio.client import ClientConnection
from websockets.frames import EXTERNAL_CLOSE_CODES, CloseCode
from websockets.typing import Origin

from opensandbox_server.api import lifecycle
from opensandbox_server.config import get_config
from opensandbox_server.api.schema import Endpoint
from opensandbox_server.middleware.auth import SANDBOX_API_KEY_HEADER
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    OPEN_SANDBOX_EGRESS_AUTH_HEADER,
    OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER,
    OPEN_SANDBOX_INGRESS_HEADER,
    OPEN_SANDBOX_SECURE_ACCESS_HEADER,
    SandboxErrorCodes,
)
from opensandbox_server.tenants.configmap_provider import ConfigMapTenantProvider
from opensandbox_server.tenants.context import set_current_tenant
from opensandbox_server.tenants.file_provider import FileTenantProvider
from opensandbox_server.tenants.http_provider import HTTPTenantProvider
from opensandbox_server.tenants.provider import TenantProviderUnavailable

logger = logging.getLogger(__name__)

# RFC 2616 Section 13.5.1
HOP_BY_HOP_HEADERS = {
    "connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
}

# Uvicorn adds this to client-facing responses. Forwarding the backend value as
# well would produce a duplicate field on the wire.
SERVER_GENERATED_RESPONSE_HEADERS = {
    "server",
}

# OSEP-0009 per-request opt-out, mirroring ingress pkg/proxy/header.go.
# Exact sentinel only; unknown values are ignored (forward compatible).
ACCESS_RENEW_HEADER = "opensandbox-access-renew"  # "OpenSandbox-Access-Renew"
ACCESS_RENEW_SKIP_VALUE = "skip"

# OSEP-0024 activity-probe sentinel; the sweeper is the only issuer.
# Stripped on this hop so a proxy-path client cannot suppress recording at
# the ingress.
SKIP_ACTIVITY_HEADER = "opensandbox-skip-activity"  # "OpenSandbox-Skip-Activity"

# Legacy ingress routing header still accepted as a fallback by components/ingress.
DEPRECATED_SANDBOX_INGRESS_HEADER = "open-sandbox-ingress"

# Hop-control headers consumed by the proxy or ingress itself; never forwarded
# from caller requests. Endpoint resolution injects OpenSandbox-Ingress-To when
# routing through the ingress gateway.
PROXY_CONTROL_HEADERS = {
    ACCESS_RENEW_HEADER,
    SKIP_ACTIVITY_HEADER,
    OPEN_SANDBOX_INGRESS_HEADER.lower(),
    DEPRECATED_SANDBOX_INGRESS_HEADER,
}

SENSITIVE_HEADERS = {
    "authorization",
    "cookie",
    SANDBOX_API_KEY_HEADER.lower(),
    OPEN_SANDBOX_SECURE_ACCESS_HEADER.lower(),
}

FORWARDED_HEADERS = {
    "forwarded",
    "x-forwarded-for",
    "x-forwarded-host",
    "x-forwarded-port",
    "x-forwarded-proto",
    "x-real-ip",
}

# Handled by websockets on the outbound handshake; do not duplicate on additional_headers
WEBSOCKET_HANDSHAKE_HEADERS = {
    "origin",
    "sec-websocket-extensions",
    "sec-websocket-key",
    "sec-websocket-protocol",
    "sec-websocket-version",
}

router = APIRouter(tags=["Sandboxes"])

# RFC 9745 Section 2.1: the Deprecation field is a Structured Field Date
# (@<unix seconds>) recording when the deprecation took effect. The proxy data
# path was declared deprecated on 2026-11-02T00:00:00Z.
DEPRECATION_HEADER_VALUE = "@1793577600"

_deprecation_warned = False


def _warn_proxy_deprecated() -> None:
    """Log the maintenance-mode notice once per process."""
    global _deprecation_warned
    if not _deprecation_warned:
        _deprecation_warned = True
        logger.warning(
            "The sandbox server proxy (/sandboxes/{id}/proxy/{port}) is deprecated and in "
            "maintenance mode: no new features, security and bug fixes only. Route "
            "data-plane traffic through the ingress gateway instead."
        )


def _build_proxy_target_url(
    endpoint: Endpoint,
    full_path: str,
    query_string: str,
    *,
    websocket: bool = False,
) -> str:
    """Build the backend URL from an endpoint plus optional path/query suffix.

    ``full_path`` must already be percent-encoded. The raw query is appended as-is
    for both HTTP and WebSocket. Passing it to httpx via ``params=`` would
    re-serialize it: repeated keys get regrouped, valueless keys gain ``=``,
    non-UTF-8 escapes become U+FFFD and ``%20`` turns into ``+``.
    """
    scheme = "ws" if websocket else "http"
    base = endpoint.endpoint.rstrip("/")
    normalized_path = full_path.lstrip("/")
    url = f"{scheme}://{base}"
    if normalized_path:
        url = f"{url}/{normalized_path}"
    if query_string:
        url = f"{url}?{query_string}"
    # uvicorn can pass a literal '#' through; httpx drops the fragment and the
    # websockets client rejects it. A '#' in the path also drops the query.
    return url.partition("#")[0]


def _raw_path_suffix(scope: Scope, full_path: str) -> str:
    """Return the client's still-encoded form of the decoded ``full_path`` match.

    Starlette binds ``{full_path:path}`` from the decoded path, where ``%2F``,
    ``%3F``, ``%23`` and ``%25`` are indistinguishable from ``/ ? # %``. The
    raw tail after as many ``/`` as precede the match is used only if it decodes
    back to ``full_path``; an encoded ``/`` earlier in the path shifts it and
    falls back to re-encoding the decoded value.
    """
    path: str = scope["path"]
    depth = path[: len(path) - len(full_path)].count("/")
    raw_path: bytes = scope.get("raw_path") or b""
    raw_suffix = raw_path.decode("latin-1").split("/", depth)[-1]
    return raw_suffix if unquote(raw_suffix) == full_path else quote(full_path)


def _filter_proxy_headers(
    headers: Mapping[str, str],
    endpoint_headers: Optional[dict[str, str]] = None,
    *,
    extra_excluded: Optional[set[str]] = None,
    connection_header: Optional[str] = None,
    internal: bool = False,
    forward_secure_access: bool = False,
) -> dict[str, str]:
    """Drop transport/auth headers while preserving app-level headers.

    Endpoint-resolved headers are merged for routing, except secure-access
    credentials which callers must explicitly provide on server-proxy requests.

    When *internal* is True the call originates from a server-managed API route
    (e.g. ``/networkpolicy`` or ``/credential-vault``) rather than from the
    external ``/proxy/{port}`` path, so egress-auth credentials resolved from
    the endpoint are preserved. When *forward_secure_access* is also True
    (internal routes traversing the ingress gateway with ``resolve_internal``
    disabled), the endpoint-resolved secure-access token is forwarded so the
    gateway can authenticate the hop and strip it before reaching the workload.
    """
    excluded = (
        set(HOP_BY_HOP_HEADERS) | set(SENSITIVE_HEADERS) | set(FORWARDED_HEADERS) | PROXY_CONTROL_HEADERS
    )
    if internal:
        excluded.add(OPEN_SANDBOX_EGRESS_AUTH_HEADER.lower())
    if extra_excluded:
        excluded.update(extra_excluded)
    if connection_header:
        excluded.update(
            h.strip().lower() for h in connection_header.split(",") if h.strip()
        )

    forwarded: dict[str, str] = {}
    for key, value in headers.items():
        key_lower = key.lower()
        if key_lower != "host" and key_lower not in excluded:
            forwarded[key] = value

    if endpoint_headers:
        endpoint_header_excluded = {
            OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER.lower(),
        } | FORWARDED_HEADERS
        if not (internal and forward_secure_access):
            endpoint_header_excluded.add(OPEN_SANDBOX_SECURE_ACCESS_HEADER.lower())
        if not internal:
            endpoint_header_excluded.add(OPEN_SANDBOX_EGRESS_AUTH_HEADER.lower())
        injected = {
            key: value
            for key, value in endpoint_headers.items()
            if key.lower() not in endpoint_header_excluded
        }
        if injected:
            # Strip case-insensitive matches before merging so ASGI-lowercased
            # caller headers cannot precede or duplicate endpoint headers on the wire.
            injected_lower = {key.lower() for key in injected}
            forwarded = {
                k: v
                for k, v in forwarded.items()
                if k.lower() not in injected_lower
            }
            forwarded.update(injected)
    return forwarded


def _set_forwarded_headers(
    headers: dict[str, str], request: Request | WebSocket
) -> None:
    """Rebuild proxy headers from the connection observed by this server."""
    scheme = request.url.scheme.lower()
    if scheme == "ws":
        scheme = "http"
    elif scheme == "wss":
        scheme = "https"
    headers["X-Forwarded-Proto"] = scheme

    inbound_host = request.headers.get("host", "")
    if inbound_host:
        headers["X-Forwarded-Host"] = inbound_host
    if request.client:
        headers["X-Forwarded-For"] = request.client.host


def _request_has_body(request: Request) -> bool:
    """Whether the client request carries a body to forward.

    Any method may carry one; its framing headers (RFC 9112, section 6) say
    whether it does. Content-Length is forwarded as is, so a declared body
    must be streamed with it.
    """
    return (
        request.method in ("POST", "PUT", "PATCH", "DELETE")
        or "content-length" in request.headers
        or "transfer-encoding" in request.headers
    )


def _rewrite_proxy_location(
    location: str,
    request: Request,
    sandbox_id: str,
    port: int,
) -> str:
    """Keep root-relative redirects inside the current sandbox proxy route."""
    if not location.startswith("/") or location.startswith("//"):
        return location

    proxy_suffix = f"/sandboxes/{sandbox_id}/proxy/{port}"
    eip = (lifecycle.get_config().server.eip or "").strip().rstrip("/")
    if eip:
        external_url = eip if "://" in eip else f"//{eip}"
        external_prefix = urlsplit(external_url).path.rstrip("/")
        return f"{external_prefix}{proxy_suffix}{location}"

    proxy_start = request.url.path.find(proxy_suffix)
    if proxy_start < 0:
        return location
    proxy_path = request.url.path[: proxy_start + len(proxy_suffix)]
    return f"{proxy_path}{location}"


def _schedule_proxy_renew(request: Request | WebSocket, sandbox_id: str) -> None:
    if request.headers.get(ACCESS_RENEW_HEADER, "") == ACCESS_RENEW_SKIP_VALUE:
        return
    proxy_renew = getattr(request.app.state, "proxy_renew_coordinator", None)
    if proxy_renew is not None:
        proxy_renew.schedule(sandbox_id)


async def _authenticate_websocket_tenant(websocket: WebSocket) -> bool:
    """Authenticate WebSocket connections in multi-tenant mode.

    BaseHTTPMiddleware only intercepts HTTP requests, so WebSocket
    connections must be authenticated here to establish tenant context.
    Returns True if the request is authorized (or single-tenant mode).
    """
    provider = getattr(websocket.app.state, "tenant_provider", None)
    if provider is None:
        return True

    api_key = websocket.headers.get(SANDBOX_API_KEY_HEADER)
    if not api_key:
        await _fail_client_websocket(
            websocket, status.WS_1008_POLICY_VIOLATION, "missing API key"
        )
        return False

    try:
        if isinstance(provider, (FileTenantProvider, ConfigMapTenantProvider)):
            tenant = provider.lookup(api_key)
        elif isinstance(provider, HTTPTenantProvider):
            hit, cached_tenant = provider.lookup_cached(api_key)
            tenant = cached_tenant if hit else await asyncio.to_thread(provider.lookup, api_key)
        else:
            tenant = await asyncio.to_thread(provider.lookup, api_key)
    except TenantProviderUnavailable:
        await _fail_client_websocket(
            websocket, status.WS_1011_INTERNAL_ERROR, "tenant provider unavailable"
        )
        return False

    if tenant is None:
        await _fail_client_websocket(
            websocket, status.WS_1008_POLICY_VIOLATION, "invalid API key"
        )
        return False

    set_current_tenant(tenant)
    return True


async def _close_backend_response(resp: httpx.Response) -> None:
    """Return a streamed backend response to httpx's pool, even during cancellation."""
    with anyio.CancelScope(shield=True):
        await resp.aclose()


async def _stream_backend_response(resp: httpx.Response) -> AsyncIterator[bytes]:
    """Yield raw backend chunks so content-encoding still matches the body bytes."""
    async for chunk in resp.aiter_raw():
        yield chunk


class _ProxyStreamingResponse(StreamingResponse):
    """Streaming response that owns and always releases its httpx response."""

    def __init__(
        self,
        resp: httpx.Response,
        *,
        status_code: int,
        raw_headers: list[tuple[bytes, bytes]],
    ) -> None:
        self._backend_response = resp
        super().__init__(
            content=_stream_backend_response(resp),
            status_code=status_code,
        )
        # A mapping would collapse repeated fields such as Set-Cookie.
        self.raw_headers = raw_headers

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        try:
            await super().__call__(scope, receive, send)
        finally:
            # The body iterator may never start if the downstream disconnects
            # while Starlette sends response headers. Keep ownership here so
            # that connection is still returned to the shared httpx pool.
            await _close_backend_response(self._backend_response)


def _verify_secure_access(endpoint: Endpoint, caller_headers: Mapping[str, str]) -> None:
    """Enforce OpenSandbox-Secure-Access validation on server-proxy requests.

    When endpoint resolution returns a secure-access token, the caller must
    supply the same header value.  Raises 401 for missing or mismatched tokens.
    Uses constant-time comparison to avoid timing side-channels.
    """
    if not endpoint.headers:
        return
    expected_token = endpoint.headers.get(OPEN_SANDBOX_SECURE_ACCESS_HEADER)
    if not expected_token:
        return
    caller_token = None
    for key, value in caller_headers.items():
        if key.lower() == OPEN_SANDBOX_SECURE_ACCESS_HEADER.lower():
            caller_token = value
            break
    if not caller_token or not hmac.compare_digest(
        caller_token.encode(), expected_token.encode()
    ):
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail={
                "code": "MISSING_OR_INVALID_SECURE_ACCESS",
                "message": (
                    "This sandbox requires the "
                    f"{OPEN_SANDBOX_SECURE_ACCESS_HEADER} header for access."
                ),
            },
        )


def _reject_proxy_if_execd_auth_enabled(port: int) -> None:
    """Reject external server-proxy requests to execd when execd.auth_signing_key_file is enabled."""
    if port != DEFAULT_EXECD_PORT:
        return
    cfg = get_config()
    execd_cfg = getattr(cfg, "execd", None)
    if execd_cfg and getattr(execd_cfg, "auth_signing_key_file", None):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "use_server_proxy is not supported for execd endpoints when "
                    "execd.auth_signing_key_file is enabled."
                ),
            },
        )


_MAX_INTERNAL_ERROR_BODY_BYTES = 65536


def _internal_proxy_error_code(status_code: int) -> str:
    if status_code == status.HTTP_400_BAD_REQUEST:
        return SandboxErrorCodes.INVALID_PARAMETER
    if status_code == status.HTTP_401_UNAUTHORIZED:
        return "UNAUTHORIZED"
    if status_code == status.HTTP_403_FORBIDDEN:
        return "FORBIDDEN"
    if status_code == status.HTTP_404_NOT_FOUND:
        return "NOT_FOUND"
    if status_code == status.HTTP_409_CONFLICT:
        return "CONFLICT"
    if status_code == status.HTTP_412_PRECONDITION_FAILED:
        return "PRECONDITION_FAILED"
    if status_code >= status.HTTP_500_INTERNAL_SERVER_ERROR:
        return SandboxErrorCodes.INTERNAL_ERROR
    return SandboxErrorCodes.UNKNOWN_ERROR


async def _read_bounded_error_message(resp: httpx.Response) -> str:
    chunks: list[bytes] = []
    remaining = _MAX_INTERNAL_ERROR_BODY_BYTES
    async for chunk in resp.aiter_bytes():
        if remaining <= 0:
            break
        piece = chunk[:remaining]
        chunks.append(piece)
        remaining -= len(piece)
    return b"".join(chunks).decode("utf-8", errors="replace").strip()


async def _proxy_http_request(
    request: Request,
    sandbox_id: str,
    port: int,
    full_path: str,
    *,
    internal: bool = False,
) -> Response:
    resolve_internal = get_config().proxy.resolve_internal
    if not internal:
        _reject_proxy_if_execd_auth_enabled(port)
        # Only the external /proxy/{port} path is deprecated; internal callers
        # such as network-policy and credential-vault routes are supported
        # control-plane operations and must not consume the one-time warning.
        _warn_proxy_deprecated()
    # get_endpoint does blocking Docker/Kubernetes I/O; keep it off the event loop.
    endpoint = await asyncio.to_thread(
        lifecycle.sandbox_service.get_endpoint,
        sandbox_id,
        port,
        resolve_internal=resolve_internal,
        use_proxy_host=not resolve_internal,
    )
    if not internal:
        _verify_secure_access(endpoint, request.headers)
        _schedule_proxy_renew(request, sandbox_id)
    query_string = request.scope.get("query_string", b"").decode()
    target_url = _build_proxy_target_url(endpoint, full_path, query_string, websocket=False)
    client: httpx.AsyncClient = request.app.state.http_client

    try:
        upgrade_header = request.headers.get("Upgrade", "")
        if upgrade_header.lower() == "websocket":
            raise HTTPException(
                status_code=400,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "Websocket upgrade is not supported yet",
                },
            )

        headers = _filter_proxy_headers(
            request.headers,
            endpoint.headers,
            connection_header=request.headers.get("connection"),
            internal=internal,
            forward_secure_access=internal and not resolve_internal,
        )
        # Forwarded headers are stripped above and rebuilt from the connection
        # observed by this trusted proxy, so clients cannot spoof transport state.
        _set_forwarded_headers(headers, request)

        req = client.build_request(
            method=request.method,
            url=target_url,
            headers=headers,
            content=request.stream() if _request_has_body(request) else None,
        )

        resp = await client.send(req, stream=True)

        try:
            hop_by_hop = set(HOP_BY_HOP_HEADERS)
            connection_header = resp.headers.get("connection")
            if connection_header:
                hop_by_hop.update(
                    header.strip().lower()
                    for header in connection_header.split(",")
                    if header.strip()
                )
            response_header_exclusions = hop_by_hop | SERVER_GENERATED_RESPONSE_HEADERS
            if (
                internal
                and resp.status_code >= 400
                and resp.status_code != status.HTTP_501_NOT_IMPLEMENTED
                and "application/json" not in (resp.headers.get("content-type") or "").lower()
            ):
                # Control-plane routes (/networkpolicy, /credential-vault) specify
                # JSON ErrorResponse for non-2xx statuses (except 501 dropEstablished,
                # which the OpenAPI contract declares as text/plain), while the Go
                # egress sidecar emits text/plain via http.Error().
                raw_message = await _read_bounded_error_message(resp)
                status_code = resp.status_code
                json_excluded = response_header_exclusions | {
                    "content-type",
                    "content-length",
                    "content-encoding",
                }
                forwarded_headers = {
                    key.decode("latin-1"): value.decode("latin-1")
                    for key, value in resp.headers.raw
                    if key.decode("latin-1").lower() not in json_excluded
                }
                await _close_backend_response(resp)
                return JSONResponse(
                    status_code=status_code,
                    content={
                        "code": _internal_proxy_error_code(status_code),
                        "message": raw_message or f"Sidecar returned HTTP {status_code}.",
                    },
                    headers=forwarded_headers,
                )

            response_headers = [
                (
                    key.lower(),
                    _rewrite_proxy_location(
                        value.decode("latin-1"), request, sandbox_id, port
                    ).encode("latin-1")
                    if (not internal and key.lower() == b"location")
                    else value,
                )
                for key, value in resp.headers.raw
                if key.decode("latin-1").lower() not in response_header_exclusions
            ]
            if not internal:
                response_headers.append(
                    (b"deprecation", DEPRECATION_HEADER_VALUE.encode())
                )

            return _ProxyStreamingResponse(
                resp,
                status_code=resp.status_code,
                raw_headers=response_headers,
            )
        except BaseException:
            # Until ownership passes to _ProxyStreamingResponse, any failure
            # after client.send() must release the acquired pool connection.
            await _close_backend_response(resp)
            raise
    except (httpx.ConnectError, httpx.ConnectTimeout) as e:
        raise HTTPException(
            status_code=502,
            detail={
                "code": "BACKEND_CONNECTION_FAILED",
                "message": f"Could not connect to the backend sandbox {endpoint.endpoint}: {e}",
            },
        ) from e
    except httpx.PoolTimeout as e:
        # Every connection of the shared client is busy (for example held by
        # long-lived streamed responses): the server, not the sandbox, is out
        # of capacity.
        raise HTTPException(
            status_code=503,
            detail={
                "code": "PROXY_POOL_EXHAUSTED",
                "message": f"No proxy connection to the backend sandbox {endpoint.endpoint} became free in time: {e}",
            },
        ) from e
    except (httpx.ReadTimeout, httpx.WriteTimeout) as e:
        raise HTTPException(
            status_code=504,
            detail={
                "code": "BACKEND_TIMEOUT",
                "message": f"The backend sandbox {endpoint.endpoint} did not respond in time: {e}",
            },
        ) from e
    except (httpx.ReadError, httpx.WriteError, httpx.RemoteProtocolError) as e:
        raise HTTPException(
            status_code=502,
            detail={
                "code": "BACKEND_RESPONSE_FAILED",
                "message": f"The backend sandbox {endpoint.endpoint} dropped the connection or sent an invalid response: {e}",
            },
        ) from e
    except HTTPException:
        raise
    except Exception as e:
        logger.exception(f"Unexpected proxy error for sandbox={sandbox_id} port={port}: {e}")
        raise HTTPException(
            status_code=500,
            detail={
                "code": SandboxErrorCodes.INTERNAL_ERROR,
                "message": "An internal error occurred in the proxy.",
            },
        ) from e


def _truncate_ws_close_reason(reason: str) -> str:
    """RFC 6455 §5.5 caps close frame payload at 125 bytes (2-byte code + 123 UTF-8 bytes)."""
    encoded = reason.encode("utf-8")
    if len(encoded) <= 123:
        return reason
    return encoded[:123].decode("utf-8", errors="ignore")


async def _fail_client_websocket(websocket: WebSocket, code: int, reason: str = "") -> None:
    """
    Accept then close so the client receives a WebSocket close frame (not only HTTP failure).

    Per ASGI/Starlette, closing before accept yields handshake-level errors instead of
    a proper close code on the WebSocket connection.
    """
    try:
        await websocket.accept()
    except RuntimeError:
        pass
    try:
        await websocket.close(code=code, reason=_truncate_ws_close_reason(reason))
    except RuntimeError:
        pass


def _client_websocket_close_code(code: int | None) -> int:
    """Map non-transmittable close codes to a legal client close code."""
    if code is None:
        return status.WS_1000_NORMAL_CLOSURE
    if code in EXTERNAL_CLOSE_CODES or 3000 <= code < 5000:
        return code
    return status.WS_1011_INTERNAL_ERROR


def _backend_websocket_close_code(code: int | None) -> int:
    """Map non-transmittable disconnect codes to a legal backend close code.

    ASGI reports ``1005`` when the client closed without a status code and
    ``1006`` when the connection dropped without a Close frame. RFC 6455 7.4.1
    reserves both for local use, so relaying either to the backend is rejected
    when the Close frame is serialized.
    """
    if code is None:
        return status.WS_1000_NORMAL_CLOSURE
    if code in EXTERNAL_CLOSE_CODES or 3000 <= code < 5000:
        return code
    if code == CloseCode.NO_STATUS_RCVD:
        # The client did send a Close frame, it just carried no status code.
        return status.WS_1000_NORMAL_CLOSURE
    return status.WS_1001_GOING_AWAY


async def _relay_client_messages(
    websocket: WebSocket,
    backend: ClientConnection,
    cancel_scope: anyio.CancelScope,
) -> None:
    try:
        while True:
            message = await websocket.receive()
            if message["type"] == "websocket.receive":
                if message.get("text") is not None:
                    await backend.send(message["text"])
                elif message.get("bytes") is not None:
                    await backend.send(message["bytes"])
            elif message["type"] == "websocket.disconnect":
                await backend.close(
                    code=_backend_websocket_close_code(message.get("code")),
                    reason=message.get("reason") or "",
                )
                return
    except WebSocketDisconnect as exc:
        await backend.close(
            code=_backend_websocket_close_code(exc.code),
            reason=getattr(exc, "reason", "") or "",
        )
    finally:
        cancel_scope.cancel()


async def _relay_backend_messages(
    websocket: WebSocket,
    backend: ClientConnection,
    cancel_scope: anyio.CancelScope,
) -> None:
    try:
        while True:
            payload = await backend.recv()
            if isinstance(payload, bytes):
                await websocket.send_bytes(payload)
            else:
                await websocket.send_text(payload)
    except websockets.ConnectionClosed as exc:
        rcvd = exc.rcvd
        close_code = rcvd.code if rcvd is not None else CloseCode.ABNORMAL_CLOSURE
        close_reason = (rcvd.reason or "") if rcvd is not None else ""
        try:
            await websocket.close(
                code=_client_websocket_close_code(close_code),
                reason=_truncate_ws_close_reason(close_reason),
            )
        except RuntimeError:
            pass
    finally:
        cancel_scope.cancel()


async def _proxy_websocket_request(
    websocket: WebSocket,
    sandbox_id: str,
    port: int,
    full_path: str,
) -> None:
    if not await _authenticate_websocket_tenant(websocket):
        return

    _warn_proxy_deprecated()

    try:
        _reject_proxy_if_execd_auth_enabled(port)
        resolve_internal = get_config().proxy.resolve_internal
        endpoint = await asyncio.to_thread(
            lifecycle.sandbox_service.get_endpoint,
            sandbox_id,
            port,
            resolve_internal=resolve_internal,
            use_proxy_host=not resolve_internal,
        )
    except HTTPException as exc:
        logger.warning(
            f"Rejecting websocket proxy request for sandbox={sandbox_id} "
            f"port={port}: {exc.detail}"
        )
        if isinstance(exc.detail, dict):
            reason_msg = str(exc.detail.get("message") or exc.detail.get("code") or "")
        else:
            reason_msg = str(exc.detail) if exc.detail else ""
        await _fail_client_websocket(
            websocket,
            status.WS_1011_INTERNAL_ERROR,
            reason_msg,
        )
        return

    try:
        _verify_secure_access(endpoint, dict(websocket.headers))
    except HTTPException:
        await _fail_client_websocket(
            websocket,
            status.WS_1008_POLICY_VIOLATION,
            "Missing or invalid secure-access token",
        )
        return

    _schedule_proxy_renew(websocket, sandbox_id)
    query_string = websocket.scope.get("query_string", b"").decode()
    target_url = _build_proxy_target_url(
        endpoint,
        full_path,
        query_string,
        websocket=True,
    )
    headers = _filter_proxy_headers(
        dict(websocket.headers),
        endpoint.headers,
        extra_excluded=WEBSOCKET_HANDSHAKE_HEADERS,
        connection_header=websocket.headers.get("connection"),
    )
    _set_forwarded_headers(headers, websocket)
    subprotocols = list(websocket.scope.get("subprotocols", []))
    raw_origin = websocket.headers.get("origin")
    origin: Origin | None = Origin(raw_origin) if raw_origin else None

    try:
        # Do not inherit websockets' default max_size (1 MiB); proxy should not cap payloads.
        async with websockets.connect(
            target_url,
            additional_headers=headers or None,
            subprotocols=subprotocols or None,
            origin=origin,
            max_size=None,
        ) as backend:
            await websocket.accept(subprotocol=backend.subprotocol)
            async with anyio.create_task_group() as task_group:
                task_group.start_soon(
                    _relay_client_messages,
                    websocket,
                    backend,
                    task_group.cancel_scope,
                )
                task_group.start_soon(
                    _relay_backend_messages,
                    websocket,
                    backend,
                    task_group.cancel_scope,
                )
    except websockets.InvalidStatus as exc:
        logger.warning(
            f"Backend websocket handshake failed for sandbox={sandbox_id} "
            f"port={port}: {exc}"
        )
        await _fail_client_websocket(websocket, status.WS_1008_POLICY_VIOLATION, "")
    except (OSError, asyncio.TimeoutError) as exc:
        logger.warning(
            f"Could not connect websocket proxy for sandbox={sandbox_id} "
            f"port={port}: {exc}"
        )
        await _fail_client_websocket(websocket, status.WS_1011_INTERNAL_ERROR, "")
    except Exception:
        logger.exception(
            f"Unexpected websocket proxy failure for sandbox={sandbox_id} port={port}"
        )
        await _fail_client_websocket(websocket, status.WS_1011_INTERNAL_ERROR, "")


async def proxy_sandbox_endpoint_root(
    request: Request,
    sandbox_id: str,
    port: int,
):
    """Proxy HTTP requests targeting the backend root path."""
    return await _proxy_http_request(request, sandbox_id, port, "")


async def proxy_sandbox_endpoint_request(
    request: Request,
    sandbox_id: str,
    port: int,
    full_path: str,
):
    """Proxy HTTP requests to sandbox-backed services."""
    return await _proxy_http_request(
        request, sandbox_id, port, _raw_path_suffix(request.scope, full_path)
    )


_PROXY_HTTP_METHODS = ("GET", "POST", "PUT", "DELETE", "PATCH")
_PROXY_OPENAPI_EXTRA = {
    "responses": {
        "200": {
            "description": "Response from the sandbox service; body and media type are backend-defined.",
            "content": {"*/*": {}},
        },
        "default": {
            "description": (
                "Response from the sandbox service with a backend-defined status, body, "
                "and media type. Server-generated errors may also be returned."
            ),
            "content": {"*/*": {}},
        },
    }
}

# Keep the multi-method route first for runtime dispatch so 405 responses retain
# the complete Allow header. The method-specific routes provide unique OpenAPI IDs.
# Response metadata is merged via openapi_extra. main.py drops FastAPI's
# automatic 422 from these operations: "default" already covers server errors.
router.add_api_route(
    "/sandboxes/{sandbox_id}/proxy/{port}",
    proxy_sandbox_endpoint_root,
    methods=list(_PROXY_HTTP_METHODS),
    include_in_schema=False,
)

for _method in _PROXY_HTTP_METHODS:
    router.add_api_route(
        "/sandboxes/{sandbox_id}/proxy/{port}",
        proxy_sandbox_endpoint_root,
        methods=[_method],
        response_class=StreamingResponse,
        openapi_extra=_PROXY_OPENAPI_EXTRA,
        deprecated=True,
    )

router.add_api_route(
    "/sandboxes/{sandbox_id}/proxy/{port}/{full_path:path}",
    proxy_sandbox_endpoint_request,
    methods=list(_PROXY_HTTP_METHODS),
    include_in_schema=False,
)

for _method in _PROXY_HTTP_METHODS:
    router.add_api_route(
        "/sandboxes/{sandbox_id}/proxy/{port}/{full_path:path}",
        proxy_sandbox_endpoint_request,
        methods=[_method],
        response_class=StreamingResponse,
        openapi_extra=_PROXY_OPENAPI_EXTRA,
        deprecated=True,
    )


@router.websocket("/sandboxes/{sandbox_id}/proxy/{port}")
async def proxy_sandbox_endpoint_root_websocket(
    websocket: WebSocket,
    sandbox_id: str,
    port: int,
):
    """Proxy WebSocket connections targeting the backend root path."""
    await _proxy_websocket_request(websocket, sandbox_id, port, "")


@router.websocket("/sandboxes/{sandbox_id}/proxy/{port}/{full_path:path}")
async def proxy_sandbox_endpoint_request_websocket(
    websocket: WebSocket,
    sandbox_id: str,
    port: int,
    full_path: str,
):
    """Proxy WebSocket connections to sandbox-backed services."""
    await _proxy_websocket_request(
        websocket, sandbox_id, port, _raw_path_suffix(websocket.scope, full_path)
    )
