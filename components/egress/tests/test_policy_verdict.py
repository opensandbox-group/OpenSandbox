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

"""Unit tests for the mesh-compat egress policy verdict mitm addon.

The addon keeps no policy of its own: every upstream dial asks the Go policy
engine via GET /policy/verdict. These tests cover exactly that contract — the
request shape (identities, token), the short memoization, and the fail-closed
behavior when no verdict can be obtained."""

from __future__ import annotations

import http.server
import importlib.util
import json
import os
import sys
import threading
import types
import unittest
import urllib.parse
from pathlib import Path
from typing import Any
from unittest import mock


class _Log:
    def __init__(self) -> None:
        self.messages: list[str] = []

    def warn(self, message: str) -> None:
        self.messages.append(message)

    def info(self, message: str) -> None:
        self.messages.append(message)


def _load_module(env: dict[str, str]) -> Any:
    """Load a fresh policy_verdict module with a stub mitmproxy ctx, running
    load() under the given environment (cleared of addon-related vars first)."""
    mitmproxy = types.ModuleType("mitmproxy")
    mitmproxy.ctx = types.SimpleNamespace(log=_Log())

    path = Path(__file__).parents[1] / "mitmscripts" / "policy_verdict.py"
    spec = importlib.util.spec_from_file_location("opensandbox_egress_policy_verdict_addon", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    cleared = {
        name: ""
        for name in (
            "OPENSANDBOX_EGRESS_MESH_COMPAT",
            "OPENSANDBOX_EGRESS_TOKEN",
            "OPENSANDBOX_EGRESS_HTTP_ADDR",
        )
    }
    with mock.patch.dict(sys.modules, {"mitmproxy": mitmproxy}):
        with mock.patch.dict(os.environ, {**cleared, **env}):
            spec.loader.exec_module(module)
            module.load(None)
    return module


def _dial(module: Any, host: str, port: int, sni: str | None = None, client_id: str = "client-1"):
    server = types.SimpleNamespace(address=(host, port), transport_protocol="tcp", error=None)
    client = types.SimpleNamespace(sni=sni, id=client_id)
    module.server_connect(types.SimpleNamespace(server=server, client=client))
    return server


class _VerdictHandler(http.server.BaseHTTPRequestHandler):
    """Stub of the Go policy engine's GET /policy/verdict endpoint."""

    action = "deny"
    reason = "defaultAction (no matching rule)"
    status = 200
    raw_body: bytes | None = None
    seen_headers: list[dict[str, str]] = []
    seen_requests: list[tuple[str, dict[str, list[str]]]] = []

    def do_GET(self) -> None:  # noqa: N802 (http.server API)
        cls = type(self)
        cls.seen_headers.append({k: v for k, v in self.headers.items()})
        parsed = urllib.parse.urlsplit(self.path)
        cls.seen_requests.append((parsed.path, urllib.parse.parse_qs(parsed.query)))
        body = cls.raw_body
        if body is None:
            body = json.dumps({"action": cls.action, "reason": cls.reason}).encode("utf-8")
        self.send_response(cls.status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args) -> None:
        pass


class _VerdictServerTest(unittest.TestCase):
    def setUp(self) -> None:
        _VerdictHandler.action = "deny"
        _VerdictHandler.reason = "defaultAction (no matching rule)"
        _VerdictHandler.status = 200
        _VerdictHandler.raw_body = None
        _VerdictHandler.seen_headers = []
        _VerdictHandler.seen_requests = []
        self.server = http.server.HTTPServer(("127.0.0.1", 0), _VerdictHandler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.server.server_close)
        self.port = self.server.server_address[1]
        self.env_patch = mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}"}
        )
        self.env_patch.start()
        self.addCleanup(self.env_patch.stop)

    def _module(self, extra_env: dict[str, str] | None = None) -> Any:
        env = {
            "OPENSANDBOX_EGRESS_MESH_COMPAT": "true",
            "OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}",
        }
        if extra_env:
            env.update(extra_env)
        return _load_module(env)

    def _last_query(self) -> dict[str, list[str]]:
        self.assertTrue(_VerdictHandler.seen_requests)
        path, query = _VerdictHandler.seen_requests[-1]
        self.assertEqual(path, "/policy/verdict")
        return query


class PolicyVerdictLoadTest(_VerdictServerTest):
    def test_inert_without_mesh_compat(self) -> None:
        module = _load_module({"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}"})
        server = _dial(module, "203.0.113.9", 443)
        self.assertIsNone(server.error)
        self.assertFalse(_VerdictHandler.seen_requests, "inert addon must not call the endpoint")


class PolicyVerdictCallTest(_VerdictServerTest):
    def test_deny_verdict_refuses_dial_with_reason(self) -> None:
        module = self._module()
        _VerdictHandler.action = "deny"
        _VerdictHandler.reason = "ip rule for 203.0.113.9"
        server = _dial(module, "203.0.113.9", 443)
        self.assertIsNotNone(server.error)
        self.assertIn("ip rule for 203.0.113.9", server.error)

    def test_allow_verdict_passes_dial(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)

    def test_request_carries_ip_port_and_names(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        _dial(module, "198.51.100.7", 443, sni="api.example.com")
        query = self._last_query()
        self.assertEqual(query.get("ip"), ["198.51.100.7"])
        self.assertEqual(query.get("port"), ["443"])
        self.assertEqual(query.get("host"), ["api.example.com"])

    def test_recorded_http_host_rides_the_request(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        flow = types.SimpleNamespace(
            client_conn=types.SimpleNamespace(id="client-80"),
            request=types.SimpleNamespace(pretty_host="web.example.com"),
        )
        module.requestheaders(flow)
        _dial(module, "203.0.113.9", 80, client_id="client-80")
        self.assertEqual(self._last_query().get("host"), ["web.example.com"])
        # Disconnect drops the record; the next dial carries no name.
        module.client_disconnected(types.SimpleNamespace(id="client-80"))
        _dial(module, "203.0.113.10", 80, client_id="client-80")
        self.assertNotIn("host", self._last_query())

    def test_sni_and_recorded_host_both_sent(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        flow = types.SimpleNamespace(
            client_conn=types.SimpleNamespace(id="client-2"),
            request=types.SimpleNamespace(pretty_host="other.example.com"),
        )
        module.requestheaders(flow)
        _dial(module, "198.51.100.7", 443, sni="api.example.com", client_id="client-2")
        self.assertEqual(
            self._last_query().get("host"), ["api.example.com", "other.example.com"]
        )

    def test_hostname_dial_sends_host_without_ip(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        _dial(module, "api.example.com", 443)
        query = self._last_query()
        self.assertNotIn("ip", query)
        self.assertEqual(query.get("host"), ["api.example.com"])

    def test_ip_literal_sni_participates_as_address_only(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        _dial(module, "198.51.100.7", 443, sni="203.0.113.9")
        query = self._last_query()
        self.assertEqual(query.get("ip"), ["198.51.100.7"])
        self.assertNotIn("host", query)

    def test_auth_token_header_sent(self) -> None:
        module = self._module({"OPENSANDBOX_EGRESS_TOKEN": "secret-token"})
        _VerdictHandler.action = "allow"
        with mock.patch.dict(os.environ, {"OPENSANDBOX_EGRESS_TOKEN": "secret-token"}):
            _dial(module, "198.51.100.7", 443)
        self.assertTrue(_VerdictHandler.seen_headers)
        # urllib normalizes header capitalization on the wire; the Go server
        # matches constants.EgressAuthTokenHeader case-insensitively.
        sent = {name.lower(): value for name, value in _VerdictHandler.seen_headers[-1].items()}
        self.assertEqual(sent.get("opensandbox-egress-auth"), "secret-token")

    def test_non_tcp_dial_is_ignored(self) -> None:
        module = self._module()
        server = types.SimpleNamespace(
            address=("203.0.113.9", 443), transport_protocol="udp", error=None
        )
        module.server_connect(
            types.SimpleNamespace(server=server, client=types.SimpleNamespace(sni=None, id="c"))
        )
        self.assertIsNone(server.error)
        self.assertFalse(_VerdictHandler.seen_requests)


class PolicyVerdictCachingTest(_VerdictServerTest):
    def test_identical_tuple_served_from_cache(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        self.assertIsNone(_dial(module, "198.51.100.7", 443, sni="api.example.com").error)
        self.assertIsNone(_dial(module, "198.51.100.7", 443, sni="api.example.com").error)
        self.assertEqual(len(_VerdictHandler.seen_requests), 1, "second dial must hit the cache")
        # A different tuple is its own verdict.
        self.assertIsNone(_dial(module, "198.51.100.8", 443, sni="api.example.com").error)
        self.assertEqual(len(_VerdictHandler.seen_requests), 2)

    def test_cache_ttl_is_bounded_and_expires(self) -> None:
        module = self._module()
        self.assertLessEqual(module.CACHE_TTL_SECONDS, 5.0, "staleness bound is 5s")
        _VerdictHandler.action = "allow"
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)
        # Expire the cached verdict: the next dial asks the engine again and
        # picks up its new answer immediately.
        key, (_, action, reason) = next(iter(module._verdict_cache.items()))
        module._verdict_cache[key] = (0.0, action, reason)
        _VerdictHandler.action = "deny"
        _VerdictHandler.reason = "ip rule for 198.51.100.7"
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)
        self.assertEqual(len(_VerdictHandler.seen_requests), 2)

    def test_deny_verdicts_are_cached_too(self) -> None:
        module = self._module()
        _VerdictHandler.action = "deny"
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443).error)
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443).error)
        self.assertEqual(len(_VerdictHandler.seen_requests), 1)


class PolicyVerdictFailClosedTest(_VerdictServerTest):
    def _closed_port(self) -> int:
        probe = http.server.HTTPServer(("127.0.0.1", 0), _VerdictHandler)
        port = probe.server_address[1]
        probe.server_close()
        return port

    def test_unreachable_endpoint_fails_closed_pre_first_success(self) -> None:
        module = self._module()
        # No verdict has ever succeeded; the very first dial must already be
        # refused when the endpoint is unreachable (no first-snapshot gap).
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self._closed_port()}"}
        ):
            denied = _dial(module, "198.51.100.7", 443)
        self.assertIsNotNone(denied.error)
        self.assertIn("fail closed", denied.error)

    def test_failures_are_not_cached(self) -> None:
        module = self._module()
        _VerdictHandler.action = "allow"
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self._closed_port()}"}
        ):
            self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)
        # The endpoint is back: the identical tuple must retry, not stay denied.
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)

    def test_http_error_status_fails_closed(self) -> None:
        module = self._module()
        _VerdictHandler.status = 503
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)

    def test_unparseable_response_fails_closed(self) -> None:
        module = self._module()
        _VerdictHandler.raw_body = b"{not json"
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)

    def test_unknown_action_fails_closed(self) -> None:
        module = self._module()
        _VerdictHandler.raw_body = json.dumps({"action": "sideways"}).encode("utf-8")
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)


class PolicyVerdictLogPrefixTest(_VerdictServerTest):
    def test_denial_lines_carry_relay_prefix(self) -> None:
        module = self._module()
        _VerdictHandler.action = "deny"
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443).error)
        messages = module.ctx.log.messages
        self.assertTrue(messages)
        # Every addon line must carry the prefix the Go output relay forwards.
        self.assertTrue(all(m.startswith(module.LOG_PREFIX) for m in messages), messages)
        self.assertTrue(any("refused upstream dial" in m for m in messages))

    def test_endpoint_failure_logged_once_until_recovery(self) -> None:
        module = self._module()
        closed = http.server.HTTPServer(("127.0.0.1", 0), _VerdictHandler)
        closed_port = closed.server_address[1]
        closed.server_close()
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{closed_port}"}
        ):
            self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)
            self.assertIsNotNone(_dial(module, "198.51.100.8", 443).error)
        failures = [
            m for m in module.ctx.log.messages if "verdict request to the policy API failed" in m
        ]
        self.assertEqual(len(failures), 1, "repeated endpoint failures must not spam the log")
        _VerdictHandler.action = "allow"
        self.assertIsNone(_dial(module, "198.51.100.9", 443).error)
        self.assertTrue(any("recovered" in m for m in module.ctx.log.messages))


if __name__ == "__main__":
    unittest.main()
