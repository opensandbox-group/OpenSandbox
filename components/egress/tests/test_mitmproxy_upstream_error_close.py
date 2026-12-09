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

"""Regression tests for the vendored upstream-error client-close patch.

mitmproxy 11.0.2 answers an upstream connection failure with a locally
generated 502 and keeps the client connection reusable. On HTTP/2 a
keep-alive client therefore never re-dials: the dead server connection
stays cached for that client connection and every subsequent request
fails instantly, trapping daemons in a permanent 502 loop (issue #3510).

The egress image vendors a small patch (mitmproxy/patches/) that closes
the client connection after the error response. These tests run a real
mitmdump against an upstream that hangs up immediately and assert that
the client connection is torn down after the 502, for both HTTP/2 (the
fixed protocol) and HTTP/1.1 (which already closed the connection and
must keep doing so).

Requires ``mitmdump`` on PATH (installed by CI); skipped otherwise.
"""

from __future__ import annotations

import socket
import ssl
import subprocess
import tempfile
import threading
import time
import unittest

try:
    import h2.config
    import h2.connection
    import h2.events
except ImportError:  # pragma: no cover - the runtime tests need the h2 stack
    h2 = None

MITMDUMP = None
try:
    import shutil

    MITMDUMP = shutil.which("mitmdump")
except ImportError:  # pragma: no cover
    pass


CLOSE_TIMEOUT_SECONDS = 5
RESPONSE_TIMEOUT_SECONDS = 15


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class _HangingUpstream:
    """Accepts every connection and immediately hangs up (FIN), leaving no
    usable upstream response. This is the minimal reproduction of an
    upstream connection dying between requests."""

    def __init__(self) -> None:
        self._sock: socket.socket | None = None
        self._stop = threading.Event()
        self.port = _free_port()

    def start(self) -> None:
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        sock.bind(("127.0.0.1", self.port))
        sock.listen(64)
        sock.settimeout(0.25)
        self._sock = sock
        threading.Thread(target=self._serve, daemon=True).start()

    def _serve(self) -> None:
        while not self._stop.is_set():
            try:
                conn, _ = self._sock.accept()  # type: ignore[union-attr]
            except (OSError, socket.timeout):
                continue
            try:
                conn.shutdown(socket.SHUT_WR)
            except OSError:
                pass
            conn.close()

    def stop(self) -> None:
        self._stop.set()
        if self._sock is not None:
            self._sock.close()


def _wait_for_listener(port: int, log: list[str]) -> None:
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.25):
                return
        except OSError:
            time.sleep(0.1)
    raise RuntimeError(f"mitmdump did not start listening: {log}")


class _MitmdumpHarness:
    """Starts one mitmdump in reverse-proxy mode against a hanging upstream."""

    def __init__(self, upstream: _HangingUpstream, tls: bool) -> None:
        self._upstream = upstream
        self._tls = tls
        self._tmp = tempfile.TemporaryDirectory(prefix="egress-mitm-close-test-")
        self.port = _free_port()
        scheme = "https" if tls else "http"
        self._proc = subprocess.Popen(
            [
                MITMDUMP,  # type: ignore[list-item]
                "--listen-host",
                "127.0.0.1",
                "--listen-port",
                str(self.port),
                "--set",
                f"confdir={self._tmp.name}",
                "--set",
                "connection_strategy=lazy",
                "--set",
                "termlog_verbosity=info",
                "--mode",
                f"reverse:{scheme}://127.0.0.1:{upstream.port}",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        self.log: list[str] = []
        threading.Thread(target=self._drain, daemon=True).start()
        _wait_for_listener(self.port, self.log)

    def _drain(self) -> None:
        assert self._proc.stdout is not None
        for line in self._proc.stdout:
            self.log.append(line.rstrip())

    def stop(self) -> None:
        if self._proc.poll() is None:
            self._proc.terminate()
            try:
                self._proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self._proc.kill()
        self._tmp.cleanup()


def _read_until_response_end(
    sock: socket.socket,
    h2_conn: "h2.connection.H2Connection",
    stream_id: int,
) -> int | None:
    """Reads frames until the stream ends; returns the response status."""
    status: int | None = None
    stream_ended = False
    deadline = time.monotonic() + RESPONSE_TIMEOUT_SECONDS
    sock.settimeout(1.0)
    while time.monotonic() < deadline:
        try:
            data = sock.recv(65536)
        except (socket.timeout, TimeoutError):
            continue
        if not data:
            break
        for event in h2_conn.receive_data(data):
            if isinstance(event, h2.events.ResponseReceived):
                for name, value in event.headers:
                    if name == b":status":
                        status = int(value)
            elif isinstance(event, h2.events.ConnectionTerminated):
                return status
            elif isinstance(event, h2.events.StreamEnded):
                stream_ended = True
        outbound = h2_conn.data_to_send()
        if outbound:
            sock.sendall(outbound)
        if stream_ended:
            break
    return status


def _await_socket_close(sock: socket.socket) -> bool:
    """True when the peer tears down the connection within the timeout.

    mitmproxy closes the client TCP connection without a TLS close_notify,
    so OpenSSL reports an unexpected-EOF error instead of a clean b"" read.
    Both are observed closes; a timeout means the connection stayed open
    (the bug this patch fixes).
    """
    deadline = time.monotonic() + CLOSE_TIMEOUT_SECONDS
    sock.settimeout(1.0)
    while time.monotonic() < deadline:
        try:
            data = sock.recv(65536)
        except (socket.timeout, TimeoutError):
            continue
        except ssl.SSLError as error:
            if "EOF" in str(error) or "CLOSED" in str(error):
                return True
            raise
        if not data:
            return True
    return False


@unittest.skipUnless(MITMDUMP, "mitmdump is not installed (pip install mitmproxy==11.0.2)")
@unittest.skipUnless(h2 is not None, "the h2 package is not installed")
class UpstreamErrorHttp2ClientCloseTest(unittest.TestCase):
    """HTTP/2: after the locally generated 502, the client connection must
    be closed so the next request re-dials instead of looping."""

    @classmethod
    def setUpClass(cls) -> None:
        cls._upstream = _HangingUpstream()
        cls._upstream.start()
        cls._mitm = _MitmdumpHarness(cls._upstream, tls=True)

    @classmethod
    def tearDownClass(cls) -> None:
        cls._mitm.stop()
        cls._upstream.stop()

    def test_502_is_followed_by_client_connection_close(self) -> None:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.check_hostname = False
        context.verify_mode = ssl.CERT_NONE
        context.set_alpn_protocols(["h2"])
        with socket.create_connection(
            ("127.0.0.1", self._mitm.port), timeout=10
        ) as raw, context.wrap_socket(
            raw, server_hostname="127.0.0.1"
        ) as sock:
            self.assertEqual(sock.selected_alpn_protocol(), "h2")
            h2_conn = h2.connection.H2Connection(
                config=h2.config.H2Configuration(client_side=True)
            )
            h2_conn.initiate_connection()
            sock.sendall(h2_conn.data_to_send())
            stream_id = h2_conn.get_next_available_stream_id()
            h2_conn.send_headers(
                stream_id,
                [
                    (b":method", b"GET"),
                    (b":scheme", b"https"),
                    (
                        b":authority",
                        f"127.0.0.1:{self._upstream.port}".encode("ascii"),
                    ),
                    (b":path", b"/"),
                ],
                end_stream=True,
            )
            sock.sendall(h2_conn.data_to_send())

            status = _read_until_response_end(sock, h2_conn, stream_id)
            self.assertEqual(status, 502)

            # Without the vendored patch the connection stays open here and
            # the next stream would get another instant 502 (issue #3510).
            self.assertTrue(
                _await_socket_close(sock),
                "mitmdump kept the HTTP/2 client connection open after the "
                "upstream error response; a keep-alive client would loop on "
                "instant 502s without ever re-dialing",
            )


@unittest.skipUnless(MITMDUMP, "mitmdump is not installed (pip install mitmproxy==11.0.2)")
class UpstreamErrorHttp1ClientCloseTest(unittest.TestCase):
    """HTTP/1.1 regression guard: mitmproxy already closes the client
    connection after the generated 502; the vendored patch must not
    change that."""

    @classmethod
    def setUpClass(cls) -> None:
        cls._upstream = _HangingUpstream()
        cls._upstream.start()
        cls._mitm = _MitmdumpHarness(cls._upstream, tls=False)

    @classmethod
    def tearDownClass(cls) -> None:
        cls._mitm.stop()
        cls._upstream.stop()

    def test_502_is_followed_by_client_connection_close(self) -> None:
        with socket.create_connection(
            ("127.0.0.1", self._mitm.port), timeout=10
        ) as sock:
            sock.settimeout(RESPONSE_TIMEOUT_SECONDS)
            sock.sendall(
                b"GET / HTTP/1.1\r\n"
                b"Host: 127.0.0.1\r\n"
                b"Connection: keep-alive\r\n"
                b"\r\n"
            )
            response = b""
            status: int | None = None
            deadline = time.monotonic() + RESPONSE_TIMEOUT_SECONDS
            sock.settimeout(1.0)
            while time.monotonic() < deadline:
                try:
                    chunk = sock.recv(65536)
                except (socket.timeout, TimeoutError):
                    continue
                if not chunk:
                    break
                response += chunk
                if response.startswith(b"HTTP/1.1 ") and b"\r\n\r\n" in response:
                    status = int(response.split(b" ", 2)[1])
                    break
            self.assertEqual(status, 502)
            self.assertTrue(
                _await_socket_close(sock),
                "mitmdump kept the HTTP/1.1 client connection open after the "
                "upstream error response",
            )


if __name__ == "__main__":
    unittest.main()
