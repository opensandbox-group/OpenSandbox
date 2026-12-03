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

from __future__ import annotations

import asyncio
import time
import types
import unittest
from unittest import mock

from test_mitmscripts_system import _Flow, _load_system_module


class ClosedDNSProxyTest(unittest.TestCase):
    def setUp(self) -> None:
        self.system = _load_system_module()

    def test_private_resolver_forward_reply_skips_rewrite(self) -> None:
        class Response:
            status = 200

            def read(self, _limit: int) -> bytes:
                return b'{"mode":"forward"}'

        class Connection:
            def __init__(self, _socket_path: str, timeout: float) -> None:
                self.timeout = timeout

            def request(self, method: str, path: str, body: bytes, headers: dict[str, str]) -> None:
                self.request_body = body

            def getresponse(self) -> Response:
                return Response()

            def close(self) -> None:
                pass

        with mock.patch.object(self.system, "UnixSocketHTTPConnection", Connection):
            self.assertIsNone(self.system._resolve_closed_dns_host("", 443))

    def test_tls_synthetic_target_is_resolved_after_policy_check(self) -> None:
        client = types.SimpleNamespace()
        server = types.SimpleNamespace(address=("198.18.0.1", 443))
        hello = types.SimpleNamespace(
            context=types.SimpleNamespace(client=client, server=server),
            client_hello=types.SimpleNamespace(sni="Free.Example.com"),
        )
        with mock.patch.object(self.system, "_resolve_closed_dns_host", return_value="203.0.113.7") as resolve:
            self.system.tls_clienthello(hello)
        resolve.assert_called_once_with("free.example.com", 443)
        self.assertEqual(server.address, ("203.0.113.7", 443))
        self.assertEqual(client._opensandbox_closed_dns_tls_host, "free.example.com")

    def test_forward_mode_preserves_synthetic_address_without_sni(self) -> None:
        client = types.SimpleNamespace()
        server = types.SimpleNamespace(address=("198.18.0.1", 443))
        hello = types.SimpleNamespace(
            context=types.SimpleNamespace(client=client, server=server),
            client_hello=types.SimpleNamespace(sni=None),
        )
        with mock.patch.object(self.system, "_resolve_closed_dns_host", return_value=None) as resolve:
            self.system.tls_clienthello(hello)
        resolve.assert_called_once_with("", 443)
        self.assertEqual(server.address, ("198.18.0.1", 443))
        self.assertFalse(hasattr(client, "_opensandbox_closed_dns_tls_host"))

    def test_forward_mode_preserves_http_synthetic_ip_target(self) -> None:
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace()
        flow.server_conn = types.SimpleNamespace(address=("198.18.0.1", 80), connected=False)
        flow.request.port = 80
        flow.request.scheme = "http"
        flow.request.headers["Host"] = "service.example.com"
        flow.request.headers.get_all = lambda name: [flow.request.headers.get(name)]
        flow.request.data = types.SimpleNamespace(host="198.18.0.1", authority=b"")
        original_response = flow.response
        with (
            mock.patch.object(self.system, "_resolve_closed_dns_host", return_value=None) as resolve,
            mock.patch.object(self.system, "_requestheaders_pull", return_value=None),
        ):
            self.system.requestheaders(flow)
        resolve.assert_called_once_with("service.example.com", 80)
        self.assertEqual(flow.server_conn.address, ("198.18.0.1", 80))
        self.assertEqual(flow.request.data.host, "198.18.0.1")
        self.assertIs(flow.response, original_response)
        self.assertFalse(flow.killed)

    def test_tls_synthetic_target_without_sni_is_closed(self) -> None:
        client = types.SimpleNamespace()
        server = types.SimpleNamespace(address=("198.18.0.1", 443))
        hello = types.SimpleNamespace(
            context=types.SimpleNamespace(client=client, server=server),
            client_hello=types.SimpleNamespace(sni=None),
        )
        closed = []
        module = types.SimpleNamespace(terminate_handshake=lambda target: closed.append(target))
        with mock.patch.dict("sys.modules", {"credential_bound": module}):
            self.system.tls_clienthello(hello)
        self.assertEqual(closed, [client])
        self.assertEqual(server.address, ("198.18.0.1", 443))

    def test_slow_tls_resolution_does_not_block_event_loop(self) -> None:
        client = types.SimpleNamespace()
        server = types.SimpleNamespace(address=("198.18.0.1", 443))
        hello = types.SimpleNamespace(
            context=types.SimpleNamespace(client=client, server=server),
            client_hello=types.SimpleNamespace(sni="free.example.com"),
        )

        def slow_resolution(_host: str, _port: int) -> str:
            time.sleep(0.1)
            return "203.0.113.7"

        async def check() -> None:
            with mock.patch.object(self.system, "_resolve_closed_dns_host", side_effect=slow_resolution):
                pending = asyncio.create_task(self.system.async_tls_clienthello(hello))
                await asyncio.sleep(0.01)
                self.assertFalse(pending.done(), "slow DNS lookup should be off the event loop")
                await pending

        asyncio.run(check())
        self.assertEqual(server.address, ("203.0.113.7", 443))

    def test_http_host_is_preserved_while_dial_target_changes(self) -> None:
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace()
        flow.server_conn = types.SimpleNamespace(address=("198.18.0.1", 80), connected=False)
        flow.request.port = 80
        flow.request.scheme = "http"
        flow.request.headers["Host"] = "free.example.com"
        flow.request.headers.get_all = lambda name: [flow.request.headers.get(name)]
        flow.request.data = types.SimpleNamespace(host="198.18.0.1", authority=b"")
        with (
            mock.patch.object(self.system, "_resolve_closed_dns_host", return_value="203.0.113.7") as resolve,
            mock.patch.object(self.system, "_requestheaders_pull", return_value=None),
        ):
            self.system.requestheaders(flow)
        resolve.assert_called_once_with("free.example.com", 80)
        self.assertEqual(flow.server_conn.address, ("203.0.113.7", 80))
        self.assertEqual(flow.request.data.host, "203.0.113.7")
        self.assertEqual(flow.request.headers.get("Host"), "free.example.com")

    def test_https_host_must_match_sni(self) -> None:
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(_opensandbox_closed_dns_tls_host="free.example.com")
        flow.server_conn = types.SimpleNamespace(address=("203.0.113.7", 443), connected=False)
        flow.request.headers["Host"] = "other.example.com"
        flow.request.headers.get_all = lambda name: [flow.request.headers.get(name)]
        flow.request.data = types.SimpleNamespace(host="198.18.0.1", authority=b"")
        with mock.patch.object(self.system, "_resolve_closed_dns_host") as resolve:
            self.system.requestheaders(flow)
        resolve.assert_not_called()
        self.assertEqual(flow.response.status_code, 403)

    def test_keepalive_new_host_uses_its_checked_address(self) -> None:
        class ConnectedServer:
            def __init__(self) -> None:
                self._address = ("203.0.113.7", 80)
                self.connected = True

            @property
            def address(self) -> tuple[str, int]:
                return self._address

            @address.setter
            def address(self, value: tuple[str, int]) -> None:
                if value != self._address:
                    raise RuntimeError("Cannot change server.address on open connection.")

        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(_opensandbox_closed_dns_http=True)
        flow.server_conn = ConnectedServer()
        flow.request.port = 80
        flow.request.scheme = "http"
        flow.request.headers["Host"] = "second.example.com"
        flow.request.headers.get_all = lambda name: [flow.request.headers.get(name)]
        flow.request.data = types.SimpleNamespace(host="198.18.0.1", authority=b"")
        with (
            mock.patch.object(self.system, "_resolve_closed_dns_host", return_value="203.0.113.8"),
            mock.patch.object(self.system, "_requestheaders_pull", return_value=None),
        ):
            self.system.requestheaders(flow)
        self.assertEqual(flow.server_conn.address, ("203.0.113.7", 80))
        self.assertEqual(flow.request.data.host, "203.0.113.8")


if __name__ == "__main__":
    unittest.main()
