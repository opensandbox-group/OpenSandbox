#!/usr/bin/env python3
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

"""Minimal stdlib-only DNS, HTTPS upstream, and sandbox client for dynamicCa verification."""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import http.client
import json
import socket
import socketserver
import ssl
import struct
import sys
import threading
import urllib.parse


def log_json(obj: dict) -> None:
    print(json.dumps(obj, sort_keys=True), flush=True)


def _parse_qname(data: bytes, offset: int) -> tuple[str, int]:
    labels = []
    while offset < len(data):
        length = data[offset]
        offset += 1
        if length == 0:
            break
        labels.append(data[offset : offset + length].decode("ascii", errors="replace"))
        offset += length
    return ".".join(labels).lower(), offset


def _build_dns_response(query: bytes, records_path: str) -> bytes:
    if len(query) < 12:
        return b""
    tid, flags, qdcount = struct.unpack("!HHH", query[:6])
    rd = flags & 0x0100
    if qdcount < 1:
        return b""
    qname, offset = _parse_qname(query, 12)
    if offset + 4 > len(query):
        return b""
    qtype, qclass = struct.unpack("!HH", query[offset : offset + 4])
    question = query[12 : offset + 4]

    try:
        with open(records_path, "r", encoding="utf-8") as f:
            records = json.load(f)
    except Exception:
        records = {}

    ip = records.get(qname)
    if ip is None:
        resp_flags = 0x8403 | rd
        return struct.pack("!HHHHHH", tid, resp_flags, 1, 0, 0, 0) + question

    if qtype == 1 and qclass == 1:
        resp_flags = 0x8400 | rd
        answer = struct.pack("!HHHLH", 0xC00C, 1, 1, 5, 4) + socket.inet_aton(ip)
        return struct.pack("!HHHHHH", tid, resp_flags, 1, 1, 0, 0) + question + answer

    resp_flags = 0x8400 | rd
    return struct.pack("!HHHHHH", tid, resp_flags, 1, 0, 0, 0) + question


def run_dns(records_path: str) -> None:
    class UDPHandler(socketserver.BaseRequestHandler):
        def handle(self) -> None:
            data, sock = self.request
            resp = _build_dns_response(data, records_path)
            if resp:
                sock.sendto(resp, self.client_address)

    class TCPHandler(socketserver.BaseRequestHandler):
        def handle(self) -> None:
            hdr = self.request.recv(2)
            if len(hdr) < 2:
                return
            (length,) = struct.unpack("!H", hdr)
            data = b""
            while len(data) < length:
                chunk = self.request.recv(length - len(data))
                if not chunk:
                    return
                data += chunk
            resp = _build_dns_response(data, records_path)
            if resp:
                self.request.sendall(struct.pack("!H", len(resp)) + resp)

    class ThreadingUDPServer(socketserver.ThreadingMixIn, socketserver.UDPServer):
        allow_reuse_address = True
        daemon_threads = True

    class ThreadingTCPServer(socketserver.ThreadingMixIn, socketserver.TCPServer):
        allow_reuse_address = True
        daemon_threads = True

    udp_srv = ThreadingUDPServer(("0.0.0.0", 53), UDPHandler)
    tcp_srv = ThreadingTCPServer(("0.0.0.0", 53), TCPHandler)
    threading.Thread(target=tcp_srv.serve_forever, daemon=True).start()
    log_json({"event": "listening", "role": "dns", "port": 53})
    udp_srv.serve_forever()


def run_upstream(cert_path: str, key_path: str) -> None:
    class BuildHandler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def _handle(self) -> None:
            content_len = int(self.headers.get("Content-Length", "0") or "0")
            if content_len > 0:
                self.rfile.read(content_len)
            api_key = self.headers.get("X-API-Key")
            parsed_path = urllib.parse.urlsplit(self.path).path
            log_json(
                {
                    "event": "request",
                    "peer": self.client_address[0],
                    "host": self.headers.get("Host"),
                    "method": self.command,
                    "path": self.path,
                    "api_key_present": "X-API-Key" in self.headers,
                    "api_key_value": api_key,
                }
            )
            if (
                self.command == "GET"
                and parsed_path == "/v1/builds/42/status"
                and api_key == "build-42-secret-key"
            ):
                status = 200
                payload = json.dumps({"build": 42, "status": "passed"}).encode("utf-8")
            else:
                status = 401
                payload = json.dumps({"error": "unauthorized"}).encode("utf-8")

            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(payload)

        def do_GET(self) -> None:
            self._handle()

        def do_POST(self) -> None:
            self._handle()

        def do_PUT(self) -> None:
            self._handle()

        def do_DELETE(self) -> None:
            self._handle()

        def log_message(self, format: str, *args) -> None:
            return

    httpd = ThreadingHTTPServer(("0.0.0.0", 443), BuildHandler)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(certfile=cert_path, keyfile=key_path)
    httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
    log_json({"event": "listening", "role": "upstream", "port": 443})
    httpd.serve_forever()


def _extract_cn(dn: tuple | None) -> str | None:
    if not dn:
        return None
    for rdn in dn:
        for k, v in rdn:
            if k == "commonName":
                return v
    return None


def run_client(method: str, url: str, extra_headers: list[str], cafile: str) -> None:
    parts = urllib.parse.urlsplit(url)
    host = parts.hostname
    port = parts.port or 443
    path = parts.path or "/"
    if parts.query:
        path = f"{path}?{parts.query}"

    headers = {"Connection": "close"}
    for h in extra_headers:
        k, v = h.split(":", 1)
        headers[k.strip()] = v.strip()

    ctx = ssl.create_default_context(cafile=cafile)
    conn = http.client.HTTPSConnection(host, port, timeout=10, context=ctx)
    try:
        conn.connect()
        cert = conn.sock.getpeercert() if conn.sock else {}
        conn.request(method, path, headers=headers)
        resp = conn.getresponse()
        body = resp.read().decode("utf-8", errors="replace")
        log_json(
            {
                "ok": True,
                "status": resp.status,
                "body": body,
                "cert_issuer_cn": _extract_cn(cert.get("issuer")),
                "cert_subject_cn": _extract_cn(cert.get("subject")),
            }
        )
    except Exception as exc:
        log_json({"ok": False, "error_type": type(exc).__name__, "error": str(exc)})
        sys.exit(2)
    finally:
        conn.close()


def run_client_spoof(
    dest_ip: str, port: int, sni: str, method: str, path: str, cafile: str
) -> None:
    ctx = ssl.create_default_context(cafile=cafile)
    raw = None
    ssock = None
    try:
        raw = socket.create_connection((dest_ip, port), timeout=10)
        ssock = ctx.wrap_socket(raw, server_hostname=sni)
        cert = ssock.getpeercert()
        req = (
            f"{method} {path} HTTP/1.1\r\n"
            f"Host: {sni}\r\n"
            "Connection: close\r\n\r\n"
        ).encode("ascii")
        ssock.sendall(req)
        chunks = []
        while True:
            data = ssock.recv(4096)
            if not data:
                break
            chunks.append(data)
        raw_resp = b"".join(chunks).decode("utf-8", errors="replace")
        head, _, body = raw_resp.partition("\r\n\r\n")
        status_line = head.splitlines()[0] if head else ""
        status = int(status_line.split()[1]) if len(status_line.split()) >= 2 else 0
        log_json(
            {
                "ok": True,
                "status": status,
                "body": body,
                "cert_issuer_cn": _extract_cn(cert.get("issuer")),
                "cert_subject_cn": _extract_cn(cert.get("subject")),
            }
        )
    except Exception as exc:
        log_json({"ok": False, "error_type": type(exc).__name__, "error": str(exc)})
        sys.exit(2)
    finally:
        if ssock is not None:
            ssock.close()
        elif raw is not None:
            raw.close()


def main() -> None:
    mode = sys.argv[1]
    if mode == "dns":
        run_dns(sys.argv[2])
    elif mode == "upstream":
        run_upstream(sys.argv[2], sys.argv[3])
    elif mode == "client":
        cafile = sys.argv[2]
        method = sys.argv[3]
        url = sys.argv[4]
        extra = sys.argv[5:]
        run_client(method, url, extra, cafile)
    elif mode == "client-spoof":
        cafile = sys.argv[2]
        dest_ip = sys.argv[3]
        port = int(sys.argv[4])
        sni = sys.argv[5]
        method = sys.argv[6]
        path = sys.argv[7]
        run_client_spoof(dest_ip, port, sni, method, path, cafile)
    else:
        raise SystemExit(f"unknown mode: {mode}")


if __name__ == "__main__":
    main()
