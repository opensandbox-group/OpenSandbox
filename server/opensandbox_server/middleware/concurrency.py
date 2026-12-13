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

"""HTTP admission control for the lifecycle server."""

from starlette.responses import PlainTextResponse
from starlette.types import ASGIApp, Receive, Scope, Send


class ConcurrencyLimitMiddleware:
    """Shed excess HTTP requests without queuing them behind long-lived streams."""

    def __init__(self, app: ASGIApp, limit: int) -> None:
        self.app = app
        self.limit = limit
        self.active = 0

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] == "http":
            if scope["method"] == "GET" and scope["path"] in ("/health", "/version"):
                await self.app(scope, receive, send)
                return
            if self.active >= self.limit:
                headers = {"Connection": "close"} if scope.get("http_version") in ("1.0", "1.1") else {}
                response = PlainTextResponse(
                    "Service Unavailable", status_code=503, headers=headers
                )
                await response(scope, receive, send)
                return
        elif scope["type"] != "websocket":
            await self.app(scope, receive, send)
            return

        # Like Uvicorn, count open WebSockets but allow their upgrades. Each
        # worker runs one event loop, with no await between checking and incrementing.
        self.active += 1
        try:
            await self.app(scope, receive, send)
        finally:
            self.active -= 1
