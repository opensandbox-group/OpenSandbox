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

"""Secret-free HTTPS client helper mounted inside sandbox containers."""

import http.client
import json
import socket
import ssl
import sys
import urllib.parse


def log_json(obj: dict) -> None:
    print(json.dumps(obj, sort_keys=True), flush=True)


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
    if mode == "client":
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
