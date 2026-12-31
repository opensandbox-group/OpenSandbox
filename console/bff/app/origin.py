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

from __future__ import annotations

from urllib.parse import urlsplit

from starlette.datastructures import Headers
from starlette.responses import JSONResponse
from starlette.types import ASGIApp, Receive, Scope, Send
from starlette.websockets import WebSocketClose

from app.config import get_settings

_SAFE_METHODS = frozenset({"GET", "HEAD", "OPTIONS"})


def origin_allowed(origin: str, host: str | None, allowed_origins: list[str]) -> bool:
    if origin in allowed_origins:
        return True
    # The shipped web image proxies /api on the console's own origin, where CORS is
    # never exercised, so accept an Origin that names the Host this request was sent
    # to. The port must match too: sandboxes can be served from other ports of the
    # same host.
    parts = urlsplit(origin)
    return bool(host) and parts.scheme in ("http", "https") and parts.netloc.lower() == host.lower()


class OriginCheckMiddleware:
    """Reject WebSocket handshakes and state-changing requests sent from another origin.

    The session cookie is SameSite=Lax, so a page on another origin of the same site
    (a sibling subdomain or port) still gets it attached to WebSocket handshakes and
    POSTs. CORSMiddleware stops neither: it does not see WebSocket scopes, and a
    simple POST runs before the browser checks the response. Requests without an
    Origin header do not come from a cross-origin page and pass.
    """

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        checked = scope["type"] == "websocket" or (
            scope["type"] == "http" and scope["method"] not in _SAFE_METHODS
        )
        if checked:
            headers = Headers(scope=scope)
            origin = headers.get("origin")
            if origin is not None and not origin_allowed(
                origin, headers.get("host"), get_settings().cors_origins_list
            ):
                if scope["type"] == "websocket":
                    # Closing before accept makes the server refuse the handshake with 403.
                    await WebSocketClose(code=1008)(scope, receive, send)
                else:
                    await JSONResponse(
                        status_code=403,
                        content={
                            "detail": {
                                "code": "ORIGIN_NOT_ALLOWED",
                                "message": "Request origin is not allowed",
                            }
                        },
                    )(scope, receive, send)
                return
        await self.app(scope, receive, send)
