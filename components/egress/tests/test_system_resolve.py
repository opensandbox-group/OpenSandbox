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

"""OSEP-0025 T3b: exchange binding resolve integration in the system addon.

Covers the addon side of the `_resolve` contract: injection via
delete-then-set, fail-closed matrix (407 buffered / kill streamed, never
pass-through), per-request redaction + by-name suppression, static-path
byte-for-byte behavior inside exchange vaults, the concurrency semaphore,
event-loop responsiveness during slow resolves, and pull-mode H2.
"""

from __future__ import annotations

import asyncio
import hashlib
import importlib.util
import json
import os
import sys
import threading
import time
import types
import unittest.mock as mock
from pathlib import Path
from typing import Any
from unittest import TestCase, main
from urllib.parse import quote, quote_plus

MITMSCRIPTS = Path(__file__).resolve().parents[1] / "mitmscripts"

HOST = "code.example.com"
BINDING = "internal-api"
SECRET = 'tok"en secret'
SECOND_SECRET = "sig-1"


class _Log:
    def __init__(self) -> None:
        self.messages: list[str] = []

    def warn(self, message: str) -> None:
        self.messages.append(message)

    def info(self, message: str) -> None:
        self.messages.append(message)


class _Headers:
    def __init__(self, values: dict[str, str] | None = None) -> None:
        self._values: dict[str, str] = dict(values or {})

    def get(self, name: str, default: str = "") -> str:
        for key, value in self._values.items():
            if key.lower() == name.lower():
                return value
        return default

    def items(self, multi: bool = False) -> list[tuple[str, str]]:
        # Dict-backed: combined and multi views coincide.
        return list(self._values.items())

    def __getitem__(self, name: str) -> str:
        for key, value in self._values.items():
            if key.lower() == name.lower():
                return value
        raise KeyError(name)

    def __setitem__(self, name: str, value: str) -> None:
        # mitmproxy Headers replaces every same-name field.
        for key in list(self._values):
            if key.lower() == name.lower():
                del self._values[key]
        self._values[name] = value

    def __contains__(self, name: str) -> bool:
        return any(key.lower() == name.lower() for key in self._values)

    def __delitem__(self, name: str) -> None:
        matched = [key for key in self._values if key.lower() == name.lower()]
        if not matched:
            raise KeyError(name)
        for key in matched:
            del self._values[key]


class _RepeatedHeaders:
    """Repeated and case-variant field lines in wire order, like mitmproxy's
    ``items(multi=True)``; the default view comma-folds them."""

    def __init__(self, items: list[tuple[str, str]]) -> None:
        self._items = list(items)

    def items(self, multi: bool = False) -> list[tuple[str, str]]:
        if multi:
            return list(self._items)
        combined: dict[str, str] = {}
        for key, value in self._items:
            combined[key.lower()] = (
                f"{combined[key.lower()]}, {value}"
                if key.lower() in combined
                else value
            )
        return list(combined.items())

    def __contains__(self, name: str) -> bool:
        lowered = name.lower()
        return any(key.lower() == lowered for key, _ in self._items)

    def __getitem__(self, name: str) -> str:
        lowered = name.lower()
        for key, value in self._items:
            if key.lower() == lowered:
                return value
        raise KeyError(name)

    def get(self, name: str, default: str = "") -> str:
        try:
            return self[name]
        except KeyError:
            return default

    def __setitem__(self, name: str, value: str) -> None:
        # Like mitmproxy: setting a field replaces every line of that name.
        if name in self:
            del self[name]
        self._items.append((name, value))

    def __delitem__(self, name: str) -> None:
        lowered = name.lower()
        self._items = [
            (key, value) for key, value in self._items if key.lower() != lowered
        ]


class _Request:
    def __init__(self) -> None:
        self.pretty_host = HOST
        self.host = HOST
        self.port = 443
        self.scheme = "https"
        self.method = "GET"
        self.path = "/api/v8/projects"
        self.headers = _Headers()
        self.raw_content: bytes | None = None
        self.content = b""
        self.stream = False
        self.http_version = "HTTP/1.1"


class _ClientConn:
    def __init__(self, sni: str | None = HOST) -> None:
        self.sni = sni
        self.peername = ("10.1.2.3", 40000)


class _Response:
    def __init__(self) -> None:
        self.headers = _Headers({"content-type": "application/json"})
        self.stream = False
        self.status_code = 200


class _Flow:
    def __init__(self, sni: str | None = HOST) -> None:
        self.request = _Request()
        self.response = None
        self.metadata: dict[str, Any] = {}
        self.client_conn = _ClientConn(sni)
        self.error = None
        self.live = True
        self.killable = True
        self.killed = False

    def kill(self) -> None:
        self.killed = True
        self.error = "Killed"
        self.live = False
        self.killable = False


def _load_system_module() -> Any:
    mitmproxy = types.ModuleType("mitmproxy")
    mitmproxy.ctx = types.SimpleNamespace(
        log=_Log(), options=types.SimpleNamespace(ignore_hosts=[], ssl_insecure=False)
    )

    def _make_response(
        status: int, body: bytes = b"", headers: dict | None = None
    ) -> _Response:
        response = _Response()
        response.status_code = status
        if headers:
            response.headers = _Headers(headers)
        return response

    mitmproxy.http = types.SimpleNamespace(
        HTTPFlow=object, Response=types.SimpleNamespace(make=_make_response)
    )
    mitmproxy_tls = types.ModuleType("mitmproxy.tls")
    mitmproxy_tls.ClientHelloData = object
    with mock.patch.dict(
        sys.modules, {"mitmproxy": mitmproxy, "mitmproxy.tls": mitmproxy_tls}
    ):
        spec = importlib.util.spec_from_file_location(
            "opensandbox_egress_system_resolve_test", MITMSCRIPTS / "system.py"
        )
        assert spec is not None and spec.loader is not None
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
    return module


def _exchange_binding(host: str = HOST) -> dict[str, Any]:
    return {
        "name": BINDING,
        "match": {
            "schemes": ["https"],
            "hosts": [host],
            "methods": ["GET"],
            "paths": ["/api/v8/*"],
        },
        "headers": [],
        "substitutions": [],
        "exchange": {"credential": "spi-signer"},
    }


def _static_binding() -> dict[str, Any]:
    return {
        "name": "gitlab-api",
        "match": {
            "schemes": ["https"],
            "hosts": [HOST],
            "methods": ["GET"],
            "paths": ["/api/v8/*"],
        },
        "headers": [{"name": "Private-Token", "value": "static-secret"}],
        "substitutions": [],
    }


def _exchange_vault(system: Any, *, static: bool = False) -> Any:
    bindings = [_exchange_binding()]
    if static:
        bindings = [_static_binding(), _exchange_binding("other.example.com")]
    return system.ActiveVault(12, bindings, ["static-secret"] if static else [])


def _parsed_decision(
    *,
    revision: int = 12,
    binding: str = BINDING,
    headers: list[tuple[str, str]] | None = None,
    redactions: list[str] | None = None,
    suppress: set[str] | None = None,
) -> dict[str, Any]:
    if headers is None:
        headers = [("authorization", SECRET), ("x-signature", SECOND_SECRET)]
    return {
        "revision": revision,
        "binding": binding,
        "headers": [{"name": name, "value": value} for name, value in headers],
        "redactions": redactions if redactions is not None else [SECRET, SECOND_SECRET],
        "suppressHeaders": sorted(suppress)
        if suppress is not None
        else ["authorization", "x-signature"],
    }


class _ScriptedResponse:
    def __init__(self, status: int, body: bytes = b"") -> None:
        self.status = status
        self._body = body
        self.amt: int | None = None

    def read(self, amt: int | None = None) -> bytes:
        # Mirror http.client bounded reads: never buffer beyond amt.
        self.amt = amt
        return self._body if amt is None else self._body[:amt]

    def getheader(self, name: str) -> str | None:
        return None


class ExchangeResolveTest(TestCase):
    def setUp(self) -> None:
        self.system = _load_system_module()
        self.log: _Log = self.system.ctx.log
        env = mock.patch.dict(os.environ)
        env.start()
        self.addCleanup(env.stop)
        for name in (
            self.system.CREDENTIAL_RESOLVER_TIMEOUT_ENV,
            self.system.CREDENTIAL_RESOLVER_MAX_CONCURRENCY_ENV,
            self.system.CREDENTIAL_RESOLVER_ISOLATION_ENV,
            self.system.CREDENTIAL_PROXY_SOCKET_ENV,
            "OPENSANDBOX_EGRESS_PROFILE",
        ):
            os.environ.pop(name, None)

    def _install_vault(self, *, static: bool = False, host: str = HOST) -> Any:
        if static:
            vault = _exchange_vault(self.system, static=True)
        else:
            vault = self.system.ActiveVault(12, [_exchange_binding(host)], [])
        self.system._load_active_vault = lambda _client_ip=None: vault
        return vault

    def _install_transport(self, behavior: Any) -> list[tuple[Any, ...]]:
        calls: list[tuple[Any, ...]] = []
        lock = threading.Lock()

        def transport(socket_path: str, timeout: float, path: str, payload: dict):
            with lock:
                calls.append((socket_path, timeout, path, payload))
            return behavior(payload)

        self.system._resolve_exchange_http = transport
        return calls

    def _decision_transport(self) -> list[tuple[Any, ...]]:
        return self._install_transport(lambda payload: _parsed_decision())

    def _digest_request(self) -> _Flow:
        binding = _exchange_binding()
        binding["match"]["methods"] = ["POST"]
        binding["exchange"]["bodyDigest"] = "sha256"
        vault = self.system.ActiveVault(12, [binding], [])
        self.system._load_active_vault = lambda _client_ip=None: vault
        flow = _Flow()
        flow.request.method = "POST"
        return flow

    def test_body_digest_resolves_only_after_buffering_exact_bytes(self) -> None:
        for body in (b"", b"\x00\xff\x80" * 64, b"x" * self.system.MAX_DIGEST_BODY_BYTES):
            with self.subTest(length=len(body)):
                flow = self._digest_request()
                if body:
                    flow.request.headers["Content-Length"] = str(len(body))
                calls = self._decision_transport()
                asyncio.run(self.system.requestheaders(flow))
                self.assertEqual([], calls)
                self.assertNotIn("authorization", flow.request.headers)

                flow.request.raw_content = body
                asyncio.run(self.system.request(flow))

                frame = calls[0][3]["request"]
                self.assertEqual(hashlib.sha256(body).hexdigest(), frame["bodySha256"])
                self.assertEqual(
                    {"scheme", "host", "port", "method", "path", "headers", "bodySha256"},
                    set(frame),
                )
                self.assertEqual(body, flow.request.raw_content)
                self.assertEqual(SECRET, flow.request.headers["authorization"])
                self.assertIsNone(flow.response)

    def test_h2_end_stream_bodyless_get_and_delete_resolve_body_digest(self) -> None:
        binding = _exchange_binding()
        binding["match"]["methods"] = ["GET", "DELETE"]
        binding["exchange"]["bodyDigest"] = "sha256"
        vault = self.system.ActiveVault(12, [binding], [])
        self.system._load_active_vault = lambda _client_ip=None: vault

        for method, mark_via_attr in (("GET", True), ("DELETE", False)):
            with self.subTest(method=method):
                self.system.ctx.options.scripts = []
                flow = _Flow()
                flow.request.method = method
                flow.request.http_version = "HTTP/2.0"
                if mark_via_attr:
                    setattr(flow.request, self.system.REQUEST_H2_END_STREAM_ATTR, True)
                else:
                    flow.metadata[self.system.FLOW_H2_END_STREAM_KEY] = True
                calls = self._decision_transport()

                asyncio.run(self.system.requestheaders(flow))
                self.assertFalse(flow.killed)
                self.assertEqual([], calls)
                self.assertIn(self.system.FLOW_BODY_RESOLVE_KEY, flow.metadata)

                flow.request.raw_content = b""
                asyncio.run(self.system.request(flow))

                self.assertFalse(flow.killed)
                self.assertIsNone(flow.response)
                frame = calls[0][3]["request"]
                self.assertEqual(hashlib.sha256(b"").hexdigest(), frame["bodySha256"])
                self.assertEqual(SECRET, flow.request.headers["authorization"])

    def test_body_digest_rejects_unbounded_requests_before_resolution(self) -> None:
        for kind in ("chunked", "oversized", "streaming", "h2_unknown", "custom_script"):
            with self.subTest(kind=kind):
                flow = self._digest_request()
                self.system.ctx.options.scripts = []
                if kind == "chunked":
                    flow.request.headers["Transfer-Encoding"] = "chunked"
                elif kind == "oversized":
                    flow.request.headers["Content-Length"] = str(
                        self.system.MAX_DIGEST_BODY_BYTES + 1
                    )
                elif kind == "streaming":
                    flow.request.stream = True
                elif kind == "h2_unknown":
                    flow.request.http_version = "HTTP/2.0"
                else:
                    self.system.ctx.options.scripts = ["/custom/body-addon.py"]
                calls = self._decision_transport()

                asyncio.run(self.system.requestheaders(flow))

                self.assertTrue(flow.killed)
                self.assertEqual([], calls)
                self.assertNotIn(self.system.FLOW_BODY_RESOLVE_KEY, flow.metadata)

    def test_body_digest_rejects_missing_body_or_length_mismatch(self) -> None:
        for body in (None, b"short"):
            with self.subTest(body=body):
                flow = self._digest_request()
                flow.request.headers["Content-Length"] = "7"
                calls = self._decision_transport()
                asyncio.run(self.system.requestheaders(flow))
                flow.request.raw_content = body

                asyncio.run(self.system.request(flow))

                self.assertEqual([], calls)
                self.assertEqual(407, flow.response.status_code)
                self.assertNotIn("authorization", flow.request.headers)

    # -- happy path -------------------------------------------------------

    def test_happy_path_injects_resolved_headers(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.headers["Authorization"] = "client-side-token"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(1, len(calls))
        socket_path, timeout, path, payload = calls[0]
        self.assertEqual(
            self.system.DEFAULT_CREDENTIAL_PROXY_SOCKET, socket_path
        )
        # End-to-end deadline: the socket timeout is the budget remaining
        # after semaphore/executor queueing, so never more than 2.25s.
        self.assertLessEqual(timeout, 2.25)
        self.assertGreater(timeout, 2.0)
        self.assertEqual(self.system.CREDENTIAL_RESOLVE_PATH, path)
        self.assertEqual(
            {
                "binding": BINDING,
                "sni": HOST,
                "request": {
                    "scheme": "https",
                    "host": HOST,
                    "port": 443,
                    "method": "GET",
                    "path": "/api/v8/projects",
                    "headers": {"authorization": "client-side-token"},
                },
            },
            payload,
        )
        # Delete-then-set: the resolved value replaced the client's own header.
        self.assertEqual(SECRET, flow.request.headers["authorization"])
        self.assertEqual(SECOND_SECRET, flow.request.headers["x-signature"])
        self.assertFalse(flow.killed)
        self.assertIsNone(flow.response)
        self.assertNotIn(self.system.FLOW_REJECTION_KEY, flow.metadata)
        self.assertEqual(_exchange_binding(), flow.metadata[self.system.FLOW_BINDING_KEY])
        self.assertEqual(
            ["authorization", "x-signature"],
            flow.metadata[self.system.FLOW_VAULT_SUPPRESS_KEY],
        )
        redactions = flow.metadata[self.system.FLOW_REDACTIONS_KEY]
        self.assertIn(SECRET, redactions)
        self.assertIn(quote(SECRET, safe=""), redactions)
        self.assertIn(quote_plus(SECRET, safe=""), redactions)
        self.assertIn(json.dumps(SECRET)[1:-1], redactions)
        self.assertTrue(
            any(
                "exchange=1" in message and f"binding={BINDING}" in message
                for message in self.log.messages
            )
        )
        self.assertFalse(any(SECRET in message for message in self.log.messages))

    def test_resolve_request_path_keeps_query(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.path = "/api/v8/projects?cursor=zzz"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(
            "/api/v8/projects?cursor=zzz", calls[0][3]["request"]["path"]
        )

    # -- forwarded request headers ----------------------------------------

    def test_resolve_forwards_filtered_request_headers(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.headers["X-ACS-Action"] = "CreateDeployment"
        flow.request.headers["content-type"] = "application/json"
        flow.request.headers["Content-MD5"] = "abc="
        # Structural / hop-by-hop fields never cross the resolve boundary.
        flow.request.headers["Host"] = "code.example.com"
        flow.request.headers["Content-Length"] = "12"
        flow.request.headers["Connection"] = "keep-alive"
        flow.request.headers["Keep-Alive"] = "timeout=5"
        flow.request.headers["Transfer-Encoding"] = "chunked"
        flow.request.headers["X-Empty"] = ""

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(
            {
                "x-acs-action": "CreateDeployment",
                "content-type": "application/json",
                "content-md5": "abc=",
            },
            calls[0][3]["request"]["headers"],
        )

    def test_resolve_request_header_duplicates_fail_closed(self) -> None:
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        # The payload carries one value per identity while mitmproxy forwards
        # every field line upstream: a resolver signature over either value
        # would fail against the reconstructed wire form.
        flow = _Flow()
        flow.request.headers = _RepeatedHeaders(
            [("X-Amz-Meta-Tag", "first"), ("x-amz-meta-tag", "second")]
        )

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)

        # Identical duplicates are just as unreconstructable.
        calls = self._install_transport(lambda payload: _parsed_decision())
        flow = _Flow()
        flow.request.headers = _RepeatedHeaders(
            [("X-Double", "a"), ("x-double", "a")]
        )

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)

    def test_resolve_request_joins_http2_cookie_crumbs(self) -> None:
        # HTTP/2 and HTTP/3 clients may split Cookie into one field line per
        # pair (RFC 9113 8.2.3). The destination joins them with "; ", and so
        # does mitmproxy when it forwards to an HTTP/1 upstream, empty lines
        # included, so that joined value is what the resolver can bind to.
        cases = [
            (
                [("cookie", "a=1"), ("x-acs-action", "Run"), ("cookie", "b=2")],
                "a=1; b=2",
            ),
            ([("cookie", "a=1"), ("cookie", "")], "a=1; "),
        ]
        for version in ("HTTP/2.0", "HTTP/3"):
            for lines, cookie in cases:
                with self.subTest(version=version, cookie=cookie):
                    self._install_vault()
                    calls = self._decision_transport()
                    flow = _Flow()
                    flow.request.http_version = version
                    flow.request.headers = _RepeatedHeaders(lines)

                    asyncio.run(self.system.requestheaders(flow))

                    self.assertEqual(1, len(calls))
                    headers = calls[0][3]["request"]["headers"]
                    self.assertEqual(cookie, headers["cookie"])
                    # The request goes on with the resolved credential.
                    self.assertEqual(SECRET, flow.request.headers["authorization"])
                    self.assertFalse(flow.killed)
                    self.assertIsNone(flow.response)

    def test_resolve_request_http1_repeated_cookie_fails_closed(self) -> None:
        # HTTP/1 allows a single Cookie line (RFC 6265 5.4), and mitmproxy
        # forwards repeated ones as they are, so there is no one form to sign.
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        flow = _Flow()
        flow.request.headers = _RepeatedHeaders([("Cookie", "a=1"), ("cookie", "b=2")])

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)

    def test_resolve_request_joined_cookie_over_value_budget_fails_closed(self) -> None:
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        half = self.system.MAX_RESOLVE_REQUEST_HEADER_VALUE_BYTES // 2
        flow = _Flow()
        flow.request.http_version = "HTTP/2.0"
        flow.request.headers = _RepeatedHeaders(
            [("cookie", "a=" + "v" * half), ("cookie", "b=" + "v" * half)]
        )

        asyncio.run(self.system.requestheaders(flow))

        # Each crumb fits, the joined value does not. An HTTP/2 body may be
        # streamed, so the denial kills the flow instead of answering 407.
        self.assertEqual([], calls)
        self.assertTrue(flow.killed)

    def test_resolve_request_header_denylist_duplicates_pass(self) -> None:
        # Structural fields never reach the resolver, so their repetition
        # cannot create a signature mismatch.
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.headers = _RepeatedHeaders(
            [("Connection", "keep-alive"), ("connection", "close")]
        )

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(1, len(calls))
        self.assertNotIn("connection", calls[0][3]["request"]["headers"])

    def test_resolve_request_header_over_count_fails_closed(self) -> None:
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        flow = _Flow()
        for i in range(self.system.MAX_RESOLVE_REQUEST_HEADERS + 1):
            flow.request.headers[f"x-h{i}"] = "v"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)
        self.assertNotIn("authorization", flow.request.headers)

    def test_resolve_request_header_over_value_budget_fails_closed(self) -> None:
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        flow = _Flow()
        flow.request.headers["X-Big"] = "v" * (
            self.system.MAX_RESOLVE_REQUEST_HEADER_VALUE_BYTES + 1
        )

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)

    def test_resolve_request_header_count_cap_admits_boundary(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        for i in range(self.system.MAX_RESOLVE_REQUEST_HEADERS):
            flow.request.headers[f"x-h{i}"] = "v"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(
            self.system.MAX_RESOLVE_REQUEST_HEADERS,
            len(calls[0][3]["request"]["headers"]),
        )

    def test_resolve_payload_over_aggregate_budget_fails_closed(self) -> None:
        # Passes the per-value and count caps, but the serialized payload
        # exceeds the endpoint's 64KiB bound: classified locally, not http_400.
        self._install_vault()
        calls = self._install_transport(lambda payload: _parsed_decision())
        flow = _Flow()
        for i in range(9):
            flow.request.headers[f"x-h{i}"] = "v" * 8000

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual(407, flow.response.status_code)

    def test_resolve_payload_under_aggregate_budget_resolves(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        for i in range(4):
            flow.request.headers[f"x-h{i}"] = "v" * 8000

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(1, len(calls))
        self.assertEqual(
            4, len(calls[0][3]["request"]["headers"])
        )
        self.assertFalse(flow.killed)
        self.assertIsNone(flow.response)

    def test_fast_sandbox_mode_appends_client_ip(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        self.system._set_fast_sandbox_mode(True)
        self.addCleanup(self.system._set_fast_sandbox_mode, False)
        flow = _Flow()

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(
            f"{self.system.CREDENTIAL_RESOLVE_PATH}?clientIp=10.1.2.3", calls[0][2]
        )

    # -- fail-closed matrix -------------------------------------------------

    def test_fail_closed_matrix_buffered(self) -> None:
        self._install_vault()
        cases = {
            "transport-down": ConnectionRefusedError("no socket"),
            "go-504-timeout": self.system.CredentialResolveError("http_504"),
            "go-503-unavailable": self.system.CredentialResolveError("http_503"),
            "go-409-invalidated": self.system.CredentialResolveError("http_409"),
            "invalid-response": self.system.CredentialResolveError("invalid_response"),
            "unexpected": RuntimeError("boom"),
        }
        for name, failure in cases.items():
            with self.subTest(name=name):
                calls = self._install_transport(lambda payload: (_ for _ in ()).throw(failure))
                flow = _Flow()
                flow.request.headers["Content-Length"] = "0"

                asyncio.run(self.system.requestheaders(flow))

                self.assertEqual(1, len(calls))
                self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
                self.assertEqual(407, flow.response.status_code)
                self.assertFalse(flow.killed)
                # No pass-through: nothing was injected.
                self.assertNotIn("authorization", flow.request.headers)
                self.assertNotIn(self.system.FLOW_BINDING_KEY, flow.metadata)
                self.assertTrue(
                    any(
                        "exchange resolve failed" in message
                        and f"binding={BINDING}" in message
                        for message in self.log.messages
                    )
                )
                self.assertFalse(any(SECRET in message for message in self.log.messages))

    def test_fail_closed_matrix_streamed_kills(self) -> None:
        self._install_vault()
        for name, configure in (
            ("body-stream-flag", lambda flow: setattr(flow.request, "stream", True)),
            ("transfer-encoding", lambda flow: flow.request.headers.__setitem__(
                "transfer-encoding", "chunked"
            )),
            ("h2-without-content-length", lambda flow: setattr(
                flow.request, "http_version", "HTTP/2.0"
            )),
        ):
            with self.subTest(name=name):
                self._install_transport(
                    lambda payload: (_ for _ in ()).throw(
                        self.system.CredentialResolveError("http_504")
                    )
                )
                flow = _Flow()
                configure(flow)

                asyncio.run(self.system.requestheaders(flow))

                self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
                self.assertTrue(flow.killed)
                self.assertIsNone(flow.response)
                self.assertNotIn("authorization", flow.request.headers)

    def test_failure_does_not_pollute_next_request(self) -> None:
        self._install_vault()
        outcomes: list[Any] = [
            self.system.CredentialResolveError("transport"),
            _parsed_decision(),
        ]
        calls = self._install_transport(
            lambda payload: (_ for _ in ()).throw(outcomes.pop(0))
            if isinstance(outcomes[0], Exception)
            else outcomes.pop(0)
        )
        first = _Flow()
        first.request.headers["Content-Length"] = "0"
        second = _Flow()
        second.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(first))
        asyncio.run(self.system.requestheaders(second))

        self.assertEqual(2, len(calls))
        self.assertEqual(407, first.response.status_code)
        self.assertIsNone(second.response)
        self.assertEqual(SECRET, second.request.headers["authorization"])

    def test_missing_sni_fails_closed_without_rpc(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow(sni=None)
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, flow.response.status_code)

    def test_ambiguous_paths_rejected_before_rpc(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        for name, path in (
            ("dot-segments", "/api/v8/../v9/projects"),
            ("encoded-boundary-crossing", "/api/v8/%2e%2e/v9/projects"),
        ):
            with self.subTest(name=name):
                flow = _Flow()
                flow.request.path = path
                flow.request.headers["Content-Length"] = "0"

                asyncio.run(self.system.requestheaders(flow))

                self.assertEqual([], calls)
                self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
                self.assertEqual(403, flow.response.status_code)

    # -- redaction and suppression ------------------------------------------

    def test_response_suppression_and_by_value_redaction(self) -> None:
        self._install_vault()
        # Redactions deliberately miss every variant; the addon must
        # re-derive them (R9).
        self._install_transport(
            lambda payload: _parsed_decision(redactions=[SECRET, SECOND_SECRET])
        )
        flow = _Flow()
        asyncio.run(self.system.requestheaders(flow))
        flow.response = _Response()
        flow.response.headers = _Headers(
            {
                "content-type": "application/json",
                "Authorization": SECRET,
                "x-signature": SECOND_SECRET,
                "x-echo": f"wrapped {SECRET}",
                "x-url-echo": quote(SECRET, safe=""),
                "x-form-echo": quote_plus(SECRET, safe=""),
                "x-json-echo": json.dumps(SECRET)[1:-1],
                "x-clean": "no-secret-here",
            }
        )

        self.system.responseheaders(flow)

        headers = flow.response.headers
        self.assertNotIn("authorization", headers)
        self.assertNotIn("x-signature", headers)
        self.assertEqual("wrapped [REDACTED]", headers["x-echo"])
        self.assertEqual("[REDACTED]", headers["x-url-echo"])
        self.assertEqual("[REDACTED]", headers["x-form-echo"])
        self.assertEqual("[REDACTED]", headers["x-json-echo"])
        self.assertEqual("no-secret-here", headers["x-clean"])
        self.assertEqual("application/json", headers["content-type"])

    def test_injected_names_suppress_even_when_resolver_omits_them(self) -> None:
        self._install_vault()
        self._install_transport(
            lambda payload: _parsed_decision(
                headers=[("authorization", SECRET)], suppress=set()
            )
        )
        flow = _Flow()
        asyncio.run(self.system.requestheaders(flow))
        flow.response = _Response()
        flow.response.headers = _Headers({"authorization": SECRET})

        self.system.responseheaders(flow)

        self.assertNotIn("authorization", flow.response.headers)
        self.assertNotIn(SECRET, flow.response.headers.get("authorization", ""))

    def test_static_binding_in_exchange_vault_is_untouched(self) -> None:
        self._install_vault(static=True)
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertEqual("static-secret", flow.request.headers["Private-Token"])
        self.assertIsNone(flow.response)
        self.assertNotIn(self.system.FLOW_VAULT_SUPPRESS_KEY, flow.metadata)
        self.assertNotIn(self.system.FLOW_REJECTION_KEY, flow.metadata)

    # -- concurrency and loop responsiveness ---------------------------------

    def _enable_resolver_isolation(self, limit: str = "2") -> None:
        os.environ[self.system.CREDENTIAL_RESOLVER_MAX_CONCURRENCY_ENV] = limit
        os.environ[self.system.CREDENTIAL_RESOLVER_ISOLATION_ENV] = "1"
        self.system._set_fast_sandbox_mode(True)

    def test_semaphore_bounds_concurrent_resolves(self) -> None:
        os.environ[self.system.CREDENTIAL_RESOLVER_MAX_CONCURRENCY_ENV] = "2"
        self._install_vault()
        state = {"in_flight": 0, "max_in_flight": 0}
        lock = threading.Lock()

        def behavior(payload: dict) -> dict:
            with lock:
                state["in_flight"] += 1
                state["max_in_flight"] = max(state["max_in_flight"], state["in_flight"])
            time.sleep(0.12)
            with lock:
                state["in_flight"] -= 1
            return _parsed_decision()

        calls = self._install_transport(behavior)
        flows = [_Flow() for _ in range(4)]

        async def main() -> None:
            await asyncio.gather(*(self.system.requestheaders(f) for f in flows))

        asyncio.run(main())

        self.assertEqual(4, len(calls))
        self.assertLessEqual(state["max_in_flight"], 2)
        for flow in flows:
            self.assertEqual(SECRET, flow.request.headers["authorization"])

    def test_fast_sandbox_saturated_resolver_leaves_room_for_healthy_rpc(self) -> None:
        self._enable_resolver_isolation()
        vault = self._install_vault()
        vault.bindings[0]["match"]["paths"] = ["/api/v8/slow"]
        vault.bindings[0]["exchange"]["resolverKey"] = "a" * 64
        healthy_binding = _exchange_binding()
        healthy_binding["match"]["paths"] = ["/api/v8/healthy"]
        healthy_binding["exchange"]["resolverKey"] = "b" * 64
        vault.bindings.append(healthy_binding)

        first, queued, healthy = _Flow(), _Flow(), _Flow()
        first.request.path = queued.request.path = "/api/v8/slow"
        healthy.request.path = "/api/v8/healthy"
        release = threading.Event()

        async def main() -> None:
            loop = asyncio.get_running_loop()
            entered = asyncio.Event()

            def behavior(payload: dict) -> dict:
                if payload["request"]["path"] == "/api/v8/slow":
                    loop.call_soon_threadsafe(entered.set)
                    release.wait(5)
                return _parsed_decision()

            calls = self._install_transport(behavior)
            first_task = asyncio.create_task(self.system.requestheaders(first))
            queued_task = None
            healthy_task = None
            try:
                await asyncio.wait_for(entered.wait(), timeout=2)
                queued_task = asyncio.create_task(self.system.requestheaders(queued))
                # Let the second X request reach admission before Y arrives.
                await asyncio.sleep(0)
                healthy_task = asyncio.create_task(self.system.requestheaders(healthy))
                await asyncio.wait((healthy_task,), timeout=0.5)
                self.assertEqual(
                    SECRET, healthy.request.headers.get("authorization"),
                    "Y must finish before X is released",
                )
                self.assertFalse(first_task.done())
                self.assertFalse(queued_task.done())
                self.assertEqual(
                    ["/api/v8/slow", "/api/v8/healthy"],
                    [call[3]["request"]["path"] for call in calls],
                )
            finally:
                release.set()
                await first_task
                if queued_task is not None:
                    await queued_task
                if healthy_task is not None:
                    await healthy_task

        asyncio.run(main())
        self.assertEqual(SECRET, queued.request.headers["authorization"])

    def test_fast_sandbox_groups_use_resolver_quota_only_with_a_common_key(self) -> None:
        self._enable_resolver_isolation()
        resolve = self.system._resolve_exchange_bindings
        first_key = "a" * 64
        bindings = [_exchange_binding() for _ in range(3)]
        for index, binding in enumerate(bindings):
            binding["name"] = f"exchange-{index}"
            binding["exchange"]["resolverKey"] = first_key
        vault = self.system.ActiveVault(12, bindings, [])
        self.system._load_active_vault = lambda _client_ip=None: vault

        async def run_group(*, unclassified: bool) -> None:
            loop = asyncio.get_running_loop()
            entered = asyncio.Event()
            release = threading.Event()

            def behavior(payload: dict) -> dict:
                loop.call_soon_threadsafe(entered.set)
                release.wait(5)
                return {"decisions": [
                    _parsed_decision(
                        binding=name, headers=[(f"x-token-{i}", SECRET)],
                        redactions=[SECRET], suppress={f"x-token-{i}"},
                    )
                    for i, name in enumerate(payload["bindings"])
                ]}

            self._install_transport(behavior)
            flow = _Flow()
            task = asyncio.create_task(resolve(flow, vault, bindings, [0, 1, 2], HOST))
            limiter = self.system._resolve_limiter(unclassified=unclassified)
            try:
                await asyncio.wait_for(entered.wait(), timeout=2)
                self.assertEqual(1, limiter.active)
                self.assertEqual({} if unclassified else {first_key: 1}, limiter.resolvers)
            finally:
                release.set()
                await task
            self.assertEqual(SECRET, flow.request.headers["x-token-2"])
            self.assertEqual({}, limiter.resolvers)

        asyncio.run(run_group(unclassified=False))
        bindings[2]["exchange"]["resolverKey"] = "b" * 64
        asyncio.run(run_group(unclassified=True))
        del bindings[2]["exchange"]["resolverKey"]
        asyncio.run(run_group(unclassified=True))

    def test_stalled_mixed_groups_leave_capacity_for_an_independent_resolver(self) -> None:
        self._enable_resolver_isolation()
        resolve = self.system._resolve_exchange_bindings
        slow = _exchange_binding()
        slow["name"] = "slow"
        slow["exchange"]["resolverKey"] = "a" * 64
        healthy = _exchange_binding()
        healthy["name"] = "healthy"
        healthy["exchange"]["resolverKey"] = "b" * 64
        bindings = [slow, healthy]
        vault = self.system.ActiveVault(12, bindings, [])
        release = threading.Event()

        async def main() -> None:
            loop = asyncio.get_running_loop()
            entered: asyncio.Queue[str] = asyncio.Queue()

            def behavior(payload: dict) -> dict:
                path = payload["request"]["path"]
                if path != "/api/v8/independent":
                    loop.call_soon_threadsafe(entered.put_nowait, path)
                    release.wait(5)
                if "bindings" in payload:
                    return {"decisions": [
                        _parsed_decision(binding="slow"),
                        _parsed_decision(
                            binding="healthy", headers=[("x-token", SECRET)],
                            suppress={"x-token"},
                        ),
                    ]}
                return _parsed_decision(binding=payload["binding"])

            self._install_transport(behavior)

            async def request(flow: _Flow, path: str, indices: list[int]) -> None:
                flow.request.path = path
                matched = [bindings[index] for index in indices]
                await resolve(flow, vault, matched, list(range(len(matched))), HOST)

            group_flows = [_Flow(), _Flow()]
            tasks = []
            try:
                for index, flow in enumerate(group_flows):
                    path = f"/api/v8/mixed-{index}"
                    tasks.append(asyncio.create_task(request(flow, path, [0, 1])))
                    self.assertEqual(path, await asyncio.wait_for(entered.get(), 1))
                tasks.append(asyncio.create_task(request(_Flow(), "/api/v8/slow", [0])))
                self.assertEqual("/api/v8/slow", await asyncio.wait_for(entered.get(), 1))

                independent = _Flow()
                await asyncio.wait_for(request(independent, "/api/v8/independent", [1]), 1)
                self.assertEqual(SECRET, independent.request.headers["authorization"])
                self.assertTrue(all(not task.done() for task in tasks))
                for flow in group_flows:
                    self.assertNotIn("authorization", flow.request.headers)
                    self.assertNotIn("x-token", flow.request.headers)
            finally:
                release.set()
                await asyncio.gather(*tasks)
            for flow in group_flows:
                self.assertEqual(SECRET, flow.request.headers["authorization"])
                self.assertEqual(SECRET, flow.request.headers["x-token"])

        asyncio.run(main())

    def test_batch_cancellation_and_timeout_do_not_dispatch_waiters(self) -> None:
        self._enable_resolver_isolation("32")
        key = "a" * 64

        async def main() -> None:
            limiter = self.system._resolve_limiter()
            deadline = time.monotonic() + 5
            for _ in range(31):
                await limiter.acquire(key, deadline)
            with mock.patch.object(limiter, "_dispatch", wraps=limiter._dispatch) as dispatch:
                expiry = time.monotonic() + 0.5
                cancelled = [
                    asyncio.create_task(limiter.acquire(key, deadline)) for _ in range(1000)
                ]
                expiring = [
                    asyncio.create_task(limiter.acquire(key, expiry)) for _ in range(1000)
                ]
                await asyncio.sleep(0)
                self.assertEqual(2000, len(limiter.waiters))
                for task in cancelled:
                    task.cancel()

                healthy_deadline = time.monotonic() + 2
                self._decision_transport()
                result = await self.system._call_resolve(
                    "/unused.sock", "/unused", {}, "b" * 64, healthy_deadline
                )
                self.assertEqual(_parsed_decision(), result)
                results = await asyncio.gather(*cancelled, *expiring, return_exceptions=True)
                self.assertTrue(all(
                    isinstance(err, asyncio.CancelledError) for err in results[:1000]
                ))
                self.assertTrue(all(
                    isinstance(err, self.system.CredentialResolveError) and str(err) == "deadline"
                    for err in results[1000:]
                ))
                dispatch.assert_called_once()  # Only the healthy RPC released a slot.
                self.assertEqual({}, limiter.waiters)
                self.assertEqual({key: 31}, limiter.resolvers)
            for _ in range(31):
                limiter.release(key)

        asyncio.run(main())

    def test_fast_sandbox_default_allows_concurrent_calls_to_same_resolver(self) -> None:
        os.environ[self.system.CREDENTIAL_RESOLVER_MAX_CONCURRENCY_ENV] = "2"
        self.system._set_fast_sandbox_mode(True)
        self._install_vault().bindings[0]["exchange"]["resolverKey"] = "b" * 64

        def behavior(_payload: dict) -> dict:
            time.sleep(1.2)
            return _parsed_decision()

        calls = self._install_transport(behavior)
        flows = [_Flow(), _Flow()]

        async def main() -> None:
            await asyncio.gather(*(self.system.requestheaders(flow) for flow in flows))

        asyncio.run(main())
        self.assertEqual(2, len(calls))
        for flow in flows:
            self.assertEqual(SECRET, flow.request.headers["authorization"])

    def test_cancelled_fast_sandbox_rpc_holds_slots_until_transport_ends(self) -> None:
        self._enable_resolver_isolation()
        vault = self._install_vault()
        key = "a" * 64
        vault.bindings[0]["exchange"]["resolverKey"] = key
        release = threading.Event()

        async def main() -> None:
            loop = asyncio.get_running_loop()
            entered = asyncio.Event()

            def behavior(payload: dict) -> dict:
                loop.call_soon_threadsafe(entered.set)
                release.wait(5)
                return _parsed_decision()

            calls = self._install_transport(behavior)
            running = asyncio.create_task(self.system.requestheaders(_Flow()))
            try:
                await asyncio.wait_for(entered.wait(), timeout=2)
                limiter = self.system._resolve_limiter()
                running.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await running
                self.assertEqual(1, limiter.active)
                self.assertEqual({key: 1}, limiter.resolvers)
                queued = asyncio.create_task(self.system.requestheaders(_Flow()))
                await asyncio.sleep(0)
                self.assertEqual(1, len(limiter.waiters))
                queued.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await queued
                self.assertEqual(1, limiter.active)
                self.assertEqual({key: 1}, limiter.resolvers)
                self.assertEqual({}, limiter.waiters)
                self.assertEqual(1, len(calls))
            finally:
                release.set()

            retry = _Flow()
            await asyncio.wait_for(self.system.requestheaders(retry), timeout=2)
            self.assertEqual(SECRET, retry.request.headers["authorization"])
            self.assertEqual(2, len(calls))
            self.assertEqual({}, limiter.resolvers)
            self.assertEqual(0, limiter.active)

        asyncio.run(main())

    def test_slow_resolve_does_not_block_event_loop(self) -> None:
        self._install_vault()

        def behavior(payload: dict) -> dict:
            time.sleep(0.3)
            return _parsed_decision()

        self._install_transport(behavior)
        flow = _Flow()
        ticks: list[int] = []

        async def main() -> None:
            task = asyncio.ensure_future(self.system.requestheaders(flow))
            deadline = time.monotonic() + 0.15
            while not task.done() and time.monotonic() < deadline:
                await asyncio.sleep(0.02)
                ticks.append(len(ticks))
            self.assertFalse(task.done())
            await asyncio.wait_for(task, timeout=2)

        asyncio.run(main())

        self.assertGreaterEqual(len(ticks), 3)
        self.assertEqual(SECRET, flow.request.headers["authorization"])

    # -- pull-mode H2 ---------------------------------------------------------

    def test_h2_pull_mode_resolves_and_uses_connection_sni(self) -> None:
        self._install_vault(host="authority.example.com")
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.http_version = "HTTP/2.0"
        flow.request.pretty_host = "authority.example.com"
        flow.request.host = "authority.example.com"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual("authority.example.com", calls[0][3]["request"]["host"])
        self.assertEqual(HOST, calls[0][3]["sni"])
        self.assertEqual(SECRET, flow.request.headers["authorization"])

    def test_h2_failure_without_content_length_kills(self) -> None:
        self._install_vault()
        self._install_transport(
            lambda payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("http_409")
            )
        )
        flow = _Flow()
        flow.request.http_version = "HTTP/2.0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertTrue(flow.killed)
        self.assertIsNone(flow.response)
        self.assertNotIn("authorization", flow.request.headers)

    def test_h2_failure_with_content_length_is_buffered_407(self) -> None:
        self._install_vault()
        self._install_transport(
            lambda payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("http_409")
            )
        )
        flow = _Flow()
        flow.request.http_version = "HTTP/2.0"
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertFalse(flow.killed)
        self.assertEqual(407, flow.response.status_code)

    def test_h2_end_stream_failure_without_content_length_is_buffered_407(self) -> None:
        self._install_vault()
        self._install_transport(
            lambda payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("http_409")
            )
        )
        flow = _Flow()
        flow.request.http_version = "HTTP/2.0"
        setattr(flow.request, self.system.REQUEST_H2_END_STREAM_ATTR, True)

        asyncio.run(self.system.requestheaders(flow))

        self.assertFalse(flow.killed)
        self.assertIsNotNone(flow.response)
        self.assertEqual(407, flow.response.status_code)

    # -- timeout budget derivation ---------------------------------------------

    def test_timeout_budget_follows_env(self) -> None:
        self._install_vault()
        cases = {
            "": 2.25,
            "5": 5.25,
            " 7 ": 7.25,
            "+3": 3.25,
            "0": 2.25,
            "121": 2.25,
            "abc": 2.25,
            "2.5": 2.25,
        }
        for value, expected in cases.items():
            with self.subTest(value=value):
                os.environ[self.system.CREDENTIAL_RESOLVER_TIMEOUT_ENV] = value
                calls = self._decision_transport()
                flow = _Flow()

                asyncio.run(self.system.requestheaders(flow))

                timeout = calls[0][1]
                self.assertLessEqual(timeout, expected)
                self.assertGreater(timeout, expected - 0.25)

    def test_queued_resolves_fail_within_deadline(self) -> None:
        os.environ[self.system.CREDENTIAL_RESOLVER_MAX_CONCURRENCY_ENV] = "1"
        self._install_vault()
        self.system._resolve_budget_seconds = mock.Mock(side_effect=[5, 0.1])
        release = threading.Event()
        first, second = _Flow(), _Flow()

        async def main() -> None:
            loop = asyncio.get_running_loop()
            entered = asyncio.Event()

            def behavior(payload: dict) -> dict:
                loop.call_soon_threadsafe(entered.set)
                release.wait(5)
                return _parsed_decision()

            calls = self._install_transport(behavior)
            holder = asyncio.create_task(self.system.requestheaders(first))
            waiter = None
            try:
                await asyncio.wait_for(entered.wait(), timeout=2)
                waiter = asyncio.create_task(self.system.requestheaders(second))
                await asyncio.wait((waiter,), timeout=0.5)
                self.assertTrue(waiter.done(), "the queued request must return at its own deadline")
                await waiter
                self.assertFalse(holder.done(), "the holder must still be blocked")
                self.assertEqual(1, len(calls))
            finally:
                release.set()
                await holder
                if waiter is not None:
                    await waiter

        asyncio.run(main())

        self.assertEqual(SECRET, first.request.headers["authorization"])
        self.assertTrue(second.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, second.response.status_code)
        self.assertNotIn("authorization", second.request.headers)
        self.assertTrue(
            any("reason=deadline" in message for message in self.log.messages)
        )

    # -- transport wire format ---------------------------------------------------

    def test_transport_wire_format_and_error_statuses(self) -> None:
        self._install_vault()
        decisions: list[_ScriptedResponse] = [
            _ScriptedResponse(200, json.dumps(_parsed_decision()).encode("utf-8")),
            _ScriptedResponse(409, b"captured binding replaced"),
        ]
        requests: list[tuple[str, str, bytes | None, dict[str, str]]] = []

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(self, method, path, body=None, headers=None) -> None:
                requests.append((method, path, body, dict(headers or {})))

            def getresponse(self) -> _ScriptedResponse:
                return decisions.pop(0)

            def close(self) -> None:
                pass

        self.system.UnixSocketHTTPConnection = FakeConnection

        flow = _Flow()
        asyncio.run(self.system.requestheaders(flow))
        method, path, body, headers = requests[0]
        self.assertEqual("POST", method)
        self.assertEqual(self.system.CREDENTIAL_RESOLVE_PATH, path)
        self.assertEqual("application/json", headers["Content-Type"])
        self.assertEqual(
            {
                "binding": BINDING,
                "sni": HOST,
                "request": {
                    "scheme": "https",
                    "host": HOST,
                    "port": 443,
                    "method": "GET",
                    "path": "/api/v8/projects",
                    "headers": {},
                },
            },
            json.loads(body.decode("utf-8")),
        )
        self.assertEqual(SECRET, flow.request.headers["authorization"])

        second = _Flow()
        second.request.headers["Content-Length"] = "0"
        asyncio.run(self.system.requestheaders(second))
        self.assertEqual(407, second.response.status_code)

    def test_transport_read_is_bounded_before_size_check(self) -> None:
        self._install_vault()
        limit = self.system.MAX_RESOLVE_RESPONSE_BYTES
        scripted = _ScriptedResponse(200, b"x" * (limit + 1))

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(self, method, path, body=None, headers=None) -> None:
                pass

            def getresponse(self) -> _ScriptedResponse:
                return scripted

            def close(self) -> None:
                pass

        self.system.UnixSocketHTTPConnection = FakeConnection
        flow = _Flow()
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        # The read itself is bounded; oversized bodies never buffer beyond
        # the cap.
        self.assertEqual(limit + 1, scripted.amt)
        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, flow.response.status_code)
        self.assertNotIn("authorization", flow.request.headers)

    def test_parse_resolve_response_rejects_malformed_bodies(self) -> None:
        parse = self.system._parse_resolve_response
        error = self.system.CredentialResolveError
        valid = json.dumps(_parsed_decision()).encode("utf-8")
        self.assertEqual(
            {"authorization", "x-signature"}, parse(valid, BINDING)["suppressHeaders"]
        )
        broken: dict[str, Any] = {
            "oversize": b"x" * (self.system.MAX_RESOLVE_RESPONSE_BYTES + 1),
            "not-json": b"<html>",
            "missing-field": json.dumps(
                {k: v for k, v in _parsed_decision().items() if k != "redactions"}
            ).encode("utf-8"),
            "extra-field": json.dumps(
                {**_parsed_decision(), "extra": 1}
            ).encode("utf-8"),
            "binding-mismatch": json.dumps(_parsed_decision(binding="other")).encode(
                "utf-8"
            ),
            "bad-revision": json.dumps(_parsed_decision(revision=0)).encode("utf-8"),
            "reserved-injected-name": json.dumps(
                _parsed_decision(headers=[("content-length", "9")])
            ).encode("utf-8"),
            "empty-value": json.dumps(
                _parsed_decision(headers=[("authorization", "")])
            ).encode("utf-8"),
            "reserved-suppress-name": json.dumps(
                _parsed_decision(suppress={"transfer-encoding"})
            ).encode("utf-8"),
            "header-extra-field": json.dumps(
                {
                    **_parsed_decision(),
                    "headers": [{"name": "authorization", "value": SECRET, "n": 1}],
                }
            ).encode("utf-8"),
            "redaction-not-string": json.dumps(
                _parsed_decision(redactions=[7])
            ).encode("utf-8"),
        }
        for name, raw in broken.items():
            with self.subTest(name=name):
                with self.assertRaises(error):
                    parse(raw, BINDING)

    # -- defensive branches ----------------------------------------------------

    def test_live_mode_exchange_without_admission_fails_closed(self) -> None:
        self._install_vault()
        calls = self._decision_transport()
        flow = _Flow()
        flow.request.headers["Content-Length"] = "0"

        deferred = self.system._apply_vault_binding(
            flow, _exchange_vault(self.system), live=object()
        )

        asyncio.run(deferred)
        self.assertEqual([], calls)
        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, flow.response.status_code)

    def test_static_lookup_failure_still_503(self) -> None:
        def raise_lookup(_client_ip=None):
            raise self.system.ActiveVaultLookupError("active vault lookup failed")

        self.system._load_active_vault = raise_lookup
        flow = _Flow()
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(503, flow.response.status_code)

    # -- additive / layered binding composition -------------------------------

    def test_wildcard_exchange_composes_with_exact_static_binding(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET", "POST"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        callback_static = {
            "name": "callback-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["POST"],
                "paths": ["/v1/callbacks/*"],
            },
            "headers": [{"name": "X-Runtime-Credential", "value": "runtime-secret"}],
            "substitutions": [],
        }
        vault = self.system.ActiveVault(
            15, [wildcard_exchange, callback_static], ["runtime-secret"]
        )
        self.system._load_active_vault = lambda _client_ip=None: vault
        def group_or_single_transport(payload: dict[str, Any]) -> dict[str, Any]:
            if "bindings" in payload:
                return {
                    "decisions": [
                        _parsed_decision(
                            revision=15,
                            binding=name,
                            headers=[
                                ("x-workload-identity", "wl-token"),
                                ("x-attestation", "att-sig"),
                            ],
                            redactions=["wl-token", "att-sig"],
                            suppress={"x-workload-identity", "x-attestation"},
                        )
                        for name in payload["bindings"]
                    ]
                }
            return _parsed_decision(
                revision=15,
                binding=payload["binding"],
                headers=[
                    ("x-workload-identity", "wl-token"),
                    ("x-attestation", "att-sig"),
                ],
                redactions=["wl-token", "att-sig"],
                suppress={"x-workload-identity", "x-attestation"},
            )

        calls = self._install_transport(group_or_single_transport)

        # Request matching both exact static and wildcard exchange receives both layers.
        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.method = "POST"
        flow.request.path = "/v1/callbacks/complete"
        flow.request.headers["X-Client-Trace"] = "trace-1"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(1, len(calls))
        self.assertEqual(["workload-exchange"], calls[0][3]["bindings"])
        self.assertEqual(["callback-static"], calls[0][3]["siblingBindings"])
        # Static secret must never leak into the exchange resolver request.
        self.assertEqual(
            {"x-client-trace": "trace-1"}, calls[0][3]["request"]["headers"]
        )
        self.assertEqual("runtime-secret", flow.request.headers["X-Runtime-Credential"])
        self.assertEqual("wl-token", flow.request.headers["x-workload-identity"])
        self.assertEqual("att-sig", flow.request.headers["x-attestation"])
        self.assertFalse(flow.killed)
        self.assertIsNone(flow.response)
        self.assertEqual(
            ["callback-static", "workload-exchange"],
            [b["name"] for b in flow.metadata[self.system.FLOW_BINDINGS_KEY]],
        )

        # Response redaction covers both static and exchange secrets; exchange headers suppressed.
        flow.response = _Response()
        flow.response.headers = _Headers(
            {
                "content-type": "application/json",
                "X-Workload-Identity": "wl-token",
                "x-attestation": "att-sig",
                "x-echo": "static=runtime-secret dynamic=wl-token sig=att-sig",
            }
        )
        self.system.responseheaders(flow)

        self.assertNotIn("x-workload-identity", flow.response.headers)
        self.assertNotIn("x-attestation", flow.response.headers)
        self.assertEqual(
            "static=[REDACTED] dynamic=[REDACTED] sig=[REDACTED]",
            flow.response.headers["x-echo"],
        )

        # Applied log lists both binding names and revision without leaking secrets.
        logs = "\n".join(self.log.messages)
        self.assertIn(
            "applied binding=callback-static,workload-exchange revision=15", logs
        )
        self.assertIn("exchange=1", logs)
        self.assertNotIn("runtime-secret", logs)
        self.assertNotIn("wl-token", logs)

        # Other *.internal.example.com hosts still receive only the exchange layer.
        other = _Flow(sni="other.internal.example.com")
        other.request.pretty_host = "other.internal.example.com"
        other.request.host = "other.internal.example.com"
        other.request.method = "GET"
        other.request.path = "/v1/health"
        asyncio.run(self.system.requestheaders(other))

        self.assertEqual(2, len(calls))
        self.assertEqual("wl-token", other.request.headers["x-workload-identity"])
        self.assertNotIn("X-Runtime-Credential", other.request.headers)

    def test_exchange_and_static_header_collision_fails_closed(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["POST"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        callback_static = {
            "name": "callback-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["POST"],
                "paths": ["/v1/callbacks/*"],
            },
            "headers": [{"name": "X-Runtime-Credential", "value": "runtime-secret"}],
            "substitutions": [],
        }
        vault = self.system.ActiveVault(
            16, [wildcard_exchange, callback_static], ["runtime-secret"]
        )
        self.system._load_active_vault = lambda _client_ip=None: vault
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=16,
                        binding=name,
                        headers=[("x-runtime-credential", "exchange-clobber")],
                        redactions=["exchange-clobber"],
                        suppress={"x-runtime-credential"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )

        for streamed in (False, True):
            with self.subTest(streamed=streamed):
                flow = _Flow(sni="api.internal.example.com")
                flow.request.pretty_host = "api.internal.example.com"
                flow.request.host = "api.internal.example.com"
                flow.request.method = "POST"
                flow.request.path = "/v1/callbacks/complete"
                flow.request.stream = streamed
                if not streamed:
                    flow.request.headers["Content-Length"] = "0"

                asyncio.run(self.system.requestheaders(flow))

                self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
                self.assertNotIn("X-Runtime-Credential", flow.request.headers)
                self.assertNotIn("x-runtime-credential", flow.request.headers)
                self.assertNotIn(self.system.FLOW_BINDING_KEY, flow.metadata)
                self.assertNotIn(self.system.FLOW_BINDINGS_KEY, flow.metadata)
                if streamed:
                    self.assertTrue(flow.killed)
                    self.assertIsNone(flow.response)
                else:
                    self.assertEqual(403, flow.response.status_code)

    def test_exchange_resolve_failure_escapes_control_chars_in_binding_name(self) -> None:
        forged = (
            "x\ncredential proxy: exchange resolve failed binding=other "
            "reason=forged subject=s-victim"
        )
        binding = {
            "name": forged,
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        vault = self.system.ActiveVault(17, [binding], [], subject="s-attacker")
        self.system._load_active_vault = lambda _client_ip=None: vault
        self._install_transport(
            lambda _payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("resolver\nforged")
            )
        )

        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.method = "GET"
        flow.request.path = "/v1/items"
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, flow.response.status_code)
        self.assertEqual(1, len(self.log.messages))
        msg = self.log.messages[0]
        self.assertNotIn("\n", msg)
        self.assertNotIn("\r", msg)
        self.assertIn(r"x\ncredential proxy:", msg)
        self.assertIn(r"reason=resolver\nforged", msg)
        self.assertIn("subject=s-attacker", msg)

    def test_exchange_failure_prevents_static_injection_atomically(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        static = {
            "name": "git-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["git.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [{"name": "Private-Token", "value": "git-secret"}],
            "substitutions": [],
        }
        vault = self.system.ActiveVault(17, [wildcard_exchange, static], ["git-secret"])
        self.system._load_active_vault = lambda _client_ip=None: vault
        self._install_transport(
            lambda payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("http_504")
            )
        )

        flow = _Flow(sni="git.internal.example.com")
        flow.request.pretty_host = "git.internal.example.com"
        flow.request.host = "git.internal.example.com"
        flow.request.path = "/org/repo"
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers)
        self.assertNotIn(self.system.FLOW_BINDING_KEY, flow.metadata)

    def test_multiple_exchange_bindings_compose_and_reject_collisions(self) -> None:
        b1 = {
            "name": "platform-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "platform-signer"},
        }
        b2 = {
            "name": "service-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/v1/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "service-signer"},
        }
        vault = self.system.ActiveVault(18, [b1, b2], [])
        self.system._load_active_vault = lambda _client_ip=None: vault

        # Disjoint resolved headers compose cleanly in one grouped RPC.
        def disjoint(payload: dict[str, Any]) -> dict[str, Any]:
            decisions = []
            for name in payload["bindings"]:
                if name == "platform-exchange":
                    decisions.append(
                        _parsed_decision(
                            revision=18,
                            binding="platform-exchange",
                            headers=[("x-workload-id", "wl-1")],
                            redactions=["wl-1"],
                            suppress={"x-workload-id"},
                        )
                    )
                else:
                    decisions.append(
                        _parsed_decision(
                            revision=18,
                            binding="service-exchange",
                            headers=[("authorization", "Bearer svc-1")],
                            redactions=["svc-1", "Bearer svc-1"],
                            suppress={"authorization"},
                        )
                    )
            return {"decisions": decisions}

        calls = self._install_transport(disjoint)
        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.path = "/v1/data"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual(1, len(calls))
        self.assertEqual(["service-exchange", "platform-exchange"], calls[0][3]["bindings"])
        self.assertNotIn("siblingBindings", calls[0][3])
        self.assertEqual("wl-1", flow.request.headers["x-workload-id"])
        self.assertEqual("Bearer svc-1", flow.request.headers["authorization"])
        self.assertEqual(
            ["authorization", "x-workload-id"],
            flow.metadata[self.system.FLOW_VAULT_SUPPRESS_KEY],
        )
        self.assertIn("wl-1", flow.metadata[self.system.FLOW_REDACTIONS_KEY])
        self.assertIn("svc-1", flow.metadata[self.system.FLOW_REDACTIONS_KEY])

        # Colliding resolved headers fail closed without injecting either.
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=18,
                        binding=name,
                        headers=[("Authorization", f"Bearer {name}")],
                        redactions=[f"Bearer {name}"],
                        suppress={"authorization"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )
        colliding = _Flow(sni="api.internal.example.com")
        colliding.request.pretty_host = "api.internal.example.com"
        colliding.request.host = "api.internal.example.com"
        colliding.request.path = "/v1/data"
        colliding.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(colliding))

        self.assertTrue(colliding.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(403, colliding.response.status_code)
        self.assertNotIn("authorization", colliding.request.headers)

    def test_exchange_composes_with_static_body_substitution(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["POST"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        body_static = {
            "name": "body-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["POST"],
                "paths": ["/v1/token"],
            },
            "headers": [],
            "substitutions": [
                {"placeholder": "__client_secret__", "value": "body-secret", "in": ["body"]}
            ],
        }
        vault = self.system.ActiveVault(
            19, [wildcard_exchange, body_static], ["__client_secret__", "body-secret"]
        )
        self.system._load_active_vault = lambda _client_ip=None: vault
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=19,
                        binding=name,
                        headers=[("x-workload-id", "wl-secret")],
                        redactions=["wl-secret"],
                        suppress={"x-workload-id"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )
        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.method = "POST"
        flow.request.path = "/v1/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"secret":"__client_secret__"}'

        asyncio.run(self.system.requestheaders(flow))
        self.system.request(flow)

        self.assertEqual("wl-secret", flow.request.headers["x-workload-id"])
        self.assertEqual(
            {"secret": "body-secret"}, json.loads(flow.request.content.decode("utf-8"))
        )
        flow.response = _Response()
        flow.response.headers = _Headers({"x-echo": "wl-secret and body-secret"})
        self.system.responseheaders(flow)
        self.assertEqual(
            "[REDACTED] and [REDACTED]", flow.response.headers["x-echo"]
        )

    def test_group_resolve_recheck_handles_static_sibling_race_and_unrelated_mutation(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        static_v1 = {
            "name": "callback-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/v1/*"],
            },
            "headers": [{"name": "X-Runtime", "value": "old-secret"}],
            "substitutions": [],
        }
        static_v2 = {
            **static_v1,
            "headers": [{"name": "X-Runtime", "value": "new-secret"}],
        }
        initial_vault = self.system.ActiveVault(
            21, [wildcard_exchange, static_v1], ["old-secret"], subject="s-sbx-1"
        )
        # Case 1: revision advanced due to an unrelated mutation -> sibling static unchanged -> allowed.
        unrelated_vault = self.system.ActiveVault(
            22, [wildcard_exchange, static_v1], ["old-secret"], subject="s-sbx-1"
        )
        snapshots = iter([initial_vault, unrelated_vault])
        self.system._load_active_vault = lambda _client_ip=None: next(snapshots)
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=22,
                        binding=name,
                        headers=[("x-workload-id", "wl-1")],
                        redactions=["wl-1"],
                        suppress={"x-workload-id"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )
        ok_flow = _Flow(sni="api.internal.example.com")
        ok_flow.request.pretty_host = "api.internal.example.com"
        ok_flow.request.host = "api.internal.example.com"
        ok_flow.request.path = "/v1/data"
        asyncio.run(self.system.requestheaders(ok_flow))
        self.assertFalse(ok_flow.metadata.get(self.system.FLOW_REJECTION_KEY))
        self.assertEqual("old-secret", ok_flow.request.headers["X-Runtime"])
        self.assertEqual("wl-1", ok_flow.request.headers["x-workload-id"])

        # Case 2: revision advanced and sibling static changed -> fail closed (407).
        mutated_vault = self.system.ActiveVault(
            22, [wildcard_exchange, static_v2], ["new-secret"], subject="s-sbx-1"
        )
        snapshots2 = iter([initial_vault, mutated_vault])
        self.system._load_active_vault = lambda _client_ip=None: next(snapshots2)
        stale_flow = _Flow(sni="api.internal.example.com")
        stale_flow.request.pretty_host = "api.internal.example.com"
        stale_flow.request.host = "api.internal.example.com"
        stale_flow.request.path = "/v1/data"
        stale_flow.request.headers["Content-Length"] = "0"
        asyncio.run(self.system.requestheaders(stale_flow))
        self.assertTrue(stale_flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, stale_flow.response.status_code)
        self.assertNotIn("X-Runtime", stale_flow.request.headers)
        self.assertNotIn("x-workload-id", stale_flow.request.headers)

        # Wire parser strictly validates grouped response framing and binding order.
        raw_ok = json.dumps({
            "decisions": [
                {
                    "revision": 21,
                    "binding": "b1",
                    "headers": [{"name": "x-a", "value": "va"}],
                    "redactions": ["va"],
                    "suppressHeaders": ["x-a"],
                },
                {
                    "revision": 21,
                    "binding": "b2",
                    "headers": [{"name": "x-b", "value": "vb"}],
                    "redactions": ["vb"],
                    "suppressHeaders": ["x-b"],
                },
            ]
        }).encode("utf-8")
        parsed = self.system._parse_resolve_group_response(raw_ok, ["b1", "b2"], 65536)
        self.assertEqual(2, len(parsed))
        self.assertEqual("va", parsed[0]["headers"][0]["value"])
        self.assertEqual("vb", parsed[1]["headers"][0]["value"])

        for bad_raw, names in (
            (raw_ok, ["b2", "b1"]),  # wrong binding order
            (raw_ok, ["b1"]),  # mismatched count
            (b'{"decisions":[],"extra":1}', []),  # unknown top-level field
            (b'{"wrong":[]}', ["b1"]),  # wrong top-level key
        ):
            with self.assertRaises(self.system.CredentialResolveError):
                self.system._parse_resolve_group_response(bad_raw, names, 65536)
        with self.assertRaises(self.system.CredentialResolveError):
            self.system._parse_resolve_group_response(raw_ok, ["b1", "b2"], len(raw_ok) - 1)

    def test_ambiguous_path_crossing_static_layer_rejected_before_exchange_rpc(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        callback_static = {
            "name": "callback-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/v1/callbacks/*"],
            },
            "headers": [{"name": "X-Runtime-Credential", "value": "runtime-secret"}],
            "substitutions": [],
        }
        vault = self.system.ActiveVault(
            20, [wildcard_exchange, callback_static], ["runtime-secret"]
        )
        self.system._load_active_vault = lambda _client_ip=None: vault
        calls = self._decision_transport()

        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.path = "/v1%2Fcallbacks/run"
        flow.request.headers["Content-Length"] = "0"

        asyncio.run(self.system.requestheaders(flow))

        self.assertEqual([], calls)
        self.assertTrue(flow.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("X-Runtime-Credential", flow.request.headers)

    def test_live_mode_composed_exchange_and_static_enforces_revision_fence(self) -> None:
        wildcard_exchange = {
            "name": "workload-exchange",
            "match": {
                "schemes": ["https"],
                "hosts": ["*.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/*"],
            },
            "headers": [],
            "substitutions": [],
            "exchange": {"credential": "workload-signer"},
        }
        static = {
            "name": "service-static",
            "match": {
                "schemes": ["https"],
                "hosts": ["api.internal.example.com"],
                "methods": ["GET"],
                "paths": ["/v1/*"],
            },
            "headers": [{"name": "Private-Token", "value": "svc-secret"}],
            "substitutions": [],
        }
        vault = self.system.ActiveVault(21, [wildcard_exchange, static], ["svc-secret"])
        revision = types.SimpleNamespace(
            control_generation="ctrl",
            subject_generation="subj",
            decision_epoch=3,
            vault_revision=21,
            policy_epoch=1,
            digest="deadbeef",
        )
        handle = types.SimpleNamespace(snapshot=types.SimpleNamespace(revision=revision))
        live = types.SimpleNamespace(resolve_subject_key=lambda _h: "")

        # Matching revision commits both static and exchange headers.
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=21,
                        binding=name,
                        headers=[("x-workload-id", "wl-live")],
                        redactions=["wl-live"],
                        suppress={"x-workload-id"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )
        flow = _Flow(sni="api.internal.example.com")
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.path = "/v1/ok"
        flow.metadata[self.system.FLOW_REQUEST_HANDLE_KEY] = handle

        deferred = self.system._apply_vault_binding(flow, vault, live=live)
        asyncio.run(deferred)

        self.assertEqual("svc-secret", flow.request.headers["Private-Token"])
        self.assertEqual("wl-live", flow.request.headers["x-workload-id"])

        # Mismatched revision fails closed and never injects the static header.
        self._install_transport(
            lambda payload: {
                "decisions": [
                    _parsed_decision(
                        revision=22,
                        binding=name,
                        headers=[("x-workload-id", "wl-stale")],
                        redactions=["wl-stale"],
                        suppress={"x-workload-id"},
                    )
                    for name in payload["bindings"]
                ]
            }
        )
        stale = _Flow(sni="api.internal.example.com")
        stale.request.pretty_host = "api.internal.example.com"
        stale.request.host = "api.internal.example.com"
        stale.request.path = "/v1/ok"
        stale.request.headers["Content-Length"] = "0"
        stale.metadata[self.system.FLOW_REQUEST_HANDLE_KEY] = handle

        deferred = self.system._apply_vault_binding(stale, vault, live=live)
        asyncio.run(deferred)

        self.assertTrue(stale.metadata[self.system.FLOW_REJECTION_KEY])
        self.assertEqual(407, stale.response.status_code)
        self.assertNotIn("Private-Token", stale.request.headers)
        self.assertNotIn("x-workload-id", stale.request.headers)

    def test_exchange_applied_and_failed_logs_include_subject_and_client_ip(self) -> None:
        vault = self.system.ActiveVault(
            23, [_exchange_binding()], [], subject="s-resolve-uid"
        )
        self.system._load_active_vault = lambda _client_ip=None: vault
        self._decision_transport()

        flow = _Flow()
        asyncio.run(self.system.requestheaders(flow))
        self.assertTrue(
            any(
                "applied binding=internal-api" in msg
                and "subject=s-resolve-uid client_ip=10.1.2.3" in msg
                for msg in self.log.messages
            )
        )

        self.log.messages.clear()
        self._install_transport(
            lambda payload: (_ for _ in ()).throw(
                self.system.CredentialResolveError("http_504")
            )
        )
        failed = _Flow()
        failed.request.headers["Content-Length"] = "0"
        asyncio.run(self.system.requestheaders(failed))
        self.assertTrue(
            any(
                "exchange resolve failed binding=internal-api reason=http_504" in msg
                and "subject=s-resolve-uid client_ip=10.1.2.3" in msg
                for msg in self.log.messages
            )
        )


if __name__ == "__main__":
    main()
