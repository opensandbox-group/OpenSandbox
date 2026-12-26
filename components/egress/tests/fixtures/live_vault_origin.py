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

"""Real HTTPS origin for the OSEP-0023 live vault image test.

Generates its own CA and leaf certificate at startup (SANs from argv), serves
TLS on :443, echoes the exact received request metadata back as JSON, and
appends one sanitized record per request to /tmp/origin-log.jsonl. Secret
values are never written to the log: only header NAMES and the presence of
credential headers, so the evidence file can be attached as-is.
"""

from __future__ import annotations

import datetime
import json
import ssl
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.x509.oid import NameOID

LOG_PATH = Path("/tmp/origin-log.jsonl")
CA_PATH = Path("/run/live-origin/ca.pem")
LOG_LOCK = threading.Lock()


def generate_certificate(sans: list[str]) -> None:
    key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, sans[0])])
    builder = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(datetime.datetime(2020, 1, 1))
        .not_valid_after(datetime.datetime(2050, 1, 1))
    )
    builder = builder.add_extension(
        x509.SubjectAlternativeName([x509.DNSName(name) for name in sans]),
        critical=False,
    )
    certificate = builder.sign(key, hashes.SHA256())
    CA_PATH.parent.mkdir(parents=True, exist_ok=True)
    CA_PATH.write_bytes(certificate.public_bytes(serialization.Encoding.PEM))
    Path("/run/live-origin/server.pem").write_bytes(
        certificate.public_bytes(serialization.Encoding.PEM)
        + key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.TraditionalOpenSSL,
            serialization.NoEncryption(),
        )
    )


def record_raw(method: str, host: str, path: str, header_names: list[str]) -> None:
    credential_headers = sorted({
        name.lower()
        for name in header_names
        if name.lower() in ("authorization", "private-token", "x-api-key")
    })
    entry = {
        "time": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "method": method,
        "host": host,
        "path": path,
        "credential_headers": credential_headers,
    }
    with LOG_LOCK, LOG_PATH.open("a") as stream:
        stream.write(json.dumps(entry) + "\n")


def record(request: BaseHTTPRequestHandler) -> None:
    record_raw(
        request.command,
        request.headers.get("Host", ""),
        request.path,
        list(request.headers.keys()),
    )


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, _format: str, *_args: object) -> None:
        pass

    def _serve(self) -> None:
        record(self)
        if self.headers.get("Upgrade") == "live-vault-test":
            self.close_connection = True
            # A 101 proves admission carried the expected fixture credential;
            # the heartbeat and origin logs never contain credential values.
            if self.headers.get("Private-Token") != "live-secret-one" * 2:
                self.send_response(403)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            self.send_response(101)
            self.send_header("Connection", "Upgrade")
            self.send_header("Upgrade", "live-vault-test")
            self.end_headers()
            try:
                for _ in range(3500):
                    self.wfile.write(b"tick")
                    self.wfile.flush()
                    time.sleep(0.1)
            except OSError:
                pass
            return
        body = json.dumps(
            {
                "method": self.command,
                "host": self.headers.get("Host", ""),
                "path": self.path,
                "authorization": self.headers.get("Authorization", ""),
                "private_token": self.headers.get("Private-Token", ""),
                # OSEP-0025 exchange e2e: the T6 stub resolver injects these
                # deterministic, non-secret markers; the test recomputes the
                # signature to assert subject/credential/binding/authority/path.
                "x_test_signature": self.headers.get("X-Test-Signature", ""),
                "x_test_subject": self.headers.get("X-Test-Subject", ""),
            }
        ).encode()
        self.send_response(200)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_GET = _serve
    do_POST = _serve
    do_DELETE = _serve
    do_PUT = _serve
    do_PATCH = _serve


def _serve_h2(tls_sock: ssl.SSLSocket) -> None:
    import h2.config
    import h2.connection
    import h2.events

    tls_sock.settimeout(30)
    conn = h2.connection.H2Connection(h2.config.H2Configuration(client_side=False))
    conn.initiate_connection()
    tls_sock.sendall(conn.data_to_send())
    streams: dict[int, dict[str, str]] = {}
    while True:
        chunk = tls_sock.recv(65535)
        if not chunk:
            return
        for event in conn.receive_data(chunk):
            if isinstance(event, h2.events.RequestReceived):
                hdrs: dict[str, str] = {}
                raw_names: list[str] = []
                for raw_k, raw_v in event.headers:
                    k = raw_k.decode("latin1") if isinstance(raw_k, (bytes, bytearray)) else str(raw_k)
                    v = raw_v.decode("latin1") if isinstance(raw_v, (bytes, bytearray)) else str(raw_v)
                    hdrs[k.lower()] = v
                    if not k.startswith(":"):
                        raw_names.append(k)
                host = hdrs.get("host") or hdrs.get(":authority", "")
                if ":" in host and not host.endswith("]"):
                    host_only, maybe_port = host.rsplit(":", 1)
                    if maybe_port == "443":
                        host = host_only
                method = hdrs.get(":method", "GET")
                path = hdrs.get(":path", "/")
                record_raw(method, host, path, raw_names)
                streams[event.stream_id] = {
                    "method": method,
                    "host": host,
                    "path": path,
                    "authorization": hdrs.get("authorization", ""),
                    "private_token": hdrs.get("private-token", ""),
                    "x_test_signature": hdrs.get("x-test-signature", ""),
                    "x_test_subject": hdrs.get("x-test-subject", ""),
                }
            elif isinstance(event, h2.events.DataReceived) and event.flow_controlled_length:
                conn.acknowledge_received_data(event.flow_controlled_length, event.stream_id)
            if isinstance(event, h2.events.StreamEnded) and event.stream_id in streams:
                payload = json.dumps(streams.pop(event.stream_id)).encode()
                conn.send_headers(
                    event.stream_id,
                    [
                        (":status", "200"),
                        ("content-type", "application/json"),
                        ("content-length", str(len(payload))),
                    ],
                    end_stream=False,
                )
                conn.send_data(event.stream_id, payload, end_stream=True)
            elif isinstance(event, h2.events.ConnectionTerminated):
                out = conn.data_to_send()
                if out:
                    tls_sock.sendall(out)
                return
        out = conn.data_to_send()
        if out:
            tls_sock.sendall(out)


class DualProtocolTLSServer(ThreadingHTTPServer):
    def __init__(self, server_address, handler_class, tls_context: ssl.SSLContext):
        self._tls_context = tls_context
        super().__init__(server_address, handler_class)

    def get_request(self):
        raw_sock, addr = self.socket.accept()
        return raw_sock, addr

    def process_request_thread(self, request, client_address) -> None:
        tls_sock = None
        try:
            tls_sock = self._tls_context.wrap_socket(request, server_side=True)
            if tls_sock.selected_alpn_protocol() == "h2":
                try:
                    _serve_h2(tls_sock)
                except OSError:
                    pass
                finally:
                    self.shutdown_request(tls_sock)
                return
        except OSError:
            self.shutdown_request(tls_sock or request)
            return
        super().process_request_thread(tls_sock, client_address)


def main() -> None:
    sans = sys.argv[1:] or ["origin.example.com"]
    LOG_PATH.touch()
    generate_certificate(sans)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain("/run/live-origin/server.pem")
    context.set_alpn_protocols(["h2", "http/1.1"])
    # :443 covers transparent interception; :4443 provides fresh non-redirected
    # TLS sockets for actual nft Policy/always-file traffic assertions.
    servers = [DualProtocolTLSServer(("0.0.0.0", port), Handler, context) for port in (443, 4443)]
    for server in servers:
        threading.Thread(target=server.serve_forever, daemon=True).start()
    print(json.dumps({"ready": True, "sans": sans}), flush=True)
    threading.Event().wait()


if __name__ == "__main__":
    main()
