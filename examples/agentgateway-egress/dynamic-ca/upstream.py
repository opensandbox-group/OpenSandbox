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

"""Minimal stdlib-only HTTPS upstream build service for dynamicCa verification."""

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import ssl
import sys
import urllib.parse


def log_json(obj: dict) -> None:
    print(json.dumps(obj, sort_keys=True), flush=True)


def run_upstream(cert_path: str, key_path: str) -> None:
    expected_key = os.environ.get("UPSTREAM_EXPECTED_API_KEY", "").strip()
    if not expected_key:
        raise SystemExit("UPSTREAM_EXPECTED_API_KEY must be set and non-empty")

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
                and api_key == expected_key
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


if __name__ == "__main__":
    run_upstream(sys.argv[1], sys.argv[2])
