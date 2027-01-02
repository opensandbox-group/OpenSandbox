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
"""Filesystem watch streams (``GET /files/watch``) for the async and sync adapters."""

from collections.abc import AsyncGenerator, AsyncIterator, Generator, Iterator

import httpx
from pydantic import ValidationError

from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    build_api_exception_from_httpx,
)
from opensandbox.adapters.sse import aiter_sse_events, iter_sse_events
from opensandbox.exceptions import (
    SandboxError,
    SandboxException,
    SandboxInternalException,
)
from opensandbox.models.filesystem import (
    AsyncFilesystemWatch,
    FilesystemEvent,
    FilesystemWatch,
)

WATCH_PATH = "/files/watch"
_FAILURE_MESSAGE = "Failed to watch files"


def watch_params(
    path: str, recursive: bool, events: list[str] | None
) -> dict[str, str]:
    params = {"path": path}
    if recursive:
        params["recursive"] = "true"
    if events:
        params["events"] = ",".join(events)
    return params


def _cut_off() -> SandboxInternalException:
    return SandboxInternalException(
        "Filesystem watch stream ended before execd ended it",
        error=SandboxError(SandboxError.FILESYSTEM_WATCH_INTERRUPTED),
    )


# Failures that mean the stream broke off after it started: the connection
# was lost, it went silent past the read timeout, or its last frame was cut
# short.
_BROKEN_STREAM = (httpx.TransportError, httpx.DecodingError, ValidationError)


class _WatchDecoder:
    """Decodes a watch's events and tells how its stream ended.

    execd ends a watch on its own only with an ``error`` event, or after the
    ``remove`` or ``rename`` of the watched directory. A stream that stops
    otherwise was cut off, and the directory may still be changing.
    """

    def __init__(self) -> None:
        self._root: str | None = None
        self._root_gone = False

    def decode(self, data: str) -> FilesystemEvent | None:
        """Return the event to deliver, or None for a ping."""
        event = FilesystemEvent.model_validate_json(data)
        if event.type == "ping":
            return None
        if event.type == "init":
            self._root = event.path
        elif (
            event.type in ("remove", "rename")
            and self._root is not None
            and event.path == self._root
        ):
            self._root_gone = True
        return event

    @staticmethod
    def raise_if_failed(event: FilesystemEvent) -> None:
        if event.type == "error":
            raise SandboxException(
                f"Filesystem watch ended: {event.error or 'no reason given'}",
                error=SandboxError(SandboxError.FILESYSTEM_WATCH_FAILED, event.error),
            )

    def raise_if_cut_off(self, cause: Exception | None = None) -> None:
        """Raise unless the watched directory went: after that the watch has
        ended, so a stream that breaks loses nothing."""
        if not self._root_gone:
            raise _cut_off() from cause


async def _aiter_watch(
    client: httpx.AsyncClient, url: str, params: dict[str, str]
) -> AsyncGenerator[FilesystemEvent, None]:
    decoder = _WatchDecoder()
    try:
        async with client.stream("GET", url, params=params) as response:
            if response.status_code != 200:
                await response.aread()
                raise build_api_exception_from_httpx(response, _FAILURE_MESSAGE)
            try:
                async for sse in aiter_sse_events(response):
                    event = decoder.decode(sse.data)
                    if event is None:
                        continue
                    yield event
                    decoder.raise_if_failed(event)
            except _BROKEN_STREAM as e:
                decoder.raise_if_cut_off(e)
        decoder.raise_if_cut_off()
    except SandboxException:
        raise
    except Exception as e:
        raise ExceptionConverter.to_sandbox_exception(e) from e


def _iter_watch(
    client: httpx.Client, url: str, params: dict[str, str]
) -> Generator[FilesystemEvent, None, None]:
    decoder = _WatchDecoder()
    try:
        with client.stream("GET", url, params=params) as response:
            if response.status_code != 200:
                response.read()
                raise build_api_exception_from_httpx(response, _FAILURE_MESSAGE)
            try:
                for sse in iter_sse_events(response):
                    event = decoder.decode(sse.data)
                    if event is None:
                        continue
                    yield event
                    decoder.raise_if_failed(event)
            except _BROKEN_STREAM as e:
                decoder.raise_if_cut_off(e)
        decoder.raise_if_cut_off()
    except SandboxException:
        raise
    except Exception as e:
        raise ExceptionConverter.to_sandbox_exception(e) from e


class _AsyncWatch:
    def __init__(self, events: AsyncGenerator[FilesystemEvent, None]) -> None:
        self._events = events

    def __aiter__(self) -> AsyncIterator[FilesystemEvent]:
        return self

    async def __anext__(self) -> FilesystemEvent:
        return await anext(self._events)

    async def aclose(self) -> None:
        await self._events.aclose()

    async def __aenter__(self) -> "_AsyncWatch":
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_value: BaseException | None,
        traceback: object | None,
    ) -> None:
        await self.aclose()


class _Watch:
    def __init__(self, events: Generator[FilesystemEvent, None, None]) -> None:
        self._events = events

    def __iter__(self) -> Iterator[FilesystemEvent]:
        return self

    def __next__(self) -> FilesystemEvent:
        return next(self._events)

    def close(self) -> None:
        self._events.close()

    def __enter__(self) -> "_Watch":
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc_value: BaseException | None,
        traceback: object | None,
    ) -> None:
        self.close()


def create_async_watch(
    client: httpx.AsyncClient, url: str, params: dict[str, str]
) -> AsyncFilesystemWatch:
    """Return a watch whose request starts with the first event read."""
    return _AsyncWatch(_aiter_watch(client, url, params))


def create_watch(
    client: httpx.Client, url: str, params: dict[str, str]
) -> FilesystemWatch:
    """Return a watch whose request starts with the first event read."""
    return _Watch(_iter_watch(client, url, params))
