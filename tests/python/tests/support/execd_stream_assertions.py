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

"""Shared WebSocket PTY and /metrics/watch SSE assertions for E2E suites."""

from __future__ import annotations

import asyncio
import base64
import json
import os
import ssl
import time
from urllib.parse import urlsplit

import httpx
import pytest


def endpoint_http_url(endpoint, path: str, *, protocol: str = "http") -> str:
    base = endpoint.endpoint.rstrip("/")
    if not base.startswith(("http://", "https://")):
        base = f"{protocol}://{base}"
    return f"{base}{path}"


def endpoint_ws_url(endpoint, path: str, *, protocol: str = "http") -> str:
    http_url = endpoint_http_url(endpoint, path, protocol=protocol)
    if http_url.startswith("https://"):
        return "wss://" + http_url[len("https://") :]
    return "ws://" + http_url[len("http://") :]


def _ws_mask_frame(opcode: int, payload: bytes) -> bytes:
    mask_key = os.urandom(4)
    length = len(payload)
    header = bytearray([0x80 | (opcode & 0x0F)])
    if length < 126:
        header.append(0x80 | length)
    elif length < 65536:
        header.append(0x80 | 126)
        header.extend(length.to_bytes(2, "big"))
    else:
        header.append(0x80 | 127)
        header.extend(length.to_bytes(8, "big"))
    header.extend(mask_key)
    masked = bytes(b ^ mask_key[i % 4] for i, b in enumerate(payload))
    return bytes(header) + masked


async def _ws_read_frame(reader: asyncio.StreamReader) -> tuple[int, bytes]:
    head = await reader.readexactly(2)
    opcode = head[0] & 0x0F
    masked = (head[1] & 0x80) != 0
    length = head[1] & 0x7F
    if length == 126:
        length = int.from_bytes(await reader.readexactly(2), "big")
    elif length == 127:
        length = int.from_bytes(await reader.readexactly(8), "big")
    mask_key = await reader.readexactly(4) if masked else b""
    payload = await reader.readexactly(length) if length else b""
    if masked:
        payload = bytes(b ^ mask_key[i % 4] for i, b in enumerate(payload))
    return opcode, payload


def _resolve_wss_ssl_context(
    ssl_context: ssl.SSLContext | bool | None,
) -> ssl.SSLContext:
    if isinstance(ssl_context, ssl.SSLContext):
        return ssl_context
    ctx = ssl.create_default_context()
    if ssl_context is False:
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
    return ctx


async def pty_websocket_roundtrip_async(
    ws_url: str,
    headers: dict[str, str],
    marker: str,
    *,
    ssl_context: ssl.SSLContext | bool | None = None,
) -> str:
    parsed = urlsplit(ws_url)
    is_wss = parsed.scheme == "wss"
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or (443 if is_wss else 80)
    tls_ctx = _resolve_wss_ssl_context(ssl_context) if is_wss else None
    base_target = parsed.path or "/"
    if parsed.query:
        base_target = f"{base_target}?{parsed.query}"

    last_err: Exception | None = None
    for attempt in range(4):
        target = base_target
        if attempt > 0:
            sep = "&" if "?" in target else "?"
            target = f"{target}{sep}takeover=1"
        try:
            reader, writer = await asyncio.wait_for(
                asyncio.open_connection(
                    host,
                    port,
                    ssl=tls_ctx,
                    server_hostname=host if is_wss else None,
                ),
                timeout=20.0,
            )
        except (TimeoutError, OSError, ssl.SSLError) as exc:
            last_err = exc
            if attempt < 3:
                await asyncio.sleep(1.0)
                continue
            raise
        try:
            ws_key = base64.b64encode(os.urandom(16)).decode("ascii")
            req_headers = {
                "Host": parsed.netloc,
                "Upgrade": "websocket",
                "Connection": "Upgrade",
                "Sec-WebSocket-Key": ws_key,
                "Sec-WebSocket-Version": "13",
            }
            for k, v in headers.items():
                if k.lower() not in {"host", "upgrade", "connection"}:
                    req_headers[k] = v

            lines = [f"GET {target} HTTP/1.1"] + [
                f"{k}: {v}" for k, v in req_headers.items()
            ]
            writer.write(("\r\n".join(lines) + "\r\n\r\n").encode())
            await writer.drain()

            raw_status = await asyncio.wait_for(reader.readline(), timeout=20.0)
            if not raw_status:
                raise EOFError(
                    "Peer closed connection before WebSocket 101 status line"
                )
            status_line = raw_status.decode("latin-1")
            if any(code in status_line for code in (" 502 ", " 503 ", " 504 ")):
                raise OSError(
                    f"Transient gateway error on WebSocket upgrade: {status_line!r}"
                )
            assert " 101 " in status_line, (
                f"Expected WebSocket 101 upgrade, got {status_line!r}"
            )
            while True:
                hdr_line = await asyncio.wait_for(
                    reader.readline(), timeout=20.0
                )
                if not hdr_line:
                    raise EOFError(
                        "Peer closed connection before end of WebSocket upgrade headers"
                    )
                if hdr_line in (b"\r\n", b"\n"):
                    break

            resize_payload = json.dumps(
                {"type": "resize", "cols": 100, "rows": 30}
            ).encode()
            writer.write(_ws_mask_frame(0x1, resize_payload))
            stdin_payload = b"\x00" + f"echo {marker}\n".encode()
            writer.write(_ws_mask_frame(0x2, stdin_payload))
            await writer.drain()

            collected: list[str] = []
            deadline = time.monotonic() + 20.0
            while time.monotonic() < deadline:
                opcode, payload = await asyncio.wait_for(
                    _ws_read_frame(reader),
                    timeout=max(0.5, deadline - time.monotonic()),
                )
                if opcode == 0x9:
                    writer.write(_ws_mask_frame(0xA, payload))
                    await writer.drain()
                    continue
                if opcode == 0x8:
                    raise EOFError(
                        f"WebSocket closed before observing PTY marker {marker!r}; "
                        f"collected={''.join(collected)!r}"
                    )
                if opcode == 0x2 and payload:
                    if payload[0] in (0x01, 0x02):
                        collected.append(
                            payload[1:].decode("utf-8", errors="replace")
                        )
                    elif payload[0] == 0x03 and len(payload) >= 9:
                        collected.append(
                            payload[9:].decode("utf-8", errors="replace")
                        )
                    joined = "".join(collected)
                    if marker in joined:
                        writer.write(_ws_mask_frame(0x8, b""))
                        await writer.drain()
                        return joined
            raise TimeoutError(
                f"Did not observe PTY stdout marker {marker!r}; "
                f"collected={''.join(collected)!r}"
            )
        except (TimeoutError, OSError, EOFError, ssl.SSLError) as exc:
            last_err = exc
            if attempt < 3:
                await asyncio.sleep(1.0)
                continue
            raise
        finally:
            writer.close()
            try:
                await writer.wait_closed()
            except Exception:
                pass
    raise AssertionError(f"PTY WebSocket failed after retries: {last_err}")


async def assert_pty_session_roundtrip_async(
    execd_ep,
    headers: dict[str, str],
    *,
    marker: str,
    protocol: str = "http",
    verify_unauthenticated_rejected: bool = True,
    ssl_context: ssl.SSLContext | bool | None = None,
) -> None:
    http_verify: ssl.SSLContext | bool = (
        True if ssl_context is None else ssl_context
    )
    if verify_unauthenticated_rejected:
        unauth_headers = {
            k: v
            for k, v in headers.items()
            if k.lower()
            not in {"x-execd-access-token", "opensandbox-secure-access"}
        }
        async with httpx.AsyncClient(
            timeout=15.0, trust_env=False, verify=http_verify
        ) as unauth_client:
            unauth_resp = await unauth_client.post(
                endpoint_http_url(execd_ep, "/pty", protocol=protocol),
                headers=unauth_headers,
                json={"cwd": "/tmp"},
            )
            assert unauth_resp.status_code in (401, 403), unauth_resp.text

    async with httpx.AsyncClient(
        headers=headers, timeout=20.0, trust_env=False, verify=http_verify
    ) as client:
        create_resp = await client.post(
            endpoint_http_url(execd_ep, "/pty", protocol=protocol),
            json={"cwd": "/tmp"},
        )
        assert create_resp.status_code in (200, 201), create_resp.text
        session_id = create_resp.json()["session_id"]
        assert session_id

        try:
            # execd starts the PTY shell lazily on the first WebSocket attach,
            # so running is False right after POST /pty and True after attach.
            status_before = await client.get(
                endpoint_http_url(
                    execd_ep, f"/pty/{session_id}", protocol=protocol
                )
            )
            assert status_before.status_code == 200, status_before.text
            assert status_before.json()["session_id"] == session_id
            assert status_before.json()["running"] is False

            ws_url = endpoint_ws_url(
                execd_ep,
                f"/pty/{session_id}/ws?since=0",
                protocol=protocol,
            )
            output = await pty_websocket_roundtrip_async(
                ws_url,
                headers,
                marker,
                ssl_context=ssl_context,
            )
            assert marker in output

            status_after = await client.get(
                endpoint_http_url(
                    execd_ep, f"/pty/{session_id}", protocol=protocol
                )
            )
            assert status_after.status_code == 200, status_after.text
            assert status_after.json()["running"] is True
            assert int(status_after.json()["output_offset"]) > 0
        finally:
            del_resp = await client.delete(
                endpoint_http_url(
                    execd_ep, f"/pty/{session_id}", protocol=protocol
                )
            )
            assert del_resp.status_code in (200, 204, 404), del_resp.text

        gone_resp = await client.get(
            endpoint_http_url(
                execd_ep, f"/pty/{session_id}", protocol=protocol
            )
        )
        assert gone_resp.status_code == 404, gone_resp.text


async def assert_metrics_watch_sse_async(
    execd_ep,
    headers: dict[str, str],
    *,
    protocol: str = "http",
    min_samples: int = 2,
) -> list[dict[str, object]]:
    samples: list[dict[str, object]] = []
    async with httpx.AsyncClient(
        headers={**headers, "Connection": "close"},
        timeout=35.0,
        trust_env=False,
    ) as sse_client:
        async with sse_client.stream(
            "GET",
            endpoint_http_url(execd_ep, "/metrics/watch", protocol=protocol),
            headers={"Accept": "text/event-stream"},
        ) as stream:
            assert stream.status_code == 200
            async for line in stream.aiter_lines():
                text = line.strip()
                if not text:
                    continue
                payload_text = (
                    text[len("data:") :].strip()
                    if text.startswith("data:")
                    else text
                )
                if not payload_text.startswith("{"):
                    continue
                sample = json.loads(payload_text)
                if "error" in sample and sample["error"]:
                    pytest.fail(f"/metrics/watch emitted error event: {sample}")
                assert float(sample["cpu_count"]) > 0
                assert float(sample["mem_total_mib"]) > 0
                assert int(sample["timestamp"]) > 0
                samples.append(sample)
                if len(samples) >= min_samples:
                    break
    assert len(samples) >= min_samples
    for prev, curr in zip(samples, samples[1:], strict=False):
        assert int(curr["timestamp"]) >= int(prev["timestamp"])
    return samples
