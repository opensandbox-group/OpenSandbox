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

"""Unit tests for the mesh-compat egress policy verdict mitm addon."""

from __future__ import annotations

import http.server
import importlib.util
import json
import os
import sys
import threading
import types
import unittest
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
            "OPENSANDBOX_EGRESS_RULES",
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


class PolicyVerdictLoadTest(unittest.TestCase):
    def test_inert_without_mesh_compat(self) -> None:
        rules = json.dumps({"defaultAction": "deny"})
        module = _load_module({"OPENSANDBOX_EGRESS_RULES": rules})
        server = _dial(module, "203.0.113.9", 443)
        self.assertIsNone(server.error)

    def test_invalid_rules_env_fails_closed_to_default_deny(self) -> None:
        module = _load_module(
            {"OPENSANDBOX_EGRESS_MESH_COMPAT": "true", "OPENSANDBOX_EGRESS_RULES": "{not json"}
        )
        server = _dial(module, "203.0.113.9", 443)
        self.assertIsNotNone(server.error)

    def test_empty_rules_env_is_default_deny(self) -> None:
        module = _load_module({"OPENSANDBOX_EGRESS_MESH_COMPAT": "true"})
        server = _dial(module, "203.0.113.9", 443)
        self.assertIsNotNone(server.error)


class PolicyVerdictSemanticsTest(unittest.TestCase):
    def _module(self, policy: dict) -> Any:
        return _load_module(
            {
                "OPENSANDBOX_EGRESS_MESH_COMPAT": "true",
                "OPENSANDBOX_EGRESS_RULES": json.dumps(policy),
            }
        )

    def test_denied_ip_refused_even_under_default_allow(self) -> None:
        module = self._module(
            {"defaultAction": "allow", "egress": [{"action": "deny", "target": "203.0.113.9"}]}
        )
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443).error)
        self.assertIsNone(_dial(module, "203.0.113.10", 443).error)

    def test_denied_cidr_refused(self) -> None:
        module = self._module(
            {"defaultAction": "allow", "egress": [{"action": "deny", "target": "10.99.0.0/24"}]}
        )
        self.assertIsNotNone(_dial(module, "10.99.0.7", 80).error)
        self.assertIsNone(_dial(module, "10.98.0.7", 80).error)

    def test_default_deny_refuses_unmatched_dial(self) -> None:
        module = self._module(
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "198.51.100.1"}]}
        )
        self.assertIsNone(_dial(module, "198.51.100.1", 443).error)
        self.assertIsNotNone(_dial(module, "198.51.100.2", 443).error)

    def test_deny_wins_over_allow_for_ip_rules(self) -> None:
        module = self._module(
            {
                "defaultAction": "deny",
                "egress": [
                    {"action": "allow", "target": "10.0.0.0/8"},
                    {"action": "deny", "target": "10.1.2.3"},
                ],
            }
        )
        self.assertIsNone(_dial(module, "10.9.9.9", 443).error)
        self.assertIsNotNone(_dial(module, "10.1.2.3", 443).error)

    def test_sni_domain_allow_passes_under_default_deny(self) -> None:
        module = self._module(
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "*.example.com"}]}
        )
        self.assertIsNone(_dial(module, "203.0.113.9", 443, sni="api.example.com").error)
        # The apex is not covered by the wildcard (matchesDomain parity).
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443, sni="example.com").error)
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443, sni="api.evil.com").error)

    def test_sni_domain_deny_refuses_even_with_ip_allow(self) -> None:
        module = self._module(
            {
                "defaultAction": "deny",
                "egress": [
                    {"action": "allow", "target": "203.0.113.9"},
                    {"action": "deny", "target": "blocked.example.com"},
                ],
            }
        )
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443, sni="blocked.example.com").error)
        self.assertIsNone(_dial(module, "203.0.113.9", 443, sni="fine.example.com").error)

    def test_domain_rules_are_first_match(self) -> None:
        module = self._module(
            {
                "defaultAction": "deny",
                "egress": [
                    {"action": "allow", "target": "ok.example.com"},
                    {"action": "deny", "target": "*.example.com"},
                ],
            }
        )
        self.assertIsNone(_dial(module, "203.0.113.9", 443, sni="ok.example.com").error)
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443, sni="other.example.com").error)

    def test_port_scoped_rules(self) -> None:
        module = self._module(
            {
                "defaultAction": "allow",
                "egress": [{"action": "deny", "target": "203.0.113.9", "ports": [443]}],
            }
        )
        self.assertIsNotNone(_dial(module, "203.0.113.9", 443).error)
        self.assertIsNone(_dial(module, "203.0.113.9", 8443).error)

    def test_port_only_rule_applies_to_all_destinations(self) -> None:
        module = self._module(
            {"defaultAction": "deny", "egress": [{"action": "allow", "ports": [443]}]}
        )
        self.assertIsNone(_dial(module, "203.0.113.9", 443).error)
        self.assertIsNotNone(_dial(module, "203.0.113.9", 80).error)

    def test_recorded_http_host_matches_domain_rules(self) -> None:
        module = self._module(
            {"defaultAction": "deny", "egress": [{"action": "allow", "target": "web.example.com"}]}
        )
        flow = types.SimpleNamespace(
            client_conn=types.SimpleNamespace(id="client-80"),
            request=types.SimpleNamespace(pretty_host="web.example.com"),
        )
        module.requestheaders(flow)
        self.assertIsNone(_dial(module, "203.0.113.9", 80, client_id="client-80").error)
        # Another client without a recorded host stays default-denied.
        self.assertIsNotNone(_dial(module, "203.0.113.9", 80, client_id="client-81").error)
        module.client_disconnected(types.SimpleNamespace(id="client-80"))
        self.assertIsNotNone(_dial(module, "203.0.113.9", 80, client_id="client-80").error)

    def test_ipv4_mapped_dial_matches_v4_rule(self) -> None:
        module = self._module(
            {"defaultAction": "allow", "egress": [{"action": "deny", "target": "203.0.113.9"}]}
        )
        self.assertIsNotNone(_dial(module, "::ffff:203.0.113.9", 443).error)

    def test_non_tcp_dial_is_ignored(self) -> None:
        module = self._module({"defaultAction": "deny"})
        server = types.SimpleNamespace(
            address=("203.0.113.9", 443), transport_protocol="udp", error=None
        )
        module.server_connect(
            types.SimpleNamespace(server=server, client=types.SimpleNamespace(sni=None, id="c"))
        )
        self.assertIsNone(server.error)


class _PolicyHandler(http.server.BaseHTTPRequestHandler):
    policy_payload: dict = {}
    seen_headers: list[dict[str, str]] = []
    status = 200

    def do_GET(self) -> None:  # noqa: N802 (http.server API)
        type(self).seen_headers.append({k: v for k, v in self.headers.items()})
        body = json.dumps(type(self).policy_payload).encode("utf-8")
        self.send_response(type(self).status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args) -> None:
        pass


class PolicyVerdictRefreshTest(unittest.TestCase):
    def setUp(self) -> None:
        _PolicyHandler.policy_payload = {}
        _PolicyHandler.seen_headers = []
        _PolicyHandler.status = 200
        self.server = http.server.HTTPServer(("127.0.0.1", 0), _PolicyHandler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.server.server_close)
        self.port = self.server.server_address[1]

    def _module(self, extra_env: dict[str, str] | None = None) -> Any:
        env = {
            "OPENSANDBOX_EGRESS_MESH_COMPAT": "true",
            "OPENSANDBOX_EGRESS_RULES": json.dumps({"defaultAction": "deny"}),
            "OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}",
        }
        if extra_env:
            env.update(extra_env)
        return _load_module(env)

    def test_refresh_applies_runtime_policy_update(self) -> None:
        module = self._module()
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)
        _PolicyHandler.policy_payload = {
            "status": "ok",
            "policy": {
                "defaultAction": "deny",
                "egress": [{"action": "allow", "target": "198.51.100.7"}],
            },
        }
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}"}
        ):
            self.assertTrue(module._refresh_once())
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)
        self.assertIsNotNone(_dial(module, "198.51.100.8", 443).error)

    def test_refresh_sends_auth_token_header(self) -> None:
        module = self._module({"OPENSANDBOX_EGRESS_TOKEN": "secret-token"})
        _PolicyHandler.policy_payload = {"status": "ok", "policy": {"defaultAction": "allow"}}
        with mock.patch.dict(
            os.environ,
            {
                "OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}",
                "OPENSANDBOX_EGRESS_TOKEN": "secret-token",
            },
        ):
            self.assertTrue(module._refresh_once())
        self.assertTrue(_PolicyHandler.seen_headers)
        # urllib normalizes header capitalization on the wire; the Go server
        # matches constants.EgressAuthTokenHeader case-insensitively.
        sent = {name.lower(): value for name, value in _PolicyHandler.seen_headers[-1].items()}
        self.assertEqual(sent.get("opensandbox-egress-auth"), "secret-token")

    def test_missing_policy_field_is_default_deny(self) -> None:
        module = self._module(
            {
                "OPENSANDBOX_EGRESS_RULES": json.dumps(
                    {"defaultAction": "allow"}
                )
            }
        )
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)
        _PolicyHandler.policy_payload = {"status": "ok", "mode": "deny_all"}
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}"}
        ):
            self.assertTrue(module._refresh_once())
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)

    def test_fetch_error_keeps_last_known_policy(self) -> None:
        module = self._module(
            {
                "OPENSANDBOX_EGRESS_RULES": json.dumps(
                    {
                        "defaultAction": "deny",
                        "egress": [{"action": "allow", "target": "198.51.100.7"}],
                    }
                )
            }
        )
        # Point the refresh at a closed port: the env-seeded policy must survive.
        closed = http.server.HTTPServer(("127.0.0.1", 0), _PolicyHandler)
        closed_port = closed.server_address[1]
        closed.server_close()
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{closed_port}"}
        ):
            self.assertFalse(module._refresh_once())
        self.assertIsNone(_dial(module, "198.51.100.7", 443).error)
        self.assertIsNotNone(_dial(module, "198.51.100.8", 443).error)

    def test_invalid_refresh_payload_keeps_last_known_policy(self) -> None:
        module = self._module()
        _PolicyHandler.policy_payload = {
            "status": "ok",
            "policy": {"defaultAction": "sideways"},
        }
        with mock.patch.dict(
            os.environ, {"OPENSANDBOX_EGRESS_HTTP_ADDR": f"127.0.0.1:{self.port}"}
        ):
            self.assertFalse(module._refresh_once())
        self.assertIsNotNone(_dial(module, "198.51.100.7", 443).error)


if __name__ == "__main__":
    unittest.main()
