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

import asyncio
import gc
import importlib.util
import json
import os
import sys
import tempfile
import time
import types
import unittest
import warnings
from collections.abc import Callable
from contextlib import suppress
from pathlib import Path
from typing import Any
from unittest import mock

from test_mitmscripts_system import _Flow, _Headers, _Log, _Response, _vault_payload


def _load_async_system_module() -> Any:
    """Load system.py keeping requestheaders as a native async coroutine."""
    mitmproxy = types.ModuleType("mitmproxy")
    mitmproxy.ctx = types.SimpleNamespace(
        log=_Log(), options=types.SimpleNamespace(ignore_hosts=[], ssl_insecure=False)
    )

    def _make_response(
        status: int, body: bytes = b"", headers: dict[str, str] | None = None
    ) -> _Response:
        resp = _Response()
        resp.status_code = status
        resp.body = body.decode("utf-8") if isinstance(body, bytes) else body
        if headers:
            resp.headers = _Headers(headers)
        return resp

    mitmproxy.http = types.SimpleNamespace(
        HTTPFlow=object, Response=types.SimpleNamespace(make=_make_response)
    )
    mitmproxy_tls = types.ModuleType("mitmproxy.tls")
    mitmproxy_tls.ClientHelloData = object

    path = Path(__file__).parents[1] / "mitmscripts" / "system.py"
    spec = importlib.util.spec_from_file_location(
        "opensandbox_egress_system_async_test", path
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    with mock.patch.dict(
        sys.modules, {"mitmproxy": mitmproxy, "mitmproxy.tls": mitmproxy_tls}
    ):
        spec.loader.exec_module(module)
    return module


def _make_flow(client_ip: str = "10.0.0.5", streamed: bool = False) -> _Flow:
    flow = _Flow()
    flow.response = None
    flow.request.stream = streamed
    if not streamed:
        flow.request.headers["Content-Length"] = "0"
    flow.client_conn = types.SimpleNamespace(
        peername=(client_ip, 45000), sni="code.example.com"
    )
    return flow


class _AsyncVaultHTTPServer:
    """In-loop asyncio HTTP/1.1 Unix domain server for deterministic IPC tests."""

    def __init__(
        self,
        socket_path: str,
        handler: Callable[
            [str, dict[str, str]],
            asyncio.Future[tuple[int, dict[str, str], bytes, bool]] | Any,
        ],
    ) -> None:
        self.socket_path = socket_path
        self._handler = handler
        self.accept_count = 0
        self.request_log: list[tuple[str, dict[str, str]]] = []
        self._server: asyncio.AbstractServer | None = None
        self._writers: set[asyncio.StreamWriter] = set()

    async def start(self) -> None:
        self._server = await asyncio.start_unix_server(
            self._serve_conn, path=self.socket_path, backlog=128
        )

    async def close_idle_clients(self) -> None:
        for writer in list(self._writers):
            writer.close()
            with suppress(Exception):
                await writer.wait_closed()
        self._writers.clear()

    async def stop(self) -> None:
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()
            self._server = None
        await self.close_idle_clients()

    async def _serve_conn(
        self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter
    ) -> None:
        self.accept_count += 1
        self._writers.add(writer)
        try:
            while True:
                req_line = await reader.readline()
                if not req_line:
                    return
                parts = req_line.decode("iso-8859-1").strip().split()
                target = parts[1] if len(parts) >= 2 else "/"
                headers: dict[str, str] = {}
                while True:
                    hline = await reader.readline()
                    if hline in (b"\r\n", b"\n", b""):
                        break
                    k, _, v = hline.decode("iso-8859-1").partition(":")
                    headers[k.strip().lower()] = v.strip()
                self.request_log.append((target, headers))
                status, resp_headers, body, close_after = await self._handler(
                    target, headers
                )
                if status == -1:
                    # Raw wire bytes mode (for malformed/chunked tests)
                    writer.write(body)
                    await writer.drain()
                    if close_after:
                        return
                    continue
                lines = [f"HTTP/1.1 {status} Test"]
                for hk, hv in resp_headers.items():
                    lines.append(f"{hk}: {hv}")
                if status not in (204, 304) and "content-length" not in {
                    k.lower() for k in resp_headers
                }:
                    lines.append(f"Content-Length: {len(body)}")
                if close_after:
                    lines.append("Connection: close")
                lines.append("")
                lines.append("")
                writer.write("\r\n".join(lines).encode("iso-8859-1") + body)
                await writer.drain()
                if close_after:
                    return
        except (OSError, asyncio.CancelledError):
            pass
        finally:
            self._writers.discard(writer)
            writer.close()
            with suppress(Exception):
                await writer.wait_closed()


class AsyncVaultIPCTest(unittest.TestCase):
    def setUp(self) -> None:
        self._old_sock = os.environ.get("OPENSANDBOX_CREDENTIAL_PROXY_SOCKET")
        self._old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")

    def tearDown(self) -> None:
        if self._old_sock is None:
            os.environ.pop("OPENSANDBOX_CREDENTIAL_PROXY_SOCKET", None)
        else:
            os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = self._old_sock
        if self._old_profile is None:
            os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
        else:
            os.environ["OPENSANDBOX_EGRESS_PROFILE"] = self._old_profile

    def test_slow_vault_ipc_does_not_stall_event_loop_heartbeats(self) -> None:
        """8 concurrent 100ms vault lookups complete in parallel with < 5ms tick lag."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                addon = _load_async_system_module()

                async def slow_handler(
                    _target: str, headers: dict[str, str]
                ) -> tuple[int, dict[str, str], bytes, bool]:
                    await asyncio.sleep(0.10)
                    if headers.get("if-none-match") == '"v1"':
                        return 304, {"ETag": '"v1"'}, b"", False
                    return (
                        200,
                        {"ETag": '"v1"', "Content-Type": "application/json"},
                        _vault_payload(1, "slow-token"),
                        False,
                    )

                srv = _AsyncVaultHTTPServer(sock_path, slow_handler)
                await srv.start()
                try:
                    lags_ms: list[float] = []
                    stop_ticks = False
                    tick_interval = 0.002

                    async def heartbeat() -> None:
                        expected = time.perf_counter() + tick_interval
                        while not stop_ticks:
                            await asyncio.sleep(tick_interval)
                            now = time.perf_counter()
                            lags_ms.append(max(0.0, (now - expected) * 1000.0))
                            expected = now + tick_interval

                    hb_task = asyncio.create_task(heartbeat())
                    await asyncio.sleep(0.006)

                    flows = [_make_flow() for _ in range(8)]
                    started = time.perf_counter()
                    await asyncio.gather(*(addon.requestheaders(f) for f in flows))
                    elapsed = time.perf_counter() - started

                    stop_ticks = True
                    await hb_task

                    for f in flows:
                        self.assertEqual(
                            "slow-token", f.request.headers.get("Private-Token")
                        )
                    # Serialized blocking IPC would take >= 0.80s; async finishes in ~0.10s.
                    self.assertLess(elapsed, 0.24)
                    self.assertGreaterEqual(len(lags_ms), 20)
                    lags_sorted = sorted(lags_ms)
                    p95_lag = lags_sorted[int(0.95 * (len(lags_sorted) - 1))]
                    self.assertLess(
                        p95_lag,
                        5.0,
                        f"event-loop p95 tick lag {p95_lag:.2f}ms exceeded 5ms: {lags_sorted[-5:]}",
                    )
                finally:
                    addon.done()
                    await srv.stop()

        asyncio.run(scenario())

    def test_keepalive_reuse_across_200_304_404_and_stale_eof_reconnect(self) -> None:
        """Keep-alive reuses 1 socket across 200->304->404 and reconnects transparently on idle close."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                addon = _load_async_system_module()

                state: dict[str, Any] = {
                    "rev": 1,
                    "tag": '"v1"',
                    "secret": "token-v1",
                    "revoked": False,
                    "chunked": False,
                }

                async def handler(
                    _target: str, headers: dict[str, str]
                ) -> tuple[int, dict[str, str], bytes, bool]:
                    if state["revoked"]:
                        return 404, {}, b"not found\n", False
                    if headers.get("if-none-match") == state["tag"]:
                        return (
                            304,
                            {
                                "ETag": state["tag"],
                                "X-OpenSandbox-Subject": "s-keepalive",
                            },
                            b"",
                            False,
                        )
                    payload = _vault_payload(state["rev"], state["secret"])
                    if state["chunked"]:
                        mid = len(payload) // 2
                        c1, c2 = payload[:mid], payload[mid:]
                        wire = (
                            b"HTTP/1.1 200 OK\r\n"
                            + f'ETag: {state["tag"]}\r\n'.encode("ascii")
                            + b"Transfer-Encoding: chunked\r\n\r\n"
                            + f"{len(c1):x}\r\n".encode("ascii")
                            + c1
                            + b"\r\n"
                            + f"{len(c2):x};ext=1\r\n".encode("ascii")
                            + c2
                            + b"\r\n0\r\n\r\n"
                        )
                        return -1, {}, wire, False
                    return (
                        200,
                        {
                            "ETag": state["tag"],
                            "X-OpenSandbox-Subject": "s-keepalive",
                        },
                        payload,
                        False,
                    )

                srv = _AsyncVaultHTTPServer(sock_path, handler)
                await srv.start()
                try:
                    # 1) 200 populates cache and keeps socket idle in pool
                    f1 = _make_flow()
                    await addon.requestheaders(f1)
                    self.assertEqual("token-v1", f1.request.headers.get("Private-Token"))
                    self.assertEqual("s-keepalive", f1.metadata.get(addon.FLOW_SUBJECT_KEY))
                    self.assertEqual(1, srv.accept_count)

                    # 2) 304 reuses the exact same pooled Unix socket (0 new accepts)
                    f2 = _make_flow()
                    await addon.requestheaders(f2)
                    self.assertEqual("token-v1", f2.request.headers.get("Private-Token"))
                    self.assertEqual('"v1"', srv.request_log[-1][1].get("if-none-match"))
                    self.assertEqual(1, srv.accept_count)

                    # 3) 404 revocation immediately clears _vault_cache while keeping socket reusable
                    state["revoked"] = True
                    f3 = _make_flow()
                    await addon.requestheaders(f3)
                    self.assertNotIn("Private-Token", f3.request.headers)
                    self.assertIsNone(addon._vault_cache)
                    self.assertEqual(1, srv.accept_count)

                    # 4) Server closes idle keep-alive socket; next request transparently reconnects once
                    await srv.close_idle_clients()
                    # Let kernel propagate EOF or test immediate write/read EOF path
                    state["revoked"] = False
                    state["rev"] = 2
                    state["tag"] = '"v2"'
                    state["secret"] = "token-v2"
                    state["chunked"] = True

                    f4 = _make_flow()
                    await addon.requestheaders(f4)
                    self.assertFalse(f4.killed)
                    self.assertIsNone(f4.response)
                    self.assertEqual("token-v2", f4.request.headers.get("Private-Token"))
                    self.assertEqual(2, srv.accept_count)
                    self.assertNotIn("if-none-match", srv.request_log[-1][1])

                    # 5) Subsequent 304 reuses the reconnected socket after chunked 200
                    f5 = _make_flow()
                    await addon.requestheaders(f5)
                    self.assertEqual("token-v2", f5.request.headers.get("Private-Token"))
                    self.assertEqual(2, srv.accept_count)
                finally:
                    addon.done()
                    await srv.stop()

        asyncio.run(scenario())

    def test_stale_pooled_connection_eof_on_status_read_retries_once(self) -> None:
        """Even if EOF arrives only after sending GET on an idle socket, retry succeeds once."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                addon = _load_async_system_module()

                req_num = 0

                async def server_conn(
                    reader: asyncio.StreamReader, writer: asyncio.StreamWriter
                ) -> None:
                    nonlocal req_num
                    try:
                        while True:
                            line = await reader.readline()
                            if not line:
                                return
                            while (await reader.readline()) not in (b"\r\n", b"\n", b""):
                                pass
                            req_num += 1
                            if req_num == 2:
                                # Simulate peer closing idle connection right as 2nd request arrives
                                return
                            body = _vault_payload(1, "retry-ok")
                            writer.write(
                                b"HTTP/1.1 200 OK\r\n"
                                b'ETag: "r1"\r\n'
                                + f"Content-Length: {len(body)}\r\n\r\n".encode("ascii")
                                + body
                            )
                            await writer.drain()
                    finally:
                        writer.close()
                        with suppress(Exception):
                            await writer.wait_closed()

                server = await asyncio.start_unix_server(server_conn, path=sock_path)
                try:
                    first = _make_flow()
                    await addon.requestheaders(first)
                    self.assertEqual("retry-ok", first.request.headers.get("Private-Token"))

                    # Force fresh ETag lookup or conditional lookup on 2nd request:
                    # server drops on req_num == 2 without sending a single byte, then req_num == 3 succeeds!
                    addon._vault_cache = None
                    second = _make_flow()
                    await addon.requestheaders(second)
                    self.assertIsNone(second.response)
                    self.assertEqual("retry-ok", second.request.headers.get("Private-Token"))
                    self.assertEqual(3, req_num)
                finally:
                    addon.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())

    def test_timeout_malformed_and_missing_socket_fail_closed_and_discard_conn(self) -> None:
        """Errors preserve 503/kill fail-closed semantics, clear cache, and discard bad sockets."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                missing_sock = os.path.join(tmp, "missing.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = missing_sock
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                addon = _load_async_system_module()
                addon._vault_cache = addon.ActiveVault(1, [], ["stale"], '"v1"')

                missing_buffered = _make_flow(streamed=False)
                await addon.requestheaders(missing_buffered)
                self.assertEqual(503, missing_buffered.response.status_code)
                self.assertIsNone(addon._vault_cache)

                missing_streamed = _make_flow(streamed=True)
                await addon.requestheaders(missing_streamed)
                self.assertTrue(missing_streamed.killed)

                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                mode = "ok"

                async def handler(
                    _target: str, headers: dict[str, str]
                ) -> tuple[int, dict[str, str], bytes, bool]:
                    if mode == "timeout":
                        await asyncio.sleep(0.5)
                        return 200, {"ETag": '"late"'}, _vault_payload(2, "late"), False
                    if mode == "garbage-status":
                        return -1, {}, b"NOT-HTTP\r\n\r\n", False
                    if mode == "dup-cl":
                        return (
                            -1,
                            {},
                            b'HTTP/1.1 200 OK\r\nETag: "v2"\r\nContent-Length: 2\r\nContent-Length: 2\r\n\r\n{}',
                            False,
                        )
                    if mode == "503":
                        return 503, {}, b"do-not-log-vault-secret-error", False
                    if headers.get("if-none-match") == '"v9"':
                        return 304, {"ETag": '"v9"'}, b"", False
                    return 200, {"ETag": '"v9"'}, _vault_payload(9, "healthy-secret"), False

                srv = _AsyncVaultHTTPServer(sock_path, handler)
                await srv.start()
                try:
                    for fault in ("timeout", "garbage-status", "dup-cl", "503"):
                        mode = "ok"
                        warm = _make_flow()
                        await addon.requestheaders(warm)
                        self.assertEqual(
                            "healthy-secret", warm.request.headers.get("Private-Token")
                        )
                        self.assertIsNotNone(addon._vault_cache)

                        mode = fault
                        bad = _make_flow()
                        t0 = time.perf_counter()
                        await addon.requestheaders(bad)
                        self.assertLess(time.perf_counter() - t0, 0.9)
                        self.assertEqual(503, bad.response.status_code)
                        self.assertNotIn("Private-Token", bad.request.headers)
                        self.assertIsNone(addon._vault_cache)
                        pool = addon._get_vault_http_pool(sock_path)
                        self.assertEqual(0, len(pool._idle))

                    self.assertNotIn(
                        "do-not-log-vault-secret-error",
                        "\n".join(addon.ctx.log.messages),
                    )

                    # Recovery after broken connection eviction works cleanly
                    mode = "ok"
                    recovered = _make_flow()
                    await addon.requestheaders(recovered)
                    self.assertEqual(
                        "healthy-secret", recovered.request.headers.get("Private-Token")
                    )
                finally:
                    addon.done()
                    await srv.stop()

        asyncio.run(scenario())

    def test_concurrent_200_and_404_never_resurrect_revoked_credential(self) -> None:
        """A delayed pre-revocation 200 completing after a concurrent 404 never restores secrets."""

        for fast_sandbox in (False, True):
            with self.subTest(fast_sandbox=fast_sandbox):

                async def scenario(use_fast_sandbox: bool = fast_sandbox) -> None:
                    with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                        sock_path = os.path.join(tmp, "active.sock")
                        os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                        if use_fast_sandbox:
                            os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
                        else:
                            os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        addon = _load_async_system_module()

                        first_entered = asyncio.Event()
                        release_first = asyncio.Event()
                        revoked = False
                        call_idx = 0

                        async def handler(
                            _target: str, _headers: dict[str, str]
                        ) -> tuple[int, dict[str, str], bytes, bool]:
                            nonlocal call_idx
                            call_idx += 1
                            my_idx = call_idx
                            if my_idx == 1:
                                payload = _vault_payload(7, "revoked-token")
                                first_entered.set()
                                await release_first.wait()
                                return 200, {"ETag": '"v7"'}, payload, False
                            if revoked:
                                return 404, {}, b"", False
                            return (
                                200,
                                {"ETag": '"v7"'},
                                _vault_payload(7, "revoked-token"),
                                False,
                            )

                        srv = _AsyncVaultHTTPServer(sock_path, handler)
                        await srv.start()
                        try:
                            flow_slow_200 = _make_flow("10.20.0.1")
                            task_a = asyncio.create_task(
                                addon.requestheaders(flow_slow_200)
                            )
                            await first_entered.wait()

                            # Vault is revoked while task_a's pre-revocation 200 is still in flight
                            revoked = True
                            flow_404 = _make_flow("10.20.0.1")
                            await addon.requestheaders(flow_404)
                            self.assertNotIn("Private-Token", flow_404.request.headers)

                            # Now release task_a's stale 200 response
                            release_first.set()
                            await task_a

                            # Neither cache nor flow_slow_200 may retain or inject the revoked secret
                            if use_fast_sandbox:
                                self.assertNotIn("10.20.0.1", addon._vault_cache_by_ip)
                            else:
                                self.assertIsNone(addon._vault_cache)
                            self.assertNotIn(
                                "Private-Token", flow_slow_200.request.headers
                            )

                            # Next request still sees clean empty cache and no injected token
                            flow_after = _make_flow("10.20.0.1")
                            await addon.requestheaders(flow_after)
                            self.assertNotIn("Private-Token", flow_after.request.headers)
                        finally:
                            addon.done()
                            await srv.stop()

                asyncio.run(scenario())

    def test_concurrent_revisions_never_regress_newer_etag_and_leave_no_resource_warnings(
        self,
    ) -> None:
        """Out-of-order concurrent 200 responses keep the newer revision and close cleanly."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                addon = _load_async_system_module()

                v7_entered = asyncio.Event()
                release_v7 = asyncio.Event()
                seq = 0

                async def handler(
                    _target: str, _headers: dict[str, str]
                ) -> tuple[int, dict[str, str], bytes, bool]:
                    nonlocal seq
                    seq += 1
                    if seq == 1:
                        v7_entered.set()
                        await release_v7.wait()
                        return 200, {"ETag": '"v7"'}, _vault_payload(7, "tok-v7"), False
                    return 200, {"ETag": '"v8"'}, _vault_payload(8, "tok-v8"), False

                srv = _AsyncVaultHTTPServer(sock_path, handler)
                await srv.start()
                try:
                    f_old = _make_flow()
                    t_old = asyncio.create_task(addon.requestheaders(f_old))
                    await v7_entered.wait()

                    f_new = _make_flow()
                    await addon.requestheaders(f_new)
                    self.assertEqual("tok-v8", f_new.request.headers.get("Private-Token"))
                    self.assertEqual(8, addon._vault_cache.revision)

                    release_v7.set()
                    await t_old
                    # Shared cache must keep revision 8, never regressing to 7
                    self.assertEqual(8, addon._vault_cache.revision)
                    self.assertEqual('"v8"', addon._vault_cache.etag)
                finally:
                    await srv.stop()

        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            asyncio.run(scenario())
            gc.collect()
        leaked = [w for w in caught if issubclass(w.category, ResourceWarning)]
        self.assertEqual([], [str(w.message) for w in leaked])

    def test_back_to_back_concurrent_invalidations_retry_up_to_bound_then_fail_closed(
        self,
    ) -> None:
        """Two consecutive 404 invalidations resolve on attempt 3; three fail closed (503)."""

        for fast_sandbox in (False, True):
            for invalidation_count in (2, 3):
                with self.subTest(
                    fast_sandbox=fast_sandbox, invalidations=invalidation_count
                ):

                    async def scenario(
                        use_fast_sandbox: bool = fast_sandbox,
                        num_invalidations: int = invalidation_count,
                    ) -> None:
                        with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                            sock_path = os.path.join(tmp, "active.sock")
                            os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                            if use_fast_sandbox:
                                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
                            else:
                                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                            addon = _load_async_system_module()

                            entered = [asyncio.Event() for _ in range(num_invalidations)]
                            release = [asyncio.Event() for _ in range(num_invalidations)]
                            force_404 = False
                            victim_attempts = 0

                            async def handler(
                                _target: str, _headers: dict[str, str]
                            ) -> tuple[int, dict[str, str], bytes, bool]:
                                nonlocal victim_attempts
                                if force_404:
                                    return 404, {}, b"", False
                                idx = victim_attempts
                                victim_attempts += 1
                                if idx < num_invalidations:
                                    entered[idx].set()
                                    await release[idx].wait()
                                    return (
                                        200,
                                        {"ETag": f'"stale-{idx}"'},
                                        _vault_payload(idx + 1, f"revoked-{idx}"),
                                        False,
                                    )
                                return (
                                    200,
                                    {"ETag": '"fresh-final"'},
                                    _vault_payload(99, "valid-post-revocation"),
                                    False,
                                )

                            srv = _AsyncVaultHTTPServer(sock_path, handler)
                            await srv.start()
                            try:
                                victim_flow = _make_flow("10.30.0.1")
                                victim_task = asyncio.create_task(
                                    addon.requestheaders(victim_flow)
                                )
                                for step in range(num_invalidations):
                                    await entered[step].wait()
                                    force_404 = True
                                    inv_flow = _make_flow("10.30.0.1")
                                    await addon.requestheaders(inv_flow)
                                    self.assertNotIn(
                                        "Private-Token", inv_flow.request.headers
                                    )
                                    force_404 = False
                                    release[step].set()

                                await victim_task
                                for step in range(num_invalidations):
                                    self.assertNotEqual(
                                        f"revoked-{step}",
                                        victim_flow.request.headers.get("Private-Token"),
                                    )
                                if num_invalidations == 2:
                                    # Attempt 3 succeeds with the clean post-revocation vault
                                    self.assertIsNone(victim_flow.response)
                                    self.assertEqual(
                                        "valid-post-revocation",
                                        victim_flow.request.headers.get("Private-Token"),
                                    )
                                    self.assertEqual(3, victim_attempts)
                                else:
                                    # All 3 attempts invalidated concurrently -> fail closed (503), cache cleared
                                    self.assertIsNotNone(victim_flow.response)
                                    self.assertEqual(
                                        503, victim_flow.response.status_code
                                    )
                                    self.assertNotIn(
                                        "Private-Token", victim_flow.request.headers
                                    )
                                    if use_fast_sandbox:
                                        self.assertNotIn(
                                            "10.30.0.1", addon._vault_cache_by_ip
                                        )
                                    else:
                                        self.assertIsNone(addon._vault_cache)
                            finally:
                                addon.done()
                                await srv.stop()

                    asyncio.run(scenario())

    def test_fast_sandbox_single_ip_404_tombstone_survives_concurrent_third_flow(
        self,
    ) -> None:
        """A 3rd flow starting when _vault_cache_by_ip is empty must not wipe a 404 tombstone."""

        for third_flow_ip in ("10.0.0.2", "10.0.0.3"):
            with self.subTest(third_flow_ip=third_flow_ip):

                async def scenario(flow3_ip: str = third_flow_ip) -> None:
                    with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                        sock_path = os.path.join(tmp, "active.sock")
                        os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                        os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
                        addon = _load_async_system_module()

                        phase = "warm"
                        flow1_entered = asyncio.Event()
                        release_flow1 = asyncio.Event()
                        flow3_entered = asyncio.Event()
                        release_flow3 = asyncio.Event()

                        async def handler(
                            target: str, headers: dict[str, str]
                        ) -> tuple[int, dict[str, str], bytes, bool]:
                            if phase == "warm":
                                return (
                                    200,
                                    {"ETag": '"v1"'},
                                    _vault_payload(1, "warm-secret"),
                                    False,
                                )
                            if phase == "flow1_delayed":
                                flow1_entered.set()
                                await release_flow1.wait()
                                return (
                                    200,
                                    {"ETag": '"v2"'},
                                    _vault_payload(2, "stale-revoked-secret"),
                                    False,
                                )
                            if phase == "flow3_hold" and f"clientIp={flow3_ip}" in target and not flow3_entered.is_set():
                                flow3_entered.set()
                                await release_flow3.wait()
                                return 404, {}, b"", False
                            return 404, {}, b"", False

                        srv = _AsyncVaultHTTPServer(sock_path, handler)
                        await srv.start()
                        try:
                            # Make 10.0.0.2 the ONLY entry in _vault_cache_by_ip.
                            warm_flow = _make_flow("10.0.0.2")
                            await addon.requestheaders(warm_flow)
                            self.assertEqual(
                                ["10.0.0.2"], list(addon._vault_cache_by_ip.keys())
                            )

                            # Flow 1 starts lookup for 10.0.0.2 and pauses with stale 200 in flight.
                            phase = "flow1_delayed"
                            flow1 = _make_flow("10.0.0.2")
                            task1 = asyncio.create_task(addon.requestheaders(flow1))
                            await flow1_entered.wait()

                            # Flow 2 receives 404, deleting the sole entry in _vault_cache_by_ip.
                            phase = "revoked"
                            flow2 = _make_flow("10.0.0.2")
                            await addon.requestheaders(flow2)
                            self.assertEqual({}, addon._vault_cache_by_ip)
                            self.assertIn("10.0.0.2", addon._vault_cache_meta_by_ip)

                            # Flow 3 starts and enters await while _vault_cache_by_ip is empty,
                            # BEFORE Flow 1's delayed stale 200 finishes.
                            phase = "flow3_hold"
                            flow3 = _make_flow(flow3_ip)
                            task3 = asyncio.create_task(addon.requestheaders(flow3))
                            await flow3_entered.wait()
                            self.assertIn("10.0.0.2", addon._vault_cache_meta_by_ip)

                            # Release Flow 1's stale 200; tombstone must block cache repopulation.
                            phase = "revoked"
                            release_flow1.set()
                            await task1
                            self.assertNotIn("10.0.0.2", addon._vault_cache_by_ip)
                            self.assertNotIn(
                                "Private-Token", flow1.request.headers
                            )

                            release_flow3.set()
                            await task3
                            self.assertEqual({}, addon._vault_cache_by_ip)
                            self.assertNotIn(
                                "Private-Token", flow3.request.headers
                            )
                        finally:
                            addon.done()
                            await srv.stop()

                asyncio.run(scenario())

    def test_recreated_vault_lower_revision_never_overwritten_by_stale_higher_revision(
        self,
    ) -> None:
        """Delayed old incarnation (rev=7, etag='old') never overwrites recreated (rev=1, etag='new')."""

        for fast_sandbox in (False, True):
            for via_404 in (False, True):
                with self.subTest(fast_sandbox=fast_sandbox, via_404=via_404):

                    async def scenario(
                        use_fast_sandbox: bool = fast_sandbox,
                        observe_404: bool = via_404,
                    ) -> None:
                        with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                            sock_path = os.path.join(tmp, "active.sock")
                            os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                            if use_fast_sandbox:
                                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
                            else:
                                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                            addon = _load_async_system_module()

                            old_entered = asyncio.Event()
                            release_old = asyncio.Event()
                            mode = "old_delayed"

                            async def handler(
                                _target: str, headers: dict[str, str]
                            ) -> tuple[int, dict[str, str], bytes, bool]:
                                if mode == "old_delayed":
                                    old_entered.set()
                                    await release_old.wait()
                                    return (
                                        200,
                                        {"ETag": '"old"'},
                                        _vault_payload(7, "deleted-r7-secret"),
                                        False,
                                    )
                                if mode == "404":
                                    return 404, {}, b"", False
                                if headers.get("if-none-match") == '"new"':
                                    return 304, {"ETag": '"new"'}, b"", False
                                return (
                                    200,
                                    {"ETag": '"new"'},
                                    _vault_payload(1, "recreated-r1-secret"),
                                    False,
                                )

                            srv = _AsyncVaultHTTPServer(sock_path, handler)
                            await srv.start()
                            try:
                                flow_old = _make_flow("10.40.0.1")
                                task_old = asyncio.create_task(
                                    addon.requestheaders(flow_old)
                                )
                                await old_entered.wait()

                                if observe_404:
                                    mode = "404"
                                    flow_del = _make_flow("10.40.0.1")
                                    await addon.requestheaders(flow_del)
                                    self.assertNotIn(
                                        "Private-Token", flow_del.request.headers
                                    )

                                mode = "recreated"
                                flow_new = _make_flow("10.40.0.1")
                                await addon.requestheaders(flow_new)
                                self.assertEqual(
                                    "recreated-r1-secret",
                                    flow_new.request.headers.get("Private-Token"),
                                )

                                release_old.set()
                                await task_old

                                # Recreated revision=1, etag="new" must be preserved, never overwritten by revision=7.
                                cached = (
                                    addon._vault_cache_by_ip.get("10.40.0.1")
                                    if use_fast_sandbox
                                    else addon._vault_cache
                                )
                                self.assertIsNotNone(cached)
                                self.assertEqual(1, cached.revision)
                                self.assertEqual('"new"', cached.etag)
                                self.assertEqual(
                                    "recreated-r1-secret",
                                    flow_old.request.headers.get("Private-Token"),
                                )
                            finally:
                                addon.done()
                                await srv.stop()

                    asyncio.run(scenario())

    def test_large_rendered_active_vault_snapshot_above_16mib_succeeds(self) -> None:
        """Valid rendered snapshots > 16 MiB (e.g. 18 custom headers x ~950 KiB) succeed."""

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="async-vault-") as tmp:
                sock_path = os.path.join(tmp, "active.sock")
                os.environ["OPENSANDBOX_CREDENTIAL_PROXY_SOCKET"] = sock_path
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                os.environ.pop(
                    "OPENSANDBOX_EGRESS_ACTIVE_VAULT_MAX_RESPONSE_BYTES", None
                )
                addon = _load_async_system_module()

                large_secret = "S" * (950 * 1024)
                rendered_headers = [
                    {"name": f"X-Cred-{idx}", "value": large_secret}
                    for idx in range(18)
                ]
                large_payload = json.dumps(
                    {
                        "revision": 1,
                        "bindings": [
                            {
                                "name": "multi-header-large",
                                "match": {
                                    "schemes": ["https"],
                                    "hosts": ["code.example.com"],
                                    "methods": ["GET"],
                                    "paths": ["/*"],
                                },
                                "headers": rendered_headers,
                            }
                        ],
                        "redactions": [large_secret],
                    }
                ).encode("utf-8")
                self.assertGreater(len(large_payload), 16 * 1024 * 1024)

                async def handler(
                    _target: str, headers: dict[str, str]
                ) -> tuple[int, dict[str, str], bytes, bool]:
                    if headers.get("if-none-match") == '"large-v1"':
                        return 304, {"ETag": '"large-v1"'}, b"", False
                    return 200, {"ETag": '"large-v1"'}, large_payload, False

                srv = _AsyncVaultHTTPServer(sock_path, handler)
                await srv.start()
                try:
                    # Allow generous socket budget on busy CI runners while verifying >16 MiB cap.
                    addon.ACTIVE_VAULT_TIMEOUT_SECONDS = 2.0
                    flow = _make_flow()
                    await addon.requestheaders(flow)
                    self.assertIsNone(flow.response)
                    self.assertFalse(flow.killed)
                    self.assertEqual(large_secret, flow.request.headers.get("X-Cred-0"))
                    self.assertEqual(
                        large_secret, flow.request.headers.get("X-Cred-17")
                    )
                    self.assertIsNotNone(addon._vault_cache)
                    self.assertEqual('"large-v1"', addon._vault_cache.etag)

                    # Lowering max response cap via env var still bounds runaway responses fail-closed.
                    addon._vault_cache = None
                    os.environ[
                        "OPENSANDBOX_EGRESS_ACTIVE_VAULT_MAX_RESPONSE_BYTES"
                    ] = str(1024 * 1024)
                    try:
                        capped_flow = _make_flow()
                        await addon.requestheaders(capped_flow)
                        self.assertIsNotNone(capped_flow.response)
                        self.assertEqual(503, capped_flow.response.status_code)
                    finally:
                        os.environ.pop(
                            "OPENSANDBOX_EGRESS_ACTIVE_VAULT_MAX_RESPONSE_BYTES", None
                        )
                finally:
                    addon.done()
                    await srv.stop()

        asyncio.run(scenario())


if __name__ == "__main__":
    unittest.main()
