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
import concurrent.futures
import http.server
import importlib.util
import json
import os
import socket
import socketserver
import sys
import tempfile
import threading
import time
import types
import unittest
from pathlib import Path
from typing import Any
from unittest import mock
from urllib.parse import unquote


class _Log:
    def __init__(self) -> None:
        self.messages: list[str] = []

    def warn(self, message: str) -> None:
        self.messages.append(message)

    def info(self, message: str) -> None:
        self.messages.append(message)


class _Headers:
    def __init__(self, values: dict[str, str]) -> None:
        self._values = dict(values)

    def get(self, name: str, default: str = "") -> str:
        for key, value in self._values.items():
            if key.lower() == name.lower():
                return value
        return default

    def items(self, multi: bool = False) -> list[tuple[str, str]]:
        return list(self._values.items())

    def __setitem__(self, name: str, value: str) -> None:
        self._values[name] = value

    def __contains__(self, name: str) -> bool:
        return any(key.lower() == name.lower() for key in self._values)

    def __delitem__(self, name: str) -> None:
        for key in list(self._values):
            if key.lower() == name.lower():
                del self._values[key]
                return


class _Request:
    def __init__(self) -> None:
        self.pretty_host = "code.example.com"
        self.host = "code.example.com"
        self.port = 443
        self.scheme = "https"
        self.method = "GET"
        self.path = "/api/v8/projects"
        self.headers = _Headers({})
        self.raw_content: bytes | None = None
        self.content = b""
        self.stream = False
        self.http_version = "HTTP/1.1"


class _Response:
    def __init__(self) -> None:
        self.headers = _Headers(
            {
                "content-type": "application/json",
                "x-token-echo": "secret-token",
            }
        )
        self.stream = False
        self.body = "upstream body includes secret-token"
        self.set_text_called = False

    def get_text(self, strict: bool = False) -> str:
        return self.body

    def set_text(self, value: str) -> None:
        self.set_text_called = True
        self.body = value


class _Flow:
    def __init__(self) -> None:
        self.request = _Request()
        self.response = _Response()
        self.metadata: dict[str, Any] = {}
        self.error = None
        self.live = True
        self.killable = True
        self.killed = False
        self._client_conn: Any = None

    @property
    def client_conn(self) -> Any:
        # Like an ordinary TLS client, send the request host as SNI unless a
        # test assigns the client connection itself.
        if self._client_conn is None:
            return types.SimpleNamespace(sni=self.request.host)
        return self._client_conn

    @client_conn.setter
    def client_conn(self, value: Any) -> None:
        self._client_conn = value

    def kill(self) -> None:
        self.killed = True
        self.error = "Killed"
        self.live = False
        self.killable = False


def _drive_async_hook(hook):
    """Run the async requestheaders hook synchronously, like mitmproxy."""

    def run(*args, **kwargs):
        return asyncio.run(hook(*args, **kwargs))

    return run


def _load_system_module() -> Any:
    mitmproxy = types.ModuleType("mitmproxy")
    mitmproxy.ctx = types.SimpleNamespace(
        log=_Log(), options=types.SimpleNamespace(ignore_hosts=[], ssl_insecure=False)
    )
    def _make_response(status: int, body: bytes = b"", headers: dict | None = None):
        resp = _Response()
        resp.status_code = status
        resp.body = body.decode("utf-8") if isinstance(body, bytes) else body
        if headers:
            resp.headers = _Headers(headers)
        return resp

    mitmproxy.http = types.SimpleNamespace(HTTPFlow=object, Response=types.SimpleNamespace(make=_make_response))
    mitmproxy_tls = types.ModuleType("mitmproxy.tls")
    mitmproxy_tls.ClientHelloData = object

    path = Path(__file__).parents[1] / "mitmscripts" / "system.py"
    spec = importlib.util.spec_from_file_location("opensandbox_egress_system_addon", path)
    assert spec is not None
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    # The loaded addon retains its fake context; restore real dependency modules
    # immediately so later H2 tests can import the pinned mitmproxy package.
    with mock.patch.dict(
        sys.modules, {"mitmproxy": mitmproxy, "mitmproxy.tls": mitmproxy_tls}
    ):
        spec.loader.exec_module(module)
    module._raw_requestheaders = module.requestheaders
    module.requestheaders = _drive_async_hook(module.requestheaders)
    return module


class _ScriptedVaultResponse:
    def __init__(
        self,
        status: int,
        body: bytes = b"",
        etag: str | None = None,
        read_error: Exception | None = None,
        subject: str | None = None,
    ) -> None:
        self.status = status
        self.body = body
        self.etag = etag
        self.read_error = read_error
        self.subject = subject

    def read(self) -> bytes:
        if self.read_error is not None:
            raise self.read_error
        return self.body

    def getheader(self, name: str) -> str | None:
        lowered = name.lower()
        if lowered == "etag":
            return self.etag
        if lowered == "x-opensandbox-subject":
            return self.subject
        return None


def _scripted_vault_connection(
    steps: list[_ScriptedVaultResponse | Exception],
    calls: list[tuple[str, str, dict[str, str]]],
) -> type:
    class FakeConnection:
        def __init__(self, socket_path: str, timeout: float) -> None:
            self.socket_path = socket_path
            self.timeout = timeout

        def request(
            self, method: str, path: str, headers: dict[str, str] | None = None
        ) -> None:
            calls.append((method, path, dict(headers or {})))

        def getresponse(self) -> _ScriptedVaultResponse:
            step = steps.pop(0)
            if isinstance(step, Exception):
                raise step
            return step

        def close(self) -> None:
            pass

    return FakeConnection


def _vault_payload(revision: int, value: str = "secret-token") -> bytes:
    return json.dumps(
        {
            "revision": revision,
            "bindings": [
                {
                    "name": "gitlab-api",
                    "match": {
                        "schemes": ["https"],
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/api/v8/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": value}],
                }
            ],
            "redactions": [value],
        }
    ).encode("utf-8")


class SystemAddonRedactionTest(unittest.TestCase):
    def test_load_active_vault_reads_unix_socket(self) -> None:
        system = _load_system_module()
        calls: list[tuple[str, Any, Any]] = []

        class FakeResponse:
            status = 200

            def read(self) -> bytes:
                return json.dumps(
                    {
                        "revision": 7,
                        "bindings": [
                            {
                                "name": "gitlab-api",
                                "match": {
                                    "schemes": ["https"],
                                    "hosts": ["code.example.com"],
                                    "methods": ["GET"],
                                    "paths": ["/api/v8/*"],
                                },
                                "headers": [
                                    {"name": "Private-Token", "value": "secret-token"}
                                ],
                            }
                        ],
                        "redactions": ["secret-token"],
                    }
                ).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                calls.append(("init", socket_path, timeout))

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                calls.append(("request", method, path))

            def getresponse(self) -> FakeResponse:
                calls.append(("getresponse", None, None))
                return FakeResponse()

            def close(self) -> None:
                calls.append(("close", None, None))

        old_socket = os.environ.get(system.CREDENTIAL_PROXY_SOCKET_ENV)
        old_timeout = os.environ.get(system.ACTIVE_VAULT_TIMEOUT_MS_ENV)
        old_connection = system.UnixSocketHTTPConnection
        os.environ[system.CREDENTIAL_PROXY_SOCKET_ENV] = "/tmp/active.sock"
        os.environ.pop(system.ACTIVE_VAULT_TIMEOUT_MS_ENV, None)
        system.UnixSocketHTTPConnection = FakeConnection
        try:
            vault = system._load_active_vault()
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_socket is None:
                os.environ.pop(system.CREDENTIAL_PROXY_SOCKET_ENV, None)
            else:
                os.environ[system.CREDENTIAL_PROXY_SOCKET_ENV] = old_socket
            if old_timeout is None:
                os.environ.pop(system.ACTIVE_VAULT_TIMEOUT_MS_ENV, None)
            else:
                os.environ[system.ACTIVE_VAULT_TIMEOUT_MS_ENV] = old_timeout

        self.assertIsNotNone(vault)
        assert vault is not None
        self.assertEqual(7, vault.revision)
        self.assertEqual(["secret-token"], vault.redactions)
        self.assertEqual(("init", "/tmp/active.sock", 2.0), calls[0])
        self.assertEqual(("request", "GET", system.ACTIVE_VAULT_PATH), calls[1])
        self.assertEqual(("close", None, None), calls[-1])

    def test_fast_sandbox_mode_active_vault_cache_keyed_by_client_ip(self) -> None:
        system = _load_system_module()
        requests: list[tuple[str, dict[str, str]]] = []

        class FakeResponse:
            def __init__(self, status: int) -> None:
                self.status = status

            def read(self) -> bytes:
                return json.dumps({"revision": 7, "bindings": []}).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                requests.append((path, dict(headers or {})))

            def getresponse(self) -> FakeResponse:
                return FakeResponse(200 if len(requests) in {1, 3} else 304)

            def close(self) -> None:
                pass

        old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
        old_connection = system.UnixSocketHTTPConnection
        os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
        system.UnixSocketHTTPConnection = FakeConnection
        system._vault_cache_by_ip = {}
        system._set_fast_sandbox_mode_from_env()
        try:
            first = system._load_active_vault("10.0.0.5")
            second = system._load_active_vault("10.0.0.5")
            other = system._load_active_vault("10.0.0.6")
            self.assertIs(first, second)
            self.assertIsNot(first, other)
            self.assertEqual(
                [
                    (f"{system.ACTIVE_VAULT_PATH}?clientIp=10.0.0.5", {}),
                    (
                        f"{system.ACTIVE_VAULT_PATH}?clientIp=10.0.0.5",
                        {"If-None-Match": '"7"'},
                    ),
                    (f"{system.ACTIVE_VAULT_PATH}?clientIp=10.0.0.6", {}),
                ],
                requests,
            )
            with self.assertRaises(system.ActiveVaultLookupError):
                system._load_active_vault(None)
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_profile is None:
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            else:
                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
            system._set_fast_sandbox_mode_from_env()

    def test_sidecar_mode_uses_shared_cache(self) -> None:
        system = _load_system_module()
        requests: list[dict[str, str]] = []

        class FakeResponse:
            def __init__(self, status: int) -> None:
                self.status = status

            def read(self) -> bytes:
                return json.dumps({"revision": 7, "bindings": []}).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                requests.append(dict(headers or {}))

            def getresponse(self) -> FakeResponse:
                return FakeResponse(200 if len(requests) == 1 else 304)

            def close(self) -> None:
                pass

        old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
        old_connection = system.UnixSocketHTTPConnection
        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
        system.UnixSocketHTTPConnection = FakeConnection
        system._vault_cache = None
        try:
            system._set_fast_sandbox_mode_from_env()
            first = system._load_active_vault("10.0.0.5")
            second = system._load_active_vault("10.0.0.6")
            self.assertIs(first, second)
            self.assertEqual([{}, {"If-None-Match": '"7"'}], requests)
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_profile is None:
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            else:
                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
            system._set_fast_sandbox_mode_from_env()

    def test_fast_sandbox_mode_fetch_sends_client_ip_query(self) -> None:
        system = _load_system_module()
        requests: list[str] = []

        class FakeResponse:
            status = 200

            def read(self) -> bytes:
                return json.dumps({"revision": 7, "bindings": []}).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                requests.append(path)

            def getresponse(self) -> FakeResponse:
                return FakeResponse()

            def close(self) -> None:
                pass

        old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
        old_connection = system.UnixSocketHTTPConnection
        os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
        system.UnixSocketHTTPConnection = FakeConnection
        system._vault_cache_by_ip = {}
        system._set_fast_sandbox_mode_from_env()
        try:
            system._load_active_vault("10.10.0.5")
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_profile is None:
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            else:
                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
            system._set_fast_sandbox_mode_from_env()

        # the fast-sandbox handler dispatches on clientIp; without it the request
        # is rejected with 400 and no credentials are ever injected
        self.assertEqual([f"{system.ACTIVE_VAULT_PATH}?clientIp=10.10.0.5"], requests)

    def test_sidecar_fetch_has_no_client_ip_query(self) -> None:
        system = _load_system_module()
        requests: list[str] = []

        class FakeResponse:
            status = 200

            def read(self) -> bytes:
                return json.dumps({"revision": 7, "bindings": []}).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                requests.append(path)

            def getresponse(self) -> FakeResponse:
                return FakeResponse()

            def close(self) -> None:
                pass

        old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
        old_connection = system.UnixSocketHTTPConnection
        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
        system.UnixSocketHTTPConnection = FakeConnection
        system._set_fast_sandbox_mode_from_env()
        try:
            system._load_active_vault("10.10.0.5")
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_profile is None:
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            else:
                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
            system._set_fast_sandbox_mode_from_env()

        self.assertEqual([system.ACTIVE_VAULT_PATH], requests)

    def test_fast_sandbox_vault_cache_is_bounded(self) -> None:
        system = _load_system_module()
        fetches: list[str] = []

        class FakeResponse:
            status = 200

            def read(self) -> bytes:
                return json.dumps({"revision": 7, "bindings": []}).encode("utf-8")

            def getheader(self, name: str) -> str | None:
                return '"7"' if name.lower() == "etag" else None

        class FakeConnection:
            def __init__(self, socket_path: str, timeout: float) -> None:
                pass

            def request(
                self, method: str, path: str, headers: dict[str, str] | None = None
            ) -> None:
                fetches.append("fetch")

            def getresponse(self) -> FakeResponse:
                return FakeResponse()

            def close(self) -> None:
                pass

        old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
        old_connection = system.UnixSocketHTTPConnection
        os.environ["OPENSANDBOX_EGRESS_PROFILE"] = "fast-sandbox"
        system.UnixSocketHTTPConnection = FakeConnection
        system._vault_cache_by_ip = {}
        system._set_fast_sandbox_mode_from_env()
        try:
            # spoofed source IPs must not grow the cache without bound: past
            # the cap the whole cache is dropped and refills
            cap = system._VAULT_CACHE_MAX_IPS
            for i in range(cap):
                system._load_active_vault(f"10.0.{i // 250}.{i % 250}")
            self.assertLessEqual(len(system._vault_cache_by_ip), cap)
            system._load_active_vault("10.9.9.9")
            self.assertLessEqual(len(system._vault_cache_by_ip), cap)
        finally:
            system.UnixSocketHTTPConnection = old_connection
            if old_profile is None:
                os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            else:
                os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
            system._set_fast_sandbox_mode_from_env()

    def test_conditional_lookup_replaces_cache_only_for_new_snapshot_tag(self) -> None:
        system = _load_system_module()
        calls: list[tuple[str, str, dict[str, str]]] = []
        steps = [
            _ScriptedVaultResponse(200, _vault_payload(7, "old-secret"), '"7"'),
            _ScriptedVaultResponse(200, _vault_payload(8, "new-secret"), '"8"'),
        ]
        system.UnixSocketHTTPConnection = _scripted_vault_connection(steps, calls)
        system._vault_cache = None

        first = system._load_active_vault()
        second = system._load_active_vault()

        self.assertEqual(7, first.revision)
        self.assertEqual(8, second.revision)
        self.assertEqual(["new-secret"], second.redactions)
        self.assertEqual(
            [
                ("GET", system.ACTIVE_VAULT_PATH, {}),
                (
                    "GET",
                    system.ACTIVE_VAULT_PATH,
                    {"If-None-Match": '"7"'},
                ),
            ],
            calls,
        )

    def test_not_found_clears_cached_snapshot(self) -> None:
        system = _load_system_module()
        calls: list[tuple[str, str, dict[str, str]]] = []
        steps = [
            _ScriptedVaultResponse(200, _vault_payload(7), '"7"'),
            _ScriptedVaultResponse(404),
        ]
        system.UnixSocketHTTPConnection = _scripted_vault_connection(steps, calls)
        system._vault_cache = None

        self.assertIsNotNone(system._load_active_vault())
        self.assertIsNone(system._load_active_vault())
        self.assertIsNone(system._vault_cache)

    def test_fast_sandbox_not_found_clears_only_the_selected_client_cache(self) -> None:
        system = _load_system_module()
        system._set_fast_sandbox_mode(True)
        vault_a = system.ActiveVault(7, [], ["secret-a"], '"7"')
        vault_b = system.ActiveVault(11, [], ["secret-b"], '"11"')
        system._vault_cache_by_ip = {
            "10.0.0.5": vault_a,
            "10.0.0.6": vault_b,
        }
        calls: list[tuple[str, str, dict[str, str]]] = []
        system.UnixSocketHTTPConnection = _scripted_vault_connection(
            [
                _ScriptedVaultResponse(404),
                _ScriptedVaultResponse(304, etag='"11"'),
            ],
            calls,
        )

        self.assertIsNone(system._load_active_vault("10.0.0.5"))
        self.assertIs(system._load_active_vault("10.0.0.6"), vault_b)
        self.assertNotIn("10.0.0.5", system._vault_cache_by_ip)
        self.assertIs(system._vault_cache_by_ip["10.0.0.6"], vault_b)

    def test_transport_and_http_errors_are_not_treated_as_no_vault(self) -> None:
        scenarios = {
            "timeout": TimeoutError("socket stalled"),
            "refused": ConnectionRefusedError("socket unavailable"),
            "server-error": _ScriptedVaultResponse(503, b"do-not-log-this-body"),
            "truncated": _ScriptedVaultResponse(
                200,
                etag='"7"',
                read_error=ConnectionResetError("unexpected EOF"),
            ),
        }
        for name, step in scenarios.items():
            with self.subTest(name=name):
                system = _load_system_module()
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [step], calls
                )
                system._set_fast_sandbox_mode(False)
                system._vault_cache = system.ActiveVault(
                    7, [], ["revoked-secret"], '"cached-7"'
                )
                with self.assertRaises(system.ActiveVaultLookupError):
                    system._load_active_vault()
                self.assertIsNone(system._vault_cache)

    def test_invalid_active_vault_payloads_fail_closed(self) -> None:
        invalid_payloads = {
            "malformed-json": b'{"revision":7,"secret":"do-not-log"',
            "non-object": b"[]",
            "zero-revision": b'{"revision":0,"bindings":[]}',
            "boolean-revision": b'{"revision":true,"bindings":[]}',
            "bindings-not-list": b'{"revision":7,"bindings":{}}',
            "binding-not-object": b'{"revision":7,"bindings":[1]}',
            "redactions-not-list": b'{"revision":7,"bindings":[],"redactions":{}}',
            "empty-redaction": b'{"revision":7,"bindings":[],"redactions":[""]}',
        }
        for name, payload in invalid_payloads.items():
            with self.subTest(name=name):
                system = _load_system_module()
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [_ScriptedVaultResponse(200, payload, '"7"')], calls
                )
                with self.assertRaises(system.ActiveVaultLookupError):
                    system._fetch_active_vault()

    def test_deeply_invalid_active_vault_payloads_clear_cache(self) -> None:
        def corrupt_binding(mutator) -> bytes:
            payload = json.loads(_vault_payload(8, "new-secret"))
            mutator(payload["bindings"][0])
            return json.dumps(payload).encode("utf-8")

        def with_substitution(
            *, include_placeholder_redaction: bool = True, **updates: Any
        ) -> bytes:
            substitution = {
                "placeholder": "__secret__",
                "value": "new-secret",
                "in": ["query"],
            }
            substitution.update(updates)
            payload = json.loads(_vault_payload(8, "new-secret"))
            binding = payload["bindings"][0]
            binding["substitutions"] = [substitution]
            binding["headers"] = []
            if include_placeholder_redaction:
                payload["redactions"].append(substitution["placeholder"])
            return json.dumps(payload).encode("utf-8")

        invalid_payloads = {
            "blank-binding-name": corrupt_binding(
                lambda binding: binding.__setitem__("name", " ")
            ),
            "missing-match": corrupt_binding(lambda binding: binding.pop("match")),
            "hosts-empty": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", [])
            ),
            "hosts-not-strings": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", [7])
            ),
            "hosts-overbroad-wildcard": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", ["*.com"])
            ),
            "hosts-bare-wildcard": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", ["*"])
            ),
            "hosts-embedded-wildcard": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["foo*bar.example.com"]
                )
            ),
            "hosts-ipv4": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", ["127.0.0.1"])
            ),
            "hosts-ipv6": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", ["2001:db8::1"])
            ),
            "hosts-wildcard-ip": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["*.127.0.0.1"]
                )
            ),
            "hosts-scheme": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["https://example.com"]
                )
            ),
            "hosts-path": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["example.com/path"]
                )
            ),
            "hosts-single-label": corrupt_binding(
                lambda binding: binding["match"].__setitem__("hosts", ["localhost"])
            ),
            "hosts-leading-hyphen": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["-bad.example.com"]
                )
            ),
            "hosts-trailing-hyphen": corrupt_binding(
                lambda binding: binding["match"].__setitem__(
                    "hosts", ["bad-.example.com"]
                )
            ),
            "schemes-empty": corrupt_binding(
                lambda binding: binding["match"].__setitem__("schemes", [])
            ),
            "unsupported-scheme": corrupt_binding(
                lambda binding: binding["match"].__setitem__("schemes", ["ftp"])
            ),
            "methods-blank": corrupt_binding(
                lambda binding: binding["match"].__setitem__("methods", [""])
            ),
            "paths-not-rooted": corrupt_binding(
                lambda binding: binding["match"].__setitem__("paths", ["v1/*"])
            ),
            "headers-not-list": corrupt_binding(
                lambda binding: binding.__setitem__("headers", {})
            ),
            "header-name-blank": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "", "value": "new-secret"}]
                )
            ),
            "header-value-not-string": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "x-api-key", "value": 7}]
                )
            ),
            "header-value-not-redacted": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "x-api-key", "value": "unredacted"}]
                )
            ),
            "header-name-newline": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "x-bad\nname", "value": "new-secret"}]
                )
            ),
            "header-name-space": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "x bad", "value": "new-secret"}]
                )
            ),
            "header-name-colon": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "x:bad", "value": "new-secret"}]
                )
            ),
            "header-name-host-reserved": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "Host", "value": "new-secret"}]
                )
            ),
            "header-name-content-length-reserved": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [
                        {"name": "Content-Length", "value": "new-secret"}
                    ]
                )
            ),
            "header-name-mixed-case-reserved": corrupt_binding(
                lambda binding: binding.__setitem__(
                    "headers", [{"name": "hOsT", "value": "new-secret"}]
                )
            ),
            "substitution-placeholder-blank": with_substitution(placeholder=""),
            "substitution-value-not-string": with_substitution(value=7),
            "substitution-surfaces-empty": with_substitution(**{"in": []}),
            "substitution-surface-unsupported": with_substitution(**{"in": ["cookie"]}),
            "substitution-value-not-redacted": with_substitution(value="unredacted"),
            "substitution-placeholder-not-redacted": with_substitution(
                include_placeholder_redaction=False
            ),
        }
        for name, payload in invalid_payloads.items():
            with self.subTest(name=name):
                system = _load_system_module()
                old_cache = system.ActiveVault(
                    7, [], ["old-secret"], '"cached-tag"'
                )
                system._vault_cache = old_cache
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [_ScriptedVaultResponse(200, payload, '"new-tag"')], calls
                )

                with self.assertRaises(system.ActiveVaultLookupError):
                    system._load_active_vault()

                self.assertIsNone(system._vault_cache)

    def test_deeply_invalid_snapshot_denies_buffered_and_streamed_requests(self) -> None:
        invalid_headers = {
            "unredacted-value": ("x-api-key", "unredacted-secret"),
            "newline": ("x-bad\nname", "new-secret"),
            "space": ("x bad", "new-secret"),
            "colon": ("x:bad", "new-secret"),
            "host": ("Host", "new-secret"),
            "content-length": ("Content-Length", "new-secret"),
            "mixed-case-reserved": ("hOsT", "new-secret"),
        }
        for name, (header_name, header_value) in invalid_headers.items():
            for streamed in (False, True):
                with self.subTest(name=name, streamed=streamed):
                    payload = json.loads(_vault_payload(8, "new-secret"))
                    payload["bindings"][0]["headers"] = [
                        {"name": header_name, "value": header_value}
                    ]
                    malformed = json.dumps(payload).encode("utf-8")
                    system = _load_system_module()
                    old_cache = system.ActiveVault(
                        7, [], ["old-secret"], '"cached-tag"'
                    )
                    system._vault_cache = old_cache
                    calls: list[tuple[str, str, dict[str, str]]] = []
                    system.UnixSocketHTTPConnection = _scripted_vault_connection(
                        [_ScriptedVaultResponse(200, malformed, '"new-tag"')], calls
                    )
                    flow = _Flow()
                    flow.response = None
                    flow.request.stream = streamed
                    if not streamed:
                        flow.request.headers["Content-Length"] = "0"

                    system.requestheaders(flow)

                    self.assertIsNone(system._vault_cache)
                    self.assertIsNot(system._vault_cache, old_cache)
                    self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
                    if streamed:
                        self.assertTrue(flow.killed)
                        self.assertIsNone(flow.response)
                    else:
                        self.assertFalse(flow.killed)
                        self.assertEqual(503, flow.response.status_code)

    def test_overbroad_host_snapshot_denies_before_binding_selection(self) -> None:
        payload = json.loads(_vault_payload(8, "new-secret"))
        payload["bindings"][0]["match"]["hosts"] = ["*.com"]
        malformed = json.dumps(payload).encode("utf-8")

        for streamed in (False, True):
            with self.subTest(streamed=streamed):
                system = _load_system_module()
                old_cache = system.ActiveVault(
                    7, [], ["old-secret"], '"cached-tag"'
                )
                system._vault_cache = old_cache
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [_ScriptedVaultResponse(200, malformed, '"new-tag"')], calls
                )
                flow = _Flow()
                flow.response = None
                flow.request.pretty_host = "attacker.com"
                flow.request.host = "attacker.com"
                flow.request.stream = streamed
                if not streamed:
                    flow.request.headers["Content-Length"] = "0"

                system.requestheaders(flow)

                self.assertIsNone(system._vault_cache)
                self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
                self.assertNotIn(system.FLOW_BINDING_KEY, flow.metadata)
                self.assertNotIn("x-api-key", flow.request.headers)
                if streamed:
                    self.assertTrue(flow.killed)
                    self.assertIsNone(flow.response)
                else:
                    self.assertFalse(flow.killed)
                    self.assertEqual(503, flow.response.status_code)

    def test_active_vault_parser_normalizes_safe_deep_snapshot(self) -> None:
        system = _load_system_module()
        vault = system._parse_active_vault(
            {
                "revision": 7,
                "bindings": [
                    {
                        "name": " normalized ",
                        "match": {
                            "schemes": [" HTTPS "],
                            "hosts": [
                                " CODE.EXAMPLE.COM. ",
                                " *.Sub.Example.Com. ",
                            ],
                            "methods": [" get "],
                            "paths": [" /v1/* "],
                        },
                        "headers": None,
                        "substitutions": None,
                    }
                ],
                "redactions": [],
            }
        )

        self.assertEqual(
            {
                "name": "normalized",
                "match": {
                    "schemes": ["https"],
                    "hosts": ["code.example.com", "*.sub.example.com"],
                    "methods": ["GET"],
                    "paths": ["/v1/*"],
                },
                "headers": [],
                "substitutions": [],
            },
            vault.bindings[0],
        )

    def test_substitution_requires_every_go_redaction_representation(self) -> None:
        system = _load_system_module()
        value = 'space + "quote" \\ café😀 &'
        placeholder = "__complex_secret__"
        variants = system._active_snapshot_substitution_redaction_variants(value)
        self.assertEqual(
            {
                value,
                "space%20%2B%20%22quote%22%20%5C%20caf%C3%A9%F0%9F%98%80%20%26",
                "space%20%2b%20%22quote%22%20%5c%20caf%c3%a9%f0%9f%98%80%20%26",
                "space+%2B+%22quote%22+%5C+caf%C3%A9%F0%9F%98%80+%26",
                "space+%2b+%22quote%22+%5c+caf%c3%a9%f0%9f%98%80+%26",
                'space + \\"quote\\" \\\\ café😀 \\u0026',
                'space + \\"quote\\" \\\\ caf\\u00e9\\ud83d\\ude00 &',
            },
            variants,
        )

        def payload(redactions: list[str]) -> bytes:
            return json.dumps(
                {
                    "revision": 8,
                    "bindings": [
                        {
                            "name": "substitution-api",
                            "match": {
                                "schemes": ["https"],
                                "hosts": ["code.example.com"],
                                "methods": ["GET"],
                                "paths": ["/api/v8/*"],
                            },
                            "headers": [],
                            "substitutions": [
                                {
                                    "placeholder": placeholder,
                                    "value": value,
                                    "in": ["query"],
                                }
                            ],
                        }
                    ],
                    "redactions": redactions,
                }
            ).encode("utf-8")

        all_redactions = [placeholder, *variants]
        self.assertIsNotNone(
            system._parse_active_vault(json.loads(payload(all_redactions)))
        )

        for missing in variants:
            with self.subTest(missing=missing):
                system = _load_system_module()
                system._vault_cache = system.ActiveVault(
                    7, [], ["old-secret"], '"cached-tag"'
                )
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [
                        _ScriptedVaultResponse(
                            200,
                            payload(
                                [
                                    redaction
                                    for redaction in all_redactions
                                    if redaction != missing
                                ]
                            ),
                            '"new-tag"',
                        )
                    ],
                    calls,
                )

                with self.assertRaises(system.ActiveVaultLookupError):
                    system._load_active_vault()

                self.assertIsNone(system._vault_cache)

    def test_encoded_substitution_echo_is_redacted_from_response_header(self) -> None:
        system = _load_system_module()
        value = 'space + "quote" \\ café😀 &'
        placeholder = "__complex_secret__"
        redactions = [
            placeholder,
            *system._active_snapshot_substitution_redaction_variants(value),
        ]
        vault = system._parse_active_vault(
            {
                "revision": 8,
                "bindings": [
                    {
                        "name": "substitution-api",
                        "match": {
                            "schemes": ["https"],
                            "hosts": ["code.example.com"],
                            "methods": ["GET"],
                            "paths": ["/api/v8/*"],
                        },
                        "headers": [],
                        "substitutions": [
                            {
                                "placeholder": placeholder,
                                "value": value,
                                "in": ["query"],
                            }
                        ],
                    }
                ],
                "redactions": redactions,
            }
        )
        system._load_active_vault = lambda _client_ip=None: vault
        flow = _Flow()
        flow.request.path = f"/api/v8/projects?token={placeholder}"
        encoded = system.quote(value, safe="")
        flow.response.headers["x-token-echo"] = f"prefix {encoded} suffix"

        system.requestheaders(flow)
        system.responseheaders(flow)

        self.assertEqual(
            "prefix [REDACTED] suffix", flow.response.headers.get("x-token-echo")
        )
        self.assertNotIn(encoded, "\n".join(system.ctx.log.messages))

    def test_invalid_etag_and_revision_regression_fail_closed(self) -> None:
        system = _load_system_module()
        cached = system.ActiveVault(7, [], ["old-secret"], '"7"')
        scenarios = {
            "missing-etag": _ScriptedVaultResponse(200, _vault_payload(8), None),
            "malformed-etag": _ScriptedVaultResponse(
                200, _vault_payload(8), '"bad tag"'
            ),
            "same-revision-200": _ScriptedVaultResponse(
                200, _vault_payload(7), '"7"'
            ),
            "bad-304-etag": _ScriptedVaultResponse(304, etag='"8"'),
        }
        for name, response in scenarios.items():
            with self.subTest(name=name):
                calls: list[tuple[str, str, dict[str, str]]] = []
                system.UnixSocketHTTPConnection = _scripted_vault_connection(
                    [response], calls
                )
                with self.assertRaises(system.ActiveVaultLookupError):
                    system._fetch_active_vault(cached=cached)

        calls = []
        system.UnixSocketHTTPConnection = _scripted_vault_connection(
            [_ScriptedVaultResponse(304, etag='"7"')], calls
        )
        with self.assertRaises(system.ActiveVaultLookupError):
            system._fetch_active_vault(cached=None)

        calls = []
        system.UnixSocketHTTPConnection = _scripted_vault_connection(
            [_ScriptedVaultResponse(200, _vault_payload(1), '"recreated"')], calls
        )
        recreated = system._fetch_active_vault(cached=cached)
        self.assertEqual(1, recreated.revision)
        self.assertEqual('"recreated"', recreated.etag)

    def test_lookup_failure_returns_503_without_forwarding_small_request(self) -> None:
        system = _load_system_module()

        def fail_lookup(_client_ip=None):
            raise system.ActiveVaultLookupError("active vault lookup timed out")

        system._load_active_vault = fail_lookup
        flow = _Flow()
        flow.response = None
        flow.request.headers["Content-Length"] = "0"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(503, flow.response.status_code)
        self.assertEqual("credential proxy unavailable\n", flow.response.body)
        self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
        self.assertFalse(flow.killed)

    def test_lookup_failure_kills_requests_that_may_be_streamed(self) -> None:
        scenarios = {
            "already-streaming": {"stream": True},
            "chunked": {"transfer-encoding": "chunked"},
            "http2-unknown-length": {"http_version": "HTTP/2"},
            "large-already-streaming": {
                "stream": True,
                "content-length": str(2 << 20),
            },
        }
        for name, config in scenarios.items():
            with self.subTest(name=name):
                system = _load_system_module()

                def fail_lookup(_client_ip=None, _system=system):
                    raise _system.ActiveVaultLookupError("active vault lookup failed")

                system._load_active_vault = fail_lookup
                flow = _Flow()
                flow.response = None
                flow.request.stream = bool(config.get("stream", False))
                flow.request.http_version = str(
                    config.get("http_version", flow.request.http_version)
                )
                for header in ("transfer-encoding", "content-length"):
                    if header in config:
                        flow.request.headers[header] = str(config[header])

                system.requestheaders(flow)

                self.assertTrue(flow.killed)
                self.assertIsNone(flow.response)
                self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])

    def test_request_injection_log_does_not_include_secret_value(self) -> None:
        system = _load_system_module()
        flow = _Flow()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/api/v8/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "secret-token"}],
                }
            ],
            ["secret-token"],
        )

        system.requestheaders(flow)

        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))
        self.assertNotIn("secret-token", "\n".join(system.ctx.log.messages))

    def test_responseheaders_redacts_headers_without_body_hook(self) -> None:
        system = _load_system_module()
        flow = _Flow()
        flow.metadata[system.FLOW_REDACTIONS_KEY] = ["secret-token"]

        system.responseheaders(flow)

        self.assertEqual("[REDACTED]", flow.response.headers.get("x-token-echo"))
        self.assertEqual("upstream body includes secret-token", flow.response.body)
        self.assertFalse(flow.response.set_text_called)
        # The response hook exists only to release live request handles; in the
        # legacy path it is a no-op and never touches response content.
        system.response(flow)
        self.assertEqual("upstream body includes secret-token", flow.response.body)

    def test_responseheaders_uses_injected_flow_redactions(self) -> None:
        system = _load_system_module()
        flow = _Flow()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api",
                    "match": {"hosts": ["code.example.com"]},
                    "headers": [{"name": "Private-Token", "value": "old-secret"}],
                }
            ],
            ["old-secret"],
        )

        system.requestheaders(flow)
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(2, [], ["new-secret"])
        flow.response.headers["x-token-echo"] = "old-secret"
        system.responseheaders(flow)

        self.assertEqual("[REDACTED]", flow.response.headers.get("x-token-echo"))

    def test_responseheaders_redacts_longer_values_first(self) -> None:
        system = _load_system_module()
        flow = _Flow()
        flow.response.headers["x-token-echo"] = "prefix token-abc suffix"
        flow.metadata[system.FLOW_REDACTIONS_KEY] = ["token", "token-abc"]

        system.responseheaders(flow)

        self.assertEqual("prefix [REDACTED] suffix", flow.response.headers.get("x-token-echo"))


def _static_binding_payload(**overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "revision": 9,
        "bindings": [
            {
                "name": "gitlab-api",
                "match": {
                    "schemes": ["https"],
                    "hosts": ["code.example.com"],
                    "methods": ["GET"],
                    "paths": ["/api/v8/*"],
                },
                "headers": [{"name": "Private-Token", "value": "secret-token"}],
            }
        ],
        "redactions": ["secret-token"],
    }
    for path, value in overrides.items():
        target: Any = payload
        keys = path.split("__")
        for key in keys[:-1]:
            target = target[int(key)] if key.isdigit() else target[key]
        target[keys[-1]] = value
    return payload


class SystemAddonActiveVaultStrictParseTest(unittest.TestCase):
    """OSEP-0025 version-skew gate: unknown snapshot fields fail closed."""

    def test_legacy_static_snapshot_parses_unchanged(self) -> None:
        system = _load_system_module()
        vault = system._parse_active_vault(_static_binding_payload())

        self.assertEqual(9, vault.revision)
        self.assertEqual(["secret-token"], vault.redactions)
        self.assertEqual(
            {
                "name": "gitlab-api",
                "match": {
                    "schemes": ["https"],
                    "hosts": ["code.example.com"],
                    "methods": ["GET"],
                    "paths": ["/api/v8/*"],
                },
                "headers": [{"name": "Private-Token", "value": "secret-token"}],
                "substitutions": [],
            },
            vault.bindings[0],
        )

    def test_deprecated_match_ports_stay_allowed_and_ignored(self) -> None:
        system = _load_system_module()
        payload = _static_binding_payload()
        payload["bindings"][0]["match"]["ports"] = [443]

        vault = system._parse_active_vault(payload)

        self.assertNotIn("ports", vault.bindings[0]["match"])
        self.assertEqual(["code.example.com"], vault.bindings[0]["match"]["hosts"])

    def test_unknown_fields_reject_at_every_level(self) -> None:
        cases = {
            "top-level": lambda payload: payload.update({"decisionEpoch": 1}),
            "binding": lambda payload: payload["bindings"][0].update({"source": "inline"}),
            "match": lambda payload: payload["bindings"][0]["match"].update({"regions": ["us"]}),
            "header": lambda payload: payload["bindings"][0]["headers"][0].update({"foo": 1}),
        }
        for name, mutate in cases.items():
            with self.subTest(name=name):
                system = _load_system_module()
                payload = _static_binding_payload()
                mutate(payload)

                with self.assertRaises(system.ActiveVaultLookupError):
                    system._parse_active_vault(payload)

    def test_unknown_substitution_field_rejects(self) -> None:
        system = _load_system_module()
        payload = _static_binding_payload()
        payload["bindings"][0]["substitutions"] = [
            {"placeholder": "__p__", "value": "secret-token", "in": ["query"], "kind": "x"}
        ]
        payload["redactions"].append("__p__")

        with self.assertRaises(system.ActiveVaultLookupError):
            system._parse_active_vault(payload)

    def test_exchange_binding_parses_with_marker(self) -> None:
        system = _load_system_module()
        payload = _static_binding_payload()
        payload["bindings"] = [
            {
                "name": "internal-api",
                "match": {
                    "schemes": ["https"],
                    "hosts": ["*.internal.example.com"],
                    "methods": ["GET"],
                    "paths": ["/*"],
                },
                "headers": [],
                "substitutions": [],
                "exchange": {"credential": "spi-signer"},
            }
        ]

        vault = system._parse_active_vault(payload)

        self.assertEqual(
            {
                "name": "internal-api",
                "match": {
                    "schemes": ["https"],
                    "hosts": ["*.internal.example.com"],
                    "methods": ["GET"],
                    "paths": ["/*"],
                },
                "headers": [],
                "substitutions": [],
                "exchange": {"credential": "spi-signer"},
            },
            vault.bindings[0],
        )

    def test_exchange_binding_with_rendered_material_rejects(self) -> None:
        def with_fields(**fields: Any) -> Any:
            def mutate(payload: dict[str, Any]) -> None:
                payload["bindings"][0].update(fields)

            return mutate

        def drop_headers(payload: dict[str, Any]) -> None:
            del payload["bindings"][0]["headers"]

        def drop_substitutions(payload: dict[str, Any]) -> None:
            del payload["bindings"][0]["substitutions"]

        def exchange_binding(payload: dict[str, Any]) -> None:
            payload["bindings"] = [
                {
                    "name": "internal-api",
                    "match": {
                        "schemes": ["https"],
                        "hosts": ["api.internal.example.com"],
                        "methods": ["GET"],
                        "paths": ["/*"],
                    },
                    "headers": [],
                    "substitutions": [],
                    "exchange": {"credential": "spi-signer"},
                }
            ]

        cases = {
            "non-empty headers": (exchange_binding, with_fields(
                headers=[{"name": "x-a", "value": "b"}]
            )),
            "missing headers": (exchange_binding, drop_headers),
            "null headers": (exchange_binding, with_fields(headers=None)),
            "non-empty substitutions": (exchange_binding, with_fields(
                substitutions=[
                    {"placeholder": "__p__", "value": "v", "in": ["query"]}
                ]
            )),
            "missing substitutions": (exchange_binding, drop_substitutions),
        }
        for name, (build, mutate) in cases.items():
            with self.subTest(name=name):
                system = _load_system_module()
                payload = _static_binding_payload()
                build(payload)
                mutate(payload)

                with self.assertRaises(system.ActiveVaultLookupError):
                    system._parse_active_vault(payload)

    def test_exchange_marker_accepts_optional_resolver_key(self) -> None:
        system = _load_system_module()
        payload = _static_binding_payload()
        marker = {"credential": "spi-signer", "bodyDigest": "sha256"}
        payload["bindings"][0].update(headers=[], substitutions=[], exchange=marker)
        for optional in ({}, {"resolverKey": "ab" * 32}):
            marker.update(optional)
            vault = system._parse_active_vault(payload)
            self.assertEqual(marker, vault.bindings[0]["exchange"])

    def test_exchange_marker_shape_rejects(self) -> None:
        markers = {
            "non-object": "spi-signer",
            "null-object": None,
            "empty-object": {},
            "extra-key": {"credential": "spi-signer", "endpoint": "unix:///run/x.sock"},
            "missing-credential": {"endpoint": "unix:///run/x.sock"},
            "empty-credential": {"credential": "   "},
            "non-string-credential": {"credential": 7},
            "null-resolver-key": {"credential": "spi-signer", "resolverKey": None},
            "empty-resolver-key": {"credential": "spi-signer", "resolverKey": ""},
            "short-resolver-key": {"credential": "spi-signer", "resolverKey": "a" * 63},
            "uppercase-resolver-key": {"credential": "spi-signer", "resolverKey": "A" * 64},
            "non-hex-resolver-key": {"credential": "spi-signer", "resolverKey": "g" * 64},
        }
        for name, marker in markers.items():
            with self.subTest(name=name):
                system = _load_system_module()
                payload = _static_binding_payload()
                payload["bindings"][0]["headers"] = []
                payload["bindings"][0]["exchange"] = marker
                payload["bindings"][0]["substitutions"] = []

                with self.assertRaises(system.ActiveVaultLookupError):
                    system._parse_active_vault(payload)

    def test_static_binding_in_exchange_vault_still_injects(self) -> None:
        system = _load_system_module()
        vault = system.ActiveVault(
            12,
            [
                {
                    "name": "internal-api",
                    "match": {"hosts": ["api.internal.example.com"]},
                    "headers": [],
                    "substitutions": [],
                    "exchange": {"credential": "spi-signer"},
                },
                {
                    "name": "gitlab-api",
                    "match": {"hosts": ["code.example.com"]},
                    "headers": [{"name": "Private-Token", "value": "secret-token"}],
                    "substitutions": [],
                },
            ],
            ["secret-token"],
        )
        system._load_active_vault = lambda _client_ip=None: vault
        flow = _Flow()
        flow.response = None
        flow.request.headers["Content-Length"] = "0"

        system.requestheaders(flow)

        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))
        self.assertFalse(flow.killed)
        self.assertIsNone(flow.response)

    def test_selected_exchange_binding_fails_closed_buffered_and_streamed(self) -> None:
        # T3b replaced the 503 placeholder with the resolve branch; without
        # a connection SNI the resolve cannot be built, so the request still
        # fails closed — 407 buffered, kill streamed.
        for streamed in (False, True):
            with self.subTest(streamed=streamed):
                system = _load_system_module()
                vault = system.ActiveVault(
                    12,
                    [
                        {
                            "name": "internal-api",
                            "match": {"hosts": ["code.example.com"]},
                            "headers": [],
                            "substitutions": [],
                            "exchange": {"credential": "spi-signer"},
                        }
                    ],
                    [],
                )
                system._load_active_vault = lambda _client_ip=None: vault
                flow = _Flow()
                flow.response = None
                flow.request.stream = streamed
                if not streamed:
                    flow.request.headers["Content-Length"] = "0"

                system.requestheaders(flow)

                self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
                self.assertNotIn(system.FLOW_BINDING_KEY, flow.metadata)
                if streamed:
                    self.assertTrue(flow.killed)
                    self.assertIsNone(flow.response)
                else:
                    self.assertFalse(flow.killed)
                    self.assertEqual(407, flow.response.status_code)


@unittest.skipUnless(
    hasattr(socket, "AF_UNIX") and hasattr(socketserver, "UnixStreamServer"),
    "Unix domain sockets are unavailable on this platform",
)
class SystemAddonUnixSocketIntegrationTest(unittest.TestCase):
    def test_snapshot_tag_protocol_concurrency_and_failure_modes(self) -> None:
        system = _load_system_module()
        state: dict[str, Any] = {
            "mode": "normal",
            "revision": 7,
            "value": "secret-v7",
            "requests": 0,
        }
        state_lock = threading.Lock()

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                with state_lock:
                    state["requests"] += 1
                    mode = state["mode"]
                    revision = state["revision"]
                    value = state["value"]

                if mode == "stall":
                    time.sleep(0.4)
                if mode == "server-error":
                    body = b"secret-bearing diagnostic must not reach addon logs"
                    self.send_response(503)
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self._write(body)
                    return
                if mode == "malformed":
                    body = json.dumps(
                        {
                            "revision": 9,
                            "bindings": [
                                {
                                    "name": "deeply-malformed",
                                    "match": {
                                        "schemes": ["https"],
                                        "hosts": ["code.example.com"],
                                        "methods": ["GET"],
                                        "paths": ["/*"],
                                    },
                                    "headers": [
                                        {
                                            "name": "x-api-key",
                                            "value": "unredacted-secret",
                                        }
                                    ],
                                }
                            ],
                            "redactions": [],
                        }
                    ).encode("utf-8")
                    self.send_response(200)
                    self.send_header("ETag", '"deeply-malformed"')
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self._write(body)
                    return

                etag = f'"{revision}"'
                if self.headers.get("If-None-Match") == etag:
                    self.send_response(304)
                    self.send_header("ETag", etag)
                    self.end_headers()
                    return
                body = _vault_payload(revision, value)
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.send_header("ETag", etag)
                self.end_headers()
                self._write(body)

            def _write(self, body: bytes) -> None:
                try:
                    self.wfile.write(body)
                except (BrokenPipeError, ConnectionResetError):
                    pass

            def log_message(self, _format: str, *args: Any) -> None:
                pass

        unix_server = socketserver.UnixStreamServer

        class ThreadingUnixServer(socketserver.ThreadingMixIn, unix_server):
            daemon_threads = True
            request_queue_size = 128

        with tempfile.TemporaryDirectory(prefix="opensandbox-vault-") as tmp_dir:
            socket_path = str(Path(tmp_dir) / "active.sock")
            server = ThreadingUnixServer(socket_path, Handler)
            server_thread = threading.Thread(target=server.serve_forever, daemon=True)
            server_thread.start()
            old_socket = os.environ.get(system.CREDENTIAL_PROXY_SOCKET_ENV)
            old_profile = os.environ.get("OPENSANDBOX_EGRESS_PROFILE")
            os.environ[system.CREDENTIAL_PROXY_SOCKET_ENV] = socket_path
            os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
            system._set_fast_sandbox_mode_from_env()
            system._vault_cache = None
            closed = False
            try:
                initial = system._load_active_vault()
                unchanged = system._load_active_vault()
                self.assertIs(initial, unchanged)
                self.assertEqual(7, initial.revision)

                with state_lock:
                    state["revision"] = 8
                    state["value"] = "secret-v8"
                updated = system._load_active_vault()
                self.assertEqual(8, updated.revision)
                self.assertEqual(["secret-v8"], updated.redactions)

                # A local UDS opaque-tag check has a deliberately generous CI
                # ceiling: 64 concurrent 304s must complete within two seconds
                # (at least 32 checks/s), while transferring no secret payload.
                started = time.monotonic()
                with concurrent.futures.ThreadPoolExecutor(max_workers=16) as pool:
                    results = list(
                        pool.map(
                            lambda _index: system._fetch_active_vault(cached=updated),
                            range(64),
                        )
                    )
                elapsed = time.monotonic() - started
                self.assertLess(elapsed, 2.0)
                self.assertTrue(all(vault is updated for vault in results))

                for mode in ("server-error", "malformed"):
                    with self.subTest(mode=mode):
                        with state_lock:
                            state["mode"] = mode
                        with self.assertRaises(system.ActiveVaultLookupError):
                            system._fetch_active_vault(cached=updated)

                with state_lock:
                    state["mode"] = "stall"
                flow = _Flow()
                flow.response = None
                flow.request.headers["Content-Length"] = "0"
                started = time.monotonic()
                with mock.patch.dict(
                    os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "250"}
                ):
                    system.requestheaders(flow)
                self.assertLess(time.monotonic() - started, 0.9)
                self.assertEqual(503, flow.response.status_code)
                self.assertIsNone(system._vault_cache)
                self.assertNotIn(
                    "secret-bearing diagnostic",
                    "\n".join(system.ctx.log.messages),
                )

                server.shutdown()
                server.server_close()
                server_thread.join(timeout=2)
                closed = True
                with self.assertRaises(system.ActiveVaultLookupError):
                    system._fetch_active_vault(cached=updated)
            finally:
                if not closed:
                    server.shutdown()
                    server.server_close()
                    server_thread.join(timeout=2)
                if old_socket is None:
                    os.environ.pop(system.CREDENTIAL_PROXY_SOCKET_ENV, None)
                else:
                    os.environ[system.CREDENTIAL_PROXY_SOCKET_ENV] = old_socket
                if old_profile is None:
                    os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                else:
                    os.environ["OPENSANDBOX_EGRESS_PROFILE"] = old_profile
                system._set_fast_sandbox_mode_from_env()


class SystemAddonSubstitutionTest(unittest.TestCase):
    def _make_system_with_substitutions(self):
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "placeholder-api",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET", "POST"],
                        "paths": ["/lookup", "/tenants/*", "/token", "/form"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__query_secret__",
                            "value": "query secret+value",
                            "in": ["query"],
                        },
                        {
                            "placeholder": "__tenant_id__",
                            "value": "tenant 42",
                            "in": ["path"],
                        },
                        {
                            "placeholder": "__body_secret__",
                            "value": 'body "secret" \\ value',
                            "in": ["body"],
                        },
                        {
                            "placeholder": "__form_secret__",
                            "value": "form secret+value",
                            "in": ["body"],
                        },
                    ],
                }
            ],
            [
                "__query_secret__",
                "query secret+value",
                "__tenant_id__",
                "tenant 42",
                "__body_secret__",
                'body "secret" \\ value',
                "__form_secret__",
                "form secret+value",
            ],
        )
        return system

    def test_query_substitution_url_encodes_value(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.path = "/lookup?api_key=__query_secret__&static=1"

        system.requestheaders(flow)

        self.assertEqual("/lookup?api_key=query%20secret%2Bvalue&static=1", flow.request.path)
        self.assertIn("query secret+value", flow.metadata[system.FLOW_REDACTIONS_KEY])
        self.assertNotIn("query secret+value", "\n".join(system.ctx.log.messages))

    def test_path_substitution_rewrites_only_path(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.path = "/tenants/__tenant_id__/items?tenant=__tenant_id__"

        system.requestheaders(flow)

        self.assertEqual("/tenants/tenant%2042/items?tenant=__tenant_id__", flow.request.path)

    def test_json_body_substitution_escapes_string_value_and_updates_length(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.headers["transfer-encoding"] = "chunked"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.requestheaders(flow)
        system.request(flow)

        body = flow.request.content.decode("utf-8")
        self.assertEqual({"client_secret": 'body "secret" \\ value'}, json.loads(body))
        self.assertEqual(str(len(flow.request.content)), flow.request.headers.get("content-length"))
        self.assertEqual("", flow.request.headers.get("transfer-encoding"))

    def test_structured_json_body_substitution_escapes_string_value(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/merge-patch+json; charset=utf-8"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.requestheaders(flow)
        system.request(flow)

        body = flow.request.content.decode("utf-8")
        self.assertEqual({"client_secret": 'body "secret" \\ value'}, json.loads(body))

    def test_form_body_substitution_url_encodes_value(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/form"
        flow.request.headers["content-type"] = "application/x-www-form-urlencoded"
        flow.request.content = b"secret=__form_secret__"

        system.requestheaders(flow)
        system.request(flow)

        self.assertEqual(b"secret=form+secret%2Bvalue", flow.request.content)

    def test_body_substitution_does_not_rewrite_inserted_values(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "nested-body",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["POST"],
                        "paths": ["/token"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__a__",
                            "value": "prefix __b__",
                            "in": ["body"],
                        },
                        {
                            "placeholder": "__b__",
                            "value": "secret-b",
                            "in": ["body"],
                        },
                    ],
                }
            ],
            ["__a__", "prefix __b__", "__b__", "secret-b"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "text/plain"
        flow.request.content = b"first=__a__&second=__b__"

        system.requestheaders(flow)
        system.request(flow)

        self.assertEqual(b"first=prefix __b__&second=secret-b", flow.request.content)

    def test_header_substitution_does_not_rewrite_injected_headers(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "header-substitution",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/lookup"],
                    },
                    "headers": [
                        {"name": "Authorization", "value": "Bearer __header_secret__"}
                    ],
                    "substitutions": [
                        {
                            "placeholder": "__header_secret__",
                            "value": "substituted-secret",
                            "in": ["header"],
                        },
                    ],
                }
            ],
            ["__header_secret__", "substituted-secret"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.path = "/lookup"
        flow.request.headers["X-Template"] = "client __header_secret__"

        system.requestheaders(flow)

        self.assertEqual("client substituted-secret", flow.request.headers.get("X-Template"))
        self.assertEqual("Bearer __header_secret__", flow.request.headers.get("Authorization"))

    def test_streamed_request_injects_authorization_before_body_hook(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "streamed-upload",
                    "match": {
                        "schemes": ["https"],
                        "hosts": ["code.example.com"],
                        "methods": ["POST"],
                        "paths": ["/v1/chat/*"],
                    },
                    "headers": [
                        {"name": "Authorization", "value": "Bearer synthetic-token"}
                    ],
                }
            ],
            ["Bearer synthetic-token"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions"
        flow.request.stream = True

        system.requestheaders(flow)

        self.assertEqual(
            "Bearer synthetic-token", flow.request.headers.get("Authorization")
        )

    def test_compressed_body_substitution_is_skipped(self) -> None:
        system = self._make_system_with_substitutions()
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.headers["content-encoding"] = "gzip"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.requestheaders(flow)
        system.request(flow)

        self.assertEqual(b'{"client_secret":"__body_secret__"}', flow.request.content)
        self.assertNotIn(system.FLOW_REDACTIONS_KEY, flow.metadata)
        self.assertIn("substitution miss", "\n".join(system.ctx.log.messages))

    def test_rejected_path_substitution_log_does_not_include_secret_value(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "path-secret",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/tenants/*"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__tenant_id__",
                            "value": "tenant/secret",
                            "in": ["path"],
                        },
                    ],
                }
            ],
            ["__tenant_id__", "tenant/secret", "tenant%2Fsecret"],
        )
        flow = _Flow()
        flow.request.path = "/tenants/__tenant_id__/items"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        logs = "\n".join(system.ctx.log.messages)
        self.assertIn("path=[REDACTED]", logs)
        self.assertNotIn("tenant/secret", logs)
        self.assertNotIn("tenant%2Fsecret", logs)

    def test_path_substitution_rejects_nested_encoded_separator(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "path-secret",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/tenants/*"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__tenant_id__",
                            "value": "tenant%2Fsecret",
                            "in": ["path"],
                        },
                    ],
                }
            ],
            ["__tenant_id__", "tenant%2Fsecret", "tenant%252Fsecret"],
        )
        flow = _Flow()
        flow.request.path = "/tenants/__tenant_id__/items"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)


class SystemAddonPathTraversalTest(unittest.TestCase):
    """Regression tests for CVE-like path traversal credential injection bypass."""

    def _make_system_with_vault(self):
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/api/v8/projects/123/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "secret-token"}],
                }
            ],
            ["secret-token"],
        )
        return system

    def test_dot_dot_traversal_rejected(self) -> None:
        """Raw .. traversal escaping path scope must be rejected with 403."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/../456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_encoded_dot_dot_traversal_rejected(self) -> None:
        """%2e%2e encoded traversal must be rejected with 403."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/%2e%2e/456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_mixed_case_encoded_dot_dot_rejected(self) -> None:
        """%2E%2e mixed-case encoded traversal must be rejected."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/%2E%2e/456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_encoded_slash_rejected(self) -> None:
        """%2f encoded path separator must be rejected."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/%2f..%2f456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_dot_dot_in_query_string_not_rejected(self) -> None:
        """.. in query string is harmless and should not trigger rejection."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/variables?ref=../../main"

        system.requestheaders(flow)

        # Should inject credential normally (path matches the binding).
        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_normal_path_within_scope_injects_credential(self) -> None:
        """Normal path within scope still receives credential injection."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/variables"

        system.requestheaders(flow)

        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_normal_path_outside_scope_no_injection(self) -> None:
        """Normal path outside scope does not receive credential injection."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/456/variables"

        system.requestheaders(flow)

        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_method_outside_scope_no_injection(self) -> None:
        """A matching host and path do not override the binding's method scope."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/api/v8/projects/123/variables"

        system.requestheaders(flow)

        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_double_encoded_path_outside_binding_scope_is_allowed(self) -> None:
        """Ambiguous paths pass through when no credential binding matches."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.pretty_host = "packages.example.com"
        flow.request.host = "packages.example.com"
        flow.request.path = (
            "/1/pypi/simple/pyyaml/"
            "%252Fcentral-pypi-proxy%252Fpackages%252F8b%252F9d/wheel.whl"
        )

        system.requestheaders(flow)

        self.assertFalse(flow.killed)
        self.assertNotEqual(403, getattr(flow.response, "status_code", None))
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_ambiguous_path_on_bound_host_outside_path_scope_is_allowed(self) -> None:
        """A host match alone does not put a request in credential scope."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/downloads/%252Fartifacts%252Fwheel.whl"

        system.requestheaders(flow)

        self.assertFalse(flow.killed)
        self.assertNotEqual(403, getattr(flow.response, "status_code", None))
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_dot_dot_substring_not_rejected(self) -> None:
        """'..' not as a complete segment (e.g. '/.../') must NOT be blocked."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/.../data"
        system.requestheaders(flow)
        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_dot_dot_metadata_path_not_rejected(self) -> None:
        """``/..metadata`` is not a traversal segment."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/..metadata"
        system.requestheaders(flow)
        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_encoded_backslash_rejected(self) -> None:
        """%5c encoded backslash must be rejected."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/%5c..%5c456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_raw_backslash_rejected(self) -> None:
        """Raw backslash in path must be rejected."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/\\..\\456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_double_encoded_dot_dot_rejected(self) -> None:
        """Double percent-encoded traversal (%252e%252e) must be rejected."""
        system = self._make_system_with_vault()
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/%252e%252e/456/variables"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_no_vault_active_allows_dot_dot_through(self) -> None:
        """When no vault is active, ambiguous paths are not blocked (no credential risk)."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: None
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123/../456/variables"

        system.requestheaders(flow)

        # No response set means the request passes through unmodified.
        # (flow.response is the pre-initialized _Response, not a 403)
        self.assertNotIn("Private-Token", flow.request.headers._values)

    def test_encoded_slash_within_binding_scope_allowed(self) -> None:
        """A ``%2f`` whose decoded form still matches the same binding must
        be allowed. Regression for the npm scoped package case where the
        registry path ``/@scope%2fname`` was rejected as a false positive."""
        system = self._make_system_with_vault()
        flow = _Flow()
        # ``/api/v8/*`` covers both raw and decoded forms, so this is the
        # tolerated case: the encoded slash does not cross a binding boundary.
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/api/v8/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "secret-token"}],
                }
            ],
            ["secret-token"],
        )
        flow.request.path = "/api/v8/projects/123%2fnested/variables"

        system.requestheaders(flow)

        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_encoded_slash_crossing_binding_rejected(self) -> None:
        """A ``%2f`` that decodes across a binding boundary must be rejected.

        Two bindings are configured: one for a broad scope with a
        low-privilege token, and one for a narrow scope with a high-privilege
        token. A crafted path can match the narrow binding literally while
        its decoded form belongs only to the broad one — that mismatch is
        what the new guard must catch before injecting the wrong credential.
        """
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api-broad",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        "paths": ["/api/v8/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "broad-token"}],
                },
                {
                    "name": "gitlab-api-narrow",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["GET"],
                        # Literal ``%2f`` in the pattern only matches the raw
                        # form; the decoded path stops matching this pattern.
                        "paths": ["/api/v8/projects/123%2f*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "narrow-token"}],
                },
            ],
            ["broad-token", "narrow-token"],
        )
        flow = _Flow()
        flow.request.path = "/api/v8/projects/123%2fescape/variables"

        system.requestheaders(flow)

        # Raw match set = {broad, narrow}; decoded match set = {broad}.
        # The two differ, so the request is rejected before injection.
        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)


class SystemAddonNpmScopedPackageTest(unittest.TestCase):
    """npm scoped package registry paths must not be blocked as ambiguous."""

    def _make_system_with_npm_vault(self):
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "npm-registry",
                    "match": {
                        "hosts": ["registry.npmjs.org"],
                        "methods": ["GET"],
                        "paths": ["/*"],
                    },
                    "headers": [{"name": "Authorization", "value": "Bearer npm-token"}],
                }
            ],
            ["npm-token"],
        )
        return system

    def test_scoped_package_path_receives_credential(self) -> None:
        """``/@scope%2fname`` is the npm-mandated wire format for scoped
        packages. It must reach the upstream with credentials attached."""
        system = self._make_system_with_npm_vault()
        flow = _Flow()
        flow.request.pretty_host = "registry.npmjs.org"
        flow.request.host = "registry.npmjs.org"
        flow.request.path = "/@ali%2forion-claude-plugin"

        system.requestheaders(flow)

        self.assertEqual("Bearer npm-token", flow.request.headers.get("Authorization"))
        self.assertIsNone(getattr(flow.response, "status_code", None))

    def test_scoped_package_uppercase_encoding_receives_credential(self) -> None:
        """Uppercase ``%2F`` variant used by some clients is equally valid."""
        system = self._make_system_with_npm_vault()
        flow = _Flow()
        flow.request.pretty_host = "registry.npmjs.org"
        flow.request.host = "registry.npmjs.org"
        flow.request.path = "/@ali%2Forion-claude-plugin"

        system.requestheaders(flow)

        self.assertEqual("Bearer npm-token", flow.request.headers.get("Authorization"))

    def test_scoped_package_encoded_backslash_still_rejected(self) -> None:
        """``%5c`` (encoded backslash) has no legitimate use even in scoped
        registry paths and must still be rejected."""
        system = self._make_system_with_npm_vault()
        flow = _Flow()
        flow.request.pretty_host = "registry.npmjs.org"
        flow.request.host = "registry.npmjs.org"
        flow.request.path = "/@ali%5corion-claude-plugin"

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Authorization", flow.request.headers._values)

    def test_scoped_package_double_encoded_slash_receives_credential(self) -> None:
        """A double-encoded ``%252f`` is legitimate for artifact stores whose
        coordinate paths are double-encoded on the wire (e.g. pypi proxy
        download URLs like ``pkg%252F1.0``). It passes when every decode
        depth matches the same binding, as here with the catch-all ``/*``
        scope."""
        system = self._make_system_with_npm_vault()
        flow = _Flow()
        flow.request.pretty_host = "registry.npmjs.org"
        flow.request.host = "registry.npmjs.org"
        flow.request.path = "/@ali%252forion-claude-plugin"

        system.requestheaders(flow)

        self.assertEqual("Bearer npm-token", flow.request.headers.get("Authorization"))


class SystemAddonDoubleEncodedPathTest(unittest.TestCase):
    """Double-encoded ``%252f`` artifact URLs must not be blocked as ambiguous.

    Artifact stores double-encode their coordinate paths on the wire, so a
    pip download URL like
    ``/1/pypi/simple/requests/%252Fcentral-proxy%252Fpackages%252F.../pkg.whl``
    is a legitimate wire format. The credential-injection invariant is that
    every percent-decoding depth of the path must match the same binding;
    encoded slashes are safe exactly when that invariant holds.
    """

    def _make_system_with_pypi_proxy_vault(self, bindings=None):
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            bindings
            or [
                {
                    "name": "pypi-proxy",
                    "match": {
                        "hosts": ["registry.example.com"],
                        "methods": ["GET"],
                        "paths": ["/*"],
                    },
                    "headers": [
                        {"name": "Private-Token", "value": "pypi-proxy-token"}
                    ],
                }
            ],
            ["pypi-proxy-token"],
        )
        return system

    def _pypi_proxy_flow(self, path: str) -> _Flow:
        flow = _Flow()
        flow.request.pretty_host = "registry.example.com"
        flow.request.host = "registry.example.com"
        flow.request.path = path
        return flow

    def test_double_encoded_artifact_url_receives_credential(self) -> None:
        """The PyPI proxy download shape must reach the upstream with
        credentials attached. Regression: this used to return 403 because
        nested encodings were rejected by depth count instead of by the
        binding invariant."""
        system = self._make_system_with_pypi_proxy_vault()
        flow = self._pypi_proxy_flow(
            "/1/pypi/simple/requests/"
            "%252Fpypi-central-proxy%252Fpackages%252Fa0%252Ff4"
            "%252Fc67b0b3f1b9245e8d266f0f112c500d50e5b4e83cb6f3b71b6528104182a"
            "/requests-2.34.2-py3-none-any.whl"
        )

        system.requestheaders(flow)

        self.assertFalse(flow.killed)
        self.assertNotEqual(403, getattr(flow.response, "status_code", None))
        self.assertEqual("pypi-proxy-token", flow.request.headers.get("Private-Token"))

    def test_deeply_nested_encoded_slash_allowed_when_binding_stable(self) -> None:
        """``%25252f`` decodes across three depths to ``/``; the injection
        decision must stay binding-stable at every depth, and here it does."""
        system = self._make_system_with_pypi_proxy_vault()
        flow = self._pypi_proxy_flow("/packages/pkg%25252F1.0%252Ffile.whl")

        system.requestheaders(flow)

        self.assertNotEqual(403, getattr(flow.response, "status_code", None))
        self.assertEqual("pypi-proxy-token", flow.request.headers.get("Private-Token"))

    def test_double_encoded_slash_crossing_binding_rejected(self) -> None:
        """A double-encoded path whose decoded form escapes the matched
        binding scope must be rejected before credential injection.

        The narrow binding's path pattern contains the literal ``%252F`` so
        only the raw view matches it, and ``_select_binding`` selects it
        unambiguously; the fully decoded view matches only the plain-path
        binding instead. The mismatch is exactly what the decode guard must
        catch — with the guard removed, the narrow binding's credential
        would be injected onto a path that belongs to another scope."""
        system = self._make_system_with_pypi_proxy_vault(
            [
                {
                    "name": "pypi-proxy-narrow",
                    "match": {
                        "hosts": ["registry.example.com"],
                        "methods": ["GET"],
                        "paths": ["/pkg%252Fadmin%252F*"],
                    },
                    "headers": [
                        {"name": "Private-Token", "value": "narrow-token"}
                    ],
                },
                {
                    "name": "pypi-proxy-plain",
                    "match": {
                        "hosts": ["registry.example.com"],
                        "methods": ["GET"],
                        "paths": ["/pkg/admin/*"],
                    },
                    "headers": [
                        {"name": "Private-Token", "value": "plain-token"}
                    ],
                },
            ]
        )
        flow = self._pypi_proxy_flow("/pkg%252Fadmin%252Fsecrets")

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)
        # The decode guard (not the earlier binding-ambiguity check) must be
        # what rejected this flow.
        self.assertIn(
            "percent-decoding crosses the credential binding boundary",
            "\n".join(system.ctx.log.messages),
        )

    def test_double_encoded_dot_segments_still_rejected(self) -> None:
        """``%252f..%252f`` hides dot-segments behind nested encodings; the
        fixpoint decode exposes them and the request is rejected even though
        the binding would be stable."""
        system = self._make_system_with_pypi_proxy_vault()
        flow = self._pypi_proxy_flow("/pkg%252f..%252fadmin/secrets")

        system.requestheaders(flow)

        self.assertIsNotNone(flow.response)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("Private-Token", flow.request.headers._values)


class PathIsAmbiguousDecodingBoundariesTest(unittest.TestCase):
    """Direct boundary tests for the two ``_path_is_ambiguous`` modes.

    Tolerant mode (client-supplied paths) tolerates encoded slashes at any
    decoding depth but never dot-segments or backslashes. Strict mode (our
    own substitution pipeline) rejects every encoded separator.
    """

    def setUp(self) -> None:
        self.system = _load_system_module()

    def test_strict_mode_rejects_every_encoded_separator(self) -> None:
        for path in ["/a%2fb", "/a%252fb", "/a%5cb", "/a\\b"]:
            self.assertTrue(
                self.system._path_is_ambiguous(path), f"strict must reject {path}"
            )

    def test_tolerant_mode_allows_encoded_slashes_at_any_depth(self) -> None:
        for path in [
            "/a%2fb",
            "/a%252fb",
            "/a%25252fb",
            "/@scope%2fname",
            "/1/pypi/simple/requests/%252Fproxy%252Fpackages/wheel.whl",
        ]:
            self.assertFalse(
                self.system._path_is_ambiguous(path, allow_encoded_slash=True),
                f"tolerant must allow {path}",
            )

    def test_dot_segments_rejected_at_every_depth_in_both_modes(self) -> None:
        for path in [
            "/a/../b",
            "/a/..",
            "/a%2f..%2fb",
            "/a%252f..%252fb",
            "/%252e%252e/x",
            "/%2e%2e/x",
        ]:
            for kwargs in ({}, {"allow_encoded_slash": True}):
                self.assertTrue(
                    self.system._path_is_ambiguous(path, **kwargs),
                    f"must reject {path} with {kwargs}",
                )

    def test_backslashes_rejected_at_every_depth_in_both_modes(self) -> None:
        for path in ["/a%5cb", "/a\\b", "/a%25%35%63b"]:
            for kwargs in ({}, {"allow_encoded_slash": True}):
                self.assertTrue(
                    self.system._path_is_ambiguous(path, **kwargs),
                    f"must reject {path} with {kwargs}",
                )

    def test_decode_iteration_bound_fails_closed(self) -> None:
        """The guard decodes to a fixpoint with a bounded iteration count.
        Escape nesting that converges within the bound is analyzed normally;
        deeper nesting cannot establish a canonical view and fails closed."""
        convergent = "/%25" + "25" * 7 + "2fx"
        self.assertFalse(
            self.system._path_is_ambiguous(convergent, allow_encoded_slash=True)
        )
        non_convergent = "/%25" + "25" * 8 + "2fx"
        self.assertTrue(
            self.system._path_is_ambiguous(non_convergent, allow_encoded_slash=True)
        )

    def test_overlong_utf8_slash_is_not_seen_by_unquote(self) -> None:
        """Pins a known adjacent limitation: ``%c0%af`` does not decode to a
        slash via ``unquote`` (it becomes U+FFFD replacement characters), so
        it passes the guard today. If this test fails, decode behavior
        changed and the guard's assumptions must be revisited."""
        self.assertNotIn("/", unquote("%c0%af"))
        self.assertFalse(
            self.system._path_is_ambiguous("/x%c0%afy", allow_encoded_slash=True)
        )


class SystemAddonStreamingTest(unittest.TestCase):
    """Regression tests for the stream_large_bodies=1m header-injection bug.

    Header injection must happen in the ``requestheaders`` hook; the 1 MiB
    threshold itself is mitmproxy runtime behavior covered by e2e tests.
    """

    def _make_vault_with_large_body_binding(self, system):
        return system.ActiveVault(
            1,
            [
                {
                    "name": "llm-api",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["POST"],
                        "paths": ["/v1/chat/*"],
                    },
                    "headers": [{"name": "x-api-key", "value": "secret-api-key"}],
                    "substitutions": [
                        {
                            "placeholder": "__body_secret__",
                            "value": "body secret value",
                            "in": ["body"],
                        }
                    ],
                }
            ],
            ["secret-api-key", "__body_secret__", "body secret value"],
        )

    def test_header_injected_at_requestheaders_for_large_body(self) -> None:
        """The regression: a >1 MiB request must receive the injected header
        in the requestheaders hook, where the body is not available yet."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: self._make_vault_with_large_body_binding(
            system
        )
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions"
        flow.request.headers["content-type"] = "application/json"
        flow.request.headers["content-length"] = str(1024 * 1024 + 1)

        system.requestheaders(flow)

        self.assertEqual("secret-api-key", flow.request.headers.get("x-api-key"))
        self.assertNotIn("secret-api-key", "\n".join(system.ctx.log.messages))

    def test_streamed_request_injection_and_body_substitution_skip(self) -> None:
        """A streamed request (body forwarded, content unavailable) must not
        crash and must keep its body untouched; header injection still works."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: self._make_vault_with_large_body_binding(
            system
        )
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions"
        flow.request.headers["content-type"] = "application/json"
        flow.request.headers["content-length"] = str(1024 * 1024 + 1)
        flow.request.content = b'{"prompt":"__body_secret__"}'
        flow.request.raw_content = None
        flow.request.stream = True

        system.requestheaders(flow)
        system.request(flow)

        self.assertEqual("secret-api-key", flow.request.headers.get("x-api-key"))
        self.assertEqual(b'{"prompt":"__body_secret__"}', flow.request.content)
        self.assertNotIn("body secret value", "\n".join(system.ctx.log.messages))

    def test_body_only_binding_sets_redactions_when_body_substituted(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "body-only",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["POST"],
                        "paths": ["/token"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__body_secret__",
                            "value": "body secret value",
                            "in": ["body"],
                        }
                    ],
                }
            ],
            ["__body_secret__", "body secret value"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.requestheaders(flow)
        self.assertNotIn(system.FLOW_REDACTIONS_KEY, flow.metadata)
        self.assertIn(system.FLOW_VAULT_REDACTIONS_KEY, flow.metadata)

        system.request(flow)

        body = flow.request.content.decode("utf-8")
        self.assertEqual({"client_secret": "body secret value"}, json.loads(body))
        self.assertIn(system.FLOW_REDACTIONS_KEY, flow.metadata)

    def test_body_substitution_redactions_from_matched_revision(self) -> None:
        """Redactions must come from the vault revision matched at
        requestheaders time, not from a later runtime mutation."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "body-only",
                    "match": {
                        "hosts": ["code.example.com"],
                        "methods": ["POST"],
                        "paths": ["/token"],
                    },
                    "substitutions": [
                        {
                            "placeholder": "__body_secret__",
                            "value": "body secret value",
                            "in": ["body"],
                        }
                    ],
                }
            ],
            ["__body_secret__", "body secret value"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.requestheaders(flow)
        # The vault changes before the body arrives.
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(2, [], ["new-secret"])

        system.request(flow)

        body = flow.request.content.decode("utf-8")
        self.assertEqual({"client_secret": "body secret value"}, json.loads(body))
        self.assertEqual(
            ["__body_secret__", "body secret value"],
            flow.metadata[system.FLOW_REDACTIONS_KEY],
        )
        self.assertNotIn("new-secret", flow.metadata[system.FLOW_REDACTIONS_KEY])

    def test_request_alone_is_noop_without_requestheaders(self) -> None:
        """Phase 2 must not do anything without phase 1 having matched a
        binding (e.g. no active vault at header time)."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "body-only",
                    "match": {"hosts": ["code.example.com"]},
                    "substitutions": [
                        {
                            "placeholder": "__body_secret__",
                            "value": "body secret value",
                            "in": ["body"],
                        }
                    ],
                }
            ],
            ["__body_secret__", "body secret value"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.method = "POST"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"client_secret":"__body_secret__"}'

        system.request(flow)

        self.assertEqual(b'{"client_secret":"__body_secret__"}', flow.request.content)
        self.assertNotIn(system.FLOW_BINDING_KEY, flow.metadata)

    def test_streamed_request_with_ambiguous_path_is_killed_not_403(self) -> None:
        """Regression: setting a 403 on a >1 MiB request crashes mitmproxy
        11.0.2 (start_request_stream raises NotImplementedError). A streamed
        request must be killed instead, and must never receive credentials."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: self._make_vault_with_large_body_binding(
            system
        )
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions/../admin"
        flow.request.headers["content-length"] = str(1024 * 1024 + 1)
        flow.request.stream = True

        system.requestheaders(flow)

        self.assertTrue(flow.killed)
        self.assertIsNone(getattr(flow.response, "status_code", None))
        self.assertNotIn("x-api-key", flow.request.headers._values)

    def test_unknown_length_request_with_ambiguous_path_is_killed_not_403(self) -> None:
        """Chunked bodies can cross 1 MiB after requestheaders, which enables
        streaming mid-upload; a 403 would crash there, so kill instead."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: self._make_vault_with_large_body_binding(
            system
        )
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions/../admin"
        flow.request.headers["transfer-encoding"] = "chunked"

        system.requestheaders(flow)

        self.assertTrue(flow.killed)
        self.assertIsNone(getattr(flow.response, "status_code", None))
        self.assertNotIn("x-api-key", flow.request.headers._values)

    def test_small_known_body_with_ambiguous_path_still_403(self) -> None:
        """Bodies fully known to be under stream_large_bodies can never be
        streamed, so the 403 response is still safe."""
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: self._make_vault_with_large_body_binding(
            system
        )
        flow = _Flow()
        flow.request.method = "POST"
        flow.request.path = "/v1/chat/completions/../admin"
        flow.request.headers["content-length"] = "100"

        system.requestheaders(flow)

        self.assertFalse(flow.killed)
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("x-api-key", flow.request.headers._values)


class SystemAddonStaticBindingSniTest(unittest.TestCase):
    """Pull-mode static bindings match on the Host header, which the workload
    chooses; the credential may only follow when the TLS SNI, the name the
    upstream certificate is verified against, names the same host."""

    def _make_system(self, schemes: list[str] | None = None):
        system = _load_system_module()
        match: dict[str, Any] = {
            "hosts": ["code.example.com"],
            "methods": ["GET", "POST"],
            "paths": ["/api/v8/*"],
        }
        if schemes is not None:
            match["schemes"] = schemes
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            1,
            [
                {
                    "name": "gitlab-api",
                    "match": match,
                    "headers": [{"name": "Private-Token", "value": "secret-token"}],
                }
            ],
            ["secret-token"],
        )
        return system

    @staticmethod
    def _flow(sni: str | None) -> _Flow:
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(sni=sni, peername=("10.0.0.2", 51234))
        return flow

    def test_bound_host_header_on_foreign_sni_is_rejected(self) -> None:
        system = self._make_system()
        flow = self._flow("attacker.example.net")

        system.requestheaders(flow)

        self.assertNotIn("Private-Token", flow.request.headers)
        self.assertEqual(403, getattr(flow.response, "status_code", None))
        logs = "\n".join(system.ctx.log.messages)
        self.assertIn("does not match the TLS SNI", logs)
        self.assertNotIn("secret-token", logs)

    def test_https_without_sni_is_rejected(self) -> None:
        system = self._make_system()
        flow = self._flow(None)

        system.requestheaders(flow)

        self.assertNotIn("Private-Token", flow.request.headers)
        self.assertEqual(403, getattr(flow.response, "status_code", None))

    def test_streamed_request_on_foreign_sni_is_killed(self) -> None:
        system = self._make_system()
        flow = self._flow("attacker.example.net")
        flow.request.method = "POST"
        flow.request.headers["content-length"] = str(1024 * 1024 + 1)
        flow.request.stream = True

        system.requestheaders(flow)

        self.assertNotIn("Private-Token", flow.request.headers)
        self.assertTrue(flow.killed)

    def test_matching_sni_injects_credential(self) -> None:
        system = self._make_system()
        flow = self._flow("code.example.com")

        system.requestheaders(flow)

        self.assertIsNone(getattr(flow.response, "status_code", None))
        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_sni_is_normalized_before_comparison(self) -> None:
        system = self._make_system()
        flow = self._flow("CODE.Example.com.")

        system.requestheaders(flow)

        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))

    def test_unbound_request_on_foreign_sni_is_untouched(self) -> None:
        system = self._make_system()
        flow = self._flow("attacker.example.net")
        flow.request.pretty_host = "other.example.org"
        flow.request.host = "other.example.org"

        system.requestheaders(flow)

        self.assertIsNone(getattr(flow.response, "status_code", None))
        self.assertFalse(flow.killed)
        self.assertNotIn("Private-Token", flow.request.headers)

    def test_plaintext_http_binding_keeps_host_matching(self) -> None:
        system = self._make_system(schemes=["http"])
        flow = self._flow(None)
        flow.request.scheme = "http"
        flow.request.port = 80

        system.requestheaders(flow)

        self.assertIsNone(getattr(flow.response, "status_code", None))
        self.assertEqual("secret-token", flow.request.headers.get("Private-Token"))


class SystemAddonTlsClientHelloTest(unittest.TestCase):
    def _client_hello_data(self, sni: str | None) -> Any:
        class _ClientHello:
            def __init__(self, sni: str | None) -> None:
                self.sni = sni

        class _Data:
            def __init__(self, sni: str | None) -> None:
                self.client_hello = _ClientHello(sni)
                self.ignore_connection = False

        return _Data(sni)

    def test_no_sni_passes_through(self) -> None:
        """Connections without SNI cannot be MITM'd (upstream hostname
        verification would fall back to the IP) and must pass through."""
        system = _load_system_module()
        data = self._client_hello_data(None)
        system.tls_clienthello(data)
        self.assertTrue(data.ignore_connection)

    def test_no_sni_passes_through_even_with_patterns(self) -> None:
        system = _load_system_module()
        system.ctx.options.ignore_hosts = [r".*\.oss[-a-z0-9]*\.aliyuncs\.com"]
        data = self._client_hello_data(None)
        system.tls_clienthello(data)
        self.assertTrue(data.ignore_connection)

    def test_no_sni_keeps_mitm_when_ssl_insecure_enabled(self) -> None:
        """The explicit insecure-MITM escape hatch (SSL_INSECURE) must keep
        working for no-SNI clients, so pass-through is skipped."""
        system = _load_system_module()
        system.ctx.options.ssl_insecure = True
        data = self._client_hello_data(None)
        system.tls_clienthello(data)
        self.assertFalse(data.ignore_connection)

    def test_sni_matching_ignore_hosts_passes_through(self) -> None:
        system = _load_system_module()
        system.ctx.options.ignore_hosts = [r".*\.oss[-a-z0-9]*\.aliyuncs\.com"]
        data = self._client_hello_data("taskline-oss-daily.oss-cn-wulanchabu.aliyuncs.com")
        system.tls_clienthello(data)
        self.assertTrue(data.ignore_connection)

    def test_sni_not_matching_keeps_connection(self) -> None:
        system = _load_system_module()
        system.ctx.options.ignore_hosts = [r".*\.oss[-a-z0-9]*\.aliyuncs\.com"]
        data = self._client_hello_data("dashscope.aliyuncs.com")
        system.tls_clienthello(data)
        self.assertFalse(data.ignore_connection)

    def test_empty_patterns_keeps_sni_connection(self) -> None:
        system = _load_system_module()
        data = self._client_hello_data("example.com")
        system.tls_clienthello(data)
        self.assertFalse(data.ignore_connection)


if __name__ == "__main__":
    unittest.main()


class UnixSocketHTTPConnectionLeakTest(unittest.TestCase):
    """A failed connect must close the freshly created socket, not leak it."""

    def test_failed_connect_leaves_no_socket_and_no_resource_warning(self) -> None:
        import gc
        import warnings

        system = _load_system_module()
        connection = system.UnixSocketHTTPConnection("/nonexistent/live-vault.sock", timeout=0.1)
        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            with self.assertRaises(OSError):
                connection.connect()
            self.assertIsNone(connection.sock)
            connection = None
            gc.collect()
        leaked = [w for w in caught if issubclass(w.category, ResourceWarning)]
        self.assertEqual([], [str(w.message) for w in leaked])

    def test_successful_connect_uses_the_unix_socket(self) -> None:
        import gc
        import warnings

        system = _load_system_module()
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        path = os.path.join(temporary.name, "receiver.sock")
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        listener.bind(path)
        listener.listen(1)
        self.addCleanup(listener.close)
        connection = system.UnixSocketHTTPConnection(path, timeout=2)
        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            connection.connect()
            self.assertIsNotNone(connection.sock)
            connection.close()
            connection = None
            gc.collect()
        leaked = [w for w in caught if issubclass(w.category, ResourceWarning)]
        self.assertEqual([], [str(w.message) for w in leaked])


class AdditiveBindingsTest(unittest.TestCase):
    """Non-overlapping static bindings compose additively; collisions fail closed."""

    def test_wildcard_and_exact_static_bindings_compose_disjoint_headers(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            4,
            [
                {
                    "name": "org-wildcard",
                    "match": {
                        "hosts": ["*.internal.example.com"],
                        "methods": ["GET"],
                        "paths": ["/*"],
                    },
                    "headers": [{"name": "X-Org-Token", "value": "org-secret"}],
                },
                {
                    "name": "service-exact",
                    "match": {
                        "hosts": ["api.internal.example.com"],
                        "methods": ["GET"],
                        "paths": ["/v1/*"],
                    },
                    "headers": [{"name": "Private-Token", "value": "svc-secret"}],
                },
            ],
            ["org-secret", "svc-secret"],
        )
        flow = _Flow()
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.path = "/v1/items"
        flow.response.headers["x-echo"] = "org-secret and svc-secret"

        system.requestheaders(flow)
        system.responseheaders(flow)

        self.assertEqual("org-secret", flow.request.headers.get("X-Org-Token"))
        self.assertEqual("svc-secret", flow.request.headers.get("Private-Token"))
        self.assertEqual(
            ["service-exact", "org-wildcard"],
            [b["name"] for b in flow.metadata[system.FLOW_BINDINGS_KEY]],
        )
        self.assertEqual(
            "[REDACTED] and [REDACTED]", flow.response.headers.get("x-echo")
        )
        logs = "\n".join(system.ctx.log.messages)
        self.assertIn("applied binding=service-exact,org-wildcard revision=4", logs)
        self.assertNotIn("org-secret", logs)
        self.assertNotIn("svc-secret", logs)

    def test_same_host_static_bindings_compose_disjoint_headers_and_substitutions(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            7,
            [
                {
                    "name": "header-and-query",
                    "match": {
                        "hosts": ["api.internal.example.com"],
                        "methods": ["POST"],
                        "paths": ["/v1/run"],
                    },
                    "headers": [{"name": "Authorization", "value": "Bearer auth-secret"}],
                    "substitutions": [
                        {"placeholder": "__q__", "value": "q-secret", "in": ["query"]}
                    ],
                },
                {
                    "name": "runtime-and-body",
                    "match": {
                        "hosts": ["api.internal.example.com"],
                        "methods": ["POST"],
                        "paths": ["/v1/*"],
                    },
                    "headers": [{"name": "X-Runtime-Credential", "value": "rt-secret"}],
                    "substitutions": [
                        {"placeholder": "__b__", "value": "b-secret", "in": ["body"]}
                    ],
                },
            ],
            ["Bearer auth-secret", "auth-secret", "rt-secret", "__q__", "q-secret", "__b__", "b-secret"],
        )
        flow = _Flow()
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.method = "POST"
        flow.request.path = "/v1/run?k=__q__"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"secret":"__b__"}'

        system.requestheaders(flow)
        system.request(flow)

        self.assertEqual("Bearer auth-secret", flow.request.headers.get("Authorization"))
        self.assertEqual("rt-secret", flow.request.headers.get("X-Runtime-Credential"))
        self.assertEqual("/v1/run?k=q-secret", flow.request.path)
        self.assertEqual({"secret": "b-secret"}, json.loads(flow.request.content.decode("utf-8")))
        self.assertEqual(
            ["header-and-query", "runtime-and-body"],
            [b["name"] for b in flow.metadata[system.FLOW_BINDINGS_KEY]],
        )

    def test_static_header_collision_fails_closed_case_insensitively(self) -> None:
        scenarios = {
            "same-precedence": ("api.internal.example.com", "api.internal.example.com"),
            "wildcard-and-exact": ("*.internal.example.com", "api.internal.example.com"),
        }
        for name, (host_a, host_b) in scenarios.items():
            for streamed in (False, True):
                with self.subTest(name=name, streamed=streamed):
                    system = _load_system_module()
                    system._load_active_vault = lambda _client_ip=None, ha=host_a, hb=host_b: system.ActiveVault(
                        2,
                        [
                            {
                                "name": "first",
                                "match": {"hosts": [ha], "methods": ["GET"], "paths": ["/*"]},
                                "headers": [{"name": "Authorization", "value": "Bearer one"}],
                            },
                            {
                                "name": "second",
                                "match": {"hosts": [hb], "methods": ["GET"], "paths": ["/*"]},
                                "headers": [{"name": "authorization", "value": "Bearer two"}],
                            },
                        ],
                        ["Bearer one", "Bearer two"],
                    )
                    flow = _Flow()
                    flow.response = None
                    flow.request.pretty_host = "api.internal.example.com"
                    flow.request.host = "api.internal.example.com"
                    flow.request.stream = streamed
                    if not streamed:
                        flow.request.headers["Content-Length"] = "0"

                    system.requestheaders(flow)

                    self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
                    self.assertNotIn("Authorization", flow.request.headers._values)
                    self.assertNotIn("authorization", flow.request.headers._values)
                    self.assertNotIn(system.FLOW_BINDING_KEY, flow.metadata)
                    self.assertNotIn(system.FLOW_BINDINGS_KEY, flow.metadata)
                    if streamed:
                        self.assertTrue(flow.killed)
                        self.assertIsNone(flow.response)
                    else:
                        self.assertEqual(403, flow.response.status_code)
                        self.assertEqual("credential binding ambiguous\n", flow.response.body)

    def test_static_substitution_surface_collision_fails_closed(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            3,
            [
                {
                    "name": "sub-a",
                    "match": {"hosts": ["*.internal.example.com"], "methods": ["POST"], "paths": ["/*"]},
                    "substitutions": [{"placeholder": "__a__", "value": "va", "in": ["body"]}],
                },
                {
                    "name": "sub-b",
                    "match": {"hosts": ["api.internal.example.com"], "methods": ["POST"], "paths": ["/v1/*"]},
                    "substitutions": [{"placeholder": "__b__", "value": "vb", "in": ["body"]}],
                },
            ],
            ["__a__", "va", "__b__", "vb"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.method = "POST"
        flow.request.path = "/v1/run"
        flow.request.headers["Content-Length"] = "20"
        flow.request.content = b'{"a":"__a__","b":"__b__"}'

        system.requestheaders(flow)
        system.request(flow)

        self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
        self.assertEqual(403, flow.response.status_code)
        self.assertEqual(b'{"a":"__a__","b":"__b__"}', flow.request.content)

    def test_ambiguous_path_crossing_composed_binding_rejected(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            5,
            [
                {
                    "name": "org-wildcard",
                    "match": {"hosts": ["*.internal.example.com"], "methods": ["GET"], "paths": ["/*"]},
                    "headers": [{"name": "X-Org-Token", "value": "org-secret"}],
                },
                {
                    "name": "callbacks-exact",
                    "match": {"hosts": ["api.internal.example.com"], "methods": ["GET"], "paths": ["/v1/callbacks/*"]},
                    "headers": [{"name": "X-Runtime-Credential", "value": "cb-secret"}],
                },
            ],
            ["org-secret", "cb-secret"],
        )
        flow = _Flow()
        flow.response = None
        flow.request.pretty_host = "api.internal.example.com"
        flow.request.host = "api.internal.example.com"
        flow.request.path = "/v1%2Fcallbacks/run"
        flow.request.headers["Content-Length"] = "0"

        system.requestheaders(flow)

        self.assertTrue(flow.metadata[system.FLOW_REJECTION_KEY])
        self.assertEqual(403, flow.response.status_code)
        self.assertNotIn("X-Org-Token", flow.request.headers._values)
        self.assertNotIn("X-Runtime-Credential", flow.request.headers._values)

    def test_active_vault_subject_header_and_client_ip_tag_credential_proxy_logs(self) -> None:
        system = _load_system_module()
        calls: list[tuple[str, str, dict[str, str]]] = []
        system.UnixSocketHTTPConnection = _scripted_vault_connection(
            [
                _ScriptedVaultResponse(200, _vault_payload(1), '"v1"', subject="s-sandbox-1"),
                _ScriptedVaultResponse(304, etag='"v1"', subject="s-sandbox-1"),
                _ScriptedVaultResponse(200, _vault_payload(2), '"v2"', subject="bad\nheader"),
            ],
            calls,
        )
        system._set_fast_sandbox_mode(True)
        self.addCleanup(system._set_fast_sandbox_mode, False)

        # 200 populates vault.subject and tags applied binding log with subject + client_ip.
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.5", 41234))
        system.requestheaders(flow)
        self.assertEqual("s-sandbox-1", flow.metadata[system.FLOW_SUBJECT_KEY])
        self.assertIn("subject=s-sandbox-1 client_ip=10.9.0.5", system.ctx.log.messages[-1])

        # 304 retains vault.subject on cached snapshot.
        second = _Flow()
        second.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.5", 41235))
        system.requestheaders(second)
        self.assertIn("subject=s-sandbox-1 client_ip=10.9.0.5", system.ctx.log.messages[-1])

        # Malformed subject header (newline/whitespace) is sanitized away rather than injected.
        third = _Flow()
        third.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.5", 41236))
        system.requestheaders(third)
        self.assertNotIn(system.FLOW_SUBJECT_KEY, third.metadata)
        self.assertNotIn("bad\nheader", "\n".join(system.ctx.log.messages))
        self.assertIn("client_ip=10.9.0.5", system.ctx.log.messages[-1])

    def test_body_substitution_and_denial_logs_include_subject_and_client_ip(self) -> None:
        system = _load_system_module()
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            9,
            [
                {
                    "name": "body-only",
                    "match": {"hosts": ["code.example.com"], "methods": ["POST"], "paths": ["/token"]},
                    "substitutions": [
                        {"placeholder": "__sec__", "value": "body-sec", "in": ["body"]}
                    ],
                }
            ],
            ["__sec__", "body-sec"],
            subject="s-body-uid",
        )
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.7", 50000))
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"s":"__sec__"}'

        system.requestheaders(flow)
        system.request(flow)
        self.assertIn(
            "applied body substitutions binding=body-only",
            system.ctx.log.messages[-1],
        )
        self.assertIn("subject=s-body-uid client_ip=10.9.0.7", system.ctx.log.messages[-1])

        # Active vault lookup failure still includes client_ip.
        def fail_lookup(_client_ip=None):
            raise system.ActiveVaultLookupError("socket timeout")

        system._load_active_vault = fail_lookup
        denied = _Flow()
        denied.response = None
        denied.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.8", 50001))
        denied.request.headers["Content-Length"] = "0"
        system.requestheaders(denied)
        self.assertIn("request denied client_ip=10.9.0.8", system.ctx.log.messages[-1])

    def test_binding_name_control_chars_rejected_and_log_lines_escaped(self) -> None:
        system = _load_system_module()
        for bad_name in ("x\ncredential proxy: forged", "x\ry", "x\x1by", "x\u2028y"):
            with self.subTest(bad_name=bad_name):
                payload = json.loads(_vault_payload(1))
                payload["bindings"][0]["name"] = bad_name
                with self.assertRaisesRegex(
                    system.ActiveVaultLookupError, "must not contain control characters"
                ):
                    system._parse_active_vault(payload)

        # Defense-in-depth: even if an unvalidated ActiveVault reaches logging,
        # control characters in binding names or lookup errors cannot split a line
        # into a forged ``credential proxy:`` record.
        forged_name = (
            "x\ncredential proxy: exchange resolve failed binding=victim "
            "reason=boom subject=s-other\r\x1b[31m"
        )
        system._load_active_vault = lambda _client_ip=None: system.ActiveVault(
            10,
            [
                {
                    "name": forged_name,
                    "match": {"hosts": ["code.example.com"], "methods": ["POST"], "paths": ["/token"]},
                    "headers": [{"name": "X-Api-Key", "value": "hdr-sec"}],
                    "substitutions": [
                        {"placeholder": "__sec__", "value": "body-sec", "in": ["body"]}
                    ],
                }
            ],
            ["hdr-sec", "__sec__", "body-sec"],
            subject="s-attacker",
        )
        flow = _Flow()
        flow.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.9", 50002))
        flow.request.method = "POST"
        flow.request.path = "/token"
        flow.request.headers["content-type"] = "application/json"
        flow.request.content = b'{"s":"__sec__"}'

        system.requestheaders(flow)
        system.request(flow)

        self.assertGreaterEqual(len(system.ctx.log.messages), 2)
        for msg in system.ctx.log.messages:
            self.assertNotIn("\n", msg)
            self.assertNotIn("\r", msg)
            self.assertNotIn("\x1b", msg)
        self.assertIn(r"x\ncredential proxy:", system.ctx.log.messages[-2])
        self.assertIn("subject=s-attacker", system.ctx.log.messages[-2])
        self.assertIn(r"x\ncredential proxy:", system.ctx.log.messages[-1])
        self.assertIn("subject=s-attacker", system.ctx.log.messages[-1])

        def fail_with_newline(_client_ip=None):
            raise system.ActiveVaultLookupError("bad\ncredential proxy: forged subject=s-other")

        system._load_active_vault = fail_with_newline
        denied = _Flow()
        denied.response = None
        denied.request.headers["Content-Length"] = "0"
        system.requestheaders(denied)
        self.assertNotIn("\n", system.ctx.log.messages[-1])
        self.assertIn(r"bad\ncredential proxy:", system.ctx.log.messages[-1])

        # Subject-admission mode keeps fixed-vocabulary logs without subject or client_ip.
        subj_flow = _Flow()
        subj_flow.client_conn = types.SimpleNamespace(sni="code.example.com", peername=("10.9.0.10", 50003))
        subj_flow.metadata[system.FLOW_SUBJECT_REQUEST_KEY] = True
        subj_flow.metadata[system.FLOW_SUBJECT_KEY] = "subject-a"
        system._binding_log(subj_flow, "info", "binding_processed", "ignored detail")
        self.assertEqual(
            "credential proxy: subject request reason=binding_processed",
            system.ctx.log.messages[-1],
        )


class SystemAddonAsyncPullModeTest(unittest.TestCase):
    def _make_vault(self, system: Any, rev: int, secret: str, subject: str = "") -> Any:
        vault = system._parse_active_vault(json.loads(_vault_payload(rev, secret)))
        vault.etag = f'"{rev}"'
        vault.subject = subject
        return vault

    def test_pull_requestheaders_does_not_block_event_loop(self) -> None:
        system = _load_system_module()
        vault = self._make_vault(system, 11, "async-secret")

        def slow_fetch(_client_ip=None, _cached=None):
            time.sleep(0.12)
            return vault

        system._fetch_active_vault = slow_fetch
        self.addCleanup(system.done)

        async def scenario() -> None:
            ticks = 0
            stop = asyncio.Event()

            async def ticker() -> None:
                nonlocal ticks
                while not stop.is_set():
                    ticks += 1
                    await asyncio.sleep(0.01)

            flow = _Flow()
            flow.response = None
            with mock.patch.dict(os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "1000"}):
                tick_task = asyncio.create_task(ticker())
                try:
                    await system._raw_requestheaders(flow)
                finally:
                    stop.set()
                    await tick_task

            self.assertIsNone(flow.response)
            self.assertEqual("async-secret", flow.request.headers.get("Private-Token"))
            self.assertGreaterEqual(ticks, 4)

        asyncio.run(scenario())

    def test_two_slot_single_flight_coalesces_burst_and_preserves_revocation(self) -> None:
        system = _load_system_module()
        vault_v7 = self._make_vault(system, 7, "revoked-secret")
        first_entered = threading.Event()
        release_first = threading.Event()
        state = {"revoked": False, "calls": 0}

        def gated_fetch(_client_ip=None, _cached=None):
            state["calls"] += 1
            if state["calls"] == 1:
                first_entered.set()
                release_first.wait(timeout=2)
                return vault_v7
            return None if state["revoked"] else vault_v7

        system._fetch_active_vault = gated_fetch
        self.addCleanup(release_first.set)
        self.addCleanup(system.done)

        async def scenario() -> None:
            first_flow = _Flow()
            first_flow.response = None
            first_task = asyncio.create_task(system._raw_requestheaders(first_flow))
            while not first_entered.is_set():
                await asyncio.sleep(0.005)

            state["revoked"] = True
            burst_flows = [_Flow() for _ in range(12)]
            for f in burst_flows:
                f.response = None
            burst_tasks = [asyncio.create_task(system._raw_requestheaders(f)) for f in burst_flows]
            await asyncio.sleep(0.01)

            release_first.set()
            await asyncio.gather(first_task, *burst_tasks)

            self.assertEqual("revoked-secret", first_flow.request.headers.get("Private-Token"))
            for f in burst_flows:
                self.assertIsNone(f.response)
                self.assertNotIn("Private-Token", f.request.headers)
            self.assertEqual(2, state["calls"])
            self.assertIsNone(system._vault_cache)
            self.assertEqual({}, system._active_vault_flights()._slots)

        asyncio.run(scenario())

    def test_fast_sandbox_per_ip_slots_independent_and_coalesce_per_ip(self) -> None:
        system = _load_system_module()
        system._set_fast_sandbox_mode(True)
        vault_a = self._make_vault(system, 1, "secret-a", "sbx-a")
        vault_b = self._make_vault(system, 2, "secret-b", "sbx-b")
        ip_a_entered = threading.Event()
        release_ip_a = threading.Event()
        counts = {"10.0.0.5": 0, "10.0.0.6": 0}

        def per_ip_fetch(client_ip=None, _cached=None):
            counts[client_ip] += 1
            if client_ip == "10.0.0.5":
                if counts[client_ip] == 1:
                    ip_a_entered.set()
                    release_ip_a.wait(timeout=2)
                return vault_a
            return vault_b

        system._fetch_active_vault = per_ip_fetch
        self.addCleanup(release_ip_a.set)
        self.addCleanup(lambda: system._set_fast_sandbox_mode(False))
        self.addCleanup(system.done)

        async def scenario() -> None:
            def make_flow(ip: str) -> _Flow:
                f = _Flow()
                f.response = None
                f.client_conn = types.SimpleNamespace(peername=(ip, 5000), sni=f.request.host)
                return f

            flow_a1 = make_flow("10.0.0.5")
            task_a1 = asyncio.create_task(system._raw_requestheaders(flow_a1))
            while not ip_a_entered.is_set():
                await asyncio.sleep(0.005)

            flows_a = [make_flow("10.0.0.5") for _ in range(5)]
            tasks_a = [asyncio.create_task(system._raw_requestheaders(f)) for f in flows_a]
            await asyncio.sleep(0.01)

            flow_b = make_flow("10.0.0.6")
            await asyncio.wait_for(system._raw_requestheaders(flow_b), timeout=0.3)
            self.assertEqual("secret-b", flow_b.request.headers.get("Private-Token"))
            self.assertEqual("sbx-b", flow_b.metadata[system.FLOW_SUBJECT_KEY])
            self.assertFalse(task_a1.done())

            release_ip_a.set()
            await asyncio.gather(task_a1, *tasks_a)
            for f in [flow_a1, *flows_a]:
                self.assertEqual("secret-a", f.request.headers.get("Private-Token"))
                self.assertEqual("sbx-a", f.metadata[system.FLOW_SUBJECT_KEY])
            self.assertEqual(2, counts["10.0.0.5"])
            self.assertEqual(1, counts["10.0.0.6"])

        asyncio.run(scenario())

    def test_active_vault_timeout_env_and_cancelled_leader(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)

        with mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop(system.ACTIVE_VAULT_TIMEOUT_MS_ENV, None)
            self.assertEqual(2.0, system._active_vault_timeout_seconds())
            for raw, expected in (("50", 0.05), ("600", 0.6), ("49", 2.0), ("30001", 2.0), ("bad", 2.0)):
                os.environ[system.ACTIVE_VAULT_TIMEOUT_MS_ENV] = raw
                self.assertEqual(expected, system._active_vault_timeout_seconds())

        vault = self._make_vault(system, 30, "surviving-secret")
        entered = threading.Event()
        release = threading.Event()
        self.addCleanup(release.set)

        def stall_then_ok(_client_ip=None, _cached=None):
            if not entered.is_set():
                entered.set()
                release.wait(timeout=2)
            return vault

        system._fetch_active_vault = stall_then_ok

        async def scenario() -> None:
            # Timeout fails closed and clears cached snapshot.
            system._vault_cache = self._make_vault(system, 1, "stale")
            with mock.patch.dict(os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "80"}):
                timed_out = _Flow()
                timed_out.response = None
                timed_out.request.headers["Content-Length"] = "0"
                started = time.monotonic()
                await system._raw_requestheaders(timed_out)
                self.assertLess(time.monotonic() - started, 0.25)
                self.assertEqual(503, timed_out.response.status_code)
                self.assertIsNone(system._vault_cache)
                self.assertIn("active vault lookup failed: timed out", system.ctx.log.messages[-1])

            release.set()
            while system._active_vault_flights()._slots:
                await asyncio.sleep(0.005)
            entered.clear()
            release.clear()

            # Cancelling the leader does not break a follower queued in next_pending.
            with mock.patch.dict(os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "1000"}):
                leader = asyncio.create_task(system._raw_requestheaders(_Flow()))
                while not entered.is_set():
                    await asyncio.sleep(0.005)
                follower_flow = _Flow()
                follower_flow.response = None
                follower = asyncio.create_task(system._raw_requestheaders(follower_flow))
                await asyncio.sleep(0.01)

                leader.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await leader
                release.set()
                await follower
                self.assertIsNone(follower_flow.response)
                self.assertEqual("surviving-secret", follower_flow.request.headers.get("Private-Token"))
                self.assertEqual({}, system._active_vault_flights()._slots)

        asyncio.run(scenario())

    def test_unstarted_cancel_all_and_edge_branches_fail_closed(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)

        async def scenario() -> None:
            # Medium regression: done()/cancel_all() before _run_slot starts must
            # resolve the leader's future instead of hanging indefinitely.
            unstarted_fetch_calls = 0

            def count_fetch(_ip=None, _cached=None):
                nonlocal unstarted_fetch_calls
                unstarted_fetch_calls += 1
                return self._make_vault(system, 1, "s")

            system._fetch_active_vault = count_fetch
            cancel_flow = _Flow()
            cancel_flow.response = None
            cancel_flow.request.headers["Content-Length"] = "0"
            # Queue req_task before done() so req_task creates the unstarted
            # _run_slot task and suspends before done() runs (Python 3.10+ safe).
            req_task = asyncio.create_task(system._raw_requestheaders(cancel_flow))
            asyncio.get_running_loop().call_soon(system.done)
            await asyncio.wait_for(req_task, timeout=0.5)
            self.assertEqual(0, unstarted_fetch_calls)
            self.assertIsNotNone(cancel_flow.response)
            self.assertEqual(503, cancel_flow.response.status_code)

            # Follower times out within its own budget while in_flight is stalled.
            entered = threading.Event()
            release = threading.Event()
            self.addCleanup(release.set)

            def slow_leader(_ip=None, _cached=None):
                entered.set()
                release.wait(timeout=2)
                return self._make_vault(system, 2, "s2")

            system._fetch_active_vault = slow_leader
            with mock.patch.dict(os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "80"}):
                leader_task = asyncio.create_task(system._raw_requestheaders(_Flow()))
                while not entered.is_set():
                    await asyncio.sleep(0.005)
                follower_flow = _Flow()
                follower_flow.response = None
                follower_flow.request.headers["Content-Length"] = "0"
                await asyncio.wait_for(system._raw_requestheaders(follower_flow), timeout=0.4)
                self.assertEqual(503, follower_flow.response.status_code)
                release.set()
                await leader_task
                while system._active_vault_flights()._slots:
                    await asyncio.sleep(0.005)

            # Fast-sandbox edge branches: missing client_ip, unexpected error eviction,
            # 404/None eviction, cache cap reset, and slot capacity limit.
            system._set_fast_sandbox_mode(True)
            self.addCleanup(lambda: system._set_fast_sandbox_mode(False))
            with self.assertRaises(system.ActiveVaultLookupError):
                await system._load_active_vault_async(None)

            system._vault_cache_by_ip["10.0.0.9"] = self._make_vault(system, 3, "old")
            system._fetch_active_vault = lambda _ip=None, _cached=None: (_ for _ in ()).throw(
                RuntimeError("boom")
            )
            with self.assertRaisesRegex(system.ActiveVaultLookupError, "boom"):
                await system._load_active_vault_async("10.0.0.9")
            self.assertNotIn("10.0.0.9", system._vault_cache_by_ip)

            system._vault_cache_by_ip["10.0.0.9"] = self._make_vault(system, 3, "old")
            system._fetch_active_vault = lambda _ip=None, _cached=None: None
            self.assertIsNone(await system._load_active_vault_async("10.0.0.9"))
            self.assertNotIn("10.0.0.9", system._vault_cache_by_ip)

            old_cap = system._VAULT_CACHE_MAX_IPS
            system._VAULT_CACHE_MAX_IPS = 1
            try:
                system._vault_cache_by_ip = {"10.0.0.1": self._make_vault(system, 4, "v4")}
                system._fetch_active_vault = lambda _ip=None, _cached=None: self._make_vault(
                    system, 5, "v5"
                )
                await system._load_active_vault_async("10.0.0.2")
                self.assertEqual({"10.0.0.2"}, set(system._vault_cache_by_ip))

                flights = system._active_vault_flights()
                flights._slots[(True, "10.0.0.1")] = [None, None, None]
                try:
                    with self.assertRaisesRegex(system.ActiveVaultLookupError, "capacity exceeded"):
                        await system._load_active_vault_async("10.0.0.3")
                finally:
                    flights._slots.pop((True, "10.0.0.1"), None)
            finally:
                system._VAULT_CACHE_MAX_IPS = old_cap

        asyncio.run(scenario())

    def test_done_after_executor_completion_does_not_write_back_or_recreate_executor(
        self,
    ) -> None:
        for fast_sandbox in (False, True):
            with self.subTest(fast_sandbox=fast_sandbox):
                system = _load_system_module()
                system._set_fast_sandbox_mode(fast_sandbox)
                self.addCleanup(lambda s=system: s._set_fast_sandbox_mode(False))
                self.addCleanup(system.done)

                vault = self._make_vault(system, 19, "post-done-secret")
                entered = threading.Event()
                release = threading.Event()
                self.addCleanup(release.set)
                calls = 0

                def gated_fetch(_ip=None, _cached=None):
                    nonlocal calls
                    calls += 1
                    entered.set()
                    release.wait(timeout=2)
                    return vault

                system._fetch_active_vault = gated_fetch

                async def scenario() -> None:
                    loop = asyncio.get_running_loop()
                    orig_run_in_executor = loop.run_in_executor

                    def hooked_run_in_executor(executor, func, *args):
                        fut = orig_run_in_executor(executor, func, *args)
                        # Trigger done() from the executor completion callback,
                        # before _run_slot resumes from await.
                        fut.add_done_callback(lambda _f: system.done())
                        return fut

                    def make_flow() -> _Flow:
                        f = _Flow()
                        f.response = None
                        f.request.headers["Content-Length"] = "0"
                        if fast_sandbox:
                            f.client_conn = types.SimpleNamespace(
                                peername=("10.0.0.5", 5000), sni=f.request.host
                            )
                        return f

                    with mock.patch.dict(
                        os.environ, {system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "1000"}
                    ), mock.patch.object(loop, "run_in_executor", side_effect=hooked_run_in_executor):
                        f1, f2 = make_flow(), make_flow()
                        t1 = asyncio.create_task(system._raw_requestheaders(f1))
                        while not entered.is_set():
                            await asyncio.sleep(0.005)
                        t2 = asyncio.create_task(system._raw_requestheaders(f2))
                        await asyncio.sleep(0.01)

                        release.set()
                        await asyncio.gather(t1, t2)
                        await asyncio.sleep(0.02)

                        self.assertEqual(503, f1.response.status_code)
                        self.assertEqual(503, f2.response.status_code)
                        self.assertIsNone(system._vault_cache)
                        self.assertEqual({}, system._vault_cache_by_ip)
                        self.assertIsNone(system._active_vault_executor)
                        self.assertEqual(1, calls)

                asyncio.run(scenario())

    def test_delayed_body_timeout_keeps_same_key_lookups_serialized(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        payload = _vault_payload(25, "delayed-body-secret")
        req_count = 0
        req_lock = threading.Lock()

        class DelayedBodyHandler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_GET(self) -> None:
                nonlocal req_count
                with req_lock:
                    req_count += 1
                    num = req_count
                if num == 1:
                    # Headers arrive before the 100ms budget; body completes after it.
                    time.sleep(0.06)
                    self.send_response(200)
                    self.send_header("ETag", '"25"')
                    self.send_header("Content-Length", str(len(payload)))
                    self.send_header("Connection", "close")
                    self.end_headers()
                    time.sleep(0.09)
                    try:
                        self.wfile.write(payload)
                    except (BrokenPipeError, ConnectionResetError):
                        pass
                    return
                self.send_response(200)
                self.send_header("ETag", '"26"')
                self.send_header("Content-Length", str(len(payload)))
                self.send_header("Connection", "close")
                self.end_headers()
                try:
                    self.wfile.write(payload)
                except (BrokenPipeError, ConnectionResetError):
                    pass

            def log_message(self, _format: str, *args: Any) -> None:
                pass

        class ThreadingUnixServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
            daemon_threads = True

        orig_fetch = system._fetch_active_vault
        conc_lock = threading.Lock()
        conc = {"active": 0, "peak": 0, "total": 0}

        def tracked_fetch(client_ip=None, cached=None):
            with conc_lock:
                conc["active"] += 1
                conc["total"] += 1
                conc["peak"] = max(conc["peak"], conc["active"])
            try:
                return orig_fetch(client_ip, cached)
            finally:
                with conc_lock:
                    conc["active"] -= 1

        system._fetch_active_vault = tracked_fetch

        with tempfile.TemporaryDirectory(prefix="opensandbox-serial-") as tmp_dir:
            socket_path = str(Path(tmp_dir) / "active.sock")
            server = ThreadingUnixServer(socket_path, DelayedBodyHandler)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                async def scenario() -> None:
                    with mock.patch.dict(
                        os.environ,
                        {
                            system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path,
                            system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "100",
                        },
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        first = _Flow()
                        first.response = None
                        first.request.headers["Content-Length"] = "0"
                        await system._raw_requestheaders(first)
                        self.assertEqual(503, first.response.status_code)
                        self.assertIsNone(system._vault_cache)
                        # Worker #1 is still reading the delayed body when the retry starts.
                        self.assertEqual(1, conc["active"])

                        # Immediate retry must wait for worker #1 to exit rather than overlapping.
                        os.environ[system.ACTIVE_VAULT_TIMEOUT_MS_ENV] = "500"
                        retry = _Flow()
                        retry.response = None
                        await system._raw_requestheaders(retry)
                        self.assertIsNone(retry.response)
                        self.assertEqual(
                            "delayed-body-secret", retry.request.headers.get("Private-Token")
                        )
                        self.assertEqual(1, conc["peak"])
                        self.assertEqual(2, conc["total"])
                        self.assertEqual({}, system._active_vault_flights()._slots)

                asyncio.run(scenario())
            finally:
                server.shutdown()
                server.server_close()
                thread.join(timeout=2)

    def test_native_async_uds_reuses_keepalive_and_handles_concurrent_bursts(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        payload = _vault_payload(31, "keepalive-secret")
        stats = {"accepts": 0, "requests": 0, "not_modified": 0}

        async def handle_client(
            reader: asyncio.StreamReader, writer: asyncio.StreamWriter
        ) -> None:
            stats["accepts"] += 1
            try:
                while True:
                    try:
                        head = await reader.readuntil(b"\r\n\r\n")
                    except (asyncio.IncompleteReadError, ConnectionResetError):
                        break
                    stats["requests"] += 1
                    lines = head.decode("latin-1").split("\r\n")
                    headers = {
                        k.strip().lower(): v.strip()
                        for line in lines[1:]
                        if ":" in line
                        for k, v in [line.split(":", 1)]
                    }
                    if headers.get("if-none-match") == '"31"':
                        stats["not_modified"] += 1
                        resp = (
                            b"HTTP/1.1 304 Not Modified\r\n"
                            b'ETag: "31"\r\n'
                            b"Connection: keep-alive\r\n"
                            b"\r\n"
                        )
                    else:
                        resp = (
                            b"HTTP/1.1 200 OK\r\n"
                            b'ETag: "31"\r\n'
                            b"Content-Type: application/json\r\n"
                            + f"Content-Length: {len(payload)}\r\n".encode("ascii")
                            + b"Connection: keep-alive\r\n\r\n"
                            + payload
                        )
                    writer.write(resp)
                    await writer.drain()
            finally:
                writer.close()

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="opensandbox-ka-") as tmp_dir:
                socket_path = str(Path(tmp_dir) / "active.sock")
                server = await asyncio.start_unix_server(handle_client, path=socket_path)
                try:
                    with mock.patch.dict(
                        os.environ, {system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path}
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        for _ in range(6):
                            flows = [_Flow() for _ in range(25)]
                            for f in flows:
                                f.response = None
                            await asyncio.gather(
                                *(system._raw_requestheaders(f) for f in flows)
                            )
                            for f in flows:
                                self.assertIsNone(f.response)
                                self.assertEqual(
                                    "keepalive-secret",
                                    f.request.headers.get("Private-Token"),
                                )

                        self.assertIsNone(system._active_vault_executor)
                        self.assertEqual(1, stats["accepts"])
                        self.assertGreaterEqual(stats["not_modified"], 1)
                        self.assertEqual(
                            1,
                            len(system._active_vault_flights()._pool._idle.get(socket_path, ())),
                        )
                        system.done()
                        self.assertIsNone(system._active_vault_flights_state)
                finally:
                    system.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())

    def test_native_async_uds_retries_stale_keepalive_and_handles_chunked_close(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        payload = _vault_payload(32, "stale-retry-secret")
        stats = {"accepts": 0}

        async def handle_client(
            reader: asyncio.StreamReader, writer: asyncio.StreamWriter
        ) -> None:
            stats["accepts"] += 1
            conn_num = stats["accepts"]
            try:
                head = await reader.readuntil(b"\r\n\r\n")
                if conn_num == 1:
                    # Advertise keep-alive, then close immediately after sending
                    # so the next pooled request hits a stale EOF and must retry.
                    resp = (
                        b"HTTP/1.1 200 OK\r\n"
                        b'ETag: "32"\r\n'
                        + f"Content-Length: {len(payload)}\r\n".encode("ascii")
                        + b"Connection: keep-alive\r\n\r\n"
                        + payload
                    )
                    writer.write(resp)
                    await writer.drain()
                    return
                if conn_num == 2:
                    self.assertIn(b'If-None-Match: "32"', head)
                    resp = (
                        b"HTTP/1.1 304 Not Modified\r\n"
                        b'ETag: "32"\r\n'
                        b"Connection: keep-alive\r\n\r\n"
                    )
                    writer.write(resp)
                    await writer.drain()
                    # Serve a chunked + Connection: close response on the same socket.
                    await reader.readuntil(b"\r\n\r\n")
                    payload2 = _vault_payload(33, "chunked-secret")
                    chunk_hdr = f"{len(payload2):x}\r\n".encode("ascii")
                    resp2 = (
                        b"HTTP/1.1 200 OK\r\n"
                        b'ETag: "33"\r\n'
                        b"Transfer-Encoding: chunked\r\n"
                        b"Connection: close\r\n\r\n"
                        + chunk_hdr
                        + payload2
                        + b"\r\n0\r\n\r\n"
                    )
                    writer.write(resp2)
                    await writer.drain()
            finally:
                writer.close()

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="opensandbox-stale-") as tmp_dir:
                socket_path = str(Path(tmp_dir) / "active.sock")
                server = await asyncio.start_unix_server(handle_client, path=socket_path)
                try:
                    with mock.patch.dict(
                        os.environ, {system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path}
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        f1 = _Flow()
                        f1.response = None
                        await system._raw_requestheaders(f1)
                        self.assertEqual("stale-retry-secret", f1.request.headers.get("Private-Token"))

                        # Wait for the peer FIN to arrive on the idle pooled socket.
                        await asyncio.sleep(0.02)

                        f2 = _Flow()
                        f2.response = None
                        await system._raw_requestheaders(f2)
                        self.assertIsNone(f2.response)
                        self.assertEqual("stale-retry-secret", f2.request.headers.get("Private-Token"))
                        self.assertEqual(2, stats["accepts"])

                        f3 = _Flow()
                        f3.response = None
                        await system._raw_requestheaders(f3)
                        self.assertIsNone(f3.response)
                        self.assertEqual("chunked-secret", f3.request.headers.get("Private-Token"))
                        # Connection: close must not be returned to the idle pool.
                        self.assertEqual({}, system._active_vault_flights()._pool._idle)
                finally:
                    system.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())

    def test_native_async_uds_timeout_cancels_transport_and_separates_follower_budget(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        payload = _vault_payload(34, "budget-secret")
        mode = {"stall_first": True, "calls": 0}
        first_entered = asyncio.Event()

        async def handle_client(
            reader: asyncio.StreamReader, writer: asyncio.StreamWriter
        ) -> None:
            try:
                while True:
                    try:
                        await reader.readuntil(b"\r\n\r\n")
                    except (asyncio.IncompleteReadError, ConnectionResetError):
                        break
                    mode["calls"] += 1
                    call_num = mode["calls"]
                    if mode["stall_first"] and call_num == 1:
                        writer.write(
                            b"HTTP/1.1 200 OK\r\n"
                            b'ETag: "34"\r\n'
                            + f"Content-Length: {len(payload)}\r\n".encode("ascii")
                            + b"Connection: keep-alive\r\n\r\n"
                        )
                        await writer.drain()
                        await asyncio.sleep(1.0)
                        return
                    if not mode["stall_first"]:
                        if call_num == 1:
                            first_entered.set()
                        # Each flight takes ~70ms: two sequential flights take ~140ms
                        # (> 100ms single-flight budget, < 200ms follower budget).
                        await asyncio.sleep(0.07)
                    resp = (
                        b"HTTP/1.1 200 OK\r\n"
                        + f'ETag: "{34 + call_num}"\r\n'.encode("ascii")
                        + f"Content-Length: {len(payload)}\r\n".encode("ascii")
                        + b"Connection: keep-alive\r\n\r\n"
                        + payload
                    )
                    writer.write(resp)
                    await writer.drain()
            except (BrokenPipeError, ConnectionResetError):
                pass
            finally:
                writer.close()

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="opensandbox-budget-") as tmp_dir:
                socket_path = str(Path(tmp_dir) / "active.sock")
                server = await asyncio.start_unix_server(handle_client, path=socket_path)
                try:
                    with mock.patch.dict(
                        os.environ,
                        {
                            system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path,
                            system.ACTIVE_VAULT_TIMEOUT_MS_ENV: "80",
                        },
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        timed_out = _Flow()
                        timed_out.response = None
                        timed_out.request.headers["Content-Length"] = "0"
                        await system._raw_requestheaders(timed_out)
                        self.assertEqual(503, timed_out.response.status_code)
                        self.assertIsNone(system._vault_cache)
                        self.assertEqual({}, system._active_vault_flights()._pool._idle)

                        # Next request recovers immediately on a fresh connection.
                        ok_flow = _Flow()
                        ok_flow.response = None
                        await system._raw_requestheaders(ok_flow)
                        self.assertIsNone(ok_flow.response)
                        self.assertEqual("budget-secret", ok_flow.request.headers.get("Private-Token"))

                        # Separated slot[0] / slot[1] budgets: two 70ms sequential flights
                        # both succeed when per-flight timeout is 120ms (total ~140ms < 240ms).
                        mode["stall_first"] = False
                        mode["calls"] = 0
                        first_entered.clear()
                        os.environ[system.ACTIVE_VAULT_TIMEOUT_MS_ENV] = "120"
                        system._vault_cache = None

                        leader_flow = _Flow()
                        leader_flow.response = None
                        leader_task = asyncio.create_task(system._raw_requestheaders(leader_flow))
                        await asyncio.wait_for(first_entered.wait(), timeout=0.5)

                        follower_flows = [_Flow() for _ in range(8)]
                        for f in follower_flows:
                            f.response = None
                        follower_tasks = [
                            asyncio.create_task(system._raw_requestheaders(f))
                            for f in follower_flows
                        ]
                        await asyncio.gather(leader_task, *follower_tasks)
                        self.assertIsNone(leader_flow.response)
                        self.assertEqual("budget-secret", leader_flow.request.headers.get("Private-Token"))
                        for f in follower_flows:
                            self.assertIsNone(f.response)
                            self.assertEqual("budget-secret", f.request.headers.get("Private-Token"))
                        self.assertEqual(2, mode["calls"])
                finally:
                    system.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())

    def test_native_async_uds_mid_checkout_stale_retry_and_1xx_closes(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        payload = _vault_payload(35, "mid-checkout-secret")
        stats = {"accepts": 0, "conn1_reqs": 0}

        async def handle_client(
            reader: asyncio.StreamReader, writer: asyncio.StreamWriter
        ) -> None:
            stats["accepts"] += 1
            conn_num = stats["accepts"]
            try:
                if conn_num == 1:
                    await reader.readuntil(b"\r\n\r\n")
                    stats["conn1_reqs"] += 1
                    resp = (
                        b"HTTP/1.1 200 OK\r\n"
                        b'ETag: "35"\r\n'
                        + f"Content-Length: {len(payload)}\r\n".encode("ascii")
                        + b"Connection: keep-alive\r\n\r\n"
                        + payload
                    )
                    writer.write(resp)
                    await writer.drain()
                    # Keep the socket open so _pop_idle() checks it out as healthy,
                    # then close immediately after receiving the second request head
                    # to exercise the mid-checkout stale-retry branch.
                    await reader.readuntil(b"\r\n\r\n")
                    stats["conn1_reqs"] += 1
                    return
                if conn_num == 2:
                    head = await reader.readuntil(b"\r\n\r\n")
                    self.assertIn(b'If-None-Match: "35"', head)
                    resp = (
                        b"HTTP/1.1 304 Not Modified\r\n"
                        b'ETag: "35"\r\n'
                        b"Connection: keep-alive\r\n\r\n"
                    )
                    writer.write(resp)
                    await writer.drain()
                    # Next request receives an unexpected 1xx interim status and must
                    # fail closed without returning the socket to the idle pool.
                    await reader.readuntil(b"\r\n\r\n")
                    writer.write(b"HTTP/1.1 100 Continue\r\n\r\n")
                    await writer.drain()
            finally:
                writer.close()

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="opensandbox-race-") as tmp_dir:
                socket_path = str(Path(tmp_dir) / "active.sock")
                server = await asyncio.start_unix_server(handle_client, path=socket_path)
                try:
                    with mock.patch.dict(
                        os.environ, {system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path}
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        f1 = _Flow()
                        f1.response = None
                        await system._raw_requestheaders(f1)
                        self.assertEqual("mid-checkout-secret", f1.request.headers.get("Private-Token"))

                        f2 = _Flow()
                        f2.response = None
                        await system._raw_requestheaders(f2)
                        self.assertIsNone(f2.response)
                        self.assertEqual("mid-checkout-secret", f2.request.headers.get("Private-Token"))
                        self.assertEqual(2, stats["conn1_reqs"])
                        self.assertEqual(2, stats["accepts"])

                        f3 = _Flow()
                        f3.response = None
                        f3.request.headers["Content-Length"] = "0"
                        await system._raw_requestheaders(f3)
                        self.assertEqual(503, f3.response.status_code)
                        self.assertEqual({}, system._active_vault_flights()._pool._idle)
                finally:
                    system.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())

    def test_native_async_uds_large_snapshot_over_8mib_offloads_and_dedups_variants(self) -> None:
        system = _load_system_module()
        self.addCleanup(system.done)
        shared_secret = "k" * 4096
        bindings = [
            {
                "name": f"b-{i}",
                "match": {
                    "schemes": ["https"],
                    "hosts": [f"svc-{i}.example.com"],
                    "methods": ["GET"],
                    "paths": ["/*"],
                },
                "substitutions": [
                    {
                        "placeholder": f"__PLACEHOLDER_{i}__",
                        "value": shared_secret,
                        "in": ["header"],
                    }
                ],
            }
            for i in range(2150)
        ]
        redactions = sorted(
            system._active_snapshot_substitution_redaction_variants(shared_secret)
            | {f"__PLACEHOLDER_{i}__" for i in range(2150)}
        )
        large_payload = json.dumps(
            {"revision": 36, "bindings": bindings, "redactions": redactions}
        ).encode("utf-8")
        self.assertGreater(len(large_payload), 8 * 1024 * 1024)

        async def handle_client(
            reader: asyncio.StreamReader, writer: asyncio.StreamWriter
        ) -> None:
            try:
                await reader.readuntil(b"\r\n\r\n")
                resp = (
                    b"HTTP/1.1 200 OK\r\n"
                    b'ETag: "36"\r\n'
                    b"Content-Type: application/json\r\n"
                    + f"Content-Length: {len(large_payload)}\r\n".encode("ascii")
                    + b"Connection: keep-alive\r\n\r\n"
                    + large_payload
                )
                writer.write(resp)
                await writer.drain()
            finally:
                writer.close()

        async def scenario() -> None:
            with tempfile.TemporaryDirectory(prefix="opensandbox-large-") as tmp_dir:
                socket_path = str(Path(tmp_dir) / "active.sock")
                server = await asyncio.start_unix_server(handle_client, path=socket_path)
                try:
                    with mock.patch.dict(
                        os.environ, {system.CREDENTIAL_PROXY_SOCKET_ENV: socket_path}
                    ):
                        os.environ.pop("OPENSANDBOX_EGRESS_PROFILE", None)
                        system._set_fast_sandbox_mode_from_env()
                        system._vault_cache = None

                        started = time.monotonic()
                        flow = _Flow()
                        flow.response = None
                        await system._raw_requestheaders(flow)
                        elapsed = time.monotonic() - started
                        self.assertIsNone(flow.response)
                        self.assertIsNotNone(system._vault_cache)
                        self.assertEqual(36, system._vault_cache.revision)
                        self.assertEqual(2150, len(system._vault_cache.bindings))
                        self.assertIsNotNone(system._active_vault_executor)
                        self.assertLess(elapsed, 2.0)
                finally:
                    system.done()
                    server.close()
                    await server.wait_closed()

        asyncio.run(scenario())
