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

"""A second failure during download cleanup must not mask the read failure."""

import asyncio
from collections.abc import AsyncIterator, Iterator

import httpx
import pytest

from opensandbox.adapters.download_response import (
    iter_async_response_bytes,
    iter_response_bytes,
)
from opensandbox.exceptions import SandboxTimeoutException


class _BrokenDownload(httpx.SyncByteStream, httpx.AsyncByteStream):
    def __init__(self) -> None:
        self.reading = asyncio.Event()
        self.close_calls = 0

    def __iter__(self) -> Iterator[bytes]:
        yield b"a"
        raise httpx.ReadTimeout("read stalled")

    async def __aiter__(self) -> AsyncIterator[bytes]:
        yield b"a"
        self.reading.set()
        await asyncio.Event().wait()

    def close(self) -> None:
        self.close_calls += 1
        raise httpx.CloseError("close failed")

    async def aclose(self) -> None:
        self.close()


def test_close_error_preserves_download_timeout() -> None:
    source = _BrokenDownload()
    body = iter_response_bytes(httpx.Response(200, stream=source), chunk_size=1)
    assert next(body) == b"a"
    with pytest.raises(SandboxTimeoutException) as exc:
        next(body)
    assert isinstance(exc.value.__cause__, httpx.ReadTimeout)
    assert source.close_calls == 1


@pytest.mark.asyncio
async def test_close_error_preserves_download_cancellation() -> None:
    source = _BrokenDownload()
    body = iter_async_response_bytes(httpx.Response(200, stream=source), chunk_size=1)
    assert await anext(body) == b"a"
    pending = asyncio.create_task(anext(body))
    try:
        await asyncio.wait_for(source.reading.wait(), timeout=2)
    finally:
        pending.cancel()
        with pytest.raises(asyncio.CancelledError):
            await pending
    assert source.close_calls == 1
