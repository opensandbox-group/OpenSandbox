# Copyright 2026 The OpenSandbox Authors
# SPDX-License-Identifier: Apache-2.0
"""H2 upstream-failure retirement regressions (Harness + real mitmdump)."""

from __future__ import annotations

import importlib.util
import os
import re
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

try:
    import h2.config
    import h2.connection
    import h2.errors
    import h2.events
    from hyperframe.frame import DataFrame, Frame, GoAwayFrame, RstStreamFrame, WindowUpdateFrame
    from mitmproxy import connection, http, version
    from mitmproxy.proxy import commands, events
    from mitmproxy.proxy.context import Context
    from mitmproxy.proxy.layers import http as layers
except ImportError as exc:
    raise unittest.SkipTest("H2 upstream retirement tests require pinned mitmproxy dependencies") from exc

TESTS_DIR = Path(__file__).resolve().parent
MITMSCRIPTS = TESTS_DIR.parent / "mitmscripts"
FIXTURE_CERT = TESTS_DIR / "resolver" / "fixtures" / "test-localhost-cert.pem"
FIXTURE_KEY = TESTS_DIR / "resolver" / "fixtures" / "test-localhost-key.pem"
sys.path.insert(0, str(MITMSCRIPTS))
sys.path.insert(0, str(TESTS_DIR))

from credential_bound_h2 import UpstreamFailureH2Server, dependency_versions_supported
from test_credential_bound_h2 import Harness

MITMDUMP = shutil.which("mitmdump")


class _StockHarness(Harness):
    def admission(self, flow):
        flow.request.stream = self.stream_request
        if self.local_response is not None:
            flow.response = http.Response.make(200, self.local_response)

    def hook(self, command):
        if isinstance(command, layers.HttpRequestHeadersHook):
            self.admission(command.args()[0])


def _make_harness(mode: str, **kwargs):
    if mode == "bound":
        return Harness(**kwargs)
    h = object.__new__(_StockHarness)
    with patch(
        "test_credential_bound_h2.BoundH2Server",
        side_effect=lambda ctx, _rt, root, _tok: UpstreamFailureH2Server(ctx, root),
    ):
        Harness.__init__(h, **kwargs)
    return h


def _client_closes(h):
    return [c for c in h.output if isinstance(c, commands.CloseConnection) and c.connection is h.client]


def _goaways(h):
    return [(i, f) for i, f in enumerate(h.client_frames()) if isinstance(f, GoAwayFrame)]


def _statuses(h, sid):
    return [dict(e.headers)[b":status"] for e in h.peer_events if isinstance(e, h2.events.ResponseReceived) and e.stream_id == sid]


def _open_two_h1_streams(mode: str):
    h = _make_harness(mode, upstream="h1", connected=False)
    h.context.server.tls = False
    h.headers(1, end=True)
    h.headers(3, end=True)
    conn1 = h.opens[0].connection
    conn1.state, conn1.alpn = connection.ConnectionState.OPEN, b"http/1.1"
    h.run(events.OpenConnectionCompleted(h.opens[0], None))
    conn3 = h.opens[1].connection
    conn3.state, conn3.alpn = connection.ConnectionState.OPEN, b"http/1.1"
    h.run(events.OpenConnectionCompleted(h.opens[1], None))
    return h, conn1, conn3


@unittest.skipUnless(dependency_versions_supported(), "requires a supported pinned H2 runtime")
class H2UpstreamRetirementHarnessTests(unittest.TestCase):
    def test_established_upstream_disconnect_retires_with_502_and_goaway(self):
        for mode in ("bound", "stock"):
            for upstream in ("h1", "h2"):
                with self.subTest(mode=mode, upstream=upstream):
                    h = _make_harness(mode, upstream=upstream)
                    h.headers(1, end=True)
                    self.assertTrue(getattr(h.flows[1].request, "_opensandbox_h2_end_stream", False))
                    h.close_event(h.upstream_conn)
                    if mode == "bound":
                        h.tick()
                        self.assertEqual(len(h.runtime.finished), 1)
                        self.assertFalse(h.adapter.failed)
                    self.assertEqual(_statuses(h, 1), [b"502"])
                    self.assertEqual((_goaways(h)[-1][1].last_stream_id, _goaways(h)[-1][1].error_code), (1, 0))
                    self.assertTrue(h.adapter.goaway_sent and _client_closes(h))

    def test_upstream_h2_goaway_retires_client_tunnel(self):
        for mode in ("bound", "stock"):
            with self.subTest(mode=mode):
                h = _make_harness(mode, upstream="h2")
                h.headers(1, end=True)
                h.origin.close_connection(error_code=h2.errors.ErrorCodes.NO_ERROR, last_stream_id=0)
                h.from_origin()
                if mode == "bound":
                    h.runtime.terminal.append(h.upstream_conn)
                    h.tick()
                    self.assertEqual(len(h.runtime.finished), 1)
                    self.assertFalse(h.adapter.failed)
                self.assertEqual(_statuses(h, 1), [b"502"])
                self.assertEqual((_goaways(h)[-1][1].last_stream_id, _goaways(h)[-1][1].error_code), (1, 0))
                self.assertTrue(_client_closes(h))

    def test_dial_failure_retires_client_tunnel_preventing_cached_502_loop(self):
        for mode in ("bound", "stock"):
            with self.subTest(mode=mode):
                h = _make_harness(mode, connected=False)
                h.headers(1, end=True)
                if mode == "bound":
                    h.adapter.owned_upstreams()  # mirror ServerConnectHook caching
                failed_conn = h.opens[0].connection
                failed_conn.error = "synthetic connect refused"
                h.run(events.OpenConnectionCompleted(h.opens[0], failed_conn.error))
                self.assertEqual(_statuses(h, 1), [b"502"])
                if mode == "bound":
                    self.assertTrue(h.adapter.retirement_notice_sent and not h.adapter.goaway_sent)
                    self.assertFalse(h.runtime.finished or _client_closes(h))
                    h.runtime.terminal.append(failed_conn)
                    h.tick()
                    self.assertEqual(len(h.runtime.finished), 1)
                    self.assertFalse(h.adapter.failed)
                self.assertTrue(h.adapter.goaway_sent and _client_closes(h))
                self.assertEqual((_goaways(h)[-1][1].last_stream_id, _goaways(h)[-1][1].error_code), (1, 0))

    def test_concurrent_single_stream_rst_stream_does_not_retire_connection(self):
        for mode in ("bound", "stock"):
            for err_code, expected in ((h2.errors.ErrorCodes.INTERNAL_ERROR, b"502"), (h2.errors.ErrorCodes.CANCEL, b"499")):
                with self.subTest(mode=mode, err_code=err_code):
                    h = _make_harness(mode, upstream="h2")
                    h.headers(1, end=True)
                    h.headers(3, end=True)
                    h.from_origin()
                    h.origin.reset_stream(1, error_code=err_code)
                    h.from_origin()
                    h.response(ours=3, body=b"ok")
                    h.headers(5, end=True)
                    h.response(ours=5, body=b"reused")
                    if mode == "bound":
                        h.tick()
                        self.assertEqual(len(h.runtime.finished), 3)
                        self.assertFalse(h.adapter.failed)
                    if version.VERSION.startswith("12.") and err_code == h2.errors.ErrorCodes.CANCEL:
                        # mitmproxy 12 propagates CANCEL as a reset instead of a synthetic 499.
                        resets = [f.error_code for f in h.client_frames()
                                  if isinstance(f, RstStreamFrame) and f.stream_id == 1]
                        self.assertEqual(resets, [h2.errors.ErrorCodes.CANCEL])
                        self.assertEqual(_statuses(h, 1), [])
                    else:
                        self.assertEqual(_statuses(h, 1), [expected])
                    self.assertEqual((_statuses(h, 3), _statuses(h, 5)), ([b"200"], [b"200"]))
                    self.assertEqual((_goaways(h), _client_closes(h)), ([], []))

    def test_response_body_size_limit_502_does_not_retire_healthy_h2_upstream(self):
        for mode in ("bound", "stock"):
            with self.subTest(mode=mode):
                h = _make_harness(mode, upstream="h2", body_limit="8")
                h.headers(1, end=True)
                h.from_origin()
                h.response(ours=1, body=b"0123456789abcdef")
                h.headers(3, end=True)
                h.response(ours=3, body=b"ok")
                if mode == "bound":
                    h.tick()
                self.assertEqual((_statuses(h, 1), _statuses(h, 3)), ([b"502"], [b"200"]))
                self.assertEqual((_goaways(h), _client_closes(h)), ([], []))

    def test_zero_window_502_drains_complete_body_before_final_goaway_and_close(self):
        for mode in ("bound", "stock"):
            for upstream in ("h1", "h2"):
                with self.subTest(mode=mode, upstream=upstream):
                    h = _make_harness(mode, upstream=upstream, downstream_window=0)
                    h.headers(1, end=True)
                    h.close_event(h.upstream_conn)
                    self.assertEqual(_statuses(h, 1), [b"502"])
                    self.assertTrue(h.adapter.h2_conn.stream_buffers[1] and h.adapter.retirement_notice_sent)
                    self.assertFalse(h.adapter.goaway_sent or _client_closes(h))
                    self.assertEqual([(f.last_stream_id, f.error_code) for _, f in _goaways(h)], [(1, 0)])

                    h.parse_client_wire = False
                    wu = WindowUpdateFrame(stream_id=1)
                    wu.window_increment = 65535
                    h.run(events.DataReceived(h.client, wu.serialize()))
                    if mode == "bound":
                        h.tick()
                        self.assertEqual(len(h.runtime.finished), 1)
                        self.assertFalse(h.adapter.failed)

                    goaways = _goaways(h)
                    data_frames = [(i, f) for i, f in enumerate(h.client_frames()) if isinstance(f, DataFrame) and f.stream_id == 1]
                    self.assertEqual([(f.last_stream_id, f.error_code) for _, f in goaways], [(1, 0), (1, 0)])
                    self.assertIn(b"502 Bad Gateway", b"".join(f.data for _, f in data_frames))
                    self.assertIn("END_STREAM", data_frames[-1][1].flags)
                    self.assertLess(goaways[0][0], data_frames[0][0])
                    self.assertLess(data_frames[-1][0], goaways[1][0])
                    self.assertTrue(h.adapter.goaway_sent and _client_closes(h))

    def test_same_packet_new_stream_frames_during_retirement_drain(self):
        for mode in ("bound", "stock"):
            with self.subTest(mode=mode):
                h = _make_harness(mode, upstream="h2", downstream_window=0)
                h.headers(1, end=True)
                h.close_event(h.upstream_conn)
                sender = h2.connection.H2Connection(h2.config.H2Configuration(client_side=True))
                sender.initiate_connection()
                sender.send_headers(1, [(":method", "POST"), (":scheme", "https"), (":authority", "example.test"), (":path", "/1")], end_stream=True)
                sender.data_to_send()
                sender.send_headers(3, [(":method", "POST"), (":scheme", "https"), (":authority", "example.test"), (":path", "/3")], end_stream=False)
                sender.send_data(3, b"same-packet-body", end_stream=False)
                sender.send_headers(3, [("x-trailer", "end")], end_stream=True)

                h.parse_client_wire = False
                origin_before = len(h.origin_bytes)
                h.run(events.DataReceived(h.client, sender.data_to_send()))
                rsts = [f.error_code for f in h.client_frames() if isinstance(f, RstStreamFrame) and f.stream_id == 3]
                self.assertEqual(rsts, [h2.errors.ErrorCodes.REFUSED_STREAM])
                self.assertNotIn(3, h.root.streams)
                self.assertNotIn(3, h.flows)
                self.assertEqual(len(h.origin_bytes), origin_before)

                wu = WindowUpdateFrame(stream_id=1)
                wu.window_increment = 65535
                h.run(events.DataReceived(h.client, wu.serialize()))
                if mode == "bound":
                    h.tick()
                    self.assertEqual(len(h.runtime.finished), 1)
                    self.assertFalse(h.adapter.failed)
                self.assertTrue(h.adapter.goaway_sent and _client_closes(h))

    def test_concurrent_h1_streams_preserve_drain_invariant_during_upstream_retirement(self):
        for mode in ("bound", "stock"):
            with self.subTest(mode=mode):
                h, conn1, conn3 = _open_two_h1_streams(mode)
                h.close_event(conn1)
                if mode == "bound":
                    h.tick()
                    self.assertEqual(len(h.runtime.finished), 1)
                    self.assertIn(3, h.adapter._active)
                self.assertEqual(_statuses(h, 1), [b"502"])
                self.assertTrue(h.adapter.retirement_notice_sent and not h.adapter.goaway_sent)
                self.assertFalse(_client_closes(h))

                h.parse_client_wire = False
                h.run(events.DataReceived(conn3, b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
                if mode == "bound":
                    h.tick()
                    self.assertEqual(len(h.runtime.finished), 2)
                    self.assertFalse(h.adapter.failed)
                self.assertEqual([(f.last_stream_id, f.error_code) for _, f in _goaways(h)], [(3, 0), (3, 0)])
                self.assertEqual(b"".join(f.data for f in h.client_frames() if isinstance(f, DataFrame) and f.stream_id == 3), b"ok")
                self.assertTrue(h.adapter.goaway_sent and _client_closes(h))

    def test_fence_and_upstream_retirement_clamp_goaway_monotonically(self):
        h, conn1, conn3 = _open_two_h1_streams("bound")
        h.close_event(conn1)
        h.tick()
        h.parse_client_wire = False
        h.fence(last=1)
        h.tick()
        h.run(events.DataReceived(conn3, b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
        h.tick()
        bounds = [f.last_stream_id for _, f in _goaways(h)]
        self.assertEqual((bounds, bounds[-1]), (sorted(bounds, reverse=True), 1))
        self.assertEqual(len(h.runtime.finished), 2)
        self.assertTrue(h.adapter.goaway_sent and not h.adapter.failed)

    def test_client_disconnect_emits_close_connection_across_idle_active_and_retiring_states(self):
        for mode in ("bound", "stock"):
            for upstream in ("h1", "h2"):
                with self.subTest(mode=mode, upstream=upstream, phase="idle_after_ok"):
                    h = _make_harness(mode, upstream=upstream)
                    h.headers(1, end=True)
                    h.response(ours=1, body=b"ok")
                    self.assertEqual(_statuses(h, 1), [b"200"])
                    self.assertEqual(_client_closes(h), [])
                    h.close_event(h.client)
                    self.assertEqual(len(_client_closes(h)), 1)
                    self.assertTrue(h.adapter.client_closed)
                    if mode == "stock":
                        # Trailing ConnectionClosed after close must not emit a duplicate CloseConnection.
                        h.close_event(h.client)
                        self.assertEqual(len(_client_closes(h)), 1)

                with self.subTest(mode=mode, upstream=upstream, phase="active_stream"):
                    h = _make_harness(mode, upstream=upstream)
                    h.headers(1, end=False)
                    if upstream == "h2":
                        h.from_origin()
                    h.close_event(h.client)
                    self.assertEqual(len(_client_closes(h)), 1)
                    self.assertFalse(h.adapter.streams)
                    self.assertFalse(h.root.streams)

                with self.subTest(mode=mode, upstream=upstream, phase="mid_retirement_drain"):
                    h = _make_harness(mode, upstream=upstream, downstream_window=0)
                    h.headers(1, end=True)
                    h.close_event(h.upstream_conn)
                    self.assertTrue(h.adapter.retirement_notice_sent and not h.adapter.goaway_sent)
                    self.assertEqual(_client_closes(h), [])
                    h.close_event(h.client)
                    self.assertEqual(len(_client_closes(h)), 1)
                    self.assertFalse(h.adapter.streams)
                    self.assertFalse(h.adapter._retired_refused_streams)


class StockNextLayerTests(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("system_stock_h2_under_test", MITMSCRIPTS / "system.py")
        self.system = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.system)

    def _context(self, *, alpn=b"h2", strategy="lazy", via=None):
        client = connection.Client(peername=("127.0.0.1", 1), sockname=("127.0.0.1", 443), state=connection.ConnectionState.OPEN)
        client.alpn, client.tls = alpn, True
        opts = SimpleNamespace(
            proxy_debug=False, validate_inbound_headers=True, keep_host_header=False,
            body_size_limit=None, stream_large_bodies=None, store_streamed_bodies=False, normalize_outbound_headers=True,
            connection_strategy=strategy, http2=True, http3=False, rawtcp=False, websocket=False, http2_ping_keepalive=0,
        )
        ctx_obj = Context(client, opts)
        ctx_obj.server.via = via
        return ctx_obj

    def test_non_live_next_layer_installation_and_fallback(self):
        for strategy, via in (("lazy", None), ("eager", None), ("lazy", ("http", ("127.0.0.1", 8080)))):
            ctx_obj = self._context(strategy=strategy, via=via)
            http_layer = layers.HttpLayer(ctx_obj, layers.HTTPMode.transparent)
            with patch.object(self.system, "_live_runtime", None):
                self.system.next_layer(SimpleNamespace(context=ctx_obj, layer=http_layer))
            self.assertIsInstance(http_layer.connections.get(ctx_obj.client), UpstreamFailureH2Server)

        h1_ctx = self._context(alpn=b"http/1.1")
        h1_layer = layers.HttpLayer(h1_ctx, layers.HTTPMode.transparent)
        with patch.object(self.system, "_live_runtime", None):
            self.system.next_layer(SimpleNamespace(context=h1_ctx, layer=h1_layer))
        self.assertNotIn(h1_ctx.client, h1_layer.connections)

        err_ctx = self._context(alpn=b"h2")
        err_layer = layers.HttpLayer(err_ctx, layers.HTTPMode.transparent)
        warnings = []
        with (
            patch.object(self.system, "_live_runtime", None),
            patch.object(self.system, "ctx", SimpleNamespace(log=SimpleNamespace(warn=warnings.append))),
            patch("credential_bound_h2.UpstreamFailureH2Server", side_effect=RuntimeError("boom")),
        ):
            self.system.next_layer(SimpleNamespace(context=err_ctx, layer=err_layer))
        self.assertNotIn(err_ctx.client, err_layer.connections)
        self.assertTrue(warnings)


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


_LINUX_TCP_STATES = {
    "01": "ESTABLISHED",
    "02": "SYN_SENT",
    "03": "SYN_RECV",
    "04": "FIN_WAIT1",
    "05": "FIN_WAIT2",
    "06": "TIME_WAIT",
    "07": "CLOSE",
    "08": "CLOSE_WAIT",
    "09": "LAST_ACK",
    "0A": "LISTEN",
    "0B": "CLOSING",
}


def _inspect_process_tcp_and_fds(pid: int) -> tuple[list[tuple[int, int, str]], int] | None:
    """Return ([(local_port, remote_port, tcp_state), ...], open_fd_count) for pid."""
    proc_fd = Path(f"/proc/{pid}/fd")
    if proc_fd.is_dir():
        inodes: set[str] = set()
        entries = os.listdir(proc_fd)
        for name in entries:
            try:
                target = os.readlink(proc_fd / name)
            except OSError:
                continue
            if target.startswith("socket:[") and target.endswith("]"):
                inodes.add(target[8:-1])
        sockets: list[tuple[int, int, str]] = []
        for table in (f"/proc/{pid}/net/tcp", f"/proc/{pid}/net/tcp6"):
            try:
                lines = Path(table).read_text(encoding="utf-8").splitlines()[1:]
            except OSError:
                continue
            for line in lines:
                parts = line.split()
                if len(parts) > 9 and parts[9] in inodes:
                    lport = int(parts[1].split(":")[1], 16)
                    rport = int(parts[2].split(":")[1], 16)
                    state = _LINUX_TCP_STATES.get(parts[3].upper(), parts[3])
                    sockets.append((lport, rport, state))
        return sockets, len(entries)

    lsof = shutil.which("lsof") or ("/usr/sbin/lsof" if Path("/usr/sbin/lsof").is_file() else None)
    if not lsof:
        return None
    res = subprocess.run([lsof, "-Pan", "-p", str(pid)], capture_output=True, text=True, timeout=10)
    if res.returncode != 0:
        return None
    fd_count = 0
    sockets = []
    tcp_re = re.compile(r"\bTCP\s+(\S+)\s+\(([A-Z_]+)\)\s*$")
    for line in res.stdout.splitlines()[1:]:
        parts = line.split()
        if len(parts) < 4 or not parts[3][0].isdigit():
            continue
        fd_count += 1
        match = tcp_re.search(line)
        if not match:
            continue
        endpoints, state = match.group(1), match.group(2)
        if "->" in endpoints:
            local_ep, remote_ep = endpoints.split("->", 1)
            lport = int(local_ep.rsplit(":", 1)[1])
            rport = int(remote_ep.rsplit(":", 1)[1])
        else:
            lport = int(endpoints.rsplit(":", 1)[1])
            rport = 0
        sockets.append((lport, rport, state))
    return sockets, fd_count


class _TinyServer:
    """Minimal threaded socket server used for the 404 vault stub and TLS upstream."""

    def __init__(self, family, addr, handler):
        self._handler = handler
        self._stop = threading.Event()
        self._sock = socket.socket(family, socket.SOCK_STREAM)
        if family == socket.AF_INET:
            self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(addr)
        self._sock.listen(16)
        self._sock.settimeout(0.2)
        self._thread = threading.Thread(target=self._serve, daemon=True)
        self._thread.start()

    def _serve(self):
        while not self._stop.is_set():
            try:
                conn, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            threading.Thread(target=self._handler, args=(conn,), daemon=True).start()

    def stop(self):
        self._stop.set()
        try:
            self._sock.close()
        except OSError:
            pass
        self._thread.join(timeout=2)


_RENEW_BODY = b'{"action":"renew"}'


def _h2_request(proxy_port: int, target_port: int, *, method="GET", path="/probe", body=b"", extra=(), wait_eof=False):
    raw = socket.create_connection(("127.0.0.1", proxy_port), timeout=10)
    tls_sock = None
    try:
        raw.settimeout(10)
        raw.sendall(f"CONNECT 127.0.0.1:{target_port} HTTP/1.1\r\nHost: 127.0.0.1:{target_port}\r\n\r\n".encode())
        buf = b""
        while b"\r\n\r\n" not in buf:
            buf += raw.recv(4096)
        assert buf.startswith(b"HTTP/1.1 200"), buf
        cctx = ssl.create_default_context()
        cctx.check_hostname, cctx.verify_mode = False, ssl.CERT_NONE
        cctx.set_alpn_protocols(["h2"])
        tls_sock = cctx.wrap_socket(raw, server_hostname="127.0.0.1")
        assert tls_sock.selected_alpn_protocol() == "h2"

        conn = h2.connection.H2Connection(h2.config.H2Configuration(client_side=True))
        conn.initiate_connection()
        hdrs = [(":method", method), (":scheme", "https"), (":authority", f"127.0.0.1:{target_port}"), (":path", path), *extra]
        if body:
            # The HTTP/1 fixture uses Content-Length to consume the full POST
            # before closing its TLS socket, including a deliberately dropped POST.
            hdrs.append(("content-length", str(len(body))))
        conn.send_headers(1, hdrs, end_stream=not body)
        if body:
            conn.send_data(1, body, end_stream=True)
        tls_sock.sendall(conn.data_to_send())

        status, resp_body, wire, ended, saw_eof = None, bytearray(), bytearray(), False, False
        deadline = time.monotonic() + 10.0
        while time.monotonic() < deadline:
            tls_sock.settimeout(max(0.2, deadline - time.monotonic()))
            try:
                chunk = tls_sock.recv(65535)
            except (socket.timeout, ssl.SSLError):
                break
            if not chunk:
                saw_eof = True
                break
            wire.extend(chunk)
            try:
                evts = conn.receive_data(chunk)
            except h2.exceptions.ProtocolError:
                evts = []
            for ev in evts:
                if isinstance(ev, h2.events.ResponseReceived):
                    status = int(dict(ev.headers)[b":status"].decode())
                elif isinstance(ev, h2.events.DataReceived):
                    resp_body.extend(ev.data)
                    if ev.flow_controlled_length:
                        conn.acknowledge_received_data(ev.flow_controlled_length, ev.stream_id)
                elif isinstance(ev, h2.events.StreamEnded):
                    ended = True
            out = conn.data_to_send()
            if out:
                try:
                    tls_sock.sendall(out)
                except OSError:
                    pass
            if ended and not wait_eof:
                break

        frames, off = [], 0
        while off + 9 <= len(wire):
            frame, length = Frame.parse_frame_header(memoryview(wire[off : off + 9]))
            if off + 9 + length > len(wire):
                break
            frame.parse_body(memoryview(wire[off + 9 : off + 9 + length]))
            frames.append(frame)
            off += 9 + length
        return status, bytes(resp_body), frames, saw_eof
    finally:
        for s in (tls_sock, raw):
            if s is not None:
                try:
                    s.close()
                except OSError:
                    pass


@unittest.skipUnless(MITMDUMP, "mitmdump is not installed")
class RealMitmdumpH2UpstreamRetirementTests(unittest.TestCase):
    """End-to-end regressions against real mitmdump + mitmscripts/system.py."""

    @classmethod
    def setUpClass(cls):
        cls._tmp = tempfile.TemporaryDirectory(prefix="egress-h2-retire-")
        tmp = Path(cls._tmp.name)
        confdir = tmp / "mitmconf"
        confdir.mkdir()
        cls._vault_sock = str(tmp / "vault.sock")

        def vault_404(conn):
            try:
                conn.settimeout(2)
                conn.recv(4096)
                conn.sendall(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
            except OSError:
                pass
            finally:
                conn.close()

        cls._vault = _TinyServer(socket.AF_UNIX, cls._vault_sock, vault_404)
        cls._proxy_port = _free_port()
        cls._log = []
        cls._proc = subprocess.Popen(
            [
                MITMDUMP, "--listen-host", "127.0.0.1", "--listen-port", str(cls._proxy_port),
                "-s", str(MITMSCRIPTS / "system.py"),
                "--set", f"confdir={confdir}", "--set", "connection_strategy=lazy",
                "--set", "ssl_insecure=true", "--set", "stream_large_bodies=1m", "--set", "termlog_verbosity=warn",
            ],
            env={**os.environ, "OPENSANDBOX_CREDENTIAL_PROXY_SOCKET": cls._vault_sock},
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
        )
        threading.Thread(target=lambda: [cls._log.append(l.rstrip()) for l in cls._proc.stdout], daemon=True).start()
        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            if cls._proc.poll() is not None:
                raise RuntimeError(f"mitmdump exited early: {cls._log}")
            try:
                with socket.create_connection(("127.0.0.1", cls._proxy_port), timeout=0.25):
                    return
            except OSError:
                time.sleep(0.1)
        raise RuntimeError(f"mitmdump did not listen: {cls._log}")

    @classmethod
    def tearDownClass(cls):
        if cls._proc.poll() is None:
            cls._proc.terminate()
            try:
                cls._proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                cls._proc.kill()
        cls._vault.stop()
        cls._tmp.cleanup()

    def _start_tls_upstream(self, port: int, *, drop_first_post=False):
        sctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        sctx.load_cert_chain(str(FIXTURE_CERT), str(FIXTURE_KEY))
        lock, state = threading.Lock(), {"drop": drop_first_post, "receipts": {}}

        def handle(raw):
            tls = None
            try:
                raw.settimeout(5)
                tls = sctx.wrap_socket(raw, server_side=True)
                req = b""
                while b"\r\n\r\n" not in req:
                    chunk = tls.recv(4096)
                    if not chunk:
                        return
                    req += chunk
                head = req.split(b"\r\n\r\n", 1)[0].decode("latin1")
                lines = head.split("\r\n")
                method = lines[0].split(" ", 1)[0]
                hdrs = {k.lower(): v.strip() for line in lines[1:] if ":" in line for k, v in [line.split(":", 1)]}
                clen = int(hdrs.get("content-length", "0"))
                body = req.split(b"\r\n\r\n", 1)[1]
                while len(body) < clen:
                    chunk = tls.recv(4096)
                    if not chunk:
                        break
                    body += chunk
                if method == "POST" and (len(body) != clen or body != _RENEW_BODY):
                    return
                should_drop = False
                with lock:
                    key = hdrs.get("idempotency-key", "")
                    if method == "POST" and key:
                        state["receipts"][key] = state["receipts"].get(key, 0) + 1
                    if method == "POST" and state["drop"]:
                        state["drop"] = False
                        should_drop = True
                if should_drop:
                    return  # record POST receipt, then drop before any response
                tls.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 11\r\nConnection: close\r\n\r\nupstream-ok")
            except OSError:
                pass
            finally:
                for s in (tls, raw):
                    if s is not None:
                        try:
                            s.close()
                        except OSError:
                            pass

        srv = _TinyServer(socket.AF_INET, ("127.0.0.1", port), handle)
        self.addCleanup(srv.stop)
        return state["receipts"]

    def test_real_mitmdump_h2_dial_failure_retires_tunnel_and_reconnect_succeeds(self):
        target = _free_port()
        status, body, frames, saw_eof = _h2_request(self._proxy_port, target, path="/token", wait_eof=True)
        goaways = [f for f in frames if isinstance(f, GoAwayFrame)]
        self.assertEqual(status, 502)
        self.assertIn(b"502 Bad Gateway", body)
        self.assertTrue(goaways and goaways[-1].error_code == 0 and goaways[-1].last_stream_id == 1)
        self.assertTrue(saw_eof)

        self._start_tls_upstream(target)
        status2, body2, _, _ = _h2_request(self._proxy_port, target, path="/token")
        self.assertEqual((status2, body2), (200, b"upstream-ok"))

    def test_real_mitmdump_h2_post_dropped_before_response_does_not_replay_and_reconnect_succeeds(self):
        target = _free_port()
        receipts = self._start_tls_upstream(target, drop_first_post=True)

        status, body, frames, saw_eof = _h2_request(
            self._proxy_port, target, method="POST", path="/submit",
            body=_RENEW_BODY, extra=[("idempotency-key", "first-post-key")], wait_eof=True,
        )
        goaways = [f for f in frames if isinstance(f, GoAwayFrame)]
        self.assertEqual(status, 502)
        self.assertIn(b"502 Bad Gateway", body)
        self.assertTrue(goaways and goaways[-1].error_code == 0 and saw_eof)
        self.assertEqual(receipts.get("first-post-key"), 1)

        status2, body2, _, _ = _h2_request(
            self._proxy_port, target, method="POST", path="/submit",
            body=_RENEW_BODY, extra=[("idempotency-key", "second-post-key")],
        )
        self.assertEqual((status2, body2), (200, b"upstream-ok"))
        self.assertEqual((receipts.get("first-post-key"), receipts.get("second-post-key")), (1, 1))

    def test_real_mitmdump_h2_client_disconnect_closes_client_and_h2_upstream_sockets(self):
        target = _free_port()
        sctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        sctx.load_cert_chain(str(FIXTURE_CERT), str(FIXTURE_KEY))
        sctx.set_alpn_protocols(["h2"])
        disconnect_events: list[threading.Event] = []
        lock = threading.Lock()

        def handle_h2_upstream(raw):
            eof_seen = threading.Event()
            with lock:
                disconnect_events.append(eof_seen)
            tls = None
            try:
                raw.settimeout(10)
                tls = sctx.wrap_socket(raw, server_side=True)
                if tls.selected_alpn_protocol() != "h2":
                    return
                conn = h2.connection.H2Connection(h2.config.H2Configuration(client_side=False))
                conn.initiate_connection()
                tls.sendall(conn.data_to_send())
                while True:
                    chunk = tls.recv(65535)
                    if not chunk:
                        eof_seen.set()
                        return
                    for ev in conn.receive_data(chunk):
                        if isinstance(ev, h2.events.DataReceived) and ev.flow_controlled_length:
                            conn.acknowledge_received_data(ev.flow_controlled_length, ev.stream_id)
                        elif isinstance(ev, h2.events.StreamEnded):
                            body = b"h2-upstream-ok"
                            conn.send_headers(
                                ev.stream_id,
                                [(":status", "200"), ("content-length", str(len(body)))],
                                end_stream=False,
                            )
                            conn.send_data(ev.stream_id, body, end_stream=True)
                    out = conn.data_to_send()
                    if out:
                        tls.sendall(out)
            except OSError:
                eof_seen.set()
            finally:
                for s in (tls, raw):
                    if s is not None:
                        try:
                            s.close()
                        except OSError:
                            pass

        srv = _TinyServer(socket.AF_INET, ("127.0.0.1", target), handle_h2_upstream)
        self.addCleanup(srv.stop)

        def wait_mitmdump_drained(max_fds: int | None = None):
            deadline = time.monotonic() + 5.0
            last_snapshot = None
            while time.monotonic() < deadline:
                snap = _inspect_process_tcp_and_fds(self._proc.pid)
                if snap is None:
                    return None
                socks, fds = snap
                downstream = [s for s in socks if s[0] == self._proxy_port and s[2] != "LISTEN"]
                upstream = [s for s in socks if s[1] == target]
                last_snapshot = (downstream, upstream, fds)
                if not downstream and not upstream and (max_fds is None or fds <= max_fds):
                    return last_snapshot
                time.sleep(0.05)
            return last_snapshot

        # Warm up one full H2 cycle so lazy runtime imports/caches settle before FD baseline.
        status0, body0, _, _ = _h2_request(self._proxy_port, target, path="/warmup")
        self.assertEqual((status0, body0), (200, b"h2-upstream-ok"))
        with lock:
            self.assertEqual(len(disconnect_events), 1)
            warmup_eof = disconnect_events[-1]
        self.assertTrue(warmup_eof.wait(timeout=5.0), "warmup H2 upstream connection did not close")
        warmup_snap = wait_mitmdump_drained()
        baseline_fds = None
        if warmup_snap is not None:
            self.assertEqual(warmup_snap[0], [], f"leaked downstream client sockets after warmup: {warmup_snap[0]}")
            self.assertEqual(warmup_snap[1], [], f"leaked upstream H2 sockets after warmup: {warmup_snap[1]}")
            baseline_fds = warmup_snap[2]

        rounds = 6
        for i in range(rounds):
            status, body, _, _ = _h2_request(self._proxy_port, target, path=f"/ok/{i}")
            self.assertEqual((status, body), (200, b"h2-upstream-ok"))
            with lock:
                self.assertEqual(len(disconnect_events), i + 2)
                latest_eof = disconnect_events[-1]
            self.assertTrue(
                latest_eof.wait(timeout=5.0),
                f"mitmdump leaked H2 upstream connection #{i + 1} after normal client disconnect",
            )

        final_snap = wait_mitmdump_drained(max_fds=baseline_fds)
        if sys.platform.startswith("linux"):
            self.assertIsNotNone(final_snap, "Linux /proc socket and FD inspection must succeed")
        if final_snap is not None:
            downstream_leaks, upstream_leaks, final_fds = final_snap
            self.assertEqual(
                downstream_leaks,
                [],
                f"mitmdump leaked client-side CLOSE_WAIT/active sockets on proxy port: {downstream_leaks}",
            )
            self.assertEqual(
                upstream_leaks,
                [],
                f"mitmdump leaked upstream H2 sockets to target port: {upstream_leaks}",
            )
            self.assertLessEqual(
                final_fds,
                baseline_fds,
                f"mitmdump open FD count grew across {rounds} closed H2 sessions ({baseline_fds} -> {final_fds})",
            )


if __name__ == "__main__":
    unittest.main()
