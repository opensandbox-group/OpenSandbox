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

import asyncio
import unittest
from unittest.mock import patch

import httpx
from fastapi import HTTPException, status

from app.config import Settings
from app.lifecycle import LifecycleClient


def _make_settings() -> Settings:
    return Settings(
        tenants_toml_path="tenants.toml",
        bff_session_secret="test-secret",
        bff_admin_token="test-token",
        lifecycle_api_base="http://internal-lifecycle.local:8080/v1",
    )


class LifecycleClientErrorTests(unittest.TestCase):
    def _run_with_response(self, response: httpx.Response, action):
        transport = httpx.MockTransport(lambda _request: response)
        async def _invoke():
            async with httpx.AsyncClient(transport=transport) as async_client:
                with patch("app.lifecycle._shared_client", async_client):
                    client = LifecycleClient(_make_settings())
                    return await action(client)

        return asyncio.run(_invoke())

    def test_get_version_converts_http_error_to_bad_gateway(self) -> None:
        resp = httpx.Response(503, text="service unavailable")
        with self.assertRaises(HTTPException) as ctx:
            self._run_with_response(resp, lambda c: c.get_version())

        self.assertEqual(ctx.exception.status_code, status.HTTP_502_BAD_GATEWAY)
        self.assertEqual(
            ctx.exception.detail,
            {
                "code": "UPSTREAM_UNAVAILABLE",
                "message": "Lifecycle request failed with status 503",
            },
        )
        self.assertNotIn("internal-lifecycle.local", str(ctx.exception.detail))

    def test_get_version_rejects_redirect_with_json_body(self) -> None:
        resp = httpx.Response(302, headers={"location": "/login"}, json={"detail": "redirect"})
        with self.assertRaises(HTTPException) as ctx:
            self._run_with_response(resp, lambda c: c.get_version())

        self.assertEqual(ctx.exception.status_code, status.HTTP_502_BAD_GATEWAY)
        self.assertEqual(ctx.exception.detail["code"], "UPSTREAM_UNAVAILABLE")

    def test_get_health_converts_http_error_to_bad_gateway(self) -> None:
        resp = httpx.Response(500, text="internal error")
        with self.assertRaises(HTTPException) as ctx:
            self._run_with_response(resp, lambda c: c.get_health())

        self.assertEqual(ctx.exception.status_code, status.HTTP_502_BAD_GATEWAY)
        self.assertEqual(
            ctx.exception.detail,
            {
                "code": "UPSTREAM_UNAVAILABLE",
                "message": "Lifecycle request failed with status 500",
            },
        )

    def test_get_version_converts_invalid_json_to_bad_gateway(self) -> None:
        resp = httpx.Response(200, text="<html>not json</html>")
        with self.assertRaises(HTTPException) as ctx:
            self._run_with_response(resp, lambda c: c.get_version())

        self.assertEqual(ctx.exception.status_code, status.HTTP_502_BAD_GATEWAY)
        self.assertEqual(ctx.exception.detail["code"], "UPSTREAM_UNAVAILABLE")

    def test_get_health_converts_non_dict_json_to_bad_gateway(self) -> None:
        resp = httpx.Response(200, json=["unexpected"])
        with self.assertRaises(HTTPException) as ctx:
            self._run_with_response(resp, lambda c: c.get_health())

        self.assertEqual(ctx.exception.status_code, status.HTTP_502_BAD_GATEWAY)
        self.assertEqual(ctx.exception.detail["code"], "UPSTREAM_UNAVAILABLE")

    def test_get_health_and_version_return_json_object_on_success(self) -> None:
        health = self._run_with_response(
            httpx.Response(200, json={"status": "ok"}),
            lambda c: c.get_health(),
        )
        version = self._run_with_response(
            httpx.Response(200, json={"version": "1.3.2"}),
            lambda c: c.get_version(),
        )
        self.assertEqual(health, {"status": "ok"})
        self.assertEqual(version, {"version": "1.3.2"})
