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

"""Repeated query keys (the lifecycle API's ``state`` filter) must reach upstream intact."""

from __future__ import annotations

import os
import tempfile
import unittest
import unittest.mock
from pathlib import Path

import httpx

_TMP = tempfile.TemporaryDirectory()
_TENANTS = Path(_TMP.name) / "tenants.toml"
_TENANTS.write_text(
    """
[[tenants]]
name = "acme"
namespace = "ns-acme"
api_keys = ["key-one"]
""".lstrip(),
    encoding="utf-8",
)
os.environ["TENANTS_TOML_PATH"] = str(_TENANTS)
os.environ.setdefault("BFF_SESSION_SECRET", "test-session-secret-not-for-prod")
os.environ.setdefault("BFF_ADMIN_TOKEN", "test-admin-token")
os.environ["LIFECYCLE_API_BASE"] = "http://127.0.0.1:9/v1"

from fastapi.testclient import TestClient  # noqa: E402

from app import lifecycle  # noqa: E402
from app.config import get_settings  # noqa: E402
from app.session import admin_session, encode_session, tenant_session  # noqa: E402
from app.tenants import clear_tenant_cache  # noqa: E402

from app.main import app  # noqa: E402


class QueryForwardingTests(unittest.TestCase):
    def setUp(self) -> None:
        get_settings.cache_clear()
        clear_tenant_cache()
        self.settings = get_settings()
        self.tenants_patch = unittest.mock.patch.object(self.settings, "tenants_toml_path", str(_TENANTS))
        self.tenants_patch.start()
        self.sent: list[httpx.URL] = []

    def tearDown(self) -> None:
        self.tenants_patch.stop()
        clear_tenant_cache()

    async def _record(self, method, url, **kwargs):  # type: ignore[no-untyped-def]
        self.sent.append(httpx.Request(method, url, params=kwargs.get("params")).url)
        return httpx.Response(200, json={"items": [], "pagination": {"hasNextPage": False}})

    def _get(self, cookie: str, path: str) -> httpx.Response:
        with TestClient(app) as client:
            client.cookies.set(self.settings.bff_session_cookie_name, cookie)
            with unittest.mock.patch.object(lifecycle._shared_client, "request", self._record):
                return client.get(path)

    def _tenant_cookie(self) -> str:
        return encode_session(self.settings, tenant_session(self.settings, "acme", "ns-acme", "key-one"))

    def _admin_cookie(self) -> str:
        return encode_session(self.settings, admin_session(self.settings, self.settings.bff_admin_token))

    def test_tenant_sandbox_list_keeps_every_state(self) -> None:
        resp = self._get(self._tenant_cookie(), "/api/sandboxes?state=Running&state=Paused&page=2")
        self.assertEqual(resp.status_code, 200)
        self.assertEqual(self.sent[0].params.get_list("state"), ["Running", "Paused"])
        self.assertEqual(self.sent[0].params.get("page"), "2")

    def test_tenant_snapshot_list_keeps_every_state(self) -> None:
        resp = self._get(self._tenant_cookie(), "/api/snapshots?state=Ready&state=Failed")
        self.assertEqual(resp.status_code, 200)
        self.assertEqual(self.sent[0].params.get_list("state"), ["Ready", "Failed"])

    def test_admin_sandbox_list_keeps_every_state_and_drops_tenant(self) -> None:
        resp = self._get(
            self._admin_cookie(),
            "/api/admin/sandboxes?tenant=acme&state=Running&state=Paused&page_size=5",
        )
        self.assertEqual(resp.status_code, 200)
        params = self.sent[0].params
        self.assertEqual(params.get_list("state"), ["Running", "Paused"])
        self.assertNotIn("tenant", params)
        self.assertNotIn("page_size", params)
        self.assertEqual(params.get_list("page"), ["1"])
        self.assertEqual(params.get_list("pageSize"), ["5"])

    def test_admin_runtime_stats_keeps_every_state(self) -> None:
        resp = self._get(self._admin_cookie(), "/api/admin/stats/runtime?state=Running&state=Pausing&page=7")
        self.assertEqual(resp.status_code, 200)
        params = self.sent[0].params
        self.assertEqual(params.get_list("state"), ["Running", "Pausing"])
        self.assertEqual(params.get_list("page"), ["1"])

    def test_admin_snapshot_list_keeps_every_state_and_drops_tenant(self) -> None:
        resp = self._get(self._admin_cookie(), "/api/admin/snapshots?tenant=acme&state=Ready&state=Failed")
        self.assertEqual(resp.status_code, 200)
        params = self.sent[0].params
        self.assertEqual(params.get_list("state"), ["Ready", "Failed"])
        self.assertNotIn("tenant", params)


if __name__ == "__main__":
    unittest.main()
