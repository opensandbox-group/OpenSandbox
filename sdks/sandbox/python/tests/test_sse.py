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
from __future__ import annotations

import gzip
from codecs import BOM_UTF8
from collections.abc import AsyncIterator, Iterator
from time import process_time

import httpx
import pytest

from opensandbox.adapters.sse import (
    _LegacyJsonSseNormalizer,
    aiter_sse_events,
    iter_sse_events,
)

_UNICODE_SEPARATORS = "before\u0085middle\u2028middle\u2029after"


class _OneByteStream(httpx.SyncByteStream):
    def __init__(self, content: bytes) -> None:
        self._content = content

    def __iter__(self) -> Iterator[bytes]:
        for byte in self._content:
            yield bytes([byte])


class _AsyncOneByteStream(httpx.AsyncByteStream):
    def __init__(self, content: bytes) -> None:
        self._content = content

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for byte in self._content:
            yield bytes([byte])


def _response(stream: httpx.SyncByteStream | httpx.AsyncByteStream) -> httpx.Response:
    return httpx.Response(
        200,
        headers={"Content-Type": "text/event-stream"},
        request=httpx.Request("GET", "http://localhost/events"),
        stream=stream,
    )


def test_iter_sse_events_uses_standard_parser() -> None:
    content = (
        f"event: stdout\r\ndata: {_UNICODE_SEPARATORS}\r\ndata: second line\r\n\r\n"
    ).encode()

    events = list(iter_sse_events(_response(_OneByteStream(content))))

    assert len(events) == 1
    assert events[0].event == "stdout"
    assert events[0].data == f"{_UNICODE_SEPARATORS}\nsecond line"


def test_iter_sse_events_does_not_decode_compressed_content_twice() -> None:
    content = f'data: {{"text":"{_UNICODE_SEPARATORS}"}}\n\n'.encode()
    response = httpx.Response(
        200,
        headers={
            "Content-Type": "text/event-stream",
            "Content-Encoding": "gzip",
            "Content-Length": str(len(gzip.compress(content))),
        },
        request=httpx.Request("GET", "http://localhost/events"),
        stream=_OneByteStream(gzip.compress(content)),
    )

    events = list(iter_sse_events(response))

    assert [event.data for event in events] == [f'{{"text":"{_UNICODE_SEPARATORS}"}}']


@pytest.mark.asyncio
async def test_aiter_sse_events_decodes_compressed_legacy_frames_once() -> None:
    frames = ['{"type":"stdout","text":"hello"}', '{"type":"execution_complete"}']
    compressed = gzip.compress(("\n\n".join(frames) + "\n\n").encode())
    response = _response(_AsyncOneByteStream(compressed))
    response.headers["Content-Encoding"] = "gzip"
    response.headers["Content-Length"] = str(len(compressed))

    assert [event.data async for event in aiter_sse_events(response)] == frames


@pytest.mark.parametrize("separator", [b"\n\n", b"\r\n\r\n", b"\r\n\n", b"\n\r\n"])
def test_iter_sse_events_keeps_legacy_frame_boundaries(separator: bytes) -> None:
    frames = [b'{"type":"stdout","text":"hello"}', b'{"type":"execution_complete"}']
    response = _response(_OneByteStream(separator.join(frames) + separator))
    assert [event.data.encode() for event in iter_sse_events(response)] == frames


@pytest.mark.parametrize("separator", ["\n\n", "\r\n\r\n", "\r\n\n", "\n\r\n"])
@pytest.mark.asyncio
async def test_aiter_sse_events_accepts_legacy_bare_json(separator: str) -> None:
    content = (
        f'{{"type":"stdout","text":"{_UNICODE_SEPARATORS}"}}\n\n'
        '{"type":"execution_complete"}\n\n'
    ).replace("\n\n", separator).encode()

    events = [
        event
        async for event in aiter_sse_events(_response(_AsyncOneByteStream(content)))
    ]

    assert [event.data for event in events] == [
        f'{{"type":"stdout","text":"{_UNICODE_SEPARATORS}"}}',
        '{"type":"execution_complete"}',
    ]


def _bom_content(legacy: bool) -> tuple[bytes, list[str]]:
    values = ['{"text":"first\ufeffkeep"}', '{"text":"second"}']
    prefix = "" if legacy else "data: "
    return BOM_UTF8 + "".join(
        f"{prefix}{value}\n\n" for value in values
    ).encode(), values


@pytest.mark.parametrize("legacy", [False, True])
@pytest.mark.parametrize("split", [False, True])
def test_iter_sse_events_accepts_initial_bom(legacy: bool, split: bool) -> None:
    content, expected = _bom_content(legacy)
    stream = _OneByteStream(content) if split else httpx.ByteStream(content)

    assert [event.data for event in iter_sse_events(_response(stream))] == expected


@pytest.mark.parametrize("legacy", [False, True])
@pytest.mark.parametrize("split", [False, True])
@pytest.mark.asyncio
async def test_aiter_sse_events_accepts_initial_bom(legacy: bool, split: bool) -> None:
    content, expected = _bom_content(legacy)
    stream = _AsyncOneByteStream(content) if split else httpx.ByteStream(content)

    assert [
        event.data async for event in aiter_sse_events(_response(stream))
    ] == expected


def test_iter_sse_events_accepts_bom_without_events() -> None:
    assert list(iter_sse_events(_response(_OneByteStream(BOM_UTF8)))) == []


@pytest.mark.asyncio
async def test_aiter_sse_events_accepts_bom_without_events() -> None:
    assert [
        event
        async for event in aiter_sse_events(_response(_AsyncOneByteStream(BOM_UTF8)))
    ] == []


def test_iter_sse_events_removes_only_one_initial_bom() -> None:
    content = BOM_UTF8 + BOM_UTF8 + b"data: first\n\ndata: second\n\n"

    assert [
        event.data for event in iter_sse_events(_response(_OneByteStream(content)))
    ] == ["second"]


@pytest.mark.parametrize("legacy", [True, False], ids=["legacy-frame", "leading-whitespace"])
def test_normalizer_buffering_scales_linearly(legacy: bool) -> None:
    """An eightfold input increase must not cause quadratic CPU growth."""
    piece = (b"x" if legacy else b" ") * 1024

    def measure(chunks: int) -> float:
        normalizer = _LegacyJsonSseNormalizer()
        prefix = b'{"text":"' if legacy else b""
        assert normalizer.decode(prefix) == []
        start = process_time()
        for _ in range(chunks):
            assert normalizer.decode(piece) == []
        elapsed = process_time() - start
        # Also check that incremental scanning preserves all buffered bytes.
        suffix = b'"}\n\n' if legacy else b'{"text":"done"}\n\n'
        expected_body = (prefix + piece * chunks + suffix) if legacy else suffix
        assert normalizer.decode(suffix) == [b"data: " + expected_body]
        assert normalizer.flush() == []
        return elapsed

    small = measure(1024)
    large = measure(8192)

    # Linear work grows 8x; quadratic rescanning grows about 64x. Allow ample
    # CPU variation and fixed overhead without using a machine-specific deadline.
    assert large <= small * 24 + 0.1, (
        "normalization must scale linearly with buffered bytes"
    )


@pytest.mark.parametrize("chunk_size", [1, 2, 7, 32, 1024])
@pytest.mark.parametrize("first_separator", [b"\n\n", b"\r\n\r\n"])
@pytest.mark.parametrize("second_separator", [b"\n\n", b"\r\n\r\n"])
def test_normalizer_preserves_frames_across_compaction(
    chunk_size: int, first_separator: bytes, second_separator: bytes
) -> None:
    frames = [b'{"text":"first"}', b'{"text":"second"}', b'{"text":"tail"}']
    # Include an empty frame and leave the last event unterminated for flush().
    content = frames[0] + first_separator * 2 + frames[1] + second_separator + frames[2]
    normalizer = _LegacyJsonSseNormalizer()
    output = []
    for offset in range(0, len(content), chunk_size):
        output.extend(normalizer.decode(content[offset : offset + chunk_size]))
    output.extend(normalizer.flush())

    assert output == [
        b"data: " + frame + b"\n\n" for frame in [frames[0], b"", *frames[1:]]
    ]
    assert normalizer.flush() == []
    assert normalizer.decode(b"{}\n\n") == [b"data: {}\n\n"]


@pytest.mark.parametrize("legacy", [False, True])
def test_normalizer_detects_format_after_chunked_whitespace(legacy: bool) -> None:
    normalizer = _LegacyJsonSseNormalizer()
    whitespace = b" \t\r\n\v\f"
    for byte in whitespace:
        assert normalizer.decode(bytes([byte])) == []

    event = b'{}\n\n' if legacy else b'data: hello\n\n'
    expected = [b"data: " + event] if legacy else [whitespace + event]
    assert normalizer.decode(event) == expected
    assert normalizer.flush() == []


def test_iter_sse_events_parses_legacy_json_with_leading_newlines() -> None:
    response = httpx.Response(
        200,
        headers={"Content-Type": "text/event-stream"},
        content=b'\r\n\n{"type":"init","text":"id-1"}\n\n',
        request=httpx.Request("POST", "http://localhost/command"),
    )
    events = list(iter_sse_events(response))
    assert [e.data for e in events] == ['{"type":"init","text":"id-1"}']
