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

"""Exercise closed DNS's synthetic HTTP route in the pinned mitmdump runtime."""

from __future__ import annotations

import http.client
import http.server
import json
import os
import shutil
import socket
import socketserver
import ssl
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

from test_upstream_proxy_runtime import (
    MITMDUMP, _TlsTargetServer, _free_port, _start_mitmdump, _stop,
)


class _Target(http.server.BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        body = self.headers.get("Host", "").encode("ascii")
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, _format: str, *args: object) -> None:
        pass


class _KeepaliveTarget(_Target):
    protocol_version = "HTTP/1.1"

    def do_GET(self) -> None:
        body = self.server.marker.encode("ascii")
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class _IPv6HTTPServer(http.server.ThreadingHTTPServer):
    address_family = socket.AF_INET6


class _Resolver(http.server.BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        self.send_error(404)

    def do_POST(self) -> None:
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.hosts.append(request["host"])
        if type(request.get("port")) is not int or not 1 <= request["port"] <= 65535:
            self.send_error(400)
            return
        addresses = getattr(self.server, "addresses", {"allowed.example.com": "127.0.0.1"})
        address = addresses.get(request["host"])
        if self.path != "/dns/_resolve" or address is None:
            self.send_error(403)
            return
        body = json.dumps({"address": address}).encode("ascii")
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, _format: str, *args: object) -> None:
        pass


@unittest.skipUnless(MITMDUMP, "mitmdump is not installed")
class ClosedDNSRuntimeTest(unittest.TestCase):
    def test_keepalive_switches_to_second_checked_host(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            resolver = socketserver.UnixStreamServer(os.path.join(tmp, "resolve.sock"), _Resolver)
            resolver.hosts = []
            resolver.addresses = {
                "first.example.com": "127.0.0.1",
                "second.example.com": "::1",
            }
            first = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _KeepaliveTarget)
            first.marker = "first"
            try:
                second = _IPv6HTTPServer(("::1", first.server_port), _KeepaliveTarget)
            except OSError:
                first.server_close()
                resolver.server_close()
                self.skipTest("IPv6 loopback is unavailable")
            second.marker = "second"
            for server in (resolver, first, second):
                threading.Thread(target=server.serve_forever, daemon=True).start()
            proxy_port = _free_port()
            proxy, log = _start_mitmdump(
                proxy_port,
                {"OPENSANDBOX_CREDENTIAL_PROXY_SOCKET": resolver.server_address},
                load_system_addon=True,
            )
            try:
                connection = http.client.HTTPConnection("127.0.0.1", proxy_port, timeout=10)
                url = f"http://198.18.0.1:{first.server_port}/"
                connection.request(
                    "GET", url, headers={"Host": f"first.example.com:{first.server_port}"},
                )
                response = connection.getresponse()
                self.assertEqual(200, response.status, log)
                self.assertEqual(b"first", response.read(), log)
                client_socket = connection.sock
                self.assertIsNotNone(client_socket, "the client connection must stay open")

                connection.request(
                    "GET", url, headers={"Host": f"second.example.com:{first.server_port}"},
                )
                response = connection.getresponse()
                self.assertEqual(200, response.status, log)
                self.assertEqual(b"second", response.read(), log)
                self.assertIs(client_socket, connection.sock, "both requests must use one client connection")
                self.assertEqual(["first.example.com", "second.example.com"], resolver.hosts)
                connection.close()
            finally:
                _stop(proxy)
                for server in (resolver, first, second):
                    server.shutdown()
                    server.server_close()

    def test_synthetic_http_address_uses_checked_host_and_real_target(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "resolve.sock")
            resolver = socketserver.UnixStreamServer(path, _Resolver)
            resolver.hosts = []
            target = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _Target)
            threads = [
                threading.Thread(target=server.serve_forever, daemon=True)
                for server in (resolver, target)
            ]
            for thread in threads:
                thread.start()
            proxy_port = _free_port()
            proxy, log = _start_mitmdump(
                proxy_port,
                {"OPENSANDBOX_CREDENTIAL_PROXY_SOCKET": path},
                load_system_addon=True,
            )
            try:
                connection = http.client.HTTPConnection("127.0.0.1", proxy_port, timeout=10)
                connection.request(
                    "GET", f"http://198.18.0.1:{target.server_port}/",
                    headers={"Host": f"allowed.example.com:{target.server_port}"},
                )
                try:
                    response = connection.getresponse()
                except Exception as exc:
                    _stop(proxy)
                    self.fail(f"mitmdump request failed: {exc}; log={log}; hosts={resolver.hosts}")
                self.assertEqual(200, response.status, log)
                self.assertEqual(
                    f"allowed.example.com:{target.server_port}".encode("ascii"),
                    response.read(), log,
                )
                self.assertEqual(["allowed.example.com"], resolver.hosts)
                connection.close()

                denied = http.client.HTTPConnection("127.0.0.1", proxy_port, timeout=10)
                denied.request(
                    "GET", f"http://198.18.0.1:{target.server_port}/",
                    headers={"Host": f"denied.example.com:{target.server_port}"},
                )
                self.assertEqual(403, denied.getresponse().status, log)
                self.assertEqual(
                    ["allowed.example.com", "denied.example.com"], resolver.hosts
                )
                denied.close()
            finally:
                _stop(proxy)
                resolver.shutdown()
                target.shutdown()
                resolver.server_close()
                target.server_close()

    def test_synthetic_tls_address_uses_sni_before_upstream_dial(self) -> None:
        openssl = shutil.which("openssl")
        if openssl is None:
            self.skipTest("openssl is not installed")
        with tempfile.TemporaryDirectory() as tmp:
            cert, key = Path(tmp) / "cert.pem", Path(tmp) / "key.pem"
            subprocess.run(
                [openssl, "req", "-x509", "-newkey", "rsa:2048",
                 "-keyout", str(key), "-out", str(cert), "-days", "1",
                 "-nodes", "-subj", "/CN=allowed.example.com",
                 "-addext", "subjectAltName=DNS:allowed.example.com"],
                check=True, capture_output=True,
            )
            target = _TlsTargetServer(cert, key)
            target.start()
            resolver = socketserver.UnixStreamServer(os.path.join(tmp, "resolve.sock"), _Resolver)
            resolver.hosts = []
            threading.Thread(target=resolver.serve_forever, daemon=True).start()
            proxy_port = _free_port()
            proxy, log = _start_mitmdump(
                proxy_port,
                {"OPENSANDBOX_CREDENTIAL_PROXY_SOCKET": resolver.server_address},
                "--set", f"ssl_verify_upstream_trusted_ca={cert}",
                load_system_addon=True,
            )
            try:
                sock = socket.create_connection(("127.0.0.1", proxy_port), timeout=10)
                sock.sendall(
                    f"CONNECT 198.18.0.1:{target.port} HTTP/1.1\r\n"
                    f"Host: 198.18.0.1:{target.port}\r\n\r\n".encode("ascii")
                )
                response = b""
                while b"\r\n\r\n" not in response:
                    response += sock.recv(4096)
                self.assertIn(b" 200 ", response.split(b"\r\n", 1)[0], log)
                tls_context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
                tls_context.check_hostname = False
                tls_context.verify_mode = ssl.CERT_NONE
                tls = tls_context.wrap_socket(sock, server_hostname="allowed.example.com")
                tls.sendall(
                    f"GET / HTTP/1.1\r\nHost: allowed.example.com:{target.port}"
                    "\r\nConnection: close\r\n\r\n".encode("ascii")
                )
                body = b""
                while b"upstream-proxy-tls-e2e-ok" not in body:
                    chunk = tls.recv(65536)
                    if not chunk:
                        break
                    body += chunk
                self.assertIn(b"upstream-proxy-tls-e2e-ok", body, log)
                self.assertIn("allowed.example.com", resolver.hosts)
                tls.close()
            finally:
                _stop(proxy)
                resolver.shutdown()
                resolver.server_close()
                target.stop()
