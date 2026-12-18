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

"""Ensure HTTP responses have exactly one application-managed Date header."""

import asyncio
from email.utils import formatdate

from starlette.types import ASGIApp, Message, Receive, Scope, Send

DATE_HEADER = b"date"
RAW_RECEIVE_SCOPE_KEY = "opensandbox.raw_receive"


class DateHeaderMiddleware:
    """Add a current HTTP Date only when the application did not provide one."""

    def __init__(self, app: ASGIApp) -> None:
        self.app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return

        disconnected = False
        body_complete = False
        disconnect_waiter: asyncio.Future[Message] | None = None

        async def tracked_receive() -> Message:
            nonlocal disconnected, body_complete, disconnect_waiter
            if disconnected:
                return {"type": "http.disconnect"}
            if not body_complete:
                message = await receive()
                if message.get("type") == "http.disconnect":
                    disconnected = True
                    body_complete = True
                elif message.get("type") == "http.request" and not message.get("more_body", False):
                    body_complete = True
                return message
            if disconnect_waiter is None:
                disconnect_waiter = asyncio.ensure_future(receive())
            message = await asyncio.shield(disconnect_waiter)
            if message.get("type") == "http.disconnect":
                disconnected = True
            else:
                disconnect_waiter = None
            return message

        async def send_with_date(message: Message) -> None:
            if message["type"] == "http.response.start":
                headers = list(message.get("headers", []))
                if not any(name.lower() == DATE_HEADER for name, _ in headers):
                    headers.append((DATE_HEADER, formatdate(usegmt=True).encode("ascii")))
                    message = {**message, "headers": headers}
            await send(message)

        scope[RAW_RECEIVE_SCOPE_KEY] = tracked_receive
        try:
            await self.app(scope, tracked_receive, send_with_date)
        finally:
            if disconnect_waiter is not None:
                if not disconnect_waiter.done():
                    disconnect_waiter.cancel()
                await asyncio.gather(disconnect_waiter, return_exceptions=True)
